package chart

import (
	"math"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

func TestPlanWindowClipsModeBandsAndFiltersPrices(t *testing.T) {
	start := time.Date(2026, 11, 18, 14, 45, 0, 0, time.UTC)
	for _, hours := range []int{12, 24, 48} {
		end := start.Add(time.Duration(hours) * time.Hour)
		p := &planner.Plan{
			Start: start, End: end.Add(time.Hour), ForecastFrom: end,
			TableBlocks: []planner.Block{{Start: start, End: end.Add(time.Hour)}},
			Slots: []planner.SlotView{
				{Slot: planner.Slot{Start: end.Add(-15 * time.Minute), End: end.Add(15 * time.Minute), Buy: 2}},
				{Slot: planner.Slot{Start: end.Add(15 * time.Minute), End: end.Add(45 * time.Minute), Buy: 8}},
			},
		}
		d := PlanWindow(p, start, end, HistoricalData{})
		if d.Start != start.UnixMilli() || d.End != end.UnixMilli() || len(d.Blocks) != 1 || d.Blocks[0].End != d.End {
			t.Fatalf("%d h: want chart and mode band to end together, got %+v", hours, d)
		}
		if len(d.Points) != 1 || d.MaxPrice != 2 || d.ForecastFrom != 0 {
			t.Fatalf("%d h: prices beyond the cutoff affected the chart: %+v", hours, d)
		}
	}
}

func TestPlanWindowHistoricalPointsHaveNoPlannedSOC(t *testing.T) {
	start := time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC)
	end := start.Add(6 * time.Hour)
	p := &planner.Plan{
		Start: start,
		End:   start.Add(12 * time.Hour),
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 2}, SOC0: 61, SOC1: 80},
		},
	}
	// A historical price period ending at 05:30 (before the plan starts at 06:00)
	// with a measured SOC of 75 %.
	hist := HistoricalData{
		Prices: []prices.Price{{Start: start.Add(-30 * time.Minute), End: start, Total: 3, Spot: 1}},
		SOC:    map[int64]float64{start.UnixMilli(): 75},
	}
	d := PlanWindow(p, start.Add(-time.Hour), end, hist)
	if len(d.Points) != 3 {
		t.Fatalf("want one historical and two plan points, got %d: %+v", len(d.Points), d.Points)
	}
	histPt, planPt := d.Points[0], d.Points[1]
	if histPt.SOC != nil {
		t.Errorf("historical point must have no planned SOC, got %v", *histPt.SOC)
	}
	if histPt.ActualSOC == nil || *histPt.ActualSOC != 75 {
		t.Errorf("historical point should carry the measured SOC 75, got %v", histPt.ActualSOC)
	}
	if planPt.SOC == nil || *planPt.SOC != 61 {
		t.Errorf("plan point should carry the SOC at the slot start (61), got %v", planPt.SOC)
	}
	// The extra terminal point closes the line at the plan horizon with the
	// last slot's end level (SOC1).
	if endPt := d.Points[2]; endPt.SOC == nil || *endPt.SOC != 80 {
		t.Errorf("terminal plan point should carry the slot end SOC (80), got %v", endPt.SOC)
	}
}

// The measured SOC is published a few minutes after each half hour, so the
// periods between the last reading and "now" have no value. They stay empty
// (the chart joins the readings across them), and the plan point at "now"
// carries the live SOC, so the actual line reaches the plan start.
func TestPlanWindowBridgesActualSOCToPlanStart(t *testing.T) {
	now := time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC)
	var prices15 []prices.Price
	for i := 0; i < 4; i++ {
		s := now.Add(time.Duration(i-4) * 15 * time.Minute)
		prices15 = append(prices15, prices.Price{Start: s, End: s.Add(15 * time.Minute), Total: 2})
	}
	p := &planner.Plan{
		Start: now, End: now.Add(time.Hour), SOC: 62, SOCKnown: true,
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: now, End: now.Add(30 * time.Minute), Buy: 2}, SOC0: 62, SOC1: 58},
		},
	}
	// 05:30 measured; 06:00 (the current period) is not published yet.
	hist := HistoricalData{
		Prices: prices15,
		SOC:    map[int64]float64{now.Add(-30 * time.Minute).UnixMilli(): 61},
	}
	d := PlanWindow(p, now.Add(-2*time.Hour), now.Add(time.Hour), hist)
	if len(d.Points) != 6 {
		t.Fatalf("want 4 historical + 2 plan points, got %d: %+v", len(d.Points), d.Points)
	}
	// The two trailing historical periods (05:30-05:45 and 05:45-06:00) have
	// no measurement and get no invented one.
	for _, i := range []int{2, 3} {
		if d.Points[i].ActualSOC != nil {
			t.Errorf("trailing period %d has no measurement, got %v", i, *d.Points[i].ActualSOC)
		}
	}
	// The plan point at "now" doubles as the bridge for the actual line.
	planPt := d.Points[4]
	if planPt.ActualSOC == nil || *planPt.ActualSOC != 62 {
		t.Errorf("first plan point should carry the live SOC 62, got %v", planPt.ActualSOC)
	}
	if planPt.SOC == nil || *planPt.SOC != 62 {
		t.Errorf("first plan point should plot the slot-start SOC 62, got %v", planPt.SOC)
	}
}

