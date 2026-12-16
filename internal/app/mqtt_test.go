package app

import (
	"strings"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

func TestNormalizeInverterValue(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		bad            bool
	}{
		{"battery_first_charge_rate", "79.6", "80", false},
		{"battery_first_charge_rate", "101", "", true},
		{"battery_first_charge_rate", "x", "", true},
		{"battery_first_stop_charge", "10", "", true}, // the inverter rejects below 15
		{"battery_first_stop_charge", "15", "15", false},
		{"battery_first_grid_charge", "on", "Enabled", false},
		{"battery_first_grid_charge", "Disabled", "Disabled", false},
		{"battery_first_grid_charge", "maybe", "", true},
		{"work_mode_slot_2_enabled", "ON", "true", false},
		{"work_mode_slot_2_priority", "battery_first", "Battery first", false},
		{"work_mode_slot_2_priority", "grid first", "Grid first", false},
		{"work_mode_slot_2_priority", "solar first", "", true},
		{"work_mode_slot_3_start", "7:05", "07:05", false},
		{"work_mode_slot_3_end", "24:00", "", true},
	} {
		s, ok := findInverterSetting(tc.name)
		if !ok {
			t.Fatalf("%s: not a setting", tc.name)
		}
		got, err := normalizeInverterValue(s, tc.in)
		if tc.bad != (err != nil) || got != tc.want {
			t.Errorf("%s %q = %q, %v; want %q (error %v)", tc.name, tc.in, got, err, tc.want, tc.bad)
		}
	}
	if _, ok := findInverterSetting("work_mode_slot_8_enabled"); !ok {
		t.Error("slot 8 is on the inverter")
	}
	if _, ok := findInverterSetting("work_mode_slot_9_enabled"); ok {
		t.Error("slot 9 is not on the inverter")
	}
	if _, ok := findInverterSetting("device_mode"); ok {
		t.Error("device_mode is read-only")
	}
}

func mqttTestApp(t *testing.T, auto bool) (*App, *fakeInv) {
	t.Helper()
	a := lockTestApp(t)
	inv := &fakeInv{vals: map[string]string{}}
	a.inv, a.sleep = inv, func(time.Duration) {}
	set := planner.DefaultSettings()
	set.AutoControl = auto
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	return a, inv
}

