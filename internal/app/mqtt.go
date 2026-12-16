package app

// MQTT bridge: publishes the live values, the inverter's settings and the
// planner's state to the user's broker, and accepts changes on the matching /set topics. With discovery on, Home
// Assistant gets every entity announced. See internal/mqtt for the transport.
//
//	<prefix>/total/pv_power/state                        live values (from the recorder)
//	<prefix>/inverter_1/battery_first_charge_rate/state  inverter settings (+ /set)
//	<prefix>/planner/override_mode/state                 planner state (+ /set where writable)
//	<prefix>/growatt/export_limit/state                  the Growatt's other settings (+ /set), see mqtt_growatt.go
//
// Commands go through the same paths as the pages: the AI lock, the guard and
// automatic control apply exactly as they do there. A raw inverter write is
// refused for anything the planner manages while it manages it (automatic
// control or an override on), or the next control run would undo it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/growatt"
	"solar-planner/internal/live"
	"solar-planner/internal/mqtt"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// LiveListen registers a listener for the live values (live.Hub.Listen).
type LiveListen func(fn func(map[string]live.Metric)) (stop func())

// MQTTStatus is the bridge's state for the settings card.
type MQTTStatus struct {
	mqtt.Status
	Configured  bool   `json:"configured"`
	Prefix      string `json:"prefix"`
	LastCommand string `json:"last_command,omitempty"`
}

type mqttBridge struct {
	a       *App
	c       *mqtt.Client
	listen  LiveListen
	version string

	mu          sync.Mutex
	writes      bool // raw inverter writes accepted
	discovery   bool
	stopLive    func()
	latest      map[string]string // live topic → formatted value, sent again after a reconnect
	pending     map[string]live.Metric
	units       map[string]string // live topic → unit
	announced   map[string]bool   // live topics announced to Home Assistant on this connection
	overrideMin int               // duration of an override set over MQTT; 0 = until cleared
	lastCommand string

	kick    chan struct{} // publish the state now
	metrics chan struct{} // live values are pending

	growatt     *growatt.SettingsView // the inverter's settings, read by growattLoop (under mu)
	growattKick chan struct{}         // read them now
}

// RunMQTT runs the bridge with the saved settings until ctx ends, in the web
// server that holds the leader lock (RunLeader); ConfigureMQTT applies later
// saves. listen is the live values' source (the web process's hub).
func (a *App) RunMQTT(ctx context.Context, listen LiveListen, version string) {
	b := &mqttBridge{a: a, listen: listen, version: version,
		latest: map[string]string{}, pending: map[string]live.Metric{},
		units: map[string]string{}, announced: map[string]bool{},
		kick: make(chan struct{}, 1), metrics: make(chan struct{}, 1), growattKick: make(chan struct{}, 1)}
	b.c = mqtt.New(mqtt.Handler{OnConnect: b.onConnect, OnCommand: b.onCommand, OnHABirth: b.onConnect})
	a.mqtt.Store(b)
	// The settings as stored now: another process may have saved them since
	// this one started.
	if err := a.ConfigureMQTT(a.creds()); err != nil {
		log.Printf("mqtt: %v", err)
	}
	readCtx, stopRead := context.WithCancel(ctx)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		b.growattLoop(readCtx)
	}()
	b.loop(ctx)
	stopRead()
	<-readDone
	a.mqtt.Store(nil)
	b.mu.Lock()
	stop := b.stopLive
	b.stopLive = nil
	b.mu.Unlock()
	if stop != nil {
		stop()
	}
	b.c.Close()
}