// A hole in the measured history gets no values: no flat line that pretends
// the battery held its level. The chart draws a straight line from the last
// reading to the next one instead.
func TestPlanWindowInventsNoSOCInGaps(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	from := now.Add(-4 * time.Hour) // 08:00
	var prices15 []prices.Price
	for i := 0; i < 16; i++ { // 08:00..12:00 in 15 min steps
		s := from.Add(time.Duration(i) * 15 * time.Minute)
		prices15 = append(prices15, prices.Price{Start: s, End: s.Add(15 * time.Minute), Total: 2})
	}
	p := &planner.Plan{Start: now, End: now.Add(time.Hour)}
	// Only the 08:15-08:30 period is measured; then a three-hour hole.
	hist := HistoricalData{
		Prices: prices15,
		SOC:    map[int64]float64{now.Add(-210 * time.Minute).UnixMilli(): 70}, // 08:30
	}
	d := PlanWindow(p, from, now, hist)
	// Only the two rows of the measured half hour carry the reading.
	for i, pt := range d.Points {
		measured := i == 0 || i == 1
		if (pt.ActualSOC != nil) != measured {
			t.Errorf("period %d: ActualSOC = %v, want a value only for the measured half hour", i, pt.ActualSOC)
		}
	}
}

// The plan is half-hourly but prices are per 15 min, so the plan bars must be
// drawn per price interval instead of as the half-hour average: the published
// and forecast parts of the chart then share one resolution.
func TestPlanWindowSplitsSlotsIntoPriceIntervals(t *testing.T) {
	start := time.Date(2026, 11, 18, 22, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(time.Hour),
		Settings: planner.Settings{SellFee: 0.05},
		Slots: []planner.SlotView{{
			Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 2.5, Sell: 1.2, PV: 0.4, Load: 1.1},
			SOC0: 40, SOC1: 55, ModeClass: "batfirst",
			Step: planner.Step{Import: 4, Export: 0, Cost: 10},
		}},
	}
	hist := HistoricalData{Prices: []prices.Price{
		{Start: start, End: start.Add(15 * time.Minute), Total: 3, Spot: 1.25},
		{Start: start.Add(15 * time.Minute), End: start.Add(30 * time.Minute), Total: 1, Spot: 0.5, Forecast: true},
	}}
	d := PlanWindow(p, start, start.Add(time.Hour), hist)
	// Two price rows plus the terminal point that closes the planned line.
	if len(d.Points) != 3 {
		t.Fatalf("want two price rows and a terminal point, got %d: %+v", len(d.Points), d.Points)
	}
	first, second := d.Points[0], d.Points[1]
	if first.Buy != 3 || second.Buy != 1 {
		t.Errorf("bars should use the 15 min prices, got %v and %v", first.Buy, second.Buy)
	}
	if first.Forecast || !second.Forecast {
		t.Errorf("forecast flag should follow the price interval, got %v and %v", first.Forecast, second.Forecast)
	}
	// The planned line runs straight from this slot's start level (40) to the
	// next point's (55), so the second row sits halfway between them.
	if first.SOC == nil || *first.SOC != 40 || second.SOC == nil || *second.SOC != 47.5 {
		t.Errorf("battery level should interpolate across the slot, got %v and %v", first.SOC, second.SOC)
	}
	if first.Import != 2 || second.Import != 2 {
		t.Errorf("import should be shared out by interval, got %v and %v", first.Import, second.Import)
	}
	// Cost follows the price: 3 kr of 4 kr total across the slot, 1 kr of 4 kr.
	if first.Cost != 7.5 || second.Cost != 2.5 {
		t.Errorf("cost should follow the interval price, got %v and %v", first.Cost, second.Cost)
	}
	// The sell price keeps the export fee the optimiser subtracted from spot.
	if first.Sell != 1.2 || second.Sell != 0.45 {
		t.Errorf("sell price should subtract the export fee, got %v and %v", first.Sell, second.Sell)
	}
	if d.MaxPrice != 3 {
		t.Errorf("max price should come from the 15 min bars, got %v", d.MaxPrice)
	}
}

