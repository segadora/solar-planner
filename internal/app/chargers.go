package app

// The chargers. solar-planner knows nothing about makes: a bridge (such as
// cmd/zaptec-bridge) connects and reports them (internal/charger).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/planner"
)

// Chargers is what the car loop controls: the hub of the bridges' connections.
type Chargers interface {
	charger.Source
	// Configured reports whether there is a charger at all.
	Configured() bool
}

// newChargerHub is the hub the web server serves to the bridges. Only the
// process running the car loop takes them, so there is one controller; a
// read-only environment runs no loop and takes them for its pages.
func (a *App) newChargerHub() *charger.Hub {
	h := charger.NewHub()
	h.Accept = func() bool {
		carMu.Lock()
		defer carMu.Unlock()
		return a.Car.loop || a.ReadOnly
	}
	h.Known = func() bool {
		var known bool
		if a.DB == nil {
			return false
		}
		if err := a.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM chargers)`).Scan(&known); err != nil {
			log.Printf("chargers: %v", err)
		}
		return known
	}
	h.OnChargers = func(cs []charger.Charger) {
		if a.DB == nil {
			return
		}
		for _, c := range cs {
			if _, err := a.DB.Exec(`INSERT INTO chargers (id, name, seen_at) VALUES ($1, $2, $3)
				ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, seen_at = EXCLUDED.seen_at`,
				c.ID, c.Name, time.Now().UnixMilli()); err != nil {
				log.Printf("chargers: %v", err)
			}
		}
	}
	return h
}

// chargerReading tells one reading of the chargers from the next: the hub
// answers with its last one until a bridge sends another. Zero for a source
// that reads anew every time.
func (a *App) chargerReading() time.Time {
	if r, ok := a.Chargers.(interface{ Reading() time.Time }); ok {
		return r.Reading()
	}
	return time.Time{}
}

func (a *App) carConfigured() bool {
	return a.Chargers != nil && a.Chargers.Configured()
}

// CarLimit limits a charger's current, in amps per phase, for the running
// charge and the coming ones. Only for a charger that reports a speed. The
// plan doesn't know the limit: it counts on the car's full power.
func (a *App) CarLimit(ctx context.Context, id string, amps int) error {
	if a.ReadOnly {
		return ErrReadOnly
	}
	if !a.carConfigured() {
		return errNoCharger
	}
	carMu.Lock()
	i := slices.IndexFunc(a.Car.Chargers, func(ch charger.Charger) bool { return ch.ID == id })
	var ch charger.Charger
	if i >= 0 {
		ch = a.Car.Chargers[i]
	}
	carMu.Unlock()
	if i < 0 {
		return errors.New("the charger is not reporting")
	}
	if ch.Speed == nil {
		return charger.ErrNoSpeed
	}
	if amps < ch.Speed.MinA || amps > ch.Speed.MaxA {
		return fmt.Errorf("the charge speed must be %d to %d A", ch.Speed.MinA, ch.Speed.MaxA)
	}
	set, err := a.settingsErr()
	if err != nil {
		return err
	}
	carMu.Lock()
	delete(a.Car.surplus.handFails, id)
	carMu.Unlock()
	if set.CarMode == planner.CarModeSurplus {
		// The surplus sets the speed: this one is for the start button's
		// charge, and for when the mode ends.
		a.saveCarSpeeds(func(st *planner.Settings) {
			st.CarSpeedA = maps.Clone(st.CarSpeedA)
			if st.CarSpeedA == nil {
				st.CarSpeedA = map[string]int{}
			}
			st.CarSpeedA[id] = amps
		})
		carMu.Lock()
		manual := a.Car.manual && a.Car.session == id
		carMu.Unlock()
		if !manual {
			return nil
		}
	} else if _, ok := set.CarSpeedA[id]; ok {
		a.saveCarSpeeds(func(st *planner.Settings) {
			st.CarSpeedA = maps.Clone(st.CarSpeedA)
			delete(st.CarSpeedA, id) // this one stands instead
		})
	}
	err = a.sendCarLimit(ctx, ch, amps)
	a.LogEvent("car", "charger", "limit", fmt.Sprintf("%s: charge speed %d A", chargerName(ch), amps), err)
	return err
}

// sendCarLimit limits a charger that reports a speed.
func (a *App) sendCarLimit(ctx context.Context, ch charger.Charger, amps int) error {
	if a.ReadOnly {
		return ErrReadOnly
	}
	src, ok := a.Chargers.(charger.SpeedSource)
	if !ok {
		return charger.ErrNoSpeed
	}
	ctx, cancel := context.WithTimeout(ctx, carPollTimeout)
	defer cancel()
	if err := src.SetLimit(ctx, ch.ID, amps); err != nil {
		return err
	}
	// Shown at once; the bridge's next report says the same.
	carMu.Lock()
	defer carMu.Unlock()
	cs := slices.Clone(a.Car.Chargers)
	for i := range cs {
		if cs[i].ID == ch.ID && cs[i].Speed != nil {
			speed := *cs[i].Speed
			speed.LimitA = amps
			cs[i].Speed = &speed
		}
	}
	a.Car.Chargers = cs
	return nil
}
