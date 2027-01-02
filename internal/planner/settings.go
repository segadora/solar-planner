package planner

import (
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"solar-planner/internal/forecast"
)

// Floor is the battery level (%) the battery must not be discharged below:
// MinSOC.
func (s Settings) Floor() float64 {
	return s.MinSOC
}

// Settings describe the installation and the economics used by the planner.
// They're edited on the page and stored as JSON in planner_settings.
type Settings struct {
	BatteryKWh    float64 `json:"battery_kwh"`     // usable capacity, 25 kWh
	InverterKW    float64 `json:"inverter_kw"`     // AC rating, 10 kW (also caps charge/discharge power)
	MaxChargeRate float64 `json:"max_charge_rate"` // % of InverterKW the planner may use for charging
	MaxStopCharge float64 `json:"max_stop_charge"` // % SOC the planner may charge up to

	MinSOC       float64 `json:"min_soc"`        // % Load first stops discharging here
	RoundTripEff float64 `json:"round_trip_eff"` // % energy out / energy in
	SellFee      float64 `json:"sell_fee"`       // extra kr/kWh off the sell price (spot minus the feed-in tariff) when exporting

	// Grid first sells at full power down to Floor, as the optimizer plans it.
	GridFirstEnabled bool `json:"grid_first_enabled"`

	LoadDays      int     `json:"load_days"`       // days of history used for expected load
	DefaultLoadKW float64 `json:"default_load_kw"` // used where there is no history

	// Daily full charge (LFP balancing): the battery is charged to 100 % from
	// FullChargeFrom ("HH:MM", local time) every day, whatever the prices;
	// the optimizer plans the rest around it. MaxStopCharge caps the battery
	// outside it.
	FullCharge     bool   `json:"full_charge"`
	FullChargeFrom string `json:"full_charge_from"`

	// PVForecast is the Solcast estimate the plan is built on: "p10"
	// (pessimistic), "p50" (the median) or "p90" (optimistic). Empty is
	// p50, the value for settings saved before the choice existed. It
	// drives everything that reads the plan's PV — grid charging, the daily
	// full charge, car charging and the chart.
	PVForecast string `json:"pv_forecast"`

	// Automatic control: the plan's current stretch goes into work mode
	// slot 1 (see CurrentWorkSlot), slots 2–Slots are left to the user, and
	// every minute the apply job sets the inverter-wide settings for the
	// current half hour.
	AutoControl bool `json:"auto_control"`
	// InverterFirmware is how the inverter takes its time-of-use periods:
	// "classic" (or empty, settings saved before the choice existed) or
	// "time_period", Growatt's firmware from late 2026 whose app shows
	// "Time period" slots (see growatt.FirmwareTimePeriod).
	InverterFirmware string `json:"inverter_firmware"`
	// ControlSlot is the one slot control used before it laid the plan
	// over every slot. Unused; kept so a release still running on the
	// same settings during a rollout finds its slot.
	ControlSlot int `json:"control_slot"`

	// Drift check: how far (in percentage points) the measured battery level
	// may differ from the plan before the plan-check job rebuilds the plan.
	SOCDriftPct float64 `json:"soc_drift_pct"`

	// Overcurrent guard. It is a second line of defence, not a fuse.
	GuardEnabled       bool    `json:"guard_enabled"`
	GuardMetric        string  `json:"guard_metric"`          // "grid" (import) or "load"
	GuardLimitW        float64 `json:"guard_limit_w"`         // trip above this
	GuardReleaseW      float64 `json:"guard_release_w"`       // release below this
	GuardTripDelayS    float64 `json:"guard_trip_delay_s"`    // seconds above the limit
	GuardReleaseDelayS float64 `json:"guard_release_delay_s"` // seconds below the release level
	GuardAction        string  `json:"guard_action"`          // load_first | hold | off
	GuardFailSafe      bool    `json:"guard_fail_safe"`       // hold if metrics go stale
	GuardMaxAmps       float64 `json:"guard_max_amps"`        // fuse size, for the watt hint
	GuardVoltage       float64 `json:"guard_voltage"`         // phase voltage, for the watt hint
	GuardPhases        int     `json:"guard_phases"`          // 1 or 3
	GuardCooldownS     float64 `json:"guard_cooldown_s"`      // minimum time between trips
	// Charge rates the fuse can carry: the inverter draws GuardChargeFactor kW
	// from the grid per kW of nominal charge power, and the plan keeps
	// GuardMarginW below GuardLimitW (see GuardRateCap).
	GuardChargeFactor float64 `json:"guard_charge_factor"`
	GuardMarginW      float64 `json:"guard_margin_w"`

	// Car charging in the plan. When the car is plugged in but not charging
	// (a Zaptec charger the app controls, and a Mercedes SOC to read), the
	// plan charges the car in the cheapest hours instead of letting it
	// trickle all day: it needs CarCapacityKWh·(limit − SOC)/100 of energy
	// in the car, the limit being the charge limit set in the Mercedes app
	// but at least CarMinTargetSOC (80 %, also when the car reports none)
	// (plus CarChargeEff's losses from the grid), draws at most CarMaxKW,
	// and while it charges the inverter is held (Battery first that neither
	// charges from the grid nor discharges). 0 in CarCapacityKWh leaves the
	// car out of the plan.
	CarCapacityKWh float64 `json:"car_capacity_kwh"`
	CarMaxKW       float64 `json:"car_max_kw"`
	// CarReadyBy is the local time of day ("HH:MM") the car must be at
	// its charge limit by: the plan charges it in the cheapest hours before the
	// next such time, and only what cannot fit there goes later. Empty is
	// no deadline (the cheapest hours of the whole horizon).
	CarReadyBy string `json:"car_ready_by"`
	// CarMode is the Overview car card's charging mode: "now" authorizes
	// charging the moment the car is plugged in, whatever the plan says,
	// until it is switched back; empty and "later" leave charging to the
	// plan's cheapest hours (a charge started outside them is paused so
	// the plan charges the car later instead).
	// CarModeSurplus charges only from solar power that would be exported.
	CarMode string `json:"car_mode"`
	// CarSpeedA is each charger's charge speed (A) set by hand, by charger
	// id, while the surplus mode sets the speed; it is empty once returned.
	CarSpeedA map[string]int `json:"car_speed_a,omitempty"`
	// CarSurplusLeaving is the charger whose surplus charge must still be
	// paused, now that the mode is over; empty once it is.
	CarSurplusLeaving string `json:"car_surplus_leaving,omitempty"`
	// CarSurplusGridW is how much the surplus mode may buy from the grid (W):
	// a charge starts that much earlier and runs that much faster.
	CarSurplusGridW float64 `json:"car_surplus_grid_w"`
	// CarBattery is what the house battery does while the car charges:
	// empty and CarBatteryHold hold it (no grid charging, no discharge),
	// CarBatteryNothing leaves it to its own plan, grid charging only as
	// fast as the fuse allows next to the car (see ChargeRateCap).
	CarBattery string `json:"car_battery"`
}

