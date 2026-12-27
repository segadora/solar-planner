package planner

import (
	"testing"
	"time"

	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/prices"
)

func TestPlanEnd(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct{ name, start, want string }{
		{"in the evening", "2026-12-27 19:30", "2026-12-30 00:00"},
		{"the daily run", "2026-12-28 14:00", "2026-12-31 00:00"},
		{"at midnight", "2026-12-28 00:00", "2026-12-30 00:00"},
		{"over a year's end", "2026-12-30 14:00", "2027-01-02 00:00"},
		// 48 h later the clock says 20:30 and 18:30
		{"into summer time", "2027-03-27 19:30", "2027-03-30 00:00"},
		{"into winter time", "2026-10-24 19:30", "2026-10-27 00:00"},
	} {
		if got := planEnd(at(c.start)); !got.Equal(at(c.want)) {
			t.Errorf("%s: %s ends %s, want %s", c.name, c.start, got, c.want)
		}
	}
}

// buildWith builds a plan now, with flat prices for hours from the first half hour except where price says
// otherwise.
func buildWith(t *testing.T, hours int, price func(time.Time) float64, cars ...CarInput) (doc Doc, asked time.Time) {
	t.Helper()
	store := socTestStore(t)
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW, st.CarReadyBy = 50, 10, ""
	if err := store.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: func(from, to time.Time) ([]prices.Price, error) {
		asked = to
		var out []prices.Price
		for t0 := from; t0.Before(to) && t0.Before(from.Add(time.Duration(hours)*time.Hour)); t0 = t0.Add(15 * time.Minute) {
			out = append(out, prices.Price{Start: t0, End: t0.Add(15 * time.Minute), Spot: 0.5, Total: price(t0), Forecast: true})
		}
		return out, nil
	}}, store)
	doc, err := svc.Build(50, true, cars...)
	if err != nil {
		t.Fatal(err)
	}
	return doc, asked
}

// A plan that stopped 48 hours on would empty the battery by then, in the middle of an evening.
func TestBuildEndsAtMidnight(t *testing.T) {
	flat := func(time.Time) float64 { return 1 }
	doc, asked := buildWith(t, 100, flat)
	h, m, s := doc.End.Clock()
	if h+m+s != 0 || doc.End.Sub(doc.Start) < 47*time.Hour || doc.End.Sub(doc.Start) > 72*time.Hour || !asked.Equal(doc.End) {
		t.Fatalf("%s to %s, prices asked to %s", doc.Start, doc.End, asked)
	}
	if doc, _ := buildWith(t, 30, flat); doc.End.Sub(doc.Start) > 30*time.Hour {
		t.Fatalf("goes on after the prices end: %s to %s", doc.Start, doc.End)
	}
}

// The longer plan doesn't put the car off for a cheap hour after the 48th.
func TestCarChargesWithinCarWindow(t *testing.T) {
	first := time.Now().UTC().Truncate(30 * time.Minute)
	limit := first.Add(48 * time.Hour)
	if planEnd(first).Equal(limit) {
		t.Skip("the plan is 48 hours when it is made at midnight")
	}
	doc, _ := buildWith(t, 100, func(at time.Time) float64 {
		if !at.Before(limit) {
			return 0.1
		}
		return 1
	}, CarInput{Plugged: true, SOC: 60, SOCKnown: true, TargetSOC: 70})
	n := 0
	for _, sl := range doc.Slots {
		if sl.CarKW > 0 {
			n++
			if sl.End.After(limit) {
				t.Errorf("the car charges at %s, after %s", sl.Start, limit)
			}
		}
	}
	if n == 0 {
		t.Fatal("no car charging planned")
	}
}
