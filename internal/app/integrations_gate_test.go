package app

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/ai"
	"solar-planner/internal/integrations"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

// --- Zaptec: timeout and rate limit -------------------------------------

// A Zaptec that hangs past the poll timeout is a failed poll and counts; the
// timeout is ours, not a shutdown.
// --- fetchPrices accounting ----------------------------------------------

func pricesApp(t *testing.T) *App {
	t.Helper()
	a := integrationApp(t)
	st, err := prices.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Prices = prices.NewService(prices.Config{Area: "DK2", Location: time.UTC}, st)
	return a
}

func fresh() error { return fmt.Errorf("%w: test", prices.ErrFresh) }

func TestFetchPricesOutcomeFollowsSpotOnly(t *testing.T) {
	boom := errors.New("HTTP 502")
	ok := func(bool) error { return nil }
	fail := func(bool) error { return boom }
	skip := func(bool) error { return fresh() }

	cases := []struct {
		name          string
		tariff, spot  func(bool) error
		wantFailures  int // after starting from a streak of 2
		wantJobFailed bool
	}{
		{"tariff fails, spot ok: success", fail, ok, 0, true},
		{"tariff fails, spot fresh: no count", fail, skip, 2, true},
		{"spot fails: counts", ok, fail, 3, true},
		{"both fail: counts once, from spot", fail, fail, 3, true},
		{"both fresh: neither counts nor resets", skip, skip, 2, false},
		{"tariff ok, spot fresh: no reset", ok, skip, 2, false},
		{"spot ok, tariff fresh: success", skip, ok, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := pricesApp(t)
			now := fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
			for i := 0; i < 2; i++ {
				if _, err := a.Integrations.Failure(integrations.EnergiDataService, boom, *now); err != nil {
					t.Fatal(err)
				}
			}
			*now = now.Add(3 * time.Hour) // past the backoff

			_, err := fetchPricesWith(a, false, c.tariff, c.spot)
			if c.wantJobFailed != (err != nil && !isSkip(err)) {
				t.Fatalf("job error = %v, wantJobFailed=%v", err, c.wantJobFailed)
			}
			assertFailures(t, a, integrations.EnergiDataService, c.wantFailures)
			if st := integState(t, a, integrations.EnergiDataService); st.Disabled {
				t.Fatalf("disabled: %+v", st)
			}
		})
	}

	t.Run("both fresh is a skip", func(t *testing.T) {
		a := pricesApp(t)
		fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
		if _, err := fetchPricesWith(a, false, skip, skip); !isSkip(err) {
			t.Fatalf("err = %v, want a skip", err)
		}
	})
}

// A tariff outage on its own never disables the spot price integration.
func TestFetchPricesTariffOutageNeverDisables(t *testing.T) {
	a := pricesApp(t)
	now := fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	for i := 0; i < 3*integrations.Threshold; i++ {
		_, err := fetchPricesWith(a, false,
			func(bool) error { return errors.New("tariffs down") },
			func(bool) error { return nil })
		if err == nil {
			t.Fatal("a tariff failure should fail the job")
		}
		*now = now.Add(3 * time.Hour)
	}
	if st := integState(t, a, integrations.EnergiDataService); st.Disabled || st.Failures != 0 {
		t.Fatalf("%+v", st)
	}
	if rows := integrationRows(t, a); len(rows) != 0 {
		t.Fatalf("activity rows: %+v", rows)
	}
}

