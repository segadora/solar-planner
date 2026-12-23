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
	Hold bool
	// FullCharge is a slot of the daily full charge: Battery first at the
	// highest rate up to 100 %, whatever the prices (see markFullCharges).
	FullCharge bool `json:",omitempty"`
	Forecast   bool // buy/sell price is based on Carnot's spot forecast
}

// model holds the battery/inverter parameters in kWh / kW.
type model struct {
	cap, inv   float64
	minE       float64                             // Load first stops discharging here
	effC, effD float64                             // one-way charge / discharge efficiency
	chgRate    float64                             // Battery first charge rate (0–1)
	rateCap    func(loadKW, carKW float64) float64 // fuse cap on the charge rate (%); nil = none
	carDrawKW  float64                             // what a charging car draws (Settings.CarDrawKW)
	stopE      float64                             // Battery first stop-charge energy
}

// Step is the energy flow in one slot (all kWh).
type Step struct {
	Import, Export float64
	Charge         float64 // into the battery (before losses)
	Discharge      float64 // out of the battery (after losses)
	E1             float64 // stored energy at the end of the slot
	Cost           float64 // kr: import·buy − export·sell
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
		avail := math.Max(0, e0-m.minE) * m.effD
		st.Discharge = math.Min(avail, math.Max(0, inv-pv))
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
	st.Cost = st.Import*s.Buy - st.Export*s.Sell
	return st
}

// terminalPrice is what energy left in the battery at the end of the horizon is
// worth, kr/kWh: the 25th percentile of the buy prices. Conservative,
// so the plan doesn't hoard energy past the horizon. The optimizer gets it too.
func terminalPrice(slots []Slot) float64 {
	if len(slots) == 0 {
		return 0
	}
	buys := make([]float64, len(slots))
	for i, s := range slots {
		buys[i] = s.Buy
	}
	sort.Float64s(buys)
	return math.Max(0, buys[len(buys)/4])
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
	return -math.Max(0, endE-minE) * math.Sqrt(st.RoundTripEff/100) * terminalPrice(slots)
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
		effC: eff, effD: eff,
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
