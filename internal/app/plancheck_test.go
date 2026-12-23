package app

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

// The drift check is what turns a plan built at fixed times into one that still fits the
// battery, so the three outcomes are pinned: inside the limit nothing happens,
// outside it the plan is rebuilt, and a plan with no battery level behind it is
// always rebuilt.
func TestPlanCheckDecides(t *testing.T) {
	set := planner.DefaultSettings()
	cases := []struct {
		name     string
		measured float64
		planned  float64
		known    bool
		rebuild  bool
	}{
		{name: "on track", measured: 46, planned: 46, known: true},
		{name: "inside the limit", measured: 54, planned: 46, known: true},
		{name: "above the limit", measured: 57, planned: 46, known: true, rebuild: true},
		{name: "below the limit", measured: 35, planned: 46, known: true, rebuild: true},
		{name: "planned without a reading", measured: 50, planned: 50, known: false, rebuild: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &planner.Plan{SOC: c.planned, SOCKnown: c.known}
			reason, rebuild := planCheck(c.measured, p, set)
			if rebuild != c.rebuild {
				t.Fatalf("rebuild = %v, want %v (%s)", rebuild, c.rebuild, reason)
			}
			if reason == "" {
				t.Fatal("every outcome needs a reason for the log")
			}
			if !c.rebuild && !strings.Contains(reason, "planned") {
				t.Fatalf("reason = %q, want the two levels", reason)
			}
		})
	}

	// The limit the user saves now is the one used, not the plan's own copy.
	set.SOCDriftPct = 25
	p := &planner.Plan{SOC: 46, SOCKnown: true}
	if _, rebuild := planCheck(60, p, set); rebuild {
		t.Fatal("14 points inside a 25 point limit must not rebuild")
	}
}

// stubPrices is the cheapest possible price series: a fixed 30 min grid over the
// window asked for, so the planner can build without an API.
func stubPrices(from, to time.Time) ([]prices.Price, error) {
	var out []prices.Price
	for t := from; t.Before(to); t = t.Add(30 * time.Minute) {
		out = append(out, prices.Price{Start: t, End: t.Add(30 * time.Minute), Spot: 0.7, Total: 1.5})
	}
	return out, nil
}

// A first boot has no stored plan, and a plan whose half hours have run out is
// just as useless: CurrentPlan must build one and keep it, or every render path
// (page, control, AI review) would have nothing to follow.
func TestCurrentPlanBuildsAndStoresWhenMissing(t *testing.T) {
	a := lockTestApp(t)
	a.Planner = planner.NewService(planner.Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: stubPrices}, a.Planner.Store())

	if doc, _ := a.Planner.Store().PlanDoc(); doc != nil {
		t.Fatal("the test starts with a stored plan; it should not")
	}
	p, err := a.CurrentPlan()
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || len(p.Slots) == 0 {
		t.Fatalf("plan = %+v, want half hours", p)
	}
	doc, err := a.Planner.Store().PlanDoc()
	if err != nil {
		t.Fatal(err)
	}
	if doc == nil {
		t.Fatal("CurrentPlan built a plan but did not store it")
	}

	// A stored plan that still has half hours ahead is rendered as it is: the
	// decisions are not recomputed from a newer battery level.
	first, err := a.Planner.Store().PlanDoc()
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.CurrentPlan()
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Planner.Store().PlanDoc()
	if err != nil {
		t.Fatal(err)
	}
	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("a second call replaced the stored plan (%v → %v)", first.CreatedAt, second.CreatedAt)
	}
	if again.SOC < 0 || again.SOC > 100 {
		t.Fatalf("rendered SOC = %v", again.SOC)
	}

	// Once it has run out, the next call builds a new one and replaces it.
	old := &planner.Doc{CreatedAt: time.Now().Add(-48 * time.Hour), SOC: 30, SOCKnown: true,
		Start: time.Now().Add(-48 * time.Hour), End: time.Now().Add(-47 * time.Hour)}
	if err := a.Planner.Store().SavePlanDoc(old); err != nil {
		t.Fatal(err)
	}
	fresh, err := a.CurrentPlan()
	if err != nil {
		t.Fatal(err)
	}
	if fresh.SOC != old.SOC {
		// The stub has no battery behind it either way; the point is that a new
		// plan was made rather than the expired one rendered.
		t.Logf("fresh plan SOC = %.0f (expired one had %.0f)", fresh.SOC, old.SOC)
	}
	if doc, _ := a.Planner.Store().PlanDoc(); doc == nil || !doc.Covers(time.Now()) {
		t.Fatal("the expired plan was not replaced by one that covers now")
	}
}

// Bug: the drift limit was rendered in the automatic-control card, whose form
// only reads auto_control and control_slot, so the value was dropped on save.
func TestPlannerSettingsFormReadsDriftPct(t *testing.T) {
	f := url.Values{}
	for k, v := range map[string]string{
		"battery_kwh": "25", "inverter_kw": "10", "max_charge_rate": "60",
		"max_stop_charge": "95", "min_soc": "15", "round_trip_eff": "90",
		"sell_fee":  "0.05",
		"load_days": "14", "default_load_kw": "0.6",
		"guard_limit_w": "7500", "guard_release_w": "3000",
		"guard_trip_delay_s": "5", "guard_release_delay_s": "30",
		"guard_max_amps": "25", "guard_voltage": "230", "guard_phases": "3",
		"guard_cooldown_s": "60", "guard_metric": "grid", "guard_action": "load_first",
		"soc_drift_pct": "18", "guard_charge_factor": "1.2", "guard_margin_w": "500",
	} {
		f.Set(k, v)
	}
	f.Set("soc_drift_pct", "18")
	f.Set("full_charge", "on")
	st, err := planner.FromForm(f, planner.DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if st.SOCDriftPct != 18 {
		t.Fatalf("soc_drift_pct = %v, want 18: the form drops the new field", st.SOCDriftPct)
	}
	if !st.FullCharge {
		t.Fatalf("full_charge = %v, want on: the form drops the new field", st.FullCharge)
	}
	f.Set("full_charge", "off")
	f.Set("full_charge_from", "3:30")
	st, err = planner.FromForm(f, planner.DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if st.FullCharge {
		t.Fatalf("full_charge = %v, want off", st.FullCharge)
	}
	if st.FullChargeFrom != "03:30" {
		t.Fatalf("full_charge_from = %q, want 03:30", st.FullChargeFrom)
	}
	// Forms from before the field, and with the fields that are gone, keep
	// working.
	f.Del("full_charge_from")
	f.Set("switch_cost", "1")
	f.Set("fast_rate", "on")
	f.Set("wear_cost", "0.1")
	f.Set("grid_first_rate", "50")
	f.Set("grid_first_stop", "20")
	if again, err := planner.FromForm(f, st); err != nil || again.FullChargeFrom != "03:30" {
		t.Fatalf("form without the field: %q, %v; want the saved 03:30", again.FullChargeFrom, err)
	}
	f.Set("full_charge_from", "late")
	if _, err := planner.FromForm(f, st); err == nil {
		t.Fatal("a full_charge_from that is no time was accepted")
	}
}
