package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/charger"
	"solar-planner/internal/planner"
)

// Car charging reaction. A charger bridge reports the chargers to the web
// server; while one is charging, every inverter write
// (plan, manual/AI override) goes through carAdjust: depending on
// planner.Settings.CarBattery the battery is held (Battery first with a stop
// charge below the battery level — no grid charging, no discharge) or left to
// its own decision with the grid charge rate capped for the car. The app runs
// the
// charger's sessions itself, so a charge cannot start unseen and no
// pre-emptive mode change is needed. The overcurrent guard still has
// priority. Charging start is acted on at the first poll; it is only
// treated as stopped after carStopPolls polls in a row, so a short pause
// in the session doesn't flap the inverter.

// carPollConnected is the poll interval while a car is plugged in, so the
// flow chart follows a pause or start made in the car or the Zaptec app
// sooner; an empty charger keeps the slower carPollInterval.
const carPollConnected = 15 * time.Second

const (
	carPollInterval = 30 * time.Second
	carStopPolls    = 2
	carCmdRetry     = 5 * time.Minute  // wait before retrying a rejected command
	carErrorRelease = 10 * time.Minute // give up on the car state after this long without data
	carReplanRetry  = 30 * time.Minute // a car replan that changed nothing is not repeated sooner
)

// carPollTimeout bounds one charger read or command. A variable so a test can
// shorten it.
var carPollTimeout = 20 * time.Second

// CarState is the car loop's state, guarded by carMu.
type carState struct {
	Active     bool
	Since      time.Time
	Applied    bool
	AppliedFor time.Time // the half hour the mode was last written for
	IdlePolls  int
	// idleReading is the charger reading IdlePolls counted last.
	idleReading time.Time
	Chargers    []charger.Charger // replaced, never changed in place
	LastAt      time.Time         // last successful poll
	Err         string
	ErrSince    time.Time

	// Charger connection log state (see carPoll).
	connDown    bool
	connFails   int
	connSince   time.Time
	connLastLog time.Time
	connected   bool                       // a charger was connected at the last poll (the connect/disconnect log lines)
	seen        map[string]charger.Charger // chargers of the last successful poll
	seenOK      bool

	applyStreak failStreak // car apply retries

	// The default car's state, loaded from its row (carRefresh). SOC is nil
	// while unknown or stale.
	SOC   *float64
	SOCAt time.Time // when the car measured SOC
	// MaxSOC is the charge limit set in the car's app (0 = unknown); car
	// charging charges to it, but at least to planner.CarMinTargetSOC.
	MaxSOC  float64
	carSeen bool // the car's bridge has reported at least once

	// Charger control state (see carChargeControl). session is the charger
	// running the app's own charge (a plan slot or the start button; "" for
	// none), so its mode is a battery hold. manual marks a session the start
	// button requested: it continues past its plan slot until it is stopped,
	// the car is unplugged or stops by itself. stopped is the stop
	// button's word: the plan does not resume the car before its current
	// charging window is over (or the car is unplugged).
	session string
	manual  bool
	stopped bool
	// With several cars (carmulti.go): whether the session has been seen
	// drawing, the chargers the user stopped for their turn, and those whose
	// car is done until unplugged (a car that never reports its level).
	sessionCharged bool
	sessionAt      time.Time // when the app started the session
	held, done     map[string]bool
	// idle is until when a charger whose car didn't draw is passed over.
	idle map[string]time.Time
	// assigned is the last list of cars with a charger that could be read.
	assigned []Car
	planKW   float64 // the current plan half hour's car charging power

	// The last replan the car's plug/SOC state asked for (carReplan).
	replanKey string
	replanAt  time.Time
	// cmdWait backs off repeated charger commands that cannot change
	// anything (HTTP 528), per charger, command and charger state.
	cmdWait map[string]time.Time

	lastSet *planner.Settings // the settings as last read by the car loop

	surplus surplusState // charging mode "surplus" (surplus.go)

	loop bool // the poll loop runs in this process (web server)
}

// The cron container runs the plan job in another process, so the car state
// is also kept in the database (car_state). It is trusted only while the web
// server keeps it fresh; if the web server stops, the plan runs normally
// again.
const carStateMaxAge = 3 * carPollInterval

// saveCarState stores the charging state (the car_state table's swap column
// predates the built-in hold and is written false).
func (a *App) saveCarState(active bool, since, now time.Time) {
	if a.DB == nil {
		return
	}
	if _, err := a.DB.Exec(`INSERT INTO car_state (id, active, swap, since, updated) VALUES (1, $1, 0, $2, $3)
		ON CONFLICT (id) DO UPDATE SET active = EXCLUDED.active, swap = EXCLUDED.swap, since = EXCLUDED.since, updated = EXCLUDED.updated`,
		intFlag(active), since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339)); err != nil {
		log.Printf("car state: %v", err)
	}
}

// storedCarActive reads the web server's car state (other processes).
func (a *App) storedCarActive(now time.Time) bool {
	active, _ := a.storedCar(now)
	return active
}

// storedCar is the stored charging state and since when; not charging without
// a fresh row.
func (a *App) storedCar(now time.Time) (bool, time.Time) {
	if a.DB == nil {
		return false, time.Time{}
	}
	var active bool
	var since, updated string
	if err := a.DB.QueryRow(`SELECT active, since, updated FROM car_state WHERE id = 1`).Scan(&active, &since, &updated); err != nil {
		return false, time.Time{} // no row yet: no car state
	}
	t, err := time.Parse(time.RFC3339, updated)
	if err != nil || !active || now.Sub(t) >= carStateMaxAge {
		return false, time.Time{}
	}
	from, _ := time.Parse(time.RFC3339, since)
	return true, from
}

