package charger

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// staleAfter is how old a bridge's last status may be and still count: a
	// bridge sends one at least every 30 s.
	staleAfter = 2 * time.Minute
	// startGrace is how long a hub that just started waits for the bridges to
	// connect before their absence counts as a failure.
	startGrace = 45 * time.Second
	// pingEvery and readTimeout notice a dead connection.
	pingEvery   = 20 * time.Second
	readTimeout = 60 * time.Second
	writeWait   = 10 * time.Second
	maxMessage  = 1 << 20
)

// ErrStarting is returned right after start, before any bridge has had time to
// connect.
var ErrStarting = errors.New("waiting for the charger bridge to connect")

var (
	errNoBridge = errors.New("no charger bridge is connected")
	errLost     = errors.New("the charger bridge disconnected")
)

// Hub is the server's end: it accepts the bridges' connections and is the
// Source of every charger they report. Set the hooks before serving.
type Hub struct {
	// Accept says whether this process takes bridges (the leader, or a
	// read-only instance); nil = always.
	Accept func() bool
	// Known reports whether a charger was reported before, in an earlier run.
	Known func() bool
	// OnChargers is told the chargers when a bridge reports a new set.
	OnChargers func([]Charger)

	mu      sync.Mutex
	bridges map[string]*conn
	changed chan struct{}
	started time.Time
	seq     int
	now     func() time.Time
}

// conn is one bridge: its connection and last status. ws never changes, so a
// command may write to it without the hub's lock; writing to a lost one just
// fails.
type conn struct {
	ws       *websocket.Conn
	lost     bool // under Hub.mu
	writeMu  sync.Mutex
	chargers []Charger
	err      string
	at       time.Time // of the last status; zero before the first
	waiting  map[int]chan message
}

func (c *conn) write(m message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return c.ws.WriteJSON(m)
}

func NewHub() *Hub {
	return &Hub{bridges: map[string]*conn{}, changed: make(chan struct{}, 1), started: time.Now(), now: time.Now}
}

// Changed signals that the chargers, or the connection to them, changed.
func (h *Hub) Changed() <-chan struct{} { return h.changed }

func (h *Hub) signal() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// Restart begins the grace period again: for a process that starts taking
// bridges only now.
func (h *Hub) Restart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.started = h.now()
}

// Configured reports whether there is a charger: one reported now or before.
func (h *Hub) Configured() bool {
	h.mu.Lock()
	for _, c := range h.bridges {
		if len(c.chargers) > 0 {
			h.mu.Unlock()
			return true
		}
	}
	h.mu.Unlock()
	return h.Known != nil && h.Known()
}

// Chargers is every bridge's last reported chargers, sorted by id. It fails
// while any bridge is gone, silent or unable to read its chargers: a partial
// list would look like unplugged cars.
func (h *Hub) Chargers(context.Context) ([]Charger, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var all []Charger
	reported := false
	for name, c := range h.bridges {
		switch {
		case c.lost:
			return nil, fmt.Errorf("%s: %w", name, errLost)
		case c.at.IsZero():
			continue
		case c.err != "":
			return nil, errors.New(c.err)
		case h.now().Sub(c.at) > staleAfter:
			return nil, fmt.Errorf("%s: no status from the charger bridge since %s", name, c.at.Format("15:04"))
		}
		reported = true
		all = append(all, c.chargers...)
	}
	if !reported {
		if h.now().Sub(h.started) < startGrace {
			return nil, ErrStarting
		}
		return nil, errNoBridge
	}
	slices.SortFunc(all, func(a, b Charger) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return all, nil
}

// Reading is when the oldest of the bridges' last statuses arrived: it moves
// on once there is something new from all of them.
func (h *Hub) Reading() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	var oldest time.Time
	for _, c := range h.bridges {
		if !c.at.IsZero() && (oldest.IsZero() || c.at.Before(oldest)) {
			oldest = c.at
		}
	}
	return oldest
}

// Command sends a command to the bridge that has the charger and waits for its
// answer.
func (h *Hub) Command(ctx context.Context, id, action string) error {
	return h.send(ctx, id, message{Type: typeCommand, Charger: id, Action: action})
}

// SetLimit limits a charger that reports a Speed to amps per phase.
func (h *Hub) SetLimit(ctx context.Context, id string, amps int) error {
	return h.send(ctx, id, message{Type: typeCommand, Charger: id, Action: limitAction, Amps: amps})
}

