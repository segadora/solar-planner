package app

// Charging mode "surplus": the car charges only from solar power the house
// would otherwise export. The charger sits on the grid side of the inverter's
// meter, so the measured export doesn't include the car.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

const (
	surplusWindow   = 5 * time.Minute  // the average that starts and stops a charge
	surplusCovered  = 4 * time.Minute  // of it with readings, to start
	surplusMinRun   = 5 * time.Minute  // a charge runs, and a pause lasts, at least this long
	surplusSpeed    = time.Minute      // the average the speed follows, and how often it changes
	surplusSample   = 10 * time.Second // readings are at least this far apart
	surplusReadHold = time.Minute      // how long one reading counts
	surplusFailures = 3                // failed speed changes in a row that stop a charge
	surplusRetry    = 30 * time.Minute // before it is tried again after that
	surplusPhases   = 3                // the chargers with a speed are three-phase
)

// The states of SurplusStatus.
const (
	surplusUnplugged   = "unplugged"
	surplusWaiting     = "waiting"
	surplusCharging    = "charging"
	surplusManual      = "manual"  // the start button's charge
	surplusStopped     = "stopped" // the stop button's word
	surplusFinished    = "finished"
	surplusNoReadings  = "no_readings"
	surplusSpeedFailed = "speed_failed" // the charger doesn't follow the charge speed
	surplusNoCharger   = "no_charger"   // the charger doesn't report
	surplusNoSpeed     = "no_speed"     // the charger's speed can't be set
	surplusReadOnly    = "read_only"    // another instance is in control
)

// SurplusStatus is the surplus mode for the pages; nil in the other modes.
type SurplusStatus struct {
	State     string
	ChargerID string  // the charger it is about; empty without one
	AvgW      float64 // the surplus, averaged over five minutes
	NeedW     float64 // the surplus a charge takes, what may be bought taken off
	Amps      int     // the charge speed while charging
}

type surplusState struct {
	meter   surplusMeter
	readAt  time.Time            // the last attempt to read the inverter
	since   map[string]time.Time // when each charger's charge or pause began
	began   time.Time            // since for the others: when this process took over
	speedAt time.Time            // the last speed change
	pauseAt map[string]time.Time // each charger's last pause that failed
	lostAt  time.Time            // since when the charger of the charge doesn't report
	fails   int
	blocked time.Time // no charge before this: the speed isn't followed
	adopt   bool      // a charge seen at the first check is one from before a restart
	status  *SurplusStatus
	// handFails counts the failed returns to the speed set by hand.
	handFails map[string]int
	leavingAt time.Time // since when the last charge is to be paused, the mode being over
}

type surplusReading struct {
	at time.Time
	w  float64
}

type surplusMeter struct{ readings []surplusReading }

func (m *surplusMeter) add(at time.Time, w float64) {
	m.readings = append(m.readings, surplusReading{at, w})
	m.readings = slices.DeleteFunc(m.readings, func(r surplusReading) bool {
		return at.Sub(r.at) > surplusWindow+surplusReadHold
	})
}

func (m *surplusMeter) last() time.Time {
	if len(m.readings) == 0 {
		return time.Time{}
	}
	return m.readings[len(m.readings)-1].at
}

// avg is the average from then until now, and how much of that has readings.
func (m *surplusMeter) avg(from, now time.Time) (float64, time.Duration) {
	var sum float64
	var covered time.Duration
	for i, r := range m.readings {
		start, end := r.at, r.at.Add(surplusReadHold)
		if i+1 < len(m.readings) && m.readings[i+1].at.Before(end) {
			end = m.readings[i+1].at
		}
		if start.Before(from) {
			start = from
		}
		if end.After(now) {
			end = now
		}
		if d := end.Sub(start); d > 0 {
			sum += r.w * d.Seconds()
			covered += d
		}
	}
	if covered == 0 {
		return 0, 0
	}
	return sum / covered.Seconds(), covered
}