// carInputLocked is the plan's car input from the car loop's memory, and the
// car's charge limit (0 = unknown). The caller holds carMu.
//
// Plugged in counts a car that is charging right now too: a replan during the
// app's own charge must keep planning the rest of it, or the new plan would
// drop the car and the control would stop the charge.
func (a *App) carInputLocked() (planner.CarInput, float64) {
	plugged := false
	for _, ch := range a.Car.Chargers {
		if ch.Connected() {
			plugged = true
			break
		}
	}
	ci := planner.CarInput{Plugged: plugged, TargetSOC: planner.CarTargetSOC(a.Car.MaxSOC)}
	if plugged && a.Car.SOC != nil {
		ci.SOC, ci.SOCKnown = *a.Car.SOC, true
	}
	return ci, a.Car.MaxSOC
}

// carHeartbeat stores the car loop's plan input, as long as the loop itself
// still plans from the chargers it read last (carErrorRelease): the row stays
// fresh through a Zaptec outage. Before this process's first successful Zaptec
// poll it doesn't know whether a car is plugged in and writes nothing, so the
// previous leader's row stands. The caller must not hold carMu.
func (a *App) carHeartbeat(now time.Time) {
	carMu.Lock()
	known := !a.Car.LastAt.IsZero() && now.Sub(a.Car.LastAt) < carErrorRelease
	input, maxSOC := a.carInputLocked()
	carMu.Unlock()
	if known {
		a.saveCarInput(input, maxSOC, now)
		a.saveChargerState(now)
	}
}

// saveCarInput stores the plan's car input for the processes without the car
// loop (car_input), so the plans the jobs build include the car. Only the
// process running the loop writes. An older snapshot never replaces a newer
// one. A plugged-in car whose SOC is unknown keeps the SOC (and charge limit)
// of a still fresh row that had it plugged in too: a new leader sees the plug
// before its first Mercedes read. The caller must not hold carMu.
func (a *App) saveCarInput(ci planner.CarInput, maxSOC float64, now time.Time) {
	carMu.Lock()
	loop := a.Car.loop
	carMu.Unlock()
	if !loop || a.DB == nil {
		return
	}
	soc := sql.NullFloat64{Float64: ci.SOC, Valid: ci.SOCKnown}
	if _, err := a.DB.Exec(`INSERT INTO car_input (id, plugged, soc, max_soc, updated) VALUES (1, $1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE SET plugged = EXCLUDED.plugged,
			soc = CASE WHEN EXCLUDED.soc IS NULL AND EXCLUDED.plugged = 1 AND car_input.plugged = 1 AND car_input.updated > $5
				THEN car_input.soc ELSE EXCLUDED.soc END,
			max_soc = CASE WHEN EXCLUDED.soc IS NULL AND EXCLUDED.plugged = 1 AND car_input.plugged = 1 AND car_input.updated > $5
				THEN car_input.max_soc ELSE EXCLUDED.max_soc END,
			updated = EXCLUDED.updated
		WHERE car_input.updated <= EXCLUDED.updated`,
		intFlag(ci.Plugged), soc, maxSOC, now.UnixMilli(), now.Add(-carStateMaxAge).UnixMilli()); err != nil {
		log.Printf("car input: %v", err)
	}
}

// storedCarInput reads the car loop's plan input (other processes). ok is
// false without a row, or with one older than carStateMaxAge.
func (a *App) storedCarInput(now time.Time) (ci planner.CarInput, maxSOC float64, ok bool) {
	if a.DB == nil {
		return planner.CarInput{}, 0, false
	}
	var plugged bool
	var soc sql.NullFloat64
	var updated int64
	err := a.DB.QueryRow(`SELECT plugged, soc, max_soc, updated FROM car_input WHERE id = 1`).Scan(&plugged, &soc, &maxSOC, &updated)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("car input: %v", err)
		}
		return planner.CarInput{}, 0, false
	}
	if now.Sub(time.UnixMilli(updated)) >= carStateMaxAge {
		return planner.CarInput{}, 0, false
	}
	return planner.CarInput{Plugged: plugged, SOC: soc.Float64, SOCKnown: soc.Valid, TargetSOC: planner.CarTargetSOC(maxSOC)}, maxSOC, true
}

var (
	carMu      sync.Mutex
	carCheckMu sync.Mutex // one carCheck at a time (loop or Settings save)
)

// CarCheckNow reads the chargers and reacts right away.
//
// It does nothing in a web server that doesn't run the car loop while
// another one does (a standby during a rollout, see RunLeader): the car
// reaction runs in one process only. A read-only environment runs no loop
// and checks here for the pages, when its bridge reports a change.
func (a *App) CarCheckNow() {
	carMu.Lock()
	loop := a.Car.loop
	carMu.Unlock()
	if !loop && !a.ReadOnly {
		return
	}
	now := time.Now().In(a.Location)
	a.carCheck(context.Background(), now)
}

// CarStatus is shown in Settings, on the Overview and in the sidebar.
type CarStatus struct {
	Configured bool
	Active     bool
	Since      time.Time
	Chargers   []charger.Charger
	LastAt     time.Time
	Err        string
	Disabled   bool // always false; the shipped iOS app reads it

	Mercedes MercedesStatus
	// Charger control (car charging in the plan): Started is a charge the
	// app started (a plan slot or the start button; the battery is held
	// while it runs), Manual one the start button asked for, Stopped the
	// stop button holding the plan off, PlanKW the
	// current half hour's planned car charging power and TargetSOC the
	// level planned charging charges to (0 = car charging off).
	Started   bool
	Manual    bool
	Stopped   bool // the stop button holds off the plan until its charging window ends
	PlanKW    float64
	TargetSOC float64
	// ReadyBy is the time of day ("HH:MM") planned car charging must be done
	// by; empty is no deadline.
	ReadyBy string
	// Cars lists the cars that have their own charger; empty with a single
	// car. The fields above then describe the car charging, else the default.
	Cars []CarView
	// Mode is the Overview card's charging mode: "now" authorizes charging
	// the moment the car is plugged in, whatever the plan says; "later"
	// leaves charging to the plan's cheapest hours.
	// "surplus" charges only from solar power that would be exported.
	Mode string
	// Surplus is what the surplus mode is doing; nil in the other modes.
	Surplus *SurplusStatus `json:",omitempty"`
}

