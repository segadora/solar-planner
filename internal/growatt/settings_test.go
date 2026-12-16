package growatt

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// settingValue finds a setting in the view.
func settingValue(t *testing.T, v *SettingsView, id string) SettingValue {
	t.Helper()
	for _, g := range v.Groups {
		for _, s := range g.Settings {
			if s.ID == id {
				return s
			}
		}
	}
	t.Fatalf("setting %q not in the view", id)
	return SettingValue{}
}

func TestCatalogIsConsistent(t *testing.T) {
	groups := map[string]bool{}
	for _, g := range Groups {
		groups[g.ID] = true
	}
	ids := map[string]bool{}
	owner := map[uint16]string{}
	for _, s := range Catalog {
		if ids[s.ID] {
			t.Errorf("duplicate id %q", s.ID)
		}
		ids[s.ID] = true
		if !groups[s.Group] {
			t.Errorf("%s: unknown group %q", s.ID, s.Group)
		}
		if s.Count == 0 {
			t.Errorf("%s: no registers", s.ID)
		}
		if s.Kind == KindNumber && s.Scale == 0 {
			t.Errorf("%s: number without a scale", s.ID)
		}
		if s.Kind == KindEnum && len(s.Options) == 0 {
			t.Errorf("%s: enum without options", s.ID)
		}
		if !s.ReadOnly && (s.Kind == KindNumber || s.Kind == KindTemp) && s.Min >= s.Max {
			t.Errorf("%s: writable without a range", s.ID)
		}
		inBlock := false
		for _, b := range holdingBlocks {
			if s.Reg >= b[0] && s.Reg+s.Count <= b[0]+b[1] {
				inBlock = true
			}
		}
		if !inBlock {
			t.Errorf("%s: registers %d+%d are outside the holding blocks that are read", s.ID, s.Reg, s.Count)
		}
		for i := uint16(0); i < s.Count; i++ {
			if o, ok := owner[s.Reg+i]; ok {
				t.Errorf("%s and %s share register %d", o, s.ID, s.Reg+i)
			}
			owner[s.Reg+i] = s.ID
		}
	}
	// The time-of-use registers are edited as periods, never as settings.
	for n := 0; n < SlotCount; n++ {
		for _, r := range []uint16{touStart(n), touStart(n) + 1} {
			if o, ok := owner[r]; ok {
				t.Errorf("%s overlaps time-of-use register %d", o, r)
			}
		}
	}
}

func TestReadSettingsDecodes(t *testing.T) {
	b := testBank()
	b.holding[3] = 255                                   // active power: not limited
	b.holding[4] = 0xFFF6                                // reactive power −10 %
	b.holding[17] = 2500                                 // PV start 250.0 V
	b.holding[123] = 0xFF9C                              // export limit −10.0 %
	b.holding[3031] = 1100                               // −10.0 °C
	b.holding[3034] = 450                                // 45.0 °C
	b.holding[3028] = 5800                               // 58.00 V
	b.setPair(false, 6, 100000)                          // 10000.0 VA
	b.holding[88] = 207                                  // protocol 2.07
	b.holding[1] = 0x0105                                // safety bits
	for i, c := range []uint16{0x4142, 0x4331, 0x3233} { // "ABC123"
		b.holding[3001+uint16(i)] = c
	}
	for i, v := range []uint16{2026, 12, 6, 21, 5, 9, 0} {
		b.holding[45+uint16(i)] = v
	}
	d := fakeDevice(t, b)
	v, err := d.ReadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Errors) != 0 {
		t.Fatalf("errors: %v", v.Errors)
	}
	for id, want := range map[string]string{
		"battery_first_charge_rate": "60",
		"battery_first_stop_soc":    "90",
		"ac_charge":                 "1",
		"grid_first_discharge_rate": "80",
		"grid_first_stop_soc":       "20",
		"active_power_rate":         "255",
		"reactive_power_rate":       "-10",
		"pv_start_voltage":          "250.0",
		"export_limit_rate":         "-10.0",
		"bat_temp_discharge_low":    "-10.0",
		"bat_temp_charge_high":      "45.0",
		"vbat_stop_charge":          "58.00",
		"nominal_power":             "10000.0",
		"modbus_version":            "2.07",
		"safety_functions":          "0x0105",
		"serial":                    "ABC123",
		"clock":                     "2026-12-06T21:05:09",
	} {
		if got := settingValue(t, v, id); got.Value != want || got.Error != "" {
			t.Errorf("%s = %q (error %q), want %q", id, got.Value, got.Error, want)
		}
	}
	if !settingValue(t, v, "battery_first_charge_rate").Managed {
		t.Error("the planner's charge rate is not marked managed")
	}
	if len(v.Tou) != SlotCount {
		t.Fatalf("%d periods", len(v.Tou))
	}
	if p := v.Tou[0]; !p.Enabled || p.Priority != "Battery first" || p.Start != "14:30" || p.End != "14:59" {
		t.Fatalf("period 1: %+v", p)
	}
	if p := v.Tou[1]; p.Enabled || p.Priority != "Load first" || p.Start != "00:00" {
		t.Fatalf("unset period 2: %+v", p)
	}
}

