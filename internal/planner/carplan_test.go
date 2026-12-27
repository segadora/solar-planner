package planner

import (
	"strings"
	"testing"
	"time"

	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/prices"
)

// carTestService is a service with four half hours of prices at 1.0, 0.5,
// 2.0 and 0.8 kr/kWh, no PV and a flat 1 kW house load.
func carTestService(t *testing.T, st Settings) (*Service, []Slot) {
	t.Helper()
	store := socTestStore(t)
	if err := store.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: func(from, to time.Time) ([]prices.Price, error) {
		var out []prices.Price
		costs := []float64{1.0, 0.5, 2.0, 0.8}
		for i, t0 := 0, from.Truncate(30*time.Minute); t0.Before(to); i, t0 = i+1, t0.Add(30*time.Minute) {
			out = append(out, prices.Price{Start: t0, End: t0.Add(30 * time.Minute),
				Spot: costs[i%len(costs)] / 2, Total: costs[i%len(costs)]})
		}
		return out, nil
	}}, store)
	doc, err := svc.Build(50, true, CarInput{Plugged: true, SOC: 50, SOCKnown: true, TargetSOC: 80})
	if err != nil {
		t.Fatal(err)
	}
	if first := doc.Slots[0].Start.Truncate(30 * time.Minute); !doc.End.Equal(planEnd(first)) {
		t.Fatalf("the plan from %s ends %s, want all the prices, to %s", first, doc.End, planEnd(first))
	}
	return svc, doc.Slots
}

func TestBuildPlansOneCarChargingSession(t *testing.T) {
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW = 60, 11
	svc, _ := carTestService(t, st)
	doc, err := svc.Build(50, true, CarInput{Plugged: true, SOC: 50, SOCKnown: true, TargetSOC: 80})
	if err != nil {
		t.Fatal(err)
	}
	slots := doc.Slots

	// The car needs 60·(80−50)/100 = 18 kWh in its battery, 20 kWh from the
	// grid with the charging losses, in one unbroken run of half hours: the
	// whole need is covered, no slot exceeds the car's 11 kW, and each car
	// slot is held.
	var planned float64
	for i, s := range slots {
		if s.CarKW <= 0 {
			continue
		}
		planned += s.CarKW * s.Hours
		if s.CarKW > st.CarMaxKW+1e-9 {
			t.Fatalf("slot %d: CarKW %v above the car's %.0f kW", i, s.CarKW, st.CarMaxKW)
		}
		if !s.Hold {
			t.Fatalf("slot %d: car slot is not held", i)
		}
	}
	if absDiff(planned, 18/CarChargeEff) > 1e-9 {
		t.Fatalf("planned %.3f kWh, want %.3f", planned, 18/CarChargeEff)
	}
	run := carRun(slots)
	if run[len(run)-1]-run[0] != len(run)-1 {
		t.Fatalf("car slots = %v, want one unbroken run", run)
	}
	// The stored decisions reflect the hold: Battery first with the hold
	// stop, so render and control both keep the battery put there.
	for i, s := range doc.Slots {
		if s.CarKW > 0 && (doc.Modes[i] != BatteryFirst || doc.Stops[i] != HoldStop) {
			t.Fatalf("slot %d: car slot stored as mode %v stop %v", i, doc.Modes[i], doc.Stops[i])
		}
	}
}

func TestBuildCarChargingOffWithoutCapacity(t *testing.T) {
	st := DefaultSettings() // no car battery capacity
	_, slots := carTestService(t, st)
	for i, s := range slots {
		if s.CarKW > 0 || s.Hold {
			t.Fatalf("slot %d: car charging planned without a capacity", i)
		}
	}
}

func TestBuildCarChargingNeedsTheSOC(t *testing.T) {
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW = 60, 11
	store := socTestStore(t)
	if err := store.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: func(from, to time.Time) ([]prices.Price, error) {
		return []prices.Price{{Start: from, End: to, Spot: 0.5, Total: 1}}, nil
	}}, store)
	// Plugged in, but the Mercedes SOC is unknown: the car stays out of the
	// plan (the energy needed cannot be known).
	doc, err := svc.Build(50, true, CarInput{Plugged: true, SOC: 0, SOCKnown: false, TargetSOC: 80})
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range doc.Slots {
		if s.CarKW > 0 {
			t.Fatalf("slot %d: car planned without a known SOC", i)
		}
	}
}

