package growatt

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"solar-planner/internal/solar"
)

// bank is a Modbus register bank the fake server serves: two independent
// spaces (input, holding), each a map from absolute register address to value.
// Unwritten addresses read as zero, like an unset register.
type bank struct {
	mu      sync.Mutex
	input   map[uint16]uint16
	holding map[uint16]uint16
	writes  []string // log of "fc addr = value" for write assertions
	// refuse, when set, answers a request with exception 2 (illegal data
	// address), like an inverter asked for registers it doesn't implement.
	refuse func(fc byte, addr, n uint16) bool
	// applyDelay, when set, applies a function 16 write that long after it
	// is acknowledged, like the MOD 10KTL3-XH (about 0.4–0.5 s): until then
	// the registers read back their old values.
	applyDelay time.Duration
	// drop, when set, acknowledges function 16 writes without applying them.
	drop bool
	// timePeriod emulates the time-period firmware (measured on a MOD
	// TL3-XH with VPP 2.05): a period's start/end write is acknowledged but
	// held back until the period's extended register (3332 + period) is
	// written, which commits it; the extended register's mode then replaces
	// the period's priority bits, and 0 there is refused with exception 0.
	timePeriod bool
	pending    map[uint16][2]uint16 // held-back period writes by start register
}

// timePeriodBank is testBank on the time-period firmware, with period 1's
// extended register matching its classic one (Battery first, every day).
func timePeriodBank() *bank {
	b := testBank()
	b.timePeriod = true
	b.pending = map[uint16][2]uint16{}
	b.holding[regTimePeriodMode] = touBatFirst<<timePeriodModeShift | everyDay
	return b
}

// timePeriodWrite handles a function 16 write on the time-period firmware:
// the reply, and whether it was handled (anything else is a plain write).
func timePeriodWrite(b *bank, addr uint16, vals []uint16) ([]byte, bool) {
	for n, start := range touStarts {
		switch {
		case addr == start && len(vals) == 2:
			b.pending[start] = [2]uint16{vals[0], vals[1]}
			return nil, true
		case addr == regTimePeriodMode+uint16(n) && len(vals) == 1:
			mode := vals[0] >> timePeriodModeShift & 0xF
			// 0 and Idle (6) are refused, as measured; Idle charge (4)
			// is taken and mirrors as Load first.
			if vals[0] == 0 || mode == 6 {
				return []byte{16 | 0x80, 0}, true
			}
			b.holding[addr] = vals[0]
			if p, ok := b.pending[start]; ok {
				b.holding[start], b.holding[start+1] = p[0], p[1]
				delete(b.pending, start)
			}
			if mode > touGridFirst {
				mode = touLoadFirst
			}
			b.holding[start] = b.holding[start]&^touPriMask | mode<<touPriShift
			return nil, true
		}
	}
	return nil, false
}

func newBank() *bank {
	return &bank{input: map[uint16]uint16{}, holding: map[uint16]uint16{}}
}

func (b *bank) setInput(reg uint16, v uint16) *bank {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.input[reg] = v
	return b
}

// setU32 writes a high+low pair at reg..reg+1 in the given space.
func (b *bank) setPair(input bool, reg uint16, v uint32) *bank {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.input
	if !input {
		m = b.holding
	}
	m[reg], m[reg+1] = uint16(v>>16), uint16(v)
	return b
}

func (b *bank) getHolding(reg uint16) uint16 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.holding[reg]
}

// readRegs reads n registers from a space, zeros for unset ones.
func readRegs(m map[uint16]uint16, addr uint16, n uint16) []uint16 {
	out := make([]uint16, n)
	for i := uint16(0); i < n; i++ {
		out[i] = m[addr+i]
	}
	return out
}

// fakeDevice serves the bank as a Modbus TCP endpoint and returns a device
// connected to it.
func fakeDevice(t *testing.T, b *bank) *Device {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(conn, b)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	return New(ln.Addr().String(), 1)
}

