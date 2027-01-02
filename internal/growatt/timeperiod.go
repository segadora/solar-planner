package growatt

import (
	"context"
	"fmt"
	"time"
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

// writePeriod writes period (0-based) as p, the start and end registers, and
// returns once it reads back as written, with what it reads. On the
// time-period firmware the period's extended register follows, with p's
// priority as the mode and every day, committing the write. Called with mu
// held.
func (d *Device) writePeriod(ctx context.Context, period int, p [2]uint16) ([2]uint16, error) {
	reg := touStart(period)
	if d.firmware == nil || d.firmware() != FirmwareTimePeriod {
		after, err := d.writeApplied(ctx, reg, p[:])
		if len(after) != 2 {
			return [2]uint16{}, err
		}
		return [2]uint16{after[0], after[1]}, err
	}
	if err := d.c.WriteRegisters(ctx, reg, p[:]); err != nil {
		return [2]uint16{}, err
	}
	ext := regTimePeriodMode + uint16(period)
	mode := (p[0] & touPriMask) >> touPriShift
	if err := d.c.WriteRegisters(ctx, ext, []uint16{mode<<timePeriodModeShift | everyDay}); err != nil {
		return [2]uint16{}, fmt.Errorf("commit time period %d (register %d): %w", period+1, ext, err)
	}
	deadline := time.Now().Add(d.applyTimeout)
	for {
		after, err := d.c.ReadHolding(ctx, reg, 2)
		if err != nil {
			return [2]uint16{}, fmt.Errorf("read back: %w", err)
		}
		got := [2]uint16{after[0], after[1]}
		if got == p {
			return got, nil
		}
		if !time.Now().Before(deadline) {
			return got, fmt.Errorf("register %d: %w", reg, ErrNotApplied)
		}
		select {
		case <-ctx.Done():
			return got, ctx.Err()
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