func (a *App) creds() appconfig.Credentials {
	if a.Creds == nil {
		return a.Cred
	}
	c, err := a.Creds.Load(appconfig.Credentials{})
	if err != nil {
		return a.Cred
	}
	return c
}

func (a *App) CarStatus() CarStatus {
	now := time.Now().In(a.Location)
	// These read the DB: read them before taking carMu.
	configured := a.carConfigured()
	set := a.settings()
	a.carRefresh(now)
	carStatus := a.defaultCarStatus(now)
	assigned := a.assignedCars()
	cs := a.seenChargers(now).cs
	var described Car
	if len(assigned) > 0 {
		if c, ok := a.describedCar(assigned, cs); ok {
			described = c
			carStatus = a.carAsStatus(c, now)
			set.CarReadyBy, set.CarCapacityKWh = c.ReadyBy, c.CapacityKWh
		}
	}
	carMu.Lock()
	defer carMu.Unlock()
	s := a.Car
	maxSOC := s.MaxSOC
	if described.ID != 0 {
		maxSOC = described.MaxSOC
	}
	return CarStatus{Cars: carViews(assigned, cs, now), Configured: configured, Active: s.Active, Since: s.Since, Chargers: append([]charger.Charger(nil), s.Chargers...),
		LastAt: s.LastAt, Err: s.Err,
		Started: s.session != "", Manual: s.manual, Stopped: s.stopped, PlanKW: s.planKW, TargetSOC: carStatusTarget(set, maxSOC),
		ReadyBy:  set.CarReadyBy,
		Mode:     carStatusMode(set.CarMode),
		Surplus:  surplusStatus(set, s.surplus.status),
		Mercedes: carStatus}
}

func surplusStatus(set planner.Settings, st *SurplusStatus) *SurplusStatus {
	if set.CarMode != planner.CarModeSurplus {
		return nil
	}
	return st
}

// carStatusTarget is the level planned charging charges to for the UI: the
// car's own limit, at least planner.CarMinTargetSOC; 0 while car charging
// is off in the settings.
func carStatusTarget(set planner.Settings, maxSOC float64) float64 {
	if set.CarCapacityKWh <= 0 {
		return 0
	}
	return planner.CarTargetSOC(maxSOC)
}

// carStatusMode normalizes the saved charging mode for the UI: anything
// but "now" (the saved default included) is "later".
func carStatusMode(m string) string {
	if m == "now" || m == planner.CarModeSurplus {
		return m
	}
	return "later"
}

func (a *App) carActive() bool {
	carMu.Lock()
	loop, active := a.Car.loop, a.Car.Active
	carMu.Unlock()
	if loop {
		return active
	}
	return a.storedCarActive(time.Now())
}

var errNoCharger = errors.New("there is no charger: start a charger bridge (see the README)")

// carBatteryNote says in the log what the battery does while the car charges.
func carBatteryNote(set planner.Settings) string {
	if set.HoldsForCar() {
		return "battery held"
	}
	return "battery not held"
}

// carAdjust applies the car setting to a decision while the car charges.
// By default it holds the battery: Battery first with the stop charge below
// the current level, so the car draws from the grid on its own circuit while
// the battery neither charges from the grid nor discharges. With "do nothing"
// the decision stands and only carries the car's draw, which caps the charge
// rate. The app runs the charger's sessions itself, so a charge cannot start
// unseen. A charge the app started (a plan slot or the start button) counts
// like any other. The guard keeps priority; without a charge the decision is
// untouched.
func (a *App) carAdjust(d DesiredMode, set planner.Settings) DesiredMode {
	if d.Source == "guard" || !a.carActive() {
		return d
	}
	if !set.HoldsForCar() {
		d.CarKW = a.carDrawKW(set)
		return d
	}
	if d.Hold {
		return d
	}
	d.Mode, d.Hold = planner.BatteryFirst, true
	d.Source = d.Source + "+car"
	return d
}

// RunCar runs the car loop until ctx ends, in the web server that holds the
// leader lock (RunLeader): it takes the charger bridges, and reacts to what
// they report and to the plan's half hours. Afterwards this process reads the
// stored car state, like the other processes.
func (a *App) RunCar(ctx context.Context) {
	var changed <-chan struct{}
	if a.ChargerHub != nil {
		changed = a.ChargerHub.Changed()
		a.ChargerHub.Restart() // the bridges connect from now on
	}
	carMu.Lock()
	a.Car.loop = true
	a.Car.surplus = surplusState{adopt: true}
	carMu.Unlock()
	defer func() {
		carMu.Lock()
		a.Car.loop = false
		carMu.Unlock()
		if a.ChargerHub != nil {
			a.ChargerHub.DropAll() // they connect to the next leader
		}
	}()
	// What the previous leader saw stands until this one's bridge reports,
	// which takes a moment: a car that is charging stays held meanwhile.
	active, since := a.storedCar(time.Now())
	carMu.Lock()
	a.Car.Active, a.Car.Since, a.Car.Applied, a.Car.IdlePolls = active, since, false, 0
	carMu.Unlock()
	if !active {
		a.saveCarState(false, time.Time{}, time.Now())
	}
	a.restoreCar(active)
	for {
		now := time.Now().In(a.Location)
		a.carRefresh(now)
		a.carCheck(ctx, now)
		if ctx.Err() == nil { // a leader that lost the lock leaves the row to the next one
			a.carHeartbeat(time.Now())
		}
		wait := carPollInterval
		carMu.Lock()
		for _, ch := range a.Car.Chargers {
			if ch.Connected() {
				wait = carPollConnected
			}
		}
		carMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-time.After(wait):
		}
	}
}

