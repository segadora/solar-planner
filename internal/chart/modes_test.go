package chart

import (
	"math"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

func span(start, end time.Time, class, label, src string) planner.ModeSpan {
	return planner.ModeSpan{Start: start, End: end, Mode: "Battery first", Class: class, Label: label, Source: src}
}

func TestPlanWindowHistoryBlocks(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(12 * time.Hour),
		TableBlocks: []planner.Block{{Start: start, End: start.Add(time.Hour), Class: "hold", Label: "plan"}},
		Slots:       []planner.SlotView{{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute)}}},
	}
	hist := HistoricalData{
		Prices: []prices.Price{{Start: start.Add(-30 * time.Minute), End: start, Total: 3, Spot: 1}},
		Modes: []planner.ModeSpan{
			span(day.Add(-time.Hour), day.Add(time.Hour), "hold", "hold", "plan"),                 // starts before the window
			span(day.Add(time.Hour), day.Add(2*time.Hour), "hold", "hold", "plan"),                // adjacent, same class: merges
			span(day.Add(3*time.Hour), day.Add(4*time.Hour), "gridfirst", "Grid first", "manual"), // separate
			span(start.Add(-time.Hour), start.Add(time.Hour), "batfirst", "charge", "plan"),       // runs past plan start
		},
	}
	d := PlanWindow(p, day, day.Add(24*time.Hour), hist)
	if len(d.Blocks) != 4 { // 3 history + 1 plan
		t.Fatalf("blocks = %+v", d.Blocks)
	}
	h := d.Blocks[0]
	if h.T != day.UnixMilli() || h.End != day.Add(2*time.Hour).UnixMilli() || h.Class != "hold" {
		t.Errorf("merged/clipped block = %+v", h)
	}
	last := d.Blocks[2]
	if last.End != start.UnixMilli() {
		t.Errorf("history block must end at plan start, got %+v", last)
	}
	for _, b := range d.Blocks[:3] {
		if b.End > start.UnixMilli() {
			t.Errorf("history block overlaps the plan: %+v", b)
		}
	}
	if d.Blocks[3].Label != "plan" {
		t.Errorf("plan block must follow history: %+v", d.Blocks[3])
	}
}

func TestPlanWindowHistoryPointsCarryMode(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	p := &planner.Plan{Start: start, End: start.Add(6 * time.Hour)}
	hist := HistoricalData{
		Prices: []prices.Price{
			{Start: start.Add(-30 * time.Minute), End: start.Add(-15 * time.Minute), Total: 3},
			{Start: start.Add(-15 * time.Minute), End: start, Total: 3},
		},
		Modes: []planner.ModeSpan{span(start.Add(-40*time.Minute), start.Add(-20*time.Minute), "hold", "hold", "guard")},
	}
	d := PlanWindow(p, start.Add(-time.Hour), start.Add(time.Hour), hist)
	if len(d.Points) != 2 {
		t.Fatalf("points = %+v", d.Points)
	}
	if d.Points[0].ModeClass != "hold" || d.Points[0].Source != "guard" || d.Points[0].Mode != "Battery first" {
		t.Errorf("first point = %+v", d.Points[0])
	}
	if d.Points[1].ModeClass != "" || d.Points[1].Mode != "" {
		t.Errorf("point without a span must have no mode: %+v", d.Points[1])
	}
}

func TestPlanWindowPriceOnlyAfterPlanEnd(t *testing.T) {
	start := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC) // plan ends at midnight
	p := &planner.Plan{
		Start: start, End: end,
		Settings: planner.Settings{SellFee: 0.1},
		Slots:    []planner.SlotView{{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute)}, SOC0: 50}},
	}
	hist := HistoricalData{Prices: []prices.Price{
		{Start: end, End: end.Add(15 * time.Minute), Total: 2, Spot: 1, Forecast: true},
		{Start: end.Add(15 * time.Minute), End: end.Add(30 * time.Minute), Total: 3, Spot: 1.5},
	}}
	d := PlanWindow(p, end, end.Add(24*time.Hour), hist)
	if len(d.Points) != 2 {
		t.Fatalf("points = %+v", d.Points)
	}
	a := d.Points[0]
	if a.Buy != 2 || a.Sell != 0.9 || !a.Forecast || a.SOC != nil || a.ActualSOC != nil || a.Mode != "" || a.ModeClass != "" {
		t.Errorf("price-only point = %+v", a)
	}
}

