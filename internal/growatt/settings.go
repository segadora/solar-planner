package growatt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"solar-planner/internal/modbus"
	"solar-planner/internal/planner"
)

// The inverter settings page: every holding register the protocol document
// ("Growatt Inverter Modbus RTU Protocol II" v1.39) describes for the MOD
// TL3-XH, decoded to a value with its unit, and written back with function 16
// like the control path does. The planner's own registers (the battery-first
// and grid-first settings and the time-of-use periods) are here too, marked
// Managed: automatic control rewrites them.
//
// Some registers are deliberately read-only here although the inverter
// accepts writes: the grid-code protection limits (set by the installer for
// the country's grid code) and the Modbus address and baud rate (a change cuts
// the app's connection). Commands (firmware update, factory reset, BDC reset)
// are left out.

// Kind is how a setting's registers are decoded and edited.
type Kind string

const (
	// KindNumber is an integer register (two registers: a high+low u32)
	// times Scale, optionally signed.
	KindNumber Kind = "number"
	// KindEnum is one register holding one of Options.
	KindEnum Kind = "enum"
	// KindBool is one register, 0 or 1.
	KindBool Kind = "bool"
	// KindTemp is a battery temperature limit: 0.1 °C, with 1000–1400
	// meaning −0.0 to −40.0 °C.
	KindTemp Kind = "temp"
	// KindText is ASCII, two characters per register.
	KindText Kind = "text"
	// KindBits is a bit field, shown in hex.
	KindBits Kind = "bits"
	// KindClock is the inverter's clock: year, month, day, hour, minute,
	// second and weekday in seven registers.
	KindClock Kind = "clock"
)

// Option is one value of an enum setting, or a special value of a number.
type Option struct {
	Value int    `json:"value"`
	Label string `json:"label"`
}

// Setting describes one setting: where it lives and how it is decoded.
type Setting struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	Label string `json:"label"`
	Reg   uint16 `json:"reg"`
	Count uint16 `json:"count"`
	Kind  Kind   `json:"kind"`
	// Scale is the unit of one count (KindNumber): value = raw × Scale.
	Scale  float64 `json:"scale,omitempty"`
	Signed bool    `json:"signed,omitempty"`
	Unit   string  `json:"unit,omitempty"`
	// Min and Max bound a written value, in the unit (KindNumber, KindTemp).
	Min float64 `json:"min"`
	Max float64 `json:"max"`
	// Special are raw values outside Min–Max with a meaning of their own
	// (e.g. 255: not limited).
	Special []Option `json:"special,omitempty"`
	Options []Option `json:"options,omitempty"`
	// ReadOnly settings are shown but not written.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Danger asks the page to confirm a write: it can stop the inverter,
	// the battery or the grid connection.
	Danger bool `json:"danger,omitempty"`
	// Managed settings are written by automatic control.
	Managed bool   `json:"managed,omitempty"`
	Note    string `json:"note,omitempty"`

	// noVerify skips the read-back after a write: a command register that
	// reads back as something else.
	noVerify bool
}

// Group is a card of the settings page.
type Group struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Groups are the cards, in page order.
var Groups = []Group{
	{"control", "Battery control"},
	{"inverter", "Inverter"},
	{"export", "Export limit"},
	{"battery", "Battery"},
	{"backup", "Backup output"},
	{"comm", "Communication"},
	{"grid", "Grid protection"},
	{"info", "Device information"},
}

// pct is a 1–100 % setting.
func pct(id, group, label string, reg uint16) Setting {
	return Setting{ID: id, Group: group, Label: label, Reg: reg, Kind: KindNumber, Scale: 1, Unit: "%", Min: 1, Max: 100}
}

// roNum is a read-only number.
func roNum(id, group, label string, reg uint16, scale float64, unit string) Setting {
	return Setting{ID: id, Group: group, Label: label, Reg: reg, Kind: KindNumber, Scale: scale, Unit: unit, ReadOnly: true}
}

// roText is read-only ASCII over count registers.
func roText(id, label string, reg, count uint16) Setting {
	return Setting{ID: id, Group: "info", Label: label, Reg: reg, Count: count, Kind: KindText, ReadOnly: true}
}

// gridLimit is a read-only grid-code protection limit.
func gridLimit(id, label string, reg uint16, scale float64, unit string) Setting {
	return roNum(id, "grid", label, reg, scale, unit)
}

// Catalog is every setting, in page order within its group.
var Catalog = buildCatalog()