// surplusW is the exported power that doesn't come from the battery; negative
// when the house buys.
func surplusW(values map[string]string) (float64, bool) {
	num := func(topic string) (float64, bool) {
		v, err := strconv.ParseFloat(values[topic], 64)
		return v, err == nil && !math.IsNaN(v) && !math.IsInf(v, 0)
	}
	grid, ok := num(solar.TopicGrid) // + import, − export
	bat, okBat := num(solar.TopicBattery)
	if !ok || !okBat {
		return 0, false
	}
	return -grid - math.Max(0, -bat), true
}

// ampW is what one amp of charge speed draws.
func ampW(set planner.Settings) float64 {
	v := set.GuardVoltage
	if v <= 0 {
		v = 230
	}
	return v * surplusPhases
}

// surplusRead takes a reading of the inverter, unless one was just tried.
func (a *App) surplusRead(now time.Time) {
	carMu.Lock()
	due := now.Sub(a.Car.surplus.readAt) >= surplusSample
	if due {
		a.Car.surplus.readAt = now
	}
	carMu.Unlock()
	if !due {
		return
	}
	st, err := a.inverter().Status()
	if err != nil {
		return
	}
	if w, ok := surplusW(st.Values); ok {
		carMu.Lock()
		a.Car.surplus.meter.add(now, w)
		carMu.Unlock()
	}
}

