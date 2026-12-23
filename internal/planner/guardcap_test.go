package planner

import (
	"math"
	"testing"
	"time"

	"solar-planner/internal/evopt"
	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/prices"
)

// prodGuard is the production guard setup: 7.5 kW limit, 500 W headroom,
// the inverter drawing 1.2× the nominal charge power, 10 kW inverter.
func prodGuard() Settings {
	st := DefaultSettings()
	st.GuardEnabled = true
	st.GuardLimitW, st.GuardMarginW, st.GuardChargeFactor = 7500, 500, 1.2
	st.InverterKW = 10
	return st
}

func TestGuardRateCap(t *testing.T) {
	prod := prodGuard()
	off := prodGuard()
	off.GuardEnabled = false
	noLimit := prodGuard()
	noLimit.GuardLimitW = 0
	big := prodGuard()
	big.GuardLimitW = 50000

	for _, c := range []struct {
		name string
		st   Settings
		load float64
		want float64
	}{
		{"production, night load", prod, 1.2, 40}, // (7500-500-1200)/12000 = 48 %
		{"load fills the fuse", prod, 6.9, 0},
		{"load above the limit", prod, 9, 0},
		{"no load", prod, 0, 50}, // 58 %, floored
		{"negative load is none", prod, -3, 50},
		{"exactly a step", prod, 1.0, 50}, // 6000/12000 = 50.0
		{"guard disabled", off, 6.9, 100},
		{"no limit", noLimit, 6.9, 100},
		{"plenty of room clamps to 100", big, 1, 100},
	} {
		if got := c.st.GuardRateCap(c.load); got != c.want {
			t.Errorf("%s: GuardRateCap(%v) = %v, want %v", c.name, c.load, got, c.want)
		}
	}
	// The cap really fits: load + factor·rate·inverter stays under the limit.
	for load := 0.0; load < 8; load += 0.1 {
		rate := prod.GuardRateCap(load)
		w := load*1000 + rate/100*prod.InverterKW*1000*prod.GuardChargeFactor
		if rate > 0 && w > prod.GuardLimitW-prod.GuardMarginW+1e-6 { // rate 0: the load alone is over, nothing charges
			t.Errorf("load %.1f kW: rate %v%% draws %.0f W, over %.0f", load, rate, w, prod.GuardLimitW-prod.GuardMarginW)
		}
	}
}

func nightSlots(st Settings, spike int) []Slot {
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 48; i++ {
		buy, load := 3.0, 1.2
		if i < 10 { // 00:00–05:00
			buy = 0.8
		}
		if i == spike {
			load = 6.9
		}
		slots = append(slots, Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
			Hours: 0.5, Buy: buy, Sell: buy/3 - st.SellFee, Load: load})
	}
	return slots
}

// chargeEverySlot is a schedule that charges at full power all the time.
func chargeEverySlot(r evopt.Request) evopt.Result {
	res := evopttest.SelfUse(r)
	for i := range res.Batteries[0].Charge {
		res.Batteries[0].Charge[i], res.Batteries[0].Discharge[i] = 5000, 0
		res.Batteries[0].Level[i] = 22500
	}
	return res
}

