package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/ai"
	"solar-planner/internal/planner"
	"solar-planner/internal/savings"
)

func testPlan() *planner.Plan {
	start := time.Date(2026, 11, 18, 18, 0, 0, 0, time.UTC)
	st := planner.DefaultSettings()
	st.MaxChargeRate = 60
	return &planner.Plan{Start: start, End: start.Add(24 * time.Hour), Settings: st}
}

func TestParseAISuggestionFenced(t *testing.T) {
	text := "```json\n{\"summary\":\"ok\",\"risks\":[],\"overrides\":[],\"expected_cost_kr\":1}\n```"
	s, err := ParseAISuggestion(text)
	if err != nil {
		t.Fatal(err)
	}
	if s.Summary != "ok" {
		t.Fatalf("summary = %q", s.Summary)
	}
}

func TestValidateAISuggestion(t *testing.T) {
	p := testPlan()
	start := p.Start.Add(time.Hour)
	ok := &ai.Suggestion{Overrides: []ai.Override{{
		Start: start, End: start.Add(2 * time.Hour), Mode: "battery_first",
		ChargeRate: 50, StopCharge: 90,
	}}}
	blocks, err := ValidateAISuggestion(p, ok)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].ChargeRate != 50 {
		t.Fatalf("blocks = %+v", blocks)
	}

	over := &ai.Suggestion{Overrides: []ai.Override{{
		Start: start, End: start.Add(2 * time.Hour), Mode: "battery_first", ChargeRate: 80,
	}}}
	if _, err := ValidateAISuggestion(p, over); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected max-charge error, got %v", err)
	}

	highStop := &ai.Suggestion{Overrides: []ai.Override{{
		Start: start, End: start.Add(2 * time.Hour), Mode: "battery_first", ChargeRate: 50, StopCharge: 100,
	}}}
	if _, err := ValidateAISuggestion(p, highStop); err == nil || !strings.Contains(err.Error(), "stop charge") {
		t.Fatalf("expected max-stop error, got %v", err)
	}

	overlap := &ai.Suggestion{Overrides: []ai.Override{
		{Start: start, End: start.Add(2 * time.Hour), Mode: "load_first"},
		{Start: start.Add(time.Hour), End: start.Add(3 * time.Hour), Mode: "load_first"},
	}}
	if _, err := ValidateAISuggestion(p, overlap); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("expected overlap error, got %v", err)
	}

	// The plan starts mid-half-hour (now); a period starting at "now" without
	// seconds, or earlier in the current half-hour, is snapped to its start.
	q := testPlan()
	q.Start = q.Start.Add(13*time.Minute + 12*time.Second) // 18:13:12
	early := &ai.Suggestion{Overrides: []ai.Override{
		{Start: q.Start.Truncate(time.Minute), End: q.Start.Add(6 * time.Hour).Truncate(30 * time.Minute), Mode: "load_first"},
		{Start: q.Start.Add(-3 * time.Hour), End: q.Start.Add(-2 * time.Hour), Mode: "load_first"}, // over
		{Start: q.End.Add(-time.Hour), End: q.End.Add(2 * time.Hour), Mode: "load_first"},          // cut
	}}
	got, err := ValidateAISuggestion(q, early)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].Start.Equal(q.Start.Truncate(30*time.Minute)) || !got[1].End.Equal(q.End) {
		t.Fatalf("blocks = %+v", got)
	}
	odd := &ai.Suggestion{Overrides: []ai.Override{{Start: start.Add(10 * time.Minute), End: start.Add(time.Hour), Mode: "load_first"}}}
	if _, err := ValidateAISuggestion(p, odd); err == nil || !strings.Contains(err.Error(), "30-minute") {
		t.Fatalf("expected boundary error, got %v", err)
	}
}

// TestCheckAIPlanCostRejectsDroppingCharge covers the reported mistake: the
// model wanted to skip tonight's charge because the next night is cheaper.
// The proposal leaves the battery to import at a high evening price, so the
// simulation must reject it instead of labelling it an improvement.
func TestCheckAIPlanCostRejectsDroppingCharge(t *testing.T) {
	st := planner.DefaultSettings()
	st.BatteryKWh, st.InverterKW, st.MinSOC = 25, 10, 15
	st.RoundTripEff, st.WearCost = 90, 0.05

	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []planner.SlotView
	at := start
	for i := 0; i < 6; i++ { // expensive overnight window: 1.9 kr/kWh
		s := planner.Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: 1.9, Sell: 0.5, Load: 3}
		slots = append(slots, planner.SlotView{Slot: s, Mode: planner.BatteryFirst, Rate: 40})
		at = s.End
	}
	for i := 0; i < 8; i++ { // evening peak: 3.5 kr/kWh
		s := planner.Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: 3.5, Sell: 0.5, Load: 3}
		slots = append(slots, planner.SlotView{Slot: s, Mode: planner.LoadFirst})
		at = s.End
	}
	p := &planner.Plan{Settings: st, SOC: 26, Slots: slots, BFRate: 40, BFStop: 90}

	drop := []planner.OverrideBlock{{Start: start, End: start.Add(3 * time.Hour), Mode: "load_first"}}
	if _, err := checkAIPlanCost(p, drop); err == nil {
		t.Fatal("expected the proposal to be rejected as more expensive")
	}

	// Keeping the charge is the baseline and must pass.
	if _, err := checkAIPlanCost(p, nil); err != nil {
		t.Fatalf("baseline should pass, got %v", err)
	}
}

