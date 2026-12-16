package app

// The Growatt's full settings over MQTT (the Inverter → Settings page's
// catalog, internal/growatt/settings.go), next to the planner's own inverter
// settings:
//
//	<prefix>/growatt/<id>/state   every catalog setting but the planner's
//	<prefix>/growatt/<id>/set     the ordinary writable ones (inverter writes on)
//	<prefix>/growatt/clock_sync/set  "now": set the inverter's clock
//
// The planner's settings (battery first / grid first) are already published
// as inverter_1/<setting>, so they are left out here. Read-only settings
// (grid code, Modbus address, device information) and the ones the page asks
// to confirm (Danger: on/off, battery type, power factor …) are sensors only:
// Home Assistant writes without asking. A write follows the page's rules
// (WriteInverterSetting): refused in a read-only environment and while the
// guard is tripped.
//
// The settings are read once a minute while the broker is connected (three
// register blocks on the RS485 bus the recorder shares), and at once after a
// write from here or from the page.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"solar-planner/internal/growatt"
	"solar-planner/internal/solar"
)

const (
	growattGroup   = "growatt"
	growattRefresh = time.Minute
	growattTimeout = 30 * time.Second
	// clockSync is the button that sets the inverter's clock to now.
	clockSync = "clock_sync"
)

// haGrowattSettings are the catalog settings published over MQTT.
func haGrowattSettings() []growatt.Setting {
	var out []growatt.Setting
	for _, s := range growatt.Catalog {
		if !s.Managed {
			out = append(out, s)
		}
	}
	return out
}

func haGrowattSetting(id string) (growatt.Setting, bool) {
	for _, s := range haGrowattSettings() {
		if s.ID == id {
			return s, true
		}
	}
	return growatt.Setting{}, false
}

// haWritable reports whether Home Assistant may write a setting (with
// inverter writes on). The clock is set by its own button.
func haWritable(s growatt.Setting) bool {
	return !s.ReadOnly && !s.Danger && s.Kind != growatt.KindClock
}

// haOptionLabel is an enum value as Home Assistant shows it.
func haOptionLabel(s growatt.Setting, value string) string {
	for _, o := range s.Options {
		if strconv.Itoa(o.Value) == value {
			return o.Label
		}
	}
	return fmt.Sprintf("Unknown (%s)", value)
}

// haGrowattState is a setting's state payload; false while it can't be read.
func haGrowattState(v growatt.SettingValue) (string, bool) {
	if v.Error != "" || v.Raw == nil {
		return "", false
	}
	switch v.Kind {
	case growatt.KindEnum:
		return haOptionLabel(v.Setting, v.Value), true
	case growatt.KindBool:
		return onOff(v.Value == "1"), true
	case growatt.KindClock:
		return strings.Replace(v.Value, "T", " ", 1), true
	}
	if v.Value == "" {
		return "None", true
	}
	return v.Value, true
}

// haGrowattValue turns a command payload into the value WriteSetting takes:
// an option's label (or its number), ON/OFF, or the number itself.
func haGrowattValue(s growatt.Setting, payload string) (string, error) {
	p := strings.TrimSpace(payload)
	switch s.Kind {
	case growatt.KindEnum:
		for _, o := range s.Options {
			if strings.EqualFold(p, o.Label) || p == strconv.Itoa(o.Value) {
				return strconv.Itoa(o.Value), nil
			}
		}
		return "", fmt.Errorf("%q is not one of the values of %s", p, s.Label)
	case growatt.KindBool:
		on, err := parseOnOff(p)
		if err != nil {
			return "", err
		}
		if on {
			return "1", nil
		}
		return "0", nil
	}
	return p, nil
}

// haDeviceClass is Home Assistant's device class for a setting's unit.
func haDeviceClass(unit string) string {
	switch unit {
	case "V":
		return "voltage"
	case "A":
		return "current"
	case "Hz":
		return "frequency"
	case "°C":
		return "temperature"
	case "VA":
		return "apparent_power"
	case "s", "ms":
		return "duration"
	}
	return ""
}