// serve handles one connection of Modbus TCP requests until it closes.
func serve(conn net.Conn, b *bank) {
	defer func() { _ = conn.Close() }()
	head := make([]byte, 7)
	pdu := make([]byte, 260)
	for {
		if _, err := readN(conn, head); err != nil {
			return
		}
		length := int(head[4])<<8 | int(head[5])
		if length < 2 || length > len(pdu) {
			return
		}
		if _, err := readN(conn, pdu[:length-1]); err != nil {
			return
		}
		req := pdu[:length-1]
		b.mu.Lock()
		reply := handle(b, req)
		b.writes = append(b.writes, fmt.Sprintf("fc%d %d", req[0], uint16(req[1])<<8|uint16(req[2])))
		b.mu.Unlock()
		out := []byte{head[0], head[1], 0, 0, byte((len(reply) + 1) >> 8), byte(len(reply) + 1), head[6]}
		if _, err := conn.Write(append(out, reply...)); err != nil {
			return
		}
	}
}

func handle(b *bank, req []byte) []byte {
	fc, addr, n := req[0], uint16(req[1])<<8|uint16(req[2]), uint16(req[3])<<8|uint16(req[4])
	if b.refuse != nil && b.refuse(fc, addr, n) {
		return []byte{fc | 0x80, 2}
	}
	switch fc {
	case 3, 4:
		m := b.holding
		if fc == 4 {
			m = b.input
		}
		regs := readRegs(m, addr, n)
		out := []byte{fc, byte(n * 2)}
		for _, r := range regs {
			out = append(out, byte(r>>8), byte(r))
		}
		return out
	case 6:
		// The device writes with function 16 only; a function 06 write
		// here is echoed and ignored, so a regression to it shows.
		return req[:5]
	case 16:
		count := int(uint16(req[3])<<8 | uint16(req[4]))
		vals := make([]uint16, count)
		for i := range vals {
			off := 6 + i*2
			vals[i] = uint16(req[off])<<8 | uint16(req[off+1])
		}
		apply := func() {
			for i, v := range vals {
				b.holding[addr+uint16(i)] = v
			}
		}
		if b.timePeriod {
			if reply, ok := timePeriodWrite(b, addr, vals); ok {
				if reply != nil {
					return reply
				}
				return req[:5]
			}
		}
		switch {
		case b.drop:
		case b.applyDelay > 0:
			time.AfterFunc(b.applyDelay, func() {
				b.mu.Lock()
				defer b.mu.Unlock()
				apply()
			})
		default:
			apply()
		}
		return req[:5]
	}
	return []byte{fc | 0x80, 1}
}