// TestMeasureOverridesDropsConfirmations covers the reported behaviour: the
// model answered "the plan is fine" by repeating the charge block it was
// shown. That period changes nothing, so it must not be presented (or saved)
// as an AI plan, while a real change must carry its simulated effect.
func TestMeasureOverridesDropsConfirmations(t *testing.T) {
	st := planner.DefaultSettings()
	st.BatteryKWh, st.InverterKW, st.MinSOC = 25, 10, 15
	st.RoundTripEff, st.WearCost = 90, 0.05

	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	var slots []planner.SlotView
	at := start
	for i := 0; i < 6; i++ { // cheap overnight grid charge
		s := planner.Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: 0.9, Sell: 0.5, Load: 1}
		slots = append(slots, planner.SlotView{Slot: s, Mode: planner.BatteryFirst, Rate: 40})
		at = s.End
	}
	for i := 0; i < 8; i++ { // expensive evening peak
		s := planner.Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: 3.5, Sell: 0.5, Load: 2}
		slots = append(slots, planner.SlotView{Slot: s, Mode: planner.LoadFirst})
		at = s.End
	}
	p := &planner.Plan{Settings: st, SOC: 30, Slots: slots, BFRate: 40, BFStop: 50}

	// The model repeats the plan's own charge block: not a change.
	same := []planner.OverrideBlock{{Start: start, End: start.Add(3 * time.Hour), Mode: "battery_first", ChargeRate: 40, StopCharge: 50}}
	kept, shown := measureOverrides(p, same)
	if len(kept) != 0 || len(shown) != 0 {
		t.Fatalf("a confirmed block must be dropped, got %d kept", len(kept))
	}

	// Dropping the charge is a real change and must show what it does.
	change := []planner.OverrideBlock{{Start: start, End: start.Add(3 * time.Hour), Mode: "load_first"}}
	kept, shown = measureOverrides(p, change)
	if len(kept) != 1 || len(shown) != 1 {
		t.Fatalf("kept/shown = %d/%d, want 1/1", len(kept), len(shown))
	}
	// The window stops importing and the battery is used instead.
	if shown[0].GridKWh == nil || *shown[0].GridKWh != 0 {
		t.Fatalf("grid net = %v, dropping the charge must remove the import", shown[0].GridKWh)
	}
	if shown[0].SOCStart == nil || *shown[0].SOCStart != 30 {
		t.Fatalf("SOC start = %v, want 30", shown[0].SOCStart)
	}
	if shown[0].SOCEnd == nil || *shown[0].SOCEnd != 17.4 {
		t.Fatalf("SOC end = %v, want 17.4", shown[0].SOCEnd)
	}
}