// ConfigureMQTT applies saved MQTT settings without a restart. Without a
// running bridge (not the leader, see RunLeader) it does nothing: the leader
// to come reads the stored settings when it starts the bridge.
func (a *App) ConfigureMQTT(c appconfig.Credentials) error {
	b := a.mqtt.Load()
	if b == nil {
		return nil
	}
	cfg := mqtt.Config{Broker: c.MQTTBroker, Username: c.MQTTUser, Password: c.MQTTPassword, Prefix: c.MQTTPrefix}
	if c.MQTTDiscovery {
		cfg.DiscoveryPrefix = c.MQTTDiscoveryPrefix
		if cfg.DiscoveryPrefix == "" {
			cfg.DiscoveryPrefix = mqtt.DefaultDiscoveryPrefix
		}
	}
	b.mu.Lock()
	changed := b.writes != c.MQTTInverterWrites || b.discovery != c.MQTTDiscovery
	b.writes, b.discovery = c.MQTTInverterWrites, c.MQTTDiscovery
	b.mu.Unlock()
	if err := b.c.Configure(cfg); err != nil {
		return err
	}
	// The live values flow only while a broker is set: the listener keeps
	// the recorder stream open. Called outside b.mu: Listen hands over the
	// known values at once.
	b.mu.Lock()
	stop := b.stopLive
	if !cfg.Configured() {
		b.stopLive = nil
	}
	b.mu.Unlock()
	switch {
	case cfg.Configured() && stop == nil && b.listen != nil:
		s := b.listen(b.onMetrics)
		b.mu.Lock()
		b.stopLive = s
		b.mu.Unlock()
	case !cfg.Configured() && stop != nil:
		stop()
	}
	if changed && b.c.Connected() {
		// Read-only vs writable entities, or discovery itself, changed.
		go b.onConnect()
	}
	b.poke()
	return nil
}

// MQTTStatus is the connection state; Configured is false without a bridge or
// broker.
func (a *App) MQTTStatus() MQTTStatus {
	b := a.mqtt.Load()
	if b == nil {
		return MQTTStatus{Status: mqtt.Status{State: "off"}}
	}
	cfg := b.c.Config()
	b.mu.Lock()
	last := b.lastCommand
	b.mu.Unlock()
	return MQTTStatus{Status: b.c.Status(), Configured: cfg.Configured(), Prefix: cfg.PrefixOrDefault(), LastCommand: last}
}

func (b *mqttBridge) poke() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

func (b *mqttBridge) onMetrics(batch map[string]live.Metric) {
	b.mu.Lock()
	for k, v := range batch {
		b.pending[k] = v
	}
	b.mu.Unlock()
	select {
	case b.metrics <- struct{}{}:
	default:
	}
}

func (b *mqttBridge) loop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.metrics:
			b.flushMetrics()
		case <-b.kick:
			b.publishState()
		case <-t.C:
			b.publishState()
		}
	}
}

// liveTopic reports whether name is a "group/metric" topic the live feed
// publishes (the hub maps the recorder's canonical names to such topics).
func liveTopic(name string) bool {
	return strings.Count(name, "/") == 1 && !strings.HasPrefix(name, "/") && !strings.HasSuffix(name, "/") &&
		!strings.ContainsAny(name, "+# ")
}

func formatValue(v any) (string, bool) {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return "", false
		}
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case string:
		return t, true
	case nil:
		return "", false
	}
	return fmt.Sprint(v), true
}

func (b *mqttBridge) flushMetrics() {
	b.mu.Lock()
	batch := b.pending
	b.pending = map[string]live.Metric{}
	for k, m := range batch {
		if s, ok := formatValue(m.V); ok && liveTopic(k) {
			b.latest[k] = s
			if m.U != "" {
				b.units[k] = m.U
			}
		}
	}
	b.mu.Unlock()
	if !b.c.Connected() {
		return
	}
	for k := range batch {
		b.publishLive(k)
	}
}

// publishLive sends one live value, announcing it to Home Assistant first.
func (b *mqttBridge) publishLive(topic string) {
	b.mu.Lock()
	val, ok := b.latest[topic]
	unit := b.units[topic]
	announce := b.discovery && !b.announced[topic] && !isInverterSetting(topic)
	if announce {
		b.announced[topic] = true
	}
	b.mu.Unlock()
	if !ok {
		return
	}
	if announce {
		b.announce(metricEntity(topic, unit))
	}
	b.c.State(topic, val)
}

