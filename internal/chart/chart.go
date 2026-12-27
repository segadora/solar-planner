// Package chart converts service view models into the compact JSON consumed by
// the Recharts bundle. The Go side no longer computes pixel coordinates.
package chart

import (
	"math"
	"sort"
	"time"

	"solar-planner/internal/forecast"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

type PlanPoint struct {
	T         int64    `json:"t"`
	End       int64    `json:"end"`
	Mode      string   `json:"mode"`
	ModeClass string   `json:"modeClass"`
	SOC       *float64 `json:"soc,omitempty"`       // nil for periods before the plan starts
	ActualSOC *float64 `json:"actualSoc,omitempty"` // nil when no measurement
	Buy       float64  `json:"buy"`
	Sell      float64  `json:"sell"`
	PV        float64  `json:"pv"`
	Load      float64  `json:"load"`
	Import    float64  `json:"import"`
	Export    float64  `json:"export"`
	Cost      float64  `json:"cost"`
	Forecast  bool     `json:"forecast"`
	Source    string   `json:"source"`
}

type PlanBlock struct {
	T       int64   `json:"t"`
	End     int64   `json:"end"`
	Mode    string  `json:"mode"`
	Label   string  `json:"label"`
	Class   string  `json:"class"`
	SOC0    float64 `json:"soc0"`
	SOC1    float64 `json:"soc1"`
	GridKWh float64 `json:"gridKwh"`
}

type PlanData struct {
	Start        int64       `json:"start"`
	End          int64       `json:"end"`
	Now          int64       `json:"now"`
	ForecastFrom int64       `json:"forecastFrom,omitempty"`
	Points       []PlanPoint `json:"points"`
	Blocks       []PlanBlock `json:"blocks"`    // what the battery does (and, in the past, recorded car periods)
	CarBlocks    []PlanBlock `json:"carBlocks"` // the car's planned sessions, drawn beside the battery's
	MaxPrice     float64     `json:"maxPrice"`
}

// HistoricalData contains prices and SOC measurements for periods before the plan starts.
type HistoricalData struct {
	Prices []prices.Price     // historical prices
	SOC    map[int64]float64  // period end (Unix millis) -> SOC %
	Modes  []planner.ModeSpan // modes automatic control actually ran
}

// socAt finds the SOC measurement for a given time by rounding to the nearest 30-min boundary.
// SOC is stored keyed by 30-min period ends (:00 and :30), so we find the matching period.
func socAt(soc map[int64]float64, endMs int64) (float64, bool) {
	// Round end time to the next 30-min boundary (the SOC period end)
	const halfHour = 30 * 60 * 1000 // 30 min in ms
	rounded := ((endMs + halfHour - 1) / halfHour) * halfHour
	v, ok := soc[rounded]
	return v, ok
}

// overlapMS is how many milliseconds of the price interval fall inside the
// plan point.
func overlapMS(pr prices.Price, pt PlanPoint) float64 {
	start := max(pr.Start.UnixMilli(), pt.T)
	end := min(pr.End.UnixMilli(), pt.End)
	if end <= start {
		return 0
	}
	return float64(end - start)
}

// splitPoint replaces a half-hourly plan point with one row per 15 min price
// interval it covers, so the chart draws the prices at the resolution they are
// published (or forecast) in rather than as a half-hour average. The mode and
// load figures describe the whole half hour, so they are repeated on each row;
// import and export are shared out by the row's share of the half hour and the
// cost by its share of the price, so the expensive interval carries more of it.
// The battery level is interpolated towards the next plan point so the planned
// line keeps its straight run instead of stepping, and the sell price keeps the
// export fee the optimiser planned with.
//
// A slot whose current price interval is its first one (a price that covers the
// whole half hour, as hourly spot did) is returned unchanged, as is one with no
// matching interval (a caller that supplies no price series).
func splitPoint(pt PlanPoint, next *PlanPoint, sellFee float64, priceAt map[int64]prices.Price) []PlanPoint {
	const q = int64(15 * time.Minute / time.Millisecond)
	// Start at the interval containing the slot start: the current slot begins
	// at "now", which is not on a price boundary, and the price covering those
	// minutes is the one published for the interval it falls in.
	first := pt.T - pt.T%q
	var ivs []prices.Price
	for t := first; t < pt.End; t += q {
		if pr, ok := priceAt[t]; ok {
			ivs = append(ivs, pr)
		}
	}
	// One interval starting at the slot's own start is a single price for the
	// whole slot: splitting would only repeat it.
	if len(ivs) == 0 || (len(ivs) == 1 && ivs[0].Start.UnixMilli() == pt.T) {
		return []PlanPoint{pt}
	}
	span := float64(pt.End - pt.T)
	// Weighting the cost by price only works when every interval is priced
	// positively: a negative spot (or a near-zero sum across a sign change)
	// would turn the weighting into a multiplier or a negative cost, so those
	// slots keep the even split.
	var priceSum float64
	weighted := true
	for _, pr := range ivs {
		if pr.Total < 0 {
			weighted = false
		}
		priceSum += pr.Total * overlapMS(pr, pt)
	}
	weighted = weighted && priceSum > 0
	out := make([]PlanPoint, 0, len(ivs))
	for _, pr := range ivs {
		row := pt
		row.T = pr.Start.UnixMilli()
		row.End = min(pr.End.UnixMilli(), pt.End)
		row.Buy, row.Sell, row.Forecast = pr.Total, pr.Spot-pr.FeedIn-sellFee, pr.Forecast
		// Share out the slot's energy by how much of the slot this row covers,
		// so a row that reaches outside a slot clipped at "now" takes only the
		// part the optimiser planned for.
		overlap := overlapMS(pr, pt)
		if span > 0 && overlap > 0 {
			share := overlap / span
			row.Import, row.Export, row.Cost = pt.Import*share, pt.Export*share, pt.Cost*share
			if weighted {
				// The optimiser priced the slot at its average, so weight the
				// cost by the price of each interval rather than splitting it
				// evenly across a slot whose halves differ.
				row.Cost = pt.Cost * pr.Total * overlap / priceSum
			}
		}
		if pt.SOC != nil && next != nil && next.SOC != nil && next.T > pt.T {
			// Straight run to the next plan point, clamped when this row
			// starts before the slot does.
			frac := math.Max(0, math.Min(1, float64(row.T-pt.T)/float64(next.T-pt.T)))
			soc := *pt.SOC + (*next.SOC-*pt.SOC)*frac
			row.SOC = &soc
		}
		out = append(out, row)
	}
	return out
}

// PlanWindow is the plan chart restricted to [from, to). The plan summary and
// control still use the full plan. Mode bands are clipped to the chart bounds.
// hist contains historical prices and SOC for periods before the plan starts.
func PlanWindow(p *planner.Plan, from, to time.Time, hist HistoricalData) PlanData {
	d := Plan(p)
	d.Start, d.End = from.UnixMilli(), to.UnixMilli()

	// Build historical points for periods before the plan starts
	var histPoints []PlanPoint
	haveMeasured := false
	for _, pr := range hist.Prices {
		startMs := pr.Start.UnixMilli()
		endMs := pr.End.UnixMilli()
		// Only include if before plan start and within chart window
		if endMs <= p.Start.UnixMilli() && startMs >= from.UnixMilli() && endMs <= to.UnixMilli() {
			pt := PlanPoint{
				T:        startMs,
				End:      endMs,
				Buy:      pr.Total,
				Sell:     pr.Spot - pr.FeedIn, // approximate: historical sell, without the extra sell fee
				Forecast: pr.Forecast,
			}
			if m := modeSpanAt(hist.Modes, startMs); m != nil {
				pt.Mode, pt.ModeClass, pt.Source = m.Mode, m.Class, m.Source
			}
			// Add actual SOC if we have a measurement
			if soc, ok := socAt(hist.SOC, endMs); ok {
				pt.ActualSOC = &soc
				haveMeasured = true
			}
			histPoints = append(histPoints, pt)
		}
	}
	// Periods without a measurement (the half hour in progress, a sparse or
	// interrupted history) stay empty: the chart joins the readings around
	// them with a straight line, so the measured line is one line without
	// inventing values the tooltip would show as measured.

	// The plan is half-hourly, but prices are published (and forecast) per
	// 15 min. Index them so each plan bar can be drawn at that resolution
	// instead of as a half-hour average.
	priceAt := make(map[int64]prices.Price, len(hist.Prices))
	for _, pr := range hist.Prices {
		priceAt[pr.Start.UnixMilli()] = pr
	}

	// Filter plan points to chart window, split them per price interval and
	// add actual SOC
	var planPoints []PlanPoint
	for i, pt := range d.Points {
		// The point that closes the line has no length: it belongs to a window
		// that ends with the plan.
		closing := pt.T == pt.End && pt.T == d.End
		if (pt.T < d.End || closing) && pt.End > d.Start {
			var next *PlanPoint
			if i+1 < len(d.Points) {
				next = &d.Points[i+1]
			}
			for _, row := range splitPoint(pt, next, p.Settings.SellFee, priceAt) {
				// Add actual SOC if we have a measurement for this period
				if soc, ok := socAt(hist.SOC, row.End); ok {
					row.ActualSOC = &soc
				}
				planPoints = append(planPoints, row)
			}
		}
	}
	// The first plan point sits at the plan start ("now"). Give it the live
	// SOC so the actual line runs on from the last reading and joins the
	// planned line there.
	if haveMeasured && p.SOCKnown && len(planPoints) > 0 {
		soc := p.SOC
		planPoints[0].ActualSOC = &soc
	}

	tailPoints := PriceTail(p, hist.Prices, from, to)

	// Combine historical, plan and price-only points
	// Plan() closes the line with a point at the plan end carrying the final
	// SOC. A price-only tail starts at that same instant: move the SOC onto the
	// first tail point so no two points share an x.
	if len(tailPoints) > 0 {
		if n := len(planPoints); n > 0 {
			if c := planPoints[n-1]; c.T == p.End.UnixMilli() && c.End == c.T && tailPoints[0].T == c.T {
				tailPoints[0].SOC = c.SOC
				planPoints = planPoints[:n-1]
			}
		}
	}
	d.Points = append(histPoints, planPoints...)
	d.Points = append(d.Points, tailPoints...)

	blocks := historyBlocks(hist.Modes, from.UnixMilli(), min(to.UnixMilli(), p.Start.UnixMilli()))
	for _, b := range d.Blocks {
		if b.T < d.End && b.End > d.Start {
			b.T = max(b.T, d.Start)
			b.End = min(b.End, d.End)
			blocks = append(blocks, b)
		}
	}
	d.Blocks = blocks
	d.MaxPrice = 0.5
	for _, pt := range d.Points {
		if pt.Buy > d.MaxPrice {
			d.MaxPrice = pt.Buy
		}
	}
	if d.ForecastFrom < d.Start || d.ForecastFrom >= d.End {
		d.ForecastFrom = 0
	}
	return d
}

// PriceTail is the prices in [from, to) after the plan's end (tomorrow before
// the plan reaches it). They have no plan to draw, so the points carry the
// price alone. Never nil, so it is a list in JSON.
func PriceTail(p *planner.Plan, ps []prices.Price, from, to time.Time) []PlanPoint {
	out := []PlanPoint{}
	for _, pr := range ps {
		startMs, endMs := pr.Start.UnixMilli(), pr.End.UnixMilli()
		if startMs >= max(from.UnixMilli(), p.End.UnixMilli()) && endMs <= to.UnixMilli() {
			out = append(out, PlanPoint{
				T: startMs, End: endMs, Buy: pr.Total, Sell: pr.Spot - pr.FeedIn - p.Settings.SellFee, Forecast: pr.Forecast,
			})
		}
	}
	return out
}

// modeSpanAt is the recorded span covering t (Unix millis), nil when none.
func modeSpanAt(spans []planner.ModeSpan, t int64) *planner.ModeSpan {
	for i := range spans {
		if spans[i].Start.UnixMilli() <= t && t < spans[i].End.UnixMilli() {
			return &spans[i]
		}
	}
	return nil
}

// historyBlocks turns recorded mode spans into bands clipped to [from, to)
// (Unix millis), merging neighbours of the same class that touch.
func historyBlocks(spans []planner.ModeSpan, from, to int64) []PlanBlock {
	sorted := make([]planner.ModeSpan, 0, len(spans))
	for _, sp := range spans {
		if sp.End.After(sp.Start) {
			sorted = append(sorted, sp)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Start.Before(sorted[j].Start) })
	var out []PlanBlock
	for _, sp := range sorted {
		a, b := max(sp.Start.UnixMilli(), from), min(sp.End.UnixMilli(), to)
		if n := len(out); n > 0 {
			a = max(a, out[n-1].End) // never overlap the previous block
		}
		if b <= a {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Class == sp.Class && out[n-1].End == a {
			out[n-1].End = b
			continue
		}
		out = append(out, PlanBlock{T: a, End: b, Mode: sp.Mode, Label: sp.Label, Class: sp.Class})
	}
	return out
}

func Plan(p *planner.Plan) PlanData {
	d := PlanData{Start: p.Start.UnixMilli(), End: p.End.UnixMilli(), Now: time.Now().UnixMilli()}
	if !p.ForecastFrom.IsZero() {
		d.ForecastFrom = p.ForecastFrom.UnixMilli()
	}
	for _, v := range p.Slots {
		// Plot the SOC at the start of the slot: that is the level when the
		// half hour begins, so the planned line meets the measured line at
		// "now" instead of starting one slot later at a lower level.
		soc0 := v.SOC0
		d.Points = append(d.Points, PlanPoint{
			T: v.Start.UnixMilli(), End: v.End.UnixMilli(), Mode: v.Mode.String(),
			ModeClass: v.ModeClass, SOC: &soc0, Buy: v.Buy, Sell: v.Sell, PV: v.PV, Load: v.Load,
			Import: v.Step.Import, Export: v.Step.Export, Cost: v.Step.Cost,
			Forecast: v.Forecast, Source: v.Source,
		})
	}
	// The start-of-slot values above leave the last slot's end level out.
	// Close the planned line at the plan horizon so the final SOC (e.g. the
	// target of a last-minute charge) is represented. It has no length, so no
	// energy or cost either.
	if n := len(p.Slots); n > 0 {
		last := p.Slots[n-1]
		soc1 := last.SOC1
		d.Points = append(d.Points, PlanPoint{
			T: last.End.UnixMilli(), End: last.End.UnixMilli(), Mode: last.Mode.String(),
			ModeClass: last.ModeClass, SOC: &soc1, Buy: last.Buy, Sell: last.Sell, PV: last.PV, Load: last.Load,
			Forecast: last.Forecast, Source: last.Source,
		})
	}
	for _, b := range p.TableBlocks {
		d.Blocks = append(d.Blocks, PlanBlock{
			T: b.Start.UnixMilli(), End: b.End.UnixMilli(), Mode: b.Mode.String(),
			Label: b.Label, Class: b.Class, SOC0: b.SOC0, SOC1: b.SOC1, GridKWh: b.GridKWh,
		})
	}
	for _, b := range p.CarBlocks {
		d.CarBlocks = append(d.CarBlocks, PlanBlock{
			T: b.Start.UnixMilli(), End: b.End.UnixMilli(), Label: b.Label, Class: b.Class,
			SOC0: b.CarSOC0, SOC1: b.CarSOC1, GridKWh: b.GridKWh,
		})
	}
	d.MaxPrice = p.MaxPrice
	return d
}

type PricePoint struct {
	T        int64   `json:"t"`
	End      int64   `json:"end"`
	Total    float64 `json:"total"`
	Spot     float64 `json:"spot"`
	Grid     float64 `json:"grid"`
	System   float64 `json:"system"`
	Markup   float64 `json:"markup"`
	VAT      float64 `json:"vat"`
	Tier     string  `json:"tier"`
	Forecast bool    `json:"forecast"`
}

type PricesData struct {
	Now          int64        `json:"now"`
	ForecastFrom int64        `json:"forecastFrom,omitempty"`
	Points       []PricePoint `json:"points"`
	MinY         float64      `json:"minY"`
	MaxY         float64      `json:"maxY"`
}

func Prices(s *prices.Summary) PricesData {
	d := PricesData{Now: time.Now().UnixMilli(), MinY: s.MinY, MaxY: s.MaxY}
	if !s.ForecastFrom.IsZero() {
		d.ForecastFrom = s.ForecastFrom.UnixMilli()
	}
	for _, p := range s.Series {
		d.Points = append(d.Points, PricePoint{
			T: p.Start.UnixMilli(), End: p.End.UnixMilli(), Total: p.Total, Spot: p.Spot,
			Grid: p.Grid, System: p.System, Markup: p.Markup, VAT: p.VAT,
			Tier: p.Tier, Forecast: p.Forecast,
		})
	}
	return d
}

type SolarPoint struct {
	T           int64   `json:"t"`
	End         int64   `json:"end"`
	P50         float64 `json:"p50"`
	P10         float64 `json:"p10"`
	P90         float64 `json:"p90"`
	Actual      float64 `json:"actual"`
	HasActual   bool    `json:"hasActual"`
	HasForecast bool    `json:"hasForecast"`
}

type SolarData struct {
	Now    int64        `json:"now"`
	Points []SolarPoint `json:"points"`
}

func Solar(s *forecast.Summary) SolarData {
	d := SolarData{Now: time.Now().UnixMilli()}
	for _, p := range s.Series {
		d.Points = append(d.Points, SolarPoint{
			T: p.Start.UnixMilli(), End: p.End.UnixMilli(), P50: p.P50, P10: p.P10, P90: p.P90,
			Actual: p.Actual, HasActual: p.HasActual, HasForecast: p.HasForecast,
		})
	}
	return d
}