func (a *App) carCheck(ctx context.Context, now time.Time) {
	if a.Planner == nil {
		return
	}
	carCheckMu.Lock()
	defer carCheckMu.Unlock()
	if !a.carConfigured() {
		return // no bridge has ever reported a charger
	}

	cs, ok := a.carPoll(ctx, now)
	if !ok {
		a.surplusUnread(ctx, now)
		carMu.Lock()
		stale := a.Car.Active && !a.Car.ErrSince.IsZero() && now.Sub(a.Car.ErrSince) > carErrorRelease
		if stale {
			a.Car.Active, a.Car.Applied, a.Car.IdlePolls = false, false, 0
		}
		errText, active, since := a.Car.Err, a.Car.Active, a.Car.Since
		carMu.Unlock()
		if active {
			a.saveCarState(true, since, now)
		}
		if stale {
			a.saveCarState(false, time.Time{}, now)
			why := ""
			if errText != "" {
				why = " (" + errText + ")"
			}
			a.LogEvent("car", "car", "release", "no data from the charger for 10 min; resuming normal control"+why, nil)
			a.carResume(now)
		}
		return
	}

	var charging, connected []string
	for _, ch := range cs {
		if ch.Charging() {
			charging = append(charging, chargerName(ch))
		}
		if ch.Connected() {
			connected = append(connected, chargerName(ch))
		}
	}
	// Charger control: with car charging in the plan, the app charges the
	// car in the planned (or manually started) slots, and pauses a charge
	// the car started on its own when the plan will charge it later. The
	// app's session ends when its charger is unplugged.
	// Without the settings the plan's charging is left as it is, but the
	// surplus mode goes on with the last ones read: a charge must not run on.
	// That mode keeps its own account of the session (surplus.go).
	set, setErr := a.carSettings()
	surplus := set.CarMode == planner.CarModeSurplus
	planned := setErr == nil && !surplus
	carMu.Lock()
	wasConnected := a.Car.connected
	a.Car.connected = len(connected) > 0
	if planned && a.Car.session != "" && !chargerConnected(cs, a.Car.session) {
		a.Car.session, a.Car.manual = "", false
	}
	if planned && len(connected) == 0 {
		a.Car.session, a.Car.manual, a.Car.stopped, a.Car.planKW = "", false, false, 0
	}
	carMu.Unlock()
	switch {
	case len(connected) > 0 && !wasConnected:
		a.LogEvent("car", "car", "connect", fmt.Sprintf("car connected (%s)", strings.Join(connected, ", ")), nil)
	case len(connected) == 0 && wasConnected:
		a.LogEvent("car", "car", "connect", "car disconnected", nil)
	}
	if planned {
		a.surplusLeft(ctx, cs, set, now)
	}
	if setErr != nil {
		log.Printf("car: settings: %v", setErr)
	}
	if surplus {
		a.surplusControl(ctx, cs, set, now)
	} else if setErr != nil {
		// decided again when they can be read
	} else if assigned := a.assignedCars(); len(assigned) > 0 && a.carControl(set) {
		kw, _ := a.carPlanView(now)
		carMu.Lock()
		a.Car.planKW = kw
		carMu.Unlock()
		a.carWindowsEnded(assigned, set, now) // before the replan gives them new ones
		a.carReplanSeveral(set, now)
		a.carControlSeveral(ctx, cs, assigned, set, now)
		a.saveChargerState(now)
	} else if a.carControl(set) {
		a.carReplan(now)
		a.carChargeControl(ctx, cs, set, now)
	} else {
		carMu.Lock()
		a.Car.planKW = 0
		carMu.Unlock()
	}

	reading := a.chargerReading()
	carMu.Lock()
	st := a.Car
	switch {
	case len(charging) > 0 && !st.Active:
		a.Car.Active, a.Car.Since, a.Car.IdlePolls, a.Car.Applied = true, now, 0, false
	case len(charging) > 0:
		a.Car.IdlePolls = 0
	case st.Active && (reading.IsZero() || !reading.Equal(st.idleReading)):
		a.Car.IdlePolls, a.Car.idleReading = a.Car.IdlePolls+1, reading
		if a.Car.IdlePolls >= carStopPolls {
			a.Car.Active, a.Car.Applied, a.Car.IdlePolls = false, false, 0
		}
	}
	if a.Car.Active != st.Active {
		a.Car.applyStreak.reset() // a new charging session starts a new streak
	}
	nowActive, applied, appliedFor, since := a.Car.Active, a.Car.Applied, a.Car.AppliedFor, a.Car.Since
	carMu.Unlock()
	if nowActive || st.Active {
		a.saveCarState(nowActive, since, now) // keeps the cron process's view fresh
	}

	half := now.Truncate(30 * time.Minute)
	switch {
	case nowActive && !st.Active:
		a.LogEvent("car", "car", "start", fmt.Sprintf("car started charging (%s); %s", strings.Join(charging, ", "), carBatteryNote(a.settings())), nil)
		a.carResume(now)
	case !nowActive && st.Active:
		a.LogEvent("car", "car", "stop", "car stopped charging; resuming normal control", nil)
		a.carResume(now)
	case nowActive && (!applied || !appliedFor.Equal(half)):
		// A failed write, or a new half hour (the slot window only covers
		// the current half hour).
		a.carResume(now)
	}
}

const chargerRemindEvery = 30 * time.Minute