// onConnect runs after every (re)connect and when Home Assistant restarts:
// discovery and every value go out again.
func (b *mqttBridge) onConnect() {
	b.c.ForgetDiscovery()
	b.mu.Lock()
	b.announced = map[string]bool{}
	topics := make([]string, 0, len(b.latest))
	for k := range b.latest {
		topics = append(topics, k)
	}
	disc := b.discovery
	b.mu.Unlock()
	if disc {
		for _, e := range b.staticEntities() {
			b.announce(e)
		}
	}
	for _, k := range topics {
		b.publishLive(k)
	}
	b.poke()
}

// --------------------------------------------------------------- state

func onOff(v bool) string {
	if v {
		return "ON"
	}
	return "OFF"
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "None" // Home Assistant: unknown
	}
	return t.Format(time.RFC3339)
}

func num(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "None"
	}
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
}

func (b *mqttBridge) publishState() {
	if !b.c.Connected() {
		return
	}
	a := b.a
	now := time.Now().In(a.Location)
	st := a.CachedStatus()
	if st != nil {
		for _, s := range mqttInverterSettings() {
			v, ok := st.Values[solar.Inverter+"/"+s.Name]
			if !ok && s.Slot > 0 {
				// A period never set on the inverter: off, Load first,
				// 00:00–00:00, as the settings page shows it.
				v, ok = unsetSlotValue(s.Kind), true
			}
			if ok {
				b.c.State(solar.Inverter+"/"+s.Name, v)
			}
		}
		if st.DeviceMode != "" && st.DeviceMode != "–" {
			b.c.State(solar.Inverter+"/device_mode", st.DeviceMode)
		}
	}
	b.publishGrowatt()
	b.mu.Lock()
	b.c.State("planner/override_duration", strconv.Itoa(b.overrideMin))
	b.c.State("planner/last_command", b.lastCommand)
	b.mu.Unlock()

	if a.Prices != nil {
		if sum, err := a.Prices.Summary(); err == nil && sum != nil && sum.Now != nil {
			b.c.State("prices/current", num(sum.Now.Total))
		}
	}
	if a.Planner == nil {
		return
	}
	set := a.settings()
	b.c.State("planner/auto_control", onOff(set.AutoControl))
	mode, until := "auto", time.Time{}
	if ov, err := a.Planner.Store().Override(); err == nil && ov.Active(now) {
		mode, until = ov.Mode, ov.Until
		if ov.Kind == "ai" {
			mode = "ai"
		}
	}
	b.c.State("planner/override_mode", mode)
	b.c.State("planner/override_until", stamp(until))
	g := a.GuardStatus()
	b.c.State("planner/guard_tripped", onOff(g.Tripped))
	if car := a.CarStatus(); car.Configured {
		b.c.State("planner/car_charging", onOff(car.Active))
	}

	plan, err := a.DisplayPlan(st)
	if err != nil || plan == nil {
		return
	}
	cur, next := currentBlocks(plan.ModeBlocks(), now)
	if cur != nil {
		b.c.State("planner/mode", cur.Label)
		b.c.State("planner/mode_until", stamp(cur.End))
	} else {
		b.c.State("planner/mode", "None")
		b.c.State("planner/mode_until", "None")
	}
	if next != nil {
		b.c.State("planner/next_mode", next.Label)
		b.c.State("planner/next_mode_start", stamp(next.Start))
	} else {
		b.c.State("planner/next_mode", "None")
		b.c.State("planner/next_mode_start", "None")
	}
	if len(plan.Slots) > 0 {
		b.c.State("planner/expected_soc", num(plan.Slots[0].SOC1))
	}
	b.c.State("planner/plan_cost", num(plan.Cost))
	b.c.State("planner/plan_saving", num(plan.Saving))
	b.c.State("planner/plan_created", stamp(plan.CreatedAt))
}