func buildCatalog() []Setting {
	managed := func(s Setting) Setting {
		s.Managed = true
		return s
	}
	lead := "Lead-acid batteries only; a lithium battery's BMS sets its own limits."
	cs := []Setting{
		// The planner's registers (time-of-use periods are separate).
		managed(pct("battery_first_charge_rate", "control", "Battery first: charge power rate", regBatFirstRate)),
		func() Setting {
			s := managed(pct("battery_first_stop_soc", "control", "Battery first: stop charging at", regBatFirstStopSOC))
			s.Note = "The MOD 10KTL3-XH has refused values below 15 %."
			return s
		}(),
		managed(Setting{ID: "ac_charge", Group: "control", Label: "Battery first: charge from the grid", Reg: regAcChargeEnable, Kind: KindBool}),
		managed(pct("grid_first_discharge_rate", "control", "Grid first: discharge power rate", regGridFirstRate)),
		managed(pct("grid_first_stop_soc", "control", "Grid first: stop discharging at", regGridFirstStopSOC)),

		// The inverter.
		{ID: "on_off", Group: "inverter", Label: "Switch on/off", Reg: 0, Kind: KindEnum, Danger: true, noVerify: true,
			Options: []Option{{1, "Inverter on"}, {0, "Inverter off"}, {3, "Battery (BDC) on"}, {2, "Battery (BDC) off"}},
			Note:    "Off stops the inverter (or the battery) until it is switched on again."},
		{ID: "clock", Group: "inverter", Label: "Clock", Reg: 45, Count: 7, Kind: KindClock, noVerify: true,
			Note: "The time-of-use periods run on this clock."},
		{ID: "active_power_rate", Group: "inverter", Label: "Maximum active power", Reg: 3, Kind: KindNumber, Scale: 1, Unit: "%",
			Min: 0, Max: 100, Special: []Option{{255, "Not limited"}}},
		{ID: "reactive_power_rate", Group: "inverter", Label: "Maximum reactive power", Reg: 4, Kind: KindNumber, Scale: 1, Unit: "%",
			Signed: true, Min: -100, Max: 100, Special: []Option{{255, "Not limited"}}, Danger: true},
		{ID: "power_factor", Group: "inverter", Label: "Power factor (× 10000)", Reg: 5, Kind: KindNumber, Scale: 1,
			Min: 0, Max: 20000, Danger: true, Note: "0–10000 is under-excited, above that over-excited."},
		{ID: "pf_model", Group: "inverter", Label: "Power factor mode", Reg: 89, Kind: KindEnum, Danger: true,
			Options: []Option{{0, "PF = 1"}, {1, "PF as set"}, {2, "Default PF curve"}, {3, "User PF curve"},
				{4, "Under-excited reactive power"}, {5, "Over-excited reactive power"}, {6, "Q(V)"},
				{7, "Direct control"}, {8, "Static capacitive QV"}, {9, "Static inductive QV"}}},
		{ID: "pf_memory", Group: "inverter", Label: "Keep the power settings after a restart", Reg: 2, Kind: KindBool,
			Note: "Applies to the active and reactive power and the power factor."},
		{ID: "pv_start_voltage", Group: "inverter", Label: "PV start voltage", Reg: 17, Kind: KindNumber, Scale: 0.1, Unit: "V", Min: 0, Max: 1100},
		{ID: "start_time", Group: "inverter", Label: "Start delay", Reg: 18, Kind: KindNumber, Scale: 1, Unit: "s", Min: 0, Max: 65535},
		{ID: "restart_delay", Group: "inverter", Label: "Restart delay after a fault", Reg: 19, Kind: KindNumber, Scale: 1, Unit: "s", Min: 0, Max: 65535},
		{ID: "power_start_slope", Group: "inverter", Label: "Power start slope", Reg: 20, Kind: KindNumber, Scale: 0.1, Unit: "%", Min: 0.1, Max: 100},
		{ID: "power_restart_slope", Group: "inverter", Label: "Power restart slope", Reg: 21, Kind: KindNumber, Scale: 0.1, Unit: "%", Min: 0.1, Max: 100},
		{ID: "lcd_language", Group: "inverter", Label: "Display language", Reg: 15, Kind: KindEnum,
			Options: []Option{{0, "Italian"}, {1, "English"}, {2, "German"}, {3, "Spanish"}, {4, "French"}, {5, "Chinese"},
				{6, "Polish"}, {7, "Portuguese"}, {8, "Hungarian"}}},
		{ID: "tracker_model", Group: "inverter", Label: "PV input mode", Reg: 124, Kind: KindEnum, Danger: true,
			Options: []Option{{0, "Independent"}, {1, "DC source"}, {2, "Parallel"}}},
		{ID: "g100_failsafe", Group: "inverter", Label: "G100 fail-safe", Reg: 42, Kind: KindBool},
		{ID: "dry_contact", Group: "inverter", Label: "Dry contact", Reg: 3016, Kind: KindBool},
		{ID: "dry_contact_on", Group: "inverter", Label: "Dry contact on at", Reg: 3017, Kind: KindNumber, Scale: 0.1, Unit: "%", Min: 0, Max: 100},
		{ID: "dry_contact_off", Group: "inverter", Label: "Dry contact off at", Reg: 3019, Kind: KindNumber, Scale: 0.1, Unit: "%", Min: 0, Max: 100},

		// Export limitation and the busbar (main fuse) protection.
		{ID: "export_limit", Group: "export", Label: "Export limit", Reg: 122, Kind: KindEnum,
			Options: []Option{{0, "Disabled"}, {1, "Meter (RS485)"}, {2, "Meter (RS232)"}, {3, "CT"}}},
		{ID: "export_limit_rate", Group: "export", Label: "Export limit power", Reg: 123, Kind: KindNumber, Scale: 0.1, Unit: "%",
			Signed: true, Min: -100, Max: 100, Note: "Of the inverter's rated power."},
		{ID: "export_limit_failed_rate", Group: "export", Label: "Power when the export limit fails", Reg: 3000, Kind: KindNumber,
			Scale: 0.1, Unit: "%", Min: 0, Max: 100, Note: "For example when the meter is lost."},
		{ID: "busbar_protect", Group: "export", Label: "Busbar protection", Reg: 3272, Kind: KindBool},
		{ID: "busbar_current", Group: "export", Label: "Busbar protection current", Reg: 3273, Kind: KindNumber, Scale: 1, Unit: "A", Min: 0, Max: 500},
		{ID: "busbar_fail_current", Group: "export", Label: "Busbar current without the meter", Reg: 3274, Kind: KindNumber, Scale: 1, Unit: "A", Min: 0, Max: 500},

		// The battery.
		{ID: "battery_type", Group: "battery", Label: "Battery type", Reg: 3070, Kind: KindEnum, Danger: true,
			Options: []Option{{0, "Lithium"}, {1, "Lead-acid"}, {2, "Other"}}},
		{ID: "bat_temp_discharge_low", Group: "battery", Label: "Lowest temperature for discharging", Reg: 3031, Kind: KindTemp, Unit: "°C", Min: -40, Max: 20},
		{ID: "bat_temp_discharge_high", Group: "battery", Label: "Highest temperature for discharging", Reg: 3032, Kind: KindTemp, Unit: "°C", Min: 0, Max: 100},
		{ID: "bat_temp_charge_low", Group: "battery", Label: "Lowest temperature for charging", Reg: 3033, Kind: KindTemp, Unit: "°C", Min: -40, Max: 20},
		{ID: "bat_temp_charge_high", Group: "battery", Label: "Highest temperature for charging", Reg: 3034, Kind: KindTemp, Unit: "°C", Min: 0, Max: 100},
		{ID: "under_freq_discharge_delay", Group: "battery", Label: "Under-frequency discharge delay", Reg: 3035, Kind: KindNumber, Scale: 50, Unit: "ms", Min: 0, Max: 65535 * 50},
		{ID: "float_charge_current", Group: "battery", Label: "Float charge current", Reg: 3024, Kind: KindNumber, Scale: 0.1, Unit: "A", Min: 0, Max: 6553.5, Danger: true, Note: lead},
		{ID: "vbat_warning", Group: "battery", Label: "Low battery warning", Reg: 3025, Kind: KindNumber, Scale: 0.1, Unit: "V", Min: 0, Max: 6553.5, Danger: true, Note: lead},
		{ID: "vbat_warning_clear", Group: "battery", Label: "Low battery warning cleared at", Reg: 3026, Kind: KindNumber, Scale: 0.1, Unit: "V", Min: 0, Max: 6553.5, Danger: true, Note: lead},
		{ID: "vbat_stop_discharge", Group: "battery", Label: "Battery cut-off voltage", Reg: 3027, Kind: KindNumber, Scale: 0.1, Unit: "V", Min: 0, Max: 6553.5, Danger: true, Note: lead},
		{ID: "vbat_stop_charge", Group: "battery", Label: "Battery over-charge voltage", Reg: 3028, Kind: KindNumber, Scale: 0.01, Unit: "V", Min: 0, Max: 655.35, Danger: true, Note: lead},
		{ID: "vbat_start_discharge", Group: "battery", Label: "Battery start-discharge voltage", Reg: 3029, Kind: KindNumber, Scale: 0.01, Unit: "V", Min: 0, Max: 655.35, Danger: true, Note: lead},
		{ID: "vbat_constant_charge", Group: "battery", Label: "Battery constant-charge voltage", Reg: 3030, Kind: KindNumber, Scale: 0.01, Unit: "V", Min: 0, Max: 655.35, Danger: true, Note: lead},

		// The backup (EPS) output.
		{ID: "eps", Group: "backup", Label: "Backup output (EPS)", Reg: 3079, Kind: KindBool},
		{ID: "eps_voltage", Group: "backup", Label: "Backup output voltage", Reg: 3080, Kind: KindEnum,
			Options: []Option{{0, "230 V"}, {1, "208 V"}, {2, "240 V"}}},
		{ID: "eps_frequency", Group: "backup", Label: "Backup output frequency", Reg: 3081, Kind: KindEnum,
			Options: []Option{{0, "50 Hz"}, {1, "60 Hz"}}},
		{ID: "backup_box", Group: "backup", Label: "Backup box fitted", Reg: 3082, Kind: KindBool},
		{ID: "manual_off_grid", Group: "backup", Label: "Off-grid on external command", Reg: 3021, Kind: KindBool},
		{ID: "bypass_mode", Group: "backup", Label: "Bypass mode", Reg: 3282, Kind: KindBool},

		// Communication: read-only, a change would cut the app's connection.
		{ID: "com_address", Group: "comm", Label: "Modbus address", Reg: 30, Kind: KindNumber, Scale: 1, ReadOnly: true,
			Note: "Read-only here: a change cuts the app's connection."},
		{ID: "baud_rate", Group: "comm", Label: "Baud rate", Reg: 22, Kind: KindEnum, ReadOnly: true,
			Options: []Option{{0, "9600"}, {1, "38400"}}},
		{ID: "com_address_2", Group: "comm", Label: "Modbus address (second register)", Reg: 3085, Kind: KindNumber, Scale: 1, ReadOnly: true},
		{ID: "baud_rate_2", Group: "comm", Label: "Baud rate (second register)", Reg: 3086, Kind: KindEnum, ReadOnly: true,
			Options: []Option{{0, "9600"}, {1, "38400"}}},
		roNum("modbus_version", "comm", "Modbus protocol version", 88, 0.01, ""),

		// Grid protection: the grid code's limits, read-only.
		{ID: "safety_functions", Group: "grid", Label: "Safety functions", Reg: 1, Kind: KindBits, ReadOnly: true,
			Note: "Bit 0 SPI, 1 auto test, 2 LVFRT, 3 frequency derating, 4 soft start, 5 DRMS, 6 volt-power, 7 HVFRT, 8 ROCOF, 11 AC coupling."},
		gridLimit("vac_low_1", "Grid voltage low limit 1", 52, 0.1, "V"),
		gridLimit("vac_high_1", "Grid voltage high limit 1", 53, 0.1, "V"),
		gridLimit("fac_low_1", "Grid frequency low limit 1", 54, 0.01, "Hz"),
		gridLimit("fac_high_1", "Grid frequency high limit 1", 55, 0.01, "Hz"),
		gridLimit("vac_low_2", "Grid voltage low limit 2", 56, 0.1, "V"),
		gridLimit("vac_high_2", "Grid voltage high limit 2", 57, 0.1, "V"),
		gridLimit("fac_low_2", "Grid frequency low limit 2", 58, 0.01, "Hz"),
		gridLimit("fac_high_2", "Grid frequency high limit 2", 59, 0.01, "Hz"),
		gridLimit("vac_low_3", "Grid voltage low limit 3", 60, 0.1, "V"),
		gridLimit("vac_high_3", "Grid voltage high limit 3", 61, 0.1, "V"),
		gridLimit("fac_low_3", "Grid frequency low limit 3", 62, 0.01, "Hz"),
		gridLimit("fac_high_3", "Grid frequency high limit 3", 63, 0.01, "Hz"),
		gridLimit("vac_low_connect", "Grid voltage low limit to connect", 64, 0.1, "V"),
		gridLimit("vac_high_connect", "Grid voltage high limit to connect", 65, 0.1, "V"),
		gridLimit("fac_low_connect", "Grid frequency low limit to connect", 66, 0.01, "Hz"),
		gridLimit("fac_high_connect", "Grid frequency high limit to connect", 67, 0.01, "Hz"),
		gridLimit("vac_low_1_time", "Grid voltage low limit 1 time", 68, 1, "cycles"),
		gridLimit("vac_high_1_time", "Grid voltage high limit 1 time", 69, 1, "cycles"),
		gridLimit("vac_low_2_time", "Grid voltage low limit 2 time", 70, 1, "cycles"),
		gridLimit("vac_high_2_time", "Grid voltage high limit 2 time", 71, 1, "cycles"),
		gridLimit("fac_low_1_time", "Grid frequency low limit 1 time", 72, 1, "cycles"),
		gridLimit("fac_high_1_time", "Grid frequency high limit 1 time", 73, 1, "cycles"),
		gridLimit("fac_low_2_time", "Grid frequency low limit 2 time", 74, 1, "cycles"),
		gridLimit("fac_high_2_time", "Grid frequency high limit 2 time", 75, 1, "cycles"),
		gridLimit("vac_low_3_time", "Grid voltage low limit 3 time", 76, 1, "cycles"),
		gridLimit("vac_high_3_time", "Grid voltage high limit 3 time", 77, 1, "cycles"),
		gridLimit("fac_low_3_time", "Grid frequency low limit 3 time", 78, 1, "cycles"),
		gridLimit("fac_high_3_time", "Grid frequency high limit 3 time", 79, 1, "cycles"),
		gridLimit("u10min", "10-minute average voltage limit", 80, 0.1, "V"),
		gridLimit("pv_voltage_high_fault", "PV over-voltage fault", 81, 0.1, "V"),
		gridLimit("freq_derate_start", "Frequency derating start", 91, 0.01, "Hz"),
		gridLimit("freq_load_rate", "Frequency–load limit rate", 92, 0.1, "%"),

		// Device information.
		roText("serial", "Serial number", 3001, 15),
		roText("serial_old", "Serial number (short)", 23, 5),
		roText("firmware", "Firmware", 9, 3),
		roText("control_firmware", "Control firmware", 12, 3),
		roText("fw_build", "Firmware build numbers", 82, 6),
		{ID: "module", Group: "info", Label: "Inverter model code", Reg: 28, Count: 2, Kind: KindBits, ReadOnly: true},
		roNum("dtc", "info", "Device type code", 43, 1, ""),
		{ID: "trackers", Group: "info", Label: "Trackers and phases", Reg: 44, Kind: KindBits, ReadOnly: true,
			Note: "High byte: MPPT trackers; low byte: output phases."},
		{ID: "nominal_power", Group: "info", Label: "Rated power", Reg: 6, Count: 2, Kind: KindNumber, Scale: 0.1, Unit: "VA", ReadOnly: true},
		roNum("nominal_pv_voltage", "info", "Normal PV voltage", 8, 0.1, "V"),
		roText("battery_serial", "Battery serial number", 3087, 8),
		roText("bdc_code", "Battery converter (BDC) software", 3096, 2),
		roNum("bdc_dtc", "info", "Battery converter type code", 3098, 1, ""),
		roText("dsp_code", "DSP software", 3099, 2),
		roText("dsp_version", "DSP software version", 3101, 1),
		roNum("bdc_monitor_version", "info", "BDC monitoring software version", 3103, 1, ""),
		roNum("bms_hw_version", "info", "BMS hardware version", 3104, 1, ""),
		roNum("bms_fw_version", "info", "BMS software version", 3105, 1, ""),
		roNum("bms_manufacturer", "info", "BMS manufacturer", 3106, 1, ""),
		{ID: "bms_comm", Group: "info", Label: "BMS connection", Reg: 3107, Kind: KindEnum, ReadOnly: true,
			Options: []Option{{0, "RS485"}, {1, "CAN"}}},
		roNum("bdc_parallel", "info", "Battery converters in parallel", 3112, 1, ""),
		{ID: "bdc_protocol", Group: "info", Label: "BDC protocol version", Reg: 3113, Kind: KindBits, ReadOnly: true},
		roNum("bdc_hw_version", "info", "BDC hardware version", 3115, 1, ""),
		roText("bcu_code", "BCU software", 3116, 2),
		roNum("fault_history", "info", "Historical fault count", 3118, 1, ""),
		roNum("cell_capacity", "info", "Rated cell capacity", 3119, 1, "Ah"),
		roNum("battery_capacity", "info", "Rated battery capacity", 3121, 1, ""),
		roText("box_firmware", "Backup box firmware", 3251, 2),
		roText("box_serial", "Backup box serial number", 3254, 15),
		roText("afci_firmware", "AFCI software", 3269, 2),
	}
	for i := range cs {
		if cs[i].Count == 0 {
			cs[i].Count = 1
		}
	}
	return cs
}