// surplusControl runs the chargers in surplus mode, once per check. The caller
// holds carCheckMu.
func (a *App) surplusControl(ctx context.Context, cs []charger.Charger, set planner.Settings, now time.Time) {
	if a.ReadOnly {
		carMu.Lock()
		a.Car.surplus.status = &SurplusStatus{State: surplusReadOnly}
		carMu.Unlock()
		return
	}
	a.surplusRead(now)
	if len(a.storedPlanCars(now)) > 0 {
		// Not here: a plan takes long, and the buttons wait for this check.
		go a.surplusReplan(now)
	}
	// Once cars have chargers of their own, the others are left alone, but for
	// a charge the app started there.
	assigned := a.assignedCars()
	takesPart := func(id string) bool {
		return len(assigned) == 0 || slices.ContainsFunc(assigned, func(c Car) bool { return c.ChargerID == id })
	}
	carMu.Lock()
	running, stops := a.Car.session, maps.Clone(a.Car.held)
	carMu.Unlock()
	cs = slices.DeleteFunc(slices.Clone(cs), func(ch charger.Charger) bool {
		return !takesPart(ch.ID) && ch.ID != running && !stops[ch.ID]
	})
	a.rememberSpeeds(cs, set)
	byID := chargersByID(cs)

	carMu.Lock()
	a.Car.planKW = 0
	for _, ch := range cs {
		if ch.OperatingMode != charger.ModeDisconnected {
			continue // a fault is not an unplugged car
		}
		delete(a.Car.held, ch.ID)
		delete(a.Car.done, ch.ID)
		delete(a.Car.idle, ch.ID)
		if a.Car.session == ch.ID {
			a.Car.session, a.Car.manual = "", false
		}
	}
	if _, ok := byID[a.Car.session]; !ok {
		a.Car.session, a.Car.manual = "", false
	}
	if byID[a.Car.session].Charging() {
		a.Car.sessionCharged = true
	}
	adopt := a.Car.surplus.adopt
	a.Car.surplus.adopt = false
	if adopt {
		a.Car.surplus.began = now
	}
	session, manual, charged, startedAt := a.Car.session, a.Car.manual, a.Car.sessionCharged, a.Car.sessionAt
	held := maps.Clone(a.Car.held)
	s := a.Car.surplus
	s.meter.readings = slices.Clone(s.meter.readings)
	s.since = maps.Clone(s.since)
	carMu.Unlock()
	since := func(id string) time.Time {
		if t, ok := s.since[id]; ok {
			return t
		}
		return s.began
	}

	per := ampW(set)
	avg, covered := s.meter.avg(now.Add(-surplusWindow), now)
	blind := s.meter.last().IsZero() || now.Sub(s.meter.last()) >= surplusWindow
	status := SurplusStatus{State: surplusUnplugged, AvgW: max(0, avg)}
	defer func() {
		carMu.Lock()
		a.Car.surplus.status = &status
		carMu.Unlock()
		a.saveChargerState(now)
	}()

	if adopt && session == "" {
		// A charge from before this process took over: the rules decide.
		if i := slices.IndexFunc(cs, func(c charger.Charger) bool { return c.Charging() && c.Speed != nil && !held[c.ID] }); i >= 0 {
			session, manual, startedAt = cs[i].ID, false, now
			a.setCarSession(session, false, now)
		}
	}
	// The others wait for surplus like any charge the app didn't start. Last,
	// so that trouble with one doesn't keep the app's own from its pause.
	defer func() {
		for _, c := range cs {
			switch {
			case !c.Charging() || c.ID == session || c.ID == a.surplusSession():
			case held[c.ID]:
				a.surplusPause(ctx, c, "the stop button was pressed", now)
			case c.Speed != nil && c.Paused != nil:
				a.surplusPause(ctx, c, "it waits for surplus solar power", now)
			}
		}
	}()

	// The charger it is about: the one with the app's charge, else the first
	// with a car whose speed can be set, one that can start before the others.
	ch, ok := byID[session]
	if !ok {
		rank := 0
		for _, c := range cs {
			r := 1
			switch {
			case !c.Connected():
				continue
			case c.Speed != nil && !held[c.ID] && (c.Charging() || canStart(c)):
				r = 3
			case c.Speed != nil:
				r = 2
			}
			if r > rank {
				ch, rank = c, r
			}
		}
		if rank == 0 {
			return
		}
	}
	status.ChargerID = ch.ID
	own := session == ch.ID
	need := 0.0 // of surplus and what may be bought
	if ch.Speed != nil {
		need = float64(ch.Speed.MinA) * per
		status.NeedW = max(0, need-set.CarSurplusGridW)
	}
	budget := avg + set.CarSurplusGridW

	if own && !ch.Connected() { // a fault, or it doesn't say
		status.State = surplusNoCharger
		a.surplusLost(ctx, ch, manual, held[ch.ID], now)
		return
	}
	carMu.Lock()
	a.Car.surplus.lostAt = time.Time{}
	carMu.Unlock()

	if own && manual {
		status.State = surplusManual
		switch {
		case held[ch.ID] && ch.Charging():
			a.surplusPause(ctx, ch, "the stop button was pressed", now)
			return
		case ch.Charging():
			a.handSpeed(ctx, ch, set, now)
			return
		case charged || now.Sub(startedAt) < startGrace:
			// The user's charge until it is stopped or unplugged: the car may
			// go on by itself, or wait for its own timer.
			if charged {
				status.State = surplusFinished
			}
			return
		}
		a.setCarSession("", false, now) // it never began
		a.surplusSince(ch.ID, now)
		return
	}

	if own && ch.Charging() {
		status.State = surplusCharging
		why := ""
		switch {
		case held[ch.ID]:
			why = "the stop button was pressed"
		case !takesPart(ch.ID):
			why = "its car has another charger now"
		case ch.Speed == nil:
			why = "its charge speed can't be set any more"
			status.State = surplusNoSpeed
		case s.fails >= surplusFailures:
			why = "it doesn't follow the charge speed"
			status.State = surplusSpeedFailed
		case now.Sub(since(ch.ID)) < surplusMinRun:
		case blind:
			why = "no readings from the inverter"
			status.State = surplusNoReadings
		case budget < need:
			why = "not enough surplus solar power"
		}
		if ch.Speed != nil {
			status.Amps = ch.Speed.LimitA
		}
		if why != "" {
			if a.surplusPause(ctx, ch, why, now) {
				if s.fails >= surplusFailures {
					a.surplusBlock(now)
				}
				if status.State == surplusCharging {
					status.State = surplusWaiting
				}
			}
			return
		}
		amps := surplusAmps(s.meter, *ch.Speed, per, set.CarSurplusGridW, now)
		if amps != ch.Speed.LimitA && now.Sub(s.speedAt) >= surplusSpeed && a.surplusLimit(ctx, ch, amps, now) {
			status.Amps = amps
		}
		return
	}
	if own {
		if !held[ch.ID] && now.Sub(startedAt) < startGrace {
			status.State = surplusCharging // started, not drawing yet
			if ch.Speed != nil {
				status.Amps = ch.Speed.LimitA
			}
			return
		}
		a.setCarSession("", false, now) // the car stopped by itself
		a.surplusSince(ch.ID, now)
		return
	}

	switch {
	case held[ch.ID]:
		status.State = surplusStopped
		return
	case ch.Speed == nil:
		status.State = surplusNoSpeed
		return
	case !ch.Charging() && !canStart(ch):
		status.State = surplusFinished
		return
	case blind:
		status.State = surplusNoReadings
		return
	case now.Before(s.blocked):
		status.State = surplusSpeedFailed
		return
	}
	status.State = surplusWaiting
	if ch.Charging() || covered < surplusCovered || budget < need || now.Sub(since(ch.ID)) < surplusMinRun ||
		now.Sub(s.speedAt) < surplusSpeed || slices.ContainsFunc(cs, charger.Charger.Charging) {
		return
	}
	// The speed first: a charge must not begin at full power.
	amps := surplusAmps(s.meter, *ch.Speed, per, set.CarSurplusGridW, now)
	if !a.surplusLimit(ctx, ch, amps, now) {
		if s.fails+1 >= surplusFailures {
			a.surplusBlock(now)
			status.State = surplusSpeedFailed
		}
		return
	}
	// The app's charge from here: a start that isn't confirmed in time may
	// still begin.
	a.setCarSession(ch.ID, false, now)
	a.surplusSince(ch.ID, now)
	started, unsure := a.tryCommand(ctx, ch, charger.Resume, now)
	if !started && !unsure {
		a.setCarSession("", false, now)
		return
	}
	status.State, status.Amps = surplusCharging, amps
	if started {
		a.LogEvent("car", "charger", "start", fmt.Sprintf("%s: charging started at %d A, %.1f kW surplus solar power", chargerName(ch), amps, avg/1000), nil)
	}
}

