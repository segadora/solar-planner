package planner

import (
	"math"
	"sort"
	"time"
)

// Mode is the inverter work mode for a slot.
type Mode int

const (
	LoadFirst    Mode = iota // PV → load → battery → grid; battery covers the load
	BatteryFirst             // battery charges (from PV, then grid) up to stop-charge; no discharge
	GridFirst                // battery discharges to the grid down to stop-discharge
)

func (m Mode) String() string {
	return [...]string{"Load first", "Battery first", "Grid first"}[m]
}

// Slot is one planning interval with its inputs.
type Slot struct {
	Start, End time.Time
	Hours      float64 // length in hours (first slot may be partial)
	Buy        float64 // kr/kWh incl. tariffs, afgifter and moms
	Sell       float64 // kr/kWh received for export
	PV         float64 // kW forecast (the Solcast estimate Settings.PVForecast picks, P50 by default)
	Load       float64 // kW expected consumption
	// CarKW is the planned car charging power in this slot (kW). The charger
	// sits before the inverter: the model prices the car like load, but it
	// does not pass through the inverter and the battery does not serve it.
	CarKW float64
	// With several cars: which one charges here, and what it draws. Zero for
	// the single car of the settings.
	CarID   int     `json:",omitempty"`
	CarDraw float64 `json:",omitempty"`
	// Hold holds the battery in this slot: Battery first that neither
	// charges from the grid nor discharges. The plan holds while the car
	// charges, unless Settings.CarBattery says to leave the battery alone.
	Hold     bool
	Forecast bool // buy/sell price is based on Carnot's spot forecast
}

// model holds the battery/inverter parameters in kWh / kW.
type model struct {
	cap, inv    float64
	minE        float64 // Load first stops discharging here
	effC, effD  float64 // one-way charge / discharge efficiency
	wear        float64
	gridFirst   bool
	gfRate, gfE float64                             // Grid first discharge rate (0–1) and stop energy
	chgRate     float64                             // Battery first charge rate (0–1)
	rateCap     func(loadKW, carKW float64) float64 // fuse cap on the charge rate (%); nil = none
	carDrawKW   float64                             // what a charging car draws (Settings.CarDrawKW)
	stopE       float64                             // Battery first stop-charge energy
	terminalKWh float64                             // value of stored energy left at the end, kr/kWh usable
	switchCost  float64                             // kr penalty per mode change
	fullCharge  bool                                // the battery must touch 100 % once per calendar day the plan ends
	fullStart   int                                 // 1 = the plan's first day needs no full charge (done or out of reach)
}

// fullPenaltyPerPct is the cost of a missed daily full charge. It is a soft
// constraint, deliberately much larger than any realistic plan cost, so the
// optimiser treats the full charge as hard while still producing a plan when
// it is physically impossible.
const fullPenaltyPerPct = 1000.0 // kr per missing percentage point

// Step is the energy flow in one slot (all kWh).
type Step struct {
	Import, Export float64
	Charge         float64 // into the battery (before losses)
	Discharge      float64 // out of the battery (after losses)
	E1             float64 // stored energy at the end of the slot
	Cost           float64 // kr: import·buy − export·sell + wear
}

func (m *model) sim(mode Mode, e0 float64, s Slot) Step {
	// A held car slot is modelled with the car as load: nothing discharges,
	// and PV surplus goes to the car first.
	if s.CarKW <= 0 || s.Hold && mode == BatteryFirst {
		return m.flows(mode, e0, s, s.Load+s.CarKW, 0)
	}
	// Otherwise the inverter only sees the house; the car comes on top at the
	// meter, so the battery never discharges into it.
	draw := m.carDrawKW
	if s.CarDraw > 0 {
		draw = s.CarDraw
	}
	st := m.flows(mode, e0, s, s.Load, draw)
	net := st.Import - st.Export + s.CarKW*s.Hours
	cost := st.Cost - st.Import*s.Buy + st.Export*s.Sell
	st.Import, st.Export = math.Max(0, net), math.Max(0, -net)
	st.Cost = cost + st.Import*s.Buy - st.Export*s.Sell
	return st
}