// SettingByID looks a setting up.
func SettingByID(id string) (Setting, bool) {
	for _, s := range Catalog {
		if s.ID == id {
			return s, true
		}
	}
	return Setting{}, false
}

// holdingBlocks are the holding register ranges of the MOD TL3-XH.
var holdingBlocks = [][2]uint16{{0, 125}, {3000, 125}, {3250, 125}}

// inputBlocks are its input register ranges.
var inputBlocks = [][2]uint16{{3000, 125}, {3125, 125}, {3250, 125}}

// chunk is the span read register by register range when the device
// refuses a whole block (an address it doesn't implement).
const chunk = 25

// readSpan reads count registers from start. When the device answers the
// span with a Modbus exception it is read again in chunks, keeping the ones
// that answer; a connection error ends the read.
func (d *Device) readSpan(ctx context.Context, input bool, start, count uint16, into map[uint16]uint16) error {
	read := d.c.ReadHolding
	if input {
		read = d.c.ReadInput
	}
	vals, err := read(ctx, start, count)
	if err == nil {
		for i, v := range vals {
			into[start+uint16(i)] = v
		}
		return nil
	}
	var ex *modbus.Exception
	if !errors.As(err, &ex) {
		return err
	}
	got := false
	for s := start; s < start+count; s += chunk {
		n := min(uint16(chunk), start+count-s)
		vals, cerr := read(ctx, s, n)
		if cerr != nil {
			if !errors.As(cerr, &ex) {
				return cerr
			}
			continue
		}
		got = true
		for i, v := range vals {
			into[s+uint16(i)] = v
		}
	}
	if !got {
		return err
	}
	return nil
}

