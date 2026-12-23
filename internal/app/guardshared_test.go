package app

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"solar-planner/internal/activity"
	"solar-planner/internal/db"
	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// liveInv is an inverter that remembers what is written to it, slots included
// (fakeInv reports static slots), and that every App in a test shares.
type liveInv struct {
	mu     sync.Mutex
	vals   map[string]string
	slots  map[int]solar.Slot
	writes []string
}

func newLiveInv() *liveInv {
	f := fakeStatus()
	l := &liveInv{vals: map[string]string{}, slots: f.Slots}
	// What the guard's trip finds on the inverter: grid charging in slot 1.
	l.slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "00:00", End: "23:59"}
	return l
}

func (l *liveInv) Set(topic, value string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writes = append(l.writes, topic+"="+value)
	if rest, ok := strings.CutPrefix(topic, solar.Inverter+"/work_mode_slot_"); ok {
		num, field, _ := strings.Cut(rest, "_")
		n, _ := strconv.Atoi(num)
		sl := l.slots[n]
		switch field {
		case "enabled":
			sl.Enabled = value == "true"
		case "priority":
			sl.Priority = value
		case "start":
			sl.Start = value
		case "end":
			sl.End = value
		}
		l.slots[n] = sl
		return nil
	}
	l.vals[topic] = value
	return nil
}

func (l *liveInv) Status() (*solar.Status, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := fakeStatus()
	for n, sl := range l.slots {
		st.Slots[n] = sl
	}
	// Like growatt.Device.Status: every slot is also reported by topic, which
	// is what a verified write reads back.
	for n, sl := range st.Slots {
		st.Values[solar.SlotTopic(n, "enabled")] = strconv.FormatBool(sl.Enabled)
		st.Values[solar.SlotTopic(n, "priority")] = sl.Priority
		st.Values[solar.SlotTopic(n, "start")] = sl.Start
		st.Values[solar.SlotTopic(n, "end")] = sl.End
	}
	for k, v := range l.vals {
		st.Values[k] = v
	}
	return st, nil
}

func (l *liveInv) setGrid(w float64) {
	l.mu.Lock()
	l.vals["total/grid_power"] = strconv.FormatFloat(w, 'f', -1, 64)
	l.mu.Unlock()
}

func (l *liveInv) writeCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.writes)
}

func (l *liveInv) slot1() solar.Slot {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.slots[1]
}

// openSharedApp is one process (web or cron) on the database at dsn.
func openSharedApp(t *testing.T, dsn string, inv inverterAPI) *App {
	t.Helper()
	d, err := db.Connect(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	st, err := planner.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := activity.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return &App{Location: time.UTC, DB: d, Events: ev, inv: inv, sleep: func(time.Duration) {},
		Planner: planner.NewService(planner.Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: stubPrices}, st)}
}

func guardSettings(t *testing.T, a *App, enabled bool) planner.Settings {
	t.Helper()
	set := planner.DefaultSettings()
	set.GuardEnabled, set.AutoControl = enabled, true
	set.GuardCooldownS = 0
	set.GuardAction = "load_first"
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	return set
}

// chargingPlan is the plan the cron job follows: Battery first, charging now.
func chargingPlan(set planner.Settings) *planner.Plan {
	return &planner.Plan{Settings: set, SOCKnown: true, BFRate: 50, BFStop: 90,
		Slots: []planner.SlotView{{Mode: planner.BatteryFirst, Charging: true, Rate: 50, Stop: 90}}}
}

// tripGuard drives the web guard over the limit for the trip delay.
func tripGuard(t *testing.T, web *App, inv *liveInv, t0 time.Time) {
	t.Helper()
	inv.setGrid(9000)
	web.guardCheck(t0)
	if web.guardTripped() {
		t.Fatal("tripped before the trip delay")
	}
	web.guardCheck(t0.Add(10 * time.Second))
	if !web.guardTripped() {
		t.Fatal("not tripped after the trip delay")
	}
}

// The guard runs in the web process, apply-plan in another one. A trip in the
// first must stop the second from re-enabling the charge slot, and its release
// must let the second write again.
func TestGuardTripStopsCronAcrossProcesses(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	set := guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)

	tripGuard(t, web, inv, t0)
	if inv.slot1().Enabled {
		t.Fatalf("the guard's action must switch the charge slot off: %+v", inv.slot1())
	}
	after := inv.writeCount()

	msg, err := cron.Control(chargingPlan(set), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "guard is tripped") {
		t.Fatalf("cron message = %q", msg)
	}
	if n := inv.writeCount(); n != after {
		t.Fatalf("cron wrote %d settings while the guard was tripped: %v", n-after, inv.writes[after:])
	}
	if inv.slot1().Enabled {
		t.Fatal("cron re-enabled the charge slot")
	}
	es, err := cron.Events.List("control", 20)
	if err != nil {
		t.Fatal(err)
	}
	skipped := 0
	for _, e := range es {
		if e.Source == "plan" && e.Result == "skipped" && strings.Contains(e.Detail, "guard is tripped") {
			skipped++
		}
	}
	if skipped != 1 {
		t.Fatalf("want one skipped row from the plan, got %+v", es)
	}
	// Other writers in the cron process are blocked too.
	if _, err := cron.ApplyMode(DesiredMode{Mode: planner.BatteryFirst, Source: "manual", BFRate: 50, BFStop: 90}, t0); err == nil {
		t.Fatal("ApplyMode must refuse while the guard is tripped")
	}
	if n := inv.writeCount(); n != after {
		t.Fatalf("ApplyMode wrote while tripped: %v", inv.writes[after:])
	}

	// Release in the web process: below the release level for the delay.
	inv.setGrid(1000)
	web.guardCheck(t0.Add(20 * time.Second))
	if !web.guardTripped() {
		t.Fatal("released before the release delay")
	}
	web.guardCheck(t0.Add(90 * time.Second))
	if web.guardTripped() {
		t.Fatal("not released after the release delay")
	}
	before := inv.writeCount()
	if _, err := cron.Control(chargingPlan(set), false); err != nil {
		t.Fatal(err)
	}
	if inv.writeCount() == before || !inv.slot1().Enabled {
		t.Fatalf("cron must apply the plan again after the release; slot %+v", inv.slot1())
	}
}

