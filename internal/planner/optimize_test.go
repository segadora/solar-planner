package planner

import (
	"math"
	"testing"
	"time"
)

// A cheap night followed by an expensive day with a low battery should
// charge from the grid at night and run Load first in the day.
func TestChargesOnCheapNight(t *testing.T) {
	st := DefaultSettings()
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 48; i++ {
		buy := 3.0
		if i < 10 { // 00:00–05:00
			buy = 0.8
		}
		slots = append(slots, Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
	}
	r := optimize(st, slots, 15, LoadFirst)
	if r.ChargeRate == 0 || r.StopCharge == 0 {
		t.Fatalf("expected grid charging, got rate %v stop %v", r.ChargeRate, r.StopCharge)
	}
	for i := 12; i < 48; i++ {
		if r.Modes[i] == BatteryFirst && r.Steps[i].Import > 0.6 {
			t.Errorf("slot %d: charging from grid at the expensive price", i)
		}
	}
	if r.Objective >= r.Baseline {
		t.Errorf("plan (%.2f) should beat Load first only (%.2f)", r.Objective, r.Baseline)
	}
	t.Logf("rate %v%% stop %v%% cost %.2f baseline %.2f", r.ChargeRate, r.StopCharge, r.Cost, r.Baseline)
	for i, m := range r.Modes[:12] {
		t.Logf("%02d %v imp %.2f soc %.0f%%", i, m, r.Steps[i].Import, r.Steps[i].E1/st.BatteryKWh*100)
	}
}

// MaxChargeRate must cap every candidate, including the below-20 % edge.
func TestMaxChargeRateCapsPlan(t *testing.T) {
	for _, max := range []float64{60, 15} {
		st := DefaultSettings()
		st.MaxChargeRate = max
		start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
		var slots []Slot
		for i := 0; i < 48; i++ {
			buy := 3.0
			if i < 10 {
				buy = 0.8
			}
			slots = append(slots, Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
				Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
		}
		r := optimize(st, slots, 15, LoadFirst)
		if r.ChargeRate > max || r.BFRate > max {
			t.Fatalf("max %.0f: got charge rate %.0f / BF rate %.0f", max, r.ChargeRate, r.BFRate)
		}
	}
}

// MaxStopCharge must cap the suggested stop level.
func TestMaxStopChargeCapsPlan(t *testing.T) {
	st := DefaultSettings()
	st.MaxStopCharge = 90
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 48; i++ {
		buy := 3.0
		if i < 10 {
			buy = 0.8
		}
		slots = append(slots, Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
	}
	r := optimize(st, slots, 15, LoadFirst)
	if r.StopCharge > 90 || r.BFStop > 90 {
		t.Fatalf("max stop 90: got stop %.0f / BF stop %.0f", r.StopCharge, r.BFStop)
	}
}

// Daily full charge with automatic timing: on each fully covered day the
// plan must touch 100 %, and it picks the cheapest way — here the cheap
// night hours. MaxStopCharge stays the cap for the rest of the day.
func TestFullChargeTouchesFullOnceADay(t *testing.T) {
	st := DefaultSettings()
	st.MaxStopCharge = 80
	st.FullCharge = true
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 96; i++ { // two full days
		buy := 3.0
		if i%48 < 12 { // 00:00–06:00 cheap on both days
			buy = 0.8
		}
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		slots = append(slots, Slot{Start: s, End: s.Add(30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
	}
	r := optimize(st, slots, 15, LoadFirst)
	if r.StopCharge != 100 || r.BFStop != 100 {
		t.Fatalf("full charge wants stop 100, got stop %.0f / BF stop %.0f", r.StopCharge, r.BFStop)
	}
	for day := 0; day < 2; day++ {
		cheap, touched := false, false
		for i := day * 48; i < (day+1)*48; i++ {
			if r.Steps[i].E1 >= st.BatteryKWh-1e-6 {
				touched = true
				if slots[i].Buy <= 1 {
					cheap = true
				}
			}
		}
		if !touched {
			t.Fatalf("day %d: the battery never reached 100 %%", day)
		}
		if !cheap {
			t.Fatalf("day %d: the battery was never full in the cheap hours", day)
		}
	}
}

// fullChargeDay is a plan from the given time to midnight: cheap from the
// start for two hours, expensive after.
func fullChargeDay(st Settings, from time.Time) []Slot {
	var slots []Slot
	for i, s := 0, from; s.Day() == from.Day(); i, s = i+1, s.Add(30*time.Minute) {
		buy := 3.0
		if i < 4 {
			buy = 0.8
		}
		slots = append(slots, Slot{Start: s, End: s.Add(30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
	}
	return slots
}

func touchesFull(st Settings, r Result) bool {
	for _, s := range r.Steps {
		if s.E1 >= st.BatteryKWh-1e-6 {
			return true
		}
	}
	return false
}

// A replan that starts mid-day keeps the day's full charge: the plan-check
// replan at 02:52 used to drop it because the day was not covered from
// midnight, and the battery stayed at 48 %.
func TestFullChargeKeptByAMidDayReplan(t *testing.T) {
	st := DefaultSettings()
	st.MaxStopCharge = 80
	st.FullCharge = true
	slots := fullChargeDay(st, time.Date(2026, 11, 28, 2, 30, 0, 0, time.UTC))
	r := optimizeFull(st, slots, 48, BatteryFirst, false)
	if !touchesFull(st, r) {
		t.Fatal("the replan dropped today's full charge")
	}
	if r.StopCharge != 100 {
		t.Fatalf("stop charge %.0f, want 100", r.StopCharge)
	}
	for i := 4; i < len(slots); i++ {
		if r.Steps[i].E1 >= st.BatteryKWh-1e-6 && r.Steps[i-1].E1 < st.BatteryKWh-1e-6 {
			t.Fatalf("slot %d: reached 100 %% in the expensive hours, not the cheap ones", i)
		}
	}
}

// Once the battery has been full today, a later plan asks for no second
// full charge that day.
func TestFullChargeDoneTodayIsNotRepeated(t *testing.T) {
	st := DefaultSettings()
	st.MaxStopCharge = 80
	st.FullCharge = true
	slots := fullChargeDay(st, time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))
	if r := optimizeFull(st, slots, 15, LoadFirst, true); touchesFull(st, r) {
		t.Fatal("charged to 100 % again although the battery was full today")
	}
}

// A full charge that cannot be reached before midnight is excused rather
// than chased with expensive energy.
func TestFullChargeOutOfReachIsExcused(t *testing.T) {
	st := DefaultSettings()
	st.MaxStopCharge = 80
	st.FullCharge = true
	slots := fullChargeDay(st, time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC))
	if !firstDayExcused(st, slots, 15, false) {
		t.Fatal("1 h cannot charge 15 → 100 %, the day should be excused")
	}
	r := optimizeFull(st, slots, 15, LoadFirst, false)
	for i, s := range r.Steps {
		if s.Charge > 0.01 && slots[i].Buy > 1 {
			t.Fatalf("slot %d: charges at %.1f kr for an unreachable full charge", i, slots[i].Buy)
		}
	}
}

// A last day the plan stops before midnight is still excused.
func TestFullChargeExcusedWhenThePlanEndsMidDay(t *testing.T) {
	st := DefaultSettings()
	st.MaxStopCharge = 80
	st.FullCharge = true
	start := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 36; i++ { // 12:00 → 06:00 the next day
		buy := 3.0
		if i >= 24 { // the night is cheap
			buy = 0.8
		}
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		slots = append(slots, Slot{Start: s, End: s.Add(30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
	}
	// Today was already full; tomorrow ends past the horizon.
	if r := optimizeFull(st, slots, 15, LoadFirst, true); touchesFull(st, r) {
		t.Fatal("charged to 100 % for a day the plan only partly covers")
	}
}

// The charge-rate preference: by default the gentlest rate within the
// tolerance wins, with FastRate the fastest — the charge then concentrates
// in the cheapest hours.
func TestFastRatePrefersTheFastestRate(t *testing.T) {
	// One long cheap window that fits the whole charge at any rate, so the
	// gentle and fast plans cost the same and only the tie-break decides.
	st := DefaultSettings()
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 48; i++ {
		buy := 3.0
		if i < 20 { // 00:00–10:00 cheap: 2 kW and 10 kW both finish here
			buy = 0.8
		}
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		slots = append(slots, Slot{Start: s, End: s.Add(30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: 1.2})
	}
	r := optimize(st, slots, 15, LoadFirst)
	if r.ChargeRate != 20 {
		t.Fatalf("default wants the gentlest rate, got %.0f %%", r.ChargeRate)
	}
	st.FastRate = true
	r = optimize(st, slots, 15, LoadFirst)
	if r.ChargeRate != st.MaxChargeRate {
		t.Fatalf("FastRate wants %.0f %%, got %.0f %%", st.MaxChargeRate, r.ChargeRate)
	}
}

// Holding the battery with nothing to gain shouldn't happen.
func TestFlatPriceStaysLoadFirst(t *testing.T) {
	st := DefaultSettings()
	var slots []Slot
	for i := 0; i < 48; i++ {
		slots = append(slots, Slot{Hours: 0.5, Buy: 2.5, Sell: 1, Load: 1, PV: 0})
	}
	r := optimize(st, slots, 60, LoadFirst)
	for i, m := range r.Modes {
		if m != LoadFirst {
			t.Fatalf("slot %d: %v, want Load first", i, m)
		}
	}
}

// The optimiser, simulateModes (render/control) and terminalValue must share
// one floor. With a Grid first stop below MinSOC, the optimiser's own steps
// must equal the same modes re-simulated, and the battery must never go below
// the floor.
func TestOptimizeUsesTheSameFloorAsSimulate(t *testing.T) {
	st := DefaultSettings()
	st.MinSOC = 25
	st.GridFirstEnabled = true
	st.GridFirstStop = 5
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 48; i++ {
		// Exporting pays well, and the battery starts below the floor: only
		// the floor keeps the optimiser from Grid first discharge down to
		// GridFirstStop.
		buy, sell := 4.0, 3000.0
		slots = append(slots, Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: sell, Load: 1.0})
	}
	r := optimize(st, slots, 15, LoadFirst)

	rates := make([]float64, len(slots))
	stops := make([]float64, len(slots))
	for i := range slots {
		rates[i], stops[i] = r.BFRate, r.BFStop
	}
	steps, cost := simulateModes(st, slots, 15, r.Modes, rates, stops)
	floorE := st.Floor() / 100 * st.BatteryKWh
	for i := range steps {
		if math.Abs(steps[i].E1-r.Steps[i].E1) > 1e-6 || math.Abs(steps[i].Cost-r.Steps[i].Cost) > 1e-6 {
			t.Fatalf("slot %d (%v): optimiser E1 %.3f cost %.3f, simulateModes E1 %.3f cost %.3f",
				i, r.Modes[i], r.Steps[i].E1, r.Steps[i].Cost, steps[i].E1, steps[i].Cost)
		}
		if r.Steps[i].E1 < floorE-1e-6 {
			t.Fatalf("slot %d (%v) ends at %.2f kWh, below the floor %.2f kWh", i, r.Modes[i], r.Steps[i].E1, floorE)
		}
	}
	if math.Abs(cost-r.Cost) > 1e-6 {
		t.Fatalf("cost %.3f vs %.3f", cost, r.Cost)
	}
}