// TestMeasureOverridesMidHorizon covers the branches the confirmation case
// does not reach: a period that starts after the horizon's first slot, so the
// level it starts from is the simulated carry rather than the plan's SOC, and
// a proposal where one period is a confirmation and another is a real change.
func TestMeasureOverridesMidHorizon(t *testing.T) {
	st := planner.DefaultSettings()
	st.BatteryKWh, st.InverterKW, st.MinSOC = 25, 10, 15
	st.RoundTripEff, st.WearCost = 90, 0.05

	start := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	var slots []planner.SlotView
	at := start
	for i := 0; i < 2; i++ { // household load drains the pack first
		s := planner.Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: 1.2, Sell: 0.4, Load: 1}
		slots = append(slots, planner.SlotView{Slot: s, Mode: planner.LoadFirst})
		at = s.End
	}
	for i := 0; i < 3; i++ { // evening: the plan covers the load from the battery
		s := planner.Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: 1.0, Sell: 0.4, Load: 2}
		slots = append(slots, planner.SlotView{Slot: s, Mode: planner.LoadFirst})
		at = s.End
	}
	p := &planner.Plan{Settings: st, SOC: 30, Slots: slots, BFRate: 40, BFStop: 20}
	mid := start.Add(time.Hour) // 08:00 + 1 h: starts at slot 2

	// One period repeats a block, the other changes it: only the change stays.
	blocks := []planner.OverrideBlock{
		{Start: start, End: mid, Mode: "load_first"}, // same as the plan
		{Start: mid, End: p.Slots[4].End, Mode: "battery_first", Reason: "hold instead of discharging"},
	}
	kept, shown := measureOverrides(p, blocks)
	if len(kept) != 1 || len(shown) != 1 {
		t.Fatalf("kept/shown = %d/%d, want 1/1", len(kept), len(shown))
	}
	if !kept[0].Start.Equal(mid) || kept[0].Reason != "hold instead of discharging" {
		t.Fatalf("kept the wrong period: %+v", kept[0])
	}
	// Holding imports the load the plan covered from the battery.
	if shown[0].GridKWh == nil || *shown[0].GridKWh <= 0 {
		t.Fatalf("grid net = %v, a hold that stops the discharge must import", shown[0].GridKWh)
	}

	// The level it starts from is the simulated carry out of slot 1, not 30 %.
	base, _ := planner.Simulate(p, nil)
	want := round1(base[1].E1 / st.BatteryKWh * 100)
	if shown[0].SOCStart == nil || *shown[0].SOCStart != want || want == p.SOC {
		t.Fatalf("SOC start = %v, want the simulated %v (plan SOC %v)", shown[0].SOCStart, want, p.SOC)
	}
}

// TestEvaluateBlocksMatchesSimulateCost guards the refactor: the cost the
// planner checks a proposal with is the cost of the simulation it reports.
func TestEvaluateBlocksMatchesSimulateCost(t *testing.T) {
	p := testPlan()
	p.SOC = 40
	start := p.Start
	p.Slots = []planner.SlotView{
		{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Hours: 0.5, Buy: 0.8, Load: 1},
			Mode: planner.LoadFirst},
		{Slot: planner.Slot{Start: start.Add(30 * time.Minute), End: start.Add(time.Hour), Hours: 0.5, Buy: 3.0, Load: 2},
			Mode: planner.LoadFirst},
	}
	blocks := []planner.OverrideBlock{{Start: start, End: start.Add(time.Hour), Mode: "battery_first", ChargeRate: 30, StopCharge: 60}}
	_, cost := planner.Simulate(p, blocks)
	if got := planner.EvaluateBlocks(p, blocks); got != cost {
		t.Fatalf("EvaluateBlocks = %.4f, Simulate = %.4f", got, cost)
	}
}

func TestBuildPriceAnalysisByDay(t *testing.T) {
	st := planner.DefaultSettings()
	st.RoundTripEff, st.WearCost = 90, 0.05

	d1 := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	var slots []planner.SlotView
	add := func(start time.Time, buy float64) {
		slots = append(slots, planner.SlotView{Slot: planner.Slot{
			Start: start, End: start.Add(30 * time.Minute), Hours: 0.5, Buy: buy, Sell: 0.5,
		}})
	}
	for i := 0; i < 4; i++ {
		add(d1.Add(time.Duration(i)*30*time.Minute), 0.4) // cheap night
	}
	for i := 0; i < 4; i++ {
		add(d1.Add(17*time.Hour+time.Duration(i)*30*time.Minute), 4.0) // evening peak
	}
	for i := 0; i < 4; i++ {
		add(d2.Add(time.Duration(i)*30*time.Minute), 0.3) // cheaper next night
	}

	got := buildPriceAnalysis(slots, st)
	days, ok := got["by_day"].([]dayPrices)
	if !ok || len(days) != 2 {
		t.Fatalf("by_day = %#v", got["by_day"])
	}
	if days[0].Cheapest != d1.Format(time.RFC3339) {
		t.Fatalf("day 1 cheapest start = %q, want %q", days[0].Cheapest, d1.Format(time.RFC3339))
	}
	if days[0].Peak != d1.Add(17*time.Hour).Format(time.RFC3339) {
		t.Fatalf("day 1 peak start = %q", days[0].Peak)
	}
	if days[1].CheapestAvg >= days[0].CheapestAvg {
		t.Fatalf("next night should be cheaper: %v vs %v", days[1].CheapestAvg, days[0].CheapestAvg)
	}
	be, ok := got["break_even"].(map[string]any)
	if !ok || be["round_trip_eff_pct"] != 90.0 || be["wear_cost_kr_kwh"] != 0.05 {
		t.Fatalf("break_even = %#v", got["break_even"])
	}
}

