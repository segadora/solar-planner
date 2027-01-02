package app

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

func (l *liveInv) setLoad(w float64) {
	l.mu.Lock()
	l.vals["total/load_power"] = strconv.FormatFloat(w, 'f', -1, 64)
	l.mu.Unlock()
}

func (l *liveInv) val(topic string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.vals[solar.Inverter+"/"+topic]
}

// capApp is an App with the production guard settings and a manual "charge"
// override, on an inverter that is idle with grid charging switched on.
func capApp(t *testing.T) (*App, *liveInv, planner.Settings) {
	t.Helper()
	clearOfHalfHour(t) // its tests plan the current half hour
	inv := newLiveInv()
	inv.slots[1] = solar.Slot{N: 1, Priority: "Load first", Start: "00:00", End: "23:59"}
	inv.vals[gridChargeTopic] = "Enabled"
	a := openSharedApp(t, newDSN(t), inv)
	set := planner.DefaultSettings()
	set.GuardEnabled, set.AutoControl = true, true
	set.GuardLimitW, set.GuardMarginW, set.GuardChargeFactor = 7500, 500, 1.2
	set.InverterKW, set.MaxChargeRate = 10, 80
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	return a, inv, set
}

func manualCharge(t *testing.T, set planner.Settings, now time.Time) DesiredMode {
	t.Helper()
	d, ok := desiredFromOverride(&planner.Override{Kind: "manual", Mode: "charge"}, set, now)
	if !ok || d.Mode != planner.BatteryFirst || d.BFRate != 80 {
		t.Fatalf("manual charge desired = %+v, ok=%v", d, ok)
	}
	return d
}

// A manual charge override asks for MaxChargeRate (80 %), but the fuse only
// carries 40 % next to a 1.2 kW house load, and nothing at all next to 6.9 kW.
func TestManualChargeIsCappedByTheFuse(t *testing.T) {
	a, inv, set := capApp(t)
	now := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	d := manualCharge(t, set, now)

	inv.setLoad(1200)
	if _, err := a.ApplyMode(d, now); err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_charge_rate"); got != "40" {
		t.Fatalf("charge rate = %q at 1.2 kW load, want 40; writes %v", got, inv.writes)
	}
	if got := inv.val("battery_first_grid_charge"); got != "Enabled" {
		t.Fatalf("grid charge = %q, want Enabled", got)
	}

	// The house load jumps: hold, never a 0 % rate with grid charging on.
	inv.setLoad(6900)
	n := inv.writeCount()
	msg, err := a.ApplyMode(d, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_grid_charge"); got != "Disabled" {
		t.Fatalf("grid charge = %q at 6.9 kW load, want Disabled; writes %v", got, inv.writes[n:])
	}
	if got := inv.val("battery_first_charge_rate"); got == "0" {
		t.Fatal("a 0 % rate must never be written")
	}
	if !strings.Contains(msg, "(hold)") || !strings.Contains(msg, "no room for grid charging") {
		t.Fatalf("decision = %q, want a hold with the reason", msg)
	}
}

// The plan slot's expected load counts too, and the larger of the two wins.
// Same path as apply-plan: Control with an override stored in the database.
func TestControlCapUsesTheLargerOfPlanAndLiveLoad(t *testing.T) {
	a, inv, set := capApp(t)
	// Already charging at 50 %, so the caps below are lowered, not raised
	// (a raise needs headroom; see decideDesired).
	// Control runs at the wall clock: the charging slot covers now.
	half := time.Now().In(a.Location).Truncate(30 * time.Minute)
	inv.slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first",
		Start: half.Format("15:04"), End: half.Add(29 * time.Minute).Format("15:04")}
	inv.vals[solar.Inverter+"/battery_first_charge_rate"] = "50"
	if err := a.Planner.Store().SaveOverride(&planner.Override{Kind: "manual", Mode: "charge",
		Until: time.Now().Add(time.Hour), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	slot := planner.SlotView{Slot: planner.Slot{Load: 3.0}, Mode: planner.BatteryFirst, Charging: true}
	p := &planner.Plan{Settings: set, SOCKnown: true, Slots: []planner.SlotView{slot}}

	inv.setLoad(1200) // plan load 3.0 kW is larger: (7000-3000)/12000 = 33 % → 30
	if _, err := a.Control(p, false); err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_charge_rate"); got != "30" {
		t.Fatalf("charge rate = %q, want 30 (plan load 3 kW); writes %v", got, inv.writes)
	}
	inv.setLoad(4000) // live load 4.0 kW is larger: (7000-4000)/12000 = 25 % → 20
	if _, err := a.Control(p, false); err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_charge_rate"); got != "20" {
		t.Fatalf("charge rate = %q, want 20 (live load 4 kW)", got)
	}
	// Steady load: the floored step means nothing is rewritten.
	inv.setLoad(4100)
	n := inv.writeCount()
	if _, err := a.Control(p, false); err != nil {
		t.Fatal(err)
	}
	if inv.writeCount() != n {
		t.Fatalf("a small load change rewrote settings: %v", inv.writes[n:])
	}
}

