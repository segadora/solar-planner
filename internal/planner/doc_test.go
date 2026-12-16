package planner

import (
	"testing"
	"time"

	"solar-planner/internal/dbtest"
)

// A plan made in the morning is rendered again by later processes, so a Doc
// must survive the round trip through the database exactly: the hourly plan job and
// the quarter-hour drift check are the only things allowed to build one.
func TestSavePlanDocRoundTrip(t *testing.T) {
	st, err := NewStore(dbtest.New(t))
	if err != nil {
		t.Fatal(err)
	}

	got, err := st.PlanDoc()
	if err != nil || got != nil {
		t.Fatalf("empty store: doc = %+v, err = %v; want nil, nil", got, err)
	}

	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := &Doc{
		CreatedAt: start, SOC: 42, SOCKnown: true,
		Start: start, End: start.Add(time.Hour), Hours: 1,
		Settings: DefaultSettings(),
		Slots: []Slot{
			{Start: start, End: start.Add(30 * time.Minute), Hours: 0.5},
			{Start: start.Add(30 * time.Minute), End: start.Add(time.Hour), Hours: 0.5},
		},
		Modes:      []Mode{BatteryFirst, LoadFirst},
		Rates:      []float64{60, 0},
		Stops:      []float64{95, 0},
		ChargeRate: 60, StopCharge: 95, BFRate: 60, BFStop: 95,
		Warnings: []string{"one"},
	}
	if err := st.SavePlanDoc(doc); err != nil {
		t.Fatal(err)
	}

	got, err = st.PlanDoc()
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("stored plan came back empty")
	}
	if !got.CreatedAt.Equal(doc.CreatedAt) || got.SOC != doc.SOC || !got.SOCKnown {
		t.Fatalf("header = %+v, want %+v", got, doc)
	}
	if len(got.Slots) != 2 || !got.Slots[1].Start.Equal(doc.Slots[1].Start) {
		t.Fatalf("slots = %+v", got.Slots)
	}
	if len(got.Modes) != 2 || got.Modes[0] != BatteryFirst || got.Modes[1] != LoadFirst {
		t.Fatalf("modes = %+v", got.Modes)
	}
	if got.Rates[0] != 60 || got.Stops[0] != 95 {
		t.Fatalf("rates/stops = %+v/%+v", got.Rates, got.Stops)
	}
	// The four suggested rates share a field pair with distinct JSON names; a
	// clash here silently loses one of them on every render.
	if got.ChargeRate != 60 || got.StopCharge != 95 || got.BFRate != 60 || got.BFStop != 95 {
		t.Fatalf("rates = %+v", got)
	}
	if len(got.Warnings) != 1 || got.Warnings[0] != "one" {
		t.Fatalf("warnings = %+v", got.Warnings)
	}
	if err := st.SavePlanDoc(nil); err == nil {
		t.Fatal("saving no plan should fail")
	}
}

func TestDocCovers(t *testing.T) {
	start := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	doc := &Doc{Start: start, End: start.Add(24 * time.Hour),
		Slots: []Slot{{Start: start, End: start.Add(30 * time.Minute)}},
		Modes: []Mode{BatteryFirst}}
	if !doc.Covers(start.Add(12 * time.Hour)) {
		t.Fatal("a plan with half hours ahead should cover now")
	}
	if doc.Covers(start.Add(24*time.Hour)) || doc.Covers(start.Add(25*time.Hour)) {
		t.Fatal("an ended plan must not cover now")
	}
	if (&Doc{End: start.Add(time.Hour), Slots: doc.Slots}).Covers(start) {
		t.Fatal("a plan whose decisions don't match its slots must not cover")
	}
	if (*Doc)(nil).Covers(start) {
		t.Fatal("no plan must not cover")
	}
}

// The drift check replans outside the limit and stays quiet inside it, at the
// configured limit and with the fallback for settings saved before the check
// existed.
func TestDrifted(t *testing.T) {
	st := DefaultSettings()
	cases := []struct {
		measured, planned float64
		want              bool
	}{
		{42, 42, false},
		{48, 42, false},
		{52.1, 42, true}, // over the 10 point default, in either direction
		{31.9, 42, true},
		{32, 42, true}, // exactly at the limit counts
	}
	for _, c := range cases {
		if got := st.Drifted(c.measured, c.planned); got != c.want {
			t.Errorf("Drifted(%.1f, %.1f) = %v, want %v", c.measured, c.planned, got, c.want)
		}
	}

	st.SOCDriftPct = 25
	if st.Drifted(42+24, 42) {
		t.Error("inside a 25 point limit must not replan")
	}
	if !st.Drifted(42+26, 42) {
		t.Error("outside a 25 point limit must replan")
	}

	st.SOCDriftPct = 0 // settings saved before the field existed
	if !st.Drifted(42+DefaultSOCDriftPct, 42) {
		t.Error("a zero limit should fall back to the default")
	}
}
