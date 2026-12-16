package planner

import (
	"testing"
	"time"
)

// TestEvaluateBlocksPenalisesDroppingCharge reproduces the reported bad AI
// proposal: the battery charges overnight at ~1.9 kr/kWh, which is more
// expensive than the next night, so the model wanted to skip it. That leaves
// the battery near empty while the evening still imports at a high price, so
// the proposal must evaluate as more expensive than the current plan.
func TestEvaluateBlocksPenalisesDroppingCharge(t *testing.T) {
	st := Settings{
		BatteryKWh: 25, InverterKW: 10, MinSOC: 15,
		RoundTripEff: 90, WearCost: 0.05,
	}
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)

	// Six overnight slots at 1.9 kr/kWh, then eight daytime/evening slots at
	// 3.5 kr/kWh with a steady 3 kW load and no PV.
	var slots []SlotView
	night := start
	for i := 0; i < 6; i++ {
		s := Slot{
			Start: night, End: night.Add(30 * time.Minute), Hours: 0.5,
			Buy: 1.9, Sell: 0.5, Load: 3,
		}
		slots = append(slots, SlotView{Slot: s, Mode: BatteryFirst, Rate: 40, Source: "auto"})
		night = s.End
	}
	for i := 0; i < 8; i++ {
		s := Slot{
			Start: night, End: night.Add(30 * time.Minute), Hours: 0.5,
			Buy: 3.5, Sell: 0.5, Load: 3,
		}
		slots = append(slots, SlotView{Slot: s, Mode: LoadFirst, Source: "auto"})
		night = s.End
	}

	p := &Plan{
		Settings: st, SOC: 26,
		Slots:  slots,
		BFRate: 40, BFStop: 90,
	}

	base := EvaluateBlocks(p, nil)

	// The AI proposal: charge is skipped, everything runs load-first.
	proposal := []OverrideBlock{{
		Start: start, End: start.Add(3 * time.Hour),
		Mode: "load_first",
	}}
	sim := EvaluateBlocks(p, proposal)

	if sim <= base {
		t.Fatalf("dropping the overnight charge should cost more: base %.2f, proposal %.2f", base, sim)
	}
	if sim-base < 1.0 {
		t.Fatalf("expected a clear cost increase, got base %.2f vs proposal %.2f", base, sim)
	}
	t.Logf("base %.2f kr, proposal %.2f kr", base, sim)
}

// TestEvaluateBlocksAppliedOnTopOfPlan checks that a block only affects the
// slots it overlaps and leaves the rest of the plan untouched.
func TestEvaluateBlocksAppliedOnTopOfPlan(t *testing.T) {
	st := Settings{BatteryKWh: 25, InverterKW: 10, MinSOC: 15, RoundTripEff: 90}
	start := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var slots []SlotView
	for i := 0; i < 4; i++ {
		s := Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute),
			End: start.Add(time.Duration(i+1) * 30 * time.Minute), Hours: 0.5, Buy: 1.0, Sell: 0.5}
		slots = append(slots, SlotView{Slot: s, Mode: BatteryFirst, Rate: 40})
	}
	p := &Plan{Settings: st, SOC: 50, Slots: slots, BFRate: 40, BFStop: 90}

	blocks := []OverrideBlock{{
		Start: start.Add(30 * time.Minute), End: start.Add(60 * time.Minute),
		Mode: "load_first",
	}}
	if got := EvaluateBlocks(p, blocks); got == 0 {
		t.Fatalf("expected a non-zero cost, got %v", got)
	}
	if EvaluateBlocks(p, nil) == EvaluateBlocks(p, blocks) {
		t.Fatalf("an override that changes a charge slot should change the cost")
	}
}
