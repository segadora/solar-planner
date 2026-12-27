// Package planner suggests an inverter work mode (Load first / Battery first
// with grid charging / Grid first) for every 30 minutes of the next two to three days,
// from electricity prices, the Solcast PV forecast and past consumption.
// It only makes suggestions; nothing is written to the inverter.
package planner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"time"

	"solar-planner/internal/forecast"
	"solar-planner/internal/prices"
)

type Config struct {
	Location *time.Location
	Prices   func(from, to time.Time) ([]prices.Price, error)
	PV       func(from, to time.Time) ([]forecast.Period, error) // nil = no forecast (PV 0)
	// LoadHistory returns measured consumption as 30 min means (kW), keyed by period end.
	LoadHistory func(from, to time.Time) ([]LoadPoint, error)
	// SOCHistory returns measured battery state of charge as 30 min means (%), keyed by period end.
	SOCHistory func(from, to time.Time) ([]SOCPoint, error)
	// Optimizer makes the battery plan; without one there is no plan.
	Optimizer Optimizer
}

type Service struct {
	cfg   Config
	store *Store
}

func NewService(cfg Config, store *Store) *Service {
	return &Service{cfg: cfg, store: store}
}

func (s *Service) Store() *Store { return s.store }

// SyncLoad copies measured consumption from the local recorder into the database
// (used for the load profile).
func (s *Service) SyncLoad() error { return s.SyncLoadSince(time.Time{}) }

// SyncLoadSince is SyncLoad with an explicit lower bound: a non-zero since
// replaces the LoadDays/latest-row start, so aggregator -since can rebuild
// the load profile over an imported range. Zero keeps today's behaviour.
func (s *Service) SyncLoadSince(since time.Time) error {
	st, err := s.store.Settings()
	if err != nil {
		return err
	}
	to := time.Now().Truncate(30 * time.Minute)
	from := to.AddDate(0, 0, -st.LoadDays-1)
	latest, err := s.store.LatestLoad()
	if err != nil {
		return err
	}
	if latest.After(from) {
		from = latest.Add(-time.Hour) // re-read the last hour in case it was partial
	}
	if !since.IsZero() {
		from = since.Truncate(30 * time.Minute)
	}
	if !to.After(from) {
		return nil
	}
	pts, err := s.cfg.LoadHistory(from, to)
	if err != nil {
		return err
	}
	if len(pts) > 0 {
		log.Printf("planner: cached %d load periods", len(pts))
	}
	return s.store.SaveLoad(pts, time.Now())
}

// SyncSOC copies measured battery SOC from the local recorder into the database.
func (s *Service) SyncSOC() error { return s.SyncSOCSince(time.Time{}) }

// SyncSOCSince is SyncSOC with an explicit lower bound: a non-zero since
// replaces the seven-day/latest-row start, so aggregator -since can rebuild
// the SOC history over an imported range. Zero keeps today's behaviour.
func (s *Service) SyncSOCSince(since time.Time) error {
	if s.cfg.SOCHistory == nil {
		return nil
	}
	to := time.Now().Truncate(30 * time.Minute)
	from := to.AddDate(0, 0, -7) // keep 7 days of SOC history for charts
	latest, err := s.store.LatestSOC()
	if err != nil {
		return err
	}
	if latest.After(from) {
		from = latest.Add(-time.Hour) // re-read the last hour in case it was partial
	}
	if !since.IsZero() {
		from = since.Truncate(30 * time.Minute)
	}
	if !to.After(from) {
		return nil
	}
	pts, err := s.cfg.SOCHistory(from, to)
	if err != nil {
		return err
	}
	if len(pts) > 0 {
		log.Printf("planner: cached %d SOC periods", len(pts))
	}
	return s.store.SaveSOC(pts, time.Now())
}

// loadProfile averages the stored consumption by local half-hour of day.
func (s *Service) loadProfile(st Settings, now time.Time) (prof [48]float64, have [48]bool, err error) {
	pts, err := s.store.Load(now.AddDate(0, 0, -st.LoadDays), now)
	if err != nil {
		return
	}
	var sum [48]float64
	var n [48]int
	for _, p := range pts {
		t := p.PeriodEnd.Add(-30 * time.Minute).In(s.cfg.Location)
		i := t.Hour()*2 + t.Minute()/30
		sum[i] += p.KW
		n[i]++
	}
	for i := range prof {
		if n[i] > 0 {
			prof[i], have[i] = sum[i]/float64(n[i]), true
		} else {
			prof[i] = st.DefaultLoadKW
		}
	}
	return
}

// ---- view model ----

