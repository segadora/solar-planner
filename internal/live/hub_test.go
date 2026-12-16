package live

import (
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"solar-planner/internal/recorder"
)

// record feeds one stream metric the way the upstream read loop does.
func record(h *Hub, name string, v streamValue) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recordLocked(name, v)
}

// The stream speaks canonical metric names; the browser keeps reading the
// topics the pages already use.
func TestRecordMapsCanonicalNamesToTopics(t *testing.T) {
	h := New("127.0.0.1:1")
	record(h, recorder.MetricPV, streamValue{V: 780, U: "W", T: 1700000000000})
	got, ok := h.latest["total/pv_power"]
	if !ok || got.V != 780.0 || got.U != "W" || got.T != 1700000000000 {
		t.Fatalf("total/pv_power = %+v (present %v), want 780 W at 1700000000000", got, ok)
	}
	if _, ok := h.pending["total/pv_power"]; !ok {
		t.Fatal("not queued for the flush")
	}
}

// A raw topic name is already the name the pages use: it passes through as
// itself, so topics a unit starts publishing need no hub change.
func TestRecordPassesRawTopicNamesThrough(t *testing.T) {
	h := New("127.0.0.1:1")
	record(h, "inverter_1/pv_power_1", streamValue{V: 1234, U: "W", T: 1700000000000})
	record(h, "inverter_1/temperature", streamValue{V: 41.5, U: "°C", T: 1700000000000})
	if got, ok := h.latest["inverter_1/pv_power_1"]; !ok || got.V != 1234.0 {
		t.Fatalf("inverter_1/pv_power_1 = %+v (present %v), want 1234", got, ok)
	}
	if got, ok := h.latest["inverter_1/temperature"]; !ok || got.U != "°C" {
		t.Fatalf("inverter_1/temperature = %+v (present %v), want °C units", got, ok)
	}
}

// The battery level tile would render a nonsense number literally, so an
// unusable level is dropped; zero is a real level (empty battery).
func TestRecordGuardsSOC(t *testing.T) {
	h := New("127.0.0.1:1")
	record(h, recorder.MetricSOC, streamValue{V: 150, U: "%", T: 1})
	if _, ok := h.latest[socTotal]; ok {
		t.Fatal("150 % stored as a battery level")
	}
	record(h, recorder.MetricSOC, streamValue{V: 0, U: "%", T: 1})
	if got, ok := h.latest[socTotal]; !ok || got.V != float64(0) {
		t.Fatalf("0 %% = %+v (present %v), want a stored zero", got, ok)
	}
}

func TestRestartClearsCachedValues(t *testing.T) {
	h := New("127.0.0.1:1")
	record(h, recorder.MetricPV, streamValue{V: 780, U: "W", T: 1})
	h.Restart()
	if len(h.latest) != 0 || len(h.pending) != 0 {
		t.Fatalf("Restart kept cached values: %v / %v", h.latest, h.pending)
	}
}

// fakeStream is a stand-in for the recorder's stream endpoint: it serves the
// recorder's message shapes over WebSocket.
type fakeStream struct {
	sent chan []byte // messages pushed to the (single) client
}

func (f *fakeStream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	// Reader: the hub sends nothing; this handles pongs and close.
	conn.SetReadLimit(512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * pingEvery))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(2 * pingEvery)) })
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	for b := range f.sent {
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			return
		}
	}
}

// The hub relays the stream's messages: canonical names become the topics the
// pages read, and a state change is passed through. The first message is the
// hub's own snapshot (taken before the upstream connected); values arrive
// with the next flush tick.
func TestSessionRelaysTheStream(t *testing.T) {
	f := &fakeStream{sent: make(chan []byte, 8)}
	srv := &http.Server{Addr: "127.0.0.1:0", Handler: f}
	ln := listen(t, srv)
	defer func() { _ = srv.Close() }()

	h := New(ln.Addr().String())
	defer func() {
		h.mu.Lock()
		h.stopLocked()
		h.mu.Unlock()
	}()
	c := &client{send: make(chan []byte, sendBuffer)}
	h.add(c)

	f.sent <- mustJSON(t, streamMessage{Type: "snapshot", State: "live", Metrics: map[string]streamValue{
		recorder.MetricPV: {V: 780, U: "W", T: 1700000000000},
	}})
	f.sent <- mustJSON(t, streamMessage{Type: "metrics", Metrics: map[string]streamValue{
		recorder.MetricLoad: {V: 1200, U: "W", T: 1700000001000},
	}})
	f.sent <- mustJSON(t, streamMessage{Type: "state", State: "error", Error: "feed stalled"})

	// The hub's own snapshot, before the upstream connected.
	var snap message
	if err := json.Unmarshal(<-c.send, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Type != "snapshot" || snap.State != "connecting" {
		t.Fatalf("hub snapshot = %+v, want connecting", snap)
	}
	// The stream's state is passed through at once; its values wait for the
	// flush tick, so state and metrics can interleave. Read until all three
	// have arrived.
	sawPV, sawLoad, sawError := false, false, false
	for i := 0; i < 20 && (!sawPV || !sawLoad || !sawError); i++ {
		var m message
		if err := json.Unmarshal(<-c.send, &m); err != nil {
			t.Fatal(err)
		}
		switch m.Type {
		case "state":
			if m.State == "error" && m.Error == "feed stalled" {
				sawError = true
			}
		case "metrics":
			if got, ok := m.Metrics["total/pv_power"]; ok && got.V == 780.0 {
				sawPV = true
			}
			if got, ok := m.Metrics["total/load_power"]; ok && got.V == 1200.0 {
				sawLoad = true
			}
		}
	}
	if !sawPV || !sawLoad || !sawError {
		t.Fatalf("stream relay incomplete: pv %v, load %v, error %v", sawPV, sawLoad, sawError)
	}
}

// mustJSON marshals m, failing the test instead of writing a broken message.
func mustJSON(t *testing.T, m any) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// listen starts srv on a loopback port and returns its address.
func listen(t *testing.T, srv *http.Server) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	return ln
}

// A listener (the MQTT bridge) opens the upstream without any page, gets the
// flushed values, and leaves the upstream to the idle timer when it stops.
func TestListenKeepsUpstreamAndGetsValues(t *testing.T) {
	f := &fakeStream{sent: make(chan []byte, 8)}
	srv := &http.Server{Addr: "127.0.0.1:0", Handler: f}
	ln := listen(t, srv)
	defer func() { _ = srv.Close() }()

	h := New(ln.Addr().String())
	got := make(chan map[string]Metric, 4)
	stop := h.Listen(func(m map[string]Metric) { got <- m })
	h.mu.Lock()
	running := h.cancel != nil
	h.mu.Unlock()
	if !running {
		t.Fatal("Listen did not start the upstream")
	}
	f.sent <- mustJSON(t, streamMessage{Type: "metrics", Metrics: map[string]streamValue{
		recorder.MetricPV: {V: 780, U: "W", T: 1700000000000},
	}})
	select {
	case m := <-got:
		if v := m["total/pv_power"]; v.V != 780.0 {
			t.Fatalf("batch = %+v, want total/pv_power 780", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no batch reached the listener")
	}
	stop()
	stop() // idempotent
	h.mu.Lock()
	idle := h.idle != nil
	h.stopLocked()
	h.mu.Unlock()
	if !idle {
		t.Fatal("the last listener leaving did not arm the idle close")
	}
}
