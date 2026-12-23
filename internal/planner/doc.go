package planner

import "time"

// Doc is a plan as it was made, in the form stored in planner_plan. It holds
// the inputs (settings, and each half hour's prices, PV forecast and expected
// load) and the optimiser's decision for every slot, so a later process can
// render the same plan instead of planning again from a newer battery level.
// The cron jobs are short-lived commands, so the plan has to survive them.
//
// The manual/AI override is deliberately not part of the doc: it lives in
// planner_override and is laid over the plan when it is rendered.
type Doc struct {
	CreatedAt time.Time `json:"created_at"`
	SOC       float64   `json:"soc"`       // battery level the plan was made with
	SOCKnown  bool      `json:"soc_known"` // false: SOC is the 50 % fallback
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Hours     float64   `json:"hours"`

	Settings Settings  `json:"settings"`
	Slots    []Slot    `json:"slots"`
	Modes    []Mode    `json:"modes"` // the optimiser's decision per slot
	Rates    []float64 `json:"rates"` // Battery first charge rate per slot
	Stops    []float64 `json:"stops"` // Battery first stop charge per slot, HoldStop = hold

	ChargeRate float64 `json:"charge_rate"` // suggested, 0 = not needed
	StopCharge float64 `json:"stop_charge"`
	BFRate     float64 `json:"bf_rate"` // what Battery first blocks without their own rate assume
	BFStop     float64 `json:"bf_stop"`

	// CarSOC is the car's state of charge the plan's car slots start from
	// (CarSOCKnown: a car was planned with a known level), so the plan can
	// show the car's level next to its charging.
	CarSOC      float64 `json:"car_soc,omitempty"`
	CarSOCKnown bool    `json:"car_soc_known,omitempty"`
	// Cars are the cars the plan charges when each has its own charger;
	// CarSOC is then unused.
	Cars []DocCar `json:"cars,omitempty"`

	ForecastFrom  time.Time `json:"forecast_from,omitempty"`
	LoadDaysFound int       `json:"load_days_found,omitempty"`
	NoPV          bool      `json:"no_pv,omitempty"`
	Warnings      []string  `json:"warnings,omitempty"`
}

// Covers reports whether the plan still has half hours ahead of now.
func (d *Doc) Covers(now time.Time) bool {
	return d != nil && len(d.Slots) > 0 && len(d.Modes) == len(d.Slots) &&
		!d.End.IsZero() && now.Before(d.End)
}
