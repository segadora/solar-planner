package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"time"

	"solar-planner/internal/guard"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// GuardStatus is shown on the log page and in Settings.
type GuardStatus struct {
	Enabled     bool
	Tripped     bool
	Applied     bool
	Metric      string
	LimitW      float64
	ReleaseW    float64
	LastValueW  float64
	LastAt      time.Time
	MaxAmps     float64
	Voltage     float64
	Phases      int
	MaxAllowedW float64
	Action      string
}

// guardTripped reports whether the guard is tripped, from the shared database:
// the guard runs in the web process, but apply-plan, plan-check and the web
// server's own writers all have to honour it. It fails closed: when the state
// can't be read it counts as tripped, so nothing is written to the inverter.
func (a *App) guardTripped() bool {
	if a.Planner == nil {
		return false
	}
	gs, err := a.Planner.Store().GuardState()
	if err != nil {
		log.Printf("guard: can't read the guard state, treating it as tripped: %v", err)
		return true
	}
	return gs.Tripped
}

// restoreGuard reads the stored tripped state into the in-memory state machine
// once, so a restart of the web process neither forgets a trip (the cron jobs
// would keep skipping their writes with nobody left to release it) nor loses
// its action: GuardApplied stays false, so the action is asserted again and
// the guard releases through the normal release delay and cooldown. A failed
// read is retried on the next check.
func (a *App) restoreGuard() {
	a.GuardMu.Lock()
	done := a.guardRestored
	a.GuardMu.Unlock()
	if done {
		return
	}
	gs, err := a.Planner.Store().GuardState()
	if err != nil {
		log.Printf("guard: can't read the stored guard state: %v", err)
		return
	}
	a.GuardMu.Lock()
	defer a.GuardMu.Unlock()
	a.guardRestored = true
	if gs.Tripped && !a.GuardState.Tripped {
		a.GuardState = guard.State{Tripped: true, LastTrip: gs.Since}
		a.GuardApplied = false
		a.guardLogged = false
		a.guardStreak.reset()
	}
}

func (a *App) GuardStatus() GuardStatus {
	set := a.settings()
	tripped := a.guardTripped() // reads the database; not under GuardMu
	a.GuardMu.Lock()
	defer a.GuardMu.Unlock()
	return GuardStatus{
		Enabled: set.GuardEnabled, Tripped: tripped, Applied: a.GuardApplied,
		Metric: set.GuardMetric, LimitW: set.GuardLimitW, ReleaseW: set.GuardReleaseW,
		LastValueW: a.GuardLastValue, LastAt: a.GuardLastAt,
		MaxAmps: set.GuardMaxAmps, Voltage: set.GuardVoltage, Phases: set.GuardPhases,
		MaxAllowedW: set.GuardMaxAmps * set.GuardVoltage * float64(set.GuardPhases),
		Action:      set.GuardAction,
	}
}

