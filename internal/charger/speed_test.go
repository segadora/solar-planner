package charger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// speedSource is a bridge whose charger's speed can be set.
type speedSource struct {
	fakeSource
	limits []int
	err    error
}

func (s *speedSource) SetLimit(_ context.Context, id string, amps int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.limits = append(s.limits, amps)
	for i := range s.cs {
		if s.cs[i].ID == id {
			s.cs[i].Speed = &Speed{MinA: 6, MaxA: 16, LimitA: amps}
		}
	}
	return nil
}

func TestSpeedLimitThroughTheHub(t *testing.T) {
	src := &speedSource{fakeSource: fakeSource{cs: []Charger{{ID: "c1", Speed: &Speed{MinA: 6, MaxA: 16}}}}}
	h := NewHub()
	bridge(t, serve(t, h), "x", src)
	eventually(t, "the charger with its speed", func() bool {
		cs := listed(h)
		return len(cs) == 1 && cs[0].Speed != nil && *cs[0].Speed == Speed{MinA: 6, MaxA: 16}
	})
	for len(h.Changed()) > 0 {
		<-h.Changed()
	}
	if err := h.SetLimit(t.Context(), "c1", 10); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new limit", func() bool { cs := listed(h); return len(cs) == 1 && cs[0].Speed.LimitA == 10 })
	select {
	case <-h.Changed():
	case <-time.After(time.Second):
		t.Fatal("a new limit is not signalled")
	}
	src.mu.Lock()
	src.err = errors.New("the charger said Rejected")
	src.mu.Unlock()
	if err := h.SetLimit(t.Context(), "c1", 8); err == nil || !strings.Contains(err.Error(), "Rejected") {
		t.Fatalf("got %v", err)
	}
	if err := h.SetLimit(t.Context(), "nope", 8); err == nil {
		t.Fatal("a limit for an unknown charger succeeded")
	}
}

// A charger whose bridge doesn't advertise a speed (Zaptec, or an older
// bridge) is never sent the command.
func TestSpeedLimitNeedsTheCapability(t *testing.T) {
	src := &speedSource{fakeSource: fakeSource{cs: []Charger{{ID: "c1"}}}}
	h := NewHub()
	bridge(t, serve(t, h), "x", src)
	eventually(t, "the charger", func() bool { return len(listed(h)) == 1 })
	if err := h.SetLimit(t.Context(), "c1", 10); !errors.Is(err, ErrNoSpeed) {
		t.Fatalf("got %v, want ErrNoSpeed", err)
	}
	if len(src.limits) != 0 {
		t.Fatal("the bridge was asked anyway")
	}
}

// A source without SetLimit refuses the command instead of ignoring it.
func TestBridgeWithoutSpeedRefusesTheCommand(t *testing.T) {
	res := run(t.Context(), &fakeSource{}, message{Type: typeCommand, ID: 3, Charger: "c1", Action: limitAction, Amps: 10})
	if res.OK || res.ID != 3 || res.Error == "" {
		t.Fatalf("got %+v", res)
	}
}

// The messages as version 1.1.0 had them.
type oldCharger struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Paused *bool   `json:"paused"`
	Online bool    `json:"online"`
	PowerW float64 `json:"power_w"`
}

type oldMessage struct {
	Type     string       `json:"type"`
	Bridge   string       `json:"bridge,omitempty"`
	Chargers []oldCharger `json:"chargers,omitempty"`
	ID       int          `json:"id,omitempty"`
	Charger  string       `json:"charger,omitempty"`
	Action   string       `json:"action,omitempty"`
	OK       bool         `json:"ok,omitempty"`
	NoOp     bool         `json:"noop,omitempty"`
	Error    string       `json:"error,omitempty"`
}

// An older web server reads a new bridge's status, and its commands mean the
// same to the new bridge.
func TestNewBridgeWithAnOldServer(t *testing.T) {
	p := true
	b, err := json.Marshal(message{Type: typeStatus, Bridge: "foxess", Chargers: toWire([]Charger{
		{ID: "c1", Name: "Garage", OperatingMode: ModeFinished, IsOnline: true, PowerW: 7, Paused: &p, Speed: &Speed{MinA: 6, MaxA: 16, LimitA: 9}},
	})})
	if err != nil {
		t.Fatal(err)
	}
	var old oldMessage
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatal(err)
	}
	if c := old.Chargers[0]; c.ID != "c1" || c.State != "finished" || c.Paused == nil || !*c.Paused || !c.Online || c.PowerW != 7 {
		t.Fatalf("an old server reads %+v", c)
	}
	b, _ = json.Marshal(oldMessage{Type: "command", ID: 7, Charger: "c1", Action: "pause"})
	var m message
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{}
	if res := run(t.Context(), src, m); !res.OK || res.ID != 7 || len(src.cmds) != 1 || src.cmds[0] != "c1 pause" {
		t.Fatalf("result %+v, commands %v", res, src.cmds)
	}
}

// An older bridge works with a new server: no speed, and pause as before.
func TestOldBridgeWithANewServer(t *testing.T) {
	h := NewHub()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(serve(t, h), "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	if err := ws.WriteJSON(oldMessage{Type: "status", Bridge: "zaptec", Chargers: []oldCharger{{ID: "c1", State: "charging", Online: true}}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the charger", func() bool { return len(listed(h)) == 1 })
	if s := listed(h)[0].Speed; s != nil {
		t.Fatalf("speed %+v from a bridge that has none", s)
	}
	answered := make(chan error, 1)
	go func() {
		var m oldMessage
		if err := ws.ReadJSON(&m); err != nil {
			answered <- err
			return
		}
		if m.Type != "command" || m.Action != "pause" || m.Charger != "c1" {
			answered <- fmt.Errorf("an old bridge got %+v", m)
			return
		}
		answered <- ws.WriteJSON(oldMessage{Type: "result", ID: m.ID, OK: true})
	}()
	if err := h.Command(t.Context(), "c1", Pause); err != nil {
		t.Fatal(err)
	}
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	if err := h.SetLimit(t.Context(), "c1", 10); !errors.Is(err, ErrNoSpeed) {
		t.Fatalf("got %v, want ErrNoSpeed", err)
	}
}

// A source that says something changed is read at once, also while it is
// backing off after errors.
func TestChangedSourceIsReadAtOnce(t *testing.T) {
	src := &fakeSource{err: errors.New("no charger has connected yet")}
	changed := make(chan struct{}, 1)
	h := NewHub()
	url := serve(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Options{URL: url, Name: "x", Source: src, Poll: time.Hour, Retry: 10 * time.Millisecond, Changed: changed})
	}()
	defer func() { cancel(); <-done }()
	eventually(t, "the error", func() bool {
		_, err := h.Chargers(t.Context())
		return err != nil && strings.Contains(err.Error(), "no charger has connected")
	})
	src.set([]Charger{{ID: "c1"}}, nil)
	changed <- struct{}{}
	eventually(t, "the charger", func() bool { return len(listed(h)) == 1 })
}
