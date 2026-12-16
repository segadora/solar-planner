package app

import (
	"errors"
	"strconv"
)

// ErrReadOnly is a control action refused because CONTROL_ENABLED=false. The
// staging environment runs with it: it shares the house's devices with
// production (the inverter, the charger, the MQTT broker), and two planners
// steering the same inverter would undo each other's writes.
var ErrReadOnly = errors.New("control is disabled in this environment (CONTROL_ENABLED=false)")

// controlEnabled reads CONTROL_ENABLED (default true). An unparsable value
// turns control off: a typo must not let a staging copy drive the inverter.
func controlEnabled() bool {
	v := Env("CONTROL_ENABLED", "true")
	on, err := strconv.ParseBool(v)
	return err == nil && on
}

// readOnlyInverter reads like the connection it wraps but refuses writes.
type readOnlyInverter struct{ InverterAPI }

func (readOnlyInverter) Set(string, string) error { return ErrReadOnly }

// intFlag is b as the 0/1 the database's INTEGER flag columns hold (the driver
// doesn't turn a Go bool into an integer).
func intFlag(b bool) int {
	if b {
		return 1
	}
	return 0
}