// unsetSlotValue is a never-set work mode slot's value of a kind.
func unsetSlotValue(kind string) string {
	switch kind {
	case "bool":
		return "false"
	case "priority":
		return planner.LoadFirst.String()
	}
	return "00:00"
}

// currentBlocks are the block running at now and the one after it.
func currentBlocks(bs []planner.Block, now time.Time) (cur, next *planner.Block) {
	for i := range bs {
		if !now.Before(bs[i].Start) && now.Before(bs[i].End) {
			cur = &bs[i]
			if i+1 < len(bs) {
				next = &bs[i+1]
			}
			return cur, next
		}
		if bs[i].Start.After(now) {
			return nil, &bs[i]
		}
	}
	return nil, nil
}

// ------------------------------------------------------------ commands

// overrideModes are the values planner/override_mode accepts; "auto" releases
// a manual override. "ai" is only ever a state.
var overrideModes = []string{"auto", "charge", "hold", "load_first", "grid_first"}

func parseOnOff(p string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "on", "true", "1", "yes", "enabled":
		return true, nil
	case "off", "false", "0", "no", "disabled":
		return false, nil
	}
	return false, fmt.Errorf("%q is not ON or OFF", p)
}

func (b *mqttBridge) onCommand(rel, payload string) {
	msg, err := b.command(rel, strings.TrimSpace(payload), time.Now().In(b.a.Location))
	res := fmt.Sprintf("%s = %s: ok", rel, strings.TrimSpace(payload))
	if msg != "" {
		res += " · " + msg
	}
	if err != nil {
		res = fmt.Sprintf("%s = %s: %v", rel, strings.TrimSpace(payload), err)
		log.Printf("mqtt: %s", res)
		b.a.LogEvent("mqtt", "mqtt", "command", fmt.Sprintf("%s = %s", rel, strings.TrimSpace(payload)), err)
	}
	b.mu.Lock()
	b.lastCommand = res
	b.mu.Unlock()
	b.a.invalidateStatus()
	b.poke()
}

func (b *mqttBridge) command(rel, payload string, now time.Time) (string, error) {
	group, name, _ := strings.Cut(rel, "/")
	a := b.a
	switch group {
	case "planner":
		switch name {
		case "auto_control":
			on, err := parseOnOff(payload)
			if err != nil {
				return "", err
			}
			return "", joinProblems(a.SaveControl(func(st planner.Settings) (planner.Settings, error) {
				st.AutoControl = on
				return st, nil
			}, "mqtt"))
		case "override_mode":
			mode := strings.ToLower(payload)
			if mode == "auto" || mode == "release" {
				return a.ClearOverride(now)
			}
			b.mu.Lock()
			mins := b.overrideMin
			b.mu.Unlock()
			until := time.Time{}
			if mins > 0 {
				until = now.Add(time.Duration(mins) * time.Minute)
			}
			return a.SetManualOverride(mode, until, now)
		case "override_duration":
			f, err := strconv.ParseFloat(payload, 64)
			if err != nil || f < 0 || f > 7*24*60 {
				return "", errors.New("override_duration is minutes, 0–10080 (0 = until cleared)")
			}
			b.mu.Lock()
			b.overrideMin = int(math.Round(f))
			b.mu.Unlock()
			return "", nil
		}
	case solar.Inverter:
		b.mu.Lock()
		writes := b.writes
		b.mu.Unlock()
		if !writes {
			return "", errors.New("inverter writes over MQTT are off (Settings → MQTT)")
		}
		return a.SetInverterSetting(name, payload, "mqtt", now)
	case growattGroup:
		b.mu.Lock()
		writes := b.writes
		b.mu.Unlock()
		if !writes {
			return "", errors.New("inverter writes over MQTT are off (Settings → MQTT)")
		}
		return b.growattCommand(name, payload)
	}
	return "", fmt.Errorf("%s cannot be set", rel)
}

