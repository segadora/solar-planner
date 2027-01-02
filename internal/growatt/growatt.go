// Package growatt talks Modbus TCP to a Growatt MOD TL3-XH inverter through
// an RS485-to-Ethernet serial server running in Modbus TCP (gateway) mode,
// and exposes topic-based operations: Status() for reads and Set(topic,
// value) for writes, keyed by topic names (the layout the pages, MQTT and the
// recording share; see internal/solar).
//
// The register addresses and scalers are from the official "Growatt Inverter
// Modbus RTU Protocol II" (v1.39, 2024-04): the MOD TL3-XH uses input
// registers 3000–3374 and holding registers 0–124 and 3000–3374. All
// registers are big-endian 16-bit words; 32-bit values are a high word
// followed by a low word.
package growatt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"solar-planner/internal/modbus"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// Input registers (function 04) of the MOD TL3-XH.
const (
	regStatus   = 3000 // high byte: module; low byte: machine status
	regPpvH     = 3001 // PV total power, u32, 0.1 W
	regVpv1     = 3003 // PV1 (MPPT 1) voltage, 0.1 V; its current follows at 3004, 0.1 A
	regVpv2     = 3007 // PV2 (MPPT 2) voltage, 0.1 V; its current follows at 3008, 0.1 A
	regPacH     = 3023 // output power, u32, 0.1 W
	regFac      = 3025 // grid frequency, 0.01 Hz
	regVac1     = 3026 // grid voltage phase 1, 0.1 V
	regVac2     = 3030 // grid voltage phase 2, 0.1 V
	regVac3     = 3034 // grid voltage phase 3, 0.1 V
	regPac1H    = 3028 // phase 1 output power, u32, 0.1 W
	regPtouserH = 3041 // total forward power (import), u32, 0.1 W
	regPtogridH = 3043 // total reverse power (export), u32, 0.1 W
	regPtoloadH = 3045 // total load power, u32, 0.1 W
	regPriority = 3144 // current priority: 0 load, 1 battery, 2 grid
	regSysState = 3166 // high byte: mode (charge/discharge); low byte: state
	regVbat     = 3169 // battery voltage, 0.1 V on the XH with an HV (APX) battery
	regIbat     = 3170 // battery current, s16, 0.1 A, negative while discharging
	regSOC      = 3171 // state of charge, 1 %
	regPdischrH = 3178 // discharge power, u32, 0.1 W
	regPchrH    = 3180 // charge power, u32, 0.1 W
)

// Holding registers (function 03) of the MOD TL3-XH used here.
const (
	regGridFirstRate    = 3036 // discharge power rate when Grid first, 1–255
	regGridFirstStopSOC = 3037 // stop discharge SoC when Grid first, 1–100 %
	regTouStart         = 3038 // time-of-use period 1 start; pairs every 2 registers
	regBatFirstRate     = 3047 // charge power rate when Battery first, 1–100 %
	regBatFirstStopSOC  = 3048 // stop charge SoC when Battery first, 1–100 %
	regAcChargeEnable   = 3049 // grid charging in Battery first: 1 enabled, 0 disabled
)

// SlotCount is the number of time-of-use periods the XH has. Work mode slot n
// is TOU period n−1.
const SlotCount = 8

// TOU bit fields of a period's start register (the end register keeps
// bits 13–15 reserved).
const (
	touMinMask   = 0x00FF // bits 0–7: minutes
	touHourShift = 8      // bits 8–12: hours
	touHourMask  = 0x1F00
	touPriShift  = 13 // bits 13–14: priority
	touPriMask   = 0x6000
	touEnable    = 0x8000 // bit 15: enabled
)

// TOU priorities (bits 13–14). The values match planner.Mode's numbering,
// so Mode↔TOU is the identity for now.
const (
	touLoadFirst = 0
	touBatFirst  = 1
	touGridFirst = 2
)

// Device is one Growatt inverter behind a Modbus TCP serial server. It is
// safe for concurrent use; Modbus requests are serialized by the client, and
// write-modify-write sequences by the device mutex.
type Device struct {
	c *modbus.Client

	mu sync.Mutex // serializes the read-modify-writes in Set

	// applyTimeout is how long a write may take to read back as written.
	applyTimeout time.Duration

	// firmware tells how periods are written (see SetFirmware); guarded by mu.
	firmware func() Firmware
}

// ErrNotApplied is a write the inverter acknowledged but that doesn't read
// back as written within the device's apply timeout.
var ErrNotApplied = errors.New("the inverter acknowledged the write but didn't apply it")

// defaultApplyTimeout covers the MOD 10KTL3-XH's apply delay (0.4–0.5 s
// measured) several times over.
const defaultApplyTimeout = 3 * time.Second

