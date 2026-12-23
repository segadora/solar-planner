package planner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"solar-planner/internal/evopt"
)

// Optimizer finds the cheapest battery schedule: evcc's optimizer
// (evopt.Client) in production, a fake in tests.
type Optimizer interface {
	Optimize(ctx context.Context, r evopt.Request) (*evopt.Result, error)
}

// decisions is what the inverter should do in each slot.
type decisions struct {
	Modes []Mode
	Rates []float64 // Battery first charge rate, %
	Stops []float64 // Battery first stop charge, %; HoldStop = hold
}

const (
	// minFlow is the energy (kWh) below which a flow in the schedule is
	// solver noise.
	minFlow = 0.02
	// FullChargeWindow is how long after its start a daily full charge that
	// was missed or interrupted is still made up for. Later in the day it
	// would run at the day's prices.
	FullChargeWindow = 4 * time.Hour
	// fullSOC is the measured level that completes the daily full charge.
	// Below 100: the stored levels are half hour means.
	fullSOC = 98.0
)

// optimize asks the optimizer for the cheapest schedule and turns it into
// inverter modes. It marks the daily full charge's slots in slots; charged says
// today's is done already.
func optimize(ctx context.Context, opt Optimizer, st Settings, slots []Slot, socPct float64, charged bool) (decisions, error) {
	if opt == nil {
		return decisions{}, fmt.Errorf("%w: no optimizer is configured", evopt.ErrUnavailable)
	}
	if st.BatteryKWh <= 0 || st.InverterKW <= 0 || st.RoundTripEff <= 0 {
		return decisions{}, errors.New("the battery capacity, inverter power and efficiency must be set")
	}
	var d decisions
	endPrice := terminalPrice(slots)
	for from := 0; from < len(slots); {
		rest := slots[from:]
		charges := markFullCharges(st, rest, socPct, charged)
		res, err := opt.Optimize(ctx, optimizerRequest(st, rest, socPct, endPrice))
		if err != nil {
			return decisions{}, err
		}
		part := decide(st, rest, res)
		n := len(rest)
		// A full charge has time for an empty battery and would hold a
		// fuller one full, buying the house's load, until the end of it. So
		// the plan is kept until the battery is full, with one half hour as
		// the margin, and made again from there.
		steps, _ := simulateModes(st, rest, socPct, part.Modes, part.Rates, part.Stops)
		for _, charge := range charges {
			full := slices.IndexFunc(charge, func(i int) bool { return steps[i].E1 >= st.BatteryKWh-0.01 })
			if full < 0 || full+2 >= len(charge) {
				continue
			}
			n = charge[full+1] + 1
			for i := n; i < len(rest); i++ {
				rest[i].FullCharge = false
			}
			socPct, charged = steps[n-1].E1/st.BatteryKWh*100, true
			break
		}
		d.Modes = append(d.Modes, part.Modes[:n]...)
		d.Rates = append(d.Rates, part.Rates[:n]...)
		d.Stops = append(d.Stops, part.Stops[:n]...)
		from += n
	}
	return d, nil
}

// chargeRate is the highest charge rate (%) in the slot: the user's limit
// and what the fuse carries.
func (st Settings) chargeRate(sl Slot) float64 {
	return st.capSlot(math.Min(st.MaxChargeRate, 100), sl)
}

// chargeKWh is the most the slot can charge, before losses.
func (st Settings) chargeKWh(sl Slot) float64 {
	return st.chargeRate(sl) / 100 * st.InverterKW * sl.Hours
}

// markFullCharges marks the slots of every daily full charge in the plan: from
// Settings.FullChargeFrom, for as long as an empty battery needs at the
// highest rate (optimize drops what the plan doesn't use). It returns each
// charge's slots.
//
// A charge that should be running already (a replan) goes on until the
// battery has been full (charged), but doesn't start later than
// FullChargeWindow after its time.
func markFullCharges(st Settings, slots []Slot, socPct float64, charged bool) (charges [][]int) {
	if !st.FullCharge || len(slots) == 0 {
		return nil
	}
	eff := math.Sqrt(st.RoundTripEff / 100)
	empty := (100 - st.Floor()) / 100 * st.BatteryKWh / eff // kWh to fill it
	fill := func(i int, need float64) {
		var charge []int
		for ; i < len(slots) && need > 1e-6; i++ {
			if slots[i].Hold { // the car has the half hour
				continue
			}
			if kwh := st.chargeKWh(slots[i]); kwh > 0 {
				slots[i].FullCharge = true
				charge = append(charge, i)
				need -= kwh
			}
		}
		if len(charge) > 0 {
			charges = append(charges, charge)
		}
	}
	now := slots[0].Start
	if from := st.fullChargeStart(now); now.After(from) && now.Before(from.Add(FullChargeWindow)) && !charged {
		// Room for a battery that is lower than it reads, up to the drift
		// that would replan.
		fill(0, math.Min(empty, (100-socPct+st.DriftLimit())/100*st.BatteryKWh/eff))
	}
	for i, sl := range slots {
		if from := st.fullChargeStart(sl.Start); !from.Before(now) && !sl.Start.After(from) && sl.End.After(from) {
			fill(i, empty)
		}
	}
	return charges
}