// carPoll reads the chargers and records the result for the UI. It also logs
// the connection (lost / still down / restored) and charger state changes to
// the Activity log and stdout, once per change rather than once per poll.
func (a *App) carPoll(ctx context.Context, now time.Time) ([]charger.Charger, bool) {
	pollCtx, cancel := context.WithTimeout(ctx, carPollTimeout)
	defer cancel()
	cs, err := a.Chargers.Chargers(pollCtx)
	if errors.Is(err, charger.ErrStarting) {
		return nil, false // the bridge is still connecting: not a failure
	}

	type ev struct {
		action, detail string
		err            error
	}
	var evs []ev

	carMu.Lock()
	if err != nil {
		if a.Car.ErrSince.IsZero() {
			a.Car.ErrSince = now
		}
		if a.Car.Err == "" {
			log.Printf("charger: %v", err)
		}
		a.Car.Err = err.Error()
		a.Car.connFails++
		switch {
		case !a.Car.connDown:
			a.Car.connDown, a.Car.connSince, a.Car.connLastLog = true, now, now
			log.Printf("charger: connection lost: %v", err)
			evs = append(evs, ev{"connection", "Charger unreachable", err})
		case now.Sub(a.Car.connLastLog) >= chargerRemindEvery:
			a.Car.connLastLog = now
			d := fmt.Sprintf("Charger still unreachable after %d polls (since %s)",
				a.Car.connFails, a.Car.connSince.Format("15:04"))
			log.Printf("charger: %s", d)
			evs = append(evs, ev{"connection", d, err})
		}
		carMu.Unlock()
		for _, e := range evs {
			a.LogEvent("car", "charger", e.action, e.detail, e.err)
		}
		return nil, false
	}
	if a.Car.Err != "" {
		log.Printf("charger: ok again after %s (%d failed polls)", now.Sub(a.Car.connSince).Round(time.Second), a.Car.connFails)
	}
	if a.Car.connDown {
		evs = append(evs, ev{"connection", fmt.Sprintf("Charger connection restored after %s (%d failed polls)",
			now.Sub(a.Car.connSince).Round(time.Second), a.Car.connFails), nil})
	}
	a.Car.connDown, a.Car.connFails, a.Car.connSince, a.Car.connLastLog = false, 0, time.Time{}, time.Time{}

	// Charger state against the previous successful poll.
	cur := make(map[string]charger.Charger, len(cs))
	for _, ch := range cs {
		cur[ch.ID] = ch
	}
	if !a.Car.seenOK {
		parts := make([]string, 0, len(cs))
		for _, ch := range cs {
			parts = append(parts, chargerName(ch)+" ("+chargerState(ch)+")")
		}
		list := strings.Join(parts, ", ")
		if list == "" {
			list = "no chargers"
		}
		evs = append(evs, ev{"charger", "Charger connected: " + list, nil})
	} else {
		for _, ch := range cs {
			old, had := a.Car.seen[ch.ID]
			switch {
			case !had:
				evs = append(evs, ev{"charger", fmt.Sprintf("%s: appeared (%s)", chargerName(ch), chargerState(ch)), nil})
			default:
				var ch1 []string
				if old.OperatingMode != ch.OperatingMode {
					ch1 = append(ch1, fmt.Sprintf("%s -> %s", charger.ModeName(old.OperatingMode), charger.ModeName(ch.OperatingMode)))
				}
				if old.IsOnline != ch.IsOnline {
					if ch.IsOnline {
						ch1 = append(ch1, "came online")
					} else {
						ch1 = append(ch1, "went offline")
					}
				}
				if len(ch1) > 0 {
					evs = append(evs, ev{"charger", chargerName(ch) + ": " + strings.Join(ch1, ", "), nil})
				}
			}
		}
		for _, old := range a.Car.seen {
			if _, still := cur[old.ID]; !still {
				evs = append(evs, ev{"charger", chargerName(old) + ": disappeared", nil})
			}
		}
	}
	a.Car.seen, a.Car.seenOK = cur, true
	a.Car.Chargers, a.Car.LastAt, a.Car.Err, a.Car.ErrSince = cs, now, "", time.Time{}
	carMu.Unlock()
	a.carHeartbeat(now)

	for _, e := range evs {
		log.Printf("charger: %s", e.detail)
		a.LogEvent("car", "charger", e.action, e.detail, e.err)
	}
	return cs, true
}

// carControlEnabled reports whether the app controls the charger's sessions:
// car charging in the plan needs a charger to control, and either a car with
// its own charger and a battery capacity, or a default car with a capacity
// whose bridge has reported.
func (a *App) carControl(set planner.Settings) bool {
	if assigned := a.assignedCars(); len(assigned) > 0 {
		return len(plannable(assigned, time.Now())) > 0 && a.carConfigured()
	}
	carMu.Lock()
	seen := a.Car.carSeen
	carMu.Unlock()
	return seen && set.CarCapacityKWh > 0 && a.carConfigured()
}

func chargerConnected(cs []charger.Charger, id string) bool {
	for _, ch := range cs {
		if ch.ID == id {
			return ch.Connected()
		}
	}
	return false
}

// carPlanView reads the plan's car charging as of now: the power the
// current half hour calls for (0 when it doesn't), and whether any half
// hour from now on charges the car.
func (a *App) carPlanView(now time.Time) (kw float64, ahead bool) {
	if a.Planner == nil {
		return 0, false
	}
	p, err := a.CurrentPlan()
	if err != nil {
		return 0, false
	}
	for _, s := range p.Slots {
		if s.CarKW <= 0 || !s.End.After(now) {
			continue
		}
		ahead = true
		if s.Current {
			kw = s.CarKW
		}
	}
	return kw, ahead
}

// carReplan rebuilds the plan when it no longer fits the car: a car that
// was plugged in (or whose SOC became known) and needs charging while the
// plan has no car charging ahead, or a plan that still charges a car that
// is unplugged or full. The plan is otherwise only made at 14:00, so without
// this a car plugged in at 18:00 would wait until the next day.
// The plan charges the car in the cheapest hours between now and the ready-by
// time; prices not yet published come from Carnot's forecast, and the plan
// is made again when they are. A replan that could not change the outcome
// (no slot fits) is not repeated within carReplanRetry. A plugged-in car
// whose SOC is not known yet leaves the plan as it is: a web server that just
// started sees the plug before its first Mercedes read, and would otherwise
// drop the planned charging only to add it back. This also holds through a long
// Mercedes read failure, where the plan's existing car slots keep charging the
// car, bounded by the car's own charge limit (see carChargeControl).
func (a *App) carReplan(now time.Time) {
	set := a.settings()
	car := a.carPlanInput()
	if car.Plugged && !car.SOCKnown {
		return
	}
	need, ok := set.CarNeed(car)
	wantCar := ok && need > 0.05
	_, ahead := a.carPlanView(now)
	if wantCar == ahead {
		return
	}
	why := "the car needs charging and the plan has none"
	if !wantCar {
		why = "the plan charges a car that no longer needs it"
	}
	a.replanFor(fmt.Sprintf("want=%v ahead=%v", wantCar, ahead), why, now)
}