type SlotView struct {
	Slot
	Mode      Mode
	Charging  bool // Battery first and actually charging (else: holding)
	SOC0      float64
	SOC1      float64
	Step      Step
	ModeClass string // CarClass when the car charges, whatever the battery does
	// BatteryClass is the class of what the battery does, car or not.
	BatteryClass string
	Source       string // auto | manual | ai | guard
	Current      bool
	Rate         float64 // Battery first charge rate (%) used for this half-hour
	// Stop is the Battery first stop charge (%), HoldStop while holding.
	Stop float64 `json:"-"`

	// The car in a slot it charges in (CarKW > 0): its charging speed in
	// percent, and its level at the slot's start and end (CarSOCKnown: the
	// plan has the car's level).
	CarRate          float64
	CarSOC0, CarSOC1 float64
	CarSOCKnown      bool
	CarName          string // with several cars: whose slot it is (Slot.CarID)
}

type Block struct {
	Start, End time.Time
	Mode       Mode
	Label      string
	Class      string
	GridKWh    float64 // net import for the block
	SOC0, SOC1 float64
	Rate       float64 // grid charge rate (%) the block is planned with
	Charging   bool    // Battery first and importing to charge, not just holding

	// A car charging block (Class CarClass): the car's charging speed in
	// percent and the car's level, not the house battery's.
	CarID            int // with several cars, which one
	CarName          string
	CarRate          float64
	CarSOC0, CarSOC1 float64
	CarSOCKnown      bool
}

type Point struct{ X, Y float64 }

type Plan struct {
	Settings  Settings
	SOC       float64
	SOCKnown  bool
	Start     time.Time
	End       time.Time
	Hours     float64
	CreatedAt time.Time // when the plan was made (the stored doc's creation)

	Slots       []SlotView
	Blocks      []Block // detailed charge/hold blocks, car sessions over them (iOS)
	TableBlocks []Block // the battery plan (Battery first split into charging and holding)
	CarBlocks   []Block // the car plan: its charging sessions

	ChargeRate, StopCharge float64 // suggested, 0 = Battery first charging not needed
	BFRate, BFStop         float64 // what Battery first blocks assume (written by automatic control)
	Cost, Baseline, Saving float64
	ImportKWh, ExportKWh   float64
	GridChargeKWh          float64

	ForecastFrom  time.Time // first slot priced from Carnot's forecast (zero = none)
	LoadDaysFound int
	NoPV          bool
	Warnings      []string

	Override       *Override // active manual or AI override (nil = none)
	OverrideActive bool

	// MaxPrice: the chart package's PlanChart payload scales the price axis
	// with it (the web reads PlanChart, not the fields the old SVG chart
	// needed, so those are gone).
	MaxPrice float64
}

// CarInput is a car's part of the planning inputs: whether it is plugged
// in and waiting to charge, and its current state of charge.
type CarInput struct {
	// With several cars each on its own charger: the car's number, name,
	// battery, power and ready-by. All zero for the single car of the
	// settings.
	ID          int
	Name        string
	CapacityKWh float64
	MaxKW       float64
	ReadyBy     string
	// Assumed: the car never reported a level, so SOC is the assumed empty
	// battery and the plan doesn't show it.
	Assumed bool
	// External: not a car to plan but a charge the app can't stop (an
	// unassigned charger); Name is the charger's.
	External bool

	Plugged  bool
	SOC      float64
	SOCKnown bool
	// TargetSOC is the level the plan charges the car to (0 = unknown); see
	// CarTargetSOC.
	TargetSOC float64
	// Charging says the car is charging right now: the plan then goes on
	// from now, so a replan never pauses a running charge.
	Charging bool
}

// TargetKnown reports whether the input carries a charge target.
func (car CarInput) TargetKnown() bool {
	return car.TargetSOC > 0 && car.TargetSOC <= 100
}

// CarMinTargetSOC is the lowest level planned car charging charges to: a
// lower charge limit in the car's app, or none reported, is raised to it.
const CarMinTargetSOC = 80.0

// CarTargetSOC is the level the plan charges the car to: the charge limit
// set in the car's own app (0 = not reported), but at least CarMinTargetSOC.
func CarTargetSOC(limit float64) float64 {
	if limit > 0 && limit <= 100 {
		return math.Max(limit, CarMinTargetSOC)
	}
	return CarMinTargetSOC
}

// CarChargeEff is the share of the energy drawn from the grid that ends up
// in the car's battery (charger and on-board charger losses, AC charging).
const CarChargeEff = 0.9

// CarNeed reports whether the settings want car charging in the plan at
// all, and how much grid energy (kWh, charging losses included) the
// plugged-in car then needs to reach its target. need is ≤ 0 when the car
// is already at or above it. CarCapacityKWh 0 keeps car charging out of the
// plan, and so does a car that has not reported its SOC.
func (st Settings) CarNeed(car CarInput) (need float64, ok bool) {
	if st.CarCapacityKWh <= 0 || !car.Plugged || !car.SOCKnown || !car.TargetKnown() {
		return 0, false
	}
	return st.CarCapacityKWh * (car.TargetSOC - car.SOC) / 100 / CarChargeEff, true
}