// A block the inverter refuses as a whole is read in chunks; the chunks it
// refuses leave their settings unreadable and the rest decoded.
func TestReadSettingsRefusedRegisters(t *testing.T) {
	b := testBank()
	b.holding[3272] = 1
	b.setRefuse(func(fc byte, addr, n uint16) bool {
		return fc == 3 && addr < 3300 && addr+n > 3300 // 3300 is not implemented
	})
	d := fakeDevice(t, b)
	v, err := d.ReadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Errors) != 0 {
		t.Fatalf("a partly answered block is not an error: %v", v.Errors)
	}
	if s := settingValue(t, v, "busbar_protect"); s.Value != "1" || s.Error != "" {
		t.Fatalf("busbar_protect = %+v", s)
	}

	b.setRefuse(func(fc byte, addr, n uint16) bool { return fc == 3 && addr >= 3250 })
	v, err = d.ReadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Errors) != 1 || !strings.Contains(v.Errors[0], "3250") {
		t.Fatalf("errors: %v", v.Errors)
	}
	if s := settingValue(t, v, "busbar_protect"); s.Error == "" {
		t.Fatalf("an unread setting has no error: %+v", s)
	}
	if s := settingValue(t, v, "battery_first_charge_rate"); s.Value != "60" {
		t.Fatalf("the other blocks are still read: %+v", s)
	}
}

func TestWriteSetting(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	ctx := context.Background()
	for _, c := range []struct {
		id, value string
		reg       uint16
		want      []uint16
	}{
		{"battery_first_charge_rate", "45", regBatFirstRate, []uint16{45}},
		{"ac_charge", "false", regAcChargeEnable, []uint16{0}},
		{"active_power_rate", "255", 3, []uint16{255}},
		{"reactive_power_rate", "-12", 4, []uint16{0xFFF4}},
		{"export_limit_rate", "-2.5", 123, []uint16{0xFFE7}},
		{"pv_start_voltage", "250.4", 17, []uint16{2504}},
		{"bat_temp_charge_low", "-5", 3033, []uint16{1050}},
		{"bat_temp_charge_low", "3.5", 3033, []uint16{35}},
		{"export_limit", "3", 122, []uint16{3}},
		{"clock", "2026-12-06T21:05:09", 45, []uint16{2026, 12, 6, 21, 5, 9, 0}},
	} {
		got, err := d.WriteSetting(ctx, c.id, c.value)
		if err != nil {
			t.Fatalf("%s = %s: %v", c.id, c.value, err)
		}
		for i, w := range c.want {
			if r := b.getHolding(c.reg + uint16(i)); r != w {
				t.Fatalf("%s = %s: register %d is %d, want %d", c.id, c.value, c.reg+uint16(i), r, w)
			}
		}
		if got.Error != "" {
			t.Fatalf("%s: read back %+v", c.id, got)
		}
	}
	// A clock that holds a two-digit year keeps it.
	b.mu.Lock()
	b.holding[45] = 26
	b.mu.Unlock()
	if _, err := d.WriteSetting(ctx, "clock", "2027-01-02 03:04:05"); err != nil {
		t.Fatal(err)
	}
	if y := b.getHolding(45); y != 27 {
		t.Fatalf("two-digit year written as %d", y)
	}

	for _, c := range []struct{ id, value, want string }{
		{"battery_first_charge_rate", "0", "must be from 1 to 100 %"},
		{"battery_first_charge_rate", "abc", "not a number"},
		{"active_power_rate", "120", "must be from 0 to 100 %"},
		{"export_limit", "7", "not one of the values"},
		{"ac_charge", "maybe", "not on or off"},
		{"clock", "tomorrow", "not a date and time"},
		{"nope", "1", "unknown inverter setting"},
	} {
		if _, err := d.WriteSetting(ctx, c.id, c.value); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s = %s: error %v, want %q", c.id, c.value, err, c.want)
		}
	}
	if _, err := d.WriteSetting(ctx, "vac_low_1", "200"); !errors.Is(err, ErrReadOnlySetting) {
		t.Fatalf("a grid-code limit was writable: %v", err)
	}
}