// joinProblems turns SaveControl's outcome into one error.
func joinProblems(problems []string, err error) error {
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// SaveControl changes the automatic control settings (the Settings page's
// card and MQTT) and acts on the change: turning control on builds and applies
// a plan, turning it off switches the planner's slot off (unless an override
// still runs; its release does that). problems are things
// that went wrong after the save succeeded.
func (a *App) SaveControl(update func(planner.Settings) (planner.Settings, error), source string) ([]string, error) {
	if a.Planner == nil {
		return nil, errors.New("planner is disabled")
	}
	if err := a.CheckAILock(time.Now().In(a.Location)); err != nil {
		return nil, err
	}
	st, err := a.Planner.Store().Settings()
	if err != nil {
		return nil, err
	}
	was := st.AutoControl
	if st, err = update(st); err != nil {
		return nil, err
	}
	if err := a.Planner.Store().SaveSettings(st); err != nil {
		return nil, err
	}
	var problems []string
	now := time.Now().In(a.Location)
	if st.AutoControl {
		a.RunJob("plan", "server", false)
	} else if was && !a.guardTripped() {
		if ov, err := a.Planner.Store().Override(); err == nil && (ov == nil || !ov.Active(now)) {
			// The plan's slot would repeat every day: turn it off.
			if _, err := a.ApplyMode(DesiredMode{Mode: planner.LoadFirst, Source: "manual", Release: true}, now); err != nil {
				problems = append(problems, fmt.Sprintf("Saved, but turning the planner's slot %d off failed: %v", planner.PlanSlots, err))
			}
		}
	}
	a.LogEvent("settings", source, "control", fmt.Sprintf("automatic control %v", st.AutoControl), nil)
	return problems, nil
}

// invalidateStatus drops the cached inverter status, so the next read sees a
// write that just happened.
func (a *App) invalidateStatus() {
	a.statusMu.Lock()
	a.statusVal = nil
	a.statusMu.Unlock()
}

// ------------------------------------------------ raw inverter settings

// inverterSetting is one inverter setting MQTT may write. Kind decides the
// accepted values: percent (0–100), grid_charge (Enabled/Disabled), bool
// (true/false), priority (Load/Battery/Grid first) or clock (HH:MM).
type inverterSetting struct {
	Name, Kind, Label string
	Slot              int // work mode slot, 0 for an inverter-wide setting
}

func mqttInverterSettings() []inverterSetting {
	out := []inverterSetting{
		{Name: "battery_first_charge_rate", Kind: "percent", Label: "Battery first charge rate"},
		{Name: "battery_first_stop_charge", Kind: "percent", Label: "Battery first stop charge"},
		{Name: "battery_first_grid_charge", Kind: "grid_charge", Label: "Battery first grid charge"},
		{Name: "grid_first_discharge_rate", Kind: "percent", Label: "Grid first discharge rate"},
		{Name: "grid_first_stop_discharge", Kind: "percent", Label: "Grid first stop discharge"},
	}
	// Every time-of-use period of the inverter; the planner runs the plan
	// in slot 1 (planner.PlanSlots), the rest are the user's.
	for n := 1; n <= growatt.SlotCount; n++ {
		for _, f := range []struct{ field, kind, label string }{
			{"enabled", "bool", "enabled"}, {"priority", "priority", "priority"},
			{"start", "clock", "start"}, {"end", "clock", "end"},
		} {
			out = append(out, inverterSetting{Name: fmt.Sprintf("work_mode_slot_%d_%s", n, f.field), Kind: f.kind,
				Label: fmt.Sprintf("Work mode slot %d %s", n, f.label), Slot: n})
		}
	}
	return out
}

func findInverterSetting(name string) (inverterSetting, bool) {
	for _, s := range mqttInverterSettings() {
		if s.Name == name {
			return s, true
		}
	}
	return inverterSetting{}, false
}

// isInverterSetting reports whether a live topic is one of the writable
// settings (announced as such, not as a plain sensor).
func isInverterSetting(topic string) bool {
	name, ok := strings.CutPrefix(topic, solar.Inverter+"/")
	if !ok {
		return false
	}
	_, ok = findInverterSetting(name)
	return ok
}

// normalizeInverterValue checks a payload for a setting and returns the value
// in the form the inverter connection writes.
func normalizeInverterValue(s inverterSetting, payload string) (string, error) {
	p := strings.TrimSpace(payload)
	switch s.Kind {
	case "percent":
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || math.IsNaN(f) || f < 0 || f > 100 {
			return "", fmt.Errorf("%s must be a number between 0 and 100", s.Name)
		}
		f = math.Round(f)
		if s.Name == "battery_first_stop_charge" && f < minStopCharge {
			return "", fmt.Errorf("%s must be at least %.0f (the inverter rejects lower values)", s.Name, minStopCharge)
		}
		return strconv.Itoa(int(f)), nil
	case "grid_charge":
		on, err := parseOnOff(p)
		if err != nil {
			return "", fmt.Errorf("%s must be Enabled or Disabled", s.Name)
		}
		return map[bool]string{true: "Enabled", false: "Disabled"}[on], nil
	case "bool":
		on, err := parseOnOff(p)
		if err != nil {
			return "", fmt.Errorf("%s must be true or false", s.Name)
		}
		return strconv.FormatBool(on), nil
	case "priority":
		for _, m := range []planner.Mode{planner.LoadFirst, planner.BatteryFirst, planner.GridFirst} {
			if strings.EqualFold(p, m.String()) || strings.EqualFold(strings.ReplaceAll(p, "_", " "), m.String()) {
				return m.String(), nil
			}
		}
		return "", fmt.Errorf("%s must be Load first, Battery first or Grid first", s.Name)
	case "clock":
		h, m, ok := parseClock(p)
		if !ok {
			return "", fmt.Errorf("%s must be a time of day (HH:MM)", s.Name)
		}
		return fmt.Sprintf("%02d:%02d", h, m), nil
	}
	return "", fmt.Errorf("%s cannot be set", s.Name)
}

func parseClock(v string) (h, m int, ok bool) {
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, 0, false
	}
	return t.Hour(), t.Minute(), true
}