// SettingValue is a setting with its current value.
type SettingValue struct {
	Setting
	// Value is the decoded value: a number in the unit, an enum or bool's
	// raw number, the text, the clock as "2006-01-02T15:04:05", the bits in hex.
	Value string   `json:"value"`
	Raw   []uint16 `json:"raw"`
	Error string   `json:"error,omitempty"`
}

// GroupView is one card with its settings.
type GroupView struct {
	Group
	Settings []SettingValue `json:"settings"`
}

// TouPeriod is one time-of-use period as the page edits it.
type TouPeriod struct {
	N        int       `json:"n"` // 1-based, the work mode slot number
	Enabled  bool      `json:"enabled"`
	Priority string    `json:"priority"` // planner mode name
	Start    string    `json:"start"`
	End      string    `json:"end"`
	Raw      [2]uint16 `json:"raw"`
	// Days are the weekdays the period runs on ("Mon" … "Sun"), from the
	// time-period firmware's extended register; nil is every day.
	Days []string `json:"days,omitempty"`
}

// SettingsView is the settings page.
type SettingsView struct {
	Groups []GroupView `json:"groups"`
	Tou    []TouPeriod `json:"tou"`
	// Firmware is "classic" or "time_period" (see Device.SetFirmware), and
	// Priorities the ones a period can be written with on it.
	Firmware   string   `json:"firmware"`
	Priorities []string `json:"priorities"`
	TouError   string   `json:"touError,omitempty"`
	// Errors are the register blocks that could not be read.
	Errors []string `json:"errors,omitempty"`
}

