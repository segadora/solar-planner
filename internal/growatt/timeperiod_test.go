package growatt

import (
	"context"
	"errors"
	"testing"
	"time"

	"solar-planner/internal/solar"
)

func timePeriodDevice(t *testing.T, b *bank) *Device {
	t.Helper()
	d := fakeDevice(t, b)
	d.SetFirmware(func() Firmware { return FirmwareTimePeriod })
	d.applyTimeout = 500 * time.Millisecond
	return d
}

// The classic write path on the time-period firmware is what fh's apply-plan
// ran into: every period write is acknowledged and none applies.
func TestClassicWritesOnTimePeriodFirmwareAreNotApplied(t *testing.T) {
	b := timePeriodBank()
	d := fakeDevice(t, b)
	d.applyTimeout = 300 * time.Millisecond
	err := d.Set(context.Background(), solar.SlotTopic(1, "start"), "00:30")
	if !errors.Is(err, ErrNotApplied) {
		t.Fatalf("err = %v, want ErrNotApplied", err)
	}
}

// With the time-period firmware selected, the planner's slot writes apply:
// the period's registers, then its extended register, which commits them.
func TestTimePeriodFirmwareSetSlot(t *testing.T) {
	b := timePeriodBank()
	d := timePeriodDevice(t, b)
	ctx := context.Background()
	for _, s := range [][2]string{
		{"work_mode_slot_2_enabled", "false"},
		{"work_mode_slot_2_priority", "Grid first"},
		{"work_mode_slot_2_start", "09:00"},
		{"work_mode_slot_2_end", "09:29"},
		{"work_mode_slot_2_enabled", "true"},
		// Load first is mode 0: written as every day, since 0 is refused.
		{"work_mode_slot_1_priority", "Load first"},
	} {
		if err := d.Set(ctx, solar.Inverter+"/"+s[0], s[1]); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
	}
	st, err := d.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sl := st.Slots[2]; !sl.Enabled || sl.Priority != "Grid first" || sl.Start != "09:00" || sl.End != "09:29" {
		t.Fatalf("slot 2 after the writes: %+v", sl)
	}
	if sl := st.Slots[1]; !sl.Enabled || sl.Priority != "Load first" || sl.Start != "14:30" || sl.End != "14:59" {
		t.Fatalf("slot 1 after the writes: %+v", sl)
	}
	if got, want := b.getHolding(regTimePeriodMode+1), uint16(touGridFirst<<timePeriodModeShift|everyDay); got != want {
		t.Fatalf("slot 2 extended register = %#04x, want %#04x", got, want)
	}
	if got, want := b.getHolding(regTimePeriodMode), uint16(everyDay); got != want {
		t.Fatalf("slot 1 extended register = %#04x, want %#04x", got, want)
	}
}

// The settings page's period write goes the same way.
func TestTimePeriodFirmwareWriteTou(t *testing.T) {
	b := timePeriodBank()
	d := timePeriodDevice(t, b)
	got, err := d.WriteTou(context.Background(), 3, true, "Battery first", "22:00", "23:59")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Priority != "Battery first" || got.Start != "22:00" || got.End != "23:59" {
		t.Fatalf("period 3 = %+v", got)
	}
	if got, want := b.getHolding(regTimePeriodMode+2), uint16(touBatFirst<<timePeriodModeShift|everyDay); got != want {
		t.Fatalf("period 3 extended register = %#04x, want %#04x", got, want)
	}
}

// A commit the inverter refuses is the write's error, not a silent success.
func TestTimePeriodFirmwareRefusedCommit(t *testing.T) {
	b := timePeriodBank()
	b.refuse = func(fc byte, addr, _ uint16) bool { return fc == 16 && addr == regTimePeriodMode }
	d := timePeriodDevice(t, b)
	err := d.Set(context.Background(), solar.SlotTopic(1, "start"), "00:30")
	if err == nil {
		t.Fatal("a refused commit reported no error")
	}
}