// flows is one slot of the battery and inverter with loadKW on the inverter's
// side and carKW charging beside it (only the charge rate cap sees that one).
func (m *model) flows(mode Mode, e0 float64, s Slot, loadKW, carKW float64) Step {
	dt := s.Hours
	pv, load, inv := s.PV*dt, loadKW*dt, m.inv*dt
	var st Step
	room := math.Max(0, (m.cap-e0)/m.effC) // kWh that can still go in

	switch mode {
	case LoadFirst:
		if net := pv - load; net >= 0 {
			st.Charge = math.Min(net, math.Min(inv, room))
			// PV to the AC side is limited by the inverter rating.
			st.Export = math.Min(net-st.Charge, math.Max(0, inv-load))
		} else {
			avail := math.Max(0, e0-m.minE) * m.effD
			st.Discharge = math.Min(-net, math.Min(inv, avail))
			st.Import = -net - st.Discharge
		}

	case BatteryFirst:
		rate := m.chgRate
		if m.rateCap != nil {
			// The fuse limits how fast the grid can charge next to this
			// slot's load and a charging car. A cap of 0
			// means no room at all: control turns such a slot into a hold
			// (stop charge below the battery level), which stops PV surplus
			// charging too, so the battery neither charges nor discharges
			// here.
			c := m.rateCap(loadKW, carKW)
			if c <= 0 {
				if net := pv - load; net >= 0 {
					st.Export = math.Min(net, math.Max(0, inv-load))
				} else {
					st.Import = -net
				}
				st.E1 = math.Min(m.cap, math.Max(0, e0))
				st.Cost = st.Import*s.Buy - st.Export*s.Sell
				return st
			}
			rate = math.Min(rate, c/100)
		}
		stopE := math.Min(m.stopE, m.cap)
		if s.Hold {
			// The plan holds the battery here (the car charges from the
			// grid): no grid charging, no discharge, PV surplus still
			// charges. The same behaviour as control's hold writes.
			stopE = 0
		}
		want := math.Min(rate*inv, math.Max(0, (stopE-e0)/m.effC))
		fromPV := math.Min(pv, want)
		st.Charge = want
		st.Import = want - fromPV
		if net := pv - fromPV - load; net >= 0 {
			// Surplus above the stop level still charges, as the inverter does.
			extra := math.Min(net, math.Max(0, math.Min(inv-want, room-want)))
			st.Charge += extra
			st.Export = math.Min(net-extra, math.Max(0, inv-load))
		} else {
			st.Import += -net
		}

	case GridFirst:
		avail := math.Max(0, e0-m.gfE) * m.effD
		st.Discharge = math.Min(math.Min(m.gfRate*inv, avail), math.Max(0, inv-pv))
		ac := math.Min(pv+st.Discharge, inv)
		if st.Discharge == 0 {
			st.Charge = math.Min(pv-ac, room) // PV above the AC limit
		}
		if net := ac - load; net >= 0 {
			st.Export = net
		} else {
			st.Import = -net
		}
	}

	st.E1 = math.Min(m.cap, math.Max(0, e0+st.Charge*m.effC-st.Discharge/m.effD))
	st.Cost = st.Import*s.Buy - st.Export*s.Sell + st.Discharge*m.wear
	return st
}

func (m *model) modes() []Mode {
	if m.gridFirst {
		return []Mode{LoadFirst, BatteryFirst, GridFirst}
	}
	return []Mode{LoadFirst, BatteryFirst}
}

func (m *model) terminal(e float64) float64 {
	return -math.Max(0, e-m.minE) * m.effD * m.terminalKWh
}

// terminalPrice is what energy left in the battery at the end of the horizon is
// worth, kr/kWh: the 25th percentile of the buy prices minus wear. Conservative,
// so the plan doesn't hoard energy past the horizon.
func terminalPrice(st Settings, slots []Slot) float64 {
	if len(slots) == 0 {
		return 0
	}
	buys := make([]float64, len(slots))
	for i, s := range slots {
		buys[i] = s.Buy
	}
	sort.Float64s(buys)
	return math.Max(0, buys[len(buys)/4]-st.WearCost)
}

// terminalValue is terminalPrice applied to the energy endE left in the battery
// at the end of the horizon. Negative, because stored energy counts against the
// cost. Rendering uses it so a plan that ends with a fuller battery isn't
// reported as worse than Load first, which ends with a different amount stored.
func terminalValue(st Settings, slots []Slot, endE float64) float64 {
	if len(slots) == 0 || st.BatteryKWh <= 0 {
		return 0
	}
	minE := st.Floor() / 100 * st.BatteryKWh
	return -math.Max(0, endE-minE) * math.Sqrt(st.RoundTripEff/100) * terminalPrice(st, slots)
}

const gridStep = 0.25 // kWh resolution of the value function