// applyPoll is how often a write is read back while waiting for it to apply.
const applyPoll = 100 * time.Millisecond

// New returns a device at addr ("host" or "host:port" of the serial server)
// addressed as Modbus unit unit.
func New(addr string, unit byte) *Device {
	return &Device{c: modbus.New(addr, unit), applyTimeout: defaultApplyTimeout}
}

// Close drops the connection. The next call redials.
func (d *Device) Close() { d.c.Close() }

// u32 reads a big-endian high+low word pair as an unsigned value.
func u32(hi, lo uint16) float64 {
	return float64(uint32(hi)<<16 | uint32(lo))
}

// Snapshot is one measurement read of the inverter: what the recorder needs,
// in the app's sign conventions (grid +import/−export, battery
// +charging/−discharging) and W.
type Snapshot struct {
	Status     uint16  // raw register 3000
	Mode       byte    // high byte of status
	MachStatus byte    // low byte of status
	PVW        float64 // PV total power
	LoadW      float64 // house load
	GridW      float64 // grid: + import, − export
	BatteryW   float64 // battery: + charging, − discharging
	SOCPct     float64 // 0–100
	Vbat       float64 // resolved to V
	Ibat       float64 // resolved to A
	Vac1       float64 // grid voltage phase 1, resolved to V
	Vac2       float64 // grid voltage phase 2, resolved to V
	Vac3       float64 // grid voltage phase 3, resolved to V
	Fac        float64 // grid frequency, resolved to Hz
	Vpv1, Ipv1 float64 // MPPT 1 voltage (V) and current (A)
	Vpv2, Ipv2 float64 // MPPT 2 voltage (V) and current (A)
	ChargeW    float64 // the battery's charge power (0 when not charging)
	DischargeW float64 // the battery's discharge power (0 when not discharging)
	SysMode    byte    // 3166 high byte: 0 none, 1 charge, 2 discharge
	SysState   byte    // 3166 low byte: 0 standby, 1 normal, 2 fault, 3 flash
}

// Measure reads the two measurement blocks and returns the snapshot. Two
// Modbus reads per call (an RTU round trip each): roughly a few hundred ms
// at 9600 baud.
func (d *Device) Measure(ctx context.Context) (*Snapshot, error) {
	// Block A: status and the power registers (3000–3047).
	a, err := d.c.ReadInput(ctx, regStatus, 48)
	if err != nil {
		return nil, fmt.Errorf("read measurements: %w", err)
	}
	// Block B: the battery/BDC block (3144–3181).
	b, err := d.c.ReadInput(ctx, regPriority, 38)
	if err != nil {
		return nil, fmt.Errorf("read battery block: %w", err)
	}
	u := func(base uint16, regs []uint16, reg uint16) uint16 {
		i := int(reg - base)
		if i < 0 || i >= len(regs) {
			return 0
		}
		return regs[i]
	}
	// pair reads a u32 (high word then low word) and scales it.
	pair := func(base uint16, regs []uint16, reg uint16, scale float64) float64 {
		i := int(reg - base)
		if i+1 >= len(regs) {
			return math.NaN()
		}
		return u32(regs[i], regs[i+1]) / scale
	}
	status := u(regStatus, a, regStatus)
	sysState := u(regPriority, b, regSysState)
	charge := pair(regPriority, b, regPchrH, 10)
	discharge := pair(regPriority, b, regPdischrH, 10)
	if math.IsNaN(charge) || math.IsNaN(discharge) {
		charge, discharge = 0, 0
	}
	soc := u(regPriority, b, regSOC)
	return &Snapshot{
		Status:     status,
		Mode:       byte(status >> 8),
		MachStatus: byte(status),
		PVW:        pair(regStatus, a, regPpvH, 10),
		LoadW:      pair(regStatus, a, regPtoloadH, 10),
		GridW:      pair(regStatus, a, regPtouserH, 10) - pair(regStatus, a, regPtogridH, 10),
		BatteryW:   charge - discharge,
		ChargeW:    charge,
		DischargeW: discharge,
		SOCPct:     float64(soc),
		// The protocol document gives 3169 as 0.01 V, but on the wire the XH
		// with an APX HV battery reports 0.1 V (7040 = 704.0 V, matching
		// the monitoring system's reading and the BDC's own voltage at 3092).
		// 3170 is signed.
		Vbat:     float64(u(regPriority, b, regVbat)) / 10,
		Ibat:     float64(int16(u(regPriority, b, regIbat))) / 10,
		Vac1:     float64(u(regStatus, a, regVac1)) / 10,
		Vac2:     float64(u(regStatus, a, regVac2)) / 10,
		Vac3:     float64(u(regStatus, a, regVac3)) / 10,
		Fac:      float64(u(regStatus, a, regFac)) / 100,
		Vpv1:     float64(u(regStatus, a, regVpv1)) / 10,
		Ipv1:     float64(u(regStatus, a, regVpv1+1)) / 10,
		Vpv2:     float64(u(regStatus, a, regVpv2)) / 10,
		Ipv2:     float64(u(regStatus, a, regVpv2+1)) / 10,
		SysMode:  byte(sysState >> 8),
		SysState: byte(sysState),
	}, nil
}