// TestSavingsPromptIncludesPastDays checks that the chat context carries the
// per-day savings, so "what did Tuesday save?" can be answered: the plan only
// covers the coming days.
func TestSavingsPromptIncludesPastDays(t *testing.T) {
	d := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	r := &savings.Report{
		All: savings.Totals{Periods: 48, LoadKWh: 27.7, PVKWh: 6.9, ImportKWh: 37.9,
			BattKWh: 17.1, CostNoSolar: 119.08, CostActual: 124.47},
		Days: []savings.Day{
			{Date: d, Rolling7: 66.26, Totals: savings.Totals{
				Periods: 48, LoadKWh: 27.7, PVKWh: 6.9, ImportKWh: 37.9, ExportKWh: 0,
				BattKWh: 17.1, CostNoSolar: 119.08, CostSolarOnly: 89.55, CostActual: 124.47,
			}},
		},
	}
	s, err := SavingsPrompt(r, 14)
	if err != nil {
		t.Fatal(err)
	}
	// -5.39: 119.08 - 124.47. The old int(f*100+0.5) rounding truncated towards
	// zero and printed -5.38 for this negative value.
	for _, want := range []string{"2026-11-10", "\"saved_kr\": -5.39", "\"battery_net_kwh\": 17.1", "\"saved_7day_kr\": 66.26"} {
		if !strings.Contains(s, want) {
			t.Fatalf("prompt missing %q:\n%s", want, s)
		}
	}
	empty, err := SavingsPrompt(&savings.Report{}, 14)
	if err != nil || empty != "" {
		t.Fatalf("empty report: %q, %v", empty, err)
	}
}

// TestAIPromptSplitsBatteryFirst checks that the review payload does not send
// battery-first charging and battery-first holding as the same thing: grid_charge
// and charge_rate tell the model which slots buy energy and which only keep the
// level. Hold slots carry the configured Battery first rate in Rate (see
// planner.service.go), so the payload must not pass that rate on as a charge rate.
func TestAIPromptSplitsBatteryFirst(t *testing.T) {
	p := testPlan()
	p.SOC = 50
	start := p.Start
	p.Slots = []planner.SlotView{
		{Slot: planner.Slot{Start: start, End: start.Add(30 * time.Minute), Hours: 0.5, Buy: 1.9},
			Mode: planner.BatteryFirst, Charging: true, Rate: 50, SOC0: 50, SOC1: 60},
		{Slot: planner.Slot{Start: start.Add(30 * time.Minute), End: start.Add(time.Hour), Hours: 0.5, Buy: 3.4},
			Mode: planner.BatteryFirst, Charging: false, Rate: 50, SOC0: 60, SOC1: 60},
	}
	p.Blocks = []planner.Block{
		{Start: start, End: start.Add(30 * time.Minute), Mode: planner.BatteryFirst,
			Label: "Battery first · charge from grid", Charging: true, Rate: 50, SOC0: 50, SOC1: 60},
		{Start: start.Add(30 * time.Minute), End: start.Add(time.Hour), Mode: planner.BatteryFirst,
			Label: "Battery first · hold battery", Charging: false, Rate: 50, SOC0: 60, SOC1: 60},
	}
	prompt, err := AIPrompt(p)
	if err != nil {
		t.Fatal(err)
	}
	body := prompt[strings.Index(prompt, "{"):]
	var got struct {
		Slots []struct {
			GridCharge bool     `json:"grid_charge"`
			ChargeRate *float64 `json:"charge_rate"`
		} `json:"slots"`
		Blocks []struct {
			Label      string   `json:"label"`
			ChargeRate *float64 `json:"charge_rate"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if len(got.Slots) != 2 || len(got.Blocks) != 2 {
		t.Fatalf("payload slots/blocks = %d/%d", len(got.Slots), len(got.Blocks))
	}
	if !got.Slots[0].GridCharge || got.Slots[0].ChargeRate == nil || *got.Slots[0].ChargeRate != 50 {
		t.Fatalf("charge slot = %+v", got.Slots[0])
	}
	if got.Slots[1].GridCharge || got.Slots[1].ChargeRate != nil {
		t.Fatalf("hold slot must not report a charge rate: %+v", got.Slots[1])
	}
	if got.Blocks[0].Label != "Battery first · charge from grid" || got.Blocks[0].ChargeRate == nil || *got.Blocks[0].ChargeRate != 50 {
		t.Fatalf("charge block = %+v", got.Blocks[0])
	}
	if got.Blocks[1].Label != "Battery first · hold battery" || got.Blocks[1].ChargeRate != nil {
		t.Fatalf("hold block must not report a charge rate: %+v", got.Blocks[1])
	}
}
