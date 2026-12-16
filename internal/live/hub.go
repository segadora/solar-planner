// Package live relays live metrics to the browser.
//
// The live values come from the recorder (its stream endpoint): the recorder
// is the only process that talks to the inverter, and the hub is its one
// client — connected only while at least one page is open. It remembers the
// latest value per topic and fans changes out to the browsers over our own
// WebSocket at /live.
//
// Messages to the browser (JSON):
//
//	{"type":"snapshot","state":"live","metrics":{"total/pv_power":{"v":780,"u":"W","t":1700000000000}}}
//	{"type":"metrics","metrics":{...changed topics...}}
//	{"type":"state","state":"connecting"|"live"|"error","error":"..."}
package live

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"solar-planner/internal/recorder"
)

const (
	flushEvery  = time.Second      // batch stream updates
	idleTimeout = 30 * time.Second // keep the stream open after the last page closes (reloads)
	minBackoff  = 2 * time.Second
	maxBackoff  = time.Minute
	writeWait   = 10 * time.Second
	pingEvery   = 30 * time.Second
	sendBuffer  = 64 // messages queued per browser before it's dropped as too slow
)

// socTotal is the topic the pages read the battery level from (solar.TopicSOC).
const socTotal = "total/battery_state_of_charge"

// Metric is one value as sent to the browser.
type Metric struct {
	V any    `json:"v"`
	U string `json:"u,omitempty"`
	T int64  `json:"t"` // unix ms when received
}

type message struct {
	Type    string            `json:"type"`
	State   string            `json:"state,omitempty"`
	Error   string            `json:"error,omitempty"`
	Metrics map[string]Metric `json:"metrics,omitempty"`
}

type client struct{ send chan []byte }

type Hub struct {
	addr string // the recorder stream: ws://host:port/live

	mu      sync.Mutex
	clients map[*client]struct{}
	// listeners get every flushed batch, like a browser, and keep the
	// upstream open while registered (the MQTT bridge); see Listen.
	listeners map[int]func(map[string]Metric)
	nextID    int
	latest    map[string]Metric
	pending   map[string]Metric
	state     string
	errMsg    string
	gen       int                // bumped on every upstream (re)start; stale goroutines check it
	cancel    context.CancelFunc // non-nil while the upstream runs
	idle      *time.Timer
}

func New(addr string) *Hub {
	return &Hub{addr: addr, clients: map[*client]struct{}{}, listeners: map[int]func(map[string]Metric){}, latest: map[string]Metric{}, pending: map[string]Metric{}, state: "connecting"}
}

// Restart reconnects upstream with the current address (after Connections
// changed: the recorder switches source on its own, the hub drops its cached
// values and reconnects).
func (h *Hub) Restart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.latest, h.pending = map[string]Metric{}, map[string]Metric{}
	if h.cancel == nil {
		return
	}
	h.stopLocked()
	if h.viewersLocked() > 0 {
		h.startLocked()
	}
}

// viewersLocked is the number of browsers and listeners: the upstream runs
// while there is at least one.
func (h *Hub) viewersLocked() int { return len(h.clients) + len(h.listeners) }

// Listen registers fn for every batch of changed values (at most one per
// second) and keeps the upstream open until stop is called, the way an open
// page does. fn first gets the values already known. It runs outside the
// hub's lock and must not keep or change the map, nor block for long.
func (h *Hub) Listen(fn func(map[string]Metric)) (stop func()) {
	h.mu.Lock()
	id := h.nextID
	h.nextID++
	h.listeners[id] = fn
	h.wakeLocked()
	snap := make(map[string]Metric, len(h.latest))
	for k, v := range h.latest {
		snap[k] = v
	}
	h.mu.Unlock()
	if len(snap) > 0 {
		fn(snap)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.listeners, id)
			h.idleLocked()
		})
	}
}

// wakeLocked cancels a pending idle close and starts the upstream if it is
// not running.
func (h *Hub) wakeLocked() {
	if h.idle != nil {
		h.idle.Stop()
		h.idle = nil
	}
	if h.cancel == nil {
		h.state, h.errMsg = "connecting", ""
		h.startLocked()
	}
}

// idleLocked closes the upstream idleTimeout after the last viewer left.
func (h *Hub) idleLocked() {
	if h.viewersLocked() == 0 && h.cancel != nil && h.idle == nil {
		h.idle = time.AfterFunc(idleTimeout, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.idle = nil
			if h.viewersLocked() == 0 {
				h.stopLocked()
				log.Print("live: no viewers, upstream closed")
			}
		})
	}
}

func (h *Hub) startLocked() {
	h.gen++
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go h.upstream(ctx, h.gen)
	go h.flushLoop(ctx, h.gen)
}

func (h *Hub) stopLocked() {
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
		h.gen++
	}
}

func (h *Hub) add(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[c] = struct{}{}
	h.wakeLocked()
	snap := message{Type: "snapshot", State: h.state, Error: h.errMsg, Metrics: h.latest}
	b, _ := json.Marshal(snap)
	c.send <- b // fresh buffer, never blocks
}

func (h *Hub) remove(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(c)
}

func (h *Hub) removeLocked(c *client) {
	if _, ok := h.clients[c]; !ok {
		return
	}
	delete(h.clients, c)
	close(c.send)
	h.idleLocked()
}

