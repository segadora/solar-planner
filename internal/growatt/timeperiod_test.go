package growatt

import (
	"context"
	"errors"
	"slices"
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

// The settings page reads the mode and weekdays from the extended registers:
// Idle charge and Idle (which the classic registers show as Load first) and
// the days a period runs.
func TestTimePeriodFirmwareReadSettings(t *testing.T) {
	b := timePeriodBank()
	// Period 2: enabled, 06:00–07:00, Idle charge on Monday and Wednesday.
	b.holding[touStart(1)] = touEnable | 6<<touHourShift
	b.holding[touStart(1)+1] = 7 << touHourShift
	b.holding[regTimePeriodMode+1] = 4<<timePeriodModeShift | 1<<0 | 1<<2
	// Period 3: Idle, weekends.
	b.holding[touStart(2)] = 20 << touHourShift
	b.holding[touStart(2)+1] = 21 << touHourShift
	b.holding[regTimePeriodMode+2] = 6<<timePeriodModeShift | 1<<5 | 1<<6
	d := timePeriodDevice(t, b)
	v, err := d.ReadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.Firmware != "time_period" {
		t.Errorf("firmware = %q", v.Firmware)
	}
	if want := []string{"Load first", "Battery first", "Grid first", "Idle charge"}; !slices.Equal(v.Priorities, want) {
		t.Errorf("priorities = %v, want %v", v.Priorities, want)
	}
	p1, p2, p3 := v.Tou[0], v.Tou[1], v.Tou[2]
	if p1.Priority != "Battery first" || p1.Days != nil {
		t.Errorf("period 1 = %+v, want Battery first every day", p1)
	}
	if !p2.Enabled || p2.Priority != "Idle charge" || p2.Start != "06:00" || !slices.Equal(p2.Days, []string{"Mon", "Wed"}) {
		t.Errorf("period 2 = %+v", p2)
	}
	if p3.Priority != "Idle" || !slices.Equal(p3.Days, []string{"Sat", "Sun"}) {
		t.Errorf("period 3 = %+v", p3)
	}
}

// Classic firmware: the page offers the classic priorities and no weekdays.
func TestClassicReadSettingsHasNoWeekdays(t *testing.T) {
	d := fakeDevice(t, testBank())
	v, err := d.ReadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.Firmware != "classic" || !slices.Equal(v.Priorities, []string{"Load first", "Battery first", "Grid first"}) || v.Tou[0].Days != nil {
		t.Fatalf("firmware %q, priorities %v, period 1 days %v", v.Firmware, v.Priorities, v.Tou[0].Days)
	}
}

// Saving a period on the page keeps the weekdays set in the Growatt app, and
// can set Idle charge; Idle, which the inverter refuses, is refused before
// anything is written.
func TestTimePeriodFirmwareWriteTouKeepsWeekdays(t *testing.T) {
	b := timePeriodBank()
	b.holding[regTimePeriodMode+1] = touBatFirst<<timePeriodModeShift | 1<<1 // Battery first, Tuesday
	d := timePeriodDevice(t, b)
	ctx := context.Background()
	got, err := d.WriteTou(ctx, 2, true, "Grid first", "09:00", "10:00")
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != "Grid first" || !slices.Equal(got.Days, []string{"Tue"}) {
		t.Fatalf("period 2 = %+v", got)
	}
	if v, want := b.getHolding(regTimePeriodMode+1), uint16(touGridFirst<<timePeriodModeShift|1<<1); v != want {
		t.Fatalf("extended register = %#04x, want %#04x", v, want)
	}
	got, err = d.WriteTou(ctx, 2, true, "Idle charge", "09:00", "10:00")
	if err != nil || got.Priority != "Idle charge" {
		t.Fatalf("idle charge: %+v, %v", got, err)
	}
	if _, err = d.WriteTou(ctx, 2, true, "Idle", "09:00", "10:00"); err == nil {
		t.Fatal("Idle was accepted")
	}
	if v := b.getHolding(regTimePeriodMode + 1); v>>timePeriodModeShift != 4 {
		t.Fatalf("a refused Idle changed the register: %#04x", v)
	}
	// Idle charge is not a priority on the classic firmware.
	d.SetFirmware(nil)
	if _, err = d.WriteTou(ctx, 3, true, "Idle charge", "09:00", "10:00"); err == nil {
		t.Fatal("Idle charge accepted on the classic firmware")
	}
}

// The register dump names the extended registers.
func TestRegistersNameTheExtendedPeriods(t *testing.T) {
	d := timePeriodDevice(t, timePeriodBank())
	blocks, err := d.Registers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, blk := range blocks {
		for _, r := range blk.Registers {
			if blk.Space == "holding" && r.Reg == 3333 && r.Name != "" {
				return
			}
		}
	}
	t.Fatal("holding 3333 has no name")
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