// The slot in progress starts at "now", which is not on a price boundary, so
// only the price interval that begins inside it is known: the bar must use that
// interval's price rather than the half-hour average, like every later bar.
func TestPlanWindowSplitsPartlyElapsedSlot(t *testing.T) {
	now := time.Date(2026, 11, 18, 22, 12, 0, 0, time.UTC)
	start := now.Truncate(time.Hour) // the 22:00 price interval begins before now
	p := &planner.Plan{
		Start: now, End: start.Add(2 * time.Hour),
		Slots: []planner.SlotView{
			// The slot in progress is clipped at "now" and ends on the half hour.
			{Slot: planner.Slot{Start: now, End: start.Add(30 * time.Minute), Buy: 2.9, Sell: 1.2}, SOC0: 50, SOC1: 51},
			{Slot: planner.Slot{Start: start.Add(30 * time.Minute), End: start.Add(time.Hour), Buy: 2.2, Sell: 1.0}, SOC0: 51, SOC1: 52},
		},
	}
	hist := HistoricalData{Prices: []prices.Price{
		{Start: start, End: start.Add(15 * time.Minute), Total: 3.3, Spot: 2},
		{Start: start.Add(15 * time.Minute), End: start.Add(30 * time.Minute), Total: 2.5, Spot: 1.4},
		{Start: start.Add(30 * time.Minute), End: start.Add(45 * time.Minute), Total: 2.4, Spot: 1.3},
		{Start: start.Add(45 * time.Minute), End: start.Add(time.Hour), Total: 2.0, Spot: 1.1},
	}}
	d := PlanWindow(p, now, start.Add(2*time.Hour), hist)
	// 22:30, 22:45 are the intervals inside the slot after "now".
	if len(d.Points) == 0 {
		t.Fatal("no points")
	}
	// The interval covering "now" (22:00-22:15) and the one after it are the
	// slot's prices; the half-hour average (2.9) must not appear.
	first, second := d.Points[0], d.Points[1]
	if first.T != start.UnixMilli() || first.End != start.Add(15*time.Minute).UnixMilli() || first.Buy != 3.3 {
		t.Fatalf("first bar should be the 22:00 interval at its own price, got %+v", first)
	}
	if second.T != start.Add(15*time.Minute).UnixMilli() || second.End != start.Add(30*time.Minute).UnixMilli() || second.Buy != 2.5 {
		t.Fatalf("second bar should be the 22:15 interval at its own price, got %+v", second)
	}
}

// A row's battery level interpolates towards the next slot, not only towards
// the terminal point, so the planned line runs straight through the horizon.
func TestPlanWindowInterpolatesBatteryBetweenSlots(t *testing.T) {
	start := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(time.Hour),
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 2}, SOC0: 20, SOC1: 30},
			{Slot: planner.Slot{Start: start.Add(30 * time.Minute), End: start.Add(time.Hour), Buy: 2}, SOC0: 30, SOC1: 40},
		},
	}
	var ps []prices.Price
	for i := 0; i < 4; i++ {
		s := start.Add(time.Duration(i) * 15 * time.Minute)
		ps = append(ps, prices.Price{Start: s, End: s.Add(15 * time.Minute), Total: 2})
	}
	d := PlanWindow(p, start, start.Add(time.Hour), HistoricalData{Prices: ps})
	// 10:00, 10:15 of slot one, then 10:30, 10:45 of slot two.
	want := []float64{20, 25, 30, 35}
	if len(d.Points) < len(want) {
		t.Fatalf("want at least %d rows, got %d", len(want), len(d.Points))
	}
	for i, w := range want {
		if d.Points[i].SOC == nil || *d.Points[i].SOC != w {
			t.Errorf("row %d: want battery %.0f, got %v", i, w, d.Points[i].SOC)
		}
	}
}