const (
	CarBatteryHold    = "hold"
	CarBatteryNothing = "nothing"
)

// CarModeSurplus is the CarMode that charges with surplus solar power.
const CarModeSurplus = "surplus"

// CarSurplusGridMaxW bounds CarSurplusGridW: under the lowest charge speed, so
// that a charge always needs some surplus.
const CarSurplusGridMaxW = 3000

// CarFuseHeadroomA is how far below the fuse size (per phase) the total draw
// stays while the house battery charges next to the car.
const CarFuseHeadroomA = 10.0

// HoldsForCar reports whether the battery is held while the car charges. Not in
// surplus mode: a held battery doesn't charge, which would look like surplus.
func (s Settings) HoldsForCar() bool {
	return s.CarBattery != CarBatteryNothing && s.CarMode != CarModeSurplus
}

// CarDrawKW is what a charging car draws: its full power, because the
// charging speed can't be controlled.
func (s Settings) CarDrawKW() float64 {
	if s.CarMaxKW > 0 {
		return s.CarMaxKW
	}
	return 11 // a common three-phase 16 A home charger
}

// SlotCarDrawKW is what the car charging in the slot draws: that car's power,
// or the settings' car's.
func (s Settings) SlotCarDrawKW(sl Slot) float64 {
	if sl.CarDraw > 0 {
		return sl.CarDraw
	}
	return s.CarDrawKW()
}

