package app

import (
	"net/http"
	"net/http/httptest"
	"solar-planner/internal/dbtest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"solar-planner/internal/activity"
	"solar-planner/internal/forecast"
	"solar-planner/internal/integrations"
	"solar-planner/internal/jobs"
)

func integrationApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	a := &App{DB: d, Location: time.UTC}
	var err error
	if a.Integrations, err = integrations.NewStore(d); err != nil {
		t.Fatal(err)
	}
	if a.Events, err = activity.NewStore(d); err != nil {
		t.Fatal(err)
	}
	if a.Jobs, err = jobs.NewStore(d); err != nil {
		t.Fatal(err)
	}
	return a
}

func solcastApp(t *testing.T, key string, refresh time.Duration) *App {
	t.Helper()
	a := integrationApp(t)
	fs, err := forecast.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Forecast = forecast.NewService(forecast.Config{APIKey: key, ResourceID: "site", Refresh: refresh,
		DailyLimit: 1000, Hours: 1, Location: time.UTC}, fs)
	return a
}

func fakeClock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	now := at
	old := timeNow
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = old })
	return &now
}

func integrationRows(t *testing.T, a *App) []activity.Event {
	t.Helper()
	es, err := a.Events.List("integration", 50)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// A Solcast outage driven through the real fetch path: backoff between
// attempts, the 10th failure disables it with one activity row, and later
// runs are skipped without touching the network.
func TestSolcastOutageAutoDisables(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/forecasts") {
			hits.Add(1)
		}
		http.Error(w, "<html><title>502 Bad Gateway</title></html>", http.StatusBadGateway)
	}))
	defer srv.Close()
	defer forecast.SetSolcastBaseURL(srv.URL)()

	a := solcastApp(t, "k", 0)
	now := fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))

	for i := 1; i <= integrations.Threshold; i++ {
		a.RunJob("fetch-solcast", "test", false)
		if got := int(hits.Load()); got != i {
			t.Fatalf("run %d: %d forecast calls", i, got)
		}
		if i < integrations.Threshold {
			// Inside the backoff window: skipped, no request.
			*now = now.Add(backoffPlus(i) / 2)
			if _, err := fetchSolcast(a, false); !isSkip(err) {
				t.Fatalf("run %d inside the window: %v", i, err)
			}
			if int(hits.Load()) != i {
				t.Fatalf("run %d: a call was made inside the backoff window", i)
			}
			*now = now.Add(backoffPlus(i))
		}
	}
	rows := integrationRows(t, a)
	if len(rows) != 1 || rows[0].Source != "solcast" || rows[0].Result != "error" ||
		rows[0].Detail != "Solcast disabled after 10 failed attempts in a row: "+rows[0].Error {
		t.Fatalf("activity rows: %+v", rows)
	}
	if n := utf8.RuneCountInString(rows[0].Error); n == 0 || n > integrations.MaxErrorLen {
		t.Fatalf("error text %q", rows[0].Error)
	}

	// Disabled: skipped, even when forced, and nothing is requested.
	*now = now.Add(24 * time.Hour)
	for _, force := range []bool{false, true} {
		_, err := fetchSolcast(a, force)
		if !isSkip(err) || err == nil {
			t.Fatalf("disabled run (force=%v): %v", force, err)
		}
	}
	if !a.RunJob("fetch-solcast", "test", false) {
		t.Fatal("a skipped run was recorded as failed")
	}
	h, err := a.Jobs.Health(time.Now())
	if err != nil || h["fetch-solcast"].Last.Status != jobs.Skipped {
		t.Fatalf("health %+v %v", h["fetch-solcast"], err)
	}
	if int(hits.Load()) != integrations.Threshold {
		t.Fatalf("%d calls, want %d", hits.Load(), integrations.Threshold)
	}
	if n := len(integrationRows(t, a)); n != 1 {
		t.Fatalf("%d integration rows after the skips, want 1", n)
	}

	// Enabling again clears it and the next run calls out again.
	if err := a.SetIntegration(integrations.Solcast, true); err != nil {
		t.Fatal(err)
	}
	_, _ = fetchSolcast(a, false)
	if int(hits.Load()) != integrations.Threshold+1 {
		t.Fatalf("no call after enabling again: %d", hits.Load())
	}
}