// SetInverterSetting writes one raw inverter setting (MQTT). It is refused
// while the guard is tripped or an AI plan is applied, and for the settings
// the planner manages while it manages them: the inverter-wide charge and
// discharge settings and work mode slot 1 (planner.PlanSlots), with
// automatic control or an override on.
func (a *App) SetInverterSetting(name, payload, source string, now time.Time) (string, error) {
	s, ok := findInverterSetting(name)
	if !ok {
		return "", fmt.Errorf("%s/%s cannot be set", solar.Inverter, name)
	}
	value, err := normalizeInverterValue(s, payload)
	if err != nil {
		return "", err
	}
	if err := a.CheckAILock(now); err != nil {
		return "", err
	}
	if a.guardTripped() {
		return "", errors.New("the overcurrent guard is tripped; release it before changing the mode")
	}
	managed, err := a.plannerManages(now)
	if err != nil {
		return "", err
	}
	if managed && s.Slot <= planner.PlanSlots {
		return "", fmt.Errorf("the planner manages %s while automatic control or an override is on", name)
	}
	topic := solar.Inverter + "/" + name
	unlock := a.lockControl()
	err = a.inverter().Set(topic, value)
	unlock()
	a.LogEvent("control", source, "set", fmt.Sprintf("%s = %s", topic, value), err)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s = %s", topic, value), nil
}

// ----------------------------------------------------------- discovery

// haEntity is one Home Assistant entity, announced through MQTT discovery.
type haEntity struct {
	Component   string // sensor | binary_sensor | switch | select | number | text
	Rel         string // topic below the prefix, e.g. planner/auto_control
	Name        string
	Unit        string
	DeviceClass string
	StateClass  string
	Icon        string
	Category    string // entity_category: config | diagnostic
	Options     []string
	Min, Max    float64
	Step        float64
	Pattern     string
	PayloadOn   string
	PayloadOff  string
	Command     bool
	// NoState: a button, which has a command topic only.
	NoState      bool
	PayloadPress string
	// Other is the component this entity is NOT announced as (a setting
	// that is read-only or writable depending on the settings): its config is
	// cleared so the two never coexist in Home Assistant.
	Other string
}