// solve runs dynamic programming over (stored energy, previous mode) and
// returns the chosen mode/step per slot and the objective (cost + mode change
// penalties + value of energy left over). prev is the inverter's mode now.
// fullDays splits the plan into calendar days for the daily full charge: it
// reports, per slot, whether the slot starts a new day and whether it ends a
// day at midnight. Every day the plan runs to its midnight counts, also the
// first one when the plan starts mid-day: a replan after midnight must keep
// that day's full charge (the caller excuses the first day through
// model.fullStart when it is already done or out of reach). Only a last day
// the plan stops before midnight is excused — its end is beyond the horizon.
// The first slot does not start a new day: its "already full" bit is
// model.fullStart.
func fullDays(slots []Slot) (dayEnd, newDay []bool) {
	day := func(t time.Time) int { return t.Year()*10000 + int(t.Month())*100 + t.Day() }
	dayEnd, newDay = make([]bool, len(slots)), make([]bool, len(slots))
	for t, s := range slots {
		newDay[t] = t > 0 && day(s.Start) != day(slots[t-1].Start)
		last := t == len(slots)-1 || day(slots[t+1].Start) != day(s.Start)
		midnight := s.End.Hour() == 0 && s.End.Minute() == 0
		dayEnd[t] = last && midnight
	}
	return dayEnd, newDay
}

// firstDayExcused reports whether the plan's first day needs no full charge:
// the battery was already full today, or even charging at the highest
// allowed rate through all of the first day's remaining slots cannot reach
// 100 % (a replan late in the evening) — a target out of reach would only
// buy expensive energy for a penalty that is paid anyway.
func firstDayExcused(st Settings, slots []Slot, socPct float64, fullToday bool) bool {
	if fullToday || len(slots) == 0 {
		return true
	}
	day := func(t time.Time) int { return t.Year()*10000 + int(t.Month())*100 + t.Day() }
	d0 := day(slots[0].Start)
	rate := st.MaxChargeRate
	if rate <= 0 || rate > 100 {
		rate = 100
	}
	kw := st.InverterKW * rate / 100 * math.Sqrt(st.RoundTripEff/100)
	var reach float64
	for _, s := range slots {
		if day(s.Start) != d0 {
			break
		}
		reach += math.Max(kw, s.PV-s.Load) * s.Hours
	}
	return reach < (100-socPct)/100*st.BatteryKWh-1e-6
}

func (m *model) solve(slots []Slot, e0 float64, prev Mode, only *Mode) ([]Mode, []Step, float64) {
	n := int(math.Ceil(m.cap/gridStep)) + 1
	eAt := func(i int) float64 { return math.Min(m.cap, float64(i)*gridStep) }
	modes := m.modes()
	if only != nil {
		modes = []Mode{*only}
	}
	const nm = 3 // number of Mode values
	sw := func(from, to Mode) float64 {
		if from != to {
			return m.switchCost
		}
		return 0
	}

	T := len(slots)
	// Held slots have one mode, Battery first (as a hold — sim applies the
	// slot's Hold flag), so the optimiser cannot spend the stored energy or
	// grid-charge there.
	allowed := func(t int) []Mode {
		if slots[t].Hold {
			return []Mode{BatteryFirst}
		}
		return modes
	}
	// Daily full charge: b is the "already full today" bit, part of the DP
	// state. It is set the moment a slot ends with the battery at 100 % and
	// reset when a new day starts; at the end of each fully covered day a
	// missing touch costs fullPenaltyPerPct per missing percentage point.
	var dayEnd, newDay []bool
	if m.fullCharge {
		dayEnd, newDay = fullDays(slots)
	}
	touch := func(st Step, b, t int) int {
		if newDay != nil && newDay[t] {
			b = 0
		}
		if m.fullCharge && st.E1 >= m.cap-1e-6 {
			b = 1
		}
		return b
	}
	fullPen := func(st Step, b, t int) float64 {
		if dayEnd != nil && dayEnd[t] && b == 0 {
			return (100 - st.E1/m.cap*100) * fullPenaltyPerPct
		}
		return 0
	}
	// V[t][pm][i*2+b]: best future objective from slot t with energy eAt(i),
	// when slot t-1 used mode pm and the battery has (b=1) or has not
	// (b=0) been full today.
	V := make([][nm][]float64, T+1)
	for pm := 0; pm < nm; pm++ {
		V[T][pm] = make([]float64, 2*n)
		for i := 0; i < n; i++ {
			for b := 0; b < 2; b++ {
				V[T][pm][i*2+b] = m.terminal(eAt(i))
			}
		}
	}
	interp := func(v []float64, e float64, b int) float64 {
		x := e / gridStep
		i := int(x)
		if i >= n-1 {
			return v[(n-1)*2+b]
		}
		f := x - float64(i)
		return v[i*2+b]*(1-f) + v[(i+1)*2+b]*f
	}
	for t := T - 1; t >= 0; t-- {
		// Simulate each (energy, mode) once; reuse for every previous mode.
		future := make([][nm][2]float64, n)
		for i := 0; i < n; i++ {
			for _, md := range allowed(t) {
				st := m.sim(md, eAt(i), slots[t])
				for b := 0; b < 2; b++ {
					tb := touch(st, b, t)
					future[i][md][b] = st.Cost + fullPen(st, tb, t) +
						interp(V[t+1][md], st.E1, tb)
				}
			}
		}
		for pm := 0; pm < nm; pm++ {
			V[t][pm] = make([]float64, 2*n)
			for i := 0; i < n; i++ {
				for b := 0; b < 2; b++ {
					best := math.Inf(1)
					for _, md := range allowed(t) {
						if c := future[i][md][b] + sw(Mode(pm), md); c < best {
							best = c
						}
					}
					V[t][pm][i*2+b] = best
				}
			}
		}
	}

	// Forward pass with the exact (not gridded) energy level.
	plan, steps := make([]Mode, T), make([]Step, T)
	e, total, pm, b := e0, 0.0, prev, m.fullStart
	for t := 0; t < T; t++ {
		best, bestC, bestM, bestB := Step{}, math.Inf(1), modes[0], 0
		for _, md := range allowed(t) {
			st := m.sim(md, e, slots[t])
			tb := touch(st, b, t)
			// Small margin so Load first wins ties.
			if c := st.Cost + fullPen(st, tb, t) + sw(pm, md) +
				interp(V[t+1][md], st.E1, tb); c < bestC-1e-3 {
				best, bestC, bestM, bestB = st, c, md, tb
			}
		}
		total += best.Cost + fullPen(best, bestB, t) + sw(pm, bestM)
		plan[t], steps[t], e, pm, b = bestM, best, best.E1, bestM, bestB
	}
	return plan, steps, total + m.terminal(e)
}

