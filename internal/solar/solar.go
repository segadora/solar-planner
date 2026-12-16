// Package solar holds the inverter snapshot the app works with (Status, its
// work mode slots and the topic names the values are keyed by; the Growatt
// device fills it) and the shape of a recorded history (HistoryPoint).
package solar

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Inverter is the device prefix of the inverter's topics.
const Inverter = "inverter_1"

// The totals topics of the measurements, in Status.Values: W (grid + import /
// − export, battery + charging / − discharging) and % for the level.
const (
	TopicSOC     = "total/battery_state_of_charge"
	TopicPV      = "total/pv_power"
	TopicLoad    = "total/load_power"
	TopicGrid    = "total/grid_power"
	TopicBattery = "total/battery_power"
)

// Slot is one of the inverter's work mode time slots (Growatt TL3-XH: 1–8).
type Slot struct {
	N          int
	Enabled    bool
	Priority   string // "Battery first", "Grid first" or "Load first"
	Start, End string // "HH:MM"
}

// SlotTopic is the topic of a work mode slot setting, e.g. SlotTopic(1, "enabled").
func SlotTopic(n int, field string) string {
	return fmt.Sprintf("%s/work_mode_slot_%d_%s", Inverter, n, field)
}

// Status is a snapshot of the inverter's values and settings.
type Status struct {
	SiteName     string
	DeviceMode   string
	SOC          string
	BatteryPower string
	PVPower      string
	GridPower    string
	LoadPower    string
	GridVoltage  string

	// Power values in watts, parsed from the values above for gauges.
	BatteryPowerW float64
	PVPowerW      float64
	GridPowerW    float64
	LoadPowerW    float64

	SOCPercent   float64 // numeric battery level; SOCKnown is false if unreadable
	SOCKnown     bool
	BFChargeRate string // inverter_1/battery_first_charge_rate
	BFStopCharge string // inverter_1/battery_first_stop_charge

	Slots  map[int]Slot      // work mode slots by number
	Values map[string]string // every value read, by topic (unit not included)
}

// Slot returns work mode slot n (zero Slot if the inverter didn't report it).
func (st *Status) Slot(n int) Slot { return st.Slots[n] }

// ErrNotConfigured is returned while no inverter connection is set up.
var ErrNotConfigured = errors.New("no inverter is set up; enter the Growatt serial server address under Connections")

// HistoryPoint is one bucket of a recorded history. Start is the bucket start
// time (UTC); Value is the aggregated value in the metric's unit.
type HistoryPoint struct {
	Start time.Time
	Value float64
}

// ErrNoHistory reports a topic the recording holds no history for. It is a
// property of the recording, not a failure worth retrying.
var ErrNoHistory = errors.New("no history recorded for this topic")

// UsableSOC reads a metric value as a battery level: a finite number in
// 0–100 %. Null, a string that is not a number, NaN/Inf and an impossible
// level are all "no level", and no caller may use them as one — SOCPercent
// feeds the stop charge written to the inverter, so agreeing on what a level
// is matters more here than anywhere else.
func UsableSOC(v any) (float64, bool) {
	var f float64
	switch t := v.(type) {
	case float64:
		f = t
	case float32:
		f = float64(t)
	case int:
		f = float64(t)
	case int64:
		f = float64(t)
	case json.Number:
		p, err := t.Float64()
		if err != nil {
			return 0, false
		}
		f = p
	case string:
		p, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		f = p
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
		return 0, false
	}
	return f, true
}