func (h *Hub) broadcastLocked(m message) {
	b, err := json.Marshal(m)
	if err != nil {
		log.Printf("live: %v", err)
		return
	}
	for c := range h.clients {
		select {
		case c.send <- b:
		default: // too slow; it reconnects and gets a snapshot
			h.removeLocked(c)
		}
	}
}

func (h *Hub) setState(gen int, state, errMsg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if gen != h.gen {
		return
	}
	h.setStateLocked(state, errMsg)
}

// setStateLocked is called with mu held; it only broadcasts a change.
func (h *Hub) setStateLocked(state, errMsg string) {
	if state == h.state && errMsg == h.errMsg {
		return
	}
	h.state, h.errMsg = state, errMsg
	h.broadcastLocked(message{Type: "state", State: state, Error: errMsg})
}

func (h *Hub) upstream(ctx context.Context, gen int) {
	backoff := minBackoff
	for ctx.Err() == nil {
		h.setState(gen, "connecting", "")
		start := time.Now()
		err := h.session(ctx, gen)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = minBackoff
		}
		log.Printf("live: upstream: %v (retry in %s)", err, backoff)
		h.setState(gen, "error", fmt.Sprintf("%v (retrying in %s)", err, backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// session runs one upstream connection (the recorder's stream) until it
// fails or ctx is done.
func (h *Hub) session(ctx context.Context, gen int) error {
	url := "ws://" + h.addr + "/live"
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		_ = conn.Close()
	}()
	// The stream pings every streamPingEvery; this client only reads. The
	// ping, not a pong, is what proves the stream is alive: refresh the read
	// deadline on it, and answer with a pong so the recorder's own read
	// deadline stays open too.
	conn.SetReadLimit(1 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(2 * pingEvery))
	conn.SetPingHandler(func(data string) error {
		if err := conn.SetReadDeadline(time.Now().Add(2 * pingEvery)); err != nil {
			return err
		}
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
		if err == websocket.ErrCloseSent {
			return nil
		}
		return err
	})
	var msg streamMessage
	for {
		if err := conn.ReadJSON(&msg); err != nil {
			return err
		}
		h.mu.Lock()
		if gen != h.gen {
			h.mu.Unlock()
			return nil
		}
		switch msg.Type {
		case "state":
			h.setStateLocked(msg.State, msg.Error)
		case "snapshot", "metrics":
			// A snapshot carries the stream's current state as well.
			if msg.State != "" {
				h.setStateLocked(msg.State, msg.Error)
			}
			for name, m := range msg.Metrics {
				h.recordLocked(name, m)
			}
		}
		h.mu.Unlock()
	}
}

// streamMessage is one message from the recorder's stream.
type streamMessage struct {
	Type    string                 `json:"type"`
	State   string                 `json:"state,omitempty"`
	Error   string                 `json:"error,omitempty"`
	Metrics map[string]streamValue `json:"metrics,omitempty"`
}

// streamValue is one metric as the recorder stream sends it: the canonical
// metric name is the map key.
type streamValue struct {
	V float64 `json:"v"`
	U string  `json:"u"`
	T int64   `json:"t"`
}

// recordLocked is called with mu held for every metric the stream sends.
// The recorder emits two shapes: the topic names (everything
// it publishes, e.g. inverter_1/pv_power_1) and the five canonical planner
// names (pv_w…). The canonical ones are mapped to the topic the pages read
// (soc_pct may come from the inverter's own topic); a raw topic name is
// already the name the pages use, so it passes through as-is — new topics a
// source starts publishing show up without a hub change.
func (h *Hub) recordLocked(name string, m streamValue) {
	topic, ok := recorder.MetricTopic(name)
	if !ok {
		topic = name
	}
	if topic == socTotal {
		// The stream only carries usable levels (the source validates), but
		// defend the page anyway: a bad number would blank the SOC tile.
		if m.V < 0 || m.V > 100 {
			return
		}
	}
	v := Metric{V: m.V, U: m.U, T: m.T}
	h.latest[topic], h.pending[topic] = v, v
}

func (h *Hub) flushLoop(ctx context.Context, gen int) {
	t := time.NewTicker(flushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.mu.Lock()
		var batch map[string]Metric
		var ls []func(map[string]Metric)
		if gen == h.gen && len(h.pending) > 0 {
			h.broadcastLocked(message{Type: "metrics", Metrics: h.pending})
			batch = h.pending
			h.pending = map[string]Metric{}
			for _, fn := range h.listeners {
				ls = append(ls, fn)
			}
		}
		h.mu.Unlock()
		for _, fn := range ls {
			fn(batch)
		}
	}
}

// The default origin check only accepts pages from this server (no
// cross-site WebSocket hijacking).
var upgrader = websocket.Upgrader{ReadBufferSize: 1024, WriteBufferSize: 4096}

// ServeHTTP is the /live WebSocket endpoint.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already replied
	}
	c := &client{send: make(chan []byte, sendBuffer)}
	h.add(c)

	go func() { // writer
		ping := time.NewTicker(pingEvery)
		defer func() { ping.Stop(); _ = conn.Close() }()
		for {
			select {
			case b, ok := <-c.send:
				_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
				if !ok {
					_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "too slow"))
					return
				}
				if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
					h.remove(c)
					return
				}
			case <-ping.C:
				_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					h.remove(c)
					return
				}
			}
		}
	}()

	// Reader: the browser sends nothing; this handles pongs and close.
	conn.SetReadLimit(512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * pingEvery))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(2 * pingEvery)) })
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	h.remove(c)
}
