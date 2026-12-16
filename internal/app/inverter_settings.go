package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"solar-planner/internal/growatt"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// The inverter settings page (Inverter → Settings): every documented holding
// register of the Growatt read and written directly over Modbus, and a raw
// dump of all register ranges. Writes follow the rules of the MQTT settings
// (SetInverterSetting): refused in a read-only environment and while the
// guard is tripped; the settings the planner manages (Managed, and the
// time-of-use period 1, planner.PlanSlots) are refused while an AI plan is applied or while
// automatic control or an override is on. Every write is serialised with the
// planner's by the control lock and logged.

// errGuardTrippedSetting refuses a manual write while the guard holds the
// inverter.
var errGuardTrippedSetting = errors.New("the overcurrent guard is tripped; release it before changing inverter settings")

// plannerManages reports whether the planner writes its inverter settings and
// work mode slot (1, planner.PlanSlots) now: automatic control or an active
// override.
func (a *App) plannerManages(now time.Time) (managed bool, err error) {
	set, err := a.settingsErr()
	if err != nil {
		return false, fmt.Errorf("read settings: %w", err)
	}
	managed = set.AutoControl
	if a.Planner != nil {
		ov, err := a.Planner.Store().Override()
		if err != nil {
			return false, err
		}
		managed = managed || ov.Active(now)
	}
	return managed, nil
}

// PlannerManagesInverter is plannerManages for the settings page: whether the
// Managed settings and the planner's time-of-use periods are locked now.
func (a *App) PlannerManagesInverter(now time.Time) bool {
	managed, err := a.plannerManages(now)
	if err != nil {
		return true // unknown: show them locked
	}
	return managed || a.CheckAILock(now) != nil
}

// checkManualWrite applies the write rules; owned is true for a setting the
// planner manages.
func (a *App) checkManualWrite(now time.Time, owned bool, what string) error {
	if a.ReadOnly {
		return ErrReadOnly
	}
	if a.guardTripped() {
		return errGuardTrippedSetting
	}
	if !owned {
		return nil
	}
	if err := a.CheckAILock(now); err != nil {
		return err
	}
	managed, err := a.plannerManages(now)
	if err != nil {
		return err
	}
	if managed {
		return fmt.Errorf("the planner manages %s while automatic control or an override is on", what)
	}
	return nil
}

// growattDevice is the Growatt connection, or solar.ErrNotConfigured.
func (a *App) growattDevice() (*growatt.Device, error) {
	a.refreshInverter()
	a.growattMu.Lock()
	defer a.growattMu.Unlock()
	if a.growatt == nil {
		return nil, solar.ErrNotConfigured
	}
	return a.growatt, nil
}

// InverterSettings reads every setting the page shows.
func (a *App) InverterSettings(ctx context.Context) (*growatt.SettingsView, error) {
	d, err := a.growattDevice()
	if err != nil {
		return nil, err
	}
	return d.ReadSettings(ctx)
}

// InverterRegisters reads the raw register ranges.
func (a *App) InverterRegisters(ctx context.Context) ([]growatt.Block, error) {
	d, err := a.growattDevice()
	if err != nil {
		return nil, err
	}
	return d.Registers(ctx)
}

// WriteInverterSetting writes one setting by its catalog id. "now" sets the
// clock to the app's local time. source is the log's (manual, mqtt).
func (a *App) WriteInverterSetting(ctx context.Context, id, value, source string) (growatt.SettingValue, error) {
	s, ok := growatt.SettingByID(id)
	if !ok {
		return growatt.SettingValue{}, fmt.Errorf("unknown inverter setting %q", id)
	}
	now := a.now()
	if err := a.checkManualWrite(now, s.Managed, s.Label); err != nil {
		return growatt.SettingValue{}, err
	}
	d, err := a.growattDevice()
	if err != nil {
		return growatt.SettingValue{}, err
	}
	if id == "clock" && value == "now" {
		value = now.Format(growatt.ClockLayout)
	}
	unlock := a.lockControl()
	got, err := d.WriteSetting(ctx, id, value)
	unlock()
	a.LogEvent("control", source, "inverter setting", fmt.Sprintf("%s → %s", s.Label, value), err)
	a.inverterWritten()
	return got, err
}

// WriteInverterTou writes one time-of-use period (1-based).
func (a *App) WriteInverterTou(ctx context.Context, n int, enabled bool, priority, start, end string) (growatt.TouPeriod, error) {
	now := a.now()
	if a.ReadOnly {
		return growatt.TouPeriod{}, ErrReadOnly
	}
	what := fmt.Sprintf("time-of-use period %d", n)
	if err := a.checkManualWrite(now, n <= planner.PlanSlots, what); err != nil {
		return growatt.TouPeriod{}, err
	}
	d, err := a.growattDevice()
	if err != nil {
		return growatt.TouPeriod{}, err
	}
	unlock := a.lockControl()
	got, err := d.WriteTou(ctx, n, enabled, priority, start, end)
	unlock()
	state := "off"
	if enabled {
		state = "on"
	}
	a.LogEvent("control", "manual", "inverter setting", fmt.Sprintf("%s → %s %s–%s, %s", what, priority, start, end, state), err)
	a.inverterWritten()
	return got, err
}

// now is the current time in the app's zone.
func (a *App) now() time.Time {
	if a.Location == nil {
		return time.Now()
	}
	return time.Now().In(a.Location)
}

// inverterWritten makes the next reads see a write from the settings page or
// MQTT: the cached status (the planner's settings and periods) is dropped and
// the MQTT bridge reads the settings again.
func (a *App) inverterWritten() {
	a.invalidateStatus()
	if b := a.mqtt.Load(); b != nil {
		b.refreshGrowatt()
		b.poke()
	}
}