// replanFor plans again because of the cars. The same reason (key) is not
// acted on again within carReplanRetry: a plan that could not change anything
// would be made on every check.
func (a *App) replanFor(key, why string, now time.Time) {
	carMu.Lock()
	if key == a.Car.replanKey && now.Sub(a.Car.replanAt) < carReplanRetry {
		carMu.Unlock()
		return
	}
	a.Car.replanKey, a.Car.replanAt = key, now
	carMu.Unlock()
	_, msg, err := a.PlanJob()
	if err != nil {
		a.LogEvent("car", "car", "replan", "car replan failed ("+why+")", err)
		return
	}
	a.LogEvent("car", "car", "replan", fmt.Sprintf("replanned: %s — %s", why, msg), nil)
	a.carResume(now)
}

// carChargeControl runs the charger's sessions, once per poll:
//
//   - a paused car is resumed when the plan's current half hour charges it,
//     or the start button asked for a session;
//   - the app's own charge stops when its plan window is over or the stop
//     button was pressed (a manual one only by the button), never for its
//     state of charge: once running, it charges until the car stops by
//     itself at its own limit;
//   - a charge the car started on its own inside a plan window is adopted;
//     outside one it is paused only when the plan has car charging ahead to
//     charge it later, the car's SOC is known and below the target, and the
//     charger reports its pause flag (so the app can resume it). Anything
//     else is left alone: the app never pauses a charge it has no plan for.
//
// The charging mode (planner.CarMode) overrides the plan: "now" authorizes
// charging the moment the car is plugged in — a session like the start
// button's, never paused for the plan — while "later" is the plan-driven
// behaviour above.
//
// One car: the app runs at most one session. The battery is held while it
// runs (carAdjust).
func (a *App) carChargeControl(ctx context.Context, cs []charger.Charger, set planner.Settings, now time.Time) {
	kw, ahead := a.carPlanView(now)
	nowMode := set.CarMode == "now"
	carMu.Lock()
	a.Car.planKW = kw
	if kw <= 0 {
		a.Car.stopped = false // the stop button held its window; it is over
	}
	session, manual, stopped := a.Car.session, a.Car.manual, a.Car.stopped
	target := planner.CarTargetSOC(a.Car.MaxSOC)
	var soc *float64
	if a.Car.SOC != nil {
		v := *a.Car.SOC
		soc = &v
	}
	carMu.Unlock()
	want := (kw > 0 && !stopped) || nowMode
	done := soc != nil && target > 0 && *soc >= target
	setSession := func(id string, man bool) {
		carMu.Lock()
		a.Car.session, a.Car.manual = id, man
		carMu.Unlock()
		session, manual = id, man
	}

	for _, ch := range cs {
		if !ch.Connected() {
			continue
		}
		own := session != "" && session == ch.ID
		if session != "" && !own {
			continue // the app's session runs on another charger
		}
		switch {
		case ch.Charging() && own:
			// A running charge is never stopped for its state of charge: the
			// car stops by itself at its own limit, and the SOC reading can
			// lag behind or differ from the car's.
			why := ""
			switch {
			case manual || nowMode:
			case stopped:
				why = "the stop button was pressed"
			case !want:
				why = "its planned charging window is over"
			}
			if why == "" {
				continue
			}
			if a.chargerCommand(ctx, ch, charger.Pause, now) {
				setSession("", false)
				a.LogEvent("car", "charger", "stop", fmt.Sprintf("%s: charging paused — %s", chargerName(ch), why), nil)
				a.carResume(now)
			}
		case ch.Charging():
			// A charge the app did not start.
			switch {
			case want:
				// Inside its plan window: adopted as the app's own, so it
				// gets the hold mode like any planned charge.
				setSession(ch.ID, false)
			case !want && !stopped && ahead && soc != nil && !done && ch.Paused != nil:
				// Outside the plan, which charges the car later: pause it
				// so it charges in the cheapest hours instead of now.
				if a.chargerCommand(ctx, ch, charger.Pause, now) {
					a.LogEvent("car", "charger", "pause", fmt.Sprintf("%s: charging paused — the plan will charge it in the cheapest hours", chargerName(ch)), nil)
				}
			}
		default:
			// Connected but not charging: start the app's sessions. A car
			// plugged in waits for its charge request to be approved (the
			// usual case: the charger is not paused, so Resume is rejected);
			// a charge the app paused is resumed. A car that finished by
			// itself is neither and is left alone.
			start := (own && manual) || (want && !done) || nowMode
			if !start {
				continue
			}
			if !canStart(ch) {
				continue
			}
			if a.chargerCommand(ctx, ch, charger.Resume, now) {
				man := own && manual
				setSession(ch.ID, man)
				who := "the plan"
				if man {
					who = "the start button"
				}
				how := "charge request approved"
				if ch.Paused != nil && *ch.Paused {
					how = "charging resumed"
				}
				a.LogEvent("car", "charger", "start", fmt.Sprintf("%s: charging started, %s (%s)", chargerName(ch), how, who), nil)
			}
		}
	}
}

// canStart reports whether a connected, not charging charger takes a start: a
// paused one (a charge the app or the stop button paused), or one waiting on
// its charge request (a car just plugged in: not paused, or no pause flag on
// older firmware). A finished, not paused charger does not: the car stopped by
// itself.
func canStart(ch charger.Charger) bool {
	return ch.Paused != nil && *ch.Paused || ch.OperatingMode == charger.ModeRequesting
}

// chargerCommand sends one charger command. A rejected command (the charger
// is not in the state it needs) is not retried for a while.
func (a *App) chargerCommand(ctx context.Context, ch charger.Charger, action string, now time.Time) bool {
	ok, _ := a.tryCommand(ctx, ch, action, now)
	return ok
}

