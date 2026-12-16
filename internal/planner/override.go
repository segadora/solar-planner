package planner

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// OverrideBlock is one accepted AI period. Times are absolute; the validator
// keeps them on 30-minute boundaries inside the plan horizon.
type OverrideBlock struct {
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Mode       string    `json:"mode"` // "load_first", "battery_first", "grid_first"
	ChargeRate float64   `json:"charge_rate"`
	StopCharge float64   `json:"stop_charge"`
	Reason     string    `json:"reason"`
}

// Override is the active manual or AI override.
type Override struct {
	Kind      string          `json:"kind"`  // manual | ai
	Mode      string          `json:"mode"`  // manual mode: charge | hold | load_first | grid_first
	Until     time.Time       `json:"until"` // zero = until cleared
	Blocks    []OverrideBlock `json:"blocks,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// Active reports whether the override applies at t.
func (o *Override) Active(t time.Time) bool {
	if o == nil {
		return false
	}
	return o.Until.IsZero() || t.Before(o.Until)
}

// ManualMode maps the UI label to the inverter mode.
func (o *Override) ManualMode() (Mode, bool) {
	if o == nil {
		return LoadFirst, false
	}
	switch o.Mode {
	case "charge", "hold":
		return BatteryFirst, true
	case "load_first", "off":
		return LoadFirst, true
	case "grid_first":
		return GridFirst, true
	}
	return LoadFirst, false
}

// Label is the human-readable override description used by the page and log.
func (o *Override) Label() string {
	if o == nil {
		return ""
	}
	switch o.Kind {
	case "manual":
		label := map[string]string{
			"charge": "Charge", "hold": "Hold", "load_first": "Load first",
			"grid_first": "Grid first", "off": "Load first",
		}[o.Mode]
		if label == "" {
			label = o.Mode
		}
		if o.Until.IsZero() {
			return label + " (until cleared)"
		}
		return label + " until " + o.Until.Format("Mon 15:04")
	case "ai":
		return "AI plan"
	}
	return o.Kind
}

func (s *Store) Override() (*Override, error) {
	var (
		o         Override
		until, at int64
		mode      string
		blocks    sql.NullString
	)
	err := s.db.QueryRow(`SELECT kind, mode, until, blocks, created_at FROM planner_override WHERE id = 1`).
		Scan(&o.Kind, &mode, &until, &blocks, &at)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.Mode, o.Until, o.CreatedAt = mode, time.Unix(until, 0), time.Unix(at, 0)
	if until == 0 {
		o.Until = time.Time{}
	}
	if blocks.Valid && blocks.String != "" {
		if err := json.Unmarshal([]byte(blocks.String), &o.Blocks); err != nil {
			return nil, fmt.Errorf("read override blocks: %w", err)
		}
	}
	return &o, nil
}

func (s *Store) SaveOverride(o *Override) error {
	var raw string
	if len(o.Blocks) > 0 {
		b, err := json.Marshal(o.Blocks)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	until := int64(0)
	if !o.Until.IsZero() {
		until = o.Until.Unix()
	}
	created := o.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	_, err := s.db.Exec(`INSERT INTO planner_override (id, kind, mode, until, blocks, created_at)
		VALUES (1, $1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET kind=EXCLUDED.kind, mode=EXCLUDED.mode, until=EXCLUDED.until,
			blocks=EXCLUDED.blocks, created_at=EXCLUDED.created_at`,
		o.Kind, o.Mode, until, raw, created.Unix())
	return err
}

func (s *Store) ClearOverride() error {
	_, err := s.db.Exec(`DELETE FROM planner_override WHERE id = 1`)
	return err
}

// ModeByName converts a stored/JSON mode name to a Mode.
func ModeByName(name string) (Mode, bool) {
	switch name {
	case "load_first", "load first":
		return LoadFirst, true
	case "battery_first", "battery first":
		return BatteryFirst, true
	case "grid_first", "grid first":
		return GridFirst, true
	}
	return LoadFirst, false
}

// ModeName is the JSON/DB spelling of a Mode.
func ModeName(m Mode) string {
	switch m {
	case BatteryFirst:
		return "battery_first"
	case GridFirst:
		return "grid_first"
	default:
		return "load_first"
	}
}
