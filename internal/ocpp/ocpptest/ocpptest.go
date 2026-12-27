// Package ocpptest is a fake OCPP 1.6J charge point with one connector, for
// the tests of the central system and the bridges built on it.
package ocpptest

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ChargePoint is the fake. Set the fields before Connect; Set changes the
// behaviour afterwards.
type ChargePoint struct {
	URL       string // up to and including the slash before the id
	ID        string
	Password  string   // sent as Basic auth when set
	Protocols []string // offered subprotocols; nil = ocpp1.6
	Header    http.Header
	TLS       *tls.Config

	Behaviour

	mu       sync.Mutex
	ws       *websocket.Conn
	gone     chan struct{} // closed when the connection ends
	writeMu  sync.Mutex
	statusMu sync.Mutex
	seq      int
	pending  map[string]chan json.RawMessage
	calls    []Call
	plugged  bool
	status   string
	tx       int
	defaultA float64 // the TxDefaultProfile's limit; 0 = none
	txA      float64 // the TxProfile's
	config   map[string]string
}

// Behaviour is how the fake answers.
type Behaviour struct {
	Reject      map[string]string // action → status answered instead of Accepted
	Silent      map[string]bool   // actions never answered
	NoSmart     bool              // no SmartCharging profile
	IgnoreLimit bool              // accepts a limit and keeps charging at full speed
	NeverStarts bool              // accepts a start and does nothing
	CarFull     bool              // the car takes no current: SuspendedEV
	StopReason  string            // of a remote stop; empty = Remote
}

// Call is a request the central system sent.
type Call struct {
	Action  string
	Payload json.RawMessage
}

const MaxA = 16

// Connect opens the connection and starts answering. It does not boot.
func (c *ChargePoint) Connect() error {
	h := c.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	if c.Password != "" {
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.ID+":"+c.Password)))
	}
	protocols := c.Protocols
	if protocols == nil {
		protocols = []string{"ocpp1.6"}
	}
	d := websocket.Dialer{Subprotocols: protocols, HandshakeTimeout: 10 * time.Second, TLSClientConfig: c.TLS}
	ws, res, err := d.Dial(c.URL+c.ID, h)
	if err != nil {
		if res != nil {
			return fmt.Errorf("HTTP %d: %w", res.StatusCode, err)
		}
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ws, c.gone, c.pending = ws, make(chan struct{}), map[string]chan json.RawMessage{}
	if c.status == "" {
		c.status = "Available"
	}
	if c.config == nil {
		c.config = map[string]string{"MeterValueSampleInterval": "60", "MeterValuesSampledData": "Energy.Active.Import.Register",
			"ChargeProfileMaxStackLevel": "8", "ChargingScheduleAllowedChargingRateUnit": "Current,Power"}
	}
	go c.read(ws, c.gone)
	return nil
}

// Set changes the behaviour.
func (c *ChargePoint) Set(f func(*Behaviour)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.Behaviour)
}

// Drop closes the connection without a word. The charge goes on.
func (c *ChargePoint) Drop() {
	c.mu.Lock()
	ws, gone := c.ws, c.gone
	c.mu.Unlock()
	if ws != nil {
		_ = ws.Close()
		<-gone
	}
}

// Gone is closed when the current connection has ended.
func (c *ChargePoint) Gone() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gone
}

// Raw sends a frame as it is.
func (c *ChargePoint) Raw(b []byte) error { return c.write(b) }

// Boot sends a BootNotification and the status, as after power on.
func (c *ChargePoint) Boot() error {
	if _, err := c.Send("BootNotification", map[string]any{"chargePointVendor": "Example", "chargePointModel": "Fake 11"}); err != nil {
		return err
	}
	return c.sendStatus()
}

// Plug connects a car; Unplug takes it away, ending a charge.
func (c *ChargePoint) Plug() error {
	c.mu.Lock()
	c.plugged = true
	c.mu.Unlock()
	return c.SetStatus("Preparing")
}

func (c *ChargePoint) Unplug() error {
	if err := c.Stop("EVDisconnected"); err != nil {
		return err
	}
	c.mu.Lock()
	c.plugged = false
	c.mu.Unlock()
	return c.SetStatus("Available")
}