func TestFetchPricesGateCallsNothing(t *testing.T) {
	calls := 0
	count := func(bool) error { calls++; return nil }

	t.Run("backoff", func(t *testing.T) {
		a := pricesApp(t)
		now := fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
		if _, err := a.Integrations.Failure(integrations.EnergiDataService, errors.New("x"), *now); err != nil {
			t.Fatal(err)
		}
		_, err := fetchPricesWith(a, false, count, count)
		if !errors.Is(err, integrations.ErrBackoff) || !isSkip(err) || calls != 0 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("disabled, also forced", func(t *testing.T) {
		a := pricesApp(t)
		fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
		if _, err := a.Integrations.SetEnabled(integrations.EnergiDataService, false, timeNow()); err != nil {
			t.Fatal(err)
		}
		for _, force := range []bool{false, true} {
			_, err := fetchPricesWith(a, force, count, count)
			if !errors.Is(err, integrations.ErrDisabled) || !isSkip(err) || calls != 0 {
				t.Fatalf("force=%v err=%v calls=%d", force, err, calls)
			}
		}
	})
}

// --- SetIntegration ------------------------------------------------------

func TestSetIntegrationNoOpLogsNothing(t *testing.T) {
	a := integrationApp(t)
	steps := []struct {
		enabled bool
		rows    int
	}{{true, 0}, {false, 1}, {false, 1}, {true, 2}, {true, 2}}
	for i, s := range steps {
		if err := a.SetIntegration(integrations.Solcast, s.enabled); err != nil {
			t.Fatal(err)
		}
		if n := len(integrationRows(t, a)); n != s.rows {
			t.Fatalf("step %d (enabled=%v): %d rows, want %d", i, s.enabled, n, s.rows)
		}
	}
}

func TestSetIntegrationGuards(t *testing.T) {
	if err := (&App{}).SetIntegration(integrations.Solcast, false); err == nil {
		t.Fatal("a nil store must be an error, not a panic")
	}
	if err := integrationApp(t).SetIntegration("nope", true); err == nil {
		t.Fatal("unknown name accepted")
	}
}

func TestIntegrationStatesIsNeverNil(t *testing.T) {
	if st := (&App{}).IntegrationStates(); st == nil || len(st) != 0 {
		t.Fatalf("nil store: %#v", st)
	}
	a := integrationApp(t)
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })
	_ = a.DB.Close()
	if st := a.IntegrationStates(); st == nil || len(st) != 0 {
		t.Fatalf("broken read: %#v", st)
	}
	if !strings.Contains(buf.String(), "integrations:") {
		t.Fatalf("the read error was not logged: %q", buf.String())
	}
}

func TestJobIntegrations(t *testing.T) {
	a := integrationApp(t)
	if _, err := a.Integrations.SetEnabled(integrations.Carnot, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	m := a.JobIntegrations()
	if len(m) != 3 || m["fetch-prices"].Name != integrations.EnergiDataService ||
		m["fetch-solcast"].Name != integrations.Solcast || !m["fetch-carnot"].Disabled {
		t.Fatalf("%+v", m)
	}
}

// --- AI gating -----------------------------------------------------------

func aiGateApp(t *testing.T, srv *httptest.Server) (*App, *planner.Plan) {
	t.Helper()
	a := integrationApp(t)
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.NewService(planner.Config{Location: time.UTC}, ps)
	if a.AIStore, err = ai.NewStore(a.DB); err != nil {
		t.Fatal(err)
	}
	a.AI = ai.New(ai.Config{Provider: "deepseek", APIKey: "k", Model: "m", BaseURL: srv.URL})
	now := time.Now().In(a.Location).Truncate(time.Minute)
	ov := &planner.Override{Kind: "ai", Until: now.Add(3 * time.Hour), CreatedAt: now,
		Blocks: []planner.OverrideBlock{{Start: now, End: now.Add(3 * time.Hour), Mode: "battery_first"}}}
	if err := a.Planner.Store().SaveOverride(ov); err != nil {
		t.Fatal(err)
	}
	p := testPlan()
	p.Slots = []planner.SlotView{{Slot: planner.Slot{Start: p.Start, End: p.Start.Add(30 * time.Minute), Hours: 0.5, Buy: 1.9},
		Mode: planner.BatteryFirst, SOC0: 50, SOC1: 50}}
	return a, p
}

func aiServer(hits *atomic.Int32, status int, content string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if status != http.StatusOK {
			http.Error(w, "upstream down", status)
			return
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, content)
	}))
}

