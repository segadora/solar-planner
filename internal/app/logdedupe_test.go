package app

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/activity"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
	"solar-planner/internal/zaptec"
)

// flakyInv fails every call with an error text that keeps changing.
type flakyInv struct {
	fail bool
	n    int
	fakeInv
}

func (f *flakyInv) err() error {
	f.n++
	if f.n%2 == 0 {
		return fmt.Errorf("dial tcp: lookup inverter.local: attempt %d", f.n)
	}
	return fmt.Errorf("context deadline exceeded (attempt %d)", f.n)
}

func (f *flakyInv) Set(topic, value string) error {
	if f.fail {
		return f.err()
	}
	return f.fakeInv.Set(topic, value)
}

func (f *flakyInv) Status() (*solar.Status, error) {
	if f.fail {
		return nil, f.err()
	}
	return f.fakeInv.Status()
}

func eventsOf(t *testing.T, a *App, kind string) []activity.Event {
	t.Helper()
	es, err := a.Events.List(kind, 100)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func countDetail(es []activity.Event, sub string) int {
	n := 0
	for _, e := range es {
		if strings.Contains(e.Detail, sub) {
			n++
		}
	}
	return n
}

func TestGuardFailureStreakLoggedOnce(t *testing.T) {
	inv := &flakyInv{fail: true, fakeInv: fakeInv{vals: map[string]string{}}}
	a := lockTestApp(t)
	var err error
	if a.Events, err = activity.NewStore(a.DB); err != nil {
		t.Fatal(err)
	}
	a.inv, a.sleep = inv, func(time.Duration) {}
	set := planner.DefaultSettings()
	now := testNow

	for i := 0; i < 20; i++ {
		a.applyGuardAction(set, now, 0, "measurements stale")
		now = now.Add(10 * time.Second)
	}
	if es := eventsOf(t, a, "guard"); len(es) != 1 || es[0].Result != "error" {
		t.Fatalf("want exactly one failure row, got %+v", es)
	}

	now = now.Add(10 * time.Minute)
	a.applyGuardAction(set, now, 0, "measurements stale")
	a.applyGuardAction(set, now.Add(10*time.Second), 0, "measurements stale")
	es := eventsOf(t, a, "guard")
	if len(es) != 2 || countDetail(es, "still failing after 21 attempts") != 1 {
		t.Fatalf("want one reminder, got %+v", es)
	}

	inv.fail = false
	a.applyGuardAction(set, now.Add(20*time.Second), 0, "retrying")
	es = eventsOf(t, a, "guard")
	if len(es) != 3 || countDetail(es, "applied after 22 failed attempts") != 1 {
		t.Fatalf("want one recovery row, got %+v", es)
	}

	// Released: a new failure streak logs again.
	a.releaseGuard(set, now, "test")
	inv.fail = true
	a.applyGuardAction(set, now.Add(time.Minute), 0, "again")
	a.applyGuardAction(set, now.Add(70*time.Second), 0, "again")
	if es = eventsOf(t, a, "guard"); countDetail(es, "guard tripped (again)") != 1 {
		t.Fatalf("new streak not logged: %+v", es)
	}
}

func zaptecApp(t *testing.T, mode *atomic.Int32, online, fail *atomic.Bool, failN *atomic.Int32) *App {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			_, _ = fmt.Fprint(w, `{"access_token":"tok","expires_in":86400}`)
			return
		}
		if fail.Load() {
			// The status code varies, so the error text does too.
			w.WriteHeader(500 + int(failN.Add(1)%3))
			return
		}
		_, _ = fmt.Fprintf(w, `{"pages":1,"data":[{"id":"c1","name":"Garage","operatingMode":%d,"isOnline":%t}]}`,
			mode.Load(), online.Load())
	}))
	t.Cleanup(srv.Close)
	a := lockTestApp(t)
	var err error
	if a.Events, err = activity.NewStore(a.DB); err != nil {
		t.Fatal(err)
	}
	a.Chargers = zaptecChargers(srv.URL)
	return a
}