// tryCommand is chargerCommand that also says whether a command that failed may
// still take effect: it was sent, but not confirmed in time.
func (a *App) tryCommand(ctx context.Context, ch charger.Charger, action string, now time.Time) (ok, unsure bool) {
	if a.ReadOnly {
		return false, false
	}
	carMu.Lock()
	if a.Car.cmdWait == nil {
		a.Car.cmdWait = map[string]time.Time{}
	}
	// Per command and charger state: a pause rejected because the car was not
	// drawing yet must be sent as soon as it does.
	wait := fmt.Sprintf("%s %s %d", ch.ID, action, ch.OperatingMode)
	if until, ok := a.Car.cmdWait[wait]; ok && now.Before(until) {
		carMu.Unlock()
		return false, false
	}
	carMu.Unlock()
	cmdCtx, cancel := context.WithTimeout(ctx, carPollTimeout)
	defer cancel()
	err := a.Chargers.Command(cmdCtx, ch.ID, action)
	if errors.Is(err, charger.ErrNoOp) {
		// The charger's state changed underneath the decision; wait before
		// trying the same command again so a stuck decision cannot spam it.
		carMu.Lock()
		a.Car.cmdWait[wait] = now.Add(carCmdRetry)
		carMu.Unlock()
		log.Printf("charger: %s on %s: %v", action, chargerName(ch), err)
		return false, false
	}
	if err != nil {
		a.LogEvent("car", "charger", "command", fmt.Sprintf("%s: %s failed", chargerName(ch), action), err)
		return false, true
	}
	carMu.Lock()
	delete(a.Car.cmdWait, wait)
	carMu.Unlock()
	return true, false
}

// CarCharge handles the flow chart's start and stop buttons. action is
// "start" or "stop". A started session is the app's own: it runs with the
// battery held until it is stopped or the car reaches the target state of
// charge.
func (a *App) CarCharge(ctx context.Context, action string, chargerID ...string) error {
	if a.ReadOnly {
		return ErrReadOnly
	}
	if !a.carConfigured() {
		return errNoCharger
	}
	id := ""
	if len(chargerID) > 0 {
		id = chargerID[0]
	}
	// The buttons work without the settings too: with the last ones read.
	set, _ := a.carSettings()
	if set.CarMode == planner.CarModeSurplus {
		return a.carChargeSurplus(ctx, action, id)
	}
	if set.CarSurplusLeaving != "" { // the button's word replaces it
		a.surplusGone()
	}
	if assigned := a.assignedCars(); len(assigned) > 0 {
		return a.carChargeSeveral(ctx, action, id, assigned)
	}
	carMu.Lock()
	cs := append([]charger.Charger(nil), a.Car.Chargers...)
	carMu.Unlock()
	var target *charger.Charger
	switch action {
	case "start":
		for _, ch := range cs {
			if ch.Connected() && !ch.Charging() && (id == "" || ch.ID == id) {
				target = &ch
				break
			}
		}
		if target == nil {
			return fmt.Errorf("no connected charger to start")
		}
	case "stop":
		for _, ch := range cs {
			if ch.Charging() && (id == "" || ch.ID == id) {
				target = &ch
				break
			}
		}
		if target == nil {
			return fmt.Errorf("the car is not charging")
		}
	default:
		return fmt.Errorf("unknown car action %q", action)
	}
	cmd := charger.Pause
	if action == "start" {
		cmd = charger.Resume
	}
	if !a.chargerCommand(ctx, *target, cmd, time.Now().In(a.Location)) {
		return fmt.Errorf("%s on %s failed (see the activity log)", action, chargerName(*target))
	}
	// A manual session runs until it is stopped, the car is unplugged, or
	// the car stops by itself at its own limit.
	carMu.Lock()
	switch action {
	case "start":
		a.Car.session, a.Car.manual, a.Car.stopped = target.ID, true, false
	case "stop":
		a.Car.session, a.Car.manual = "", false
		a.Car.stopped = a.Car.planKW > 0 // hold the plan off for the rest of its window
	}
	carMu.Unlock()
	if action == "start" {
		a.LogEvent("car", "car", "start", fmt.Sprintf("%s: charging started from the flow chart (%s while it charges)", chargerName(*target), carBatteryNote(a.settings())), nil)
	} else {
		a.LogEvent("car", "car", "stop", fmt.Sprintf("%s: charging stopped from the flow chart", chargerName(*target)), nil)
	}
	return nil
}

// CarSetMode switches the Overview car card's charging mode; mode is "now",
// "later" or "surplus" (surplus.go). The choice is saved with the planner settings, so it survives
// a restart. "now" authorizes charging right away, and the car loop keeps
// authorizing it the moment the car is plugged in, whatever the plan says.
// "later" pauses a charge running now so the plan charges the car in its
// cheapest hours instead — inside a planned window the plan is held off
// for the rest of it, the way the stop button does.
func (a *App) CarSetMode(ctx context.Context, mode string) error {
	if a.ReadOnly {
		return ErrReadOnly
	}
	if mode != "now" && mode != "later" && mode != planner.CarModeSurplus {
		return fmt.Errorf("unknown charging mode %q", mode)
	}
	if !a.carConfigured() {
		return errNoCharger
	}
	if a.Planner == nil {
		return errors.New("planner is disabled")
	}
	now := time.Now().In(a.Location)
	if err := a.CheckAILock(now); err != nil {
		return err
	}
	if err := a.saveCarMode(mode); err != nil {
		return err
	}
	if mode == planner.CarModeSurplus {
		a.LogEvent("car", "car", "mode", "charging mode surplus: the car charges only from solar power that would be exported", nil)
		return nil // the car loop takes it from here
	}
	if assigned := a.assignedCars(); len(assigned) > 0 {
		a.LogEvent("car", "car", "mode", "charging mode "+mode, nil)
		a.carModeSeveral(ctx, mode, assigned)
		return nil
	}
	carMu.Lock()
	cs := append([]charger.Charger(nil), a.Car.Chargers...)
	carMu.Unlock()
	if mode == "now" {
		carMu.Lock()
		a.Car.stopped = false // a "later" hold must not keep it from charging
		carMu.Unlock()
		a.LogEvent("car", "car", "mode", "charging mode now: the car is authorized to charge as soon as it is plugged in, whatever the plan says", nil)
		// Approve whatever is waiting right away; a car plugged in later
		// is authorized by the car loop.
		for _, ch := range cs {
			if !ch.Connected() || ch.Charging() {
				continue
			}
			if !canStart(ch) {
				continue // finished by itself: nothing to authorize
			}
			if a.chargerCommand(ctx, ch, charger.Resume, now) {
				carMu.Lock()
				a.Car.session, a.Car.manual, a.Car.stopped = ch.ID, true, false
				carMu.Unlock()
				a.LogEvent("car", "car", "start", fmt.Sprintf("%s: charging started — charging mode now (%s while it charges)", chargerName(ch), carBatteryNote(a.settings())), nil)
			}
			break
		}
		return nil
	}
	// "later": pause a charge running now; the plan picks it up in its
	// cheapest hours.
	a.LogEvent("car", "car", "mode", "charging mode later: the plan charges the car in its cheapest hours", nil)
	carMu.Lock()
	a.Car.session, a.Car.manual = "", false
	carMu.Unlock()
	for _, ch := range cs {
		if !ch.Charging() {
			continue
		}
		if a.chargerCommand(ctx, ch, charger.Pause, now) {
			carMu.Lock()
			a.Car.stopped = a.Car.planKW > 0 // hold the plan off for the rest of its window
			carMu.Unlock()
			a.LogEvent("car", "car", "stop", fmt.Sprintf("%s: charging paused — charging mode later, the plan charges it in its cheapest hours", chargerName(ch)), nil)
			a.carResume(now)
		}
		break
	}
	return nil
}