// carSlotCost is what one kWh for the car costs in a slot at full charging
// power: the forecast PV surplus (beyond the house load) covers part of it
// at the export price it would otherwise earn, the grid the rest at the
// buy price.
func carSlotCost(s Slot, kw float64) float64 {
	if kw <= 0 {
		return s.Buy
	}
	pv := math.Min(kw, math.Max(0, s.PV-s.Load))
	return (pv*s.Sell + (kw-pv)*s.Buy) / kw
}

// planCar sets CarKW (and the hold, unless the settings leave the battery
// alone) on the slots that charge the car: need
// kWh from the grid in one unbroken session at full power, the cheapest one
// that ends by the ready-by deadline. Without a deadline a session at published
// prices goes before one at forecast prices, or the car could be put off for a
// cheap forecast day after day. It starts now when the car is already
// charging, or when no session can cover the need in time (it then runs on
// past the deadline). It returns the plan notes and the energy left
// unplanned (the horizon is too short).
func planCar(st Settings, slots []Slot, need, soc float64, now time.Time, charging bool) ([]string, float64) {
	total := need
	deadline, hasDeadline := st.CarDeadline(now)
	// Another car's half hours are taken.
	free := func(i int) bool { return slots[i].CarKW <= 0 }
	start := 0
	if !charging {
		best, found, guess := math.Inf(1), false, false
		for i := range slots {
			left, cost, end := need, 0.0, i
			for ; end < len(slots) && left > 0.005 && free(end); end++ {
				kwh := math.Min(st.CarMaxKW*slots[end].Hours, left)
				cost += kwh * carSlotCost(slots[end], st.CarMaxKW)
				left -= kwh
			}
			if left > 0.005 || hasDeadline && slots[end-1].End.After(deadline) {
				continue
			}
			forecast := !hasDeadline && slots[end-1].Forecast
			if found && forecast && !guess {
				continue
			}
			// Equal prices: the earlier session wins.
			if cost < best-1e-9 || guess && !forecast {
				start, best, found, guess = i, cost, true, forecast
			}
		}
		// Too late for the deadline: the first gap the whole session fits
		// in, so another car's session doesn't split it.
		for i := 0; !found && i < len(slots); i++ {
			left := need
			for end := i; end < len(slots) && left > 0.005 && free(end); end++ {
				left -= st.CarMaxKW * slots[end].Hours
			}
			if left <= 0.005 {
				start, found = i, true
			}
		}
	}
	pct := func(kwh float64) float64 { return kwh * CarChargeEff / st.CarCapacityKWh * 100 }

	var inTime, late float64
	for i := start; i < len(slots) && need > 0.005; i++ {
		if slots[i].Hours <= 0 || !free(i) {
			continue
		}
		kw := math.Min(st.CarMaxKW, need/slots[i].Hours)
		if kw <= 0 {
			break
		}
		slots[i].CarKW, slots[i].Hold = kw, st.HoldsForCar()
		need -= kw * slots[i].Hours
		if hasDeadline && !slots[i].End.After(deadline) {
			inTime += kw * slots[i].Hours
		} else {
			late += kw * slots[i].Hours
		}
	}
	planned := inTime + late
	if planned <= 0 {
		return nil, need
	}
	var msg string
	if hasDeadline {
		at := deadline.Format("Mon 15:04")
		msg = fmt.Sprintf("Car charging planned: %.1f kWh in one session before %s (%.0f %% → %.0f %%).",
			inTime, at, soc, math.Min(100, soc+pct(inTime)))
		if late > 0.05 {
			msg += fmt.Sprintf(" Only %.0f %% fits before %s; %.1f kWh more is charged after it.",
				math.Min(100, soc+pct(inTime)), at, late)
		}
	} else {
		msg = fmt.Sprintf("Car charging planned: %.1f kWh in one session (%.0f %% → %.0f %%).",
			planned, soc, math.Min(100, soc+pct(planned)))
	}
	if need > 0.05 {
		msg += fmt.Sprintf(" The plan's horizon only fits %.1f of the %.1f kWh needed; the next plan charges the rest.", planned, total)
	}
	return []string{msg}, need
}

// fullyCharged reports whether the battery has been full since today's full
// charge started: the measured level now, or a stored half hour. A replan after
// that must not fill it again.
func (s *Service) fullyCharged(st Settings, now time.Time, socPct float64, socKnown bool) (bool, error) {
	if !st.FullCharge {
		return false, nil
	}
	if socKnown && socPct >= fullSOC {
		return true, nil
	}
	pts, err := s.store.SOC(st.fullChargeStart(now), now)
	if err != nil {
		return false, err
	}
	for _, p := range pts {
		if p.Pct >= fullSOC {
			return true, nil
		}
	}
	return false, nil
}

// minHorizon is what a plan covers at least, when the prices reach that far.
const minHorizon = 48 * time.Hour

