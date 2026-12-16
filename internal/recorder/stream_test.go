package recorder

import (
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The stream feeds a client: a snapshot of everything so far on connect, then
// readings and phase changes as they happen.
func TestStreamFeedsAClient(t *testing.T) {
	s := NewStream()
	srv := &http.Server{Handler: s}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	url := "ws://" + ln.Addr().String() + "/live"

	// Values and a phase before the client connects: the snapshot carries them.
	s.Readings(Reading{At: time.UnixMilli(1700000000000), Values: map[string]float64{MetricPV: 780}})
	s.Status(PhaseRunning, "")

	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	read := func() streamMessage {
		t.Helper()
		var m streamMessage
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	snap := read()
	if snap.Type != "snapshot" || snap.State != "live" {
		t.Fatalf("snapshot = %+v, want type snapshot, state live", snap)
	}
	if got, ok := snap.Metrics[MetricPV]; !ok || got.V != 780 || got.U != "W" || got.T != 1700000000000 {
		t.Fatalf("snapshot pv = %+v (present %v), want 780 W at 1700000000000", got, ok)
	}

	// A new reading is pushed at once (readings are at most 1 Hz).
	s.Readings(Reading{At: time.UnixMilli(1700000001000), Values: map[string]float64{MetricPV: 900, MetricSOC: 45}})
	m := read()
	if m.Type != "metrics" {
		t.Fatalf("update = %+v, want type metrics", m)
	}
	if got, ok := m.Metrics[MetricPV]; !ok || got.V != 900 {
		t.Fatalf("update pv = %+v (present %v), want 900", got, ok)
	}
	if got, ok := m.Metrics[MetricSOC]; !ok || got.U != "%" {
		t.Fatalf("update soc = %+v (present %v), want %% units", got, ok)
	}

	// A phase change is pushed as state.
	s.Status(PhaseError, "the feed died")
	st := read()
	if st.Type != "state" || st.State != "error" || st.Error != "the feed died" {
		t.Fatalf("state = %+v, want error/the feed died", st)
	}

	// A second client gets the full snapshot, including the new values.
	conn2, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn2.Close() }()
	var snap2 streamMessage
	if err := conn2.ReadJSON(&snap2); err != nil {
		t.Fatal(err)
	}
	if snap2.State != "error" || snap2.Metrics[MetricPV].V != 900 {
		t.Fatalf("second snapshot = %+v, want state error and pv 900", snap2)
	}
}

// A phase the stream has already reported is not sent again.
func TestStreamStateOnlyOnChange(t *testing.T) {
	s := NewStream()
	s.Status(PhaseRunning, "")
	s.Status(PhaseRunning, "")
	b, err := json.Marshal(s.state)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"live"` {
		t.Fatalf("state = %s, want live", b)
	}
}

// metricUnit is the unit of a recorded metric: canonical names are fixed, and
// a raw topic's family lives in its suffix.
func TestMetricUnit(t *testing.T) {
	for name, want := range map[string]string{
		MetricPV:                       "W",
		MetricSOC:                      "%",
		"inverter_1/pv_voltage_1":      "V",
		"inverter_1/pv_current_1":      "A",
		"inverter_1/pv_power_1":        "W",
		"inverter_1/temperature":       "°C",
		"total/battery_temperature":    "°C",
		"inverter_1/grid_frequency":    "Hz",
		"total/battery_capacity":       "Ah",
		"total/pv_energy":              "kWh",
		"inverter_1/load_percentage":   "%",
		"inverter_1/export_power_rate": "%",
	} {
		if got := metricUnit(name); got != want {
			t.Errorf("metricUnit(%q) = %q, want %q", name, got, want)
		}
	}
}

// stateOf maps the source phases to the browser's live states.
func TestStreamStateOf(t *testing.T) {
	for phase, want := range map[string]string{
		PhaseRunning: "live",
		PhaseStalled: "connecting",
		PhaseWaiting: "off",
		PhaseError:   "error",
	} {
		if got := stateOf(phase); got != want {
			t.Errorf("stateOf(%q) = %q, want %q", phase, got, want)
		}
	}
}
