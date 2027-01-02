package planner

import (
	"net/url"
	"testing"
)

// The automatic control form sets the inverter firmware; a form without it
// (an older page) keeps the saved one, and an unknown value is refused.
func TestControlFromFormFirmware(t *testing.T) {
	st := DefaultSettings()
	if st.TimePeriodFirmware() {
		t.Fatal("the default is the classic firmware")
	}
	st, err := ControlFromForm(url.Values{"auto_control": {"on"}, "inverter_firmware": {"time_period"}}, st)
	if err != nil || !st.AutoControl || !st.TimePeriodFirmware() {
		t.Fatalf("time period: %+v, %v", st, err)
	}
	st, err = ControlFromForm(url.Values{"auto_control": {"on"}}, st)
	if err != nil || !st.TimePeriodFirmware() {
		t.Fatalf("a form without the field changed it: %q, %v", st.InverterFirmware, err)
	}
	st, err = ControlFromForm(url.Values{"inverter_firmware": {"classic"}}, st)
	if err != nil || st.TimePeriodFirmware() {
		t.Fatalf("classic: %q, %v", st.InverterFirmware, err)
	}
	if _, err = ControlFromForm(url.Values{"inverter_firmware": {"v9"}}, st); err == nil {
		t.Fatal("an unknown firmware was accepted")
	}
}