// planEnd is where a plan from start ends: the first midnight at least
// minHorizon on. The optimizer empties the battery towards the end of the plan,
// so an end in the evening would leave nothing for the rest of its expensive
// hours.
func planEnd(start time.Time) time.Time {
	t := start.Add(minHorizon)
	y, m, d := t.Date()
	if midnight := time.Date(y, m, d, 0, 0, 0, 0, t.Location()); midnight.Equal(t) {
		return t
	}
	return time.Date(y, m, d+1, 0, 0, 0, 0, t.Location())
}

// Plan builds the suggestion from the current battery level and renders it for
// now. It is the what-if path (`plan -soc 55`): nothing is stored.
// socPct is the current battery level; when socKnown is false a fallback of
// 50 % is used and a warning is shown.
func (s *Service) Plan(socPct float64, socKnown bool) (*Plan, error) {
	doc, err := s.Build(socPct, socKnown)
	if err != nil {
		return nil, err
	}
	return s.Render(doc)
}

// Build computes the plan and returns it as a Doc: the inputs (settings, the
// half hour prices, PV forecast and expected load) plus the optimiser's
// decision per slot. The decisions are what make the plan storable — a later
// process can render them without planning again from a newer battery level,
// which is the whole point of planning only at each plan run. cars is the car
// charging input: each plugged-in car that waits to charge is charged in the
// plan's cheapest hours, one car at a time.
func (s *Service) Build(socPct float64, socKnown bool, cars ...CarInput) (Doc, error) {
	st, err := s.store.Settings()
	if err != nil {
		return Doc{}, err
	}
	loc := s.cfg.Location
	now := time.Now().In(loc)
	start := now.Truncate(30 * time.Minute)
	// The published prices, then Carnot's forecast as far as it reaches. The
	// slot loop stops at the last priced half hour.
	end := planEnd(start)

	p := &Plan{Settings: st, SOC: socPct, SOCKnown: socKnown}
	if !socKnown {
		p.SOC = 50
		p.Warnings = append(p.Warnings, "Couldn't read the battery level from the inverter; assuming 50 %.")
	}

	if s.cfg.Prices == nil {
		return Doc{}, fmt.Errorf("no price source configured")
	}
	ps, err := s.cfg.Prices(start, end)
	if err != nil {
		return Doc{}, fmt.Errorf("prices: %w", err)
	}
	// Average the 15 min prices into 30 min slots.
	type agg struct {
		buy, sell, spot float64
		n               int
		forecast        bool
	}
	byslot := map[int64]*agg{}
	for _, pr := range ps {
		k := pr.Start.Truncate(30 * time.Minute).Unix()
		a := byslot[k]
		if a == nil {
			a = &agg{}
			byslot[k] = a
		}
		a.buy += pr.Total
		a.sell += pr.Spot - pr.FeedIn
		a.spot += pr.Spot
		a.n++
		a.forecast = a.forecast || pr.Forecast
	}

	pv := map[int64]float64{}
	if s.cfg.PV != nil {
		periods, err := s.cfg.PV(start, end.Add(30*time.Minute))
		if err != nil {
			return Doc{}, fmt.Errorf("forecast: %w", err)
		}
		for _, f := range periods {
			pv[f.PeriodEnd.Unix()] = st.PVFrom(f)
		}
	}
	p.NoPV = len(pv) == 0
	if p.NoPV {
		p.Warnings = append(p.Warnings, "No PV forecast available; planning with zero solar.")
	}

	prof, have, err := s.loadProfile(st, now)
	if err != nil {
		return Doc{}, fmt.Errorf("load history: %w", err)
	}
	for _, h := range have {
		if h {
			p.LoadDaysFound++
		}
	}
	if p.LoadDaysFound < 48 {
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"Consumption history covers %d of 48 half-hours; the rest use %.1f kW.", p.LoadDaysFound, st.DefaultLoadKW))
	}
	var slots []Slot
	for t := start; t.Before(end); t = t.Add(30 * time.Minute) {
		a := byslot[t.Unix()]
		if a == nil {
			break // prices end here (tomorrow's are published ~13:00)
		}
		from := t
		if t.Before(now) {
			from = now
		}
		lt := t.In(loc)
		slots = append(slots, Slot{
			Start: from, End: t.Add(30 * time.Minute),
			Hours:    t.Add(30 * time.Minute).Sub(from).Hours(),
			Buy:      a.buy / float64(a.n),
			Sell:     a.sell/float64(a.n) - st.SellFee,
			PV:       pv[t.Add(30*time.Minute).Unix()],
			Load:     prof[lt.Hour()*2+lt.Minute()/30],
			Forecast: a.forecast,
		})
	}
	if len(slots) == 0 {
		p.Warnings = append(p.Warnings, "No prices for the coming hours yet.")
		return Doc{CreatedAt: now, SOC: p.SOC, SOCKnown: socKnown, Settings: st,
			Warnings: p.Warnings, NoPV: p.NoPV}, nil
	}
	p.Start, p.End = slots[0].Start, slots[len(slots)-1].End
	p.Hours = p.End.Sub(p.Start).Hours()
	// Tomorrow's prices are published around 13:00; before that the plan can
	// only cover today, which is worth saying.
	if y, m, d := start.Date(); p.End.Before(time.Date(y, m, d, 0, 0, 0, 0, loc).Add(24 * time.Hour)) {
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"The plan covers the published prices only; it ends %s (tomorrow's are published around 13:00).",
			p.End.Format("Mon 15:04")))
	}

	for _, sl := range slots {
		if sl.Forecast {
			p.ForecastFrom = sl.Start
			break
		}
	}

	// A plugged-in car charges in the cheapest unbroken session that covers
	// its needed energy (see planCars). A slot's car price counts its
	// forecast PV surplus at the export price, so sunny hours compete with
	// cheap night hours. What the battery does in a car slot is
	// Settings.CarBattery's call: held, or planned like any other slot.
	// Cars get the first minHorizon only: the longer plan is for the
	// battery, and mustn't put a car off for a cheap hour days away.
	carSlots := 0
	for carSlots < len(slots) && !slots[carSlots].End.After(start.Add(minHorizon)) {
		carSlots++
	}
	p.Warnings = append(p.Warnings, planCars(st, slots[:carSlots], cars, now)...)
	var planned []DocCar
	carSOC, carPlanned := 0.0, false
	for _, car := range cars {
		if !slices.ContainsFunc(slots, func(sl Slot) bool { return sl.CarKW > 0 && sl.CarID == car.ID }) {
			continue
		}
		if car.ID == 0 {
			carSOC, carPlanned = car.SOC, true
			continue
		}
		planned = append(planned, DocCar{ID: car.ID, Name: car.Name, CapacityKWh: car.CapacityKWh,
			SOC: car.SOC, SOCKnown: car.SOCKnown && !car.Assumed})
	}

	charged, err := s.fullyCharged(st, now, p.SOC, socKnown)
	if err != nil {
		return Doc{}, fmt.Errorf("soc history: %w", err)
	}
	d, err := optimize(context.Background(), s.cfg.Optimizer, st, slots, p.SOC, charged)
	if err != nil {
		return Doc{}, err
	}
	// The plan's highest rate and stop, for the summaries; every slot has
	// its own.
	bfRate, bfStop := math.Min(st.MaxChargeRate, 100), st.MaxStopCharge
	var rate, stop float64
	for i, m := range d.Modes {
		if m == BatteryFirst && d.Stops[i] >= 0 {
			rate, stop = math.Max(rate, d.Rates[i]), math.Max(stop, d.Stops[i])
		}
	}
	return Doc{
		CreatedAt: now, SOC: p.SOC, SOCKnown: socKnown,
		Start: p.Start, End: p.End, Hours: p.Hours,
		Settings: st, Slots: slots, Modes: d.Modes, Rates: d.Rates, Stops: d.Stops,
		ChargeRate: rate, StopCharge: stop, BFRate: bfRate, BFStop: bfStop,
		ForecastFrom: p.ForecastFrom, LoadDaysFound: p.LoadDaysFound, NoPV: p.NoPV,
		Warnings: p.Warnings,
		CarSOC:   carSOC, CarSOCKnown: carPlanned, Cars: planned,
	}, nil
}

