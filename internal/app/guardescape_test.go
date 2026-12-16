package app

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// breakableInv is a liveInv whose status read can be made to fail.
type breakableInv struct {
	*liveInv
	broken atomic.Bool
}

func (b *breakableInv) Status() (*solar.Status, error) {
	if b.broken.Load() {
		return nil, errors.New("inverter unreachable")
	}
	return b.liveInv.Status()
}

// dropMetric makes the status carry no total/grid_power any more.
func (l *liveInv) dropMetric(topic string) {
	l.mu.Lock()
	delete(l.vals, topic)
	l.mu.Unlock()
}

func saveSettings(t *testing.T, a *App, mutate func(*planner.Settings)) planner.Settings {
	t.Helper()
	set, err := a.Planner.Store().Settings()
	if err != nil {
		t.Fatal(err)
	}
	mutate(&set)
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	return set
}

// assertCronResumes: the stored trip is gone and a second App on the same
// database (the cron path) can apply the plan again.
func assertCronResumes(t *testing.T, web, cron *App, inv *liveInv, set planner.Settings) {
	t.Helper()
	if st, err := web.Planner.Store().GuardState(); err != nil || st.Tripped {
		t.Fatalf("stored trip = %+v, %v; want cleared", st, err)
	}
	if web.GuardState.Tripped {
		t.Fatal("the in-memory state must be reset too")
	}
	before := inv.writeCount()
	msg, err := cron.Control(chargingPlan(set), false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(msg, "guard is tripped") || inv.writeCount() == before || !inv.slot1().Enabled {
		t.Fatalf("cron must apply the plan again: %q, slot %+v", msg, inv.slot1())
	}
}

// a) a limit of 0 never evaluates to anything, so the trip would be stored forever.
func TestGuardLimitZeroClearsStoredTrip(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	set := saveSettings(t, web, func(s *planner.Settings) { s.GuardLimitW = 0 })
	web.guardCheck(t0.Add(time.Minute))
	assertCronResumes(t, web, cron, inv, set)
	es, err := web.Events.List("guard", 50)
	if err != nil {
		t.Fatal(err)
	}
	if countDetail(es, "guard limit is 0") == 0 {
		t.Fatalf("want a release row naming the reason: %+v", es)
	}

	// A restart with the trip still stored (not cleared by a check yet) also gets out.
	tripBack := saveSettings(t, web, func(s *planner.Settings) { s.GuardLimitW = 7500 })
	_ = tripBack
	tripGuard(t, web, inv, t0.Add(10*time.Minute))
	web2 := openSharedApp(t, path, inv)
	set = saveSettings(t, web2, func(s *planner.Settings) { s.GuardLimitW = 0 })
	web2.guardCheck(t0.Add(20 * time.Minute))
	assertCronResumes(t, web2, cron, inv, set)
}

// b) the inverter status can't be read.
func TestGuardBlindWithFailSafeOffReleases(t *testing.T) {
	path := newDSN(t)
	inv := &breakableInv{liveInv: newLiveInv()}
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	set := saveSettings(t, web, func(s *planner.Settings) { s.GuardFailSafe = false })
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv.liveInv, t0)

	inv.broken.Store(true)
	web.guardCheck(t0.Add(20 * time.Second)) // blind from here
	web.guardCheck(t0.Add(70 * time.Second)) // 50 s
	if !web.guardTripped() {
		t.Fatal("released before 60 s without measurements")
	}
	web.guardCheck(t0.Add(80 * time.Second)) // 60 s
	if web.guardTripped() {
		t.Fatal("a trip must not outlive 60 s of blindness with fail-safe off")
	}
	inv.broken.Store(false)
	assertCronResumes(t, web, cron, inv.liveInv, set)
	es, err := web.Events.List("guard", 50)
	if err != nil {
		t.Fatal(err)
	}
	if countDetail(es, "no measurements for 60 s and fail-safe is off") != 1 {
		t.Fatalf("want one release row with the reason: %+v", es)
	}
}