// The state can't be read: nothing may be written.
func TestGuardFailsClosedWhenTheDatabaseIsBroken(t *testing.T) {
	inv := newLiveInv()
	a := openSharedApp(t, newDSN(t), inv)
	set := guardSettings(t, a, true)
	if a.guardTripped() {
		t.Fatal("a fresh database is not tripped")
	}
	if err := a.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if !a.guardTripped() {
		t.Fatal("an unreadable guard state must count as tripped")
	}
	msg, err := a.Control(chargingPlan(set), false)
	if err != nil || !strings.Contains(msg, "guard is tripped") {
		t.Fatalf("Control = %q, %v", msg, err)
	}
	if _, err := a.ApplyMode(DesiredMode{Mode: planner.LoadFirst, Source: "manual"}, testNow); err == nil {
		t.Fatal("ApplyMode must refuse")
	}
	if n := inv.writeCount(); n != 0 {
		t.Fatalf("wrote %d settings with an unreadable guard state: %v", n, inv.writes)
	}
	if !a.GuardStatus().Tripped {
		t.Fatal("the status page must show the fail-closed state")
	}
}

// A web restart must come back tripped and assert the guard's action again,
// then release through the normal delay.
func TestGuardRestartRestoresTrip(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)
	stored, err := web.Planner.Store().GuardState()
	if err != nil || !stored.Tripped || !stored.Since.Equal(t0.Add(10*time.Second)) {
		t.Fatalf("stored state = %+v, %v", stored, err)
	}

	// The process restarts; something switched the slot back on meanwhile.
	web2 := openSharedApp(t, path, inv)
	if err := inv.Set(solar.SlotTopic(1, "enabled"), "true"); err != nil {
		t.Fatal(err)
	}
	if web2.GuardState.Tripped {
		t.Fatal("a new process starts with an empty in-memory state")
	}
	inv.setGrid(7000) // between release and limit
	web2.guardCheck(t0.Add(5 * time.Minute))
	if !web2.GuardState.Tripped || !web2.GuardApplied {
		t.Fatalf("restored state: tripped=%v applied=%v", web2.GuardState.Tripped, web2.GuardApplied)
	}
	if !web2.GuardState.LastTrip.Equal(stored.Since) {
		t.Fatalf("LastTrip = %v, want the stored %v", web2.GuardState.LastTrip, stored.Since)
	}
	if inv.slot1().Enabled {
		t.Fatal("the restarted guard must assert its action again")
	}
	if !web2.guardTripped() {
		t.Fatal("still tripped in the database")
	}

	inv.setGrid(1000)
	web2.guardCheck(t0.Add(6 * time.Minute))
	if !web2.guardTripped() {
		t.Fatal("must wait for the release delay")
	}
	web2.guardCheck(t0.Add(8 * time.Minute))
	if web2.guardTripped() {
		t.Fatal("must release after the release delay")
	}
}

// A trip stored while the guard is disabled would never be released.
func TestGuardDisabledClearsStoredTrip(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	tripGuard(t, web, inv, time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC))

	web2 := openSharedApp(t, path, inv)
	guardSettings(t, web2, false)
	web2.guardCheck(time.Date(2026, 11, 18, 3, 0, 0, 0, time.UTC))
	if web2.guardTripped() || web2.GuardState.Tripped {
		t.Fatal("a disabled guard must clear the stored trip")
	}
}

// While tripped the guard undoes an outside write on its next check, and still
// logs the trip once.
func TestGuardReassertsItsAction(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	// Quiet ticks write nothing.
	inv.setGrid(7000)
	before := inv.writeCount()
	web.guardCheck(t0.Add(20 * time.Second))
	web.guardCheck(t0.Add(30 * time.Second))
	if n := inv.writeCount(); n != before {
		t.Fatalf("an unchanged inverter was written to: %v", inv.writes[before:])
	}

	// A cron apply that passed its check just before the trip lands.
	if err := inv.Set(solar.SlotTopic(1, "enabled"), "true"); err != nil {
		t.Fatal(err)
	}
	web.guardCheck(t0.Add(40 * time.Second))
	if inv.slot1().Enabled {
		t.Fatal("the guard must undo the slot being switched back on")
	}

	es, err := web.Events.List("guard", 50)
	if err != nil {
		t.Fatal(err)
	}
	if n := countDetail(es, "guard tripped"); n != 1 {
		t.Fatalf("want the trip logged once, got %d: %+v", n, es)
	}
}