// Measured SOC is published per half hour, so both 15 min rows of a half hour
// carry that half hour's reading.
func TestPlanWindowSplitRowsShareHalfHourSOC(t *testing.T) {
	start := time.Date(2026, 11, 18, 4, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(time.Hour),
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 2}, SOC0: 55, SOC1: 54},
		},
	}
	ps := []prices.Price{
		{Start: start, End: start.Add(15 * time.Minute), Total: 2},
		{Start: start.Add(15 * time.Minute), End: start.Add(30 * time.Minute), Total: 2},
	}
	hist := HistoricalData{Prices: ps, SOC: map[int64]float64{start.Add(30 * time.Minute).UnixMilli(): 54}}
	d := PlanWindow(p, start, start.Add(time.Hour), hist)
	for i := 0; i < 2; i++ {
		if d.Points[i].ActualSOC == nil || *d.Points[i].ActualSOC != 54 {
			t.Errorf("row %d should carry the half hour's measured 54, got %v", i, d.Points[i].ActualSOC)
		}
	}
}

// Before the 15 min market, spot was hourly: one price covers the half hour, so
// there is nothing to split and the point must come through untouched.
func TestPlanWindowKeepsSlotWithSingleHourlyPrice(t *testing.T) {
	start := time.Date(2024, 6, 3, 10, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(30 * time.Minute),
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 2.2, Sell: 1.1}, SOC0: 60, SOC1: 59},
		},
	}
	hourly := prices.Price{Start: start, End: start.Add(time.Hour), Total: 2.2, Spot: 1.15}
	d := PlanWindow(p, start, start.Add(30*time.Minute), HistoricalData{Prices: []prices.Price{hourly}})
	if len(d.Points) != 2 { // the slot and the point that closes the line
		t.Fatalf("want the slot unchanged, got %d rows: %+v", len(d.Points), d.Points)
	}
	if got := d.Points[0]; got.T != start.UnixMilli() || got.End != start.Add(30*time.Minute).UnixMilli() ||
		got.Buy != 2.2 || got.Sell != 1.1 {
		t.Fatalf("hourly-covered slot should keep the plan's own price, got %+v", got)
	}
}

// Spot goes negative in Denmark, so a slot whose halves cancel out must keep the
// even split rather than scaling the cost by ~1/0.
func TestPlanWindowSplitsNegativePricesWithoutScalingCost(t *testing.T) {
	start := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(30 * time.Minute),
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 0.005, Sell: -0.1}, SOC0: 30, SOC1: 30,
				Step: planner.Step{Import: 4, Export: 1, Cost: 0.02}},
		},
	}
	hist := HistoricalData{Prices: []prices.Price{
		{Start: start, End: start.Add(15 * time.Minute), Total: 3.0, Spot: 2.9},
		{Start: start.Add(15 * time.Minute), End: start.Add(30 * time.Minute), Total: -2.99, Spot: -3.1},
	}}
	d := PlanWindow(p, start, start.Add(30*time.Minute), hist)
	if len(d.Points) != 3 { // the last one closes the line
		t.Fatalf("want two rows and the closing point, got %d", len(d.Points))
	}
	for i, row := range d.Points[:2] {
		if row.Cost != 0.01 {
			t.Errorf("row %d: mixed-sign prices keep the even cost split (0.01), got %v", i, row.Cost)
		}
	}
}

// Whatever the split does per row, the half hour's energy and cost must still
// add up to what the optimiser planned for the slot.
func TestPlanWindowSplitRowsAddUpToSlot(t *testing.T) {
	start := time.Date(2026, 11, 18, 18, 0, 0, 0, time.UTC)
	p := &planner.Plan{
		Start: start, End: start.Add(30 * time.Minute),
		Slots: []planner.SlotView{
			{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Buy: 3.5, Sell: 2}, SOC0: 40, SOC1: 44,
				Step: planner.Step{Import: 6, Export: 2, Cost: 12}},
		},
	}
	hist := HistoricalData{Prices: []prices.Price{
		{Start: start, End: start.Add(15 * time.Minute), Total: 5, Spot: 4},
		{Start: start.Add(15 * time.Minute), End: start.Add(30 * time.Minute), Total: 2, Spot: 1},
	}}
	d := PlanWindow(p, start, start.Add(30*time.Minute), hist)
	var imp, exp, cost float64
	for _, row := range d.Points {
		imp += row.Import
		exp += row.Export
		cost += row.Cost
	}
	if math.Abs(imp-6) > 1e-9 || math.Abs(exp-2) > 1e-9 || math.Abs(cost-12) > 1e-9 {
		t.Errorf("split rows must add up to the slot: import %v, export %v, cost %v", imp, exp, cost)
	}
}
