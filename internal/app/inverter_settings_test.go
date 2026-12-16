package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// The settings page follows the MQTT write rules. A write the rules allow
// reaches the device lookup, which without a serial server address is
// solar.ErrNotConfigured: that is how these tests see it got through.
func TestInverterSettingsWriteRules(t *testing.T) {
	ctx := context.Background()
	allowed := func(err error) bool { return errors.Is(err, solar.ErrNotConfigured) }

	// Automatic control on: the planner's settings and period 1 are
	// refused; everything else, the other periods too, goes through.
	a, _ := mqttTestApp(t, true)
	if _, err := a.WriteInverterSetting(ctx, "battery_first_charge_rate", "50", "manual"); err == nil || !strings.Contains(err.Error(), "manages") {
		t.Fatalf("managed setting: %v", err)
	}
	if _, err := a.WriteInverterTou(ctx, 1, true, "Battery first", "01:00", "01:29"); err == nil || !strings.Contains(err.Error(), "manages") {
		t.Fatalf("planner period 1: %v", err)
	}
	for _, n := range []int{2, 8} {
		if _, err := a.WriteInverterTou(ctx, n, true, "Battery first", "01:00", "01:29"); !allowed(err) {
			t.Fatalf("the user's period %d: %v", n, err)
		}
	}
	if _, err := a.WriteInverterSetting(ctx, "export_limit", "0", "manual"); !allowed(err) {
		t.Fatalf("an unmanaged setting: %v", err)
	}
	if !a.PlannerManagesInverter(time.Now()) {
		t.Fatal("PlannerManagesInverter = false with automatic control on")
	}

	// Without control everything is the user's.
	a, _ = mqttTestApp(t, false)
	if _, err := a.WriteInverterSetting(ctx, "battery_first_charge_rate", "50", "manual"); !allowed(err) {
		t.Fatalf("managed setting without control: %v", err)
	}
	if a.PlannerManagesInverter(time.Now()) {
		t.Fatal("managed without control")
	}
	// A manual override hands them back to the planner.
	if err := a.Planner.Store().SaveOverride(&planner.Override{Kind: "manual", Mode: "load_first", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteInverterSetting(ctx, "battery_first_charge_rate", "50", "manual"); err == nil || !strings.Contains(err.Error(), "manages") {
		t.Fatalf("managed setting under an override: %v", err)
	}

	// A tripped guard refuses every write.
	a, _ = mqttTestApp(t, false)
	if err := a.Planner.Store().SetGuardTripped(time.Now(), "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteInverterSetting(ctx, "export_limit", "0", "manual"); !errors.Is(err, errGuardTrippedSetting) {
		t.Fatalf("guard tripped: %v", err)
	}
	if _, err := a.WriteInverterTou(ctx, 2, true, "Load first", "01:00", "01:29"); !errors.Is(err, errGuardTrippedSetting) {
		t.Fatalf("guard tripped, period: %v", err)
	}

	if _, err := a.WriteInverterSetting(ctx, "nope", "1", "manual"); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("unknown setting: %v", err)
	}
}
