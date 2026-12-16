package recorder

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Stream serves the recorder's live readings to a local WebSocket client (the
// web server's live hub), so the pages get live values without the web
// process talking to the inverter: the recorder is the only process that
// owns that connection.
//
// The recorder feeds it through two taps (set on the Recorder): Readings for
// every sample and Status for every source phase change. Values are the
// canonical metric names (pv_w, load_w, grid_w, battery_w, soc_pct), in W and
// %; a metric without a topic of its own is sent too and the client decides
// what to do with it.
//
// Messages (JSON):
//
//	{"type":"snapshot","state":"live","metrics":{"pv_w":{"v":780,"u":"W","t":1700000000000}}}
//	{"type":"metrics","metrics":{...changed metrics...}}
//	{"type":"state","state":"live"|"connecting"|"off"|"error","error":"..."}
//
// The state mirrors the source's phase: running is live, waiting (nothing
// configured yet) is off, a stalled feed is connecting, a failed source is
// error with its message.

type streamMetric struct {
	V float64 `json:"v"`
	U string  `json:"u"`
	T int64   `json:"t"` // unix ms when the value was measured
}

type streamMessage struct {
	Type    string                  `json:"type"`
	State   string                  `json:"state,omitempty"`
	Error   string                  `json:"error,omitempty"`
	Metrics map[string]streamMetric `json:"metrics,omitempty"`
}

// metricUnit is the unit of a recorded metric. The canonical metrics have
// fixed units; the raw topic names carry their family in the suffix (power,
// voltage, current, temperature, frequency…), which covers everything the
// unit publishes without a per-topic table.
func metricUnit(name string) string {
	switch name {
	case MetricSOC:
		return "%"
	case MetricPV, MetricLoad, MetricGrid, MetricBattery:
		return "W"
	}
	switch {
	case strings.Contains(name, "voltage"):
		return "V"
	case strings.Contains(name, "current"):
		return "A"
	case strings.Contains(name, "temperature"):
		return "°C"
	case strings.Contains(name, "frequency"):
		return "Hz"
	case strings.Contains(name, "energy"):
		return "kWh"
	case strings.Contains(name, "capacity"):
		return "Ah"
	case strings.Contains(name, "state_of_charge"),
		strings.Contains(name, "state_of_health"),
		strings.Contains(name, "percentage"),
		strings.Contains(name, "_rate"),
		strings.Contains(name, "stop_charge"),
		strings.Contains(name, "charge_rate"):
		return "%"
	case strings.Contains(name, "power"):
		return "W"
	}
	return ""
}

// MetricUnit is the unit of a recorded metric or topic name, as the stream
// reports it (W, V, A, %, °C, Hz). Readers of stored series that never saw a
// live value use it to label theirs.
func MetricUnit(name string) string { return metricUnit(name) }

// stateOf maps a source phase to a browser live state.
func stateOf(phase string) string {
	switch phase {
	case PhaseRunning:
		return "live"
	case PhaseStalled:
		return "connecting"
	case PhaseWaiting:
		return "off"
	default:
		return "error"
	}
}

type streamClient struct{ send chan []byte }

const (
	streamSendBuffer = 64
	streamWriteWait  = 10 * time.Second
	streamPingEvery  = 30 * time.Second
)

// Stream is the recorder's live feed.
type Stream struct {
	mu      sync.Mutex
	latest  map[string]streamMetric
	pending map[string]streamMetric
	state   string
	errMsg  string
	clients map[*streamClient]struct{}
}

// NewStream returns a stream whose state is connecting until the first
// status arrives.
func NewStream() *Stream {
	return &Stream{
		latest:  map[string]streamMetric{},
		pending: map[string]streamMetric{},
		state:   "connecting",
		clients: map[*streamClient]struct{}{},
	}
}

// Readings is the Recorder's Tap: every sample's values become the metrics'
// latest values, queued for the clients. Readings arrive at up to 1 Hz, so
// each one is pushed at once; a reading without a measurable time (zero) is
// stamped with now.
func (s *Stream) Readings(rd Reading) {
	at := rd.MeasuredAt
	if at.IsZero() {
		at = rd.At
	}
	if at.IsZero() {
		at = time.Now()
	}
	t := at.UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	for m, v := range rd.Values {
		sm := streamMetric{V: v, U: metricUnit(m), T: t}
		s.latest[m], s.pending[m] = sm, sm
	}
	s.broadcast(streamMessage{Type: "metrics", Metrics: s.pending})
	s.pending = map[string]streamMetric{}
}

// Status is the Recorder's StatusTap: a phase change is pushed as state. The
// state only changes what differs, like the web hub does.
func (s *Stream) Status(phase, errText string) {
	state, errMsg := stateOf(phase), errText
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == s.state && errMsg == s.errMsg {
		return
	}
	s.state, s.errMsg = state, errMsg
	s.broadcast(streamMessage{Type: "state", State: state, Error: errMsg})
}

// broadcastLocked sends m to every client, dropping the ones too slow to keep
// up (they reconnect and get a snapshot).
func (s *Stream) broadcast(m streamMessage) {
	b, err := json.Marshal(m)
	if err != nil {
		log.Printf("recorder stream: %v", err)
		return
	}
	for c := range s.clients {
		select {
		case c.send <- b:
		default:
			s.removeLocked(c)
		}
	}
}

func (s *Stream) removeLocked(c *streamClient) {
	if _, ok := s.clients[c]; !ok {
		return
	}
	delete(s.clients, c)
	close(c.send)
}

// streamUpgrader is the recorder stream's WebSocket upgrade; the default
// origin check keeps the endpoint local (the stream is unauthenticated, it is
// only reachable on the recorder's own network).
var streamUpgrader = websocket.Upgrader{ReadBufferSize: 1024, WriteBufferSize: 4096}

// ServeHTTP is the stream's WebSocket endpoint.
func (s *Stream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := streamUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already replied
	}
	c := &streamClient{send: make(chan []byte, streamSendBuffer)}
	s.mu.Lock()
	s.clients[c] = struct{}{}
	snap := streamMessage{Type: "snapshot", State: s.state, Error: s.errMsg, Metrics: s.latest}
	b, _ := json.Marshal(snap)
	c.send <- b // fresh buffer, never blocks
	s.mu.Unlock()

	go func() { // writer
		ping := time.NewTicker(streamPingEvery)
		defer func() { ping.Stop(); _ = conn.Close() }()
		for {
			select {
			case b, ok := <-c.send:
				_ = conn.SetWriteDeadline(time.Now().Add(streamWriteWait))
				if !ok {
					_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "too slow"))
					return
				}
				if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
					s.mu.Lock()
					s.removeLocked(c)
					s.mu.Unlock()
					return
				}
			case <-ping.C:
				_ = conn.SetWriteDeadline(time.Now().Add(streamWriteWait))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					s.mu.Lock()
					s.removeLocked(c)
					s.mu.Unlock()
					return
				}
			}
		}
	}()

	// Reader: the client sends nothing; this handles pongs and close.
	conn.SetReadLimit(512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * streamPingEvery))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(2 * streamPingEvery)) })
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	s.mu.Lock()
	s.removeLocked(c)
	s.mu.Unlock()
}