func (b *mqttBridge) staticEntities() []haEntity {
	b.mu.Lock()
	writes := b.writes
	b.mu.Unlock()
	var es []haEntity
	for _, s := range mqttInverterSettings() {
		rel := solar.Inverter + "/" + s.Name
		e := haEntity{Rel: rel, Name: s.Label, Category: "config"}
		switch s.Kind {
		case "percent":
			e.Component, e.Unit, e.Min, e.Max, e.Step = "number", "%", 0, 100, 1
		case "grid_charge":
			e.Component, e.Options = "select", []string{"Enabled", "Disabled"}
		case "bool":
			e.Component, e.PayloadOn, e.PayloadOff = "switch", "true", "false"
		case "priority":
			e.Component, e.Options = "select", []string{planner.LoadFirst.String(), planner.BatteryFirst.String(), planner.GridFirst.String()}
		case "clock":
			e.Component, e.Pattern = "text", `^([01]?[0-9]|2[0-3]):[0-5][0-9]$`
		}
		if writes {
			e.Command, e.Other = true, "sensor"
		} else {
			e.Other, e.Component = e.Component, "sensor"
			e.Options, e.Pattern, e.PayloadOn, e.PayloadOff = nil, "", "", ""
			e.Category = "diagnostic"
		}
		es = append(es, e)
	}
	es = append(es,
		haEntity{Component: "sensor", Rel: solar.Inverter + "/device_mode", Name: "Device mode", Icon: "mdi:information-outline"},
		haEntity{Component: "sensor", Rel: "prices/current", Name: "Electricity price", Unit: "kr/kWh", StateClass: "measurement", Icon: "mdi:cash"},
	)
	es = append(es, growattEntities(writes)...)
	if b.a.Planner == nil {
		return es
	}
	return append(es,
		haEntity{Component: "switch", Rel: "planner/auto_control", Name: "Automatic control", Command: true, PayloadOn: "ON", PayloadOff: "OFF", Icon: "mdi:robot"},
		// Control always uses slot 1: remove the old control slot select.
		haEntity{Rel: "planner/control_slot", Other: "select"},
		haEntity{Component: "select", Rel: "planner/override_mode", Name: "Manual override", Command: true, Options: append(append([]string{}, overrideModes...), "ai"), Icon: "mdi:hand-back-right"},
		haEntity{Component: "number", Rel: "planner/override_duration", Name: "Override duration", Command: true, Unit: "min", Min: 0, Max: 10080, Step: 30, Category: "config"},
		haEntity{Component: "sensor", Rel: "planner/override_until", Name: "Override until", DeviceClass: "timestamp"},
		haEntity{Component: "sensor", Rel: "planner/mode", Name: "Planned mode", Icon: "mdi:calendar-clock"},
		haEntity{Component: "sensor", Rel: "planner/mode_until", Name: "Planned mode until", DeviceClass: "timestamp"},
		haEntity{Component: "sensor", Rel: "planner/next_mode", Name: "Next planned mode", Icon: "mdi:calendar-arrow-right"},
		haEntity{Component: "sensor", Rel: "planner/next_mode_start", Name: "Next planned mode start", DeviceClass: "timestamp"},
		haEntity{Component: "sensor", Rel: "planner/expected_soc", Name: "Expected battery level", Unit: "%", DeviceClass: "battery", StateClass: "measurement"},
		haEntity{Component: "sensor", Rel: "planner/plan_cost", Name: "Plan cost", Unit: "kr", Icon: "mdi:cash"},
		haEntity{Component: "sensor", Rel: "planner/plan_saving", Name: "Plan saving", Unit: "kr", Icon: "mdi:piggy-bank"},
		haEntity{Component: "sensor", Rel: "planner/plan_created", Name: "Plan made", DeviceClass: "timestamp", Category: "diagnostic"},
		haEntity{Component: "binary_sensor", Rel: "planner/guard_tripped", Name: "Overcurrent guard tripped", DeviceClass: "problem"},
		haEntity{Component: "binary_sensor", Rel: "planner/car_charging", Name: "Car charging", DeviceClass: "battery_charging"},
		haEntity{Component: "sensor", Rel: "planner/last_command", Name: "Last MQTT command", Category: "diagnostic", Icon: "mdi:message-text"},
	)
}