// backoffPlus is the wait after the n-th failure, as the store computes it.
func backoffPlus(n int) time.Duration { return integrations.Backoff(n) + time.Second }

func TestFreshAndNotConfiguredDoNotCount(t *testing.T) {
	// Not configured: any number of runs leaves the state alone.
	a := solcastApp(t, "", time.Hour)
	fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	for i := 0; i < 15; i++ {
		if _, err := fetchSolcast(a, true); !isSkip(err) {
			t.Fatalf("not configured: %v", err)
		}
	}
	assertFailures(t, a, integrations.Solcast, 0)

	// Fresh cache: one real failure, then a skip that neither counts nor resets.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/forecasts") { // not the free site lookup
			hits.Add(1)
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()
	defer forecast.SetSolcastBaseURL(srv.URL)()
	a = solcastApp(t, "k", time.Hour)
	now := fakeClock(t, time.Now())
	if _, err := fetchSolcast(a, false); err == nil || isSkip(err) {
		t.Fatalf("first run: %v", err)
	}
	assertFailures(t, a, integrations.Solcast, 1)
	before := hits.Load()
	*now = now.Add(5 * time.Minute) // past the backoff, inside the 1 h cache window
	if _, err := fetchSolcast(a, false); !isSkip(err) {
		t.Fatalf("fresh cache: %v", err)
	}
	if hits.Load() != before {
		t.Fatal("the fresh-cache skip made a request")
	}
	assertFailures(t, a, integrations.Solcast, 1)
}

// integState looks an integration up by name.
func integState(t *testing.T, a *App, name string) integrations.State {
	t.Helper()
	for _, s := range a.IntegrationStates() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("%s not listed", name)
	return integrations.State{}
}

func assertFailures(t *testing.T, a *App, name string, want int) {
	t.Helper()
	if s := integState(t, a, name); s.Failures != want {
		t.Fatalf("%s failures = %d, want %d", name, s.Failures, want)
	}
}

// A Solcast 429 goes through the real fetch path: the run that got it is
// recorded as failed but does not count towards auto-disable, and the next
// run that UTC day is a skip without a request.
func TestSolcastRateLimitIsNotCounted(t *testing.T) {
	var hits atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusBadGateway)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/forecasts") {
			hits.Add(1)
		}
		http.Error(w, `{"response_status":{"error_code":"TooManyRequests"}}`, int(status.Load()))
	}))
	defer srv.Close()
	defer forecast.SetSolcastBaseURL(srv.URL)()

	a := solcastApp(t, "k", 0)
	now := fakeClock(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))

	if a.RunJob("fetch-solcast", "test", false) {
		t.Fatal("a 502 was recorded as ok")
	}
	assertFailures(t, a, integrations.Solcast, 1)

	status.Store(http.StatusTooManyRequests)
	*now = now.Add(backoffPlus(1))
	if a.RunJob("fetch-solcast", "test", false) {
		t.Fatal("a 429 was recorded as ok")
	}
	assertFailures(t, a, integrations.Solcast, 1) // neither counted nor reset

	*now = now.Add(3 * time.Hour)
	if !a.RunJob("fetch-solcast", "test", true) {
		t.Fatal("the run after a 429 was recorded as failed")
	}
	h, err := a.Jobs.Health(time.Now())
	if err != nil || h["fetch-solcast"].Last.Status != jobs.Skipped {
		t.Fatalf("health %+v %v", h["fetch-solcast"], err)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("%d forecast calls, want 2", n)
	}
	assertFailures(t, a, integrations.Solcast, 1)
}
