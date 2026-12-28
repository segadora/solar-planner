package app

// Charging mode "surplus": the car charges only from solar power the house
// would otherwise export. The charger sits on the grid side of the inverter's
// meter, so the measured export doesn't include the car.

import (
	"context"
	"fmt"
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
	surplusSpeedFailed = "speed_failed" // the charger didn't follow the charge speed
)

// SurplusStatus is the surplus mode for the pages; nil in the other modes.
type SurplusStatus struct {
	State string
	AvgW  float64 // the surplus, averaged over five minutes
	NeedW float64 // what starting takes
	Amps  int     // the charge speed while charging
}

type surplusState struct {
	meter   surplusMeter
	readAt  time.Time // the last attempt to read the inverter
	since   time.Time // when the charge or the pause began
	speedAt time.Time // the last speed change
	fails   int
	blocked time.Time // no charge before this: the speed isn't followed
	adopt   bool      // a charge seen at the first check is one from before a restart
	status  *SurplusStatus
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

// surplusW is the exported power that doesn't come from the battery.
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
	return math.Max(0, -grid-math.Max(0, -bat)), true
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
	a.surplusRead(now)

	carMu.Lock()
	a.Car.planKW = 0
	for _, ch := range cs {
		if !ch.Connected() {
			delete(a.Car.held, ch.ID)
		}
	}
	s := a.Car.surplus
	s.meter.readings = slices.Clone(s.meter.readings)
	adopt := s.adopt
	a.Car.surplus.adopt = false
	if adopt {
		s.since, a.Car.surplus.since = now, now
	}
	session, manual, startedAt := a.Car.session, a.Car.manual, a.Car.sessionAt
	stopped, held := a.Car.stopped, maps.Clone(a.Car.held)
	carMu.Unlock()

	if _, ahead := a.carPlanView(now); ahead {
		a.replanFor("surplus", "the car charges with surplus solar power, not from the plan", now)
	}

	per := ampW(set)
	avg, covered := s.meter.avg(now.Add(-surplusWindow), now)
	blind := s.meter.last().IsZero() || now.Sub(s.meter.last()) >= surplusWindow
	status := SurplusStatus{State: surplusUnplugged, AvgW: avg}
	defer func() {
		carMu.Lock()
		a.Car.surplus.status = &status
		carMu.Unlock()
		a.saveChargerState(now)
	}()

	// The charger it is about: the one with the app's charge, else the first
	// with a car whose speed can be set, one that can start before the others.
	var ch *charger.Charger
	for i := range cs {
		c := &cs[i]
		if !c.Connected() || c.Speed == nil && c.ID != session {
			continue
		}
		off := func(c *charger.Charger) bool {
			return stopped || held[c.ID] || !c.Charging() && !canStart(*c)
		}
		if ch == nil || c.ID == session || ch.ID != session && off(ch) && !off(c) {
			ch = c
		}
	}
	// A charge the app didn't start waits for surplus like any other.
	for _, c := range cs {
		if !c.Charging() || c.Speed == nil || c.ID == session {
			continue
		}
		if adopt && session == "" {
			// It ran before this process took over: the rules decide.
			session, manual, startedAt = c.ID, false, now
			a.setCarSession(c.ID, false, now)
			for i := range cs {
				if cs[i].ID == c.ID {
					ch = &cs[i]
				}
			}
			continue
		}
		if c.Paused != nil && a.chargerCommand(ctx, c, charger.Pause, now) {
			a.LogEvent("car", "charger", "pause", fmt.Sprintf("%s: charging paused — it waits for surplus solar power", chargerName(c)), nil)
		}
	}
	if ch == nil {
		return
	}
	if ch.Speed != nil {
		status.NeedW = float64(ch.Speed.MinA) * per
	}

	own := session == ch.ID
	if own && manual {
		status.State = surplusManual
		if ch.Speed != nil {
			a.handSpeed(ctx, *ch, set, now)
		}
		if !ch.Charging() && now.Sub(startedAt) >= startGrace {
			a.setCarSession("", false, now) // the car stopped by itself
			a.surplusSince(now)
		}
		return
	}
	if ch.Speed == nil {
		return
	}
	need := status.NeedW

	if own && ch.Charging() {
		status.State, status.Amps = surplusCharging, ch.Speed.LimitA
		why := ""
		switch {
		case stopped || held[ch.ID]:
			why = "the stop button was pressed"
		case blind && now.Sub(s.since) >= surplusMinRun:
			why = "no readings from the inverter"
			status.State = surplusNoReadings
		case s.fails >= surplusFailures:
			why = "it doesn't follow the charge speed"
			status.State = surplusSpeedFailed
		case now.Sub(s.since) >= surplusMinRun && avg < need:
			why = "not enough surplus solar power"
		}
		if why != "" {
			if a.chargerCommand(ctx, *ch, charger.Pause, now) {
				a.setCarSession("", false, now)
				a.surplusSince(now)
				if s.fails >= surplusFailures {
					carMu.Lock()
					a.Car.surplus.blocked, a.Car.surplus.fails = now.Add(surplusRetry), 0
					carMu.Unlock()
				}
				a.LogEvent("car", "charger", "stop", fmt.Sprintf("%s: charging paused — %s", chargerName(*ch), why), nil)
				if status.State == surplusCharging {
					status.State = surplusWaiting
				}
			}
			return
		}
		amps := a.surplusAmps(s.meter, *ch.Speed, per, now)
		if amps != ch.Speed.LimitA && now.Sub(s.speedAt) >= surplusSpeed && a.surplusLimit(ctx, *ch, amps, now) {
			status.Amps = amps
		}
		return
	}
	if own {
		if now.Sub(startedAt) < startGrace {
			status.State, status.Amps = surplusCharging, ch.Speed.LimitA // started, not drawing yet
			return
		}
		a.setCarSession("", false, now) // the car stopped by itself
		a.surplusSince(now)
		s.since = now
	}

	switch {
	case stopped || held[ch.ID]:
		status.State = surplusStopped
		return
	case !ch.Charging() && !canStart(*ch):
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
	if ch.Charging() || covered < surplusCovered || avg < need || now.Sub(s.since) < surplusMinRun || now.Sub(s.speedAt) < surplusSpeed ||
		slices.ContainsFunc(cs, charger.Charger.Charging) {
		return
	}
	// The speed first: a charge must not begin at full power.
	amps := a.surplusAmps(s.meter, *ch.Speed, per, now)
	if !a.surplusLimit(ctx, *ch, amps, now) {
		if s.fails+1 >= surplusFailures {
			carMu.Lock()
			a.Car.surplus.blocked, a.Car.surplus.fails = now.Add(surplusRetry), 0
			carMu.Unlock()
			status.State = surplusSpeedFailed
		}
		return
	}
	if a.chargerCommand(ctx, *ch, charger.Resume, now) {
		a.setCarSession(ch.ID, false, now)
		a.surplusSince(now)
		status.State, status.Amps = surplusCharging, amps
		a.LogEvent("car", "charger", "start", fmt.Sprintf("%s: charging started at %d A, %.1f kW surplus solar power", chargerName(*ch), amps, avg/1000), nil)
	}
}

func (a *App) surplusSince(now time.Time) {
	carMu.Lock()
	defer carMu.Unlock()
	a.Car.surplus.since = now
}

// surplusAmps is the speed the last minute's surplus carries; the lowest while
// the readings are missing.
func (a *App) surplusAmps(m surplusMeter, sp charger.Speed, per float64, now time.Time) int {
	w, covered := m.avg(now.Add(-surplusSpeed), now)
	if covered == 0 {
		if m.last().IsZero() || now.Sub(m.last()) >= surplusReadHold {
			return sp.MinA
		}
		w = m.readings[len(m.readings)-1].w // the first one, just read
	}
	return max(sp.MinA, min(int(w/per), sp.MaxA))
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
	if due {
		a.Car.surplus.speedAt = now
	}
	carMu.Unlock()
	return due && a.sendCarLimit(ctx, ch, amps) == nil
}

// surplusLeft returns the speeds set by hand once the mode is over, as the
// chargers can be reached.
func (a *App) surplusLeft(ctx context.Context, cs []charger.Charger, set planner.Settings, now time.Time) {
	carMu.Lock()
	a.Car.surplus.status, a.Car.surplus.adopt = nil, false
	carMu.Unlock()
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
	st, err := a.Planner.Store().Settings()
	if err == nil {
		change(&st)
		err = a.Planner.Store().SaveSettings(st)
	}
	if err != nil {
		a.LogEvent("car", "charger", "limit", "the charge speed set by hand was not saved", err)
	}
}

// startSurplus prepares the mode: it needs a charger whose speed can be set,
// and remembers the speeds set by hand.
func (a *App) startSurplus(st *planner.Settings) error {
	carMu.Lock()
	defer carMu.Unlock()
	speeds := map[string]int{}
	for _, ch := range a.Car.Chargers {
		if ch.Speed != nil {
			speeds[ch.ID] = ch.Speed.LimitA
			if old, ok := st.CarSpeedA[ch.ID]; ok {
				speeds[ch.ID] = old // the mode is on, or its speed not returned yet
			}
		}
	}
	if len(speeds) == 0 {
		return fmt.Errorf("charging with surplus needs a connected charger whose speed can be set")
	}
	st.CarMode, st.CarSpeedA = planner.CarModeSurplus, speeds
	return nil
}