// metricEntity is the sensor for a live value, typed from its unit.
func metricEntity(topic, unit string) haEntity {
	e := haEntity{Component: "sensor", Rel: topic, Name: humanize(topic), Unit: unit, StateClass: "measurement"}
	switch unit {
	case "W":
		e.DeviceClass = "power"
	case "V":
		e.DeviceClass = "voltage"
	case "A":
		e.DeviceClass = "current"
	case "°C":
		e.DeviceClass = "temperature"
	case "Hz":
		e.DeviceClass = "frequency"
	case "kWh":
		e.DeviceClass, e.StateClass = "energy", "total_increasing"
	case "%":
		if strings.Contains(topic, "state_of_charge") {
			e.DeviceClass = "battery"
		}
	}
	return e
}

// humanize turns a topic into an entity name: "inverter_1/pv_power_1" →
// "Inverter 1 pv power 1".
func humanize(topic string) string {
	s := strings.NewReplacer("/", " ", "_", " ").Replace(topic)
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func objectID(rel string) string { return strings.ReplaceAll(rel, "/", "_") }

func (b *mqttBridge) announce(e haEntity) {
	cfg := b.c.Config()
	if cfg.DiscoveryPrefix == "" {
		return
	}
	node := objectID(cfg.PrefixOrDefault())
	topic := func(component string) string {
		return fmt.Sprintf("%s/%s/%s/%s/config", cfg.DiscoveryPrefix, component, node, objectID(e.Rel))
	}
	if e.Other != "" && e.Other != e.Component {
		b.c.Discovery(topic(e.Other), nil) // an empty retained config removes it
	}
	if e.Component == "" {
		return // only removed
	}
	payload, err := json.Marshal(discoveryConfig(e, cfg.PrefixOrDefault(), b.version))
	if err != nil {
		log.Printf("mqtt: discovery %s: %v", e.Rel, err)
		return
	}
	b.c.Discovery(topic(e.Component), payload)
}

// discoveryConfig is an entity's Home Assistant discovery config under the
// topic prefix.
func discoveryConfig(e haEntity, prefix, version string) map[string]any {
	node := objectID(prefix)
	m := map[string]any{
		"name":               e.Name,
		"unique_id":          node + "_" + objectID(e.Rel),
		"object_id":          node + "_" + objectID(e.Rel),
		"availability_topic": prefix + "/status",
		"device": map[string]any{
			"identifiers":  []string{node},
			"name":         "Solar Planner",
			"manufacturer": "solar-planner",
			"model":        "Charge planner",
			"sw_version":   version,
		},
	}
	if !e.NoState {
		m["state_topic"] = prefix + "/" + e.Rel + "/state"
	}
	set := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	set("unit_of_measurement", e.Unit)
	set("device_class", e.DeviceClass)
	set("state_class", e.StateClass)
	set("icon", e.Icon)
	set("entity_category", e.Category)
	set("pattern", e.Pattern)
	set("payload_press", e.PayloadPress)
	if e.Command {
		m["command_topic"] = prefix + "/" + e.Rel + "/set"
	}
	if len(e.Options) > 0 {
		m["options"] = e.Options
	}
	if e.Component == "number" {
		m["min"], m["max"], m["step"], m["mode"] = e.Min, e.Max, e.Step, "box"
	}
	if e.Component == "switch" {
		m["payload_on"], m["payload_off"] = e.PayloadOn, e.PayloadOff
		m["state_on"], m["state_off"] = e.PayloadOn, e.PayloadOff
	}
	return m
}