// ReadSettings reads the holding registers and decodes every setting. A block
// the device doesn't answer leaves its settings with an error; only a failure
// to read anything at all is an error.
func (d *Device) ReadSettings(ctx context.Context) (*SettingsView, error) {
	regs := map[uint16]uint16{}
	fw := d.Firmware()
	view := &SettingsView{Firmware: fw.String(), Priorities: fw.Priorities()}
	failed := 0
	for _, b := range holdingBlocks {
		if err := d.readSpan(ctx, false, b[0], b[1], regs); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			failed++
			view.Errors = append(view.Errors, fmt.Sprintf("holding registers %d–%d: %v", b[0], b[0]+b[1]-1, err))
		}
	}
	if failed == len(holdingBlocks) {
		return nil, fmt.Errorf("read settings: %s", strings.Join(view.Errors, "; "))
	}
	for _, g := range Groups {
		gv := GroupView{Group: g, Settings: []SettingValue{}}
		for _, s := range Catalog {
			if s.Group == g.ID {
				gv.Settings = append(gv.Settings, decodeSetting(s, regs))
			}
		}
		view.Groups = append(view.Groups, gv)
	}
	view.Tou = []TouPeriod{}
	for n := 0; n < SlotCount; n++ {
		a, okA := regs[touStart(n)]
		b, okB := regs[touStart(n)+1]
		if !okA || !okB {
			view.TouError = "the time-of-use registers could not be read"
			view.Tou = nil
			break
		}
		p := touPeriod(n+1, [2]uint16{a, b})
		if fw == FirmwareTimePeriod {
			if ext, ok := regs[regTimePeriodMode+uint16(n)]; ok {
				p = withExtended(p, ext)
			}
		}
		view.Tou = append(view.Tou, p)
	}
	return view, nil
}

