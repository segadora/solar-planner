package ocpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"solar-planner/internal/charger"
)

// connector is the one this package controls: a wall box has one.
const connector = 1

// The connector statuses of OCPP 1.6.
const (
	available     = "Available"
	preparing     = "Preparing"
	charging      = "Charging"
	suspendedEVSE = "SuspendedEVSE" // the charger offers no current
	suspendedEV   = "SuspendedEV"   // the car takes none
	finishing     = "Finishing"
)

// How the last transaction ended, while its car is still plugged in.
type ending int

const (
	endUnknown ending = iota
	endPaused         // by this side, or by a fault: it may start again
	endByUser         // the stop button or a card: it is left alone
)

const accepted = "Accepted"

// The charging profiles set here; the same ids replace the earlier ones.
const (
	defaultProfileID = 1
	txProfileID      = 2
)

// nominalVolts is assumed where a reading has no voltage.
const nominalVolts = 230

// station is one charge point: what it last said, across its connections.
type station struct {
	opts *Options
	t    *timings
	id   string // the OCPP identity: may be a secret, never logged whole
	key  string // the id solar-planner knows it by
	name string

	// limitMu keeps the steps of one limit together.
	limitMu sync.Mutex

	mu       sync.Mutex
	changed  chan struct{} // closed and replaced on every change
	notify   func()        // tells the bridge that view changed
	c        *conn         // nil while disconnected
	claiming bool          // a new connection is being decided on
	offSince time.Time
	status   string // "" until the charger reports it
	fault    string
	booted   bool // since then no status that says what became of the transaction
	tx       int  // the open transaction; 0 = none, or not known
	stopped  int  // the last ended one: its late readings don't revive it
	stopping bool // this side asked for the stop
	end      ending
	meters   int // readings so far
	powerW   float64
	amps     float64 // the highest phase's
	noSmart  bool    // the charger has no SmartCharging
	stack    int
	limitA   int  // the limit in effect; 0 = not known
	limitSet bool // it was set here, not read from the charger
}

// update runs f with the lock and wakes everyone waiting for a change.
func (s *station) update(f func()) {
	s.mu.Lock()
	before, was := s.view(), s.c != nil && s.status != ""
	f()
	after, is := s.view(), s.c != nil && s.status != ""
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	if was != is || before.OperatingMode != after.OperatingMode || *orFalse(before.Paused) != *orFalse(after.Paused) ||
		(before.Speed == nil) != (after.Speed == nil) || before.Speed != nil && *before.Speed != *after.Speed {
		s.notify()
	}
}

func orFalse(b *bool) *bool {
	if b == nil {
		return new(bool)
	}
	return b
}