// growattEntity is a catalog setting's Home Assistant entity: a number,
// select or switch when it is writable over MQTT (and writes are on), a
// sensor otherwise.
func growattEntity(s growatt.Setting, writes bool) haEntity {
	e := haEntity{Rel: growattGroup + "/" + s.ID, Name: s.Label, Category: "diagnostic", Icon: "mdi:tune-variant"}
	if s.Kind == growatt.KindNumber || s.Kind == growatt.KindTemp {
		e.Unit, e.DeviceClass = s.Unit, haDeviceClass(s.Unit)
	}
	if s.Kind == growatt.KindClock {
		e.Icon = "mdi:clock-outline"
	}
	var component string
	switch s.Kind {
	case growatt.KindNumber, growatt.KindTemp:
		component = "number"
		e.Min, e.Max, e.Step = s.Min, s.Max, s.Scale
		if s.Kind == growatt.KindTemp {
			e.Step = 0.1
		}
		for _, o := range s.Special { // e.g. 255: not limited
			if f := float64(o.Value) * s.Scale; f > e.Max {
				e.Max = f
			}
		}
	case growatt.KindEnum:
		component = "select"
		for _, o := range s.Options {
			e.Options = append(e.Options, o.Label)
		}
	case growatt.KindBool:
		component = "switch"
		e.PayloadOn, e.PayloadOff = "ON", "OFF"
	}
	if !haWritable(s) {
		return withComponent(e, "sensor", "")
	}
	if writes {
		e.Command, e.Category = true, "config"
		return withComponent(e, component, "sensor")
	}
	return withComponent(e, "sensor", component)
}

// withComponent sets the entity's component, dropping what only a command
// entity carries when it is a sensor; other is the component it is not.
func withComponent(e haEntity, component, other string) haEntity {
	e.Component, e.Other = component, other
	if component == "sensor" {
		e.Options, e.PayloadOn, e.PayloadOff, e.Min, e.Max, e.Step = nil, "", "", 0, 0, 0
	}
	return e
}

// growattEntities are the Growatt settings' entities.
func growattEntities(writes bool) []haEntity {
	var es []haEntity
	for _, s := range haGrowattSettings() {
		es = append(es, growattEntity(s, writes))
	}
	btn := haEntity{Component: "button", Rel: growattGroup + "/" + clockSync, Name: "Set the inverter clock",
		Icon: "mdi:clock-check-outline", Category: "config", Command: true, NoState: true, PayloadPress: "now"}
	if !writes {
		btn.Component, btn.Other = "", "button" // removed while writes are off
	}
	return append(es, btn)
}

// refreshGrowatt asks for a read of the settings now (after a write).
func (b *mqttBridge) refreshGrowatt() {
	select {
	case b.growattKick <- struct{}{}:
	default:
	}
}

// growattLoop keeps the cached settings fresh while the broker is connected.
func (b *mqttBridge) growattLoop(ctx context.Context) {
	t := time.NewTicker(growattRefresh)
	defer t.Stop()
	lastErr := ""
	for {
		if b.c.Connected() {
			rctx, cancel := context.WithTimeout(ctx, growattTimeout)
			v, err := b.a.InverterSettings(rctx)
			cancel()
			switch {
			case ctx.Err() != nil:
				return
			case err == nil:
				b.mu.Lock()
				b.growatt = v
				b.mu.Unlock()
				lastErr = ""
				b.poke()
			case errors.Is(err, solar.ErrNotConfigured):
			case err.Error() != lastErr: // once per streak
				lastErr = err.Error()
				log.Printf("mqtt: read the inverter settings: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-b.growattKick:
		}
	}
}

// publishGrowatt sends the cached settings' states.
func (b *mqttBridge) publishGrowatt() {
	b.mu.Lock()
	v := b.growatt
	b.mu.Unlock()
	if v == nil {
		return
	}
	for _, g := range v.Groups {
		for _, s := range g.Settings {
			if s.Managed {
				continue
			}
			if st, ok := haGrowattState(s); ok {
				b.c.State(growattGroup+"/"+s.ID, st)
			}
		}
	}
}

// growattCommand writes one setting from Home Assistant.
func (b *mqttBridge) growattCommand(name, payload string) (string, error) {
	id, value := "clock", "now"
	if name != clockSync {
		s, ok := haGrowattSetting(name)
		if !ok || !haWritable(s) {
			return "", fmt.Errorf("%s/%s cannot be set over MQTT", growattGroup, name)
		}
		v, err := haGrowattValue(s, payload)
		if err != nil {
			return "", err
		}
		id, value = name, v
	}
	ctx, cancel := context.WithTimeout(context.Background(), growattTimeout)
	defer cancel()
	got, err := b.a.WriteInverterSetting(ctx, id, value, "mqtt")
	if err != nil {
		return "", err
	}
	st, _ := haGrowattState(got)
	return fmt.Sprintf("%s = %s", got.Label, st), nil
}