// With the guard off nothing is capped.
func TestManualChargeUncappedWithoutGuard(t *testing.T) {
	a, inv, set := capApp(t)
	set.GuardEnabled = false
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	inv.setLoad(6900)
	if _, err := a.ApplyMode(manualCharge(t, set, testNow), testNow); err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_charge_rate"); got != "80" {
		t.Fatalf("charge rate = %q, want 80", got)
	}
}

// hystRun applies the manual charge at successive loads (kW), one minute
// apart, feeding the written settings back through the shared fake inverter.
type hystRun struct {
	t   *testing.T
	a   *App
	inv *liveInv
	d   DesiredMode
	now time.Time
}

func newHystRun(t *testing.T) *hystRun {
	a, inv, set := capApp(t)
	now := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	return &hystRun{t: t, a: a, inv: inv, d: manualCharge(t, set, now), now: now}
}

// at applies the mode with a house load of kW and returns the decision text.
func (h *hystRun) at(kW float64) string {
	h.t.Helper()
	h.inv.setLoad(kW * 1000)
	h.now = h.now.Add(time.Minute)
	msg, err := h.a.ApplyMode(h.d, h.now)
	if err != nil {
		h.t.Fatal(err)
	}
	return msg
}

func (h *hystRun) rateWrites() int {
	h.inv.mu.Lock()
	defer h.inv.mu.Unlock()
	n := 0
	for _, w := range h.inv.writes {
		if strings.HasPrefix(w, solar.Inverter+"/battery_first_charge_rate=") {
			n++
		}
	}
	return n
}

func (h *hystRun) wantRate(want string) {
	h.t.Helper()
	if got := h.inv.val("battery_first_charge_rate"); got != want {
		h.t.Fatalf("charge rate = %q, want %s; writes %v", got, want, h.inv.writes)
	}
}

// A load oscillating ±0.2 kW around the 1.0 kW step (50 % below, 40 % above):
// the downward step is written once and never raised back.
func TestCapHysteresisStopsRateFlapping(t *testing.T) {
	h := newHystRun(t)
	h.at(0.4) // from idle the rate starts at the cap with headroom
	h.wantRate("50")
	base := h.rateWrites()
	h.at(1.2) // above the strict cap: lowered at once
	h.wantRate("40")
	for i := 0; i < 6; i++ {
		h.at(0.8) // strict 50, but only 0.5 kW of headroom would allow it
		h.at(1.2)
	}
	h.wantRate("40")
	if n := h.rateWrites() - base; n != 1 {
		t.Fatalf("the rate was written %d times while the load oscillated, want 1 (the downward step): %v", n, h.inv.writes)
	}
}

// Raising needs the load to be 0.5 kW below the level that allows the step.
func TestCapHysteresisRaisesWithHeadroom(t *testing.T) {
	h := newHystRun(t)
	h.at(1.2)
	h.wantRate("40")
	h.at(0.6) // 0.6 + 0.5 = 1.1 kW still caps at 40
	h.wantRate("40")
	h.at(0.4) // 0.4 + 0.5 = 0.9 kW allows 50
	h.wantRate("50")
	// A rise above the strict cap lowers at once, however recent the raise.
	h.at(2.0)
	h.wantRate("40")
}

// At the 0 boundary (5.8 kW is the last load with a 10 % step) a hold is
// kept until the load has dropped 0.5 kW below it.
func TestCapHysteresisHoldNotLeftEarly(t *testing.T) {
	h := newHystRun(t)
	h.at(5.0)
	h.wantRate("10")
	if got := h.inv.val("battery_first_grid_charge"); got != "Enabled" {
		t.Fatalf("grid charge = %q, want Enabled", got)
	}
	if msg := h.at(6.0); !strings.Contains(msg, "(hold)") || strings.Contains(msg, "until it drops") {
		t.Fatalf("decision = %q, want a plain hold", msg)
	}
	if got := h.inv.val("battery_first_grid_charge"); got != "Disabled" {
		t.Fatalf("grid charge = %q at 6.0 kW, want Disabled", got)
	}
	for _, kW := range []float64{5.7, 5.4} { // the strict cap is 10 again, but not the headroom
		msg := h.at(kW)
		if got := h.inv.val("battery_first_grid_charge"); got != "Disabled" {
			t.Fatalf("grid charge = %q at %.1f kW, want to stay Disabled", got, kW)
		}
		if !strings.Contains(msg, "holding until it drops by 0.5 kW") {
			t.Fatalf("decision at %.1f kW = %q, want the hysteresis note", kW, msg)
		}
	}
	h.at(5.3)
	if got := h.inv.val("battery_first_grid_charge"); got != "Enabled" {
		t.Fatalf("grid charge = %q at 5.3 kW, want Enabled again", got)
	}
	h.wantRate("10")
	// A load oscillating around the threshold doesn't toggle it.
	n := h.inv.writeCount()
	h.at(5.6)
	h.at(5.3)
	h.at(5.7)
	if h.inv.writeCount() != n {
		t.Fatalf("a load near the 0 boundary rewrote settings: %v", h.inv.writes[n:])
	}
}