// wait waits until ok (called with the lock) or the end of ctx.
func (s *station) wait(ctx context.Context, ok func() bool) bool {
	for {
		s.mu.Lock()
		done, changed := ok(), s.changed
		s.mu.Unlock()
		if done {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// view is the station as solar-planner sees it. Called with the lock.
func (s *station) view() charger.Charger {
	c := charger.Charger{ID: s.key, Name: s.name, IsOnline: s.c != nil}
	paused := false
	switch s.status {
	case available:
		c.OperatingMode = charger.ModeDisconnected
	case preparing:
		c.OperatingMode = charger.ModeRequesting
		if s.end == endByUser {
			c.OperatingMode = charger.ModeFinished
		}
		paused = s.end == endPaused
	case charging:
		c.OperatingMode, c.PowerW = charger.ModeCharging, s.powerW
	case suspendedEV:
		c.OperatingMode = charger.ModeFinished
	case suspendedEVSE:
		c.OperatingMode, paused = charger.ModeFinished, true
	case finishing:
		// After a restart of the bridge nobody knows who stopped the
		// charge. A pause that is never resumed leaves a car empty, so it
		// counts as one.
		c.OperatingMode, paused = charger.ModeFinished, s.end != endByUser
	default:
		return c // Faulted, Unavailable, Reserved: unknown
	}
	c.Paused = &paused
	if !s.noSmart && !s.opts.ReadOnly {
		c.Speed = &charger.Speed{MinA: s.opts.MinA, MaxA: s.opts.MaxA, LimitA: s.limitA}
	}
	return c
}

// ---- what the charger says ----

// flexString is a JSON string, or the number some chargers send instead.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) != nil {
		s = string(b)
	}
	*f = flexString(strings.TrimSpace(s))
	return nil
}

type sample struct {
	Value     flexString `json:"value"`
	Context   string     `json:"context"`
	Measurand string     `json:"measurand"`
	Phase     string     `json:"phase"`
	Unit      string     `json:"unit"`
}

type idTagInfo struct {
	Status string `json:"status"`
}

func (s *station) tagInfo(tag string) idTagInfo {
	if len(s.opts.Cards) == 0 || tag == s.opts.IDTag || slices.Contains(s.opts.Cards, tag) {
		return idTagInfo{accepted}
	}
	return idTagInfo{"Invalid"}
}

// request answers one request from the charger.
func (s *station) request(c *conn, action string, payload json.RawMessage) (any, *CallError) {
	read := func(v any) *CallError {
		if json.Unmarshal(payload, v) != nil {
			return &CallError{"FormationViolation", "unreadable payload"}
		}
		return nil
	}
	none := struct{}{}
	switch action {
	case "BootNotification":
		var req struct {
			Vendor   string `json:"chargePointVendor"`
			Model    string `json:"chargePointModel"`
			Firmware string `json:"firmwareVersion"`
		}
		if err := read(&req); err != nil {
			return nil, err
		}
		log.Printf("%s: started: %s %s, firmware %s", s.name, clip(req.Vendor), clip(req.Model), clip(req.Firmware))
		s.update(func() { s.booted = true })
		return map[string]any{"status": accepted, "currentTime": timestamp(time.Now()), "interval": int(heartbeat.Seconds())}, nil

	case "Heartbeat":
		return map[string]any{"currentTime": timestamp(time.Now())}, nil

	case "Authorize":
		var req struct {
			IDTag string `json:"idTag"`
		}
		if err := read(&req); err != nil {
			return nil, err
		}
		return map[string]any{"idTagInfo": s.tagInfo(req.IDTag)}, nil

	case "StatusNotification":
		var req struct {
			Connector int    `json:"connectorId"`
			Status    string `json:"status"`
			ErrorCode string `json:"errorCode"`
		}
		if err := read(&req); err != nil {
			return nil, err
		}
		if req.Connector == connector {
			s.setStatus(clip(req.Status), clip(req.ErrorCode))
		}
		return none, nil

	case "StartTransaction":
		var req struct {
			Connector int    `json:"connectorId"`
			IDTag     string `json:"idTag"`
		}
		if err := read(&req); err != nil {
			return nil, err
		}
		tx := nextTransaction()
		limited := false
		if req.Connector == connector {
			s.update(func() {
				s.tx, s.stopping, s.booted, s.end = tx, false, false, endUnknown
				limited = s.limitSet
			})
			log.Printf("%s: transaction %d started", s.name, tx)
		}
		if limited {
			// Chargers that ignore the default profile need one for the
			// transaction itself.
			go s.repeatLimit(c)
		}
		return map[string]any{"transactionId": tx, "idTagInfo": s.tagInfo(req.IDTag)}, nil

	case "StopTransaction":
		var req struct {
			ID     int    `json:"transactionId"`
			Reason string `json:"reason"`
		}
		if err := read(&req); err != nil {
			return nil, err
		}
		s.stopTransaction(req.ID, req.Reason)
		return map[string]any{"idTagInfo": idTagInfo{accepted}}, nil

	case "MeterValues":
		var req struct {
			Connector int `json:"connectorId"`
			ID        int `json:"transactionId"`
			Values    []struct {
				Samples []sample `json:"sampledValue"`
			} `json:"meterValue"`
		}
		if err := read(&req); err != nil {
			return nil, err
		}
		if req.Connector == connector {
			for _, v := range req.Values {
				s.meter(req.ID, v.Samples)
			}
		}
		return none, nil

	case "DataTransfer":
		return map[string]any{"status": "UnknownVendorId"}, nil

	case "FirmwareStatusNotification", "DiagnosticsStatusNotification":
		return none, nil
	}
	return nil, &CallError{"NotImplemented", ""}
}

func (s *station) setStatus(status, fault string) {
	s.update(func() {
		if status != s.status {
			log.Printf("%s: %s", s.name, status)
		}
		s.status, s.fault = status, fault
		switch status {
		case available:
			s.endTransaction()
			s.end = endUnknown
		case finishing:
			s.endTransaction()
		case preparing:
			// A transaction doesn't survive a restart of the charger, but
			// some also boot after a mere reconnect: the status decides.
			if s.booted {
				s.endTransaction()
			}
		}
		s.booted = false
		if status != charging {
			s.powerW, s.amps = 0, 0
		}
	})
}

// endTransaction is called with the lock.
func (s *station) endTransaction() {
	if s.tx != 0 {
		s.stopped, s.tx = s.tx, 0
	}
	if s.stopping {
		s.end, s.stopping = endPaused, false
	}
	s.powerW, s.amps = 0, 0
}

func (s *station) stopTransaction(id int, reason string) {
	s.update(func() {
		// One queued while the charger was offline can be an older one.
		if s.tx != 0 && id != s.tx && id > 0 {
			return
		}
		log.Printf("%s: transaction %d stopped (%s)", s.name, id, clip(reason))
		ours := s.stopping || s.end == endPaused && id == s.stopped
		s.endTransaction()
		if s.status == charging || s.status == suspendedEV || s.status == suspendedEVSE {
			s.status = finishing // the status that says so comes after this, or never
		}
		if id > 0 {
			s.stopped = id
		}
		switch {
		case ours:
			s.end = endPaused
		case reason == "" || reason == "Local" || reason == "DeAuthorized":
			s.end = endByUser // no reason means Local
		default:
			s.end = endPaused // a power cut, a fault, a reboot, another backend
		}
	})
}

// meter takes one reading. The charger's own clock is not trusted, so a
// reading counts as new when it arrives.
func (s *station) meter(tx int, samples []sample) {
	var power, phasePower, amps, watts float64
	var hasPower, hasPhase, hasAmps bool
	volts, current := map[string]float64{}, map[string]float64{}
	for _, m := range samples {
		if strings.HasPrefix(m.Context, "Transaction.") {
			continue // the reading at the start or the end, not now
		}
		v, err := strconv.ParseFloat(string(m.Value), 64)
		if err != nil || math.IsNaN(v) || v < 0 || v > 1e6 {
			continue
		}
		if m.Unit == "kW" {
			v *= 1000
		}
		phase := strings.TrimSuffix(m.Phase, "-N")
		switch m.Measurand {
		case "Power.Active.Import":
			if phase == "" {
				power, hasPower = v, true
			} else {
				phasePower, hasPhase = phasePower+v, true
			}
		case "Current.Import":
			if phase != "N" {
				current[phase], amps, hasAmps = v, max(amps, v), true
			}
		case "Voltage":
			volts[phase] = v
		}
	}
	for phase, a := range current {
		v := volts[phase]
		if v < 100 || v > 300 { // none, or between phases
			v = nominalVolts
		}
		watts += a * v
	}
	switch {
	case hasPower:
	case hasPhase:
		power = phasePower
	default:
		power = watts
	}
	s.update(func() {
		// After a restart of the bridge the readings bring the transaction.
		if tx > 0 && s.tx == 0 && tx != s.stopped && (s.status == "" || s.status == charging || s.status == suspendedEV || s.status == suspendedEVSE) {
			s.tx = tx
			log.Printf("%s: transaction %d goes on", s.name, tx)
		}
		if !hasPower && !hasPhase && !hasAmps {
			return
		}
		if !hasAmps {
			// The least it can be: a car on one phase draws three times it.
			amps = power / (3 * nominalVolts)
		}
		if s.status == "" && power > 0 {
			s.status = charging // it hasn't told, but it is
		}
		s.meters++
		s.powerW, s.amps = power, amps
	})
}

// ---- what the charger is told ----

type statusAnswer struct {
	Status string `json:"status"`
}

func (s *station) refused(what, status string) error {
	if status == "" {
		status = "nothing"
	}
	return fmt.Errorf("the charger answered %s to %s", clip(status), what)
}

func noOp(why string) error { return fmt.Errorf("%w: %s", charger.ErrNoOp, why) }

// resume starts a charge: a new transaction, or the open one that the charger
// holds back. It returns once the car charges.
func (s *station) resume(ctx context.Context) error {
	s.mu.Lock()
	c, status, tx, fault := s.c, s.status, s.tx, s.fault
	s.mu.Unlock()
	switch {
	case c == nil:
		return errClosed
	case status == available:
		return noOp("no car is plugged in")
	case status == charging:
		return noOp("the car is already charging")
	case status == suspendedEV:
		return noOp("the car takes no power")
	case status == suspendedEVSE:
		if err := s.lift(ctx, c); err != nil {
			return err
		}
	case status != preparing && status != finishing:
		return fmt.Errorf("the charger is %s (%s)", orUnknown(status), orUnknown(fault))
	case tx != 0:
		return noOp("the charge is started and waits for the car")
	default:
		var res statusAnswer
		if err := c.call(ctx, "RemoteStartTransaction", map[string]any{"connectorId": connector, "idTag": s.opts.IDTag}, &res); err != nil {
			return err
		}
		if res.Status != accepted {
			return s.refused("the start", res.Status)
		}
	}
	quick, cancel := context.WithTimeout(ctx, s.t.settle)
	defer cancel()
	if s.wait(quick, func() bool { return s.status == charging }) {
		return nil
	}
	// A full car, or one with a timer of its own, takes no current: the
	// charger has done its part.
	if s.wait(ctx, func() bool { return s.status == charging || s.status == suspendedEV && s.tx != 0 }) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Errorf("the charger accepted the start, but is still %s", orUnknown(s.status))
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// lift ends a hold the charger keeps on an open transaction (a 0 A limit left
// by another backend).
func (s *station) lift(ctx context.Context, c *conn) error {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	s.mu.Lock()
	amps := s.limitA
	s.mu.Unlock()
	if amps == 0 {
		amps = s.opts.MaxA
	}
	return s.sendLimit(ctx, c, amps)
}

// pause stops the transaction. It returns once it has ended. A 0 A limit would
// keep the transaction, but there are chargers that accept a limit and ignore
// it; a stopped transaction is confirmed by the charger.
func (s *station) pause(ctx context.Context) error {
	s.mu.Lock()
	c, status, tx := s.c, s.status, s.tx
	s.mu.Unlock()
	if c == nil {
		return errClosed
	}
	if tx == 0 && status != charging && status != suspendedEV && status != suspendedEVSE {
		return noOp("the car isn't charging")
	}
	if tx == 0 {
		// The bridge restarted during the charge: a reading brings the id.
		s.trigger(ctx, c, "MeterValues")
		if !s.wait(ctx, func() bool { tx = s.tx; return tx != 0 }) {
			return errors.New("the charger hasn't told which transaction to stop")
		}
	}
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	var res statusAnswer
	if err := c.call(ctx, "RemoteStopTransaction", map[string]any{"transactionId": tx}, &res); err != nil {
		return err // it may have arrived: a stop that follows is still ours
	}
	if res.Status != accepted {
		s.mu.Lock()
		s.stopping = false
		s.mu.Unlock()
		return s.refused("the stop", res.Status)
	}
	if !s.wait(ctx, func() bool { return s.tx != tx }) {
		return errors.New("the charger accepted the stop, but the charge goes on")
	}
	return nil
}

var errNotTaken = errors.New("the charger doesn't take a limit")

// sendLimit sets the limit for coming transactions and for the open one. One
// accepted is enough: chargers differ in which they take during a charge.
// Called with limitMu.
func (s *station) sendLimit(ctx context.Context, c *conn, amps int) error {
	s.mu.Lock()
	tx, stack := s.tx, s.stack
	s.mu.Unlock()
	send := func(id int, purpose string, tx int) (string, error) {
		profile := map[string]any{
			"chargingProfileId": id, "stackLevel": stack, "chargingProfilePurpose": purpose,
			"chargingProfileKind": "Absolute",
			"chargingSchedule": map[string]any{
				"chargingRateUnit": "A", "startSchedule": timestamp(time.Now().Add(-time.Minute)),
				"chargingSchedulePeriod": []any{map[string]any{"startPeriod": 0, "limit": amps}},
			},
		}
		if tx != 0 {
			profile["transactionId"] = tx
		}
		var res statusAnswer
		err := c.call(ctx, "SetChargingProfile", map[string]any{"connectorId": connector, "csChargingProfiles": profile}, &res)
		return res.Status, err
	}
	status, err := send(defaultProfileID, "TxDefaultProfile", 0)
	if errors.Is(err, errClosed) || ctx.Err() != nil {
		return err
	}
	ok := err == nil && status == accepted
	if tx != 0 {
		if st, txErr := send(txProfileID, "TxProfile", tx); txErr == nil && st == accepted {
			ok = true
		}
	}
	if ok {
		return nil
	}
	var ce *CallError
	if status == "NotSupported" || errors.As(err, &ce) && (ce.Code == "NotSupported" || ce.Code == "NotImplemented") {
		s.update(func() { s.noSmart = true })
		return errNotTaken
	}
	if err != nil {
		return err
	}
	return s.refused("the limit", status)
}

// setLimit limits the current. While the car charges it returns once a reading
// shows that the car keeps to it: some chargers accept a limit and ignore it.
func (s *station) setLimit(ctx context.Context, amps int) error {
	if amps < s.opts.MinA || amps > s.opts.MaxA {
		return fmt.Errorf("the limit must be %d to %d A", s.opts.MinA, s.opts.MaxA)
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	s.mu.Lock()
	c, noSmart := s.c, s.noSmart
	s.mu.Unlock()
	if c == nil {
		return errClosed
	}
	if noSmart {
		return charger.ErrNoSpeed
	}
	if err := s.sendLimit(ctx, c, amps); err != nil {
		return err
	}
	if err := s.confirmLimit(ctx, c, amps); err != nil {
		s.update(func() { s.limitA, s.limitSet = 0, false }) // accepted, so no longer the old one
		return err
	}
	s.update(func() { s.limitA, s.limitSet = amps, true })
	return nil
}

func (s *station) confirmLimit(ctx context.Context, c *conn, amps int) error {
	s.mu.Lock()
	before := s.meters
	s.mu.Unlock()
	kept := func() bool {
		return s.status != charging || s.meters > before && s.amps <= float64(amps)+1
	}
	for ctx.Err() == nil {
		step, cancel := context.WithTimeout(ctx, s.t.recheck)
		s.mu.Lock()
		done := kept()
		s.mu.Unlock()
		if !done {
			s.trigger(step, c, "MeterValues")
			done = s.wait(step, kept)
		}
		cancel()
		if done {
			return nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meters == before {
		return errors.New("the charger accepted the limit, but sent no reading that shows it")
	}
	return fmt.Errorf("the charger accepted the limit, but the car still draws %.0f A", s.amps)
}

// repeatLimit sets the known limit again, for a charger that may have lost it.
func (s *station) repeatLimit(c *conn) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	s.mu.Lock()
	amps, set, noSmart := s.limitA, s.limitSet, s.noSmart
	s.mu.Unlock()
	if !set || noSmart {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.t.command)
	defer cancel()
	if err := s.sendLimit(ctx, c, amps); err != nil && !errors.Is(err, errClosed) {
		log.Printf("%s: setting the %d A limit again: %v", s.name, amps, err)
		s.update(func() { s.limitA, s.limitSet = 0, false })
	}
}

// trigger asks the charger to report something now, best effort.
func (s *station) trigger(ctx context.Context, c *conn, message string) {
	_ = c.call(ctx, "TriggerMessage", map[string]any{"requestedMessage": message, "connectorId": connector}, nil)
}

// setup asks a charger that has connected how it is and what it can do, and
// has it report its meter often enough. All best effort: chargers differ.
func (s *station) setup(c *conn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	s.trigger(ctx, c, "StatusNotification")

	var conf struct {
		Keys []struct {
			Key   string     `json:"key"`
			Value flexString `json:"value"`
		} `json:"configurationKey"`
	}
	const interval, sampled = "MeterValueSampleInterval", "MeterValuesSampledData"
	keys := []string{"SupportedFeatureProfiles", "ChargeProfileMaxStackLevel", "ChargingScheduleAllowedChargingRateUnit", interval, sampled}
	if err := c.call(ctx, "GetConfiguration", map[string]any{"key": keys}, &conf); err != nil && ctx.Err() == nil {
		log.Printf("%s: %v", s.name, err)
	}
	value := map[string]string{}
	for _, k := range conf.Keys {
		value[k.Key] = string(k.Value)
	}
	s.update(func() {
		profiles, unit := value["SupportedFeatureProfiles"], value["ChargingScheduleAllowedChargingRateUnit"]
		// Unknown counts as supported: the first limit shows it.
		s.noSmart = strings.Contains(profiles, "Core") && !strings.Contains(profiles, "SmartCharging") ||
			unit != "" && !strings.Contains(unit, "Current") && !strings.Contains(unit, "A")
		if n, err := strconv.Atoi(value["ChargeProfileMaxStackLevel"]); err == nil && n >= 0 {
			s.stack = n
		}
	})
	if !s.opts.ReadOnly {
		want := map[string]string{interval: strconv.Itoa(int(s.opts.MeterInterval.Seconds()))}
		if d := value[sampled]; !strings.Contains(d, "Power.Active.Import") || !strings.Contains(d, "Current.Import") {
			want[sampled] = "Power.Active.Import,Current.Import,Voltage,Energy.Active.Import.Register"
		}
		for _, k := range []string{interval, sampled} {
			if want[k] == "" || value[k] == want[k] {
				continue
			}
			var res statusAnswer
			err := c.call(ctx, "ChangeConfiguration", map[string]any{"key": k, "value": want[k]}, &res)
			if ctx.Err() != nil {
				return
			}
			if err != nil || res.Status != accepted {
				log.Printf("%s: setting %s: %s %v", s.name, k, clip(res.Status), err)
			}
		}
	}
	s.trigger(ctx, c, "MeterValues")

	s.mu.Lock()
	set, noSmart := s.limitSet, s.noSmart
	s.mu.Unlock()
	switch {
	case noSmart || s.opts.ReadOnly:
	case set:
		s.repeatLimit(c)
	default:
		s.readLimit(ctx, c)
	}
}

// readLimit asks for the limit in effect, set before the bridge restarted.
func (s *station) readLimit(ctx context.Context, c *conn) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	var res struct {
		Status   string `json:"status"`
		Schedule struct {
			Unit    string `json:"chargingRateUnit"`
			Periods []struct {
				Limit float64 `json:"limit"`
			} `json:"chargingSchedulePeriod"`
		} `json:"chargingSchedule"`
	}
	err := c.call(ctx, "GetCompositeSchedule", map[string]any{"connectorId": connector, "duration": 60, "chargingRateUnit": "A"}, &res)
	if err != nil || res.Status != accepted || res.Schedule.Unit != "A" || len(res.Schedule.Periods) == 0 {
		return
	}
	if a := int(res.Schedule.Periods[0].Limit); a >= s.opts.MinA && a <= s.opts.MaxA {
		s.update(func() {
			if !s.limitSet {
				s.limitA = a
			}
		})
	}
}
