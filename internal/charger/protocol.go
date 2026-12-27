package charger

// The wire protocol: JSON text messages on the WebSocket a bridge opens to
// Path.
//
//	bridge → server  {"type":"status","bridge":"zaptec","chargers":[…]}
//	                 {"type":"status","bridge":"zaptec","error":"…"}
//	server → bridge  {"type":"command","id":7,"charger":"…","action":"resume"}
//	bridge → server  {"type":"result","id":7,"ok":false,"noop":true,"error":"…"}
//
// A charger whose speed can be limited has "min_a" and "max_a" in the status
// (and "limit_a" when the limit is known); only then does the server send
//
//	server → bridge  {"type":"command","id":8,"charger":"…","action":"limit","amps":10}
//
// Both sides ignore fields they don't know, so either can be the older one.

// Path is the server's endpoint.
const Path = "/api/chargers/bridge"

const (
	typeStatus  = "status"
	typeCommand = "command"
	typeResult  = "result"
)

// limitAction is the command to limit a charger to Amps.
const limitAction = "limit"

type message struct {
	Type string `json:"type"`

	// status
	Bridge   string    `json:"bridge,omitempty"`
	Chargers []wireOne `json:"chargers,omitempty"`

	// command and result
	ID      int    `json:"id,omitempty"`
	Charger string `json:"charger,omitempty"`
	Action  string `json:"action,omitempty"`
	Amps    int    `json:"amps,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	NoOp    bool   `json:"noop,omitempty"`

	// status and result
	Error string `json:"error,omitempty"`
}

// wireOne is a charger on the wire: named states instead of the numbers the
// apps read.
type wireOne struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Paused *bool   `json:"paused"`
	Online bool    `json:"online"`
	PowerW float64 `json:"power_w"`
	MinA   int     `json:"min_a,omitempty"`
	MaxA   int     `json:"max_a,omitempty"`
	LimitA int     `json:"limit_a,omitempty"`
}

var states = map[int]string{
	ModeUnknown:      "unknown",
	ModeDisconnected: "disconnected",
	ModeRequesting:   "waiting",
	ModeCharging:     "charging",
	ModeFinished:     "finished",
}

func toWire(cs []Charger) []wireOne {
	out := make([]wireOne, len(cs))
	for i, c := range cs {
		state, ok := states[c.OperatingMode]
		if !ok {
			state = states[ModeUnknown]
		}
		out[i] = wireOne{ID: c.ID, Name: c.Name, State: state, Paused: c.Paused, Online: c.IsOnline, PowerW: c.PowerW}
		if s := c.Speed; s != nil {
			out[i].MinA, out[i].MaxA, out[i].LimitA = s.MinA, s.MaxA, s.LimitA
		}
	}
	return out
}

func fromWire(ws []wireOne) []Charger {
	out := make([]Charger, 0, len(ws))
	for _, w := range ws {
		mode := ModeUnknown
		for m, s := range states {
			if s == w.State {
				mode = m
			}
		}
		c := Charger{ID: w.ID, Name: w.Name, OperatingMode: mode, Paused: w.Paused, IsOnline: w.Online, PowerW: w.PowerW}
		if w.MinA > 0 && w.MaxA >= w.MinA {
			c.Speed = &Speed{MinA: w.MinA, MaxA: w.MaxA, LimitA: w.LimitA}
		}
		out = append(out, c)
	}
	return out
}