// simulateModes runs the battery model with fixed modes and per-slot charge
// rate / stop-charge values (percent). It is used for manual and AI overrides,
// so an override is always recomputed with the real battery model.
func simulateModes(st Settings, slots []Slot, socPct float64, modes []Mode, rates, stops []float64) ([]Step, float64) {
	eff := math.Sqrt(st.RoundTripEff / 100)
	m := model{
		cap: st.BatteryKWh, inv: st.InverterKW,
		// Control holds the battery at the floor (see app/control.go), so
		// Load first never discharges below it; below it, it stays put.
		minE: st.Floor() / 100 * st.BatteryKWh,
		effC: eff, effD: eff, wear: st.WearCost,
		gridFirst: st.GridFirstEnabled,
		gfRate:    st.GridFirstRate / 100,
		gfE:       math.Max(st.GridFirstStop, st.Floor()) / 100 * st.BatteryKWh,
		rateCap:   st.ChargeRateCap,
		carDrawKW: st.CarDrawKW(),
	}
	e := socPct / 100 * st.BatteryKWh
	steps := make([]Step, len(slots))
	total := 0.0
	for i, s := range slots {
		rate, stop := 100.0, 100.0
		if i < len(rates) && rates[i] > 0 {
			rate = rates[i]
		}
		if i < len(stops) {
			stop = stops[i]
		}
		m.chgRate, m.stopE = rate/100, stop/100*st.BatteryKWh
		if stop < 0 {
			// Hold (HoldStop): never charge from the grid; PV surplus still
			// charges and a load deficit is imported.
			m.stopE = 0
		}
		steps[i] = m.sim(modes[i], e, s)
		e = steps[i].E1
		total += steps[i].Cost
	}
	return steps, total
}

// Result is the chosen plan.
type Result struct {
	Modes                  []Mode
	Steps                  []Step
	Objective              float64 // kr, incl. value of energy left at the end
	Cost                   float64 // kr, slots only
	Baseline               float64 // objective of Load first all the time
	ChargeRate, StopCharge float64 // % suggested for Battery first; 0 = not used
	// BFRate/BFStop are the charge rate and stop charge the modes were
	// planned with, also when no slot charges from the grid (hold: stop
	// charge below the battery level keeps the battery from charging).
	BFRate, BFStop float64
}

// tolerance: prefer a gentler charge rate / lower stop if it costs at most this much more.
const tolerance = 1.0 // kr

func optimize(st Settings, slots []Slot, socPct float64, current Mode) Result {
	return optimizeFull(st, slots, socPct, current, false)
}

