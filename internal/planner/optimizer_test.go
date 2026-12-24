package planner

import (
	"errors"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"solar-planner/internal/evopt"
	"solar-planner/internal/evopt/evopttest"
)

// daySlots are n half hours from start: cheap from 00:00 to 06:00, else
// expensive, with a flat house load and no PV.
func daySlots(start time.Time, n int, load float64) []Slot {
	var slots []Slot
	for i := range n {
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		buy := 3.0
		if s.Hour() < 6 {
			buy = 0.8
		}
		slots = append(slots, Slot{Start: s, End: s.Add(30 * time.Minute), Hours: 0.5, Buy: buy, Sell: buy / 3, Load: load})
	}
	return slots
}

func fullSettings() Settings {
	st := DefaultSettings()
	st.FullCharge, st.MaxChargeRate, st.MaxStopCharge = true, 100, 80
	return st
}

// reply is a schedule with the given flows (kWh) and levels (kWh).
func reply(charge, discharge, level, export []float64) func(evopt.Request) evopt.Result {
	wh := func(v []float64) []float64 {
		out := make([]float64, len(v))
		for i := range v {
			out[i] = v[i] * 1000
		}
		return out
	}
	return func(evopt.Request) evopt.Result {
		return evopt.Result{Status: "Optimal", GridExport: wh(export),
			Batteries: []evopt.BatteryResult{{Charge: wh(charge), Discharge: wh(discharge), Level: wh(level)}}}
	}
}

func TestDecideTurnsFlowsIntoModes(t *testing.T) {
	st := DefaultSettings() // 25 kWh, 10 kW, max rate 80 %, max stop 90 %
	st.GridFirstEnabled = true
	slots := daySlots(time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC), 7, 1)
	slots[4].PV = 5 // 2 kWh surplus in the half hour
	opt := evopttest.New(t)
	opt.SetReply(reply(
		[]float64{1.2, 5, 0, 0, 2, 0, 0},
		[]float64{0, 0, 0, 0.5, 0, 4, 0},
		[]float64{11, 15.6, 15.6, 15, 17, 12.8, 2.5},
		[]float64{0, 0, 0, 0, 0, 3.5, 0}))
	d, err := optimize(t.Context(), opt, st, slots, 40, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		what       string
		mode       Mode
		rate, stop float64
	}{
		{"charge, 2.4 kW rounded up, to the end of the run", BatteryFirst, 30, 63},
		{"charge, capped at the user's rate", BatteryFirst, 80, 63},
		{"buys although the battery has energy", BatteryFirst, 80, HoldStop},
		{"battery covers the load", LoadFirst, 80, 90},
		{"PV surplus", LoadFirst, 80, 90},
		{"sells from the battery", GridFirst, 80, 90},
		{"empty battery", LoadFirst, 80, 90},
	} {
		if d.Modes[i] != want.mode || d.Rates[i] != want.rate || d.Stops[i] != want.stop {
			t.Errorf("slot %d (%s): %v rate %v stop %v, want %v %v %v", i, want.what,
				d.Modes[i], d.Rates[i], d.Stops[i], want.mode, want.rate, want.stop)
		}
	}
}