func TestHistoryBlocksGapDoesNotMerge(t *testing.T) {
	d := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	spans := []planner.ModeSpan{
		span(d, d.Add(time.Hour), "hold", "hold", "plan"),
		span(d.Add(2*time.Hour), d.Add(3*time.Hour), "hold", "hold", "plan"),
	}
	got := historyBlocks(spans, d.UnixMilli(), d.Add(24*time.Hour).UnixMilli())
	if len(got) != 2 {
		t.Fatalf("blocks = %+v, want 2", got)
	}
}

func TestHistoryBlocksOverlapAndOrder(t *testing.T) {
	d := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	spans := []planner.ModeSpan{ // unsorted, overlapping
		span(d.Add(30*time.Minute), d.Add(2*time.Hour), "gridfirst", "Grid first", "plan"),
		span(d, d.Add(time.Hour), "hold", "hold", "plan"),
	}
	got := historyBlocks(spans, d.UnixMilli(), d.Add(24*time.Hour).UnixMilli())
	if len(got) != 2 {
		t.Fatalf("blocks = %+v", got)
	}
	if got[0].Class != "hold" || got[1].T != got[0].End || got[1].End != d.Add(2*time.Hour).UnixMilli() {
		t.Fatalf("blocks = %+v", got)
	}
}

func TestHistoryBlocksZeroLengthAndClipping(t *testing.T) {
	d := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	spans := []planner.ModeSpan{
		span(d.Add(time.Hour), d.Add(time.Hour), "hold", "hold", "plan"), // zero length
		span(d.Add(-time.Hour), d.Add(time.Hour), "hold", "hold", "plan"),
		span(d.Add(23*time.Hour), d.Add(25*time.Hour), "gridfirst", "Grid first", "plan"),
	}
	got := historyBlocks(spans, d.UnixMilli(), d.Add(24*time.Hour).UnixMilli())
	if len(got) != 2 || got[0].T != d.UnixMilli() || got[0].End != d.Add(time.Hour).UnixMilli() ||
		got[1].T != d.Add(23*time.Hour).UnixMilli() || got[1].End != d.Add(24*time.Hour).UnixMilli() {
		t.Fatalf("blocks = %+v", got)
	}
}

func tailPlan(start time.Time, slots int) *planner.Plan {
	p := &planner.Plan{Start: start}
	for i := 0; i < slots; i++ {
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		p.Slots = append(p.Slots, planner.SlotView{Slot: planner.Slot{Start: s, End: s.Add(30 * time.Minute)}, SOC0: 40, SOC1: 55})
	}
	p.End = start.Add(time.Duration(slots) * 30 * time.Minute)
	return p
}