// optimizeFull is optimize with the daily full charge's state today:
// fullToday reports that the battery has already been full today, so the
// plan's first day needs no further full charge.
func optimizeFull(st Settings, slots []Slot, socPct float64, current Mode, fullToday bool) Result {
	eff := math.Sqrt(st.RoundTripEff / 100)
	m := model{
		cap: st.BatteryKWh, inv: st.InverterKW,
		// The same floor as simulateModes and control (see app/control.go).
		minE: st.Floor() / 100 * st.BatteryKWh,
		effC: eff, effD: eff, wear: st.WearCost,
		gridFirst:  st.GridFirstEnabled,
		gfRate:     st.GridFirstRate / 100,
		gfE:        math.Max(st.GridFirstStop, st.Floor()) / 100 * st.BatteryKWh,
		switchCost: st.SwitchCost,
		rateCap:    st.ChargeRateCap,
		carDrawKW:  st.CarDrawKW(),
		// The daily full charge: the optimiser decides when the battery
		// touches 100 %, so the stop-charge candidates extend to 100 % even
		// when MaxStopCharge (the cap for the rest of the day) is lower.
		fullCharge: st.FullCharge,
	}
	if m.fullCharge && firstDayExcused(st, slots, socPct, fullToday) {
		m.fullStart = 1
	}
	// Energy left at the end is valued at what it would cost to refill it
	// cheaply — conservative, so the plan doesn't hoard energy past the horizon.
	m.terminalKWh = terminalPrice(st, slots)
	e0 := socPct / 100 * st.BatteryKWh

	lf := LoadFirst
	savedFull := m.fullCharge
	m.fullCharge = false // baseline is plain Load first, no full-charge penalty
	_, _, baseline := m.solve(slots, e0, current, &lf)
	m.fullCharge = savedFull

	type cand struct {
		rate, stop float64
		modes      []Mode
		steps      []Step
		obj        float64
	}
	// The user's power cap: never suggest a Battery first charge rate above
	// MaxChargeRate. Include the cap itself when it is not a multiple of 10.
	maxRate := st.MaxChargeRate
	if maxRate < 10 {
		maxRate = 10
	}
	rates := []float64{}
	for rate := 20.0; rate <= maxRate; rate += 10 {
		rates = append(rates, rate)
	}
	if maxRate < 20 {
		rates = []float64{maxRate}
	} else if math.Mod(maxRate, 10) != 0 {
		rates = append(rates, maxRate)
	}

	maxStop := st.MaxStopCharge
	if st.FullCharge {
		maxStop = 100
	}
	if maxStop <= 0 || maxStop > 100 {
		maxStop = 100
	}
	stops := []float64{}
	for stop := 30.0; stop <= maxStop; stop += 10 {
		stops = append(stops, stop)
	}
	if maxStop < 30 {
		stops = []float64{maxStop}
	} else if math.Mod(maxStop, 10) != 0 {
		stops = append(stops, maxStop)
	}

	var cands []cand
	for _, rate := range rates {
		for _, stop := range stops {
			m.chgRate, m.stopE = rate/100, stop/100*st.BatteryKWh
			modes, steps, obj := m.solve(slots, e0, current, nil)
			cands = append(cands, cand{rate, stop, modes, steps, obj})
		}
	}
	best := cands[0]
	for _, c := range cands {
		if c.obj < best.obj {
			best = c
		}
	}
	// Rate/stop tie-break within tolerance of the cheapest: gentlest rate
	// and lowest stop by default (low currents, less wear); FastRate prefers
	// the fastest rate instead, which concentrates the charge in the
	// cheapest hours.
	chosen := best
	for _, c := range cands {
		if c.obj > best.obj+tolerance {
			continue
		}
		if st.FastRate {
			if c.rate > chosen.rate || (c.rate == chosen.rate && c.stop < chosen.stop) {
				chosen = c
			}
		} else if c.rate < chosen.rate || (c.rate == chosen.rate && c.stop < chosen.stop) {
			chosen = c
		}
	}

	r := Result{Modes: chosen.modes, Steps: chosen.steps, Objective: chosen.obj, Baseline: baseline,
		BFRate: chosen.rate, BFStop: chosen.stop}
	charges := false
	for i, md := range chosen.modes {
		r.Cost += chosen.steps[i].Cost
		if md == BatteryFirst && chosen.steps[i].Charge > 0.01 {
			charges = true
		}
	}
	if charges {
		r.ChargeRate, r.StopCharge = chosen.rate, chosen.stop
	}
	return r
}