func readN(conn net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// testBank presets a plausible inverter: 2 kW PV, 1 kW import, 2.5 kW export,
// 2 kW battery charge, 50 % SoC, one TOU period set.
func testBank() *bank {
	b := newBank()
	b.setPair(true, regPpvH, 20000)     // 2000.0 W
	b.setPair(true, regPtouserH, 10000) // import 1000.0 W
	b.setPair(true, regPtogridH, 25000) // export 2500.0 W
	b.setPair(true, regPtoloadH, 30000) // load 3000.0 W
	b.setInput(regVac1, 2305)           // 230.5 V
	b.setPair(true, regPchrH, 20000)    // charge 2000.0 W
	b.setPair(true, regPdischrH, 0)
	b.setInput(regVbat, 7050) // 705.0 V (HV battery, 0.1 V)
	b.setInput(regIbat, 28)   // 2.8 A charging
	b.setInput(regSOC, 50)
	b.setInput(regStatus, 0x0501)   // module 5 (PVBAT online), machine 1 (on-grid)
	b.setInput(regSysState, 0x0101) // charging, normal
	// TOU period 1: enabled, battery first, 14:30–14:59.
	b.holding[touStart(0)] = touEnable | touBatFirst<<touPriShift | 14<<touHourShift | 30
	b.holding[touStart(0)+1] = 14<<touHourShift | 59
	// Control settings.
	b.holding[regGridFirstRate] = 80
	b.holding[regGridFirstStopSOC] = 20
	b.holding[regBatFirstRate] = 60
	b.holding[regBatFirstStopSOC] = 90
	b.holding[regAcChargeEnable] = 1
	return b
}

func TestStatus(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	st, err := d.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.DeviceMode != "Normal" {
		t.Fatalf("device mode: %q", st.DeviceMode)
	}
	if st.PVPowerW != 2000 || st.LoadPowerW != 3000 || st.GridPowerW != -1500 || st.BatteryPowerW != 2000 {
		t.Fatalf("powers: pv %v load %v grid %v battery %v", st.PVPowerW, st.LoadPowerW, st.GridPowerW, st.BatteryPowerW)
	}
	if !st.SOCKnown || st.SOCPercent != 50 {
		t.Fatalf("soc: %v known %v", st.SOCPercent, st.SOCKnown)
	}
	if st.GridVoltage != "230.5 V" {
		t.Fatalf("grid voltage: %q", st.GridVoltage)
	}
	// The measurements under the topics the guard and the rate cap read:
	// without them the guard has nothing to trip on.
	for topic, want := range map[string]string{
		solar.TopicPV: "2000", solar.TopicLoad: "3000", solar.TopicGrid: "-1500",
		solar.TopicBattery: "2000", solar.TopicSOC: "50",
	} {
		if got, ok := st.Values[topic]; !ok || got != want {
			t.Errorf("Values[%s] = %q (present %v), want %q", topic, got, ok, want)
		}
	}
	// The control settings, by the topics the control path reads.
	if st.Values[solar.Inverter+"/battery_first_charge_rate"] != "60" ||
		st.Values[solar.Inverter+"/battery_first_stop_charge"] != "90" ||
		st.Values[solar.Inverter+"/battery_first_grid_charge"] != "Enabled" ||
		st.Values[solar.Inverter+"/grid_first_discharge_rate"] != "80" ||
		st.Values[solar.Inverter+"/grid_first_stop_discharge"] != "20" {
		t.Fatalf("settings values: %v", st.Values)
	}
	// Slot 1 is the preset TOU period; the rest have no times.
	sl, ok := st.Slots[1]
	if !ok || !sl.Enabled || sl.Priority != "Battery first" || sl.Start != "14:30" || sl.End != "14:59" {
		t.Fatalf("slot 1: %+v ok %v", sl, ok)
	}
	if len(st.Slots) != 1 {
		t.Fatalf("unset periods read as slots: %v", st.Slots)
	}
}

func TestMeasureGridVoltages(t *testing.T) {
	// The MOD TL3-XH is three-phase: grid voltages for phases 2 and 3 come
	// with phase 1 in the status block (3026, 3030, 3034, all 0.1 V).
	b := testBank()
	b.setInput(regVac2, 2281) // 228.1 V
	b.setInput(regVac3, 2312) // 231.2 V
	d := fakeDevice(t, b)
	sn, err := d.Measure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sn.Vac1 != 230.5 || sn.Vac2 != 228.1 || sn.Vac3 != 231.2 {
		t.Fatalf("grid voltages: %v %v %v", sn.Vac1, sn.Vac2, sn.Vac3)
	}
}

func TestMeasureMPPTAndFrequency(t *testing.T) {
	// Both trackers' voltage and current and the grid frequency sit in the
	// status block already read (3003/3004, 3007/3008, 3025).
	b := testBank()
	b.setInput(3003, 2618) // 261.8 V
	b.setInput(3004, 23)   // 2.3 A
	b.setInput(3007, 1436) // 143.6 V
	b.setInput(3008, 4)    // 0.4 A
	b.setInput(3025, 4998) // 49.98 Hz
	sn, err := fakeDevice(t, b).Measure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sn.Vpv1 != 261.8 || sn.Ipv1 != 2.3 || sn.Vpv2 != 143.6 || sn.Ipv2 != 0.4 {
		t.Fatalf("trackers: %v V %v A, %v V %v A", sn.Vpv1, sn.Ipv1, sn.Vpv2, sn.Ipv2)
	}
	if sn.Fac != 49.98 {
		t.Fatalf("frequency: %v", sn.Fac)
	}
}

func TestMeasureSigns(t *testing.T) {
	b := testBank()
	// Discharging: charge power 0, discharge 1.5 kW → battery −1500 W.
	b.setPair(true, regPchrH, 0)
	b.setPair(true, regPdischrH, 15000)
	d := fakeDevice(t, b)
	sn, err := d.Measure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sn.BatteryW != -1500 || sn.ChargeW != 0 || sn.DischargeW != 1500 {
		t.Fatalf("battery: %v charge %v discharge %v", sn.BatteryW, sn.ChargeW, sn.DischargeW)
	}
	if sn.PVW != 2000 || sn.GridW != -1500 || sn.LoadW != 3000 {
		t.Fatalf("powers: %+v", sn)
	}
	if sn.Mode != 5 || sn.MachStatus != 1 || sn.SysMode != 1 || sn.SysState != 1 {
		t.Fatalf("status bytes: %+v", sn)
	}
}

// TestMeasureCapture replays register blocks captured on the inverter's RS485
// link and checks Measure against what the monitoring system that polled the
// link showed for the same poll (testdata/capture-*.txt).
func TestMeasureCapture(t *testing.T) {
	files, err := filepath.Glob("testdata/capture-*.txt")
	if err != nil || len(files) == 0 {
		t.Fatalf("no capture files: %v", err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			b, want := loadCapture(t, f)
			sn, err := fakeDevice(t, b).Measure(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]float64{
				"pv": sn.PVW, "load": sn.LoadW, "grid": sn.GridW, "battery": sn.BatteryW,
				"vbat": sn.Vbat, "ibat": sn.Ibat, "soc": sn.SOCPct,
				"vac1": sn.Vac1, "vac2": sn.Vac2, "vac3": sn.Vac3,
			}
			// no monitoring value for these: sane ranges on the real replies
			if sn.Fac < 49.5 || sn.Fac > 50.5 {
				t.Errorf("frequency %v Hz", sn.Fac)
			}
			if sn.Vpv1 <= 0 || sn.Vpv2 <= 0 || sn.Vpv1 > 1100 || sn.Vpv2 > 1100 {
				t.Errorf("tracker voltages %v %v V", sn.Vpv1, sn.Vpv2)
			}
			for k, w := range want {
				g, ok := got[k]
				if !ok {
					t.Fatalf("unknown field %q in %s", k, f)
				}
				// The monitoring system rounds powers to whole watts.
				if math.Abs(g-w) > 1 {
					t.Errorf("%s: got %v, want %v", k, g, w)
				}
			}
		})
	}
}