// RunGuard runs the overcurrent guard until ctx ends, in the web server that
// holds the leader lock (RunLeader). It polls the inverter's power values; the
// inverter is the source of truth for both the guard and the plan.
func (a *App) RunGuard(ctx context.Context) {
	// Start from the stored state: another process may have led in between
	// (a trip it released, or one it set), and the in-memory state is stale.
	a.GuardMu.Lock()
	a.GuardState, a.GuardApplied, a.guardLogged = guard.State{}, false, false
	a.guardStreak.reset()
	a.guardRestored = false
	a.guardBlindSince, a.guardMetricMissingSince = time.Time{}, time.Time{}
	a.GuardMu.Unlock()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		a.guardCheck(time.Now().In(a.Location))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) guardCheck(now time.Time) {
	if a.Planner == nil {
		return
	}
	// The guard loop also handles override expiry, so a manual mode doesn't
	// outlive its window when automatic control is off.
	a.ExpireOverride(now)
	set, err := a.settingsErr()
	a.GuardMu.Lock()
	firstErr := err != nil && !a.guardSettingsErr
	a.guardSettingsErr = err != nil
	a.GuardMu.Unlock()
	if err != nil {
		// The fallback defaults have the guard off, which would clear a live
		// trip. Unknown settings change nothing: a stored trip stays, and
		// every other writer fails closed on the same read error.
		if firstErr {
			log.Printf("guard: can't read the settings, keeping the current state: %v", err)
		}
		return
	}
	a.restoreGuard()
	a.GuardMu.Lock()
	st := a.GuardState
	gen := a.guardGen // a ResetGuard while this check runs makes it stand down
	a.GuardMu.Unlock()
	store := a.Planner.Store()

	if !set.GuardEnabled || set.GuardLimitW <= 0 {
		// A limit of 0 never evaluates to anything (guard.Evaluate returns
		// None), so a stored trip would never be released.
		reason := "guard disabled"
		if set.GuardEnabled {
			reason = "guard limit is 0"
		}
		a.dropTrip(set, now, gen, reason, "disable", reason+"; resuming normal control")
		return
	}
	cfg := guard.Config{
		LimitW:       set.GuardLimitW,
		ReleaseW:     set.GuardReleaseW,
		TripDelay:    time.Duration(set.GuardTripDelayS * float64(time.Second)),
		ReleaseDelay: time.Duration(set.GuardReleaseDelayS * float64(time.Second)),
		Cooldown:     time.Duration(set.GuardCooldownS * float64(time.Second)),
	}

	solarSt, err := a.inverter().Status()
	if err != nil {
		if set.GuardFailSafe {
			a.GuardMu.Lock()
			if a.guardGen != gen {
				a.GuardMu.Unlock()
				return
			}
			res := guard.Stale(st, a.GuardLastAt, guardBlindTimeout, now)
			a.GuardState = res.State
			a.GuardMu.Unlock()
			if res.State.Tripped {
				a.holdGuard(set, now, gen, "measurements stale")
			}
			return
		}
		// Fail-safe off: never start tripping on missing data, but a trip
		// that was already in place must not outlive the data forever.
		a.GuardMu.Lock()
		if a.guardGen != gen {
			a.GuardMu.Unlock()
			return
		}
		if a.guardBlindSince.IsZero() {
			a.guardBlindSince = now
		}
		blind := now.Sub(a.guardBlindSince)
		a.GuardMu.Unlock()
		if blind >= guardBlindTimeout {
			a.dropTrip(set, now, gen, "no measurements for 60 s and fail-safe is off", "", "")
		}
		return
	}

	topic := solar.TopicGrid
	if set.GuardMetric == "load" {
		topic = solar.TopicLoad
	}
	v, perr := math.NaN(), error(nil)
	raw, ok := solarSt.Values[topic]
	if ok {
		v, perr = strconv.ParseFloat(raw, 64)
	}
	if !ok || perr != nil || math.IsNaN(v) {
		// The status read works but the metric isn't there: never start a
		// trip on it. A trip already in place follows the fail-safe setting:
		// with it on, the trip stays (Reset guard or disabling the guard
		// clears it); with it off, it is dropped after 60 s.
		a.GuardMu.Lock()
		if a.guardGen != gen {
			a.GuardMu.Unlock()
			return
		}
		if set.GuardFailSafe && st.Tripped {
			a.guardBlindSince = time.Time{}
			a.GuardMu.Unlock()
			a.holdGuard(set, now, gen, fmt.Sprintf("guard metric %s unavailable", topic))
			return
		}
		a.guardBlindSince = time.Time{}
		if a.guardMetricMissingSince.IsZero() {
			a.guardMetricMissingSince = now
		}
		missing := now.Sub(a.guardMetricMissingSince)
		a.GuardMu.Unlock()
		if missing >= guardBlindTimeout {
			a.dropTrip(set, now, gen, fmt.Sprintf("guard metric %s unavailable for 60 s", topic), "", "")
		}
		return
	}
	v = math.Max(0, v) // export is negative; only import can blow a fuse

	a.GuardMu.Lock()
	if a.guardGen != gen {
		a.GuardMu.Unlock()
		return
	}
	a.guardBlindSince, a.guardMetricMissingSince = time.Time{}, time.Time{}
	a.GuardLastAt, a.GuardLastValue = now, v
	res := guard.Evaluate(cfg, st, now, v)
	a.GuardState = res.State
	a.GuardMu.Unlock()

	if res.Action == guard.Release {
		// The stored trip must be gone before the plan is applied again, or
		// Control would skip it. If it can't be cleared, stay tripped (the
		// release delay has already run, so the next check tries again).
		_, err := store.ClearGuardTripped(now)
		a.GuardMu.Lock()
		if a.guardGen != gen {
			a.GuardMu.Unlock()
			return // ResetGuard did the release
		}
		if err != nil {
			log.Printf("guard: clear the stored trip, staying tripped: %v", err)
			a.GuardState.Tripped = true
			a.GuardMu.Unlock()
			return
		}
		a.GuardMu.Unlock()
		a.releaseGuard(set, now, fmt.Sprintf("%.0f W < %.0f W", v, set.GuardReleaseW))
		return
	}
	if res.State.Tripped {
		reason := "re-asserting guard action"
		if res.Action == guard.Trip {
			reason = fmt.Sprintf("%.0f W > %.0f W", v, set.GuardLimitW)
		}
		a.holdGuard(set, now, gen, reason)
	}
}