func TestCarLogsConnectionAndChargers(t *testing.T) {
	var mode, failN atomic.Int32
	var online, fail atomic.Bool
	mode.Store(zaptec.ModeRequesting)
	online.Store(true)
	a := zaptecApp(t, &mode, &online, &fail, &failN)
	now := testNow
	poll := func() {
		a.carCheck(t.Context(), now)
		now = now.Add(30 * time.Second)
	}
	rows := func() []activity.Event { return eventsOf(t, a, "car") }

	poll() // first successful poll: the charger list, and the plug-in line
	es := rows()
	if len(es) != 2 || es[1].Action != "charger" || es[1].Detail != "Charger connected: Garage (connected, waiting, online)" || es[0].Detail != "car connected (Garage)" {
		t.Fatalf("first poll: %+v", es)
	}
	poll()
	if len(rows()) != 2 {
		t.Fatalf("unchanged poll logged: %+v", rows())
	}

	mode.Store(zaptec.ModeCharging)
	poll()
	es = rows()
	// Newest first: the apply error (no inverter set up), the charging
	// start, and the charger's mode change.
	if len(es) != 5 || es[2].Detail != "Garage: connected, waiting -> charging" || es[1].Detail != "car started charging (Garage); battery held" {
		t.Fatalf("mode change: %+v", es)
	}
	online.Store(false)
	poll()
	if es = rows(); es[0].Detail != "Garage: went offline" {
		t.Fatalf("offline: %+v", es)
	}
	online.Store(true)
	poll()

	n := len(rows())
	fail.Store(true)
	for i := 0; i < 10; i++ {
		poll()
	}
	es = rows()
	if len(es) != n+1 || es[0].Action != "connection" || es[0].Detail != "Charger unreachable" || es[0].Error == "" {
		t.Fatalf("unreachable: %+v", es)
	}
	now = now.Add(31 * time.Minute)
	poll()
	// The 31-min gap also releases the stale car state and logs the apply
	// streak's 10-minute reminder.
	if es = rows(); len(es) != n+4 || !strings.Contains(es[2].Detail, "still unreachable after 11 polls") {
		t.Fatalf("reminder: %+v", es)
	}
	fail.Store(false)
	poll()
	es = rows()
	// The restored poll also restarts the (still charging) car: start and
	// apply events on top of the connection-restored line.
	if len(es) != n+7 || !strings.Contains(es[2].Detail, "connection restored after") || !strings.Contains(es[2].Detail, "11 failed polls") {
		t.Fatalf("restored: %+v", es)
	}
	poll()
	if len(rows()) != n+7 {
		t.Fatalf("recovered poll logged again: %+v", rows())
	}
	for _, e := range rows() {
		if strings.Contains(e.Detail+e.Error, "secret-pw") {
			t.Fatalf("password logged: %+v", e)
		}
	}
}

func TestCarApplyFailureStreak(t *testing.T) {
	a := lockTestApp(t)
	var err error
	if a.Events, err = activity.NewStore(a.DB); err != nil {
		t.Fatal(err)
	}
	now := testNow
	for i := 0; i < 20; i++ {
		a.logCarResume(now, "", errors.New(strings.Repeat("e", i+1)))
		now = now.Add(30 * time.Second)
	}
	if es := eventsOf(t, a, "car"); len(es) != 1 {
		t.Fatalf("want one row, got %+v", es)
	}
	now = now.Add(10 * time.Minute)
	a.logCarResume(now, "", errors.New("still"))
	if es := eventsOf(t, a, "car"); len(es) != 2 || countDetail(es, "still failing after 21 attempts") != 1 {
		t.Fatalf("reminder: %+v", es)
	}
	a.logCarResume(now.Add(30*time.Second), "Load first", nil)
	if es := eventsOf(t, a, "car"); len(es) != 3 || countDetail(es, "applied after 21 failed attempts: Load first") != 1 {
		t.Fatalf("recovery: %+v", es)
	}
}