// loadCapture reads a capture file: RTU reply frames into the input bank
// (CRC checked) and the expected values.
func loadCapture(t *testing.T, path string) (*bank, map[string]float64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b, want := newBank(), map[string]float64{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		switch f[0] {
		case "frame":
			start, err := strconv.Atoi(f[1])
			if err != nil {
				t.Fatal(err)
			}
			raw, err := hex.DecodeString(f[2])
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) < 5 || len(raw) != 5+int(raw[2]) {
				t.Fatalf("frame at %d: bad length", start)
			}
			body, crc := raw[:len(raw)-2], uint16(raw[len(raw)-1])<<8|uint16(raw[len(raw)-2])
			if rtuCRC(body) != crc {
				t.Fatalf("frame at %d: CRC mismatch", start)
			}
			for i := 0; i < int(raw[2])/2; i++ {
				b.setInput(uint16(start+i), uint16(raw[3+2*i])<<8|uint16(raw[4+2*i]))
			}
		case "want":
			v, err := strconv.ParseFloat(f[2], 64)
			if err != nil {
				t.Fatal(err)
			}
			want[f[1]] = v
		}
	}
	return b, want
}

// rtuCRC is the Modbus RTU CRC-16 (poly 0xA001, init 0xFFFF).
func rtuCRC(b []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, x := range b {
		crc ^= uint16(x)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = crc>>1 ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

func TestSetChargeRate(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	ctx := context.Background()
	if err := d.Set(ctx, solar.Inverter+"/battery_first_charge_rate", "45"); err != nil {
		t.Fatal(err)
	}
	if got := b.getHolding(regBatFirstRate); got != 45 {
		t.Fatalf("charge rate register: %d", got)
	}
	// A fractional value rounds; an out-of-range one is refused.
	if err := d.Set(ctx, solar.Inverter+"/battery_first_charge_rate", "45.6"); err != nil {
		t.Fatal(err)
	}
	if got := b.getHolding(regBatFirstRate); got != 46 {
		t.Fatalf("rounded charge rate: %d", got)
	}
	if err := d.Set(ctx, solar.Inverter+"/battery_first_charge_rate", "-5"); err == nil {
		t.Fatal("negative rate accepted")
	}
}

func TestSetGridCharge(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	ctx := context.Background()
	if err := d.Set(ctx, solar.Inverter+"/battery_first_grid_charge", "disabled"); err != nil {
		t.Fatal(err)
	}
	if got := b.getHolding(regAcChargeEnable); got != 0 {
		t.Fatalf("ac charge register: %d", got)
	}
	if err := d.Set(ctx, solar.Inverter+"/battery_first_grid_charge", "Enabled"); err != nil {
		t.Fatal(err)
	}
	if got := b.getHolding(regAcChargeEnable); got != 1 {
		t.Fatalf("ac charge register: %d", got)
	}
	if err := d.Set(ctx, solar.Inverter+"/battery_first_grid_charge", "maybe"); err == nil {
		t.Fatal("bad value accepted")
	}
}

// TestSetSlot runs the write sequence the planner produces for one slot:
// disable, change priority and times, enable — and reads the result back
// through Status the way the verify step does.
func TestSetSlot(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	ctx := context.Background()
	steps := [][2]string{
		{"work_mode_slot_2_enabled", "false"},
		{"work_mode_slot_2_priority", "Grid first"},
		{"work_mode_slot_2_start", "09:00"},
		{"work_mode_slot_2_end", "09:29"},
		{"work_mode_slot_2_enabled", "true"},
	}
	for _, s := range steps {
		if err := d.Set(ctx, solar.Inverter+"/"+s[0], s[1]); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
	}
	st, err := d.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sl := st.Slots[2]
	if !sl.Enabled || sl.Priority != "Grid first" || sl.Start != "09:00" || sl.End != "09:29" {
		t.Fatalf("slot 2 after the writes: %+v", sl)
	}
	// Slot 1's preset period must be untouched.
	if sl := st.Slots[1]; !sl.Enabled || sl.Priority != "Battery first" || sl.Start != "14:30" {
		t.Fatalf("slot 1 clobbered: %+v", sl)
	}
	// The verify read-back: the control path compares the written value with
	// what Status reports for the topic.
	if st.Values[solar.SlotTopic(2, "priority")] != "Grid first" {
		t.Fatalf("priority read-back: %q", st.Values[solar.SlotTopic(2, "priority")])
	}
}

// The MOD 10KTL3-XH applies a write about 0.4–0.5 s after acknowledging it.
// A Set must not return before then: each period write is a read-modify-write
// of both registers, so the next one would read the old values and write
// them back. That is how apply-plan's "slot 1 off, start, end, slot 1 on"
// left the period enabled with its old times while every write reported ok.
func TestSetWaitsUntilApplied(t *testing.T) {
	b := testBank()
	b.applyDelay = 150 * time.Millisecond
	d := fakeDevice(t, b)
	ctx := context.Background()
	for _, s := range [][2]string{
		{"work_mode_slot_1_enabled", "false"},
		{"work_mode_slot_1_start", "00:30"},
		{"work_mode_slot_1_end", "00:59"},
		{"work_mode_slot_1_enabled", "true"},
		{"battery_first_stop_charge", "100"},
	} {
		if err := d.Set(ctx, solar.Inverter+"/"+s[0], s[1]); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
	}
	st, err := d.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sl := st.Slots[1]; !sl.Enabled || sl.Priority != "Battery first" || sl.Start != "00:30" || sl.End != "00:59" {
		t.Fatalf("slot 1 after the writes: %+v", sl)
	}
	if st.BFStopCharge != "100" {
		t.Fatalf("stop charge after the write: %q", st.BFStopCharge)
	}
}

// A write the inverter acknowledges but never applies is an error, not ok.
func TestSetNotApplied(t *testing.T) {
	b := testBank()
	b.drop = true
	d := fakeDevice(t, b)
	d.applyTimeout = 300 * time.Millisecond
	for _, topic := range []string{solar.SlotTopic(1, "start"), solar.Inverter + "/battery_first_charge_rate"} {
		value := "50"
		if strings.Contains(topic, "slot") {
			value = "00:30"
		}
		if err := d.Set(context.Background(), topic, value); !errors.Is(err, ErrNotApplied) {
			t.Fatalf("%s: err = %v, want ErrNotApplied", topic, err)
		}
	}
}

// Every setting is written with function 16, and a period's start and end
// registers go together.
func TestSetWritesFunction16(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	ctx := context.Background()
	for _, s := range [][2]string{
		{"work_mode_slot_1_enabled", "false"},
		{"work_mode_slot_1_priority", "Load first"},
		{"work_mode_slot_1_start", "15:00"},
		{"work_mode_slot_1_end", "15:29"},
		{"battery_first_charge_rate", "50"},
		{"battery_first_stop_charge", "84"},
		{"battery_first_grid_charge", "Enabled"},
		{"grid_first_discharge_rate", "100"},
		{"grid_first_stop_discharge", "10"},
	} {
		b.mu.Lock()
		b.writes = nil
		b.mu.Unlock()
		if err := d.Set(ctx, solar.Inverter+"/"+s[0], s[1]); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
		b.mu.Lock()
		writes := append([]string(nil), b.writes...)
		b.mu.Unlock()
		var got []string
		for _, w := range writes {
			if !strings.HasPrefix(w, "fc3 ") && !strings.HasPrefix(w, "fc4 ") {
				got = append(got, w)
			}
		}
		want := "fc16"
		if strings.HasPrefix(s[0], "work_mode_slot_1_") {
			want = fmt.Sprintf("fc16 %d", touStart(0)) // the start+end pair
		}
		if len(got) != 1 || !strings.HasPrefix(got[0], want) {
			t.Errorf("%s: writes %v, want one %q", s[0], got, want)
		}
	}
	st, err := d.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sl := st.Slots[1]; sl.Enabled || sl.Priority != "Load first" || sl.Start != "15:00" || sl.End != "15:29" {
		t.Fatalf("slot 1 after the writes: %+v", sl)
	}
	if st.BFChargeRate != "50" || st.BFStopCharge != "84" || st.Values[solar.Inverter+"/battery_first_grid_charge"] != "Enabled" {
		t.Fatalf("settings after the writes: %+v", st.Values)
	}
}

// Turning a period off clears only its enable bit: priority, times and the
// end register's reserved bits are written back unchanged.
func TestSetSlotOffKeepsTheRest(t *testing.T) {
	b := testBank()
	b.mu.Lock()
	b.holding[touStart(0)] = 0xAF00   // on, Battery first, 15:00
	b.holding[touStart(0)+1] = 0x0F1D // 15:29
	b.mu.Unlock()
	d := fakeDevice(t, b)
	if err := d.Set(context.Background(), solar.SlotTopic(1, "enabled"), "false"); err != nil {
		t.Fatal(err)
	}
	if s, e := b.getHolding(touStart(0)), b.getHolding(touStart(0)+1); s != 0x2F00 || e != 0x0F1D {
		t.Fatalf("period 1 = 0x%04x 0x%04x, want 0x2f00 0x0f1d", s, e)
	}
}

func TestSetErrors(t *testing.T) {
	b := testBank()
	d := fakeDevice(t, b)
	ctx := context.Background()
	for _, tc := range [][2]string{
		{"work_mode_slot_9_enabled", "true"}, // only 8 periods
		{"work_mode_slot_1_start", "24:00"},
		{"work_mode_slot_1_priority", "Load second"},
		{"total/pv_power", "1"},
		{"inverter_1/unknown_thing", "1"},
	} {
		if err := d.Set(ctx, tc[0], tc[1]); err == nil {
			t.Errorf("%s=%s accepted", tc[0], tc[1])
		}
	}
}

func TestDecodeTou(t *testing.T) {
	enabled, pri, start, end := decodeTou([2]uint16{touEnable | touLoadFirst<<touPriShift, 23<<touHourShift | 59})
	if !enabled || pri != "Load first" || start != "00:00" || end != "23:59" {
		t.Fatalf("midnight-to-end-of-day: %v %q %q %q", enabled, pri, start, end)
	}
	// An all-zero period is unset: no priority, no times.
	if enabled, pri, start, end = decodeTou([2]uint16{}); enabled || pri != "" || start != "" || end != "" {
		t.Fatalf("unset period: %v %q %q %q", enabled, pri, start, end)
	}
}
