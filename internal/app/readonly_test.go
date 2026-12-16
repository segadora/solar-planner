package app

import (
	"context"
	"errors"
	"testing"
)

// A read-only instance (staging) reads the inverter but refuses every write,
// the charger buttons included, and the apply job reports it as skipped.
func TestReadOnlyRefusesWrites(t *testing.T) {
	a := &App{ReadOnly: true, inverterWired: true}
	if err := a.Inverter().Set("inverter_1/work_mode_slot_1_enabled", "true"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Set = %v, want ErrReadOnly", err)
	}
	if err := a.inverter().Set("inverter_1/work_mode_slot_1_enabled", "true"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("control path Set = %v, want ErrReadOnly", err)
	}
	if err := a.CarCharge(context.Background(), "start"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("CarCharge = %v, want ErrReadOnly", err)
	}
	if err := a.CarSetMode(context.Background(), "now"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("CarSetMode = %v, want ErrReadOnly", err)
	}
	if _, err := a.WriteInverterSetting(context.Background(), "eps", "on", "manual"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("WriteInverterSetting = %v, want ErrReadOnly", err)
	}
	if _, err := a.WriteInverterTou(context.Background(), 1, true, "Load first", "00:00", "00:29"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("SetInverterTou = %v, want ErrReadOnly", err)
	}
	if !isSkip(ErrReadOnly) {
		t.Fatal("a refused write is a skip, not a failed job")
	}
}

func TestControlEnabled(t *testing.T) {
	for v, want := range map[string]bool{"": true, "true": true, "1": true, "false": false, "0": false, "flase": false} {
		t.Setenv("CONTROL_ENABLED", v)
		if got := controlEnabled(); got != want {
			t.Errorf("CONTROL_ENABLED=%q: %v, want %v", v, got, want)
		}
	}
}
