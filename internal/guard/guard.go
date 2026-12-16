// Package guard is the overcurrent protection state machine. It is pure so the
// trip/release logic can be tested with a fake clock. The runner in
// internal/app connects it to the live values and the inverter.
package guard

import "time"

type Config struct {
	LimitW       float64
	ReleaseW     float64
	TripDelay    time.Duration
	ReleaseDelay time.Duration
	Cooldown     time.Duration // minimum time tripped before a release
}

type State struct {
	Tripped    bool
	AboveSince time.Time
	BelowSince time.Time
	LastTrip   time.Time
}

type Action int

const (
	None Action = iota
	Trip
	Release
)

type Result struct {
	Action Action
	State  State
	Reason string
}

// Evaluate advances the state machine with one measurement (watts).
func Evaluate(cfg Config, st State, now time.Time, valueW float64) Result {
	if cfg.LimitW <= 0 {
		return Result{Action: None, State: st}
	}
	if valueW > cfg.LimitW {
		st.BelowSince = time.Time{}
		if st.AboveSince.IsZero() {
			st.AboveSince = now
		}
		if !st.Tripped && now.Sub(st.AboveSince) >= cfg.TripDelay {
			st.Tripped, st.LastTrip = true, now
			return Result{Action: Trip, State: st,
				Reason: "above the limit for the trip delay"}
		}
		return Result{Action: None, State: st}
	}

	if valueW < cfg.ReleaseW {
		st.AboveSince = time.Time{}
		if st.BelowSince.IsZero() {
			st.BelowSince = now
		}
		if st.Tripped && now.Sub(st.BelowSince) >= cfg.ReleaseDelay {
			if cfg.Cooldown > 0 && !st.LastTrip.IsZero() && now.Sub(st.LastTrip) < cfg.Cooldown {
				return Result{Action: None, State: st, Reason: "cooldown"}
			}
			st.Tripped = false
			return Result{Action: Release, State: st,
				Reason: "below the release level for the release delay"}
		}
		return Result{Action: None, State: st}
	}

	// Between release and limit: keep the current state, but make sure a
	// pending trip/release has to be continuous on the other side again.
	if st.Tripped {
		st.AboveSince = time.Time{}
	} else {
		st.BelowSince = time.Time{}
	}
	return Result{Action: None, State: st}
}

// Stale is the fail-safe decision when measurements stop arriving.
func Stale(st State, since time.Time, timeout time.Duration, now time.Time) Result {
	if st.Tripped || since.IsZero() || now.Sub(since) < timeout {
		return Result{Action: None, State: st}
	}
	st.Tripped = true
	return Result{Action: Trip, State: st, Reason: "measurements are stale"}
}