// optimizerRequest describes the installation and the slots to the optimizer.
// endPrice is what energy left at the end is worth, kr/kWh.
func optimizerRequest(st Settings, slots []Slot, socPct, endPrice float64) evopt.Request {
	eff := math.Sqrt(st.RoundTripEff / 100)
	capWh := st.BatteryKWh * 1000
	soc := math.Max(0, math.Min(100, socPct))
	maxLevel := math.Max(st.MaxStopCharge, soc)
	fullCharge := slices.ContainsFunc(slots, func(s Slot) bool { return s.FullCharge })
	if st.MaxStopCharge <= 0 || fullCharge {
		maxLevel = 100
	}
	// The optimizer takes one grid charge limit for all slots, the fuse's
	// depends on each slot's load: use the typical one here, decide caps
	// every slot by its own.
	caps := make([]float64, len(slots))
	maxBuy := 0.0
	for i, s := range slots {
		caps[i] = st.chargeRate(s)
		maxBuy = math.Max(maxBuy, s.Buy)
	}
	sort.Float64s(caps)
	b := evopt.Battery{
		ChargeFromGrid: true, DischargeToGrid: st.GridFirstEnabled,
		Capacity: capWh, Min: st.Floor() / 100 * capWh, Max: maxLevel / 100 * capWh, Initial: soc / 100 * capWh,
		ChargeMax:       st.InverterKW * 1000,
		ChargeMaxImport: st.InverterKW * 10 * caps[len(caps)/2],
		DischargeMax:    st.InverterKW * 1000,
		EndValue:        endPrice * eff / 1000,
	}
	if fullCharge {
		b.Demand = make([]float64, len(slots)) // Wh
		for i, s := range slots {
			if s.FullCharge { // a demand above the grid charge limit would be cut to it
				b.Demand[i] = st.chargeKWh(s) * 1000
				b.ChargeMaxImport = math.Max(b.ChargeMaxImport, b.Demand[i]/s.Hours)
			}
		}
	}
	r := evopt.Request{EtaC: eff, EtaD: eff,
		Strategy: evopt.Strategy{Charging: "charge_before_export", Discharging: "discharge_before_import"}}
	ts := &r.TimeSeries
	for _, s := range slots {
		load, pv, buy, sell := s.Load, s.PV, s.Buy, s.Sell
		if s.Hold {
			// The battery is held for the car: nothing to cover or to
			// store, and no reason to charge.
			load, pv, buy, sell = 0, 0, 2*maxBuy, 0
		}
		ts.Seconds = append(ts.Seconds, max(1, int(math.Round(s.Hours*3600))))
		ts.Load = append(ts.Load, math.Max(0, load)*s.Hours*1000)
		ts.PV = append(ts.PV, math.Max(0, pv)*s.Hours*1000)
		ts.Buy = append(ts.Buy, buy/1000)
		ts.Sell = append(ts.Sell, sell/1000)
	}
	r.Batteries = []evopt.Battery{b}
	return r
}

// decide turns the schedule's energy flows into inverter modes.
//
//   - charging more than the PV surplus: Battery first, at the 10 % rate step
//     that carries it, up to the level the charging run ends at
//   - discharging into the grid: Grid first
//   - a load the battery could cover but the schedule buys: hold
//   - everything else: Load first
func decide(st Settings, slots []Slot, res *evopt.Result) decisions {
	n := len(slots)
	d := decisions{Modes: make([]Mode, n), Rates: make([]float64, n), Stops: make([]float64, n)}
	b := res.Batteries[0]
	floor := st.Floor() / 100 * st.BatteryKWh
	maxStop := st.MaxStopCharge
	if maxStop <= 0 || maxStop > 100 {
		maxStop = 100
	}
	fromGrid := func(i int) bool {
		s := slots[i]
		return !s.Hold && b.Charge[i]/1000 > math.Max(0, s.PV-s.Load)*s.Hours+minFlow
	}
	for i, s := range slots {
		top := st.chargeRate(s)
		hold := func() { d.Modes[i], d.Rates[i], d.Stops[i] = BatteryFirst, top, HoldStop }
		charge, discharge := b.Charge[i]/1000, b.Discharge[i]/1000
		deficit := math.Max(0, s.Load-s.PV) * s.Hours
		switch {
		case s.Hold:
			hold()
		case s.FullCharge:
			d.Modes[i], d.Rates[i], d.Stops[i] = BatteryFirst, top, 100
		case fromGrid(i):
			if top <= 0 { // no room under the fuse
				hold()
				break
			}
			end := i
			for end+1 < n && fromGrid(end+1) && !slots[end+1].FullCharge {
				end++
			}
			rate := math.Ceil(charge/s.Hours/st.InverterKW*10-1e-6) * 10
			d.Modes[i] = BatteryFirst
			d.Rates[i] = math.Min(top, math.Max(10, rate))
			d.Stops[i] = math.Min(maxStop, math.Ceil(b.Level[end]/1000/st.BatteryKWh*100-1e-3))
		case st.GridFirstEnabled && discharge > deficit+minFlow && res.GridExport[i]/1000 > minFlow:
			d.Modes[i], d.Rates[i], d.Stops[i] = GridFirst, top, maxStop
		case deficit > minFlow && discharge < deficit/2 && b.Level[i]/1000 > floor+0.1:
			hold()
		default:
			d.Modes[i], d.Rates[i], d.Stops[i] = LoadFirst, top, maxStop
		}
	}
	return d
}