// CarDeadline is the next moment after now the car must be charged by (the
// next CarReadyBy in now's location), and false without a deadline.
func (s Settings) CarDeadline(now time.Time) (time.Time, bool) {
	h, m, ok := parseClock(s.CarReadyBy)
	if !ok {
		return time.Time{}, false
	}
	y, mo, d := now.Date()
	t := time.Date(y, mo, d, h, m, 0, 0, now.Location())
	if !t.After(now) {
		t = time.Date(y, mo, d+1, h, m, 0, 0, now.Location())
	}
	return t, true
}

// DefaultFullChargeFrom is when the daily full charge starts: late in the
// night tariff, so the battery is full as the day's prices begin.
const DefaultFullChargeFrom = "04:00"

// fullChargeStart is when the daily full charge starts on t's day.
func (s Settings) fullChargeStart(t time.Time) time.Time {
	h, m, ok := parseClock(s.FullChargeFrom)
	if !ok {
		h, m, _ = parseClock(DefaultFullChargeFrom)
	}
	y, mo, d := t.Date()
	return time.Date(y, mo, d, h, m, 0, 0, t.Location())
}

// parseClock reads "HH:MM" (24 h).
func parseClock(v string) (h, m int, ok bool) {
	t, err := time.Parse("15:04", strings.TrimSpace(v))
	if err != nil {
		return 0, 0, false
	}
	return t.Hour(), t.Minute(), true
}

func DefaultSettings() Settings {
	return Settings{
		BatteryKWh:    25,
		InverterKW:    10,
		MaxChargeRate: 80,
		MaxStopCharge: 90,
		MinSOC:        10,
		RoundTripEff:  90,
		SellFee:       0.05,
		LoadDays:      14,
		DefaultLoadKW: 0.6,

		FullChargeFrom: DefaultFullChargeFrom,

		ControlSlot: 1,
		SOCDriftPct: DefaultSOCDriftPct,

		GuardMetric:        "grid",
		GuardLimitW:        7500,
		GuardReleaseW:      6500,
		GuardTripDelayS:    10,
		GuardReleaseDelayS: 60,
		GuardAction:        "load_first",
		GuardFailSafe:      true,
		GuardMaxAmps:       35,
		GuardVoltage:       230,
		GuardPhases:        1,
		GuardCooldownS:     300,
		GuardChargeFactor:  1.2,
		GuardMarginW:       500,
	}
}

// PVForecasts are the PVForecast values, the median first.
var PVForecasts = []string{"p50", "p10", "p90"}

// PVFrom is the estimate (kW) of p that the plan uses, per PVForecast.
func (s Settings) PVFrom(p forecast.Period) float64 {
	switch s.PVForecast {
	case "p10":
		return p.PVEstimate10
	case "p90":
		return p.PVEstimate90
	}
	return p.PVEstimate
}

// GuardRateCap is the highest Battery first charge rate (%) the fuse can carry
// next to a house load of loadKW: the largest rate with
//
//	loadKW·1000 + rate/100 · InverterKW·1000 · GuardChargeFactor <= GuardLimitW − GuardMarginW
//
// floored to a whole 10 % step (so small load changes don't rewrite the rate
// every minute) and clamped to 0–100. Without an enabled guard there is no
// cap (100). PV is ignored on purpose: that is conservative, and the trips
// happen at night. 0 means no grid charging fits next to that load.
//
// The load is the inverter's total/load_power. Production data shows it
// excludes the battery's own charging (the load stayed 1.0–1.5 kW while the
// grid import was 7–11 kW during grid charging), but it rises by about
// 0.2–0.3 kW at the full charge rate. Control therefore raises a cap only with
// 0.5 kW of headroom (see decideDesired), or the rate would flip back and
// forth on a step boundary.
func (s Settings) GuardRateCap(loadKW float64) float64 {
	if !s.GuardEnabled || s.GuardLimitW <= 0 {
		return 100
	}
	return s.rateUnder(s.GuardLimitW-s.GuardMarginW, loadKW)
}