// The target is the car's own charge limit, raised to at least 80 %; a car
// that reports no limit charges to 80 %.
func TestCarTargetSOCHasAMinimum(t *testing.T) {
	for _, c := range []struct{ limit, want float64 }{
		{0, 80}, {-1, 80}, {101, 80}, {50, 80}, {80, 80}, {90, 90}, {100, 100},
	} {
		if got := CarTargetSOC(c.limit); got != c.want {
			t.Errorf("CarTargetSOC(%v) = %v, want %v", c.limit, got, c.want)
		}
	}
}

func TestCarNeed(t *testing.T) {
	st := Settings{CarCapacityKWh: 60}
	need, ok := st.CarNeed(CarInput{Plugged: true, SOC: 50, SOCKnown: true, TargetSOC: 80})
	if !ok || absDiff(need, 18/CarChargeEff) > 1e-9 {
		t.Fatalf("need = %v ok=%v, want 18 kWh plus losses", need, ok)
	}
	// Already at the target: nothing to do.
	need, ok = st.CarNeed(CarInput{Plugged: true, SOC: 80, SOCKnown: true, TargetSOC: 80})
	if !ok || need != 0 {
		t.Fatalf("need = %v ok=%v at the target", need, ok)
	}
	// Unplugged or unknown SOC: out of the plan.
	if _, ok := st.CarNeed(CarInput{SOC: 50, SOCKnown: true, TargetSOC: 80}); ok {
		t.Fatal("unplugged car planned")
	}
	if _, ok := st.CarNeed(CarInput{Plugged: true, TargetSOC: 80}); ok {
		t.Fatal("car planned without a known SOC")
	}
	// The car has not reported its charge limit: out of the plan (the app
	// fills in CarTargetSOC's minimum before it gets here).
	if _, ok := st.CarNeed(CarInput{Plugged: true, SOC: 50, SOCKnown: true}); ok {
		t.Fatal("car planned without a target")
	}
	// No capacity configured: off entirely, whatever the car reports.
	st.CarCapacityKWh = 0
	if _, ok := st.CarNeed(CarInput{Plugged: true, SOC: 50, SOCKnown: true, TargetSOC: 90}); ok {
		t.Fatal("car planned without a capacity")
	}
}

func absDiff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

func carWarning(doc Doc) string {
	for _, w := range doc.Warnings {
		if len(w) > 13 && w[:13] == "Car charging " {
			return w
		}
	}
	return ""
}

// A need larger than the horizon fits is planned in full where it fits and
// says so.
func TestBuildCarChargingWarnsWhenTheHorizonIsShort(t *testing.T) {
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW = 2000, 11
	store := socTestStore(t)
	if err := store.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: func(from, to time.Time) ([]prices.Price, error) {
		var out []prices.Price
		for t0 := from.Truncate(30 * time.Minute); t0.Before(to); t0 = t0.Add(30 * time.Minute) {
			out = append(out, prices.Price{Start: t0, End: t0.Add(30 * time.Minute), Spot: 0.5, Total: 1})
		}
		return out, nil
	}}, store)
	doc, err := svc.Build(50, true, CarInput{Plugged: true, SOC: 0, SOCKnown: true, TargetSOC: 100})
	if err != nil {
		t.Fatal(err)
	}
	if w := carWarning(doc); !strings.Contains(w, "horizon only fits") {
		t.Fatalf("warning = %q, want the short-horizon note", w)
	}
	// A need that fits has no such note.
	doc, err = svc.Build(50, true, CarInput{Plugged: true, SOC: 99, SOCKnown: true, TargetSOC: 100})
	if err != nil {
		t.Fatal(err)
	}
	if w := carWarning(doc); w == "" || strings.Contains(w, "horizon") {
		t.Fatalf("warning = %q, want a plain car note", w)
	}
}

// Forecast PV surplus makes a slot cheap for the car at the export price.
func TestCarSlotCostCountsThePVSurplus(t *testing.T) {
	night := Slot{Buy: 1.0, Sell: 0.3}
	sunny := Slot{Buy: 2.0, Sell: 0.3, PV: 12, Load: 1} // 11 kW surplus
	if c := carSlotCost(sunny, 11); absDiff(c, 0.3) > 1e-9 {
		t.Fatalf("sunny cost = %v, want the export price", c)
	}
	if carSlotCost(sunny, 11) >= carSlotCost(night, 11) {
		t.Fatal("a full PV surplus slot is not cheaper than a night slot")
	}
	half := Slot{Buy: 2.0, Sell: 0.4, PV: 6.5, Load: 1} // 5.5 of 11 kW from PV
	if c := carSlotCost(half, 11); absDiff(c, 1.2) > 1e-9 {
		t.Fatalf("half-PV cost = %v, want 1.2", c)
	}
}
