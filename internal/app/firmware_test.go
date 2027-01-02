package app

import (
	"testing"

	"solar-planner/internal/growatt"
	"solar-planner/internal/planner"
)

// The Growatt device asks the saved settings for the firmware at each period
// write, so a change on the settings page applies without a rebuild; the
// settings failing to load reads as classic.
func TestInverterFirmwareFollowsTheSettings(t *testing.T) {
	a := lockTestApp(t)
	if got := a.inverterFirmware(); got != growatt.FirmwareClassic {
		t.Fatalf("default: %v", got)
	}
	st := planner.DefaultSettings()
	st.InverterFirmware = planner.FirmwareTimePeriod
	if err := a.Planner.Store().SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	if got := a.inverterFirmware(); got != growatt.FirmwareTimePeriod {
		t.Fatalf("after saving time_period: %v", got)
	}
	if got := (&App{}).inverterFirmware(); got != growatt.FirmwareClassic {
		t.Fatalf("no planner: %v", got)
	}
}