func TestAutomaticReviewSkippedWhenDisabledOrBackingOff(t *testing.T) {
	var hits atomic.Int32
	srv := aiServer(&hits, http.StatusOK, "{}")
	defer srv.Close()

	t.Run("disabled", func(t *testing.T) {
		hits.Store(0)
		a, p := aiGateApp(t, srv)
		if _, err := a.Integrations.SetEnabled(integrations.AI, false, time.Now()); err != nil {
			t.Fatal(err)
		}
		a.refreshActiveAIPlan(p)
		if hits.Load() != 0 {
			t.Fatal("the provider was called while AI is disabled")
		}
		if ov, _ := a.Planner.Store().Override(); ov == nil || ov.Kind != "ai" {
			t.Fatalf("the running AI plan was touched: %+v", ov)
		}
	})
	t.Run("backing off", func(t *testing.T) {
		hits.Store(0)
		a, p := aiGateApp(t, srv)
		if _, err := a.Integrations.Failure(integrations.AI, errors.New("x"), time.Now()); err != nil {
			t.Fatal(err)
		}
		a.refreshActiveAIPlan(p)
		if hits.Load() != 0 {
			t.Fatal("the provider was called inside the backoff window")
		}
		assertFailures(t, a, integrations.AI, 1)
	})
}