// surplusPause pauses a charge, and tries again after a minute when that fails.
func (a *App) surplusPause(ctx context.Context, ch charger.Charger, why string, now time.Time) bool {
	carMu.Lock()
	wait := now.Sub(a.Car.surplus.pauseAt[ch.ID]) < surplusSpeed
	carMu.Unlock()
	if wait {
		return false
	}
	ok := a.chargerCommand(ctx, ch, charger.Pause, now)
	carMu.Lock()
	if !ok {
		if a.Car.surplus.pauseAt == nil {
			a.Car.surplus.pauseAt = map[string]time.Time{}
		}
		a.Car.surplus.pauseAt[ch.ID] = now
		carMu.Unlock()
		return false
	}
	delete(a.Car.surplus.pauseAt, ch.ID)
	// Known at once, also when the chargers can't be read.
	a.Car.Chargers = slices.Clone(a.Car.Chargers)
	for i := range a.Car.Chargers {
		if a.Car.Chargers[i].ID == ch.ID {
			yes := true
			a.Car.Chargers[i].OperatingMode, a.Car.Chargers[i].Paused = charger.ModeFinished, &yes
		}
	}
	if a.Car.session == ch.ID {
		a.Car.session, a.Car.manual = "", false
	}
	carMu.Unlock()
	a.surplusSince(ch.ID, now)
	a.LogEvent("car", "charger", "stop", fmt.Sprintf("%s: charging paused — %s", chargerName(ch), why), nil)
	return true
}

// surplusLost pauses the app's charge on a charger that hasn't reported for
// five minutes: whether there is surplus for it can't be followed. A stopped
// one is paused right away.
func (a *App) surplusLost(ctx context.Context, ch charger.Charger, manual, held bool, now time.Time) {
	carMu.Lock()
	if a.Car.surplus.lostAt.IsZero() {
		a.Car.surplus.lostAt = now
	}
	lost := now.Sub(a.Car.surplus.lostAt)
	carMu.Unlock()
	if held {
		a.surplusPause(ctx, ch, "the stop button was pressed", now)
	} else if !manual && lost >= surplusWindow {
		a.surplusPause(ctx, ch, "it hasn't reported its state for 5 minutes", now)
	}
}

