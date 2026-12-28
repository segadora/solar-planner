package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/evopt"
	"solar-planner/internal/growatt"
	"solar-planner/internal/jobs"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// Automatic control: the planner owns work mode slot 1 (planner.PlanSlots).
// Slot 1 holds the plan's current stretch: the mode running now, from where
// that run starts to where it ends, cut at midnight (planner.CurrentWorkSlot).
// Slots 2–8 are the user's and never written; the inverter runs the first
// enabled slot covering the time of day, so slot 1 outranks them while it is
// on, and a user's slot runs when slot 1 is off. Load first is the inverter's
// default: slot 1 off.
// Slot 1 only changes when the mode running now changes, a rebuilt plan ends
// the run elsewhere, an override starts or ends, or the day turns.
// apply-plan runs every minute: it puts back a slot the inverter lost and
// sets the inverter-wide settings (grid charge, charge rate, stop charge,
// Grid first rate and stop) for the half hour running now, which is what
// tells charging from holding inside a Battery first stretch. Slot 1 stays
// on the inverter when the app stops, and repeats daily until it runs again.
//
// The guard, the floor and car charging change the current half hour only:
// Load first turns slot 1 off, another mode takes slot 1's window or, when
// the plan runs Load first, slot 1 for the half hour (e.g. 14:00–14:29).
// Once the half hour is the plan's again, the stretch comes back. While the
// guard is tripped slot 1 holds only the guard's own half hour; when the
// guard wants Load first and a user's slot runs another mode now, slot 1
// holds Load first for the half hour, so the guard wins without touching the
// user's slot. With automatic control off and no override the planner
// doesn't own the slots; the guard and the car then only change the slot
// covering now.
//
//   - Load first turns the slot covering now off.
//   - Battery first CHARGE writes the plan's charge rate and stop charge, then
//     battery_first_grid_charge = Enabled (only when the inverter reports
//     that setting).
//   - Battery first HOLD (DesiredMode.Hold) must never charge from the grid,
//     even when the inverter has grid charging enabled. It writes
//     battery_first_grid_charge = Disabled first (only when the inverter
//     reports it) and reads it back until it shows Disabled, then a stop charge
//     one percent below the measured battery level (an already lower stop is
//     left alone), and only then enables the slot. The charge rate is left
//     alone. A failed write or read-back stops the sequence, so the slot is
//     never enabled while grid charging may still be on. Degrading, never
//     failing: without a battery level only the grid charge setting is
//     written (stop charge left as is); without that setting too, or when a
//     hold can't be made safe, the half hour is Load first (slot off), which
//     never charges from the grid. Whatever the source, Battery first with a
//     stop at or below the battery level is a hold.
//   - battery_first_grid_charge and battery_first_stop_charge are inverter
//     wide: they apply to every Battery first slot. The decision says so when
//     it writes them and another Battery first slot is enabled.
//   - The Battery first charge rate is capped by planner.Settings.GuardRateCap:
//     what the fuse carries next to the house load, the larger of the plan
//     slot's expected load and the measured total/load_power, whatever the
//     source. When the cap is 0 the half hour is a hold instead. A car
//     charging beside the battery (see carAdjust) counts at its full power
//     against planner.Settings.ChargeRateCap.
//   - Grid first also writes the planner's discharge rate and stop discharge,
//     never below the floor.
//
// Floor: the battery level must not be discharged below min SOC
// (planner.Settings.Floor). When the decided mode is Load first, the
// battery is at or within floorMargin of the floor and would discharge (the
// plan slot's forecast PV is below its load; the measured PV and load without a
// plan), the half hour is held instead (source "…+floor"). The guard's own Load
// first is exempt. The floor is enforced by this minute-by-minute check, not by
// the inverter, so the real battery can undershoot it slightly; the plan models
// it exactly.
//
// While a slot's mode or window changes it is turned off, so the inverter
// never runs a half-written slot. Settings already at the wanted value
// aren't written.

// controlMu serialises every write path in this process: the plan job,
// manual override, the guard and an accepted AI plan. lockControl adds a
// database lock on top, because apply-plan runs in its own process.
var controlMu sync.Mutex

// controlLock is the advisory lock key that serialises inverter writes
// across processes: the web server (guard, override, car, MQTT) and the
// apply-plan loop.
const controlLock = 0x63_74_72_6c // "ctrl"

// controlLockWait is how long a write path waits for the other process's
// write before it goes ahead without the database lock.
const controlLockWait = "60s"