// Render turns a stored Doc into the view model for the hours ahead: the
// stored decisions with the active manual or AI override laid over them.
//
// Slots that have already run are dropped, so the plan reads from now, and
// Plan.SOC is the level the plan expected now — the drift check compares that
// with the measured level. The override is not part of the doc, so an AI plan
// that reaches its last period stops applying without the plan being rebuilt.
func (s *Service) Render(doc Doc) (*Plan, error) {
	ov, err := s.store.Override()
	if err != nil {
		return nil, err
	}
	return s.RenderWith(doc, ov, time.Now().In(s.cfg.Location))
}

// HoldStop marks a Battery first slot that must not charge from the grid in a
// stop-charge list given to the battery model.
const HoldStop = -1.0

// RenderWith is Render with the override (nil = none) and the time given.
func (s *Service) RenderWith(doc Doc, ov *Override, now time.Time) (*Plan, error) {
	return s.renderWith(doc, ov, now, -1)
}

// RenderMeasured is RenderWith for display: the stored modes stay as planned
// but the remaining slots are re-simulated from the measured battery level
// (percent), so the SOC line, grid import and costs start at the real battery.
// The stored doc is untouched. A negative measured level means unknown and
// behaves like RenderWith.
func (s *Service) RenderMeasured(doc Doc, ov *Override, now time.Time, measured float64) (*Plan, error) {
	return s.renderWith(doc, ov, now, measured)
}