// surplusUnread is the check when the chargers can't be read. One bridge that is
// away is enough for that, so the command may still arrive.
func (a *App) surplusUnread(ctx context.Context, now time.Time) {
	if set, _ := a.carSettings(); a.ReadOnly || set.CarMode != planner.CarModeSurplus {
		return
	}
	carMu.Lock()
	session, manual := a.Car.session, a.Car.manual
	cs, held := slices.Clone(a.Car.Chargers), maps.Clone(a.Car.held)
	a.Car.surplus.status = &SurplusStatus{State: surplusNoCharger, ChargerID: session}
	carMu.Unlock()
	for _, ch := range cs {
		if ch.ID == session {
			a.surplusLost(ctx, ch, manual, held[ch.ID], now)
		} else if held[ch.ID] && ch.Charging() {
			a.surplusPause(ctx, ch, "the stop button was pressed", now)
		}
	}
}

// surplusBlock keeps a charger that doesn't follow its speed from charging for
// a while.
func (a *App) surplusBlock(now time.Time) {
	carMu.Lock()
	defer carMu.Unlock()
	a.Car.surplus.blocked, a.Car.surplus.fails = now.Add(surplusRetry), 0
}

// restoreSurplus takes over from the previous process: the stop button's word
// stands, and so does a charge that ran a moment ago.
func (a *App) restoreSurplus(now time.Time) {
	stored, recent := a.storedChargers(time.Time{}), a.storedChargers(now.Add(-time.Hour))
	carMu.Lock()
	defer carMu.Unlock()
	a.Car.held, a.Car.done = stored.held, stored.done
	a.Car.session, a.Car.manual, a.Car.sessionCharged = recent.session, recent.manual, recent.session != ""
}

// carChargeSurplus is the start and stop buttons in surplus mode.
func (a *App) carChargeSurplus(ctx context.Context, action, id string) error {
	carCheckMu.Lock() // not while a check is deciding
	defer carCheckMu.Unlock()
	ctx = context.WithoutCancel(ctx) // the wait may have used its time up
	now := time.Now().In(a.Location)
	carMu.Lock()
	cs, session := slices.Clone(a.Car.Chargers), a.Car.session
	carMu.Unlock()
	assigned := a.assignedCars()
	find := func(fits func(charger.Charger) bool) (charger.Charger, bool) {
		i := slices.IndexFunc(cs, func(ch charger.Charger) bool { return (id == "" || ch.ID == id) && fits(ch) })
		if i < 0 {
			return charger.Charger{}, false
		}
		return cs[i], true
	}
	defer a.saveChargerState(now)
	switch action {
	case "start":
		ch, ok := find(func(ch charger.Charger) bool {
			return ch.Connected() && !ch.Charging() &&
				(len(assigned) == 0 || slices.ContainsFunc(assigned, func(c Car) bool { return c.ChargerID == ch.ID }))
		})
		if !ok {
			return errors.New("no connected charger to start")
		}
		started, unsure := a.tryCommand(ctx, ch, charger.Resume, now)
		if !started && !unsure {
			return fmt.Errorf("start on %s failed (see the activity log)", chargerName(ch))
		}
		a.setCarSession(ch.ID, true, now) // unsure: it may still begin
		carMu.Lock()
		delete(a.Car.held, ch.ID)
		delete(a.Car.surplus.handFails, ch.ID)
		a.Car.sessionCharged = started // the car may still wait for its own timer
		carMu.Unlock()
		if !started {
			return fmt.Errorf("%s hasn't confirmed the start yet", chargerName(ch))
		}
		a.LogEvent("car", "car", "start", chargerName(ch)+": charging started from the app, until it is stopped", nil)
	case "stop":
		ch, ok := find(func(ch charger.Charger) bool { return ch.Charging() || ch.ID == session })
		if !ok {
			return errors.New("the car is not charging")
		}
		carMu.Lock()
		if a.Car.held == nil {
			a.Car.held = map[string]bool{}
		}
		a.Car.held[ch.ID] = true // also when the pause fails: the loop goes on trying
		delete(a.Car.surplus.pauseAt, ch.ID)
		carMu.Unlock()
		if !a.surplusPause(ctx, ch, "the stop button was pressed", now) && ch.Charging() {
			return fmt.Errorf("stop on %s failed, trying again (see the activity log)", chargerName(ch))
		}
	default:
		return fmt.Errorf("unknown car action %q", action)
	}
	return nil
}