// lockControl takes controlMu and the database's controlLock, and returns
// the function that releases both. The database lock is a transaction-
// scoped advisory lock, so a process that dies while holding it releases it
// with its connection. Without the database (no DB in tests, an outage, a
// wait over controlLockWait) the write goes ahead under controlMu alone:
// the guard must not be blocked by the database.
func (a *App) lockControl() (unlock func()) {
	controlMu.Lock()
	if a.DB == nil {
		return controlMu.Unlock
	}
	tx, err := a.DB.BeginTx(context.Background(), nil)
	if err == nil {
		if _, err = tx.Exec(`SET LOCAL lock_timeout = '` + controlLockWait + `'`); err == nil {
			_, err = tx.Exec(`SELECT pg_advisory_xact_lock($1)`, controlLock)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		log.Printf("control: no database lock, writing under the process lock only: %v", err)
		return controlMu.Unlock
	}
	return func() {
		_ = tx.Rollback()
		controlMu.Unlock()
	}
}

// write is one inverter setting to change.
type write struct {
	Topic, Value, From string
	// Verify reads the setting back until it shows Value before any later
	// write; if it never does, the sequence stops.
	Verify bool
}

// inverterAPI is what the write path needs of the inverter connection;
// the Growatt device (or noInverter) in production, a fake in tests.
type inverterAPI interface {
	Set(topic, value string) error
	Status() (*solar.Status, error)
}

// InverterAPI is the app's inverter connection: the Growatt Modbus device, or
// noInverter while none is set up. Verify checks the connection read-only
// (the Connections page's check).
type InverterAPI interface {
	inverterAPI
	Verify() []string
}

// growattInverter adapts the Growatt device to the inverter API: the device's
// methods take a context, the control path's calls don't.
type growattInverter struct{ d *growatt.Device }

func (g growattInverter) Status() (*solar.Status, error) { return g.d.Status(context.Background()) }
func (g growattInverter) Set(topic, value string) error {
	return g.d.Set(context.Background(), topic, value)
}

// Verify checks the connection read-only: an unreadable inverter is the one
// problem (an empty list means the card checks out).
func (g growattInverter) Verify() []string {
	if _, err := g.Status(); err != nil {
		return []string{err.Error()}
	}
	return nil
}

// noInverter is the connection while no serial server address is entered:
// every read and write fails with solar.ErrNotConfigured, which the jobs
// count as skipped, and an empty card checks out.
type noInverter struct{}

func (noInverter) Status() (*solar.Status, error) { return nil, solar.ErrNotConfigured }
func (noInverter) Set(string, string) error       { return solar.ErrNotConfigured }
func (noInverter) Verify() []string               { return nil }

// hasInverter reports whether the app has an inverter connection at all (set
// up or not): always in the commands, only with a fake in tests.
func (a *App) hasInverter() bool { return a.inv != nil || a.inverterWired }

// Inverter is the connection in use right now.
func (a *App) Inverter() InverterAPI {
	a.refreshInverter()
	a.growattMu.Lock()
	g := a.growatt
	a.growattMu.Unlock()
	var inv InverterAPI = noInverter{}
	if g != nil {
		inv = growattInverter{g}
	}
	if a.ReadOnly {
		return readOnlyInverter{inv}
	}
	return inv
}

// ConfigureGrowatt rebuilds the Growatt device from credentials after a
// settings save: a device when the serial server address is entered, nil
// (no inverter) otherwise. A built device's connection is
// dropped; the next call redials.
func (a *App) ConfigureGrowatt(c appconfig.Credentials) {
	a.growattMu.Lock()
	defer a.growattMu.Unlock()
	if a.growatt != nil {
		a.growatt.Close()
	}
	a.growatt = nil
	a.growattKey, a.growattChecked = growattKey(c), time.Now()
	if !c.GrowattConfigured() {
		return
	}
	unit := c.GrowattUnit
	if unit < 1 || unit > 247 {
		unit = 1
	}
	a.growatt = growatt.New(c.GrowattHost, byte(unit))
	a.growatt.SetFirmware(a.inverterFirmware)
}

// inverterFirmware is the firmware the settings choose (Automatic control),
// read at each period write. Settings that don't load read as classic, whose
// writes a time-period inverter acknowledges without applying: they fail
// verified instead of writing the wrong way.
func (a *App) inverterFirmware() growatt.Firmware {
	if a.Planner == nil {
		return growatt.FirmwareClassic
	}
	st, err := a.settingsErr()
	if err != nil || !st.TimePeriodFirmware() {
		return growatt.FirmwareClassic
	}
	return growatt.FirmwareTimePeriod
}

// inverterRefresh is how often a process compares the saved inverter
// connection with the one it built. Only the web pod that takes a
// Connections save rebuilds it at once; the others (apply-plan -loop, the
// other web pod) follow within this.
const inverterRefresh = 30 * time.Second

// growattKey is the part of the credentials the inverter connection is built
// from.
func growattKey(c appconfig.Credentials) string {
	return c.GrowattHost + "\x00" + strconv.Itoa(c.GrowattUnit)
}

// refreshInverter rebuilds the inverter connection when the saved one
// differs from the one in use, reading the saved one at most every
// inverterRefresh. An unchanged connection is kept.
func (a *App) refreshInverter() {
	if a.Creds == nil || !a.inverterWired {
		return
	}
	a.growattMu.Lock()
	due := time.Since(a.growattChecked) >= inverterRefresh
	if due {
		a.growattChecked = time.Now()
	}
	key := a.growattKey
	a.growattMu.Unlock()
	if !due {
		return
	}
	c, err := a.Creds.Load(appconfig.Credentials{})
	if err != nil {
		log.Printf("inverter: read the saved connection: %v", err)
		return
	}
	if growattKey(c) != key {
		log.Print("inverter: the saved connection changed; rebuilding it")
		a.ConfigureGrowatt(c)
	}
}

// inverter is the connection for the control path.
// inverter is the connection to the inverter.
func (a *App) inverter() inverterAPI {
	if a.inv != nil {
		return a.inv
	}
	return a.Inverter()
}

const (
	verifyPolls = 5           // read-backs of a verified write
	verifyEvery = time.Second // between read-backs
)

func (a *App) pause(d time.Duration) {
	if a.sleep != nil {
		a.sleep(d)
		return
	}
	time.Sleep(d)
}

// floorMargin: the battery level is an integer percent and apply-plan runs
// once a minute, so the hold must start one percent above the floor for the
// real battery to stop at it instead of just under it.
const floorMargin = 1.0

// minStopCharge is the lowest battery first stop charge (%) the inverter
// accepts. The MOD 10KTL3-XH rejects 10 and 9 with Modbus exception 1 (seen
// every night the floor hold ran at a 10–11 % battery, which also aborted the
// slot write after it); 15 is the lowest value it has accepted. Every stop
// charge write is raised to it.
const minStopCharge = 15.0

// stopChargeValue raises a battery first stop charge to what the inverter
// accepts.
func stopChargeValue(v float64) float64 { return math.Max(v, minStopCharge) }

type decision struct {
	Mode       planner.Mode
	Hold       bool // Battery first that must not charge from the grid
	Slot       int
	Start, End string // the slot window written
	Writes     []write
	Notes      []string
}

// DesiredMode is one control request. It is deliberately independent of a
// *planner.Plan so manual, guard and AI requests use the same write path.
type DesiredMode struct {
	Mode planner.Mode
	// Hold is the ONLY explicit hold encoding: Battery first that must not
	// charge from the grid (BFRate/BFStop are ignored). decideDesired also
	// treats Battery first with a stop at or below the measured level as one.
	Hold           bool
	BFRate, BFStop float64
	// FullCharge is the daily full charge: it fills the battery to 100 %,
	// past MaxStopCharge.
	FullCharge bool
	Source     string // plan | manual | guard | ai | car; "+car" when adjusted for car charging, "+floor" when held at the floor
	// LoadKW is the plan slot's expected house load, 0 without a plan slot.
	// With the measured load it sets the highest charge rate the fuse carries
	// (planner.Settings.GuardRateCap).
	LoadKW float64
	// CarKW is what a car charging beside the battery draws, 0 without one
	// (or while the battery is held for it). It lowers the charge rate so
	// the total stays under the fuse (planner.Settings.ChargeRateCap).
	CarKW float64
	// SlotEndSOC is the battery level (%) the plan expects at the end of
	// the current half hour (0 without a plan slot). A planned solar full
	// charge in a Load first half hour ends above MaxStopCharge, and the
	// stop charge must not be capped then.
	SlotEndSOC float64
	Note       string // shown with the decision (why it was changed)
	// Release lays out no plan: every planner slot is turned off but the
	// one Mode needs now (an override released with automatic control off).
	Release bool
	// guardGen is the guard generation a guard action was decided under
	// (Source "guard" only); see errGuardStale.
	guardGen uint64
}

// gridChargeTopic is the inverter's switch for grid charging in Battery first.
var gridChargeTopic = solar.Inverter + "/battery_first_grid_charge"

// floorAdjust turns Load first into a hold when the battery is at or within
// floorMargin of the floor and would discharge. slot is the current plan slot, nil without one
// (then the measured PV and load decide). The guard's Load first is its own
// safety action and is never changed.
func floorAdjust(d DesiredMode, set planner.Settings, st *solar.Status, slot *planner.SlotView) DesiredMode {
	if d.Mode != planner.LoadFirst || d.Source == "guard" || st == nil || !st.SOCKnown || !finite(st.SOCPercent) {
		return d
	}
	floor := set.Floor()
	if floor <= 0 || st.SOCPercent > floor+floorMargin {
		return d
	}
	discharging := st.PVPowerW < st.LoadPowerW
	if slot != nil {
		discharging = slot.PV < slot.Load
	}
	if !discharging {
		return d
	}
	d.Mode, d.Hold = planner.BatteryFirst, true
	d.Source += "+floor"
	d.Note = fmt.Sprintf("battery at %.0f %%, floor %.0f %%: holding", st.SOCPercent, floor)
	return d
}

func (a *App) settings() planner.Settings {
	st, _ := a.settingsErr()
	return st
}

// settingsErr is settings with the read error. The defaults it falls back to
// have the guard off and no fuse cap, so every inverter writer and the guard
// must use this variant and fail closed on an error.
func (a *App) settingsErr() (planner.Settings, error) {
	if a.Planner == nil {
		return planner.DefaultSettings(), nil
	}
	st, err := a.Planner.Store().Settings()
	if err != nil {
		return planner.DefaultSettings(), err
	}
	if st.MaxChargeRate < 10 {
		st.MaxChargeRate = 100
	}
	if st.MaxStopCharge < 10 {
		st.MaxStopCharge = 90
	}
	return st, nil
}

// errGuardStale is returned for a guard action from a check that a manual
// reset has overtaken; the reset's own resume must stay the last write.
var errGuardStale = errors.New("guard action overtaken by a reset")

// desiredFromPlan is the automatic plan's request for the current half hour.
func desiredFromPlan(p *planner.Plan, set planner.Settings) DesiredMode {
	s := p.Slots[0]
	d := DesiredMode{Mode: s.Mode, BFRate: s.Rate, BFStop: s.Stop, FullCharge: s.FullCharge,
		Source:     "plan",
		SlotEndSOC: s.SOC1}
	// A Battery first half hour that doesn't charge is a hold. The daily full
	// charge isn't one: a battery that is behind the plan still charges.
	d.Hold = s.Mode == planner.BatteryFirst && !s.Charging && !s.FullCharge
	if s.Hold && set.CarMode != planner.CarModeSurplus { // the car has the half hour
		d.Hold = true
	}
	return d
}

// desiredFromOverride is the override's request for now. ok is false when an
// AI override has no block covering the current half hour (fall back to plan).
func desiredFromOverride(ov *planner.Override, set planner.Settings, now time.Time) (DesiredMode, bool) {
	d := DesiredMode{}
	if ov.Kind == "ai" {
		for _, b := range ov.Blocks {
			if now.Before(b.Start) || !now.Before(b.End) {
				continue
			}
			m, ok := planner.ModeByName(b.Mode)
			if !ok {
				return d, false
			}
			d.Mode, d.Source = m, "ai"
			d.BFRate, d.BFStop = b.ChargeRate, b.StopCharge
			if d.BFRate <= 0 {
				d.BFRate = set.MaxChargeRate
			}
			if d.BFStop <= 0 {
				d.BFStop = 100
			}
			return d, true
		}
		// The accepted AI plan is complete: gaps are Load first.
		d.Mode, d.Source = planner.LoadFirst, "ai"
		return d, true
	}

	m, ok := ov.ManualMode()
	if !ok {
		return d, false
	}
	d.Mode, d.Source = m, "manual"
	d.BFRate, d.BFStop = set.MaxChargeRate, set.MaxStopCharge
	if d.BFStop <= 0 {
		d.BFStop = 90
	}
	if ov.Mode == "hold" {
		d.Hold = true
	}
	return d, true
}

// ApplyMode writes one desired mode now. It is used by manual override, the
// guard and an accepted AI plan; Control uses the same low-level helper.
func (a *App) ApplyMode(d DesiredMode, now time.Time) (string, error) {
	if a.Planner == nil {
		return "", errors.New("planner is disabled")
	}
	if d.Source != "guard" && a.guardTripped() {
		return "", errors.New("the overcurrent guard is tripped; release it before changing the mode")
	}
	// Record the mode only after controlMu is released (defers run in
	// reverse): the history is display-only and must never hold up the
	// guard or an override waiting for the lock.
	var rec *decision
	var recSource string
	defer func() {
		if rec != nil {
			a.recordMode(*rec, recSource, now)
		}
	}()
	defer a.lockControl()()
	// The guard retries every 10 s and logs the outcome itself, once per
	// change; every other source logs here.
	logErr := d.Source != "guard"
	if d.Source == "guard" {
		// ResetGuard bumps the generation before its resume takes
		// controlMu, so a guard action that gets the lock after it is stale.
		a.GuardMu.Lock()
		stale := a.guardGen != d.guardGen
		a.GuardMu.Unlock()
		if stale {
			return "", errGuardStale
		}
	}
	set, err := a.settingsErr()
	if err != nil {
		// The defaults have no guard and no fuse cap: write nothing.
		if logErr {
			a.LogEvent("control", d.Source, "apply", "read settings", err)
		}
		return "", fmt.Errorf("read settings: %w", err)
	}
	st, err := a.inverter().Status()
	if err != nil {
		if logErr {
			a.LogEvent("control", d.Source, "apply", "read inverter status", err)
		}
		return "", err
	}
	d = floorAdjust(a.carAdjust(d, set), set, st, nil)
	sched, err := a.schedule(set, d, now)
	if err != nil {
		if logErr {
			a.LogEvent("control", d.Source, "apply", "read the plan", err)
		}
		return "", err
	}
	dec, err := decide(d, now, set, st, sched)
	if err != nil {
		if logErr {
			a.LogEvent("control", d.Source, "apply", "decide", err)
		}
		return "", err
	}
	msg, err := a.writeDecision(dec)
	// The guard re-asserts every 10 s while tripped; a re-assert that wrote
	// nothing extends the mode history at most once a minute.
	if err == nil && (d.Source != "guard" || len(dec.Writes) > 0 || a.guardRecordDue(now)) {
		rec, recSource = &dec, d.Source
	}
	// Only record actual changes so repeated applies don't flood the log.
	if (err != nil && logErr) || (err == nil && len(dec.Writes) > 0) {
		a.LogEvent("control", d.Source, "apply", msg, err)
	}
	return msg, err
}

// recordMode notes the decided mode in the chart's mode history. It runs after
// a successful write, including one with nothing to write (that is what keeps
// the open span growing). It is a side effect only: a failure is logged and
// never changes the outcome of the apply. The caller must NOT hold controlMu.
func (a *App) recordMode(dec decision, source string, now time.Time) {
	if a.Planner == nil {
		return
	}
	class, label := planner.ClassifyMode(dec.Mode, !dec.Hold)
	if a.carActive() {
		// The chart shows a charging car as its own band, past and planned.
		class, label = planner.CarClass, planner.CarLabel
	}
	if err := a.Planner.Store().RecordMode(now, dec.Mode, class, label, source); err != nil {
		log.Printf("mode history: %v", err)
	}
}

// writeDecision performs the writes. The caller holds controlMu.
func (a *App) writeDecision(d decision) (string, error) {
	inv := a.inverter()
	for i, w := range d.Writes {
		done := d
		done.Writes = d.Writes[:i]
		if err := inv.Set(w.Topic, w.Value); err != nil {
			return "", fmt.Errorf("%w (done before the error: %s)", err, done)
		}
		if w.Verify && !a.confirmed(inv, w) {
			return "", fmt.Errorf("%s didn't read back as %s; stopped there (done before the error: %s)",
				w.Topic, w.Value, done)
		}
	}
	return d.String(), nil
}

// confirmed reads the inverter back until the written setting shows its value.
func (a *App) confirmed(inv inverterAPI, w write) bool {
	for i := 0; i < verifyPolls; i++ {
		a.pause(verifyEvery)
		if st, err := inv.Status(); err == nil && sameValue(st.Values[w.Topic], w.Value) {
			return true
		}
	}
	return false
}

func sameValue(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// Control applies the current plan or override. With dry it only describes
// what would be written. apply is false when automatic control is off and
// there is no manual/AI override.
func (a *App) Control(p *planner.Plan, dry bool) (string, error) {
	if a.Planner == nil {
		return "", nil
	}
	if len(p.Slots) == 0 {
		return "", errors.New("the plan is empty")
	}
	set := p.Settings
	now := time.Now().In(a.Location)
	if a.guardTripped() {
		if !dry {
			// Apply-plan runs every minute: log the skip once per trip, or
			// it floods the activity ring buffer.
			if first, err := a.Planner.Store().ClaimGuardSkipLog(); err != nil {
				log.Printf("guard: claim the skipped-row log: %v", err)
			} else if first {
				a.LogSkipped("control", "plan", "apply", "guard is tripped; plan not applied")
			}
		}
		return "guard is tripped; plan not applied", nil
	}

	ov, err := a.Planner.Store().Override()
	if err != nil {
		return "", err
	}
	if ov != nil && !ov.Active(now) {
		if err := a.Planner.Store().ClearOverride(); err == nil {
			a.LogEvent("override", "server", "expire", "override expired: "+ov.Label(), nil)
		}
		ov = nil
	}
	if ov != nil {
		if d, ok := desiredFromOverride(ov, set, now); ok {
			return a.applyDesired(d, now, dry, &p.Slots[0])
		}
	}
	if !set.AutoControl && !dry {
		return "", nil
	}
	return a.applyDesired(desiredFromPlan(p, set), now, dry, &p.Slots[0])
}

// applyDesired is Control's write path. slot is the plan's current half hour
// (its forecast decides whether the battery would discharge at the floor).
func (a *App) applyDesired(d DesiredMode, now time.Time, dry bool, slot *planner.SlotView) (string, error) {
	// Record the mode only after controlMu is released (defers run in
	// reverse): the history is display-only and must never hold up the
	// guard or an override waiting for the lock.
	var rec *decision
	var recSource string
	defer func() {
		if rec != nil {
			a.recordMode(*rec, recSource, now)
		}
	}()
	defer a.lockControl()()
	set, err := a.settingsErr()
	if err != nil {
		// The defaults have no guard and no fuse cap: write nothing.
		return "", fmt.Errorf("read settings: %w", err)
	}
	st, err := a.inverter().Status()
	if err != nil {
		return "", err
	}
	d = floorAdjust(a.carAdjust(d, set), set, st, slot)
	if slot != nil {
		// A planned car half hour counts the car before the charger is seen
		// charging, so the battery has made room when it starts.
		if slot.CarKW > 0 && !set.HoldsForCar() {
			d.CarKW = math.Max(d.CarKW, set.SlotCarDrawKW(slot.Slot))
		}
		d.LoadKW = slot.Load
		d.SlotEndSOC = slot.SOC1
	}
	sched, err := a.schedule(set, d, now)
	if err != nil {
		return "", err
	}
	dec, err := decide(d, now, set, st, sched)
	if err != nil {
		return "", err
	}
	if dry {
		return "would set " + dec.String(), nil
	}
	msg, err := a.writeDecision(dec)
	if err == nil {
		rec, recSource = &dec, d.Source
	}
	// The apply job runs every minute; only record actual changes so the log
	// isn't flooded with "no change" rows.
	if err != nil || len(dec.Writes) > 0 {
		a.LogEvent("control", d.Source, "apply", msg, err)
	}
	return msg, err
}

// guardCapHysteresisKW is how far below the load that would allow a higher
// charge rate the house load must be before the rate is raised. Production data
// showed total/load_power excludes the battery's own charging (the load stayed
// 1.0–1.5 kW while the grid import was 7–11 kW during grid charging), but it
// rises by about 0.2–0.3 kW at the full charge rate. Without headroom, raising
// the rate would push the load over the step boundary that allowed it, and the
// cap would flip back and forth every minute (at the 0 boundary: grid charging
// switching off and on).
const guardCapHysteresisKW = 0.5

// stopHysteresisPct is how far the battery may drop below the level a plan's
// charge reached before it charges again.
const stopHysteresisPct = 1.0

// currentChargeRate is the Battery first charge rate (%) the inverter is
// effectively charging at: its battery_first_charge_rate when grid charging is
// in effect, else 0. Grid charging is not in effect when the inverter reports
// the setting as anything but Enabled, when the slot running now (sl) isn't
// enabled as Battery first, or when the rate can't be read.
func currentChargeRate(st *solar.Status, sl solar.Slot, gridCharge string) float64 {
	if gridCharge != "" && !sameValue(gridCharge, "Enabled") {
		return 0
	}
	if !sl.Enabled || !strings.EqualFold(sl.Priority, planner.BatteryFirst.String()) {
		return 0
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(st.Values[solar.Inverter+"/battery_first_charge_rate"]), 64)
	if err != nil || !finite(f) || f < 0 {
		return 0
	}
	return f
}

// slotSchedule is what the planner's work mode slot (1, planner.PlanSlots)
// holds before the current half hour is laid over it: the plan's current
// stretch (at most one, see planner.CurrentWorkSlot), or off.
type slotSchedule struct {
	Slots []planner.WorkSlot
}

// schedule is the slot layout a write starts from, or nil when the planner
// doesn't own the slots (automatic control off and no override): then only
// the slots covering now change. The stretch depends on the stored plan and
// the override, so it changes when the mode running now changes, the plan
// is rebuilt with a new end for it, an override starts or ends, or the day
// turns; every other minute it matches what the inverter already holds and
// nothing is written.
func (a *App) schedule(set planner.Settings, d DesiredMode, now time.Time) (*slotSchedule, error) {
	if d.Release {
		return &slotSchedule{}, nil
	}
	if a.Planner == nil {
		return nil, nil
	}
	ov, err := a.Planner.Store().Override()
	if err != nil {
		if d.Source == "guard" {
			return &slotSchedule{}, nil // the guard must not wait for the database
		}
		return nil, err
	}
	overridden := ov != nil && ov.Active(now)
	if !set.AutoControl && !overridden {
		return nil, nil
	}
	if d.Source == "guard" {
		// Nothing of the plan may start while the guard holds the inverter:
		// slot 1 holds only the guard's own half hour.
		return &slotSchedule{}, nil
	}
	doc, err := a.Planner.Store().PlanDoc()
	if err != nil {
		return nil, err
	}
	if ws, ok := planner.CurrentWorkSlot(doc, ov, set.AutoControl, now); ok {
		return &slotSchedule{Slots: []planner.WorkSlot{ws}}, nil
	}
	return &slotSchedule{}, nil
}

// slotTarget is what one of the planner's work mode slots should hold.
type slotTarget struct {
	On                   bool
	Priority, Start, End string
}

// decideDesired is decide for slots the planner doesn't own: only the slots
// covering now change.
func decideDesired(d DesiredMode, now time.Time, set planner.Settings, st *solar.Status) (decision, error) {
	return decide(d, now, set, st, nil)
}

// decide turns one request into the writes that realise it: the planner's
// slot as sched lays it out, with the current half hour's mode laid over it,
// and the inverter-wide settings for that mode. With sched nil the planner
// owns no slot: every slot is taken as the inverter has it and only the ones
// covering now change. Otherwise only slot 1 (planner.PlanSlots) is written.
// In Battery first the charge rate is capped by planner.Settings.GuardRateCap
// of the larger of the plan slot's load and the measured one, with
// hysteresis (see guardCapHysteresisKW): lowered at once, raised only with
// headroom.
func decide(d DesiredMode, now time.Time, set planner.Settings, st *solar.Status, sched *slotSchedule) (decision, error) {
	half := now.Truncate(30 * time.Minute)
	dec := decision{Mode: d.Mode}
	// last is the highest slot decide may write: every slot when the planner
	// owns none (the slots covering now change), else the planner's own.
	last := planner.Slots
	if sched != nil {
		last = planner.PlanSlots
	}
	var tg [planner.Slots + 1]slotTarget
	for n := 1; n <= last; n++ {
		// A period never set has no times and isn't reported: it is off.
		sl := st.Slots[n]
		if sched == nil {
			tg[n] = slotTarget{On: sl.Enabled, Priority: sl.Priority, Start: sl.Start, End: sl.End}
		}
	}
	if sched != nil && len(sched.Slots) > 0 {
		w := sched.Slots[0]
		tg[1] = slotTarget{On: true, Priority: w.Mode.String(), Start: w.Start, End: w.End}
		// A plan rebuilt from now moves the stretch's start every replan.
		// Slot 1 already running the same mode to the same end from an
		// earlier start keeps that start: nothing to write for it.
		if sl := st.Slots[1]; sl.Enabled && sameValue(sl.Priority, w.Mode.String()) && sl.End == w.End && sl.Start <= w.Start {
			tg[1].Start = sl.Start
		}
	}

	// Battery first with a stop at or below the measured level can't charge,
	// whoever asked for it: it is a hold, and a hold must switch grid
	// charging off.
	hold, stopNow := d.Mode == planner.BatteryFirst && d.Hold, 0.0
	socOK := st.SOCKnown && finite(st.SOCPercent)
	// The fuse limits how fast the grid can charge next to the house load, for
	// every source. When nothing fits, the half hour is a hold rather than
	// grid charging at 0 %.
	//
	// The cap follows the measured load, so a load sitting on a step boundary
	// would rewrite the charge rate every minute (and, at the 0 boundary,
	// switch grid charging off and on). Hence hysteresis: the cap is lowered
	// at once but raised only once the load is guardCapHysteresisKW below the
	// level that would allow it.
	gcCur := strings.TrimSpace(st.Values[gridChargeTopic])
	gcReported := gcCur != ""
	rateCap := 100.0
	if d.Mode == planner.BatteryFirst && !hold {
		load := d.LoadKW
		if live, ok := liveLoadKW(st); ok && live > load {
			load = live
		}
		strict := set.ChargeRateCap(load, d.CarKW)
		up := set.ChargeRateCap(load+guardCapHysteresisKW, d.CarKW)
		allowed := strict
		if cur := currentChargeRate(st, activeSlot(st, now), gcCur); allowed > cur {
			allowed = math.Min(strict, math.Max(cur, up))
		}
		if rateCap = allowed; rateCap <= 0 {
			hold = true
			note := fmt.Sprintf("house load %.1f kW leaves no room for grid charging under the guard limit: holding", load)
			if d.CarKW > 0 {
				note = fmt.Sprintf("house load %.1f kW and the car's %.1f kW leave no room for grid charging under the fuse: holding", load, d.CarKW)
			}
			if strict > 0 {
				note += fmt.Sprintf(" until it drops by %.1f kW", guardCapHysteresisKW)
			}
			dec.Notes = append(dec.Notes, note)
		}
	}
	if d.Mode == planner.BatteryFirst && !hold {
		stop := d.BFStop
		if stop <= 0 {
			stop = set.MaxStopCharge
			if stop <= 0 {
				stop = 90
			}
		}
		// The daily full charge fills the battery to 100 % (cell
		// balancing), past MaxStopCharge; the rest of the day the cap holds.
		if d.FullCharge {
			stop = 100
		} else if stop > set.MaxStopCharge && set.MaxStopCharge > 0 {
			stop = set.MaxStopCharge
		}
		if socOK && stop <= st.SOCPercent {
			hold = true
		}
		// A plan's charge that reached its level holds from there. The level
		// then drops a percent now and then; charging again for that would
		// switch grid charging on and off every minute, so it waits for more.
		if socOK && strings.HasPrefix(d.Source, "plan") && sameValue(gcCur, "Disabled") && stop-st.SOCPercent <= stopHysteresisPct {
			hold = true
		}
		stopNow = stop
	}
	if hold && !socOK && !gcReported {
		// Neither the level nor the grid charge setting is there to make a
		// hold safe. Load first (slot off) never charges from the grid.
		d.Mode, hold = planner.LoadFirst, false
		dec.Mode = planner.LoadFirst
		dec.Notes = append(dec.Notes, "cannot verify a hold without battery level or grid-charge setting: Load first")
	}
	dec.Hold = hold
	if d.Note != "" {
		dec.Notes = append(dec.Notes, d.Note)
	}

	// The current half hour over the layout. Load first is the inverter's
	// default: every slot covering now is turned off. Another mode goes into
	// the slot covering now (its whole window), or, when none does, into a
	// slot of its own for this half hour.
	var covering []int
	for n := 1; n <= last; n++ {
		if t := tg[n]; t.On {
			if ok, err := covers(t.Start, t.End, now); err == nil && ok {
				covering = append(covering, n)
			}
		}
	}
	cur := 0
	if d.Mode == planner.LoadFirst {
		for _, n := range covering {
			tg[n].On = false
		}
		if len(covering) > 0 {
			cur = covering[0]
		}
		if sched == nil {
			// The previous half hour's own slot (a guard or car hold that
			// just ended) would otherwise repeat every day.
			ps, pe := half.Add(-30*time.Minute).Format("15:04"), half.Add(-time.Minute).Format("15:04")
			for n := 1; n <= planner.Slots; n++ {
				if tg[n].On && tg[n].Start == ps && tg[n].End == pe {
					tg[n].On = false
				}
			}
		} else if d.Source == "guard" && len(userSlotsNow(st, now, func(sl solar.Slot) bool {
			return !sameValue(sl.Priority, planner.LoadFirst.String())
		})) > 0 {
			// A user's slot running another mode now would outlast slot 1
			// turning off: slot 1, which the inverter runs first, holds
			// Load first for the half hour instead.
			cur = 1
			tg[1] = slotTarget{On: true, Priority: planner.LoadFirst.String(),
				Start: half.Format("15:04"), End: half.Add(29 * time.Minute).Format("15:04")}
			dec.Notes = append(dec.Notes, "slot 1 holds Load first over the user's slot running now")
		}
	} else {
		want := d.Mode.String()
		if len(covering) > 0 {
			cur = covering[0]
			for _, n := range covering[1:] {
				tg[n].On = false
			}
			if !sameValue(tg[cur].Priority, want) {
				tg[cur].Priority = want
			}
		} else {
			cur = 1 // the planner's slot
			if sched == nil {
				cur = spareSlot(tg, half)
			}
			tg[cur] = slotTarget{On: true, Priority: want,
				Start: half.Format("15:04"), End: half.Add(29 * time.Minute).Format("15:04")}
		}
	}
	dec.Slot = cur
	if cur > 0 {
		dec.Start, dec.End = tg[cur].Start, tg[cur].End
	}

	var wide []write
	set1 := func(topic, value, cur string) {
		wide = append(wide, write{Topic: topic, Value: value, From: cur})
	}
	num := func(name string, v float64) {
		if name == "battery_first_stop_charge" {
			v = stopChargeValue(v)
		}
		topic := solar.Inverter + "/" + name
		cur, ok := st.Values[topic]
		if f, err := strconv.ParseFloat(cur, 64); ok && err == nil && f == v {
			return
		}
		set1(topic, strconv.FormatFloat(v, 'f', -1, 64), cur)
	}

	switch d.Mode {
	case planner.LoadFirst:
		// A stop charge left above the cap — a daily full charge's 100 % or
		// a manual inverter setting — would let solar fill the battery:
		// bring it back down while no slot is charging. Not when the plan
		// itself fills the battery past the cap this half hour: that is a
		// planned solar full charge and must be able to complete.
		if cap := set.MaxStopCharge; cap > 0 {
			topic := solar.Inverter + "/battery_first_stop_charge"
			if d.SlotEndSOC > cap+0.5 {
				num("battery_first_stop_charge", 100)
			} else if f, err := strconv.ParseFloat(st.Values[topic], 64); err == nil && f > cap {
				num("battery_first_stop_charge", cap)
			}
		}
	case planner.BatteryFirst:
		if hold {
			// a) grid charging off first (verified), b) stop below the level.
			switch {
			case !gcReported:
				dec.Notes = append(dec.Notes, "grid charge setting not reported; hold relies on stop charge")
			case !sameValue(gcCur, "Disabled"):
				wide = append(wide, write{Topic: gridChargeTopic, Value: "Disabled", From: gcCur, Verify: true})
			}
			if !socOK {
				dec.Notes = append(dec.Notes, "battery level unknown: grid charging off, stop charge left as is")
				break
			}
			target := math.Max(0, math.Floor(st.SOCPercent)-1)
			if set.MaxStopCharge > 0 && target > set.MaxStopCharge {
				target = set.MaxStopCharge
			}
			if target < minStopCharge {
				// Near the floor one below the level is under what the
				// inverter accepts: the stop sits at its minimum instead,
				// and grid charging off is what keeps the hold from
				// charging (solar may still fill it to the minimum).
				target = minStopCharge
				note := fmt.Sprintf("stop charge at the inverter minimum %.0f %% (battery at %.0f %%)", minStopCharge, st.SOCPercent)
				if !gcReported {
					note += "; grid charge setting not reported, so the grid may charge to it"
				}
				dec.Notes = append(dec.Notes, note)
			}
			topic := solar.Inverter + "/battery_first_stop_charge"
			cur := st.Values[topic]
			if f, err := strconv.ParseFloat(cur, 64); err != nil || f > target {
				set1(topic, strconv.FormatFloat(target, 'f', -1, 64), cur)
			}
			break // c) the charge rate stays as it is
		}
		rate := d.BFRate
		if rate <= 0 {
			rate = set.MaxChargeRate
		}
		if rate > set.MaxChargeRate {
			rate = set.MaxChargeRate
		}
		if rate > rateCap {
			rate = rateCap
		}
		// The rate and stop first: grid charging switched on before them
		// would run at whatever rate was left there, past the fuse cap.
		num("battery_first_charge_rate", rate)
		num("battery_first_stop_charge", stopNow)
		// Only a setting the inverter reports is written, and it is verified.
		if gcReported && !sameValue(gcCur, "Enabled") {
			wide = append(wide, write{Topic: gridChargeTopic, Value: "Enabled", From: gcCur, Verify: true})
		}
	case planner.GridFirst:
		// Full power down to the floor, as the plan assumes. The inverter
		// takes no stop level below 1 %.
		num("grid_first_discharge_rate", 100)
		num("grid_first_stop_discharge", math.Max(1, set.Floor()))
	}

	// The slots, in an order that never runs a half-written one: every slot
	// that changes or goes is turned off first, then the inverter-wide
	// settings (a hold's grid charge off is verified before anything is
	// enabled), then the new windows, and the slots are turned on last.
	// Turning a slot off is verified: an inverter that echoes the write
	// without applying it would otherwise be reported as done every minute
	// while the old mode runs on.
	var offs, fields, ons []write
	for n := 1; n <= last; n++ {
		sl, t := st.Slots[n], tg[n]
		off := write{Topic: solar.SlotTopic(n, "enabled"), Value: "false", From: "true", Verify: true}
		if !t.On {
			if sl.Enabled {
				offs = append(offs, off)
			}
			continue
		}
		changed := !sameValue(sl.Priority, t.Priority) || sl.Start != t.Start || sl.End != t.End
		if changed && sl.Enabled {
			offs = append(offs, off)
		}
		field := func(name, value, cur string) {
			fields = append(fields, write{Topic: solar.SlotTopic(n, name), Value: value, From: cur})
		}
		if !sameValue(sl.Priority, t.Priority) {
			field("priority", t.Priority, sl.Priority)
		}
		if sl.Start != t.Start {
			field("start", t.Start, sl.Start)
		}
		if sl.End != t.End {
			field("end", t.End, sl.End)
		}
		if changed || !sl.Enabled {
			ons = append(ons, write{Topic: solar.SlotTopic(n, "enabled"), Value: "true",
				From: strconv.FormatBool(sl.Enabled && !changed)})
		}
	}
	dec.Writes = append(append(append(offs, wide...), fields...), ons...)

	// The two battery_first settings are inverter-wide: say so when another
	// Battery first slot the planner doesn't lay out, at any time of day, is
	// affected.
	if writesTopic(dec, gridChargeTopic) || writesTopic(dec, solar.Inverter+"/battery_first_stop_charge") {
		var others []int
		for m, o := range st.Slots {
			own := m <= last
			if own && (sched != nil || m == cur || !tg[m].On) {
				continue
			}
			if o.Enabled && strings.EqualFold(o.Priority, planner.BatteryFirst.String()) {
				others = append(others, m)
			}
		}
		sort.Ints(others)
		for _, m := range others {
			o := st.Slots[m]
			dec.Notes = append(dec.Notes, fmt.Sprintf("inverter-wide: also applies to slot %d (%s %s–%s)", m, o.Priority, o.Start, o.End))
		}
	}

	// Slots past the planner's are the user's; one running now is worth a
	// note.
	if sched != nil {
		for _, m := range userSlotsNow(st, now, nil) {
			o := st.Slots[m]
			dec.Notes = append(dec.Notes, fmt.Sprintf("slot %d (%s %s–%s) is also on now", m, o.Priority, o.Start, o.End))
		}
	}
	return dec, nil
}

// userSlotsNow are the user's enabled slots (past planner.PlanSlots) whose
// window covers now and that match keep (nil: all), in order.
func userSlotsNow(st *solar.Status, now time.Time, keep func(solar.Slot) bool) []int {
	var out []int
	for m, o := range st.Slots {
		if m <= planner.PlanSlots || !o.Enabled || (keep != nil && !keep(o)) {
			continue
		}
		if ok, err := covers(o.Start, o.End, now); err == nil && ok {
			out = append(out, m)
		}
	}
	sort.Ints(out)
	return out
}

// spareSlot picks the slot for a half hour no slot covers while the planner
// doesn't own the slots: the slot the previous half hour used, so a run of
// half hours stays in one slot, else the first one that is off, else the
// last.
func spareSlot(tg [planner.Slots + 1]slotTarget, half time.Time) int {
	prev := half.Add(-time.Minute).Format("15:04")
	for n := 1; n <= planner.Slots; n++ {
		if tg[n].On && tg[n].End == prev {
			return n
		}
	}
	for n := 1; n <= planner.Slots; n++ {
		if !tg[n].On {
			return n
		}
	}
	return planner.Slots
}

// activeSlot is the inverter's enabled slot whose window covers now (the
// first by number), zero when none does.
func activeSlot(st *solar.Status, now time.Time) solar.Slot {
	ns := make([]int, 0, len(st.Slots))
	for n := range st.Slots {
		ns = append(ns, n)
	}
	sort.Ints(ns)
	for _, n := range ns {
		sl := st.Slots[n]
		if !sl.Enabled {
			continue
		}
		if ok, err := covers(sl.Start, sl.End, now); err == nil && ok {
			return sl
		}
	}
	return solar.Slot{}
}

// liveLoadKW is the measured house load in kW, when the status carries one.
func liveLoadKW(st *solar.Status) (float64, bool) {
	if raw, ok := st.Values[solar.TopicLoad]; ok {
		if w, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && finite(w) {
			return math.Max(0, w) / 1000, true
		}
	}
	return 0, false
}

func writesTopic(d decision, topic string) bool {
	for _, w := range d.Writes {
		if w.Topic == topic {
			return true
		}
	}
	return false
}

// CurrentMode is the mode the inverter runs now: the first enabled work
// mode slot whose window covers now, else Load first.
func CurrentMode(st *solar.Status, now time.Time) planner.Mode {
	if st == nil {
		return planner.LoadFirst
	}
	for n := 1; n <= 9; n++ {
		sl, ok := st.Slots[n]
		if !ok || !sl.Enabled {
			continue
		}
		if ok, err := covers(sl.Start, sl.End, now); err == nil && ok {
			for _, m := range []planner.Mode{planner.BatteryFirst, planner.GridFirst, planner.LoadFirst} {
				if strings.EqualFold(sl.Priority, m.String()) {
					return m
				}
			}
		}
	}
	return planner.LoadFirst
}

// DisplayMode is the inverter's state as one word for the sidebar: the work
// mode it runs now ("Load first" etc.) while it operates normally, otherwise
// its machine status ("Standby", "Fault", ...), which matters more then.
func DisplayMode(st *solar.Status, now time.Time) string {
	if st == nil {
		return ""
	}
	if st.DeviceMode != "" && st.DeviceMode != "Normal" {
		return st.DeviceMode
	}
	return CurrentMode(st, now).String()
}

// covers reports whether now's time of day falls in the slot window
// "HH:MM"–"HH:MM" (end inclusive; windows may wrap past midnight).
func covers(start, end string, now time.Time) (bool, error) {
	parse := func(s string) (int, error) {
		t, err := time.Parse("15:04", strings.TrimSpace(s))
		if err != nil {
			return 0, fmt.Errorf("can't read slot time %q", s)
		}
		return t.Hour()*60 + t.Minute(), nil
	}
	a, err := parse(start)
	if err != nil {
		return false, err
	}
	b, err := parse(end)
	if err != nil {
		return false, err
	}
	m := now.Hour()*60 + now.Minute()
	if a <= b {
		return a <= m && m <= b, nil
	}
	return m >= a || m <= b, nil
}

func (d decision) String() string {
	var b strings.Builder
	switch {
	case d.Mode == planner.LoadFirst && d.Slot > 0:
		fmt.Fprintf(&b, "Load first (slot %d off): ", d.Slot)
	case d.Mode == planner.LoadFirst:
		b.WriteString("Load first: ")
	default:
		hold := ""
		if d.Hold {
			hold = " (hold)"
		}
		fmt.Fprintf(&b, "%s%s %s–%s in slot %d: ", d.Mode, hold, d.Start, d.End, d.Slot)
	}
	if len(d.Writes) == 0 {
		b.WriteString("no change")
	}
	for i, w := range d.Writes {
		if i > 0 {
			b.WriteString(", ")
		}
		name := strings.TrimPrefix(w.Topic, solar.Inverter+"/")
		name = strings.Replace(name, "work_mode_slot_", "slot ", 1)
		name = strings.ReplaceAll(name, "_", " ")
		if strings.HasSuffix(name, " enabled") {
			fmt.Fprintf(&b, "%s %s", strings.TrimSuffix(name, " enabled"),
				map[string]string{"true": "on", "false": "off"}[w.Value])
			continue
		}
		from := w.From
		if from == "" {
			from = "?"
		}
		fmt.Fprintf(&b, "%s %s → %s", name, from, w.Value)
	}
	for _, n := range d.Notes {
		b.WriteString(" (" + n + ")")
	}
	return b.String()
}

// PlanJob is the scheduled plan run: plan from the inverter's battery level,
// store the plan and record it. Storing it is what makes the plan last until
// the next run — the page, the AI review and automatic control all render the
// stored plan instead of planning again from a newer battery level.
// Applying the plan is a separate job (ApplyPlanJob) that runs every minute, so
// a half-hour's mode takes effect at its boundary instead of waiting for the
// next plan run.
func (a *App) PlanJob() (*planner.Plan, string, error) {
	a.ExpireOverride(time.Now().In(a.Location))
	doc, err := a.BuildPlanDoc(-1)
	if err != nil {
		a.LogEvent("plan", "cron", "plan", "plan failed", err)
		return nil, "", err
	}
	if err := a.Planner.Store().SavePlanDoc(doc); err != nil {
		a.LogEvent("plan", "cron", "plan", "store the plan", err)
		return nil, "", err
	}
	p, err := a.Planner.Render(*doc)
	if err != nil {
		a.LogEvent("plan", "cron", "plan", "render the plan", err)
		return nil, "", err
	}
	msg := PlanSummary(p)
	a.LogEvent("plan", "cron", "plan", msg, nil)
	// Keep an applied AI plan in step with the refreshed prices, forecast and
	// battery level. The refresh is synchronous (the cron job is a short-lived
	// process) and never clears the plan.
	a.refreshActiveAIPlan(p)
	return p, msg, nil
}

// PlanCheckJob compares the measured battery level with the level the plan
// expected now, and rebuilds the plan when they differ by more than the
// configured limit. It runs every 15 minutes; the plan job (daily 14:00)
// is the only other thing that plans, so a plan normally lasts until its next run.
//
// A rebuild is a full plan job, which means an applied AI plan is replanned by
// the model (refreshActiveAIPlan) while a normal plan is replanned by the
// optimiser. The check is skipped while a manual override runs — the plan is
// not being followed — and when the battery level is unknown.
func (a *App) PlanCheckJob() (string, error) {
	if a.Planner == nil {
		return "", nil
	}
	now := time.Now().In(a.Location)
	a.ExpireOverride(now)
	ov, err := a.Planner.Store().Override()
	if err != nil {
		return "", err
	}
	if ov != nil && ov.Active(now) && ov.Kind == "manual" {
		return "", fmt.Errorf("%w: a manual override is active", errOnTrack)
	}
	st, err := a.inverter().Status()
	if err != nil {
		return "", fmt.Errorf("read the battery level: %w", err)
	}
	if !st.SOCKnown {
		return "", fmt.Errorf("%w: the battery level is unknown", errOnTrack)
	}
	p, err := a.CurrentPlan()
	if err != nil {
		return "", err
	}
	// The limit is read from the settings as they are now, not from the ones
	// the plan was built with at the last plan run: a change should apply at once.
	cur, err := a.Planner.Store().Settings()
	if err != nil {
		return "", err
	}
	reason, rebuild := planCheck(st.SOCPercent, p, cur)
	if !rebuild && a.planMissed(p) {
		reason, rebuild = "the last plan run failed", true
	}
	if !rebuild {
		return "", fmt.Errorf("%w: %s", errOnTrack, reason)
	}
	_, msg, err := a.PlanJob()
	if err != nil {
		return "", fmt.Errorf("replan: %w", err)
	}
	return fmt.Sprintf("%s — replanned: %s", reason, msg), nil
}

// planMissed reports whether the latest plan run failed and p is older than
// it: the plan runs once a day, so the check makes up for a run that found the
// optimizer (or the prices) down.
func (a *App) planMissed(p *planner.Plan) bool {
	if a.Jobs == nil {
		return false
	}
	hs, err := a.Jobs.Health(time.Now())
	if err != nil {
		log.Printf("plan-check: read the plan job's last run: %v", err)
		return false
	}
	h := hs["plan"]
	return h.HasRun && h.Last.Status == jobs.Failed && p.CreatedAt.Before(h.Last.Started)
}

// planCheck says whether the drift check rebuilds the plan, and why. A plan
// made without a battery reading assumes 50 %, so its level says nothing about
// the real battery and any reading justifies a rebuild.
func planCheck(measured float64, p *planner.Plan, cur planner.Settings) (string, bool) {
	limit := cur.DriftLimit()
	if !p.SOCKnown {
		return "the plan was made without a battery level", true
	}
	if !cur.Drifted(measured, p.SOC) {
		return fmt.Sprintf("battery %.0f %%, planned %.0f %% (limit %.0f %%)", measured, p.SOC, limit), false
	}
	return fmt.Sprintf("battery %.0f %% vs planned %.0f %% (limit %.0f %%)", measured, p.SOC, limit), true
}

// applyWithoutPlan runs the inverter while the last plan has run out and the
// optimizer gives no new one: the override if there is one, else Load first
// with the planner's slot off. Slot 1 repeats every day, so leaving it would
// run yesterday's charging again.
func (a *App) applyWithoutPlan(ov *planner.Override, set planner.Settings, now time.Time) (string, error) {
	if a.guardTripped() {
		return "the guard's action", nil
	}
	if ov != nil && ov.Active(now) {
		if od, ok := desiredFromOverride(ov, set, now); ok {
			return a.applyDesired(od, now, false, nil)
		}
	}
	if !set.AutoControl {
		return "the inverter's own settings", nil
	}
	d := DesiredMode{Mode: planner.LoadFirst, Source: "no plan", Release: true}
	return a.applyDesired(d, now, false, nil)
}

// ApplyPlanJob reconciles the inverter's work mode slots with the current plan,
// manual override or AI plan. It runs every minute and only writes when the
// inverter differs from the desired mode, so it also repairs external changes.
func (a *App) ApplyPlanJob() (string, error) {
	if a.Planner == nil {
		return "", nil
	}
	now := time.Now().In(a.Location)
	a.ExpireOverride(now)

	set, err := a.Planner.Store().Settings()
	if err != nil {
		return "", err
	}
	ov, err := a.Planner.Store().Override()
	if err != nil {
		return "", err
	}
	if ov == nil && !set.AutoControl {
		return "automatic control is off; nothing to apply", nil
	}

	p, err := a.CurrentPlan()
	if errors.Is(err, evopt.ErrUnavailable) {
		msg, werr := a.applyWithoutPlan(ov, set, now)
		if werr != nil {
			return "", errors.Join(err, werr)
		}
		return "", fmt.Errorf("%w; running %s", err, msg)
	}
	if err != nil {
		return "", err
	}
	// Without a known battery level the plan falls back to an assumption, so
	// don't rewrite the inverter on a guess; the existing mode stays. The flag
	// is from when the plan was made, so a morning where the inverter was
	// briefly unreadable would hold control off all day: rebuild the plan as
	// soon as the battery can be read again.
	if !p.SOCKnown {
		if st, serr := a.inverter().Status(); serr != nil || !st.SOCKnown {
			return "battery level unknown; not applying", nil
		}
		fresh, msg, perr := a.PlanJob()
		if perr != nil {
			return "", perr
		}
		log.Printf("apply-plan: rebuilt a plan that had no battery level: %s", msg)
		p = fresh
		if !p.SOCKnown {
			return "battery level unknown; not applying", nil
		}
	}
	return a.Control(p, false)
}