// The battery is held for the car, whatever the schedule says, and the
// optimizer sees nothing to do there.
func TestCarSlotIsHeld(t *testing.T) {
	st := fullSettings()
	slots := daySlots(time.Date(2026, 11, 19, 4, 0, 0, 0, time.UTC), 10, 1)
	slots[1].Hold, slots[1].CarKW = true, 11
	opt := evopttest.New(t)
	d, err := optimize(t.Context(), opt, st, slots, 20, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.Modes[1] != BatteryFirst || d.Stops[1] != HoldStop || slots[1].FullCharge {
		t.Fatalf("car slot: %v stop %v full charge %v, want a hold", d.Modes[1], d.Stops[1], slots[1].FullCharge)
	}
	if r, _ := opt.Last(); r.TimeSeries.Load[1] != 0 || r.Batteries[0].Demand[1] != 0 {
		t.Fatalf("the optimizer was asked to serve the car slot: load %v demand %v", r.TimeSeries.Load[1], r.Batteries[0].Demand[1])
	}
	if !slots[0].FullCharge || !slots[2].FullCharge {
		t.Fatal("the full charge must go on around the car")
	}
}

// Every night's full charge starts at the chosen time and runs at the highest
// rate until the battery is full.
func TestFullChargeAtAFixedTime(t *testing.T) {
	st := fullSettings()
	slots := daySlots(time.Date(2026, 11, 19, 14, 0, 0, 0, time.UTC), 68, 1) // to midnight the day after
	opt := evopttest.New(t)
	d, err := optimize(t.Context(), opt, st, slots, 60, false)
	if err != nil {
		t.Fatal(err)
	}
	var first, last time.Time
	for i, s := range slots {
		if !s.FullCharge {
			continue
		}
		if first.IsZero() {
			first = s.Start
		}
		last = s.End
		if d.Modes[i] != BatteryFirst || d.Rates[i] != 100 || d.Stops[i] != 100 {
			t.Errorf("%v: %v rate %v stop %v, want a full charge", s.Start, d.Modes[i], d.Rates[i], d.Stops[i])
		}
	}
	// 90 % of 25 kWh is 23.7 kWh from the grid: five half hours at 10 kW.
	if first.Format("02 15:04") != "20 04:00" || last.Format("02 15:04") != "20 06:30" {
		t.Fatalf("full charge %v–%v, want 04:00–06:30 on the 20th", first, last)
	}
	for _, soc := range []float64{10, 60} {
		steps, _ := simulateModes(st, slots, soc, d.Modes, d.Rates, d.Stops)
		full := false
		for i, s := range steps {
			full = full || slots[i].FullCharge && s.E1 >= st.BatteryKWh-1e-6
		}
		if !full {
			t.Errorf("from %v %%: the battery never got full", soc)
		}
	}
	r, _ := opt.Last()
	if b := r.Batteries[0]; b.Max != 25000 || b.ChargeMaxImport != 10000 {
		t.Fatalf("battery max %v, import %v: the optimizer can't plan the full charge", b.Max, b.ChargeMaxImport)
	}
	st.FullCharge = false
	slots = daySlots(slots[0].Start, 68, 1)
	if _, err := optimize(t.Context(), opt, st, slots, 60, false); err != nil {
		t.Fatal(err)
	}
	if r, _ := opt.Last(); r.Batteries[0].Demand != nil || r.Batteries[0].Max != 20000 {
		t.Fatalf("switched off: demand %v max %v, want none and the 80 %% limit", r.Batteries[0].Demand, r.Batteries[0].Max)
	}
}

// At half power an empty battery needs until 09:00. One that gets full earlier
// is not held full for the rest of it, buying the house's load at the
// morning's prices.
func testFullChargeEndsWhenFull(t *testing.T, opt Optimizer) {
	t.Helper()
	st := fullSettings()
	st.MaxChargeRate, st.MaxStopCharge = 50, 100
	slots := daySlots(time.Date(2026, 11, 19, 21, 0, 0, 0, time.UTC), 54, 0.6) // to midnight the day after
	d, err := optimize(t.Context(), opt, st, slots, 80, false)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := simulateModes(st, slots, 80, d.Modes, d.Rates, d.Stops)
	if !slices.ContainsFunc(steps, func(s Step) bool { return s.E1 >= st.BatteryKWh-0.01 }) {
		t.Fatal("the battery never got full")
	}
	held := 0
	for i, s := range slots {
		if s.Buy > 1 && steps[i].Import > 0.01 {
			held++
		}
	}
	if held > 1 { // one half hour is the margin for a battery behind the plan
		t.Errorf("buys the load in %d half hours at the day's price, want at most 1", held)
	}
}

func TestFullChargeEndsWhenFull(t *testing.T) {
	testFullChargeEndsWhenFull(t, evopttest.New(t))
}

// The plan made at 05:13 on 24 December 2026: it covers the end of one full
// charge and all of the next. Neither may hold a full battery for the rest of
// the time an empty one needs (until 09:00).
func testSecondFullChargeEndsWhenFull(t *testing.T, opt Optimizer, soc float64) {
	t.Helper()
	st := fullSettings()
	st.MaxChargeRate, st.MaxStopCharge = 50, 100
	buy := []float64{0.44, 0.49, 0.66, 0.82, 0.8, 1.04, 1.09, 1.3, 1.43, 1.47, 1.45, 1.43, 1.39, 1.44, 1.44, 1.49, 1.49, 1.6, 1.58,
		1.69, 1.7, 1.91, 1.83, 1.95, 2.8, 2.8, 2.77, 2.74, 2.73, 2.73, 2.74, 2.74, 1.86, 1.86, 1.86, 1.89, 1.86, 1.8,
		1.58, 1.58, 1.63, 1.63, 1.67, 1.67, 1.6, 1.6, 1.64, 1.64, 1.56, 1.56, 1.85, 1.85, 1.89, 1.89, 1.95, 1.95, 2.04, 2.04, 2.02, 2.02, 2.01, 2.01}
	slots := daySlots(time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC), len(buy), 1.1)
	for i := range slots {
		slots[i].Buy, slots[i].Sell = buy[i], buy[i]/3
	}
	d, err := optimize(t.Context(), opt, st, slots, soc, false)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := simulateModes(st, slots, soc, d.Modes, d.Rates, d.Stops)
	full, spare := map[int]bool{}, map[int]int{}
	for i, s := range slots {
		if day := s.Start.Day(); s.FullCharge {
			if full[day] {
				spare[day]++
			}
			full[day] = full[day] || steps[i].E1 >= st.BatteryKWh-0.01
		}
	}
	for _, day := range []int{24, 25} {
		if !full[day] {
			t.Errorf("from %v %%: the battery never got full on the %dth", soc, day)
		}
		if spare[day] > 1 { // the margin
			t.Errorf("from %v %%: held full for %d half hours on the %dth", soc, spare[day], day)
		}
	}
}