// touPeriod decodes a period for the page; an unset one is a disabled Load
// first 00:00–00:00.
func touPeriod(n int, raw [2]uint16) TouPeriod {
	p := TouPeriod{N: n, Raw: raw}
	en, pri, start, end := decodeTou(raw)
	if start == "" {
		pri, start, end = planner.LoadFirst.String(), "00:00", "00:00"
	}
	if pri == "" { // priority 3 is undefined
		pri = planner.LoadFirst.String()
	}
	p.Enabled, p.Priority, p.Start, p.End = en, pri, start, end
	return p
}

// decodeSetting decodes s from the read registers.
func decodeSetting(s Setting, regs map[uint16]uint16) SettingValue {
	v := SettingValue{Setting: s, Raw: make([]uint16, 0, s.Count)}
	for i := uint16(0); i < s.Count; i++ {
		r, ok := regs[s.Reg+i]
		if !ok {
			v.Raw = nil
			v.Error = "not readable"
			return v
		}
		v.Raw = append(v.Raw, r)
	}
	val, err := decode(s, v.Raw)
	if err != nil {
		v.Error = err.Error()
	}
	v.Value = val
	return v
}

// decimals is the number of decimals a scale needs.
func decimals(scale float64) int {
	d := 0
	for scale > 0 && scale < 1 && d < 4 {
		scale *= 10
		d++
	}
	return d
}

func decode(s Setting, raw []uint16) (string, error) {
	switch s.Kind {
	case KindNumber:
		var n float64
		switch {
		case s.Count == 2:
			n = u32(raw[0], raw[1])
		case s.Signed:
			n = float64(int16(raw[0]))
		default:
			n = float64(raw[0])
		}
		return strconv.FormatFloat(n*s.Scale, 'f', decimals(s.Scale), 64), nil
	case KindEnum, KindBool:
		return strconv.Itoa(int(raw[0])), nil
	case KindTemp:
		return strconv.FormatFloat(decodeTemp(raw[0]), 'f', 1, 64), nil
	case KindText:
		return ascii(raw), nil
	case KindBits:
		var b strings.Builder
		b.WriteString("0x")
		for _, r := range raw {
			fmt.Fprintf(&b, "%04X", r)
		}
		return b.String(), nil
	case KindClock:
		t, ok := decodeClock(raw)
		if !ok {
			return "", fmt.Errorf("the clock reads %v", raw)
		}
		return t, nil
	}
	return "", fmt.Errorf("unknown kind %q", s.Kind)
}

// ascii is the registers' characters, high byte first, without padding.
func ascii(raw []uint16) string {
	b := make([]byte, 0, len(raw)*2)
	for _, r := range raw {
		b = append(b, byte(r>>8), byte(r))
	}
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, string(b)))
}

// decodeTemp: 0.1 °C, 1000–1400 meaning −0.0 to −40.0 °C.
func decodeTemp(r uint16) float64 {
	if r >= 1000 && r <= 1400 {
		return -float64(r-1000) / 10
	}
	return float64(r) / 10
}

// clockYear is the year a register holds: the protocol has the full year, but
// a two-digit one (years since 2000) is accepted too.
func clockYear(r uint16) int {
	if r < 100 {
		return 2000 + int(r)
	}
	return int(r)
}

