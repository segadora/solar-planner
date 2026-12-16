package planner

import (
	"math"
	"strings"
	"testing"
	"time"
)

// docFor renders a plan document with flat slots: no PV, no load and no
// charging, so the battery level stays where it was made and the assertions are
// about slicing, not about the simulation.
func docFor(start time.Time, slots int, modes []Mode, soc float64, known bool) Doc {
	st := DefaultSettings()
	doc := Doc{CreatedAt: start, SOC: soc, SOCKnown: known, Settings: st,
		Start: start, End: start.Add(time.Duration(slots) * 30 * time.Minute),
		Hours: float64(slots) / 2,
		Rates: make([]float64, slots), Stops: make([]float64, slots),
	}
	for i := 0; i < slots; i++ {
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		doc.Slots = append(doc.Slots, Slot{Start: s, End: s.Add(30 * time.Minute), Hours: 0.5,
			Buy: 1.5, Sell: 0.7, Load: 0, PV: 0})
	}
	doc.Modes = append(doc.Modes, modes...)
	return doc
}

// Rendering a stored plan must start at now: the half hours that have run are
// dropped and the one in progress is cut down to what is left of it, otherwise
// automatic control would apply a mode for a period that is over.
func TestRenderWithStartsAtNow(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	modes := []Mode{LoadFirst, LoadFirst, LoadFirst, LoadFirst}
	doc := docFor(start, 4, modes, 50, true)

	svc := NewService(Config{Location: time.UTC}, nil)
	now := start.Add(45 * time.Minute)
	p, err := svc.RenderWith(doc, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Slots) != 3 {
		t.Fatalf("slots = %d, want 3 (the first half hour has run)", len(p.Slots))
	}
	if !p.Slots[0].Start.Equal(now) {
		t.Fatalf("first slot starts %v, want now (%v)", p.Slots[0].Start, now)
	}
	if math.Abs(p.Slots[0].Hours-0.25) > 1e-9 {
		t.Fatalf("first slot is %.3f h, want the 15 min left of it", p.Slots[0].Hours)
	}
	if !p.Slots[0].Current {
		t.Fatal("the slot in progress should be marked current")
	}
	// Flat slots: the level the plan expected now is the level it was made with.
	if math.Abs(p.SOC-50) > 1e-6 {
		t.Fatalf("SOC = %.2f, want the plan's 50 %%", p.SOC)
	}
	if !p.Start.Equal(now) || !p.End.Equal(doc.End) {
		t.Fatalf("plan spans %v–%v, want %v–%v", p.Start, p.End, now, doc.End)
	}
	// The card shows when the plan was made: the doc's creation time.
	if !p.CreatedAt.Equal(doc.CreatedAt) {
		t.Fatalf("CreatedAt = %v, want the doc's %v", p.CreatedAt, doc.CreatedAt)
	}

	// Before the plan starts nothing is sliced away.
	early, err := svc.RenderWith(doc, nil, start.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(early.Slots) != 4 || !early.Slots[0].Start.Equal(start) {
		t.Fatalf("early render kept %d slots from %v", len(early.Slots), early.Slots[0].Start)
	}

	// A plan that has fully run out renders as nothing ahead, not as an error.
	late, err := svc.RenderWith(doc, nil, doc.End.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(late.Slots) != 1 {
		// The last slot is kept (it is the only one left) but must be in the past.
		t.Fatalf("slots after the horizon = %d", len(late.Slots))
	}
}

// The level the drift check compares against is the plan's, interpolated inside
// the slot in progress — not the level at the slot's start, which would be up to
// half an hour stale.
func TestRenderWithInterpolatesSOCNow(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := docFor(start, 2, []Mode{BatteryFirst, LoadFirst}, 80, true)
	for i := range doc.Slots {
		doc.Slots[i].Buy, doc.Slots[i].Sell = 1.0, 0.5
		doc.Slots[i].Load, doc.Slots[i].PV = 0, 0
		doc.Rates[i], doc.Stops[i] = 100, 100
	}

	svc := NewService(Config{Location: time.UTC}, nil)
	// At the start of the plan nothing is sliced, so the first slot's end level
	// is the plan's own trajectory.
	full, err := svc.RenderWith(doc, nil, start)
	if err != nil {
		t.Fatal(err)
	}
	end := full.Slots[0].SOC1
	if end <= 80 {
		t.Fatalf("the stub plan charges nothing (80 → %.1f %%), so interpolation can't be checked", end)
	}

	p, err := svc.RenderWith(doc, nil, start.Add(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := 80 + (end-80)*0.5
	if math.Abs(p.SOC-want) > 1e-6 {
		t.Fatalf("SOC now = %.3f %%, want %.3f (halfway from 80 to %.3f)", p.SOC, want, end)
	}
}

// A stored doc whose arrays disagree with its slots is corrupt data, not a plan
// to guess at; switching the inverter on it would be worse than refusing.
func TestRenderRejectsInconsistentDoc(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := docFor(start, 2, []Mode{LoadFirst}, 50, true)
	svc := NewService(Config{Location: time.UTC}, nil)
	_, err := svc.RenderWith(doc, nil, start)
	if err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("err = %v, want an inconsistency error", err)
	}
}

// The page re-simulates the stored modes from the measured battery level: the
// stored plan expected 15 %, the battery is at 11 %, and the chart must start
// at 11 %. Load first below the floor stays put (the grid covers the load) and
// a Battery first hold never imports to charge.
func TestRenderMeasuredStartsAtMeasuredSOC(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := docFor(start, 4, []Mode{LoadFirst, BatteryFirst, LoadFirst, LoadFirst}, 15, true)
	doc.Settings.MinSOC = 15
	for i := range doc.Slots {
		doc.Slots[i].Load = 1
		doc.Rates[i], doc.Stops[i] = 100, 90
	}
	// Planned as a hold: stop at the level the plan expected, so it doesn't
	// charge from 15 % but would from the measured 11 % without the hold.
	doc.Stops[1] = 15
	svc := NewService(Config{Location: time.UTC}, nil)

	stored, err := svc.RenderWith(doc, nil, start)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(stored.SOC-15) > 0.01 {
		t.Fatalf("stored plan starts at %.1f, want 15", stored.SOC)
	}
	p, err := svc.RenderMeasured(doc, nil, start, 11)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(p.SOC-11) > 1e-9 || math.Abs(p.Slots[0].SOC0-11) > 1e-9 {
		t.Fatalf("display starts at %.1f / %.1f, want the measured 11", p.SOC, p.Slots[0].SOC0)
	}
	for i, v := range p.Slots {
		if math.Abs(v.SOC1-11) > 0.01 {
			t.Fatalf("slot %d ends at %.2f %%, want 11 (below the floor nothing discharges or charges)", i, v.SOC1)
		}
		if v.Step.Import < 0.49 {
			t.Fatalf("slot %d import %.2f kWh, want the grid to cover the 0.5 kWh load", i, v.Step.Import)
		}
		if v.Charging {
			t.Fatalf("slot %d: the hold slot must not charge", i)
		}
	}
	// The stored doc is untouched.
	if doc.SOC != 15 || doc.Stops[1] != 15 {
		t.Fatalf("doc changed: soc %v stops %v", doc.SOC, doc.Stops)
	}
}

// A measured level is a known one: a plan stored without a level (the 50 %
// fallback) must not be shown as "assumed" next to a real measurement.
func TestRenderMeasuredMarksSOCKnown(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := docFor(start, 4, []Mode{LoadFirst, LoadFirst, LoadFirst, LoadFirst}, 50, false)
	svc := NewService(Config{Location: time.UTC}, nil)

	p, err := svc.RenderMeasured(doc, nil, start, 42)
	if err != nil {
		t.Fatal(err)
	}
	if !p.SOCKnown || math.Abs(p.SOC-42) > 1e-9 {
		t.Fatalf("SOCKnown %v, SOC %.2f; want true and 42", p.SOCKnown, p.SOC)
	}
	if stored, err := svc.RenderWith(doc, nil, start); err != nil || stored.SOCKnown {
		t.Fatalf("the stored render must stay unknown: %v, err %v", stored.SOCKnown, err)
	}
}

// A negative level means unknown: RenderMeasured is then exactly RenderWith.
func TestRenderMeasuredNegativeEqualsRenderWith(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := docFor(start, 4, []Mode{LoadFirst, BatteryFirst, LoadFirst, GridFirst}, 50, false)
	for i := range doc.Slots {
		doc.Slots[i].Load, doc.Slots[i].PV = 1.2, 0.4
		doc.Rates[i], doc.Stops[i] = 60, 80
	}
	svc := NewService(Config{Location: time.UTC}, nil)
	now := start.Add(40 * time.Minute)
	want, err := svc.RenderWith(doc, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.RenderMeasured(doc, nil, now, -1)
	if err != nil {
		t.Fatal(err)
	}
	if got.SOC != want.SOC || got.SOCKnown != want.SOCKnown || got.Cost != want.Cost || len(got.Slots) != len(want.Slots) {
		t.Fatalf("got SOC %v/%v cost %v, want SOC %v/%v cost %v", got.SOC, got.SOCKnown, got.Cost, want.SOC, want.SOCKnown, want.Cost)
	}
	for i := range got.Slots {
		if got.Slots[i].SOC0 != want.Slots[i].SOC0 || got.Slots[i].SOC1 != want.Slots[i].SOC1 {
			t.Fatalf("slot %d: SOC %v→%v, want %v→%v", i, got.Slots[i].SOC0, got.Slots[i].SOC1, want.Slots[i].SOC0, want.Slots[i].SOC1)
		}
	}
}