func (s *Service) renderWith(doc Doc, ov *Override, now time.Time, measured float64) (*Plan, error) {
	st := doc.Settings
	p := &Plan{Settings: st, SOC: doc.SOC, SOCKnown: doc.SOCKnown,
		NoPV: doc.NoPV, LoadDaysFound: doc.LoadDaysFound, ForecastFrom: doc.ForecastFrom,
		Warnings:  append([]string(nil), doc.Warnings...),
		CreatedAt: doc.CreatedAt}
	if len(doc.Slots) == 0 {
		return p, nil
	}
	if len(doc.Modes) != len(doc.Slots) || len(doc.Rates) != len(doc.Slots) || len(doc.Stops) != len(doc.Slots) {
		return nil, errors.New("the stored plan is inconsistent: its decisions don't match its slots")
	}
	if st.BatteryKWh <= 0 {
		return nil, errors.New("the stored plan has no battery capacity")
	}

	modes := append([]Mode(nil), doc.Modes...)
	rates := append([]float64(nil), doc.Rates...)
	stops := append([]float64(nil), doc.Stops...)
	sources := make([]string, len(modes))
	for i := range sources {
		sources[i] = "auto"
	}
	chargeRate, stopCharge := doc.ChargeRate, doc.StopCharge
	bfRate, bfStop := doc.BFRate, doc.BFStop
	var active *Override
	if ov != nil && ov.Active(now) {
		modes, rates, stops, sources = overrideModes(st, doc.Slots, ov, modes, rates, stops, sources)
		active = ov
		if ov.Kind == "ai" {
			for _, b := range ov.Blocks {
				if b.Mode == "battery_first" {
					chargeRate, stopCharge = b.ChargeRate, b.StopCharge
					bfRate, bfStop = b.ChargeRate, b.StopCharge
					break
				}
			}
		} else if ov.Mode == "charge" {
			chargeRate, stopCharge = math.Min(st.MaxChargeRate, 100), st.MaxStopCharge
			bfRate, bfStop = chargeRate, stopCharge
		}
	}

	// The plan's own trajectory, from the SOC it was made with. It gives both
	// the level the plan expected now and where the remaining slots start.
	traj, _ := simulateModes(st, doc.Slots, doc.SOC, modes, rates, stops)
	if measured >= 0 {
		// A Battery first slot that doesn't charge in the stored trajectory is
		// a hold: keep it a hold from the measured level too, instead of
		// letting its stop charge pull grid energy in.
		for i, m := range modes {
			if m == BatteryFirst && !doc.Slots[i].FullCharge && !(batteryImport(traj[i], doc.Slots[i]) > 0.01 && traj[i].Charge > 0.01) {
				stops[i] = HoldStop
			}
		}
	}
	level := func(i int) float64 { // battery level at the start of slot i
		if i <= 0 {
			return doc.SOC
		}
		return traj[i-1].E1 / st.BatteryKWh * 100
	}
	first := len(doc.Slots) - 1
	socNow := level(first)
	for i, sl := range doc.Slots {
		if !now.Before(sl.End) {
			continue
		}
		first = i
		frac := 0.0
		if span := sl.End.Sub(sl.Start); span > 0 && now.After(sl.Start) {
			frac = now.Sub(sl.Start).Seconds() / span.Seconds()
		}
		socNow = level(i) + (level(i+1)-level(i))*frac
		break
	}
	if measured >= 0 {
		socNow = measured
		// A measured level is a known one, whatever the stored plan was made with.
		p.SOCKnown = true
	}

	carBefore, carAfter := carLevels(doc)
	// How far into the first slot now is: its car has come that far.
	into := 0.0
	if sl := doc.Slots[first]; now.After(sl.Start) && now.Before(sl.End) {
		into = now.Sub(sl.Start).Seconds() / sl.End.Sub(sl.Start).Seconds()
	}

	slots := append([]Slot(nil), doc.Slots[first:]...)
	if now.After(slots[0].Start) {
		slots[0].Start = now
		slots[0].Hours = slots[0].End.Sub(now).Hours()
	}
	modes, rates, stops, sources = modes[first:], rates[first:], stops[first:], sources[first:]
	steps, cost := simulateModes(st, slots, socNow, modes, rates, stops)
	loadFirst := make([]Mode, len(slots))
	for i := range loadFirst {
		loadFirst[i] = LoadFirst
	}
	lfSteps, lfCost := simulateModes(st, slots, socNow, loadFirst, nil, nil)

	p.SOC, p.Start, p.End = socNow, slots[0].Start, slots[len(slots)-1].End
	p.Hours = p.End.Sub(p.Start).Hours()
	p.ChargeRate, p.StopCharge, p.BFRate, p.BFStop = chargeRate, stopCharge, bfRate, bfStop
	p.Cost = cost
	// Both sides are valued with the energy left in the battery at the end of
	// the horizon, as the optimiser values it: the plan ends with a different
	// amount stored than Load first would, and ignoring that would make a plan
	// that fills the battery for tomorrow look worse than one that drains it.
	endE, lfE := 0.0, 0.0
	if len(steps) > 0 {
		endE = steps[len(steps)-1].E1
	}
	if len(lfSteps) > 0 {
		lfE = lfSteps[len(lfSteps)-1].E1
	}
	p.Baseline = lfCost + terminalValue(st, slots, lfE)
	p.Saving = p.Baseline - (cost + terminalValue(st, slots, endE))
	if active != nil {
		// With an override the slots no longer follow the plan's own cost, so
		// only the slots' cost is comparable.
		p.Saving = p.Baseline - p.Cost
	}
	p.Override, p.OverrideActive = active, active != nil

	soc := p.SOC
	for i, sl := range slots {
		stp := steps[i]
		v := SlotView{Slot: sl, Mode: modes[i], Step: stp, SOC0: soc, SOC1: stp.E1 / st.BatteryKWh * 100,
			Source: sources[i], Current: !now.Before(sl.Start) && now.Before(sl.End)}
		if v.Mode == BatteryFirst {
			v.Rate, v.Stop = rates[i], stops[i]
		}
		soc = v.SOC1
		v.Charging = v.Mode == BatteryFirst && batteryImport(stp, sl) > 0.01 && stp.Charge > 0.01
		v.ModeClass = modeClass(v.Mode, v.Charging)
		v.BatteryClass = v.ModeClass
		if sl.CarKW > 0 {
			// The car charges here (control follows CarKW whatever the
			// mode): its own band, whatever the battery does.
			v.ModeClass = CarClass
			// The charging speed can't be controlled: the car always charges
			// at full speed. A CarKW below it is a half hour the car only
			// needs part of, averaged over the whole of it.
			v.CarRate = 100
			car := doc.car(sl.CarID)
			v.CarName, v.CarSOCKnown = car.Name, car.SOCKnown
			v.CarSOC0, v.CarSOC1 = carBefore[first+i], carAfter[first+i]
			if i == 0 {
				v.CarSOC0 += (v.CarSOC1 - v.CarSOC0) * into
			}
		}
		p.Slots = append(p.Slots, v)
		p.ImportKWh += stp.Import
		p.ExportKWh += stp.Export
		if v.Mode == BatteryFirst {
			p.GridChargeKWh += math.Max(0, math.Min(batteryImport(stp, sl), stp.Charge))
		}
	}

	p.Blocks, p.TableBlocks, p.CarBlocks = buildBlocks(p.Slots)

	s.chart(p)
	return p, nil
}