func decodeClock(raw []uint16) (string, bool) {
	if len(raw) < 6 {
		return "", false
	}
	y, mo, d, h, mi, s := clockYear(raw[0]), int(raw[1]), int(raw[2]), int(raw[3]), int(raw[4]), int(raw[5])
	if mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || s > 59 {
		return "", false
	}
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d", y, mo, d, h, mi, s), true
}

// ClockLayout is how a clock value is written and shown.
const ClockLayout = "2006-01-02T15:04:05"

// encode turns a value from the page into the registers to write. cur is the
// setting's current registers (the clock keeps their year convention).
func encode(s Setting, value string, cur []uint16) ([]uint16, error) {
	value = strings.TrimSpace(value)
	switch s.Kind {
	case KindNumber:
		f, err := strconv.ParseFloat(value, 64)
		if err != nil || !finite(f) {
			return nil, fmt.Errorf("%q is not a number", value)
		}
		raw := math.Round(f / s.Scale)
		special := false
		for _, o := range s.Special {
			if raw == float64(o.Value) {
				special = true
			}
		}
		const eps = 1e-9
		if !special && (f < s.Min-eps || f > s.Max+eps) {
			return nil, fmt.Errorf("%s must be from %s to %s%s", s.Label, trimFloat(s.Min), trimFloat(s.Max), unitSuffix(s.Unit))
		}
		switch {
		case s.Count == 2:
			if raw < 0 || raw > math.MaxUint32 {
				return nil, fmt.Errorf("%q is out of range", value)
			}
			u := uint32(raw)
			return []uint16{uint16(u >> 16), uint16(u)}, nil
		case s.Signed:
			if raw < math.MinInt16 || raw > math.MaxInt16 {
				return nil, fmt.Errorf("%q is out of range", value)
			}
			return []uint16{uint16(int16(raw))}, nil
		default:
			if raw < 0 || raw > math.MaxUint16 {
				return nil, fmt.Errorf("%q is out of range", value)
			}
			return []uint16{uint16(raw)}, nil
		}
	case KindEnum:
		n, err := strconv.Atoi(value)
		if err == nil {
			for _, o := range s.Options {
				if o.Value == n {
					return []uint16{uint16(n)}, nil
				}
			}
		}
		return nil, fmt.Errorf("%q is not one of the values of %s", value, s.Label)
	case KindBool:
		switch strings.ToLower(value) {
		case "1", "true", "on", "enabled":
			return []uint16{1}, nil
		case "0", "false", "off", "disabled":
			return []uint16{0}, nil
		}
		return nil, fmt.Errorf("%q is not on or off", value)
	case KindTemp:
		f, err := strconv.ParseFloat(value, 64)
		if err != nil || !finite(f) {
			return nil, fmt.Errorf("%q is not a number", value)
		}
		if f < s.Min || f > s.Max {
			return nil, fmt.Errorf("%s must be from %s to %s%s", s.Label, trimFloat(s.Min), trimFloat(s.Max), unitSuffix(s.Unit))
		}
		if f < 0 {
			return []uint16{1000 + uint16(math.Round(-f*10))}, nil
		}
		return []uint16{uint16(math.Round(f * 10))}, nil
	case KindClock:
		t, err := time.Parse(ClockLayout, strings.Replace(value, " ", "T", 1))
		if err != nil {
			return nil, fmt.Errorf("%q is not a date and time", value)
		}
		year := uint16(t.Year())
		if len(cur) > 0 && cur[0] > 0 && cur[0] < 100 {
			year = uint16(t.Year() - 2000)
		}
		return []uint16{year, uint16(t.Month()), uint16(t.Day()), uint16(t.Hour()), uint16(t.Minute()),
			uint16(t.Second()), uint16(t.Weekday())}, nil
	}
	return nil, fmt.Errorf("%s cannot be changed", s.Label)
}

func trimFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func unitSuffix(u string) string {
	if u == "" {
		return ""
	}
	return " " + u
}

// ErrReadOnlySetting is a write to a setting this page only shows.
var ErrReadOnlySetting = errors.New("this setting is read-only")