// touStarts are the holding registers of each period's start; the end is the
// next register. The XH puts the battery-first settings at 3047–3049 between
// periods 4 and 5, so the pairs are not contiguous.
var touStarts = [SlotCount]uint16{3038, 3040, 3042, 3044, 3050, 3052, 3054, 3056}

// Settings are the control-side registers the planner drives, read from the
// holding registers.
type Settings struct {
	GridFirstRate    int  // % discharge power rate when Grid first
	GridFirstStopSOC int  // % stop discharge SoC when Grid first
	BatFirstRate     int  // % charge power rate when Battery first
	BatFirstStopSOC  int  // % stop charge SoC when Battery first
	AcCharge         bool // grid charging enabled in Battery first
	// Tou holds every time-of-use period as a raw start/end register pair.
	Tou [SlotCount][2]uint16
}

// touBase is the holding register of period n's start (0-based period).
// touStart is the holding register of period n's start register (0-based
// period).
func touStart(n int) uint16 { return touStarts[n] }

// Settings reads the control block (holding 3036–3057).
func (d *Device) Settings(ctx context.Context) (*Settings, error) {
	regs, err := d.c.ReadHolding(ctx, regGridFirstRate, 22) // 3036..3057
	if err != nil {
		return nil, fmt.Errorf("read settings: %w", err)
	}
	at := func(reg uint16) int {
		i := int(reg - regGridFirstRate)
		if i < 0 || i >= len(regs) {
			return 0
		}
		return int(regs[i])
	}
	s := &Settings{
		GridFirstRate:    at(regGridFirstRate),
		GridFirstStopSOC: at(regGridFirstStopSOC),
		BatFirstRate:     at(regBatFirstRate),
		BatFirstStopSOC:  at(regBatFirstStopSOC),
		AcCharge:         at(regAcChargeEnable) == 1,
	}
	for n := 0; n < SlotCount; n++ {
		s.Tou[n][0] = uint16(at(touStart(n)))
		s.Tou[n][1] = uint16(at(touStart(n) + 1))
	}
	return s, nil
}

// deviceMode is the machine status as a word: the one the pages show in the
// inverter row.
func deviceMode(status uint16) string {
	switch byte(status) { // low byte: the machine status
	case 0:
		return "Standby"
	case 1:
		return "Normal"
	case 2:
		return "Off-grid"
	case 3:
		return "Fault"
	case 4:
		return "Flash"
	}
	return fmt.Sprintf("Unknown (%d)", byte(status))
}