// overrideModes lays a manual or accepted AI override over the plan. A manual
// override only changes its window; an AI plan is complete, so uncovered slots
// are Load first.
func overrideModes(st Settings, slots []Slot, ov *Override, modes []Mode, rates, stops []float64, sources []string) ([]Mode, []float64, []float64, []string) {
	if ov.Kind == "ai" {
		// An accepted AI plan is a complete plan: periods it doesn't cover are
		// Load first, not the optimiser's plan. This is what the review prompt
		// asks for ("prefer load_first when unsure") and keeps the accepted
		// plan stable instead of mixing in automatic charging.
		for i := range modes {
			modes[i], sources[i] = LoadFirst, "ai"
		}
		for i, sl := range slots {
			for _, b := range ov.Blocks {
				if sl.Start.Before(b.Start) || !sl.Start.Before(b.End) {
					continue
				}
				m, ok := ModeByName(b.Mode)
				if !ok {
					continue
				}
				modes[i], sources[i] = m, "ai"
				if m == BatteryFirst {
					rates[i], stops[i] = b.ChargeRate, b.StopCharge
					if rates[i] <= 0 {
						rates[i] = st.MaxChargeRate
					}
					rates[i] = st.capSlot(rates[i], sl)
					if stops[i] <= 0 {
						stops[i] = st.MaxStopCharge
						if stops[i] <= 0 {
							stops[i] = 90
						}
					}
					if stops[i] > st.MaxStopCharge && st.MaxStopCharge > 0 {
						stops[i] = st.MaxStopCharge
					}
				}
				break
			}
		}
		return modes, rates, stops, sources
	}

	mode, ok := ov.ManualMode()
	if !ok {
		return modes, rates, stops, sources
	}
	for i, sl := range slots {
		if !ov.Until.IsZero() && !sl.Start.Before(ov.Until) {
			break
		}
		modes[i], sources[i] = mode, "manual"
		switch ov.Mode {
		case "charge":
			rates[i], stops[i] = st.capSlot(math.Min(st.MaxChargeRate, 100), sl), st.MaxStopCharge
			if stops[i] <= 0 {
				stops[i] = 90
			}
		case "hold":
			// Battery first with a stop below the battery level: no grid
			// charging and no discharge.
			rates[i], stops[i] = math.Min(st.MaxChargeRate, 100), 0
		}
	}
	return modes, rates, stops, sources
}

// batteryImport is the slot's grid import without the car's share, which the
// charger takes beside the inverter.
func batteryImport(st Step, sl Slot) float64 {
	return st.Import - sl.CarKW*sl.Hours
}