func (h *Hub) send(ctx context.Context, id string, m message) error {
	h.mu.Lock()
	var target *conn
	speed := false
	for _, c := range h.bridges {
		if i := slices.IndexFunc(c.chargers, func(ch Charger) bool { return ch.ID == id }); !c.lost && i >= 0 {
			target, speed = c, c.chargers[i].Speed != nil
		}
	}
	if target == nil {
		h.mu.Unlock()
		return errNoBridge
	}
	if m.Action == limitAction && !speed {
		h.mu.Unlock()
		return ErrNoSpeed
	}
	h.seq++
	seq := h.seq
	reply := make(chan message, 1)
	target.waiting[seq] = reply
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(target.waiting, seq)
		h.mu.Unlock()
	}()

	m.ID = seq
	if err := target.write(m); err != nil {
		return fmt.Errorf("sending to the charger bridge: %w", err)
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("no answer from the charger bridge: %w", ctx.Err())
	case m, ok := <-reply:
		switch {
		case !ok:
			return errLost
		case m.OK:
			return nil
		case m.NoOp:
			return fmt.Errorf("%w: %s", ErrNoOp, m.Error)
		}
		return errors.New(m.Error)
	}
}

// DropAll closes every connection and forgets the bridges; they connect again
// to whoever accepts them.
func (h *Hub) DropAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, c := range h.bridges {
		_ = c.ws.Close()
		delete(h.bridges, name)
	}
}

// The default origin check applies: a bridge sends no Origin, and a web page
// elsewhere cannot pose as one.
var upgrader = websocket.Upgrader{}

// ServeHTTP is a bridge's connection, for as long as it lasts.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Accept != nil && !h.Accept() {
		http.Error(w, "this instance does not control the charger", http.StatusServiceUnavailable)
		return
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has answered
	}
	defer func() { _ = ws.Close() }()
	ws.SetReadLimit(maxMessage)
	alive := func() { _ = ws.SetReadDeadline(time.Now().Add(readTimeout)) }
	ws.SetPongHandler(func(string) error { alive(); return nil })
	alive()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)) != nil {
					return
				}
			}
		}
	}()

	var c *conn
	var name string
read:
	for {
		var m message
		if err := ws.ReadJSON(&m); err != nil {
			break
		}
		alive()
		switch {
		case m.Type == typeStatus && m.Bridge != "":
			if c == nil {
				if c = h.register(m.Bridge, ws); c == nil {
					break read
				}
				name = m.Bridge
				log.Printf("charger bridge %q connected from %s", name, r.RemoteAddr)
			}
			h.status(c, m)
		case m.Type == typeResult && c != nil:
			h.mu.Lock()
			if reply := c.waiting[m.ID]; reply != nil {
				reply <- m
				delete(c.waiting, m.ID)
			}
			h.mu.Unlock()
		}
	}
	if c == nil {
		return
	}
	h.mu.Lock()
	for id, reply := range c.waiting {
		close(reply)
		delete(c.waiting, id)
	}
	// A replaced connection says nothing about the bridge that replaced it.
	current := h.bridges[name] == c
	if current {
		c.lost = true
	}
	h.mu.Unlock()
	if current {
		log.Printf("charger bridge %q disconnected", name)
		h.signal()
	}
}

// register makes this connection the bridge of that name, closing an older
// one. The previous chargers stay until the first status replaces them. It
// returns nil if this process stopped taking bridges since the connection was
// made: the first status can come seconds later, after DropAll has run.
func (h *Hub) register(name string, ws *websocket.Conn) *conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Accept != nil && !h.Accept() {
		return nil
	}
	c := &conn{ws: ws, waiting: map[int]chan message{}}
	if old := h.bridges[name]; old != nil {
		c.chargers = old.chargers
		_ = old.ws.Close()
	}
	h.bridges[name] = c
	return c
}

func (h *Hub) status(c *conn, m message) {
	h.mu.Lock()
	first := c.at.IsZero()
	prev, prevErr := c.chargers, c.err
	c.at, c.err = h.now(), m.Error
	if m.Error == "" {
		c.chargers = fromWire(m.Chargers)
	}
	cur := c.chargers
	h.mu.Unlock()
	changed := first || prevErr != m.Error || !sameState(prev, cur)
	if m.Error == "" && h.OnChargers != nil && len(cur) > 0 && (first || !sameIDs(prev, cur)) {
		h.OnChargers(cur)
	}
	if changed {
		h.signal()
	}
}

// sameState compares everything but the power, which changes on every poll of
// a charging car.
func sameState(a, b []Charger) bool {
	strip := func(cs []Charger) []Charger {
		out := slices.Clone(cs)
		for i := range out {
			out[i].PowerW = 0
		}
		return out
	}
	return reflect.DeepEqual(strip(a), strip(b))
}

func sameIDs(a, b []Charger) bool {
	return slices.EqualFunc(a, b, func(x, y Charger) bool { return x.ID == y.ID && x.Name == y.Name })
}