// Status reads the measurements and the control settings and builds the same
// solar.Status snapshot the app works with: the topic names as keys, the
// work mode slots as planner mode strings, and the parsed power values in W.
func (d *Device) Status(ctx context.Context) (*solar.Status, error) {
	meas, err := d.Measure(ctx)
	if err != nil {
		return nil, err
	}
	set, err := d.Settings(ctx)
	if err != nil {
		return nil, err
	}
	st := &solar.Status{SiteName: d.c.Addr, Slots: map[int]solar.Slot{}, Values: map[string]string{}}
	st.DeviceMode = deviceMode(meas.Status)
	st.SOC = fmt.Sprintf("%.0f %%", meas.SOCPct)
	st.BatteryPower = fmt.Sprintf("%.0f W", meas.BatteryW)
	st.PVPower = fmt.Sprintf("%.0f W", meas.PVW)
	st.GridPower = fmt.Sprintf("%.0f W", meas.GridW)
	st.LoadPower = fmt.Sprintf("%.0f W", meas.LoadW)
	st.GridVoltage = fmt.Sprintf("%.1f V", meas.Vac1)
	st.SOCPercent, st.SOCKnown = meas.SOCPct, true
	st.BatteryPowerW, st.PVPowerW = meas.BatteryW, meas.PVW
	st.GridPowerW, st.LoadPowerW = meas.GridW, meas.LoadW
	st.BFChargeRate = strconv.Itoa(set.BatFirstRate)
	st.BFStopCharge = strconv.Itoa(set.BatFirstStopSOC)

	// The measurements by topic too: the guard and the grid charging rate
	// cap read them from Values, and a missing one means "no measurement".
	w := func(v float64) string { return strconv.FormatFloat(math.Round(v), 'f', -1, 64) }
	st.Values[solar.TopicPV] = w(meas.PVW)
	st.Values[solar.TopicLoad] = w(meas.LoadW)
	st.Values[solar.TopicGrid] = w(meas.GridW)
	st.Values[solar.TopicBattery] = w(meas.BatteryW)
	st.Values[solar.TopicSOC] = w(meas.SOCPct)

	st.Values[solar.Inverter+"/battery_first_charge_rate"] = st.BFChargeRate
	st.Values[solar.Inverter+"/battery_first_stop_charge"] = st.BFStopCharge
	st.Values[solar.Inverter+"/battery_first_grid_charge"] = map[bool]string{true: "Enabled", false: "Disabled"}[set.AcCharge]
	st.Values[solar.Inverter+"/grid_first_discharge_rate"] = strconv.Itoa(set.GridFirstRate)
	st.Values[solar.Inverter+"/grid_first_stop_discharge"] = strconv.Itoa(set.GridFirstStopSOC)
	for n := 0; n < SlotCount; n++ {
		en, pri, start, end := decodeTou(set.Tou[n])
		if start == "" { // an unset period has no times
			continue
		}
		st.Slots[n+1] = solar.Slot{N: n + 1, Enabled: en, Priority: pri, Start: start, End: end}
		st.Values[solar.SlotTopic(n+1, "enabled")] = map[bool]string{true: "true", false: "false"}[en]
		st.Values[solar.SlotTopic(n+1, "priority")] = pri
		st.Values[solar.SlotTopic(n+1, "start")] = start
		st.Values[solar.SlotTopic(n+1, "end")] = end
	}
	return st, nil
}

// decodeTou turns a period's raw start/end registers into the planner's slot
// view. A period whose registers are both zero has never been set: no times.
func decodeTou(pair [2]uint16) (enabled bool, priority, start, end string) {
	startReg, endReg := pair[0], pair[1]
	if startReg == 0 && endReg == 0 {
		return false, "", "", ""
	}
	enabled = startReg&touEnable != 0
	switch (startReg & touPriMask) >> touPriShift {
	case touLoadFirst:
		priority = planner.LoadFirst.String()
	case touBatFirst:
		priority = planner.BatteryFirst.String()
	case touGridFirst:
		priority = planner.GridFirst.String()
	}
	hh := func(reg uint16) (int, int) {
		return int((reg & touHourMask) >> touHourShift), int(reg & touMinMask)
	}
	sh, sm := hh(startReg)
	eh, em := hh(endReg)
	start = fmt.Sprintf("%02d:%02d", sh, sm)
	end = fmt.Sprintf("%02d:%02d", eh, em)
	return enabled, priority, start, end
}

// Set writes one inverter setting by topic, e.g.
// Set("inverter_1/work_mode_slot_1_enabled", "true"). Each write is its own
// Modbus transaction; the priority and enabled bits live in the period's
// start register, so those writes are read-modify-write.
//
// Every write is function 16 (write multiple registers), a period's start
// and end registers together, and returns only once it reads back as written
// (see writeApplied).
func (d *Device) Set(ctx context.Context, topic, value string) error {
	if !strings.HasPrefix(topic, solar.Inverter+"/") {
		return fmt.Errorf("growatt: topic %q does not belong to inverter %s", topic, solar.Inverter)
	}
	name := strings.TrimPrefix(topic, solar.Inverter+"/")
	d.mu.Lock()
	defer d.mu.Unlock()
	switch name {
	case "battery_first_charge_rate":
		return d.writePercent(ctx, regBatFirstRate, value)
	case "battery_first_stop_charge":
		return d.writePercent(ctx, regBatFirstStopSOC, value)
	case "grid_first_discharge_rate":
		return d.writePercent(ctx, regGridFirstRate, value)
	case "grid_first_stop_discharge":
		return d.writePercent(ctx, regGridFirstStopSOC, value)
	case "battery_first_grid_charge":
		switch {
		case strings.EqualFold(value, "enabled"):
			return d.write(ctx, regAcChargeEnable, 1)
		case strings.EqualFold(value, "disabled"):
			return d.write(ctx, regAcChargeEnable, 0)
		}
		return fmt.Errorf("growatt: %s must be Enabled or Disabled, got %q", topic, value)
	}
	// Work mode slot topics.
	var n int
	var field string
	if _, err := fmt.Sscanf(name, "work_mode_slot_%d_%s", &n, &field); err != nil || n < 1 || n > SlotCount {
		return fmt.Errorf("growatt: unknown topic %q", topic)
	}
	switch field {
	case "start", "end":
		h, m, err := parseHHMM(value)
		if err != nil {
			return fmt.Errorf("growatt: %s: %w", topic, err)
		}
		i := 0 // start register
		if field == "end" {
			i = 1
		}
		return d.updateTou(ctx, n-1, func(p *[2]uint16) {
			// Keep the reserved/flag bits of the register; only the time changes.
			p[i] = p[i]&^touHourMask&^touMinMask | uint16(h)<<touHourShift | uint16(m)
		})
	case "priority":
		pri, err := touPriority(value)
		if err != nil {
			return fmt.Errorf("growatt: %s: %w", topic, err)
		}
		return d.updateTou(ctx, n-1, func(p *[2]uint16) {
			p[0] = p[0]&^touPriMask | pri<<touPriShift
		})
	case "enabled":
		switch {
		case strings.EqualFold(value, "true"):
			return d.updateTou(ctx, n-1, func(p *[2]uint16) { p[0] |= touEnable })
		case strings.EqualFold(value, "false"):
			return d.updateTou(ctx, n-1, func(p *[2]uint16) { p[0] &^= touEnable })
		}
		return fmt.Errorf("growatt: %s must be true or false, got %q", topic, value)
	}
	return fmt.Errorf("growatt: unknown topic %q", topic)
}