// ChargeRateCap is the highest Battery first charge rate (%) next to a house
// load of loadKW and a car drawing carKW on its own circuit (0 = not
// charging). Without a car it is GuardRateCap. With one, house, car and
// battery also stay CarFuseHeadroomA below the fuse, whether or not the guard
// is on.
func (s Settings) ChargeRateCap(loadKW, carKW float64) float64 {
	if carKW <= 0 {
		return s.GuardRateCap(loadKW)
	}
	fuseW := (s.GuardMaxAmps - CarFuseHeadroomA) * s.GuardVoltage * float64(s.GuardPhases)
	total := math.Max(0, loadKW) + carKW
	return math.Min(s.GuardRateCap(total), s.rateUnder(fuseW, total))
}

// rateUnder is the highest charge rate (%, in 10 % steps) that keeps loadKW
// plus the charging under limitW.
func (s Settings) rateUnder(limitW, loadKW float64) float64 {
	factor := s.GuardChargeFactor
	if factor <= 0 {
		factor = 1 // a zero value (hand-built Settings) would mean no draw at all
	}
	perPct := s.InverterKW * 1000 * factor / 100 // grid W per 1 % of rate
	if perPct <= 0 {
		return 100
	}
	if math.IsNaN(loadKW) || loadKW < 0 {
		loadKW = 0
	}
	room := limitW - loadKW*1000
	if room <= 0 {
		return 0
	}
	// The small epsilon keeps an exact multiple (e.g. 40.0 computed as
	// 39.999…) from dropping a step.
	rate := math.Floor(room/perPct/10+1e-9) * 10
	return math.Max(0, math.Min(100, rate))
}

// Slots is the number of work mode time slots (time-of-use periods) the
// Growatt MOD TL3-XH has (growatt.SlotCount, which imports this package; a
// test keeps them equal).
const Slots = 8

// PlanSlots is the number of work mode slots the planner owns while it
// controls the inverter: slot 1, which runs the plan. Slots 2–Slots are the
// user's; the inverter runs the first enabled slot that covers the time of
// day, so slot 1 outranks them while it is on.
const PlanSlots = 1

// DefaultSOCDriftPct is how far the measured battery level may sit from the
// plan before the plan-check job rebuilds it, in percentage points. Ten points
// is well outside the noise of a half hour (a 25 kWh pack at 10 kW moves
// ~20 points an hour) and still keeps the plan honest when the household load
// or the weather turns out differently.
const DefaultSOCDriftPct = 10

// DriftLimit is the configured drift limit, defaulted for settings saved
// before the check existed.
func (st Settings) DriftLimit() float64 {
	if st.SOCDriftPct <= 0 {
		return DefaultSOCDriftPct
	}
	return st.SOCDriftPct
}

// Drifted reports whether the measured battery level is far enough from the
// level the plan expected to justify rebuilding it.
func (st Settings) Drifted(measured, planned float64) bool {
	return math.Abs(measured-planned) >= st.DriftLimit()
}

// ControlFromForm reads the automatic control form into st.
func ControlFromForm(f url.Values, st Settings) (Settings, error) {
	st.AutoControl = f.Get("auto_control") == "on"
	if f.Has("inverter_firmware") {
		switch v := f.Get("inverter_firmware"); v {
		case FirmwareClassic, FirmwareTimePeriod:
			st.InverterFirmware = v
		default:
			return st, fmt.Errorf("unknown inverter firmware %q", v)
		}
	}
	return st, nil
}

// The InverterFirmware values.
const (
	FirmwareClassic    = "classic"
	FirmwareTimePeriod = "time_period"
)

// TimePeriodFirmware reports whether the inverter has the time-period
// firmware.
func (st Settings) TimePeriodFirmware() bool { return st.InverterFirmware == FirmwareTimePeriod }

