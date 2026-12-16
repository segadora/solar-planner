package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	"solar-planner/internal/ai"
	"solar-planner/internal/integrations"
	"solar-planner/internal/planner"
	"solar-planner/internal/savings"
)

// AIPrompt builds a compact JSON description of the current plan. Only plan
// data is sent; API keys and site credentials are never included.
func AIPrompt(p *planner.Plan) (string, error) {
	if p == nil || len(p.Slots) == 0 {
		return "", errors.New("the plan is empty")
	}
	type slot struct {
		Start      string  `json:"start"`
		End        string  `json:"end"`
		Mode       string  `json:"mode"`
		GridCharge bool    `json:"grid_charge"`
		ChargeRate float64 `json:"charge_rate,omitempty"`
		Battery    float64 `json:"battery_pct"`
		Buy        float64 `json:"buy_kr_kwh"`
		Sell       float64 `json:"sell_kr_kwh"`
		PV         float64 `json:"pv_kw"`
		Load       float64 `json:"load_kw"`
		Car        float64 `json:"car_kw,omitempty"` // part of import_kwh; the battery never feeds it
		Import     float64 `json:"import_kwh"`
		Export     float64 `json:"export_kwh"`
		Cost       float64 `json:"cost_kr"`
		Forecast   bool    `json:"forecast_price"`
		Source     string  `json:"source"`
	}
	slots := make([]slot, 0, len(p.Slots))
	for _, v := range p.Slots {
		// v.Rate is the configured Battery first rate even on a hold slot, so
		// only report it where it is actually used; otherwise the payload would
		// say "holding" and "charge rate 60 %" about the same half-hour.
		rate := 0.0
		if v.Charging {
			rate = round1(v.Rate)
		}
		slots = append(slots, slot{
			Start: v.Start.Format(time.RFC3339), End: v.End.Format(time.RFC3339),
			Mode: planner.ModeName(v.Mode), GridCharge: v.Charging, ChargeRate: rate,
			Battery: round1(v.SOC1),
			Buy:     v.Buy, Sell: v.Sell, PV: v.PV, Load: v.Load, Car: v.CarKW,
			Import: v.Step.Import, Export: v.Step.Export, Cost: v.Step.Cost,
			Forecast: v.Forecast, Source: v.Source,
		})
	}
	type block struct {
		Start      string  `json:"start"`
		End        string  `json:"end"`
		Mode       string  `json:"mode"`
		Label      string  `json:"label"`
		ChargeRate float64 `json:"charge_rate,omitempty"`
		SOC0       float64 `json:"soc_start"`
		SOC1       float64 `json:"soc_end"`
	}
	blocks := make([]block, 0, len(p.ModeBlocks()))
	for _, b := range p.ModeBlocks() {
		rate := 0.0
		if b.Charging {
			rate = round1(b.Rate)
		}
		blocks = append(blocks, block{Start: b.Start.Format(time.RFC3339), End: b.End.Format(time.RFC3339),
			Mode: planner.ModeName(b.Mode), Label: b.Label, ChargeRate: rate,
			SOC0: round1(b.SOC0), SOC1: round1(b.SOC1)})
	}

	// Build price analysis to help the model identify cheap/expensive windows
	priceAnalysis := buildPriceAnalysis(p.Slots, p.Settings)

	payload := map[string]any{
		"now":             time.Now().Format(time.RFC3339),
		"horizon":         map[string]string{"start": p.Start.Truncate(30 * time.Minute).Format(time.RFC3339), "end": p.End.Format(time.RFC3339)},
		"settings":        p.Settings,
		"battery_soc_pct": round1(p.SOC),
		"current_mode":    planner.ModeName(p.Slots[0].Mode),
		"cost_kr":         p.Cost,
		"baseline_kr":     p.Baseline,
		"warnings":        p.Warnings,
		"blocks":          blocks,
		"slots":           slots,
		"price_analysis":  priceAnalysis,
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	return "Review this home battery charge plan. Return only the JSON object described in the system prompt.\n\n" + string(b), nil
}

func onHalfHour(t time.Time) bool {
	return t.Equal(t.Truncate(30 * time.Minute))
}

func round1(f float64) float64 {
	return math.Round(f*10) / 10
}

// SavingsPrompt renders measured savings for the chat prompt. The charge plan
// only covers the coming 24–48 h, so questions about past dates ("what did
// Tuesday save?") need this data to be answerable.
func SavingsPrompt(r *savings.Report, days int) (string, error) {
	if r == nil || r.All.Periods == 0 {
		return "", nil
	}
	type totals struct {
		Periods      int     `json:"periods"`
		LoadKWh      float64 `json:"load_kwh"`
		PVKWh        float64 `json:"pv_kwh"`
		ImportKWh    float64 `json:"import_kwh"`
		ExportKWh    float64 `json:"export_kwh"`
		BattKWh      float64 `json:"battery_net_kwh"`
		CostNoSolar  float64 `json:"cost_no_solar_kr"`
		CostActual   float64 `json:"cost_actual_kr"`
		Saved        float64 `json:"saved_kr"`
		SolarSaved   float64 `json:"solar_saved_kr"`
		BatterySaved float64 `json:"battery_saved_kr"`
	}
	conv := func(t savings.Totals) totals {
		return totals{
			Periods: t.Periods,
			LoadKWh: round1(t.LoadKWh), PVKWh: round1(t.PVKWh),
			ImportKWh: round1(t.ImportKWh), ExportKWh: round1(t.ExportKWh),
			BattKWh:     round1(t.BattKWh),
			CostNoSolar: round2(t.CostNoSolar), CostActual: round2(t.CostActual),
			Saved: round2(t.Saved()), SolarSaved: round2(t.SolarSaved()),
			BatterySaved: round2(t.BatterySaved()),
		}
	}
	type day struct {
		Date string `json:"date"`
		totals
		Saved7 float64 `json:"saved_7day_kr"`
	}
	type report struct {
		MeasuredFrom string `json:"measured_from"`
		MeasuredTo   string `json:"measured_to"`
		AllTime      totals `json:"all_time"`
		Today        totals `json:"today"`
		Last7        totals `json:"last_7_days"`
		ThisMonth    totals `json:"this_month"`
		PerDay       []day  `json:"per_day_newest_first"`
		Note         string `json:"note"`
	}
	out := report{
		MeasuredFrom: r.From.In(time.Local).Format(time.RFC3339),
		MeasuredTo:   r.To.In(time.Local).Format(time.RFC3339),
		AllTime:      conv(r.All),
		Today:        conv(r.Today),
		Last7:        conv(r.Last7),
		ThisMonth:    conv(r.Month),
		Note: "saved_kr compares each day with buying all consumption at that " +
			"day's buy prices, without solar or battery. A day that charges the " +
			"battery can therefore show a negative saved_kr while " +
			"battery_net_kwh is positive: the energy is still in the pack. Use " +
			"battery_net_kwh (positive = charged, negative = discharged) and " +
			"saved_7day_kr to explain such days.",
	}
	if days > 0 && len(r.Days) > 0 {
		n := min(days, len(r.Days))
		for _, d := range r.Days[:n] {
			out.PerDay = append(out.PerDay, day{
				Date:   d.Date.Format("2006-01-02"),
				totals: conv(d.Totals),
				Saved7: round2(d.Rolling7),
			})
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return "", err
	}
	return "Measured savings (compared with no solar and no battery):\n" + string(b), nil
}

// priceWindow represents a time window with its average price.
type priceWindow struct {
	Start    string  `json:"start"`
	End      string  `json:"end"`
	AvgPrice float64 `json:"avg_price_kr_kwh"`
	Hours    float64 `json:"hours"`
}

// dayPrices summarises one calendar day, so the model can compare days
// without having to scan every slot.
type dayPrices struct {
	Date        string  `json:"date"`
	Min         float64 `json:"min_kr_kwh"`
	Max         float64 `json:"max_kr_kwh"`
	Avg         float64 `json:"avg_kr_kwh"`
	Cheapest    string  `json:"cheapest_2h_start"`
	CheapestAvg float64 `json:"cheapest_2h_avg_kr_kwh"`
	Peak        string  `json:"peak_2h_start"`
	PeakAvg     float64 `json:"peak_2h_avg_kr_kwh"`
}

// contiguousWindows groups consecutive slots where pred is true.
func contiguousWindows(slots []planner.SlotView, pred func(float64) bool) []priceWindow {
	var out []priceWindow
	var cur *priceWindow
	var sum float64
	var n int
	flush := func() {
		if cur != nil {
			cur.AvgPrice = round2(sum / float64(n))
			out = append(out, *cur)
			cur, sum, n = nil, 0, 0
		}
	}
	for _, s := range slots {
		if pred(s.Buy) {
			if cur == nil {
				cur = &priceWindow{Start: s.Start.Format(time.RFC3339)}
			}
			sum += s.Buy
			n++
			cur.End = s.End.Format(time.RFC3339)
			cur.Hours += s.End.Sub(s.Start).Hours()
		} else {
			flush()
		}
	}
	flush()
	return out
}

// buildPriceAnalysis summarises prices for the AI prompt.
//
// It deliberately does not tell the model when to charge: the cheapest hours
// in a horizon are not automatically the right ones, because energy is needed
// before the next cheap window. Instead it gives per-day facts plus the
// break-even price, so the model can compare charging now with importing later.
func buildPriceAnalysis(slots []planner.SlotView, st planner.Settings) map[string]any {
	if len(slots) == 0 {
		return nil
	}

	minPrice, maxPrice, sumPrice := slots[0].Buy, slots[0].Buy, 0.0
	for _, s := range slots {
		minPrice = math.Min(minPrice, s.Buy)
		maxPrice = math.Max(maxPrice, s.Buy)
		sumPrice += s.Buy
	}
	avgPrice := sumPrice / float64(len(slots))

	// Bottom third by price among the slots; only a rough "cheap" marker.
	buys := make([]float64, 0, len(slots))
	for _, s := range slots {
		buys = append(buys, s.Buy)
	}
	sort.Float64s(buys)
	cheapThreshold := buys[len(buys)/3]
	expensiveThreshold := buys[2*len(buys)/3]

	cheapWindows := contiguousWindows(slots, func(v float64) bool { return v <= cheapThreshold })
	sort.Slice(cheapWindows, func(i, j int) bool { return cheapWindows[i].AvgPrice < cheapWindows[j].AvgPrice })
	expensiveWindows := contiguousWindows(slots, func(v float64) bool { return v >= expensiveThreshold })
	sort.Slice(expensiveWindows, func(i, j int) bool { return expensiveWindows[i].AvgPrice > expensiveWindows[j].AvgPrice })

	// Per-day summary with the cheapest and the most expensive 2-hour block.
	var days []dayPrices
	byDay := map[string][]planner.SlotView{}
	var order []string
	for _, s := range slots {
		k := s.Start.Format("2006-01-02")
		if _, ok := byDay[k]; !ok {
			order = append(order, k)
		}
		byDay[k] = append(byDay[k], s)
	}
	const block = 4 // 4 × 30 min = 2 h
	for _, k := range order {
		ds := byDay[k]
		var d dayPrices
		d.Date = k
		d.Min, d.Max = ds[0].Buy, ds[0].Buy
		sum := 0.0
		for _, s := range ds {
			d.Min = math.Min(d.Min, s.Buy)
			d.Max = math.Max(d.Max, s.Buy)
			sum += s.Buy
		}
		d.Avg = round2(sum / float64(len(ds)))
		bestStart, bestAvg := "", math.Inf(1)
		worstStart, worstAvg := "", math.Inf(-1)
		for i := 0; i+block <= len(ds); i++ {
			v := 0.0
			for _, s := range ds[i : i+block] {
				v += s.Buy
			}
			v /= block
			if v < bestAvg {
				bestAvg, bestStart = v, ds[i].Start.Format(time.RFC3339)
			}
			if v > worstAvg {
				worstAvg, worstStart = v, ds[i].Start.Format(time.RFC3339)
			}
		}
		if bestStart != "" {
			d.Cheapest, d.CheapestAvg = bestStart, round2(bestAvg)
			d.Peak, d.PeakAvg = worstStart, round2(worstAvg)
		}
		days = append(days, d)
	}

	// Efficiency applied on both charge and discharge, so a delivered kWh
	// costs buy/eff² of the bought kWh. RoundTripEff is a percentage.
	eff := math.Sqrt(st.RoundTripEff / 100)
	breakEven := 0.0
	if eff > 0 && avgPrice > 0 {
		breakEven = round2(avgPrice/(eff*eff) + st.WearCost)
	}

	return map[string]any{
		"min_price_kr_kwh":                 round2(minPrice),
		"max_price_kr_kwh":                 round2(maxPrice),
		"avg_price_kr_kwh":                 round2(avgPrice),
		"cheap_third_threshold_kr_kwh":     round2(cheapThreshold),
		"expensive_third_threshold_kr_kwh": round2(expensiveThreshold),
		"by_day":                           days,
		"cheapest_windows":                 cheapWindows,
		"most_expensive_windows":           expensiveWindows,
		"break_even": map[string]any{
			"round_trip_eff_pct":           st.RoundTripEff,
			"wear_cost_kr_kwh":             st.WearCost,
			"sell_fee_kr_kwh":              st.SellFee,
			"avg_import_break_even_kr_kwh": breakEven,
			"formula":                      "cost per delivered kWh = buy_price / (round_trip_eff_pct/100) + wear_cost_kr_kwh",
		},
		"note": "Cheapest hours are not automatically the right hours to charge: " +
			"stored energy must cover consumption before the next cheap window. " +
			"Compare the buy price plus losses and wear with the price of the " +
			"imports the charge displaces (see by_day peak prices).",
	}
}

func round2(f float64) float64 {
	return math.Round(f*100) / 100
}

// ParseAISuggestion accepts a JSON object, with or without a markdown fence.
func ParseAISuggestion(text string) (*ai.Suggestion, error) {
	text = strings.TrimSpace(text)
	if i := strings.Index(text, "{"); i >= 0 {
		text = text[i:]
	}
	if j := strings.LastIndex(text, "}"); j >= 0 {
		text = text[:j+1]
	}
	var s ai.Suggestion
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return nil, fmt.Errorf("AI returned invalid JSON: %w", err)
	}
	s.Summary = strings.TrimSpace(s.Summary)
	return &s, nil
}

// ValidateAISuggestion checks the model's proposal against the same limits as
// the planner. It returns the blocks to store.
func ValidateAISuggestion(p *planner.Plan, s *ai.Suggestion) ([]planner.OverrideBlock, error) {
	if len(s.Overrides) > planner.Slots {
		return nil, fmt.Errorf("AI proposed %d periods; the inverter has %d work-mode slots", len(s.Overrides), planner.Slots)
	}
	// The plan starts at the current minute, so the first period may start
	// inside the current half-hour (or, when re-validated on apply, earlier):
	// such starts are moved to the start of the current half-hour. Periods
	// that have already ended are dropped, and ends past the horizon are cut.
	first := p.Start.Truncate(30 * time.Minute)
	blocks := make([]planner.OverrideBlock, 0, len(s.Overrides))
	for _, o := range s.Overrides {
		if !o.Start.Before(o.End) {
			return nil, errors.New("AI period has an end before its start")
		}
		if !o.End.After(p.Start) {
			continue // already over
		}
		if o.Start.Before(p.Start) {
			o.Start = first
		}
		if o.End.After(p.End) {
			o.End = p.End
		}
		if !o.Start.Before(p.End) {
			return nil, fmt.Errorf("AI period %s–%s is outside the plan horizon", o.Start.Format("Mon 15:04"), o.End.Format("Mon 15:04"))
		}
		if !onHalfHour(o.Start) || (!onHalfHour(o.End) && !o.End.Equal(p.End)) {
			return nil, errors.New("AI periods must be on 30-minute boundaries")
		}
		m, ok := planner.ModeByName(o.Mode)
		if !ok {
			return nil, fmt.Errorf("AI used an unknown mode %q", o.Mode)
		}
		if m == planner.GridFirst && !p.Settings.GridFirstEnabled {
			return nil, errors.New("AI proposed Grid first, but it is disabled in the planner settings")
		}
		rate, stop := o.ChargeRate, o.StopCharge
		if rate < 0 || rate > 100 || stop < 0 || stop > 100 {
			return nil, errors.New("AI charge rate or stop charge is outside 0–100")
		}
		if rate > p.Settings.MaxChargeRate {
			return nil, fmt.Errorf("AI charge rate %.0f%% is above the %.0f%% limit", rate, p.Settings.MaxChargeRate)
		}
		if stop > p.Settings.MaxStopCharge && p.Settings.MaxStopCharge > 0 {
			return nil, fmt.Errorf("AI stop charge %.0f%% is above the %.0f%% limit", stop, p.Settings.MaxStopCharge)
		}
		if m == planner.BatteryFirst {
			if rate <= 0 {
				rate = p.Settings.MaxChargeRate
			}
			if stop <= 0 {
				stop = p.Settings.MaxStopCharge
				if stop <= 0 {
					stop = 90
				}
			}
		}
		blocks = append(blocks, planner.OverrideBlock{
			Start: o.Start, End: o.End, Mode: planner.ModeName(m),
			ChargeRate: rate, StopCharge: stop, Reason: o.Reason,
		})
	}
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].Start.Before(blocks[j].Start) })
	for i := 1; i < len(blocks); i++ {
		if blocks[i].Start.Before(blocks[i-1].End) {
			return nil, errors.New("AI periods overlap")
		}
	}
	if len(blocks) == 0 {
		return nil, errors.New("AI proposed no changes")
	}
	return blocks, nil
}

