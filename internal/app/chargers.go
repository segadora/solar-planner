package app

// The chargers. solar-planner knows nothing about makes: a bridge (such as
// cmd/zaptec-bridge) connects and reports them (internal/charger).

import (
	"log"
	"time"

	"solar-planner/internal/charger"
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