func (a *App) surplusSince(id string, now time.Time) {
	carMu.Lock()
	defer carMu.Unlock()
	if a.Car.surplus.since == nil {
		a.Car.surplus.since = map[string]time.Time{}
	}
	a.Car.surplus.since[id] = now
}

// surplusSession is the charger running the app's charge, also in a web server
// that doesn't run the car loop.
func (a *App) surplusSession() string {
	carMu.Lock()
	loop, session := a.Car.loop, a.Car.session
	carMu.Unlock()
	if !loop {
		return a.storedChargers(time.Now().Add(-carStateMaxAge)).session
	}
	return session
}

// surplusReplan makes a plan without the car. Should the mode end meanwhile, the
// car loop plans again.
func (a *App) surplusReplan(now time.Time) {
	a.replanFor("surplus", "the car charges with surplus solar power, not from the plan", now)
	if set, err := a.settingsErr(); err == nil && set.CarMode != planner.CarModeSurplus {
		carMu.Lock()
		a.Car.replanKey = ""
		carMu.Unlock()
	}
}

// surplusGone forgets the charge that was to be paused after the mode.
func (a *App) surplusGone() {
	if err := a.Planner.Store().UpdateSettings(func(st *planner.Settings) error {
		st.CarSurplusLeaving = ""
		return nil
	}); err != nil {
		log.Printf("car: settings: %v", err)
	}
}

// surplusAmps is the speed the last minute's surplus carries, with what may be
// bought; the lowest while
// the readings are missing.
func surplusAmps(m surplusMeter, sp charger.Speed, per, gridW float64, now time.Time) int {
	w, covered := m.avg(now.Add(-surplusSpeed), now)
	if covered == 0 {
		if m.last().IsZero() || now.Sub(m.last()) >= surplusReadHold {
			return sp.MinA
		}
		w = m.readings[len(m.readings)-1].w // the first one, just read
	}
	return max(sp.MinA, min(int((w+gridW)/per), sp.MaxA))
}

// surplusLimit sets the speed and counts the failures in a row.
func (a *App) surplusLimit(ctx context.Context, ch charger.Charger, amps int, now time.Time) bool {
	var err error
	if amps != ch.Speed.LimitA {
		err = a.sendCarLimit(ctx, ch, amps)
	}
	carMu.Lock()
	a.Car.surplus.speedAt = now
	if err == nil {
		a.Car.surplus.fails = 0
	} else {
		a.Car.surplus.fails++
	}
	first := a.Car.surplus.fails == 1
	carMu.Unlock()
	if first {
		a.LogEvent("car", "charger", "limit", fmt.Sprintf("%s: charge speed %d A", chargerName(ch), amps), err)
	}
	return err == nil
}

// handSpeed gives a charger the speed that was set by hand before the surplus
// mode took it over; the highest when it isn't known.
func (a *App) handSpeed(ctx context.Context, ch charger.Charger, set planner.Settings, now time.Time) bool {
	if a.ReadOnly || ch.Speed == nil {
		return false
	}
	amps := set.CarSpeedA[ch.ID]
	if amps < ch.Speed.MinA || amps > ch.Speed.MaxA {
		amps = ch.Speed.MaxA
	}
	if ch.Speed.LimitA == amps {
		return true
	}
	carMu.Lock()
	due := now.Sub(a.Car.surplus.speedAt) >= surplusSpeed
	fails := a.Car.surplus.handFails[ch.ID]
	if due && fails < surplusFailures {
		a.Car.surplus.speedAt = now
	}
	carMu.Unlock()
	if fails >= surplusFailures {
		return true // given up: the speed can still be set by hand
	}
	if !due {
		return false
	}
	err := a.sendCarLimit(ctx, ch, amps)
	if err == nil {
		return true
	}
	carMu.Lock()
	if a.Car.surplus.handFails == nil {
		a.Car.surplus.handFails = map[string]int{}
	}
	a.Car.surplus.handFails[ch.ID] = fails + 1
	carMu.Unlock()
	if fails+1 == surplusFailures {
		a.LogEvent("car", "charger", "limit", fmt.Sprintf("%s: returning to %d A, as set by hand", chargerName(ch), amps), err)
	}
	return false
}