func TestSecondFullChargeEndsWhenFull(t *testing.T) {
	for _, soc := range []float64{30, 60, 80, 91, 97} {
		testSecondFullChargeEndsWhenFull(t, evopttest.New(t), soc)
	}
}

// A replan during the full charge goes on with it; one later in the day does
// not start it at the day's prices.
func TestFullChargeAfterAReplan(t *testing.T) {
	st := fullSettings()
	for _, c := range []struct {
		at      string
		soc     float64
		charged bool
		want    int // full charge half hours, today only
	}{
		{"03:00", 95, false, 5}, // tonight's is still ahead
		{"04:00", 50, false, 5},
		{"05:00", 50, false, 4}, // 60 % of 25 kWh with the drift margin
		{"05:00", 92, false, 1},
		{"05:00", 99, true, 0},  // done
		{"07:30", 85, true, 0},  // done and discharging again
		{"08:00", 50, false, 0}, // too late
		{"14:00", 50, false, 0},
	} {
		at, err := time.Parse("2006-01-02 15:04", "2026-11-19 "+c.at)
		if err != nil {
			t.Fatal(err)
		}
		slots := daySlots(at, int(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).Sub(at).Minutes()/30), 1)
		n := 0
		for _, charge := range markFullCharges(st, slots, c.soc, c.charged) {
			n += len(charge)
		}
		if n != c.want {
			t.Errorf("replan %s at %.0f %%: %d full charge half hours, want %d", c.at, c.soc, n, c.want)
		}
	}
}

