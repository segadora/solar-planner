package planner

// Simulate applies the override blocks on top of the plan's own modes and
// returns the simulated steps and the total cost in kr. It uses the same
// battery model as Plan.Cost (slot costs only, no terminal value), so both the
// cost and the per-slot flows are directly comparable with the plan.
//
// The steps let a caller show what a proposal actually does half-hour by
// half-hour (SOC range, grid exchange, cost change) instead of only a total.
func Simulate(p *Plan, blocks []OverrideBlock) ([]Step, float64) {
	if p == nil || len(p.Slots) == 0 {
		return nil, 0
	}
	slots := make([]Slot, len(p.Slots))
	modes := make([]Mode, len(p.Slots))
	rates := make([]float64, len(p.Slots))
	stops := make([]float64, len(p.Slots))
	for i, v := range p.Slots {
		slots[i] = v.Slot
		modes[i] = v.Mode
		rates[i], stops[i] = p.BFRate, p.BFStop
		if v.Mode == BatteryFirst {
			if v.Stop != 0 {
				stops[i] = v.Stop
			}
			if v.Rate > 0 {
				rates[i] = v.Rate
			}
		}
	}
	for _, b := range blocks {
		m, ok := ModeByName(b.Mode)
		if !ok {
			continue
		}
		for i, s := range slots {
			if !s.Start.Before(b.End) || !s.End.After(b.Start) {
				continue
			}
			modes[i] = m
			if stops[i] < 0 {
				stops[i] = p.BFStop // a planned hold the block replaces
			}
			if m == BatteryFirst && b.ChargeRate > 0 {
				rates[i] = b.ChargeRate
			}
			if b.StopCharge > 0 {
				stops[i] = b.StopCharge
			}
		}
	}
	return simulateModes(p.Settings, slots, p.SOC, modes, rates, stops)
}

// EvaluateBlocks simulates the plan's slots with the given override blocks
// applied on top of the current modes and returns the resulting cost in kr.
// It uses the same battery model as Plan.Cost (slot costs only, no terminal
// value), so the result is directly comparable with it.
//
// This is what lets the host check an AI proposal instead of trusting the
// model's own cost estimate: a proposal that charges late or drops a needed
// charge window shows up as a higher cost here.
func EvaluateBlocks(p *Plan, blocks []OverrideBlock) float64 {
	_, cost := Simulate(p, blocks)
	return cost
}
