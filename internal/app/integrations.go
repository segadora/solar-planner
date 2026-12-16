package app

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"solar-planner/internal/forecast"
	"solar-planner/internal/integrations"
)

// integrationAllow asks whether an outside call may be made. A nil store (a
// bare App in a test) allows everything. A forced call (the cmd/* -force flag)
// skips the backoff but never a disabled integration.
func (a *App) integrationAllow(name string, now time.Time, force bool) error {
	if a == nil || a.Integrations == nil {
		return nil
	}
	if err := a.Integrations.Allow(name, now, force); err != nil {
		if errors.Is(err, integrations.ErrDisabled) || errors.Is(err, integrations.ErrBackoff) {
			return err
		}
		a.logFailOpen(name, err) // a broken state read must not stop the call
	}
	return nil
}

var (
	failOpenMu   sync.Mutex
	failOpenLast = map[string]time.Time{}
)

// failOpenEvery is the least time between two fail-open log lines of one integration.
const failOpenEvery = time.Minute

// logFailOpen logs a state read that failed and let the call through, at most
// once a minute per integration so a broken database does not flood the log.
func (a *App) logFailOpen(name string, err error) {
	if !failOpenDue(name, time.Now()) {
		return
	}
	log.Printf("integrations: %s: %v", name, err)
}

func failOpenDue(name string, now time.Time) bool {
	failOpenMu.Lock()
	defer failOpenMu.Unlock()
	if last, ok := failOpenLast[name]; ok && now.Sub(last) < failOpenEvery {
		return false
	}
	failOpenLast[name] = now
	return true
}

// integrationDisabled reports whether the integration is switched off.
func (a *App) integrationDisabled(name string, now time.Time) bool {
	return errors.Is(a.integrationAllow(name, now, true), integrations.ErrDisabled)
} // integrationResult records the outcome of a real attempt. Skips (fresh cache,
// not configured, disabled, backing off) made no attempt: they neither count
// nor reset.
func (a *App) integrationResult(name string, err error, now time.Time) {
	if a == nil || a.Integrations == nil {
		return
	}
	switch {
	case err == nil:
		if e := a.Integrations.Success(name); e != nil {
			log.Printf("integrations: %s: %v", name, e)
		}
	case isSkip(err):
	case errors.Is(err, forecast.ErrRateLimited):
		// Quota used up until UTC midnight, not a broken integration: the
		// forecast gate stops calling for the day, so neither count nor reset.
	default:
		a.integrationFailed(name, err, now)
	}
}

// integrationFailed counts a failed attempt and writes one activity row when it
// disables the integration. Backoff skips are not logged.
func (a *App) integrationFailed(name string, err error, now time.Time) {
	if a == nil || a.Integrations == nil {
		return
	}
	disabled, e := a.Integrations.Failure(name, err, now)
	if e != nil {
		log.Printf("integrations: %s: %v", name, e)
		return
	}
	if disabled {
		msg := compactError(err.Error())
		// Threshold is 10, so the plural is the only form here.
		detail := fmt.Sprintf("%s disabled after %d failed attempts in a row: %s", integrations.Title(name), integrations.Threshold, msg)
		log.Printf("integrations: %s disabled after %d failed attempts: %s", name, integrations.Threshold, msg)
		a.LogEvent("integration", name, "disable", detail, errors.New(msg))
	}
}

// SetIntegration switches an integration on or off by hand and logs it. Doing
// what the state already says (enabling an enabled integration) changes and
// logs nothing.
func (a *App) SetIntegration(name string, enabled bool) error {
	if !integrations.Known(name) {
		return fmt.Errorf("unknown integration %q", name)
	}
	if a.Integrations == nil {
		return errors.New("integration state is not available")
	}
	changed, err := a.Integrations.SetEnabled(name, enabled, time.Now())
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if enabled {
		a.LogEvent("integration", name, "enable", integrations.Title(name)+" enabled again", nil)
	} else {
		a.LogEvent("integration", name, "disable", integrations.Title(name)+" disabled by the user", nil)
	}
	return nil
}

// IntegrationStates is the state of every covered integration. It is never
// nil, so the API answers [] rather than null when the state cannot be read.
func (a *App) IntegrationStates() []integrations.State {
	if a.Integrations == nil {
		return []integrations.State{}
	}
	st, err := a.Integrations.List(time.Now())
	if err != nil {
		log.Printf("integrations: %v", err)
		return []integrations.State{}
	}
	return st
}

// JobIntegration maps a job to the integration it calls out through.
var JobIntegration = map[string]string{
	"fetch-prices":  integrations.EnergiDataService,
	"fetch-carnot":  integrations.Carnot,
	"fetch-solcast": integrations.Solcast,
}

// JobIntegrations is the integration state of each job in JobIntegration,
// keyed by job name, for the Health page.
func (a *App) JobIntegrations() map[string]integrations.State {
	byName := map[string]integrations.State{}
	for _, s := range a.IntegrationStates() {
		byName[s.Name] = s
	}
	out := map[string]integrations.State{}
	for job, name := range JobIntegration {
		if s, ok := byName[name]; ok {
			out[job] = s
		}
	}
	return out
}

// CheckIntegration is the gate of a user-initiated call (AI chat or review):
// it is refused while the integration is disabled, but the backoff does not
// apply and the outcome is not counted.
func (a *App) CheckIntegration(name string) error {
	return a.integrationAllow(name, time.Now(), true)
}