// WriteSetting writes one setting by id with function 16 and reads it back.
// It returns the setting as it reads after the write.
func (d *Device) WriteSetting(ctx context.Context, id, value string) (SettingValue, error) {
	s, ok := SettingByID(id)
	if !ok {
		return SettingValue{}, fmt.Errorf("unknown inverter setting %q", id)
	}
	if s.ReadOnly {
		return SettingValue{}, fmt.Errorf("%s: %w", s.Label, ErrReadOnlySetting)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	cur, err := d.c.ReadHolding(ctx, s.Reg, s.Count)
	if err != nil {
		return SettingValue{}, fmt.Errorf("read %s: %w", s.Label, err)
	}
	vals, err := encode(s, value, cur)
	if err != nil {
		return SettingValue{}, err
	}
	var after []uint16
	if s.noVerify {
		if err := d.c.WriteRegisters(ctx, s.Reg, vals); err != nil {
			return SettingValue{}, fmt.Errorf("write %s: %w", s.Label, err)
		}
		if after, err = d.c.ReadHolding(ctx, s.Reg, s.Count); err != nil {
			return SettingValue{}, fmt.Errorf("read %s back: %w", s.Label, err)
		}
	} else if after, err = d.writeApplied(ctx, s.Reg, vals); err != nil && !errors.Is(err, ErrNotApplied) {
		return SettingValue{}, fmt.Errorf("write %s: %w", s.Label, err)
	}
	regs := map[uint16]uint16{}
	for i, r := range after {
		regs[s.Reg+uint16(i)] = r
	}
	got := decodeSetting(s, regs)
	if err != nil {
		return got, fmt.Errorf("the inverter accepted %s but kept %s: %w", s.Label, got.Value, err)
	}
	return got, nil
}

// WriteTou writes time-of-use period n (1-based) as one function 16 write of
// its start and end registers, keeping the end register's reserved bits.
func (d *Device) WriteTou(ctx context.Context, n int, enabled bool, priority, start, end string) (TouPeriod, error) {
	if n < 1 || n > SlotCount {
		return TouPeriod{}, fmt.Errorf("time-of-use period %d does not exist (1–%d)", n, SlotCount)
	}
	fw := d.Firmware()
	mode, pri, err := periodMode(fw, priority)
	if err != nil {
		return TouPeriod{}, err
	}
	sh, sm, err := parseHHMM(start)
	if err != nil {
		return TouPeriod{}, err
	}
	eh, em, err := parseHHMM(end)
	if err != nil {
		return TouPeriod{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	reg := touStart(n - 1)
	cur, err := d.c.ReadHolding(ctx, reg, 2)
	if err != nil {
		return TouPeriod{}, err
	}
	if len(cur) != 2 {
		return TouPeriod{}, fmt.Errorf("growatt: read %d registers at %d, want 2", len(cur), reg)
	}
	p := [2]uint16{
		uint16(sh)<<touHourShift | uint16(sm) | pri<<touPriShift,
		cur[1]&^touHourMask&^touMinMask | uint16(eh)<<touHourShift | uint16(em),
	}
	if enabled {
		p[0] |= touEnable
	}
	// The page keeps the weekdays set in the Growatt app.
	after, ext, err := d.writePeriod(ctx, n-1, p, &mode, true)
	if err != nil && !errors.Is(err, ErrNotApplied) {
		return TouPeriod{}, fmt.Errorf("write period %d: %w", n, err)
	}
	got := touPeriod(n, after)
	if fw == FirmwareTimePeriod {
		got = withExtended(got, ext)
	}
	if err != nil {
		return got, fmt.Errorf("the inverter accepted time-of-use period %d but kept %s–%s: %w", n, got.Start, got.End, err)
	}
	return got, nil
}

// Register is one register of a raw dump.
type Register struct {
	Reg   uint16 `json:"reg"`
	Value uint16 `json:"value"`
	Name  string `json:"name,omitempty"`
}

// Block is one register range of a raw dump.
type Block struct {
	Space     string     `json:"space"` // "holding" or "input"
	Start     uint16     `json:"start"`
	Count     uint16     `json:"count"`
	Registers []Register `json:"registers"`
	Error     string     `json:"error,omitempty"`
}

// Registers reads every holding and input register range of the MOD TL3-XH
// as it is, with the protocol's name for each register it documents. A range
// the device doesn't answer carries the error; only a lost connection fails
// the dump.
func (d *Device) Registers(ctx context.Context) ([]Block, error) {
	var out []Block
	answered := false
	var lastErr error
	for _, space := range []struct {
		name   string
		input  bool
		blocks [][2]uint16
		names  map[uint16]string
	}{
		{"holding", false, holdingBlocks, holdingNames()},
		{"input", true, inputBlocks, inputNames},
	} {
		for _, b := range space.blocks {
			regs := map[uint16]uint16{}
			blk := Block{Space: space.name, Start: b[0], Count: b[1], Registers: []Register{}}
			if err := d.readSpan(ctx, space.input, b[0], b[1], regs); err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				blk.Error, lastErr = err.Error(), err
			}
			if len(regs) > 0 {
				answered = true
			}
			for r := b[0]; r < b[0]+b[1]; r++ {
				if v, ok := regs[r]; ok {
					blk.Registers = append(blk.Registers, Register{Reg: r, Value: v, Name: space.names[r]})
				}
			}
			out = append(out, blk)
		}
	}
	if !answered && lastErr != nil {
		return nil, fmt.Errorf("read registers: %w", lastErr)
	}
	return out, nil
}

// holdingNames names the holding registers: the catalog's settings, the
// time-of-use periods and the protocol's names for the rest.
func holdingNames() map[uint16]string {
	m := map[uint16]string{}
	for r, n := range holdingDocNames {
		m[r] = n
	}
	for _, s := range Catalog {
		for i := uint16(0); i < s.Count; i++ {
			name := s.Label
			if s.Count > 1 {
				name = fmt.Sprintf("%s [%d]", s.Label, i+1)
			}
			m[s.Reg+i] = name
		}
	}
	for n := 0; n < SlotCount; n++ {
		m[touStart(n)] = fmt.Sprintf("Time-of-use period %d start, priority, enabled", n+1)
		m[touStart(n)+1] = fmt.Sprintf("Time-of-use period %d end", n+1)

		m[regTimePeriodMode+uint16(n)] = fmt.Sprintf("Time period %d mode (bits 7–10) and weekdays (bits 0–6, Monday first), time-period firmware", n+1)
	}
	return m
}
