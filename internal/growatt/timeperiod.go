package growatt

import (
	"context"
	"fmt"
	"strings"
	"time"

	"solar-planner/internal/planner"
)

// The time-period firmware: Growatt firmware from late 2026 (VPP protocol
// 2.05, holding 3069 = 309) whose app shows "Time period" slots with weekdays
// instead of the classic Battery first/Grid first periods. Measured on a MOD
// TL3-XH through a ShineWiLan-X2:
//
//   - A write of a period's start/end registers (3038–3059) is acknowledged
//     but held back: it reads as before until the period's extended register
//     (3332 + period, one per period) is written, which commits it, even
//     with the value it already holds.
//   - The extended register carries the mode in bits 7–10 (0 Load first,
//     1 Battery first, 2 Grid first, 4 Idle charge, 6 Idle; the classic
//     priority bits then mirror it) and the weekdays in bits 0–6, Monday
//     first. 0 there is refused (exception 0), so Load first every day is
//     written as all seven weekdays.
//   - The inverter-wide settings (3036, 3037, 3047–3049) apply directly.

// Firmware is how the inverter takes its time-of-use periods.
type Firmware int

const (
	// FirmwareClassic writes a period's two registers and that is it.
	FirmwareClassic Firmware = iota
	// FirmwareTimePeriod also writes the period's extended register, which
	// commits the period.
	FirmwareTimePeriod
)

const (
	// regTimePeriodMode is period 1's extended register; period n is
	// regTimePeriodMode + n − 1.
	regTimePeriodMode = 3332
	// timePeriodModeShift is where the mode sits in it (bits 7–10).
	timePeriodModeShift = 7
	// everyDay is all seven weekday bits: the app's periods run daily.
	everyDay = 0x7F
)

// The extended register's modes beyond the classic priorities.
const (
	modeIdleCharge = 4
	modeIdle       = 6
)

// The page's names for them.
const (
	IdleCharge = "Idle charge"
	Idle       = "Idle"
)

// weekdays name the extended register's day bits, bit 0 first.
var weekdays = [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// timePeriod reports whether the time-period firmware is selected. Called
// with mu held.
func (d *Device) timePeriod() bool {
	return d.firmware != nil && d.firmware() == FirmwareTimePeriod
}

// Firmware is the selected firmware.
func (d *Device) Firmware() Firmware {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timePeriod() {
		return FirmwareTimePeriod
	}
	return FirmwareClassic
}

// String is the setting's value: "classic" or "time_period".
func (f Firmware) String() string {
	if f == FirmwareTimePeriod {
		return "time_period"
	}
	return "classic"
}

// Priorities are the priorities a period can be written with on f.
func (f Firmware) Priorities() []string {
	p := []string{planner.LoadFirst.String(), planner.BatteryFirst.String(), planner.GridFirst.String()}
	if f == FirmwareTimePeriod {
		// Idle (mode 6) is shown when the app set it but the inverter
		// refuses it over Modbus (exception 0), so it isn't offered.
		p = append(p, IdleCharge)
	}
	return p
}

// periodMode is the extended register mode for a page priority, with the
// classic priority bits that mirror it (Idle charge mirrors as Load first).
func periodMode(f Firmware, priority string) (mode, classic uint16, err error) {
	if f == FirmwareTimePeriod && strings.EqualFold(priority, IdleCharge) {
		return modeIdleCharge, touLoadFirst, nil
	}
	if strings.EqualFold(priority, Idle) {
		return 0, 0, fmt.Errorf("the inverter refuses %s over Modbus; set it in the Growatt app", Idle)
	}
	pri, err := touPriority(priority)
	return pri, pri, err
}

// withExtended completes a period read on the time-period firmware with its
// extended register: the mode (Idle charge and Idle read as Load first in
// the classic registers) and the weekdays, nil for every day.
func withExtended(p TouPeriod, ext uint16) TouPeriod {
	switch ext >> timePeriodModeShift & 0xF {
	case modeIdleCharge:
		p.Priority = IdleCharge
	case modeIdle:
		p.Priority = Idle
	}
	if days := ext & everyDay; days != everyDay && days != 0 {
		p.Days = []string{}
		for i, n := range weekdays {
			if days&(1<<i) != 0 {
				p.Days = append(p.Days, n)
			}
		}
	}
	return p
}

// writePeriod writes period (0-based) as p, the start and end registers, and
// returns once it reads back as written, with what it reads. On the
// time-period firmware the period's extended register follows, which
// commits the write: mode (nil: p's priority) with every day, or with the
// days the register has when keepDays. The second result is the extended
// register as read back (0 on the classic firmware). Called with mu held.
func (d *Device) writePeriod(ctx context.Context, period int, p [2]uint16, mode *uint16, keepDays bool) ([2]uint16, uint16, error) {
	reg := touStart(period)
	if !d.timePeriod() {
		after, err := d.writeApplied(ctx, reg, p[:])
		if len(after) != 2 {
			return [2]uint16{}, 0, err
		}
		return [2]uint16{after[0], after[1]}, 0, err
	}
	ext := regTimePeriodMode + uint16(period)
	m := (p[0] & touPriMask) >> touPriShift
	if mode != nil {
		m = *mode
	}
	days := uint16(everyDay)
	if keepDays {
		cur, err := d.c.ReadHolding(ctx, ext, 1)
		if err != nil {
			return [2]uint16{}, 0, fmt.Errorf("read time period %d (register %d): %w", period+1, ext, err)
		}
		if len(cur) == 1 && cur[0]&everyDay != 0 {
			days = cur[0] & everyDay
		}
	}
	want := m<<timePeriodModeShift | days
	if err := d.c.WriteRegisters(ctx, reg, p[:]); err != nil {
		return [2]uint16{}, 0, err
	}
	if err := d.c.WriteRegisters(ctx, ext, []uint16{want}); err != nil {
		return [2]uint16{}, 0, fmt.Errorf("commit time period %d (register %d): %w", period+1, ext, err)
	}
	deadline := time.Now().Add(d.applyTimeout)
	for {
		after, err := d.c.ReadHolding(ctx, reg, 2)
		if err != nil {
			return [2]uint16{}, 0, fmt.Errorf("read back: %w", err)
		}
		e, err := d.c.ReadHolding(ctx, ext, 1)
		if err != nil || len(e) != 1 {
			return [2]uint16{}, 0, fmt.Errorf("read back register %d: %w", ext, err)
		}
		got := [2]uint16{after[0], after[1]}
		if got == p && e[0] == want {
			return got, e[0], nil
		}
		if !time.Now().Before(deadline) {
			if got != p {
				return got, e[0], fmt.Errorf("register %d: %w", reg, ErrNotApplied)
			}
			return got, e[0], fmt.Errorf("register %d: %w", ext, ErrNotApplied)
		}
		select {
		case <-ctx.Done():
			return got, e[0], ctx.Err()
		case <-time.After(applyPoll):
		}
	}
}

// SetFirmware sets how periods are written; f is asked at every period write
// (nil: classic), so a changed setting applies without rebuilding the device.
func (d *Device) SetFirmware(f func() Firmware) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.firmware = f
}