// Without a schedule there is no plan: nothing is guessed.
func TestNoPlanWithoutTheOptimizer(t *testing.T) {
	st := DefaultSettings()
	slots := daySlots(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC), 48, 1)
	opt := evopttest.New(t)
	opt.SetDown(true)
	if _, err := optimize(t.Context(), opt, st, slots, 50, false); !errors.Is(err, evopt.ErrUnavailable) {
		t.Fatalf("optimizer down: %v, want ErrUnavailable", err)
	}
	if _, err := optimize(t.Context(), nil, st, slots, 50, false); !errors.Is(err, evopt.ErrUnavailable) {
		t.Fatalf("no optimizer: %v, want ErrUnavailable", err)
	}
}

// The same checks against the real service, when TEST_OPTIMIZER_URL names one.
func TestRealOptimizer(t *testing.T) {
	url := os.Getenv("TEST_OPTIMIZER_URL")
	if url == "" {
		t.Skip("TEST_OPTIMIZER_URL is not set")
	}
	opt := evopt.New(url)
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	cost := func(st Settings, slots []Slot, soc float64, d decisions) (float64, []Step) {
		steps, c := simulateModes(st, slots, soc, d.Modes, d.Rates, d.Stops)
		return c + terminalValue(st, slots, steps[len(steps)-1].E1), steps
	}

	t.Run("full charge ends when full", func(t *testing.T) { testFullChargeEndsWhenFull(t, opt) })
	t.Run("second full charge ends when full", func(t *testing.T) {
		for _, soc := range []float64{30, 60, 80, 91, 97} {
			testSecondFullChargeEndsWhenFull(t, opt, soc)
		}
	})
	t.Run("charges in the cheap night", func(t *testing.T) {
		st := DefaultSettings()
		slots := daySlots(start, 48, 1.2)
		d, err := optimize(t.Context(), opt, st, slots, 15, false)
		if err != nil {
			t.Fatal(err)
		}
		got, steps := cost(st, slots, 15, d)
		idle := decisions{Modes: make([]Mode, 48)}
		if base, _ := cost(st, slots, 15, idle); got > base-10 {
			t.Fatalf("plan costs %.2f, Load first %.2f", got, base)
		}
		for i, s := range steps {
			if slots[i].Buy > 1 && s.Charge > 0.01 {
				t.Errorf("slot %d charges at the expensive price", i)
			}
			if d.Stops[i] > st.MaxStopCharge {
				t.Errorf("slot %d: stop %v above the limit", i, d.Stops[i])
			}
		}
	})
	t.Run("flat price stays Load first", func(t *testing.T) {
		st := DefaultSettings()
		slots := daySlots(start, 48, 1)
		for i := range slots {
			slots[i].Buy, slots[i].Sell = 2.5, 1
		}
		d, err := optimize(t.Context(), opt, st, slots, 60, false)
		if err != nil {
			t.Fatal(err)
		}
		for i, m := range d.Modes {
			if m != LoadFirst {
				t.Errorf("slot %d: %v", i, m)
			}
		}
	})
	t.Run("full charge under the guard, next to a car", func(t *testing.T) {
		st := fullSettings()
		st.GuardEnabled = true
		slots := daySlots(start.Add(14*time.Hour), 68, 1.2)
		slots[30].Hold, slots[30].CarKW = true, 11
		d, err := optimize(t.Context(), opt, st, slots, 40, false)
		if err != nil {
			t.Fatal(err)
		}
		_, steps := cost(st, slots, 40, d)
		top := 0.0
		for i, s := range steps {
			top = math.Max(top, s.E1)
			if s.Charge > 0.01 && d.Rates[i] > st.GuardRateCap(slots[i].Load) {
				t.Errorf("slot %d charges at %v %%, over the fuse", i, d.Rates[i])
			}
		}
		if top < st.BatteryKWh-1e-6 {
			t.Fatalf("highest level %.1f kWh, want full", top)
		}
	})
}
