package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/growatt"
	"solar-planner/internal/solar"
)

func catalogSetting(t *testing.T, id string) growatt.Setting {
	t.Helper()
	for _, s := range growatt.Catalog {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no setting %q", id)
	return growatt.Setting{}
}

func entityByRel(es []haEntity, rel string) (haEntity, bool) {
	for _, e := range es {
		if e.Rel == rel {
			return e, true
		}
	}
	return haEntity{}, false
}

// The planner's settings stay under inverter_1; everything else of the
// catalog is published, writable only when ordinary and writes are on.
func TestGrowattEntities(t *testing.T) {
	es := growattEntities(true)
	for _, s := range growatt.Catalog {
		_, ok := entityByRel(es, "growatt/"+s.ID)
		if s.Managed == ok {
			t.Errorf("%s: published %v, managed %v", s.ID, ok, s.Managed)
		}
	}
	for rel, want := range map[string]string{
		"growatt/export_limit":         "select",
		"growatt/export_limit_rate":    "number",
		"growatt/eps":                  "switch",
		"growatt/bat_temp_charge_low":  "number",
		"growatt/on_off":               "sensor", // asks to confirm on the page
		"growatt/battery_type":         "sensor",
		"growatt/vac_low_1":            "sensor", // grid code, read-only
		"growatt/serial":               "sensor",
		"growatt/clock":                "sensor",
		"growatt/" + clockSync:         "button",
		"growatt/com_address":          "sensor",
		"growatt/active_power_rate":    "number",
		"growatt/pv_start_voltage":     "number",
		"growatt/busbar_protect":       "switch",
		"growatt/eps_frequency":        "select",
		"growatt/float_charge_current": "sensor", // lead-acid: confirm first
	} {
		e, ok := entityByRel(es, rel)
		if !ok || e.Component != want {
			t.Errorf("%s: %+v, want a %s", rel, e, want)
			continue
		}
		if (want == "sensor") == e.Command {
			t.Errorf("%s: command %v as a %s", rel, e.Command, want)
		}
	}
	if e, _ := entityByRel(es, "growatt/active_power_rate"); e.Max != 255 || e.Min != 0 || e.Unit != "%" {
		t.Errorf("active power: %+v (255 = not limited must be settable)", e)
	}
	if e, _ := entityByRel(es, "growatt/pv_start_voltage"); e.Step != 0.1 || e.DeviceClass != "voltage" || e.Category != "config" {
		t.Errorf("pv start voltage: %+v", e)
	}
	if e, _ := entityByRel(es, "growatt/export_limit"); len(e.Options) != 4 || e.Options[3] != "CT" {
		t.Errorf("export limit options: %+v", e.Options)
	}
	if e, _ := entityByRel(es, "growatt/vac_low_1"); e.Category != "diagnostic" || e.Other != "" {
		t.Errorf("grid limit: %+v", e)
	}
	if e, _ := entityByRel(es, "growatt/"+clockSync); !e.NoState || e.PayloadPress != "now" {
		t.Errorf("clock button: %+v", e)
	}

	// Writes off: the writable ones are sensors (their command entity
	// removed), the button is only removed.
	off := growattEntities(false)
	if e, _ := entityByRel(off, "growatt/export_limit"); e.Component != "sensor" || e.Other != "select" || e.Command || e.Options != nil {
		t.Errorf("export limit without writes: %+v", e)
	}
	if e, _ := entityByRel(off, "growatt/"+clockSync); e.Component != "" || e.Other != "button" {
		t.Errorf("clock button without writes: %+v", e)
	}
}

func TestGrowattStateAndValue(t *testing.T) {
	limit := catalogSetting(t, "export_limit")
	for _, c := range []struct {
		v    growatt.SettingValue
		want string
		ok   bool
	}{
		{growatt.SettingValue{Setting: limit, Value: "3", Raw: []uint16{3}}, "CT", true},
		{growatt.SettingValue{Setting: limit, Value: "9", Raw: []uint16{9}}, "Unknown (9)", true},
		{growatt.SettingValue{Setting: catalogSetting(t, "eps"), Value: "1", Raw: []uint16{1}}, "ON", true},
		{growatt.SettingValue{Setting: catalogSetting(t, "pv_start_voltage"), Value: "250.0", Raw: []uint16{2500}}, "250.0", true},
		{growatt.SettingValue{Setting: catalogSetting(t, "clock"), Value: "2026-12-06T21:05:09", Raw: []uint16{2026}}, "2026-12-06 21:05:09", true},
		{growatt.SettingValue{Setting: catalogSetting(t, "busbar_protect"), Error: "not readable"}, "", false},
	} {
		if got, ok := haGrowattState(c.v); got != c.want || ok != c.ok {
			t.Errorf("%s %q: %q %v, want %q %v", c.v.ID, c.v.Value, got, ok, c.want, c.ok)
		}
	}
	for _, c := range []struct{ id, in, want string }{
		{"export_limit", "ct", "3"},
		{"export_limit", "Meter (RS485)", "1"},
		{"export_limit", "0", "0"},
		{"eps", "ON", "1"},
		{"eps", "off", "0"},
		{"pv_start_voltage", " 250.5 ", "250.5"},
	} {
		if got, err := haGrowattValue(catalogSetting(t, c.id), c.in); err != nil || got != c.want {
			t.Errorf("%s %q: %q %v, want %q", c.id, c.in, got, err, c.want)
		}
	}
	if _, err := haGrowattValue(limit, "sideways"); err == nil {
		t.Error("an unknown option accepted")
	}
	if _, err := haGrowattValue(catalogSetting(t, "eps"), "maybe"); err == nil {
		t.Error("a bad switch payload accepted")
	}
}

// growatt/… commands need inverter writes on, refuse what the page would
// have asked to confirm or only shows, and otherwise follow the page's
// rules. Without a serial server address an allowed write ends at
// solar.ErrNotConfigured.
func TestMQTTGrowattCommands(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, _ := mqttTestApp(t, false)
	b := &mqttBridge{a: a}
	if _, err := b.command("growatt/export_limit", "CT", now); err == nil || !strings.Contains(err.Error(), "writes over MQTT are off") {
		t.Fatalf("writes off: %v", err)
	}
	b.writes = true
	for _, rel := range []string{"growatt/export_limit", "growatt/" + clockSync} {
		if _, err := b.command(rel, "now", now); rel == "growatt/export_limit" {
			if err == nil || !strings.Contains(err.Error(), "not one of the values") {
				t.Fatalf("%s bad payload: %v", rel, err)
			}
		} else if !errors.Is(err, solar.ErrNotConfigured) {
			t.Fatalf("%s: %v", rel, err)
		}
	}
	if _, err := b.command("growatt/export_limit", "CT", now); !errors.Is(err, solar.ErrNotConfigured) {
		t.Fatalf("an allowed write: %v", err)
	}
	for _, id := range []string{"on_off", "battery_type", "vac_low_1", "serial", "battery_first_charge_rate", "nope"} {
		if _, err := b.command("growatt/"+id, "1", now); err == nil || !strings.Contains(err.Error(), "cannot be set over MQTT") {
			t.Errorf("%s: %v", id, err)
		}
	}
	if err := a.Planner.Store().SetGuardTripped(now, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.command("growatt/export_limit", "CT", now); !errors.Is(err, errGuardTrippedSetting) {
		t.Fatalf("guard tripped: %v", err)
	}
}

// What Home Assistant gets: a button has no state topic, a number its range,
// a select its labels.
func TestGrowattDiscoveryConfig(t *testing.T) {
	es := growattEntities(true)
	btn, _ := entityByRel(es, "growatt/"+clockSync)
	m := discoveryConfig(btn, "sp", "1.0.0")
	if _, ok := m["state_topic"]; ok {
		t.Fatalf("button with a state topic: %v", m)
	}
	if m["command_topic"] != "sp/growatt/clock_sync/set" || m["payload_press"] != "now" || m["unique_id"] != "sp_growatt_clock_sync" {
		t.Fatalf("button: %v", m)
	}
	num, _ := entityByRel(es, "growatt/export_limit_rate")
	m = discoveryConfig(num, "sp", "1.0.0")
	if m["state_topic"] != "sp/growatt/export_limit_rate/state" || m["command_topic"] != "sp/growatt/export_limit_rate/set" ||
		m["min"] != -100.0 || m["max"] != 100.0 || m["step"] != 0.1 || m["unit_of_measurement"] != "%" {
		t.Fatalf("number: %v", m)
	}
	sel, _ := entityByRel(es, "growatt/eps_frequency")
	m = discoveryConfig(sel, "sp", "1.0.0")
	if opts, _ := m["options"].([]string); len(opts) != 2 || opts[0] != "50 Hz" {
		t.Fatalf("select: %v", m)
	}
	sensor, _ := entityByRel(es, "growatt/serial")
	m = discoveryConfig(sensor, "sp", "1.0.0")
	if _, ok := m["command_topic"]; ok || m["entity_category"] != "diagnostic" {
		t.Fatalf("sensor: %v", m)
	}
}

func TestUnsetSlotValue(t *testing.T) {
	for kind, want := range map[string]string{"bool": "false", "priority": "Load first", "clock": "00:00"} {
		if got := unsetSlotValue(kind); got != want {
			t.Errorf("%s: %q, want %q", kind, got, want)
		}
	}
}