// stepEps is the tolerance for calling two simulated half-hours identical.
const stepEps = 1e-6

// measureOverrides simulates a validated proposal and keeps only the periods
// that change the plan. Each kept period is returned with the SOC range, net
// grid exchange and cost change it causes, so the planner card can show what
// the AI actually does instead of an empty row.
//
// Models routinely answer "the plan is fine" by repeating a block they were
// shown. Those periods simulate to exactly the same flows as the plan, so they
// are dropped: a confirmation is not a change, and showing it as one both
// hides the real effect and would save a pointless override.
func measureOverrides(p *planner.Plan, blocks []planner.OverrideBlock) ([]planner.OverrideBlock, []ai.Override) {
	base, _ := planner.Simulate(p, nil)
	sim, _ := planner.Simulate(p, blocks)
	cap := p.Settings.BatteryKWh

	kept := make([]planner.OverrideBlock, 0, len(blocks))
	shown := make([]ai.Override, 0, len(blocks))
	for _, b := range blocks {
		first, last := -1, -1
		var grid float64
		for i, v := range p.Slots {
			if !v.Start.Before(b.End) || !v.End.After(b.Start) {
				continue
			}
			if first < 0 {
				first = i
			}
			last = i
			grid += sim[i].Import - sim[i].Export
		}
		if first < 0 || last >= len(sim) || last >= len(base) {
			continue
		}
		changed := false
		for i := first; i <= last; i++ {
			if math.Abs(sim[i].Import-base[i].Import) > stepEps ||
				math.Abs(sim[i].Export-base[i].Export) > stepEps ||
				math.Abs(sim[i].E1-base[i].E1) > stepEps {
				changed = true
				break
			}
		}
		if !changed {
			continue
		}

		// The level the period starts from is the simulated level, not the
		// plan's: an earlier AI period may already have moved it.
		socStart := p.SOC
		if first > 0 && cap > 0 {
			socStart = sim[first-1].E1 / cap * 100
		}
		socEnd := socStart
		if cap > 0 {
			socEnd = sim[last].E1 / cap * 100
		}

		soc0, soc1, g := round1(socStart), round1(socEnd), round1(grid)
		kept = append(kept, b)
		shown = append(shown, ai.Override{
			Start: b.Start, End: b.End, Mode: b.Mode,
			ChargeRate: b.ChargeRate, StopCharge: b.StopCharge, Reason: b.Reason,
			SOCStart: &soc0, SOCEnd: &soc1, GridKWh: &g,
		})
	}
	return kept, shown
}