// Start begins a transaction the way the charger does by itself (plug and
// charge, or a card).
func (c *ChargePoint) Start(idTag string) error {
	b, err := c.Send("StartTransaction", map[string]any{"connectorId": 1, "idTag": idTag, "meterStart": 1000, "timestamp": now()})
	if err != nil {
		return err
	}
	var res struct {
		TransactionID int `json:"transactionId"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return err
	}
	c.mu.Lock()
	c.tx = res.TransactionID
	next := "Charging"
	if c.CarFull {
		next = "SuspendedEV"
	}
	c.mu.Unlock()
	if err := c.SetStatus(next); err != nil {
		return err
	}
	return c.SendMeter()
}

// Stop ends the transaction, if there is one.
func (c *ChargePoint) Stop(reason string) error {
	c.mu.Lock()
	tx := c.tx
	c.tx, c.txA = 0, 0
	if tx != 0 {
		c.status = "Finishing"
	}
	c.mu.Unlock()
	if tx == 0 {
		return nil
	}
	req := map[string]any{"transactionId": tx, "meterStop": 2000, "timestamp": now()}
	if reason != "" {
		req["reason"] = reason
	}
	if _, err := c.Send("StopTransaction", req); err != nil {
		return err
	}
	return c.sendStatus()
}

// SetStatus changes the connector's status and reports it.
func (c *ChargePoint) SetStatus(s string) error {
	c.mu.Lock()
	c.status = s
	c.mu.Unlock()
	return c.sendStatus()
}

func (c *ChargePoint) sendStatus() error {
	// One at a time, so an older status never arrives after a newer one.
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	c.mu.Lock()
	s := c.status
	c.mu.Unlock()
	_, err := c.Send("StatusNotification", map[string]any{"connectorId": 1, "errorCode": "NoError", "status": s, "timestamp": now()})
	return err
}

// Amps is what the car draws per phase now.
func (c *ChargePoint) Amps() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.amps()
}

func (c *ChargePoint) amps() float64 {
	if c.status != "Charging" {
		return 0
	}
	a := float64(MaxA)
	if c.IgnoreLimit {
		return a
	}
	if c.tx != 0 && c.txA > 0 {
		return min(a, c.txA)
	}
	if c.defaultA > 0 {
		return min(a, c.defaultA)
	}
	return a
}

// SendMeter reports the meter.
func (c *ChargePoint) SendMeter() error {
	c.mu.Lock()
	a, tx := c.amps(), c.tx
	c.mu.Unlock()
	samples := []map[string]any{{"value": "1234567", "measurand": "Energy.Active.Import.Register", "unit": "Wh"},
		{"value": fmt.Sprint(a * 3 * 230), "context": "Sample.Periodic", "measurand": "Power.Active.Import", "unit": "W"}}
	for _, p := range []string{"L1", "L2", "L3"} {
		samples = append(samples, map[string]any{"value": fmt.Sprintf("%.2f", a), "measurand": "Current.Import", "phase": p, "unit": "A"},
			map[string]any{"value": "230.10", "measurand": "Voltage", "phase": p, "unit": "V"})
	}
	req := map[string]any{"connectorId": 1, "meterValue": []any{map[string]any{"timestamp": now(), "sampledValue": samples}}}
	if tx != 0 {
		req["transactionId"] = tx
	}
	_, err := c.Send("MeterValues", req)
	return err
}

// Send sends a request and returns the answer.
func (c *ChargePoint) Send(action string, payload any) (json.RawMessage, error) {
	c.mu.Lock()
	c.seq++
	id := fmt.Sprintf("cp-%d", c.seq)
	reply, gone := make(chan json.RawMessage, 1), c.gone
	c.pending[id] = reply
	c.mu.Unlock()
	b, err := json.Marshal([]any{2, id, action, payload})
	if err != nil {
		return nil, err
	}
	if err := c.write(b); err != nil {
		return nil, err
	}
	select {
	case r := <-reply:
		if r == nil {
			return nil, errors.New(action + ": answered with an error")
		}
		return r, nil
	case <-gone:
		return nil, errors.New(action + ": the connection ended")
	case <-time.After(5 * time.Second):
		return nil, errors.New(action + ": no answer")
	}
}

// Calls are the requests of one action so far; all of them for "".
func (c *ChargePoint) Calls(action string) []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(c.calls), func(x Call) bool { return action != "" && x.Action != action })
}

func (c *ChargePoint) write(b []byte) error {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return ws.WriteMessage(websocket.TextMessage, b)
}

func (c *ChargePoint) read(ws *websocket.Conn, gone chan struct{}) {
	defer close(gone)
	for {
		_, b, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var f []json.RawMessage
		var kind int
		var id string
		if json.Unmarshal(b, &f) != nil || len(f) < 3 || json.Unmarshal(f[0], &kind) != nil || json.Unmarshal(f[1], &id) != nil {
			continue
		}
		if kind != 2 {
			c.mu.Lock()
			reply := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if reply != nil {
				if kind == 3 {
					reply <- f[2]
				} else {
					reply <- nil
				}
			}
			continue
		}
		var action string
		_ = json.Unmarshal(f[2], &action)
		c.handle(id, action, f[3])
	}
}

func (c *ChargePoint) handle(id, action string, payload json.RawMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, Call{action, payload})
	if c.Silent[action] {
		return
	}
	var after func()
	res := map[string]any{"status": "Accepted"}
	rejected := c.Reject[action]
	if rejected != "" {
		res["status"] = rejected
	}
	switch action {
	case "RemoteStartTransaction":
		var req struct {
			IDTag string `json:"idTag"`
		}
		_ = json.Unmarshal(payload, &req)
		if rejected == "" && (!c.plugged || c.tx != 0) {
			res["status"], rejected = "Rejected", "Rejected"
		}
		if rejected == "" && !c.NeverStarts {
			after = func() { _ = c.Start(req.IDTag) }
		}
	case "RemoteStopTransaction":
		var req struct {
			TransactionID int `json:"transactionId"`
		}
		_ = json.Unmarshal(payload, &req)
		if rejected == "" && (c.tx == 0 || req.TransactionID != c.tx) {
			res["status"], rejected = "Rejected", "Rejected"
		}
		if rejected == "" {
			reason := c.StopReason
			if reason == "" {
				reason = "Remote"
			}
			after = func() { _ = c.Stop(reason) }
		}
	case "SetChargingProfile":
		var req struct {
			Profile struct {
				Purpose  string `json:"chargingProfilePurpose"`
				Schedule struct {
					Periods []struct {
						Limit float64 `json:"limit"`
					} `json:"chargingSchedulePeriod"`
				} `json:"chargingSchedule"`
			} `json:"csChargingProfiles"`
		}
		_ = json.Unmarshal(payload, &req)
		if c.NoSmart {
			c.answer([]any{4, id, "NotSupported", "", map[string]any{}})
			return
		}
		if rejected == "" && len(req.Profile.Schedule.Periods) > 0 {
			if l := req.Profile.Schedule.Periods[0].Limit; req.Profile.Purpose == "TxProfile" {
				c.txA = l
			} else {
				c.defaultA = l
			}
			if c.status == "SuspendedEVSE" {
				after = func() { _ = c.SetStatus("Charging") }
			}
		}
	case "GetCompositeSchedule":
		limit := c.defaultA
		if limit == 0 {
			limit = MaxA
		}
		res["chargingSchedule"] = map[string]any{"chargingRateUnit": "A",
			"chargingSchedulePeriod": []any{map[string]any{"startPeriod": 0, "limit": limit}}}
	case "GetConfiguration":
		profiles := "Core,RemoteTrigger,SmartCharging"
		if c.NoSmart {
			profiles = "Core,RemoteTrigger"
		}
		keys := []any{map[string]any{"key": "SupportedFeatureProfiles", "readonly": true, "value": profiles}}
		for k, v := range c.config {
			keys = append(keys, map[string]any{"key": k, "readonly": false, "value": v})
		}
		res = map[string]any{"configurationKey": keys}
	case "ChangeConfiguration":
		var req struct{ Key, Value string }
		_ = json.Unmarshal(payload, &req)
		if rejected == "" {
			c.config[req.Key] = req.Value
		}
	case "TriggerMessage":
		if rejected != "" {
			break
		}
		if strings.Contains(string(payload), `"MeterValues"`) {
			after = func() { _ = c.SendMeter() }
		} else {
			after = func() { _ = c.sendStatus() }
		}
	default:
		c.answer([]any{4, id, "NotImplemented", "", map[string]any{}})
		return
	}
	c.answer([]any{3, id, res})
	if after != nil {
		go after()
	}
}

// answer is called with mu held.
func (c *ChargePoint) answer(frame []any) {
	b, _ := json.Marshal(frame)
	ws := c.ws
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		_ = ws.WriteMessage(websocket.TextMessage, b)
	}()
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }
