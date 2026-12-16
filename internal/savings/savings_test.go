package savings

import (
	"math"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCompute(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, loc)
	end := func(h, m int) time.Time { return time.Date(2026, 11, 18, h, m, 0, 0, loc) }
	ps := []Period{
		// Sunny: load 1 kW, PV 3 kW, battery takes 1 kW, 1 kW exported.
		{End: end(11, 0), LoadKW: 1, PVKW: 3, GridKW: -1, BattKW: 1, HasPV: true},
		// Night: load 2 kW all from the battery.
		{End: end(11, 30), LoadKW: 2, PVKW: 0, GridKW: 0, BattKW: -2, HasPV: true},
		// No price: skipped.
		{End: end(12, 0), LoadKW: 1, GridKW: 1},
	}
	price := func(e time.Time) (Price, bool) {
		if e.Equal(end(12, 0)) {
			return Price{}, false
		}
		return Price{Buy: 2, Sell: 1}, true
	}
	r := Compute(ps, price, now, loc)
	a := r.All
	// Without solar: (0.5 + 1) kWh × 2 = 3 kr.
	// Solar only: first half hour 0.5 kWh used, 1 kWh sold = −1; second 1 kWh bought = 2 → 1 kr.
	// Actual: 0.5 kWh sold = −0.5 kr.
	if a.Periods != 2 || a.MissingPrice != 1 {
		t.Fatalf("periods %d missing %d", a.Periods, a.MissingPrice)
	}
	if !near(a.CostNoSolar, 3) || !near(a.CostSolarOnly, 1) || !near(a.CostActual, -0.5) {
		t.Fatalf("costs %+v", a)
	}
	if !near(a.Saved(), 3.5) || !near(a.SolarSaved(), 2) || !near(a.BatterySaved(), 1.5) {
		t.Fatalf("saved %v solar %v battery %v", a.Saved(), a.SolarSaved(), a.BatterySaved())
	}
	// Battery net from the energy balance: +1 kW (charge) then −2 kW
	// (discharge), half an hour each → −0.5 kWh.
	if !near(a.BattKWh, -0.5) {
		t.Fatalf("battery net = %v, want −0.5", a.BattKWh)
	}
	// The measured flows split by direction: 0.5 kWh charged, 1 kWh out.
	if !near(a.BattInKWh, 0.5) || !near(a.BattOutKWh, 1) {
		t.Fatalf("battery in/out = %v/%v, want 0.5/1", a.BattInKWh, a.BattOutKWh)
	}
	if !near(r.Today.Saved(), 3.5) || len(r.Days) != 1 {
		t.Fatalf("today %v days %d", r.Today.Saved(), len(r.Days))
	}
	// A single day's rolling total is that day's saving.
	if !near(r.Days[0].Rolling7, 3.5) {
		t.Fatalf("rolling7 = %v, want 3.5", r.Days[0].Rolling7)
	}
}

// TestRolling7CancelsChargeAndDischarge checks that a charge day and the
// discharge day after it are positive together even when the charge day alone
// looks like a loss.
func TestRolling7CancelsChargeAndDischarge(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, loc)
	at := func(day, h int) time.Time { return time.Date(2026, 11, day, h, 0, 0, 0, loc) }
	ps := []Period{
		// Day 17: buy 4 kWh at 1 kr and bank it (load 0.5), the rest is stored.
		{End: at(17, 23), LoadKW: 1, GridKW: 8, HasPV: true},
		// Day 18: use it at 3 kr/kWh with no import.
		{End: at(18, 18), LoadKW: 4, GridKW: 0, HasPV: true},
		{End: at(18, 19), LoadKW: 4, GridKW: 0, HasPV: true},
	}
	price := func(e time.Time) (Price, bool) {
		if e.Day() == 17 {
			return Price{Buy: 1, Sell: 0.5}, true
		}
		return Price{Buy: 3, Sell: 0.5}, true
	}
	r := Compute(ps, price, now, loc)
	var day17, day18 *Day
	for i := range r.Days {
		switch r.Days[i].Date.Day() {
		case 17:
			day17 = &r.Days[i]
		case 18:
			day18 = &r.Days[i]
		}
	}
	if day17 == nil || day18 == nil {
		t.Fatalf("missing days: %+v", r.Days)
	}
	if day17.Saved() >= 0 {
		t.Fatalf("charge day should look like a loss, got %v", day17.Saved())
	}
	if day17.BattKWh <= 0 {
		t.Fatalf("charge day battery net should be positive, got %v", day17.BattKWh)
	}
	if day18.Rolling7 <= 0 {
		t.Fatalf("rolling total across the two days should be positive, got %v", day18.Rolling7)
	}
}
