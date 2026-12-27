// Package charger is the generic car charger solar-planner controls: a status,
// two commands, resume and pause, and for chargers that can do it a speed
// limit. A bridge (such as cmd/zaptec-bridge or cmd/foxess-bridge)
// connects to solar-planner over a WebSocket, reports its chargers and carries
// the commands out: Hub is solar-planner's end, Run the bridge's.
package charger

import (
	"context"
	"errors"
)

// Charger is one charger, in the JSON /api/app has always shown it in (the web
// and iOS apps read it).
type Charger struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	OperatingMode int    `json:"operatingMode"`
	IsOnline      bool   `json:"isOnline"`
	// PowerW is the live charging power in watts; 0 when unknown.
	PowerW float64 `json:"powerW,omitempty"`
	// Paused is true when a pause is in effect (charging can be resumed),
	// false when it is not, nil when the charger can't say.
	Paused *bool `json:"paused,omitempty"`
	// Speed is set for a charger whose speed can be limited (SetLimit).
	Speed *Speed `json:"speed,omitempty"`
}

// Speed is the range a charger's current can be limited to, in amps per phase.
type Speed struct {
	MinA int `json:"minA"`
	MaxA int `json:"maxA"`
	// LimitA is the limit in effect; 0 when it is not known.
	LimitA int `json:"limitA,omitempty"`
}

// Operating modes.
const (
	ModeUnknown      = 0
	ModeDisconnected = 1 // no car
	ModeRequesting   = 2 // plugged in, not started
	ModeCharging     = 3
	ModeFinished     = 5 // plugged in, not charging
)

// ModeName is a short English name for an operating mode.
func ModeName(m int) string {
	switch m {
	case ModeDisconnected:
		return "disconnected"
	case ModeRequesting:
		return "connected, waiting"
	case ModeCharging:
		return "charging"
	case ModeFinished:
		return "connected, finished"
	}
	return "unknown"
}

func (c Charger) Charging() bool { return c.OperatingMode == ModeCharging }

// Connected reports whether a car is plugged in: waiting to charge,
// charging or finished charging but still connected.
func (c Charger) Connected() bool {
	switch c.OperatingMode {
	case ModeRequesting, ModeCharging, ModeFinished:
		return true
	}
	return false
}

// The commands. Resume means "start charging", whatever the charger needs for
// that (resuming a pause, or approving a car that waits for it).
const (
	Resume = "resume"
	Pause  = "pause"
)

// ErrNoOp marks a command rejected because the charger is not in the state it
// needs. It is not an error to retry at once: the state changed underneath the
// decision.
var ErrNoOp = errors.New("the command was rejected, the charger is not in the state it needs")

// ErrNoSpeed is a speed limit for a charger that doesn't take one.
var ErrNoSpeed = errors.New("this charger's speed can't be controlled")

// Source is something that has chargers: a bridge's connection to its charger
// make, or the Hub's view of every bridge.
type Source interface {
	Chargers(ctx context.Context) ([]Charger, error)
	Command(ctx context.Context, id, action string) error
}

// SpeedSource is a Source that can limit the chargers that report a Speed.
type SpeedSource interface {
	Source
	SetLimit(ctx context.Context, id string, amps int) error
}