// FromForm reads the planner settings form on top of st (the saved
// settings): the planner fields when round_trip_eff is posted, the inverter
// fields when battery_kwh is, the overcurrent guard fields when
// guard_limit_w is, and car_battery with an optional car_surplus_grid_w. A form may carry any of
// them, so the Planner, Inverter, Overcurrent guard and Zaptec cards save
// independently; fields not in the form keep their saved value.
func FromForm(f url.Values, st Settings) (Settings, error) {
	plannerForm := f.Has("round_trip_eff")
	inverterForm := f.Has("battery_kwh")
	guardForm := f.Has("guard_limit_w")
	carForm := f.Has("car_battery")
	if !plannerForm && !inverterForm && !guardForm && !carForm {
		return st, fmt.Errorf("the form has no planner, inverter or guard fields")
	}
	if plannerForm {
		if err := plannerFromForm(f, &st); err != nil {
			return st, err
		}
	}
	if inverterForm {
		if err := inverterFromForm(f, &st); err != nil {
			return st, err
		}
	}
	if guardForm {
		if err := guardFromForm(f, &st); err != nil {
			return st, err
		}
	}
	if carForm {
		v := f.Get("car_battery")
		if v != CarBatteryHold && v != CarBatteryNothing {
			return st, fmt.Errorf("car_battery must be hold or nothing")
		}
		st.CarBattery = v
		if f.Has("car_surplus_grid_w") {
			w, err := strconv.ParseFloat(f.Get("car_surplus_grid_w"), 64)
			if err != nil || !(w >= 0 && w <= CarSurplusGridMaxW) {
				return st, fmt.Errorf("car_surplus_grid_w must be a number between 0 and %d", CarSurplusGridMaxW)
			}
			st.CarSurplusGridW = w
		}
	}
	if st.GuardReleaseW > st.GuardLimitW {
		return st, fmt.Errorf("guard_release_w must not be above guard_limit_w")
	}
	if st.MaxStopCharge < st.MinSOC {
		return st, fmt.Errorf("max_stop_charge must be at least min_soc")
	}
	return st, nil
}

// plannerFromForm applies the planner's own fields: costs and the
// consumption estimate.
func plannerFromForm(f url.Values, st *Settings) error {
	num := func(name string, dst *float64, min, max float64) error {
		v, err := strconv.ParseFloat(f.Get(name), 64)
		if err != nil || v < min || v > max {
			return fmt.Errorf("%s must be a number between %g and %g", name, min, max)
		}
		*dst = v
		return nil
	}
	var days float64
	for _, err := range []error{
		num("round_trip_eff", &st.RoundTripEff, 50, 100),
		num("sell_fee", &st.SellFee, -1, 5),
		num("load_days", &days, 1, 60),
		num("default_load_kw", &st.DefaultLoadKW, 0, 50),
		num("soc_drift_pct", &st.SOCDriftPct, 1, 100),
	} {
		if err != nil {
			return err
		}
	}
	// The car fields are optional: forms saved before car charging existed
	// (and scripts) keep working, and an absent field keeps its value.
	optNum := func(name string, dst *float64, min, max float64) error {
		if !f.Has(name) {
			return nil
		}
		return num(name, dst, min, max)
	}
	for _, err := range []error{
		optNum("car_capacity_kwh", &st.CarCapacityKWh, 0, 500),
		optNum("car_max_kw", &st.CarMaxKW, 0, 500),
	} {
		if err != nil {
			return err
		}
	}
	if f.Has("car_ready_by") {
		v, err := ParseReadyBy(f.Get("car_ready_by"))
		if err != nil {
			return err
		}
		st.CarReadyBy = v
	}
	st.LoadDays = int(days)
	st.FullCharge = f.Get("full_charge") == "on"
	if f.Has("full_charge_from") {
		h, m, ok := parseClock(f.Get("full_charge_from"))
		if !ok {
			return fmt.Errorf("full_charge_from must be a time of day (HH:MM)")
		}
		st.FullChargeFrom = fmt.Sprintf("%02d:%02d", h, m)
	}
	// Optional like the car fields: a form without it keeps the saved choice.
	if f.Has("pv_forecast") {
		v := f.Get("pv_forecast")
		if !slices.Contains(PVForecasts, v) {
			return fmt.Errorf("pv_forecast must be p10, p50 or p90")
		}
		st.PVForecast = v
	}
	if st.CarCapacityKWh == 0 {
		st.CarMaxKW, st.CarReadyBy = 0, "" // car charging off: clear the rest
		if st.CarMode != CarModeSurplus {  // which needs no car
			st.CarMode = ""
		}
	} else if st.CarMaxKW <= 0 {
		st.CarMaxKW = 11 // a common three-phase 16 A home charger
	}
	return nil
}