// A good reading restarts the blindness clock; a restart (no GuardLastAt) still counts.
func TestGuardBlindClockResetsOnGoodReading(t *testing.T) {
	path := newDSN(t)
	inv := &breakableInv{liveInv: newLiveInv()}
	web := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	saveSettings(t, web, func(s *planner.Settings) { s.GuardFailSafe = false })
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv.liveInv, t0)

	inv.broken.Store(true)
	web.guardCheck(t0.Add(20 * time.Second))
	inv.broken.Store(false)
	web.guardCheck(t0.Add(70 * time.Second)) // a good reading (9000 W, still tripped)
	inv.broken.Store(true)
	web.guardCheck(t0.Add(100 * time.Second)) // a new blind period starts here
	web.guardCheck(t0.Add(140 * time.Second)) // only 40 s
	if !web.guardTripped() {
		t.Fatal("the blindness clock must restart after a good reading")
	}
}

// With the fail-safe on nothing changes: blindness holds the trip.
func TestGuardBlindWithFailSafeOnStaysTripped(t *testing.T) {
	path := newDSN(t)
	inv := &breakableInv{liveInv: newLiveInv()}
	web := openSharedApp(t, path, inv)
	guardSettings(t, web, true) // fail-safe is on by default
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv.liveInv, t0)
	inv.broken.Store(true)
	for _, d := range []time.Duration{20, 80, 200} {
		web.guardCheck(t0.Add(d * time.Second))
	}
	if !web.guardTripped() {
		t.Fatal("with the fail-safe on a trip stays while the measurements are missing")
	}
}

// c) the status works but the metric is missing: with the fail-safe on a
// trip stays.
func TestGuardMissingMetricKeepsATripWithFailSafe(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	guardSettings(t, web, true) // fail-safe on by default
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	inv.dropMetric("total/grid_power")
	for _, d := range []time.Duration{20, 80, 200} {
		web.guardCheck(t0.Add(d * time.Second))
	}
	if !web.guardTripped() {
		t.Fatal("with the fail-safe on a trip stays while the metric is missing")
	}
}

// With the fail-safe off a trip doesn't outlive its missing metric.
func TestGuardMissingMetricReleasesATrip(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	set := saveSettings(t, web, func(s *planner.Settings) { s.GuardFailSafe = false })
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	inv.dropMetric("total/grid_power")
	web.guardCheck(t0.Add(20 * time.Second))
	web.guardCheck(t0.Add(60 * time.Second)) // 40 s
	if !web.guardTripped() {
		t.Fatal("released before the metric was missing for 60 s")
	}
	web.guardCheck(t0.Add(80 * time.Second))
	if web.guardTripped() {
		t.Fatal("a trip must not outlive its missing metric")
	}
	assertCronResumes(t, web, cron, inv, set)
	es, err := web.Events.List("guard", 50)
	if err != nil {
		t.Fatal(err)
	}
	if countDetail(es, "guard metric total/grid_power unavailable for 60 s") != 1 {
		t.Fatalf("want one release row with the reason: %+v", es)
	}
}

// A missing metric never starts a trip (local installs have no total/* topics).
func TestGuardMissingMetricNeverTrips(t *testing.T) {
	inv := newLiveInv()
	web := openSharedApp(t, newDSN(t), inv)
	guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	for i := 0; i < 20; i++ {
		web.guardCheck(t0.Add(time.Duration(i) * 10 * time.Second))
	}
	if web.guardTripped() || web.GuardState.Tripped {
		t.Fatal("tripped on a missing metric")
	}
	if n := inv.writeCount(); n != 0 {
		t.Fatalf("wrote %d settings: %v", n, inv.writes)
	}
}