// ModeBlocks is the plan as a single sequence of modes (MQTT, the AI review):
// with the battery held for the car the car session is the mode, otherwise
// what the battery does.
func (p *Plan) ModeBlocks() []Block {
	if p.Settings.HoldsForCar() {
		return p.Blocks
	}
	return p.TableBlocks
}

// capSlot limits a charge rate to what the fuse carries in the slot. A held
// slot doesn't charge; its rate only counts the house.
func (st Settings) capSlot(rate float64, sl Slot) float64 {
	car := 0.0
	if sl.CarKW > 0 && !sl.Hold {
		car = st.SlotCarDrawKW(sl)
	}
	return math.Min(rate, st.ChargeRateCap(sl.Load, car))
}

// CarClass is the chart class of a period the car charges in, planned or
// recorded; CarLabel is its row label.
const (
	CarClass = "car"
	CarLabel = "Car charging"
)

func modeClass(m Mode, charging bool) string {
	switch {
	case m == GridFirst:
		return "gridfirst"
	case m == BatteryFirst && charging:
		return "batfirst"
	case m == BatteryFirst:
		return "hold"
	}
	return "loadfirst"
}

// ClassifyMode is the class and row label for a mode; charging separates
// Battery first charging from the grid from Battery first holding.
func ClassifyMode(m Mode, charging bool) (class, label string) {
	label = m.String()
	if m == BatteryFirst {
		label += map[bool]string{true: " · charge from grid", false: " · hold battery"}[charging]
	}
	return modeClass(m, charging), label
}

// blockLabel is the row label: Battery first is split into grid charging and
// holding, because the two behave differently and must not read the same.
func blockLabel(v SlotView) string {
	if v.ModeClass == CarClass {
		return CarLabel
	}
	label := v.Mode.String()
	if v.Mode == BatteryFirst {
		label += map[bool]string{true: " · charge from grid", false: " · hold battery"}[v.Charging]
	}
	return label
}

// blockRate is the grid charge rate that applies in the slot: 0 while holding.
func blockRate(v SlotView) float64 {
	if v.Mode == BatteryFirst && v.Charging {
		return v.Rate
	}
	return 0
}

// buildBlocks merges consecutive slots with the same label into blocks and
// rows. blocks shows a car session in place of what the battery does; table is
// the battery plan, which also starts a new row when the rate changes, so a
// Battery first period shows the rate that applies while it charges; car is
// the car's sessions.
func buildBlocks(slots []SlotView) (blocks, table, car []Block) {
	charging, last := false, 0 // the car charging in the previous slot
	for _, v := range slots {
		grid := v.Step.Import - v.Step.Export
		label := blockLabel(v)
		if n := len(blocks); n > 0 && blocks[n-1].Label == label && (label != CarLabel || blocks[n-1].CarID == v.CarID) {
			b := &blocks[n-1]
			b.End, b.SOC1, b.CarSOC1 = v.End, v.SOC1, v.CarSOC1
			b.GridKWh += grid
		} else {
			blocks = append(blocks, Block{Start: v.Start, End: v.End, Mode: v.Mode, Label: label,
				Class: v.ModeClass, GridKWh: grid, SOC0: v.SOC0, SOC1: v.SOC1,
				Rate: v.Rate, Charging: v.Charging,
				CarID: v.CarID, CarName: v.CarName, CarRate: v.CarRate, CarSOC0: v.CarSOC0, CarSOC1: v.CarSOC1, CarSOCKnown: v.CarSOCKnown})
		}

		class, label := ClassifyMode(v.Mode, v.Charging)
		rate := blockRate(v)
		grid -= v.CarKW * v.Hours // the car plan's energy
		if n := len(table); n > 0 && table[n-1].Label == label && table[n-1].Rate == rate {
			b := &table[n-1]
			b.End, b.SOC1 = v.End, v.SOC1
			b.GridKWh += grid
		} else {
			table = append(table, Block{Start: v.Start, End: v.End, Mode: v.Mode, Label: label,
				Class: class, GridKWh: grid, SOC0: v.SOC0, SOC1: v.SOC1, Rate: rate, Charging: v.Charging})
		}

		if v.CarKW > 0 {
			kwh := v.CarKW * v.Hours
			if charging && last == v.CarID {
				b := &car[len(car)-1]
				b.End, b.CarSOC1 = v.End, v.CarSOC1
				b.GridKWh += kwh
			} else {
				car = append(car, Block{Start: v.Start, End: v.End, Label: CarLabel, Class: CarClass, GridKWh: kwh,
					CarID: v.CarID, CarName: v.CarName,
					CarRate: v.CarRate, CarSOC0: v.CarSOC0, CarSOC1: v.CarSOC1, CarSOCKnown: v.CarSOCKnown})
			}
		}
		charging, last = v.CarKW > 0, v.CarID
	}
	return blocks, table, car
}

func (s *Service) chart(p *Plan) {
	p.MaxPrice = 0.5
	for _, v := range p.Slots {
		p.MaxPrice = math.Max(p.MaxPrice, v.Buy)
	}
}