// guardBlindTimeout is how long the guard tolerates having no usable
// measurement: the fail-safe trips after it, and a trip that can no longer be
// judged is released after it.
const guardBlindTimeout = 60 * time.Second

// dropTrip clears a trip the guard can no longer judge (the guard is off, its
// limit is 0, or its measurement is gone), resets the in-memory state and, if
// something was tripped, logs logDetail (when set) and resumes normal control.
// The stored trip is cleared first: releaseGuard's Control call reads it. When
// that fails nothing changes, so the next check tries again. gen is the
// generation the check started with; a ResetGuard in between makes it stand
// down (the reset did all of this already).
func (a *App) dropTrip(set planner.Settings, now time.Time, gen uint64, reason, logAction, logDetail string) {
	// Nothing tripped (the usual case with the guard off, every 10 s): reset
	// the in-memory state without a database write.
	a.GuardMu.Lock()
	memTripped := a.GuardState.Tripped
	if !memTripped && a.guardGen == gen {
		a.GuardState = guard.State{}
	}
	a.GuardMu.Unlock()
	if !memTripped {
		if gs, err := a.Planner.Store().GuardState(); err == nil && !gs.Tripped {
			return
		}
	}
	cleared, err := a.Planner.Store().ClearGuardTripped(now)
	if err != nil {
		log.Printf("guard: clear the stored trip: %v", err)
		return
	}
	a.GuardMu.Lock()
	if a.guardGen != gen {
		a.GuardMu.Unlock()
		return
	}
	was := a.GuardState.Tripped || cleared
	a.GuardState = guard.State{}
	a.GuardApplied = false
	a.guardLogged = false
	a.guardStreak.reset()
	a.guardBlindSince, a.guardMetricMissingSince = time.Time{}, time.Time{}
	a.GuardMu.Unlock()
	if !was {
		return
	}
	if logAction != "" {
		a.LogEvent("guard", "guard", logAction, logDetail, nil)
	}
	a.releaseGuard(set, now, reason)
}

// ResetGuard is the manual way out of a trip: it clears the stored trip,
// forgets the in-memory state (including the last trip time, so no cooldown
// holds back an immediate re-trip if the load is still too high) and resumes
// control. A failed clear changes nothing and is returned.
func (a *App) ResetGuard(now time.Time) error {
	if a.Planner == nil {
		return errors.New("planner is disabled")
	}
	set, err := a.settingsErr()
	if err != nil {
		return fmt.Errorf("read settings: %w", err)
	}
	// The clear and the state reset happen under GuardMu, like holdGuard's
	// store of a trip, so a trip can't be stored between the two.
	a.GuardMu.Lock()
	if _, err := a.Planner.Store().ClearGuardTripped(now); err != nil {
		a.GuardMu.Unlock()
		return err
	}
	a.guardGen++
	a.GuardState = guard.State{}
	a.GuardApplied = false
	a.guardLogged = false
	a.guardStreak.reset()
	a.guardBlindSince, a.guardMetricMissingSince = time.Time{}, time.Time{}
	a.GuardMu.Unlock()
	a.LogEvent("guard", "guard", "reset", "guard reset manually", nil)
	a.releaseGuard(set, now, "reset manually")
	return nil
}

