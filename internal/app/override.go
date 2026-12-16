package app

import (
	"errors"
	"fmt"
	"time"

	"solar-planner/internal/planner"
)

// ErrAILocked is returned by every change that would interfere with an
// applied AI plan. The plan runs until its last period ends or the user
// dismisses it; only the overcurrent guard (a safety stop) may interrupt it.
var ErrAILocked = errors.New("an AI plan is applied; everything is locked until it finishes or you dismiss it")

// ActiveAIPlan returns the applied AI override, or nil when none is running.
func (a *App) ActiveAIPlan(now time.Time) *planner.Override {
	if a.Planner == nil {
		return nil
	}
	ov, err := a.Planner.Store().Override()
	if err != nil || ov == nil || ov.Kind != "ai" || !ov.Active(now) {
		return nil
	}
	return ov
}

// CheckAILock returns ErrAILocked while an AI plan is applied.
func (a *App) CheckAILock(now time.Time) error {
	if a.ActiveAIPlan(now) != nil {
		return ErrAILocked
	}
	return nil
}

// SetManualOverride saves a manual mode and applies it immediately. The
// override is stored, so the plan job keeps applying it every half hour until
// it expires or the user releases it.
func (a *App) SetManualOverride(mode string, until time.Time, now time.Time) (string, error) {
	if a.Planner == nil {
		return "", errors.New("planner is disabled")
	}
	switch mode {
	case "charge", "hold", "load_first", "grid_first":
	default:
		return "", fmt.Errorf("unknown manual mode %q", mode)
	}
	if err := a.CheckAILock(now); err != nil {
		return "", err
	}
	set := a.settings()
	if mode == "grid_first" && !set.GridFirstEnabled {
		return "", errors.New("grid first is disabled in the planner settings")
	}
	if mode == "hold" {
		st, err := a.inverter().Status()
		if err != nil {
			return "", fmt.Errorf("read battery level: %w", err)
		}
		if !st.SOCKnown {
			return "", errors.New("hold needs a known battery level; the inverter didn't report it")
		}
	}
	ov := &planner.Override{Kind: "manual", Mode: mode, Until: until, CreatedAt: now}
	if err := a.Planner.Store().SaveOverride(ov); err != nil {
		return "", err
	}
	a.LogEvent("override", "manual", "set", "manual override: "+ov.Label(), nil)

	d, ok := desiredFromOverride(ov, set, now)
	if !ok {
		return "", errors.New("couldn't map the manual mode")
	}
	msg, err := a.ApplyMode(d, now)
	if err != nil {
		_ = a.Planner.Store().ClearOverride()
		a.LogEvent("override", "manual", "clear", "manual override not applied", err)
		return "", err
	}
	return msg, nil
}

// ClearOverride removes a manual override and resumes the plan (or turns
// the planner's slot off when automatic control is off). An AI plan can only
// be ended with DismissAIReview.
func (a *App) ClearOverride(now time.Time) (string, error) {
	if err := a.CheckAILock(now); err != nil {
		return "", err
	}
	return a.clearOverride(now)
}

func (a *App) clearOverride(now time.Time) (string, error) {
	if a.Planner == nil {
		return "", errors.New("planner is disabled")
	}
	ov, err := a.Planner.Store().Override()
	if err != nil {
		return "", err
	}
	if ov == nil {
		return "no override was active", nil
	}
	if err := a.Planner.Store().ClearOverride(); err != nil {
		return "", err
	}
	a.LogEvent("override", ov.Kind, "release", "released override: "+ov.Label(), nil)

	set := a.settings()
	if set.AutoControl {
		p, err := a.CurrentPlan()
		if err != nil {
			return "", err
		}
		msg, err := a.Control(p, false)
		if err != nil {
			return "", err
		}
		return "override released · " + msg, nil
	}
	// No automatic control: turn the override's slots off (the inverter
	// default, Load first).
	d := DesiredMode{Mode: planner.LoadFirst, Source: "manual", Release: true}
	msg, err := a.ApplyMode(d, now)
	if err != nil {
		return "", err
	}
	return "override released · " + msg, nil
}

// ExpireOverride clears an override whose until time has passed. It is safe
// to call on every plan run.
func (a *App) ExpireOverride(now time.Time) bool {
	if a.Planner == nil {
		return false
	}
	ov, err := a.Planner.Store().Override()
	if err != nil || ov == nil || ov.Active(now) {
		return false
	}
	if err := a.Planner.Store().ClearOverride(); err != nil {
		return false
	}
	a.LogEvent("override", "server", "expire", "override expired: "+ov.Label(), nil)
	return true
}