// aiCostTolerance is how much more an AI proposal may cost than the current
// plan before it is rejected, in kr. Mirrors the planner's own tolerance for
// preferring a gentler charge rate.
const aiCostTolerance = 1.0

// checkAIPlanCost simulates a validated proposal and rejects it when it costs
// more than the current plan. The model's own expected_cost_kr is never used:
// the battery model decides, so a plan that drops a needed charge window (to
// charge "cheaper" later) cannot be presented as an improvement.
func checkAIPlanCost(p *planner.Plan, blocks []planner.OverrideBlock) (float64, error) {
	base := planner.EvaluateBlocks(p, nil)
	sim := planner.EvaluateBlocks(p, blocks)
	if sim > base+aiCostTolerance {
		return sim, fmt.Errorf(
			"the proposal costs %.2f kr, more than the current plan (%.2f kr), so it was rejected",
			sim, base)
	}
	return sim, nil
}

// StartAIReview starts an asynchronous review and returns its ID.
func (a *App) StartAIReview(p *planner.Plan) (int64, error) {
	if a.AI == nil || !a.AI.Configured() {
		return 0, errors.New("AI is not configured; add a key under Settings → AI")
	}
	if err := a.CheckIntegration(integrations.AI); err != nil {
		return 0, err
	}
	if err := a.CheckAILock(time.Now().In(a.Location)); err != nil {
		return 0, err
	}
	if last, err := a.AIStore.Latest(); err == nil && last != nil && last.Status == "running" {
		if time.Since(last.CreatedAt) < 5*time.Minute {
			return 0, errors.New("a review is already running")
		}
		_ = a.AIStore.Finish(last.ID, nil, errors.New("review timed out"))
	}
	prompt, err := AIPrompt(p)
	if err != nil {
		return 0, err
	}
	cfg := a.AI.Config()
	id, err := a.AIStore.Start(cfg.Provider, cfg.Model)
	if err != nil {
		return 0, err
	}
	a.LogEvent("ai", "ai", "review", fmt.Sprintf("requested %s/%s", cfg.Provider, cfg.Model), nil)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		a.reviewPlan(ctx, id, p, prompt, false)
	}()
	return id, nil
}