// The plan must not use a charge rate the fuse can't carry, and a slot
// where the load leaves no room imports nothing for charging.
func TestOptimizerRespectsGuardRateCap(t *testing.T) {
	st := prodGuard()
	st.MaxChargeRate = 80
	slots := nightSlots(st, 4)
	opt := evopttest.New(t)
	opt.SetReply(chargeEverySlot)
	d, err := optimize(t.Context(), opt, st, slots, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	planned, _ := simulateModes(st, slots, 15, d.Modes, d.Rates, d.Stops)
	if planned[0].Charge == 0 {
		t.Fatal("expected some grid charging on the cheap night")
	}
	if d.Modes[4] != BatteryFirst || d.Stops[4] != HoldStop {
		t.Errorf("the slot without room under the fuse is %v stop %v, want a hold", d.Modes[4], d.Stops[4])
	}
	for i, md := range d.Modes {
		if md != BatteryFirst {
			continue
		}
		s, step := slots[i], planned[i]
		capPct := st.GuardRateCap(s.Load)
		maxCharge := capPct / 100 * st.InverterKW * s.Hours // kWh, PV is 0 here
		if step.Charge > maxCharge+1e-9 {
			t.Errorf("slot %d: charges %.2f kWh, the cap %.0f %% allows %.2f", i, step.Charge, capPct, maxCharge)
		}
		// Grid power at the meter, with the inverter's extra draw.
		gridKW := s.Load + st.GuardChargeFactor*step.Charge/s.Hours
		if gridKW*1000 > st.GuardLimitW-st.GuardMarginW+1e-6 && step.Charge > 0 {
			t.Errorf("slot %d: %.0f W at the meter, over the %.0f W budget", i, gridKW*1000, st.GuardLimitW-st.GuardMarginW)
		}
		if step.Import > s.Load*s.Hours+maxCharge+1e-9 {
			t.Errorf("slot %d: imports %.2f kWh", i, step.Import)
		}
		if i == 4 && step.Charge > 1e-9 {
			t.Errorf("spike slot charged %.2f kWh from the grid; the cap is 0", step.Charge)
		}
	}
}

// Re-simulating the stored plan and a manual charge override uses the same cap.
func TestOverrideAndSimulateUseGuardRateCap(t *testing.T) {
	st := prodGuard()
	st.MaxChargeRate = 80
	slots := nightSlots(st, 4)
	n := len(slots)
	modes := make([]Mode, n)
	rates := make([]float64, n)
	stops := make([]float64, n)
	sources := make([]string, n)
	for i := range stops {
		stops[i] = 90
	}
	ov := &Override{Kind: "manual", Mode: "charge"}
	modes, rates, stops, _ = overrideModes(st, slots, ov, modes, rates, stops, sources)
	for i, s := range slots {
		if want := math.Min(st.MaxChargeRate, st.GuardRateCap(s.Load)); rates[i] != want {
			t.Fatalf("slot %d: override rate %v, want %v", i, rates[i], want)
		}
	}
	steps, _ := simulateModes(st, slots, 15, modes, rates, stops)
	if steps[0].Charge/slots[0].Hours > 4.0+1e-9 { // 40 % of 10 kW
		t.Fatalf("slot 0 charges at %.2f kW, want at most 4", steps[0].Charge/slots[0].Hours)
	}
	if steps[4].Charge > 1e-9 || steps[4].Import > slots[4].Load*slots[4].Hours+1e-9 {
		t.Fatalf("spike slot imports for charging: %+v", steps[4])
	}
	// A stored rate of 0 (cap 0) must not turn into 100 % in the simulation.
	rates[4] = 0
	steps, _ = simulateModes(st, slots, 15, modes, rates, stops)
	if steps[4].Charge > 1e-9 {
		t.Fatalf("a stored 0 %% rate charged: %+v", steps[4])
	}
}

// A Battery first slot whose load leaves no room (cap 0) is a hold in control,
// which also stops PV surplus charging. The model must agree: no charging, the
// surplus is exported.
func TestCapZeroBatteryFirstSlotDoesNotChargeFromPV(t *testing.T) {
	st := prodGuard()
	st.MaxChargeRate = 80
	start := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	var slots []Slot
	for i := 0; i < 6; i++ {
		slots = append(slots, Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
			Hours: 0.5, Buy: 3, Sell: 0.5, Load: 6.9, PV: 8}) // 1.1 kW surplus, cap 0
	}
	if c := st.GuardRateCap(slots[0].Load); c != 0 {
		t.Fatalf("test setup: cap = %v, want 0", c)
	}

	modes := make([]Mode, len(slots))
	rates := make([]float64, len(slots))
	stops := make([]float64, len(slots))
	for i := range slots {
		modes[i], rates[i], stops[i] = BatteryFirst, 50, 90
	}
	steps, _ := simulateModes(st, slots, 30, modes, rates, stops)
	for i, s := range steps {
		if s.Charge != 0 || s.Export <= 0 || s.Import != 0 {
			t.Fatalf("simulateModes slot %d: %+v, want no charge, positive export", i, s)
		}
		if want := -slots[i].Sell * s.Export; math.Abs(s.Cost-want) > 1e-9 {
			t.Fatalf("simulateModes slot %d: cost %v, want %v", i, s.Cost, want)
		}
	}
	// A deficit in a capped slot is imported, not served by the battery.
	deficit := []Slot{{Start: start, Hours: 0.5, Buy: 3, Sell: 0.5, Load: 6.9, PV: 1}}
	ds, _ := simulateModes(st, deficit, 80, []Mode{BatteryFirst}, []float64{50}, []float64{90})
	if ds[0].Charge != 0 || ds[0].Discharge != 0 || ds[0].Import <= 0 {
		t.Fatalf("deficit in a capped slot: %+v", ds[0])
	}

	// So does the model on its own.
	m := model{cap: st.BatteryKWh, inv: st.InverterKW, effC: 0.95, effD: 0.95,
		chgRate: 0.5, stopE: 0.9 * st.BatteryKWh, rateCap: st.ChargeRateCap}
	if step := m.sim(BatteryFirst, 3, slots[0]); step.Charge != 0 || step.Export <= 0 {
		t.Fatalf("model.sim: %+v", step)
	}
}

// The stored plan carries the capped per-slot rates, so the page shows what
// automatic control will write.
func TestBuildStoresCappedRates(t *testing.T) {
	store := socTestStore(t)
	st := prodGuard()
	st.MaxChargeRate = 80
	st.DefaultLoadKW = 1.2
	if err := store.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: func(from, to time.Time) ([]prices.Price, error) {
		var out []prices.Price
		for t := from; t.Before(to); t = t.Add(30 * time.Minute) {
			buy := 3.0
			if h := t.Hour(); h < 5 {
				buy = 0.8
			}
			out = append(out, prices.Price{Start: t, End: t.Add(30 * time.Minute), Spot: buy / 2, Total: buy})
		}
		return out, nil
	}}, store)
	doc, err := svc.Build(15, true, CarInput{})
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range doc.Slots {
		if doc.Rates[i] > st.GuardRateCap(s.Load) {
			t.Fatalf("slot %d: stored rate %v above the cap %v for load %.1f kW", i, doc.Rates[i], st.GuardRateCap(s.Load), s.Load)
		}
	}
	if len(doc.Slots) == 0 || doc.Rates[0] != 40 {
		t.Fatalf("rates[0] = %v, want 40 at 1.2 kW", doc.Rates)
	}
}