// holdGuard is what every check does while tripped: store the trip, then
// (re)assert the guard's action. The store comes first so the cron jobs stop
// writing before the guard does. Asserting every time is cheap — ApplyMode
// only writes settings that differ — and repairs a write that slipped in
// between, such as a cron apply that passed its check just before the trip.
// A trip that can't be stored is still acted on: the inverter matters more.
// A reset since the check began (gen) abandons it before anything is stored.
func (a *App) holdGuard(set planner.Settings, now time.Time, gen uint64, reason string) {
	a.GuardMu.Lock()
	if a.guardGen != gen {
		a.GuardMu.Unlock()
		return
	}
	// Already stored (every re-assert while tripped): no write. On a read
	// error, store anyway.
	if gs, err := a.Planner.Store().GuardState(); err != nil || !gs.Tripped {
		if err := a.Planner.Store().SetGuardTripped(now, reason); err != nil {
			log.Printf("guard: store the trip: %v", err)
		}
	}
	a.GuardMu.Unlock()
	a.applyGuardAction(set, now, gen, reason)
}

// guardRecordDue says whether a guard re-assert that wrote nothing should
// extend the mode history now (at most once a minute) and notes it if so.
func (a *App) guardRecordDue(now time.Time) bool {
	a.GuardMu.Lock()
	defer a.GuardMu.Unlock()
	if last := a.guardRecordedAt; !last.IsZero() && !now.Before(last) && now.Sub(last) < time.Minute {
		return false
	}
	a.guardRecordedAt = now
	return true
}

// applyGuardAction writes the guard's action. gen is the guard generation the
// check started with: ApplyMode drops the write (errGuardStale) when a reset
// overtook it, and the streak state is then left alone, as the reset left it.
func (a *App) applyGuardAction(set planner.Settings, now time.Time, gen uint64, reason string) {
	d := DesiredMode{Source: "guard", guardGen: gen}
	switch set.GuardAction {
	case "hold":
		d.Mode = planner.BatteryFirst
		d.Hold = true // no grid charging while the fuse is at risk
	default: // load_first or off: stop grid charging and let the battery help
		d.Mode = planner.LoadFirst
	}
	msg, err := a.ApplyMode(d, now)
	if errors.Is(err, errGuardStale) {
		return
	}
	a.GuardMu.Lock()
	a.GuardApplied = err == nil
	// A failing action is retried every 10 s. Log the first failure of a
	// streak, then a reminder at most every 10 min, whatever the error text,
	// and one row when it finally works.
	var ev streakEvent
	var n int
	var since time.Time
	if err != nil {
		ev, n, since = a.guardStreak.failed(now)
	} else {
		if n = a.guardStreak.succeeded(); n > 0 {
			ev = streakRecovered
		} else if !a.guardLogged {
			ev = streakFirst // a plain success is logged once, as before
		}
		a.guardLogged = true
	}
	a.GuardMu.Unlock()
	switch ev {
	case streakFirst:
		detail := "guard tripped (" + reason + ")"
		if msg != "" {
			detail += ": " + msg
		}
		a.LogEvent("guard", "guard", "trip", detail, err)
	case streakRemind:
		a.LogEvent("guard", "guard", "trip", fmt.Sprintf("guard action still failing after %d attempts (since %s)",
			n, since.Format("15:04")), err)
	case streakRecovered:
		a.LogEvent("guard", "guard", "trip", fmt.Sprintf("guard action applied after %d failed attempts: %s", n, msg), nil)
	}
}

func (a *App) releaseGuard(set planner.Settings, now time.Time, reason string) {
	a.GuardMu.Lock()
	a.GuardApplied = false
	a.guardLogged = false
	a.guardStreak.reset()
	a.GuardMu.Unlock()
	a.LogEvent("guard", "guard", "release", "guard released ("+reason+")", nil)

	// Restore an active manual/AI override first; it has priority over auto.
	if a.Planner != nil {
		if ov, err := a.Planner.Store().Override(); err == nil && ov != nil && ov.Active(now) {
			if d, ok := desiredFromOverride(ov, set, now); ok {
				if msg, err := a.ApplyMode(d, now); err != nil {
					a.LogEvent("guard", "guard", "restore", "restore override failed", err)
				} else {
					a.LogEvent("guard", "guard", "restore", msg, nil)
				}
				return
			}
		}
	}
	if set.AutoControl {
		p, err := a.CurrentPlan()
		if err == nil {
			if msg, err := a.Control(p, false); err != nil {
				log.Printf("guard: resume plan: %v", err)
				a.LogEvent("guard", "guard", "restore", "resume plan failed", err)
			} else {
				a.LogEvent("guard", "guard", "restore", msg, nil)
			}
		}
	}
}