// refreshActiveAIPlan re-runs the AI review while its plan is applied. It runs
// synchronously because the scheduled plan job is a short-lived process: an
// asynchronous review would be killed when the command exits.
//
// The running plan is never cleared. A failed or rejected review keeps the
// current blocks, and a valid one replaces them, so the AI plan tracks the
// normal plan's every reevaluation.
func (a *App) refreshActiveAIPlan(p *planner.Plan) {
	if a.Planner == nil || a.AI == nil || a.AIStore == nil || !a.AI.Configured() {
		return
	}
	if a.ActiveAIPlan(time.Now().In(a.Location)) == nil {
		return
	}
	// A disabled or backing-off AI integration is treated like AI not
	// configured: the plan run goes on without the review.
	if err := a.integrationAllow(integrations.AI, time.Now(), false); err != nil {
		log.Printf("ai: refresh active plan skipped: %v", err)
		return
	}
	if p == nil || len(p.Slots) == 0 {
		return
	}
	if last, err := a.AIStore.Latest(); err == nil && last != nil &&
		last.Status == "running" && time.Since(last.CreatedAt) < 5*time.Minute {
		return // a manual review is in flight; leave it alone
	}
	prompt, err := AIPrompt(p)
	if err != nil {
		log.Printf("ai: refresh active plan: %v", err)
		return
	}
	cfg := a.AI.Config()
	id, err := a.AIStore.Start(cfg.Provider, cfg.Model)
	if err != nil {
		log.Printf("ai: refresh active plan: %v", err)
		return
	}
	a.LogEvent("ai", "ai", "refresh", fmt.Sprintf("requested %s/%s", cfg.Provider, cfg.Model), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	a.reviewPlan(ctx, id, p, prompt, true)
}

// reviewPlan asks the model, validates the answer and stores the outcome.
// auto marks a scheduled refresh of an applied plan: it skips the AI lock,
// hides its failures from the planner card, and applies a valid proposal to
// the running plan instead of waiting for the user.
func (a *App) reviewPlan(ctx context.Context, id int64, p *planner.Plan, prompt string, auto bool) {
	text, err := a.AI.Review(ctx, prompt)
	if auto {
		// Only the scheduled refresh counts; a review the user asked for does
		// not, and a bad answer (parse, validation) is not an outage.
		a.integrationResult(integrations.AI, err, time.Now())
	}

	var sug *ai.Suggestion
	var blocks []planner.OverrideBlock
	if err == nil {
		sug, err = ParseAISuggestion(text)
	}
	if err == nil {
		blocks, err = ValidateAISuggestion(p, sug)
	}
	if err == nil {
		// Fill in what each period does and drop the ones that confirm the
		// plan without changing it; those are not proposals.
		blocks, sug.Overrides = measureOverrides(p, blocks)
		if len(blocks) == 0 {
			err = errors.New("AI proposed no changes")
		}
	}
	if err == nil {
		// Never trust the model's own cost claim: simulate the proposal with
		// the same battery model as the plan and compare.
		var sim float64
		sim, err = checkAIPlanCost(p, blocks)
		sug.ExpectedCostKR = round2(sim)
	}

	// A refresh replaces the active plan's blocks only when the new proposal
	// is valid and not more expensive; otherwise the running plan stays.
	if auto && err != nil {
		if dErr := a.AIStore.Dismiss(id); dErr != nil {
			a.LogEvent("ai", "ai", "refresh", "dismiss failed review", dErr)
		}
		a.LogEvent("ai", "ai", "refresh", "AI plan kept: "+err.Error(), nil)
		return
	}

	if err := a.AIStore.Finish(id, sug, err); err != nil {
		a.LogEvent("ai", "ai", "review", "store review", err)
		return
	}
	if err != nil {
		a.LogEvent("ai", "ai", "review", "review failed", err)
		return
	}

	if auto {
		now := time.Now().In(a.Location)
		if err := a.saveAIPlan(blocks, now); err != nil {
			a.LogEvent("ai", "ai", "refresh", "keep current plan", err)
			return
		}
		if err := a.AIStore.Applied(id); err != nil {
			a.LogEvent("ai", "ai", "refresh", "mark applied", err)
		}
		if _, err := a.Control(p, false); err != nil {
			a.LogEvent("ai", "ai", "refresh", "control", err)
		}
		a.LogEvent("ai", "ai", "refresh",
			fmt.Sprintf("AI plan refreshed: %d periods", len(blocks)), nil)
	}
	a.LogEvent("ai", "ai", "review", "review ready: "+sug.Summary, nil)
}

// ApplyAIReview stores the accepted AI plan as an override and applies it.
func (a *App) ApplyAIReview(id int64, now time.Time) error {
	if err := a.CheckAILock(now); err != nil {
		return err
	}
	r, err := a.AIStore.Get(id)
	if err != nil {
		return err
	}
	if r == nil || r.Suggestion == nil || (r.Status != "ok" && r.AppliedAt.IsZero()) {
		return errors.New("AI review is not ready")
	}
	if ov, err := a.Planner.Store().Override(); err == nil && ov != nil && ov.Kind == "manual" && ov.Active(now) {
		return errors.New("a manual override is active; release it before applying an AI plan")
	}
	p, err := a.CurrentPlan()
	if err != nil {
		return err
	}
	blocks, err := ValidateAISuggestion(p, r.Suggestion)
	if err != nil {
		return fmt.Errorf("the AI review is no longer valid: %w", err)
	}
	if err := a.saveAIPlan(blocks, now); err != nil {
		return err
	}
	if err := a.AIStore.Applied(id); err != nil {
		return err
	}
	a.LogEvent("ai", "ai", "apply", fmt.Sprintf("AI plan applied: %d periods", len(blocks)), nil)
	_, err = a.Control(p, false)
	return err
}

// saveAIPlan stores blocks as the applied AI override. The plan is in effect
// until the last period ends, after which automatic control resumes normally.
func (a *App) saveAIPlan(blocks []planner.OverrideBlock, now time.Time) error {
	if len(blocks) == 0 {
		return errors.New("no AI plan periods")
	}
	ov := &planner.Override{
		Kind: "ai", Blocks: blocks,
		Until: blocks[len(blocks)-1].End, CreatedAt: now,
	}
	return a.Planner.Store().SaveOverride(ov)
}

// EndAIPlan is the user dismissing the applied AI plan: the override is
// removed, the applied review is dismissed and control goes back to normal.
func (a *App) EndAIPlan(now time.Time) (string, error) {
	if a.ActiveAIPlan(now) == nil {
		return "", errors.New("no AI plan is applied")
	}
	msg, err := a.clearOverride(now)
	if err != nil {
		return "", fmt.Errorf("end AI plan: %w", err)
	}
	if a.AIStore != nil {
		if err := a.AIStore.DismissApplied(); err != nil {
			return msg, err
		}
	}
	a.LogEvent("ai", "manual", "dismiss", "AI plan dismissed by the user", nil)
	return msg, nil
}

// DismissAIReview dismisses a review. If it is the applied AI plan, the plan
// is ended too (this is the only way to end it early) and control goes back
// to the normal plan, or the planner's slot is turned off when automatic
// control is off.
func (a *App) DismissAIReview(id int64, now time.Time) (string, error) {
	if a.AIStore == nil {
		return "", errors.New("AI store is not available")
	}
	r, err := a.AIStore.Get(id)
	if err != nil {
		return "", err
	}
	if r == nil {
		return "", errors.New("AI review not found")
	}
	msg := ""
	if !r.AppliedAt.IsZero() && a.ActiveAIPlan(now) != nil {
		msg, err = a.clearOverride(now)
		if err != nil {
			return "", fmt.Errorf("end AI plan: %w", err)
		}
	}
	if err := a.AIStore.Dismiss(id); err != nil {
		return "", err
	}
	a.LogEvent("ai", "ai", "dismiss", "AI review dismissed", nil)
	return msg, nil
}