// inverterFromForm applies the inverter's fields: the battery and power
// limits and the Grid first mode settings.
func inverterFromForm(f url.Values, st *Settings) error {
	num := func(name string, dst *float64, min, max float64) error {
		v, err := strconv.ParseFloat(f.Get(name), 64)
		if err != nil || v < min || v > max {
			return fmt.Errorf("%s must be a number between %g and %g", name, min, max)
		}
		*dst = v
		return nil
	}
	for _, err := range []error{
		num("battery_kwh", &st.BatteryKWh, 1, 200),
		num("inverter_kw", &st.InverterKW, 1, 50),
		num("max_charge_rate", &st.MaxChargeRate, 10, 100),
		num("max_stop_charge", &st.MaxStopCharge, 10, 100),
		num("min_soc", &st.MinSOC, 0, 90),
	} {
		if err != nil {
			return err
		}
	}
	st.GridFirstEnabled = f.Get("grid_first_enabled") == "on"
	return nil
}

// guardFromForm applies the overcurrent guard's fields.
func guardFromForm(f url.Values, st *Settings) error {
	num := func(name string, dst *float64, min, max float64) error {
		v, err := strconv.ParseFloat(f.Get(name), 64)
		if err != nil || v < min || v > max {
			return fmt.Errorf("%s must be a number between %g and %g", name, min, max)
		}
		*dst = v
		return nil
	}
	guardPhases := float64(st.GuardPhases)
	for _, err := range []error{
		num("guard_limit_w", &st.GuardLimitW, 100, 100000),
		num("guard_release_w", &st.GuardReleaseW, 0, 100000),
		num("guard_trip_delay_s", &st.GuardTripDelayS, 0, 3600),
		num("guard_release_delay_s", &st.GuardReleaseDelayS, 0, 3600),
		num("guard_max_amps", &st.GuardMaxAmps, 1, 1000),
		num("guard_voltage", &st.GuardVoltage, 50, 500),
		num("guard_cooldown_s", &st.GuardCooldownS, 0, 86400),
		num("guard_charge_factor", &st.GuardChargeFactor, 1, 2),
		num("guard_margin_w", &st.GuardMarginW, 0, 5000),
	} {
		if err != nil {
			return err
		}
	}
	if v, err := strconv.Atoi(f.Get("guard_phases")); err == nil && (v == 1 || v == 3) {
		guardPhases = float64(v)
	} else if f.Get("guard_phases") != "" {
		return fmt.Errorf("guard_phases must be 1 or 3")
	}
	st.GuardPhases = int(guardPhases)
	st.GuardEnabled = f.Get("guard_enabled") == "on"
	st.GuardFailSafe = f.Get("guard_fail_safe") == "on"
	st.GuardMetric = f.Get("guard_metric")
	if st.GuardMetric != "grid" && st.GuardMetric != "load" {
		return fmt.Errorf("guard_metric must be grid or load")
	}
	st.GuardAction = f.Get("guard_action")
	if st.GuardAction != "load_first" && st.GuardAction != "hold" && st.GuardAction != "off" {
		return fmt.Errorf("guard_action must be load_first, hold or off")
	}
	return nil
}

// ParseReadyBy reads a car_ready_by value: a time of day, stored as "HH:MM",
// or empty for no deadline.
func ParseReadyBy(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	h, m, ok := parseClock(v)
	if !ok {
		return "", fmt.Errorf("car_ready_by must be a time of day (HH:MM) or empty")
	}
	return fmt.Sprintf("%02d:%02d", h, m), nil
}