// surplusLeft returns the speeds set by hand once the mode is over, as the
// chargers can be reached.
func (a *App) surplusLeft(ctx context.Context, cs []charger.Charger, set planner.Settings, now time.Time) {
	carMu.Lock()
	a.Car.surplus.status, a.Car.surplus.adopt = nil, false
	if set.CarSurplusLeaving != "" && a.Car.surplus.leavingAt.IsZero() {
		a.Car.surplus.leavingAt = now
	}
	at := a.Car.surplus.leavingAt
	carMu.Unlock()
	if set.CarSurplusLeaving != "" && !a.ReadOnly {
		// The pause when the mode ended may have failed, or come before the
		// car drew.
		ch, ok := chargersByID(cs)[set.CarSurplusLeaving]
		over := ok && !ch.Charging() && (paused(ch) || ch.OperatingMode == charger.ModeDisconnected || now.Sub(at) >= startGrace)
		if ok && ch.Charging() {
			over = a.surplusPause(ctx, ch, "charging with surplus is over", now)
		}
		if over {
			a.surplusGone()
		}
	}
	if len(set.CarSpeedA) == 0 {
		return
	}
	left := maps.Clone(set.CarSpeedA)
	for _, ch := range cs {
		if _, ok := left[ch.ID]; ok && a.handSpeed(ctx, ch, set, now) {
			delete(left, ch.ID)
		}
	}
	if len(left) == len(set.CarSpeedA) {
		return
	}
	a.saveCarSpeeds(func(st *planner.Settings) {
		if st.CarMode == planner.CarModeSurplus {
			return // chosen again meanwhile
		}
		st.CarSpeedA = left
	})
}

func (a *App) saveCarSpeeds(change func(*planner.Settings)) {
	if err := a.Planner.Store().UpdateSettings(func(st *planner.Settings) error {
		change(st)
		return nil
	}); err != nil {
		a.LogEvent("car", "charger", "limit", "the charge speed set by hand was not saved", err)
	}
}

// rememberSpeeds notes the speed of a charger that appears while the mode is
// on, before the surplus sets it.
func (a *App) rememberSpeeds(cs []charger.Charger, set planner.Settings) {
	missing := map[string]int{}
	for _, ch := range cs {
		if _, ok := set.CarSpeedA[ch.ID]; !ok && ch.Speed != nil {
			missing[ch.ID] = ch.Speed.LimitA
		}
	}
	if len(missing) > 0 {
		a.saveCarSpeeds(func(st *planner.Settings) { st.CarSpeedA = merged(missing, st.CarSpeedA) })
	}
}

// merged is both maps in a new one; b wins.
func merged(a, b map[string]int) map[string]int {
	out := map[string]int{}
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

// startSurplus prepares the mode: it needs a charger whose speed can be set,
// and remembers the speeds set by hand. One already there is newer than the
// charger's: the mode is on, or its speed isn't returned yet.
func (a *App) startSurplus(st *planner.Settings) error {
	assigned := a.assignedCars()
	carMu.Lock()
	defer carMu.Unlock()
	speeds := map[string]int{}
	for _, ch := range a.Car.Chargers {
		if ch.Speed != nil && (len(assigned) == 0 || slices.ContainsFunc(assigned, func(c Car) bool { return c.ChargerID == ch.ID })) {
			speeds[ch.ID] = ch.Speed.LimitA
		}
	}
	if len(speeds) == 0 {
		return errors.New("charging with surplus needs a connected charger whose speed can be set")
	}
	st.CarSpeedA = merged(speeds, st.CarSpeedA)
	return nil
}