func TestPriceTail(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	p := tailPlan(start, 2)
	p.Settings.SellFee = 0.05
	var ps []prices.Price
	for t0 := start; t0.Before(start.Add(3 * time.Hour)); t0 = t0.Add(15 * time.Minute) {
		ps = append(ps, prices.Price{Start: t0, End: t0.Add(15 * time.Minute), Total: 2, Spot: 1, FeedIn: 0.1,
			Forecast: !t0.Before(start.Add(2 * time.Hour))})
	}
	got := PriceTail(p, ps, start, start.Add(3*time.Hour))
	if len(got) != 8 {
		t.Fatalf("%d points, want 8", len(got))
	}
	if got[0].T != p.End.UnixMilli() {
		t.Errorf("first point starts %d, want the plan end %d", got[0].T, p.End.UnixMilli())
	}
	if want := start.Add(3 * time.Hour).UnixMilli(); got[7].End != want {
		t.Errorf("last point ends %d, want %d", got[7].End, want)
	}
	for i, pt := range got {
		if pt.SOC != nil {
			t.Errorf("point %d has SOC %v, want none", i, *pt.SOC)
		}
		if pt.Buy != 2 {
			t.Errorf("point %d Buy = %v, want 2", i, pt.Buy)
		}
		if want := 0.9 - p.Settings.SellFee; math.Abs(pt.Sell-want) > 1e-9 {
			t.Errorf("point %d Sell = %v, want %v", i, pt.Sell, want)
		}
		if want := i >= 4; pt.Forecast != want {
			t.Errorf("point %d Forecast = %v, want %v", i, pt.Forecast, want)
		}
	}
	// Nothing after the plan: an empty list, which is [] in JSON, not null.
	if got := PriceTail(p, ps, start, p.End); got == nil || len(got) != 0 {
		t.Errorf("PriceTail up to the plan end = %#v, want an empty list", got)
	}
}

func TestPlanWindowTailMovesClosingSOC(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	p := tailPlan(start, 2)
	var ps []prices.Price
	for t0 := start; t0.Before(start.Add(3 * time.Hour)); t0 = t0.Add(15 * time.Minute) {
		ps = append(ps, prices.Price{Start: t0, End: t0.Add(15 * time.Minute), Total: 2, Spot: 1})
	}
	d := PlanWindow(p, start, start.Add(3*time.Hour), HistoricalData{Prices: ps})
	seen := map[int64]bool{}
	for _, pt := range d.Points {
		if seen[pt.T] {
			t.Fatalf("two points share T=%d", pt.T)
		}
		seen[pt.T] = true
	}
	end := p.End.UnixMilli()
	found := false
	for _, pt := range d.Points {
		if pt.T == end {
			found = true
			if pt.SOC == nil || *pt.SOC != 55 {
				t.Fatalf("point at plan end SOC = %v, want 55", pt.SOC)
			}
		}
	}
	if !found {
		t.Fatal("no point at plan end")
	}
}

func TestPlanWindowNoTailKeepsClosingPoint(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	p := tailPlan(start, 2)
	d := PlanWindow(p, start, p.End.Add(time.Hour), HistoricalData{})
	last := d.Points[len(d.Points)-1]
	if last.T != p.End.UnixMilli() || last.End != last.T || last.SOC == nil || *last.SOC != 55 {
		t.Fatalf("closing point = %+v", last)
	}
}

func TestPlanWindowTailAfterPlanEndingInsideInterval(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	// Plan ends 10 min into the 12:30 half hour, inside a 15 min interval.
	p := tailPlan(start, 1)
	p.End = start.Add(40 * time.Minute)
	p.Slots[0].End = p.End
	var ps []prices.Price
	for t0 := start; t0.Before(start.Add(2 * time.Hour)); t0 = t0.Add(15 * time.Minute) {
		ps = append(ps, prices.Price{Start: t0, End: t0.Add(15 * time.Minute), Total: 2, Spot: 1})
	}
	d := PlanWindow(p, start, start.Add(2*time.Hour), HistoricalData{Prices: ps})
	var lastPlanEnd int64
	for _, pt := range d.Points {
		if pt.SOC != nil && pt.End > pt.T && pt.End > lastPlanEnd {
			lastPlanEnd = pt.End
		}
	}
	nextBoundary := start.Add(45 * time.Minute).UnixMilli()
	for _, pt := range d.Points {
		if pt.SOC == nil && pt.T < p.End.UnixMilli() && pt.End > pt.T {
			t.Fatalf("price-only point %+v starts inside the plan", pt)
		}
		if pt.SOC == nil && pt.T >= p.End.UnixMilli() && pt.T < nextBoundary {
			t.Fatalf("tail point %+v starts before the next interval boundary", pt)
		}
	}
	if lastPlanEnd > nextBoundary {
		t.Fatalf("last plan row ends %d past the tail start %d", lastPlanEnd, nextBoundary)
	}
}