// d) the manual reset.
func TestResetGuard(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	set := saveSettings(t, web, func(s *planner.Settings) { s.GuardCooldownS = 300 })
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)
	if web.GuardState.LastTrip.IsZero() {
		t.Fatal("test setup: the trip must have a time")
	}

	// A check that started before the reset must not store a trip after it.
	gen := web.guardGen

	if err := web.ResetGuard(t0.Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	assertCronResumes(t, web, cron, inv, set)
	if !web.GuardState.LastTrip.IsZero() || web.GuardApplied || web.GuardState.Tripped {
		t.Fatalf("in-memory state after reset: %+v applied=%v", web.GuardState, web.GuardApplied)
	}
	es, err := web.Events.List("guard", 50)
	if err != nil {
		t.Fatal(err)
	}
	if countDetail(es, "guard reset manually") != 1 {
		t.Fatalf("want one reset row: %+v", es)
	}
	web.holdGuard(set, t0.Add(31*time.Second), gen, "stale check")
	if web.guardTripped() {
		t.Fatal("a check from before the reset stored a trip")
	}

	// Still over the limit (9000 W): trips again without waiting for a cooldown.
	t1 := t0.Add(time.Minute)
	web.guardCheck(t1)
	if web.guardTripped() {
		t.Fatal("tripped before the trip delay")
	}
	web.guardCheck(t1.Add(10 * time.Second))
	if !web.guardTripped() || inv.slot1().Enabled {
		t.Fatalf("must re-trip while the load is still too high; slot %+v", inv.slot1())
	}
}

func TestResetGuardFailureChangesNothing(t *testing.T) {
	inv := newLiveInv()
	web := openSharedApp(t, newDSN(t), inv)
	guardSettings(t, web, true)
	tripGuard(t, web, inv, time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC))
	if err := web.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := web.ResetGuard(testNow); err == nil {
		t.Fatal("want the error")
	}
	if !web.GuardState.Tripped {
		t.Fatal("a failed reset must not change the state")
	}
	if !web.guardTripped() {
		t.Fatal("fail closed")
	}
}

// A restarted web process restores the trip and releases through a normal low reading.
func TestRestoredTripReleasesThroughLowReading(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	set := guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	web2 := openSharedApp(t, path, inv)
	inv.setGrid(1000)
	web2.guardCheck(t0.Add(5 * time.Minute))
	if !web2.GuardState.Tripped || !web2.guardTripped() {
		t.Fatal("the restart must restore the trip, not release on the first low reading")
	}
	web2.guardCheck(t0.Add(5*time.Minute + 30*time.Second))
	if !web2.guardTripped() {
		t.Fatal("must wait for the release delay")
	}
	web2.guardCheck(t0.Add(6*time.Minute + 10*time.Second))
	assertCronResumes(t, web2, cron, inv, set)
}

// The cron's "skipped: guard tripped" row is logged once per trip.
func TestControlLogsTheSkipOncePerTrip(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cronA := openSharedApp(t, path, inv)
	cronB := openSharedApp(t, path, inv)
	set := guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	skipped := func() int {
		es, err := cronA.Events.List("control", 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range es {
			if e.Result == "skipped" && strings.Contains(e.Detail, "guard is tripped") {
				n++
			}
		}
		return n
	}

	tripGuard(t, web, inv, t0)
	for _, c := range []*App{cronA, cronB, cronA} {
		msg, err := c.Control(chargingPlan(set), false)
		if err != nil || !strings.Contains(msg, "guard is tripped") {
			t.Fatalf("Control = %q, %v", msg, err)
		}
	}
	if n := skipped(); n != 1 {
		t.Fatalf("three Control calls in one trip logged %d skipped rows, want 1", n)
	}
	// A dry run neither logs nor claims.
	if _, err := cronB.Control(chargingPlan(set), true); err != nil {
		t.Fatal(err)
	}

	inv.setGrid(1000)
	web.guardCheck(t0.Add(20 * time.Second))
	web.guardCheck(t0.Add(90 * time.Second))
	if web.guardTripped() {
		t.Fatal("not released")
	}
	tripGuard(t, web, inv, t0.Add(10*time.Minute))
	for _, c := range []*App{cronB, cronA} {
		if _, err := c.Control(chargingPlan(set), false); err != nil {
			t.Fatal(err)
		}
	}
	if n := skipped(); n != 2 {
		t.Fatalf("a new trip must log one more skipped row; got %d in total", n)
	}
}