// A write the inverter echoes but doesn't apply is reported.
func TestWriteSettingNotApplied(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	d.applyTimeout = 300 * time.Millisecond
	// The read-back finds the register as it was: the inverter dropped the
	// write it acknowledged.
	b.setRefuse(func(fc byte, addr, n uint16) bool {
		if fc == 3 && addr == 3079 && n == 1 {
			b.holding[3079] = 0
		}
		return false
	})
	if _, err := d.WriteSetting(context.Background(), "eps", "on"); err == nil || !strings.Contains(err.Error(), "accepted") {
		t.Fatalf("an unapplied write: %v", err)
	}
}

func TestWriteTou(t *testing.T) {
	b := testBank()
	b.holding[touStart(5)+1] = 0xE000 // reserved bits of the end register
	// Applied after a delay like the real inverter: an immediate read-back
	// would report the period as kept.
	b.applyDelay = 150 * time.Millisecond
	d := fakeDevice(t, b)
	p, err := d.WriteTou(context.Background(), 6, true, "grid first", "07:15", "08:44")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Enabled || p.Priority != "Grid first" || p.Start != "07:15" || p.End != "08:44" {
		t.Fatalf("read back %+v", p)
	}
	start, end := b.getHolding(touStart(5)), b.getHolding(touStart(5)+1)
	if start != touEnable|touGridFirst<<touPriShift|7<<touHourShift|15 {
		t.Fatalf("start register %#x", start)
	}
	if end != 0xE000|8<<touHourShift|44 {
		t.Fatalf("end register %#x (reserved bits must stay)", end)
	}
	if _, err := d.WriteTou(context.Background(), 9, true, "grid first", "07:15", "08:44"); err == nil {
		t.Fatal("period 9 accepted")
	}
	if _, err := d.WriteTou(context.Background(), 1, true, "sideways", "07:15", "08:44"); err == nil {
		t.Fatal("a bad priority accepted")
	}
	if _, err := d.WriteTou(context.Background(), 1, true, "load first", "25:00", "08:44"); err == nil {
		t.Fatal("a bad time accepted")
	}
}

func TestRegisters(t *testing.T) {
	b := testBank()
	b.setRefuse(func(fc byte, addr, n uint16) bool { return fc == 4 && addr >= 3250 })
	d := fakeDevice(t, b)
	blocks, err := d.Registers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 6 {
		t.Fatalf("%d blocks", len(blocks))
	}
	find := func(space string, reg uint16) (Register, bool) {
		for _, bl := range blocks {
			if bl.Space != space {
				continue
			}
			for _, r := range bl.Registers {
				if r.Reg == reg {
					return r, true
				}
			}
		}
		return Register{}, false
	}
	if r, ok := find("input", regSOC); !ok || r.Value != 50 || r.Name == "" {
		t.Fatalf("input SoC register: %+v %v", r, ok)
	}
	if r, ok := find("holding", regBatFirstRate); !ok || r.Value != 60 || r.Name == "" {
		t.Fatalf("holding charge rate register: %+v %v", r, ok)
	}
	if r, ok := find("holding", touStart(0)); !ok || !strings.Contains(r.Name, "period 1") {
		t.Fatalf("time-of-use register: %+v", r)
	}
	last := blocks[5]
	if last.Space != "input" || last.Start != 3250 || last.Error == "" || len(last.Registers) != 0 {
		t.Fatalf("the refused block: %+v", last)
	}
}

// setRefuse sets the bank's refuse hook under its lock (the server reads it).
func (b *bank) setRefuse(f func(fc byte, addr, n uint16) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuse = f
}