// updateTou read-modify-writes a period's start and end registers through
// modify, as one function 16 write of both.
func (d *Device) updateTou(ctx context.Context, period int, modify func(*[2]uint16)) error {
	reg := touStart(period)
	cur, err := d.c.ReadHolding(ctx, reg, 2)
	if err != nil {
		return err
	}
	if len(cur) != 2 {
		return fmt.Errorf("growatt: read %d registers at %d, want 2", len(cur), reg)
	}
	p := [2]uint16{cur[0], cur[1]}
	modify(&p)
	_, _, err = d.writePeriod(ctx, period, p, nil, false)
	return err
}

// write writes one holding register with function 16 (see Set).
func (d *Device) write(ctx context.Context, reg, value uint16) error {
	_, err := d.writeApplied(ctx, reg, []uint16{value})
	return err
}

// writeApplied writes registers with function 16 and returns once they read
// back as written, with what they read. The MOD 10KTL3-XH acknowledges a
// write at once but applies it about 0.4–0.5 s later, reading the old values
// until then: returning early lets the next read-modify-write read those and
// write them back, undoing this write. Not reading back as written within
// applyTimeout is ErrNotApplied.
func (d *Device) writeApplied(ctx context.Context, reg uint16, vals []uint16) ([]uint16, error) {
	if err := d.c.WriteRegisters(ctx, reg, vals); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(d.applyTimeout)
	for {
		after, err := d.c.ReadHolding(ctx, reg, uint16(len(vals)))
		if err != nil {
			return nil, fmt.Errorf("read back: %w", err)
		}
		if slices.Equal(after, vals) {
			return after, nil
		}
		if !time.Now().Before(deadline) {
			return after, fmt.Errorf("register %d: %w", reg, ErrNotApplied)
		}
		select {
		case <-ctx.Done():
			return after, ctx.Err()
		case <-time.After(applyPoll):
		}
	}
}

// writePercent parses value as a percentage (0–255) and writes it.
func (d *Device) writePercent(ctx context.Context, reg uint16, value string) error {
	f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || f < 0 || f > 255 || !finite(f) {
		return fmt.Errorf("growatt: %q is not a percentage", value)
	}
	return d.write(ctx, reg, uint16(math.Round(f)))
}

// touPriority parses a priority name (the planner's mode strings,
// case-insensitive) into the TOU bits.
func touPriority(value string) (uint16, error) {
	switch {
	case strings.EqualFold(value, planner.LoadFirst.String()):
		return touLoadFirst, nil
	case strings.EqualFold(value, planner.BatteryFirst.String()):
		return touBatFirst, nil
	case strings.EqualFold(value, planner.GridFirst.String()):
		return touGridFirst, nil
	}
	return 0, fmt.Errorf("%q is not a priority (load/battery/grid first)", value)
}

// parseHHMM reads "HH:MM" (or "H:MM").
func parseHHMM(value string) (h, m int, err error) {
	if _, err := fmt.Sscanf(strings.TrimSpace(value), "%d:%d", &h, &m); err != nil {
		return 0, 0, fmt.Errorf("%q is not a time", value)
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("%q is not a time of day", value)
	}
	return h, m, nil
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