// With automatic control on, the planner owns the inverter-wide settings and
// work mode slot 1; slots 2–8 are the user's.
func TestSetInverterSettingRespectsThePlanner(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, _ := mqttTestApp(t, true)
	for name, v := range map[string]string{"battery_first_charge_rate": "50", "work_mode_slot_1_enabled": "true"} {
		if _, err := a.SetInverterSetting(name, v, "mqtt", now); err == nil || !strings.Contains(err.Error(), "manages") {
			t.Errorf("%s: err = %v, want refused as managed", name, err)
		}
	}
	for name, v := range map[string]string{"work_mode_slot_4_start": "06:30", "work_mode_slot_8_enabled": "true"} {
		if _, err := a.SetInverterSetting(name, v, "mqtt", now); err != nil {
			t.Errorf("%s: %v, want the user's slot written", name, err)
		}
	}

	// Without control and override, everything is the user's.
	a, inv := mqttTestApp(t, false)
	if _, err := a.SetInverterSetting("battery_first_charge_rate", "40", "mqtt", now); err != nil {
		t.Fatal(err)
	}
	if got := inv.vals[solar.Inverter+"/battery_first_charge_rate"]; got != "40" {
		t.Fatalf("charge rate = %q, want 40", got)
	}
	// A manual override makes the planner the owner again.
	if err := a.Planner.Store().SaveOverride(&planner.Override{Kind: "manual", Mode: "load_first", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetInverterSetting("battery_first_charge_rate", "40", "mqtt", now); err == nil {
		t.Fatal("a write went through under a manual override")
	}
}

func TestSetInverterSettingRefusedWhileGuardTripped(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, inv := mqttTestApp(t, false)
	if err := a.Planner.Store().SetGuardTripped(now, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetInverterSetting("work_mode_slot_2_enabled", "true", "mqtt", now); err == nil {
		t.Fatal("written while the guard is tripped")
	}
	if len(inv.attempted) != 0 {
		t.Fatalf("attempted %v", inv.attempted)
	}
}

func TestMQTTCommandRawWritesNeedTheSwitch(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, inv := mqttTestApp(t, false)
	b := &mqttBridge{a: a}
	if _, err := b.command("inverter_1/work_mode_slot_2_enabled", "true", now); err == nil {
		t.Fatal("raw write accepted with inverter writes off")
	}
	b.writes = true
	if _, err := b.command("inverter_1/work_mode_slot_2_enabled", "true", now); err != nil {
		t.Fatal(err)
	}
	if len(inv.attempted) != 1 {
		t.Fatalf("attempted %v", inv.attempted)
	}
	if _, err := b.command("total/pv_power", "1", now); err == nil {
		t.Fatal("a live value was settable")
	}
	if _, err := b.command("planner/override_duration", "90", now); err != nil || b.overrideMin != 90 {
		t.Fatalf("override_duration: %v, %d", err, b.overrideMin)
	}
	if _, err := b.command("planner/override_mode", "ai", now); err == nil {
		t.Fatal("ai accepted as a manual mode")
	}
}

// Turning automatic control off turns the planner's slot 1 off (it would
// repeat every day) and leaves the user's slots.
func TestMQTTCommandAutoControlOffTurnsSlotsOff(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, _ := mqttTestApp(t, true)
	inv := newLiveInv()
	inv.slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "01:00", End: "04:59"}
	inv.slots[3] = solar.Slot{N: 3, Enabled: true, Priority: "Grid first", Start: "17:00", End: "18:59"}
	inv.slots[5] = solar.Slot{N: 5, Enabled: true, Priority: "Battery first", Start: "03:00", End: "03:59"}
	a.inv = inv
	b := &mqttBridge{a: a}
	if _, err := b.command("planner/auto_control", "OFF", now); err != nil {
		t.Fatal(err)
	}
	if set := a.settings(); set.AutoControl {
		t.Fatal("automatic control still on")
	}
	if inv.slots[1].Enabled {
		t.Fatalf("slot 1 still on; writes %v", inv.writes)
	}
	if !inv.slots[3].Enabled || !inv.slots[5].Enabled {
		t.Fatalf("the user's slots were turned off; writes %v", inv.writes)
	}

	if _, err := b.command("planner/auto_control", "maybe", now); err == nil {
		t.Fatal("a bad payload was accepted")
	}
}

func TestCurrentBlocks(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	bs := []planner.Block{
		{Start: t0, End: t0.Add(time.Hour), Label: "A"},
		{Start: t0.Add(time.Hour), End: t0.Add(2 * time.Hour), Label: "B"},
	}
	if cur, next := currentBlocks(bs, t0.Add(10*time.Minute)); cur == nil || cur.Label != "A" || next == nil || next.Label != "B" {
		t.Fatalf("in A: %v %v", cur, next)
	}
	if cur, next := currentBlocks(bs, t0.Add(90*time.Minute)); cur == nil || cur.Label != "B" || next != nil {
		t.Fatalf("in B: %v %v", cur, next)
	}
	if cur, next := currentBlocks(bs, t0.Add(-time.Minute)); cur != nil || next == nil || next.Label != "A" {
		t.Fatalf("before: %v %v", cur, next)
	}
}

func TestMetricEntity(t *testing.T) {
	e := metricEntity("total/battery_state_of_charge", "%")
	if e.DeviceClass != "battery" || e.Name != "Total battery state of charge" {
		t.Fatalf("%+v", e)
	}
	if e := metricEntity("inverter_1/energy_today", "kWh"); e.StateClass != "total_increasing" {
		t.Fatalf("%+v", e)
	}
	if !isInverterSetting("inverter_1/battery_first_stop_charge") || isInverterSetting("inverter_1/pv_power") {
		t.Fatal("isInverterSetting")
	}
}