// carSettings are the settings, or the last ones the car loop read with the
// error.
func (a *App) carSettings() (planner.Settings, error) {
	set, err := a.settingsErr()
	carMu.Lock()
	defer carMu.Unlock()
	if err == nil {
		a.Car.lastSet = &set
	} else if a.Car.lastSet != nil {
		return *a.Car.lastSet, err
	}
	return set, err
}

// saveCarMode saves the charging mode, not in the middle of a check.
func (a *App) saveCarMode(mode string) error {
	carCheckMu.Lock()
	defer carCheckMu.Unlock()
	was, session := "", a.surplusSession()
	if err := a.Planner.Store().UpdateSettings(func(st *planner.Settings) error {
		was = st.CarMode
		st.CarMode = mode
		if mode != "later" {
			st.CarSurplusLeaving = ""
		} else if was == planner.CarModeSurplus {
			st.CarSurplusLeaving = session
		}
		if mode == planner.CarModeSurplus {
			return a.startSurplus(st)
		}
		return nil
	}); err != nil {
		return err
	}
	now := time.Now()
	carMu.Lock()
	surplus := surplusState{meter: a.Car.surplus.meter}
	switch {
	case mode == planner.CarModeSurplus:
		// A charge running now stops until there is surplus.
		a.Car.session, a.Car.manual, a.Car.stopped, a.Car.held = "", false, false, nil
	case was == planner.CarModeSurplus:
		a.Car.held = nil
	}
	a.Car.surplus = surplus
	carMu.Unlock()
	a.saveChargerState(now)
	return nil
}

// chargerName is a charger's display name: its name or its id.
func chargerName(ch charger.Charger) string {
	if ch.Name != "" {
		return ch.Name
	}
	return ch.ID
}

func chargerState(ch charger.Charger) string {
	on := "online"
	if !ch.IsOnline {
		on = "offline"
	}
	return charger.ModeName(ch.OperatingMode) + ", " + on
}

// carResume writes what should run now: an active override or the plan
// (both adjusted for the car, see carAdjust), or the inverter default —
// which "do nothing" leaves alone while the car charges. The guard owns the
// inverter while it is tripped.
func (a *App) carResume(now time.Time) {
	half := now.Truncate(30 * time.Minute)
	mark := func(ok bool) {
		carMu.Lock()
		a.Car.Applied, a.Car.AppliedFor = ok, half
		carMu.Unlock()
	}
	if a.guardTripped() {
		mark(true) // releaseGuard applies the car-adjusted mode later
		return
	}
	if a.inverterWired {
		if _, none := a.inverter().(noInverter); none {
			mark(true) // a charger without an inverter: no battery to hold
			return
		}
	}
	set := a.settings()
	var msg string
	var err error
	if ov, e := a.Planner.Store().Override(); e == nil && ov != nil && ov.Active(now) {
		if d, ok := desiredFromOverride(ov, set, now); ok {
			msg, err = a.ApplyMode(d, now)
			a.logCarResume(now, msg, err)
			mark(err == nil)
			return
		}
	}
	if set.AutoControl {
		var p *planner.Plan
		if p, err = a.CurrentPlan(); err == nil {
			msg, err = a.Control(p, false)
		}
	} else if !set.HoldsForCar() && a.carActive() {
		mark(true)
		return
	} else {
		msg, err = a.ApplyMode(DesiredMode{Mode: planner.LoadFirst, Source: "car"}, now)
	}
	a.logCarResume(now, msg, err)
	mark(err == nil)
}

// logCarResume logs an apply. A failure is retried every 30 s, so only the
// first of a streak is logged, then a reminder at most every 10 min, and one
// row when it works again.
func (a *App) logCarResume(now time.Time, msg string, err error) {
	carMu.Lock()
	var e streakEvent
	var n int
	var since time.Time
	if err != nil {
		e, n, since = a.Car.applyStreak.failed(now)
	} else if n = a.Car.applyStreak.succeeded(); n > 0 {
		e = streakRecovered
	} else {
		e = streakFirst
	}
	carMu.Unlock()
	if err != nil {
		log.Printf("car: apply: %v", err)
	}
	switch e {
	case streakFirst:
		a.LogEvent("car", "car", "apply", msg, err)
	case streakRemind:
		a.LogEvent("car", "car", "apply", fmt.Sprintf("car action still failing after %d attempts (since %s)",
			n, since.Format("15:04")), err)
	case streakRecovered:
		a.LogEvent("car", "car", "apply", fmt.Sprintf("car action applied after %d failed attempts: %s", n, msg), nil)
	}
}