func TestAutomaticReviewOutcomeAccounting(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		content      string
		wantFailures int
	}{
		{"provider error counts", http.StatusInternalServerError, "", 1},
		{"unparseable answer does not count", http.StatusOK, "this is not json", 0},
		{"invalid proposal does not count", http.StatusOK, `{"summary":"s","risks":[],"overrides":[{"start":"bogus","end":"bogus","mode":"nope"}],"expected_cost_kr":1}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := aiServer(&hits, c.status, c.content)
			defer srv.Close()
			a, p := aiGateApp(t, srv)
			a.refreshActiveAIPlan(p)
			if hits.Load() != 1 {
				t.Fatalf("%d provider calls, want 1", hits.Load())
			}
			assertFailures(t, a, integrations.AI, c.wantFailures)
			// The running AI plan is kept either way.
			if ov, _ := a.Planner.Store().Override(); ov == nil || ov.Kind != "ai" {
				t.Fatalf("running plan lost: %+v", ov)
			}
		})
	}
}

// A user-started review is gated by "disabled" only: no backoff, not counted.
func TestManualReviewGate(t *testing.T) {
	var hits atomic.Int32
	srv := aiServer(&hits, http.StatusInternalServerError, "")
	defer srv.Close()
	a, p := aiGateApp(t, srv)

	if _, err := a.Integrations.Failure(integrations.AI, errors.New("x"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := a.CheckIntegration(integrations.AI); err != nil {
		t.Fatalf("a manual call is refused inside the backoff window: %v", err)
	}
	if _, err := a.Integrations.SetEnabled(integrations.AI, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartAIReview(p); !errors.Is(err, integrations.ErrDisabled) {
		t.Fatalf("StartAIReview while disabled: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("the provider was called")
	}
}

// --- fail-open -----------------------------------------------------------

// A state that cannot be read must not stop an outside call: it is logged and
// the call goes ahead.
func TestBrokenStateReadFailsOpen(t *testing.T) {
	resetFailOpen(t)
	a := integrationApp(t)
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })
	_ = a.DB.Close()

	if err := a.integrationAllow(integrations.Solcast, time.Now(), false); err != nil {
		t.Fatalf("a broken state read blocked the call: %v", err)
	}
	if a.integrationDisabled(integrations.Solcast, time.Now()) {
		t.Fatal("a broken state read reads as disabled")
	}
	if err := a.CheckIntegration(integrations.AI); err != nil {
		t.Fatalf("CheckIntegration: %v", err)
	}
	if !strings.Contains(buf.String(), "integrations: solcast:") {
		t.Fatalf("the read error was not logged: %q", buf.String())
	}
}

func resetFailOpen(t *testing.T) {
	t.Helper()
	failOpenMu.Lock()
	failOpenLast = map[string]time.Time{}
	failOpenMu.Unlock()
}

// The fail-open log line is written at most once a minute per integration.
func TestFailOpenLogIsRateLimited(t *testing.T) {
	resetFailOpen(t)
	a := integrationApp(t)
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })
	_ = a.DB.Close()

	for i := 0; i < 5; i++ {
		if err := a.integrationAllow(integrations.Solcast, time.Now(), false); err != nil {
			t.Fatal(err)
		}
	}
	_ = a.integrationAllow(integrations.Carnot, time.Now(), false)
	if n := strings.Count(buf.String(), "integrations: solcast:"); n != 1 {
		t.Fatalf("%d solcast lines, want 1: %q", n, buf.String())
	}
	if n := strings.Count(buf.String(), "integrations: carnot:"); n != 1 {
		t.Fatalf("%d carnot lines, want 1 (the limit is per integration): %q", n, buf.String())
	}
	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	resetFailOpen(t)
	if !failOpenDue("ai", t0) || failOpenDue("ai", t0.Add(59*time.Second)) || !failOpenDue("ai", t0.Add(time.Minute)) {
		t.Fatal("window is not one minute")
	}
}

// Ten failed automatic reviews in a row switch AI off; later refreshes make no
// provider call.
func TestAutomaticReviewAutoDisablesAfterThreshold(t *testing.T) {
	var hits atomic.Int32
	srv := aiServer(&hits, http.StatusInternalServerError, "")
	defer srv.Close()
	a, p := aiGateApp(t, srv)
	for i := 0; i < integrations.Threshold; i++ {
		// refreshActiveAIPlan reads the real clock; step past the backoff by hand.
		if _, err := a.DB.Exec(`UPDATE integration_state SET next_attempt = 0 WHERE name = $1`, integrations.AI); err != nil {
			t.Fatal(err)
		}
		a.refreshActiveAIPlan(p)
	}
	if hits.Load() != int32(integrations.Threshold) {
		t.Fatalf("%d provider calls, want %d", hits.Load(), integrations.Threshold)
	}
	if s := integState(t, a, integrations.AI); !s.Disabled || !s.Auto || s.Failures != integrations.Threshold {
		t.Fatalf("AI state: %+v", s)
	}
	if rows := integrationRows(t, a); len(rows) != 1 || rows[0].Action != "disable" {
		t.Fatalf("activity rows: %+v", rows)
	}
	for i := 0; i < 3; i++ {
		a.refreshActiveAIPlan(p)
	}
	if hits.Load() != int32(integrations.Threshold) {
		t.Fatalf("provider called after the auto-disable: %d calls", hits.Load())
	}
	if ov, _ := a.Planner.Store().Override(); ov == nil || ov.Kind != "ai" {
		t.Fatalf("the running AI plan was touched: %+v", ov)
	}
}

// A disabled Carnot is skipped before anything is fetched, also when forced.
func TestFetchCarnotGateWhileDisabled(t *testing.T) {
	a := pricesApp(t)
	fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	if _, err := a.Integrations.SetEnabled(integrations.Carnot, false, timeNow()); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		msg, err := fetchCarnot(a, force)
		if !errors.Is(err, integrations.ErrDisabled) || !isSkip(err) || msg != "" {
			t.Fatalf("force=%v msg=%q err=%v", force, msg, err)
		}
	}
	// Nothing was attempted, so nothing was counted.
	if s := integState(t, a, integrations.Carnot); !s.Disabled || s.Failures != 0 || s.LastError != "" {
		t.Fatalf("state: %+v", s)
	}
}

// The messages Allow returns read as one sentence, not "x: x ...".
func TestAllowMessagesAreNotDoublePrefixed(t *testing.T) {
	a := integrationApp(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	_, _ = a.Integrations.Failure(integrations.Carnot, errors.New("boom"), now)
	err := a.integrationAllow(integrations.Carnot, now, false)
	if err == nil || err.Error() != "integration backing off after 1 failed attempt, next attempt at 12:01" {
		t.Fatalf("%v", err)
	}
	_, _ = a.Integrations.SetEnabled(integrations.Carnot, false, now)
	if err := a.integrationAllow(integrations.Carnot, now, false); err == nil || err.Error() != "integration disabled by the user" {
		t.Fatalf("%v", err)
	}
}
