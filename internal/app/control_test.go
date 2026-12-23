package app

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

func fakeStatus() *solar.Status {
	return &solar.Status{
		Slots: map[int]solar.Slot{
			1: {N: 1, Enabled: false, Priority: "Load first", Start: "00:00", End: "23:59"},
			2: {N: 2, Enabled: false, Priority: "Load first", Start: "00:00", End: "23:59"},
			3: {N: 3, Enabled: false, Priority: "Load first", Start: "00:00", End: "23:59"},
			4: {N: 4, Enabled: false, Priority: "Load first", Start: "00:00", End: "23:59"},
		},
		Values: map[string]string{},
	}
}

func TestDecideCapsChargeRate(t *testing.T) {
	set := planner.DefaultSettings()
	set.MaxChargeRate = 60
	now := time.Date(2026, 11, 18, 14, 3, 0, 0, time.UTC)
	d := DesiredMode{Mode: planner.BatteryFirst, BFRate: 100, BFStop: 100, Source: "manual"}
	dec, err := decideDesired(d, now, set, fakeStatus())
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, w := range dec.Writes {
		if strings.HasSuffix(w.Topic, "battery_first_charge_rate") {
			got = w.Value
		}
	}
	if got != "60" {
		t.Fatalf("charge rate = %q, want 60; writes %+v", got, dec.Writes)
	}
}

var testNow = time.Date(2026, 11, 18, 14, 3, 0, 0, time.UTC)

// statusAt is fakeStatus with a measured battery level and extra topic values.
func statusAt(soc float64, vals map[string]string) *solar.Status {
	st := fakeStatus()
	st.SOCPercent, st.SOCKnown = soc, true
	for k, v := range vals {
		st.Values[solar.Inverter+"/"+k] = v
	}
	return st
}

func writeIndex(dec decision, suffix, value string) int {
	for i, w := range dec.Writes {
		if strings.HasSuffix(w.Topic, suffix) && (value == "" || w.Value == value) {
			return i
		}
	}
	return -1
}

// A hold switches grid charging off first, then sets a stop at or below the
// battery level, and only then enables the slot. It never writes 0 any more
// and never a stop above the measured level, even with grid charge Enabled.
func TestDecideHoldDisablesGridCharge(t *testing.T) {
	set := planner.DefaultSettings()
	st := statusAt(40.6, map[string]string{
		"battery_first_grid_charge": "Enabled", "battery_first_stop_charge": "90"})
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow, set, st)
	if err != nil {
		t.Fatal(err)
	}
	gc := writeIndex(dec, "battery_first_grid_charge", "Disabled")
	stop := writeIndex(dec, "battery_first_stop_charge", "39")
	en := writeIndex(dec, "work_mode_slot_1_enabled", "true")
	if gc < 0 || stop < 0 || en < 0 || gc >= stop || stop >= en {
		t.Fatalf("want grid charge Disabled, stop 39 (one below 40.6), then slot on; writes %+v", dec.Writes)
	}
	if writeIndex(dec, "battery_first_charge_rate", "") >= 0 {
		t.Fatalf("a hold must not write the charge rate: %+v", dec.Writes)
	}
	if !dec.Writes[gc].Verify {
		t.Fatalf("the grid charge write must be verified: %+v", dec.Writes)
	}
	if !strings.Contains(dec.String(), "battery first grid charge Enabled → Disabled") {
		t.Fatalf("decision text = %q", dec.String())
	}
}

// An already low enough stop is left alone; a grid charge already Disabled
// (any case) isn't written again; a topic the inverter doesn't report is never
// written, and the decision says the hold relies on the stop charge.
func TestDecideHoldLeavesSatisfiedSettings(t *testing.T) {
	set := planner.DefaultSettings()
	st := statusAt(40, map[string]string{
		"battery_first_grid_charge": "disabled", "battery_first_stop_charge": "30"})
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow, set, st)
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_grid_charge", "") >= 0 || writeIndex(dec, "battery_first_stop_charge", "") >= 0 {
		t.Fatalf("settings already safe, got %+v", dec.Writes)
	}
	dec, err = decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow, set, statusAt(40, nil))
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_grid_charge", "") >= 0 || writeIndex(dec, "battery_first_stop_charge", "39") < 0 ||
		!strings.Contains(dec.String(), "grid charge setting not reported; hold relies on stop charge") {
		t.Fatalf("unreported grid charge must not be written: %+v", dec)
	}
}

// At the floor, one below the level is under the inverter's minimum stop
// charge (it rejected 10 and 9 every night, and the rejection aborted the slot
// write). The hold writes the minimum instead, still switches grid charging
// off first and enables the slot; once the stop is at the minimum it is left.
func TestDecideHoldAtInverterMinimum(t *testing.T) {
	set := planner.DefaultSettings()
	for _, soc := range []float64{11, 10} {
		st := statusAt(soc, map[string]string{
			"battery_first_grid_charge": "Enabled", "battery_first_stop_charge": "49"})
		dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "plan+floor"}, testNow, set, st)
		if err != nil {
			t.Fatal(err)
		}
		gc := writeIndex(dec, "battery_first_grid_charge", "Disabled")
		stop := writeIndex(dec, "battery_first_stop_charge", "15")
		en := writeIndex(dec, "work_mode_slot_1_enabled", "true")
		if gc < 0 || stop < 0 || en < 0 || gc >= stop || stop >= en {
			t.Fatalf("soc %v: want grid charge Disabled, stop 15, then slot on; writes %+v", soc, dec.Writes)
		}
		if !strings.Contains(dec.String(), "stop charge at the inverter minimum 15 %") {
			t.Fatalf("soc %v: decision text = %q", soc, dec.String())
		}
	}
	st := statusAt(10, map[string]string{
		"battery_first_grid_charge": "Disabled", "battery_first_stop_charge": "15"})
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "plan+floor"}, testNow, set, st)
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "") >= 0 || writeIndex(dec, "battery_first_grid_charge", "") >= 0 {
		t.Fatalf("stop already at the minimum must be left: %+v", dec.Writes)
	}
}

// No decision ever writes a stop charge below the inverter's minimum: not a
// hold, not Battery first asking for a low stop, not the Load first cap.
func TestDecideNeverWritesStopBelowMinimum(t *testing.T) {
	set := planner.DefaultSettings()
	modes := []DesiredMode{
		{Mode: planner.BatteryFirst, Hold: true, Source: "manual"},
		{Mode: planner.BatteryFirst, BFRate: 50, BFStop: 12, Source: "manual"},
		{Mode: planner.LoadFirst, Source: "plan"},
	}
	for soc := 0.0; soc <= 20; soc++ {
		for _, d := range modes {
			st := statusAt(soc, map[string]string{
				"battery_first_grid_charge": "Enabled", "battery_first_stop_charge": "100"})
			dec, err := decideDesired(d, testNow, set, st)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range dec.Writes {
				if !strings.HasSuffix(w.Topic, "battery_first_stop_charge") {
					continue
				}
				if f, err := strconv.ParseFloat(w.Value, 64); err != nil || f < minStopCharge {
					t.Fatalf("soc %v %+v: stop charge %q below the minimum", soc, d, w.Value)
				}
			}
		}
	}
}

// Without a battery level a hold still switches grid charging off (when the
// inverter reports it), leaves the stop charge alone and enables the slot.
func TestDecideHoldWithoutLevelDisablesGridCharge(t *testing.T) {
	st := fakeStatus() // SOC unknown
	st.Values[gridChargeTopic] = "Enabled"
	st.Values[solar.Inverter+"/battery_first_stop_charge"] = "90"
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "guard"}, testNow, planner.DefaultSettings(), st)
	if err != nil {
		t.Fatal(err)
	}
	gc, en := writeIndex(dec, "battery_first_grid_charge", "Disabled"), writeIndex(dec, "work_mode_slot_1_enabled", "true")
	if gc < 0 || en < gc || !dec.Writes[gc].Verify || !dec.Hold || dec.Mode != planner.BatteryFirst {
		t.Fatalf("want grid charge Disabled (verified), then slot on: %+v", dec)
	}
	if writeIndex(dec, "battery_first_stop_charge", "") >= 0 {
		t.Fatalf("the stop charge must be left as is: %+v", dec.Writes)
	}
	if !strings.Contains(dec.String(), "battery level unknown: grid charging off, stop charge left as is") {
		t.Fatalf("decision text = %q", dec.String())
	}
}

// A daily full charge slot writes stop charge 100 % even when MaxStopCharge is
// lower; any other charging slot stays capped, also with the feature on.
func TestDecideFullChargeWritesHundred(t *testing.T) {
	set := planner.DefaultSettings()
	set.FullCharge, set.MaxStopCharge = true, 80
	st := statusAt(40, map[string]string{
		"battery_first_grid_charge": "Enabled", "battery_first_stop_charge": "80"})
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Source: "plan", BFRate: 20, BFStop: 100, FullCharge: true}, testNow, set, st)
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "100") < 0 {
		t.Fatalf("full charge: want stop 100, got %+v", dec.Writes)
	}
	set2 := planner.DefaultSettings()
	set2.FullCharge, set2.MaxStopCharge = true, 80
	dec, err = decideDesired(DesiredMode{Mode: planner.BatteryFirst, Source: "plan", BFRate: 20, BFStop: 100}, testNow, set2,
		statusAt(40, map[string]string{
			"battery_first_grid_charge": "Enabled", "battery_first_stop_charge": "90"}))
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "80") < 0 {
		t.Fatalf("no full charge slot: want the 80 cap, got %+v", dec.Writes)
	}
}

// While no slot is charging, a stop charge above MaxStopCharge — the daily
// full charge's 100 % — is brought back down, so solar can't fill the
// battery; a stop at or below the cap is left alone. A plan that itself
// fills the battery past the cap this half hour (a planned solar full
// charge) gets the stop raised instead.
func TestDecideLoadFirstCapsLeakedStop(t *testing.T) {
	set := planner.DefaultSettings()
	set.FullCharge, set.MaxStopCharge = true, 80
	st := statusAt(40, map[string]string{"battery_first_stop_charge": "100"})
	dec, err := decideDesired(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, testNow, set, st)
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "80") < 0 {
		t.Fatalf("want the leaked 100 capped to 80, got %+v", dec.Writes)
	}
	dec, err = decideDesired(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, testNow, set,
		statusAt(40, map[string]string{"battery_first_stop_charge": "80"}))
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "") >= 0 {
		t.Fatalf("stop at the cap must be left alone: %+v", dec.Writes)
	}
	dec, err = decideDesired(DesiredMode{Mode: planner.LoadFirst, Source: "plan", SlotEndSOC: 100}, testNow, set,
		statusAt(40, map[string]string{"battery_first_stop_charge": "80"}))
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "100") < 0 {
		t.Fatalf("a planned solar fill wants stop 100, got %+v", dec.Writes)
	}
}

// Neither a level nor the grid charge setting: a hold can't be verified, so it
// is Load first (slot off), which never charges from the grid.
func TestDecideHoldWithoutLevelOrGridChargeIsLoadFirst(t *testing.T) {
	st := fakeStatus()
	st.Slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "14:00", End: "14:29"}
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow, planner.DefaultSettings(), st)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Mode != planner.LoadFirst || dec.Hold || len(dec.Writes) != 1 || dec.Writes[0].Topic != solar.SlotTopic(1, "enabled") || dec.Writes[0].Value != "false" {
		t.Fatalf("want only slot 1 off: %+v", dec)
	}
	if !strings.Contains(dec.String(), "cannot verify a hold without battery level or grid-charge setting: Load first") {
		t.Fatalf("decision text = %q", dec.String())
	}
}

// NaN or Inf is no battery level.
func TestDecideHoldNonFiniteLevelIsUnknown(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1)} {
		st := statusAt(v, map[string]string{"battery_first_grid_charge": "Enabled", "battery_first_stop_charge": "90"})
		dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow, planner.DefaultSettings(), st)
		if err != nil {
			t.Fatal(err)
		}
		if writeIndex(dec, "battery_first_stop_charge", "") >= 0 {
			t.Fatalf("level %v: no stop charge may be written: %+v", v, dec.Writes)
		}
		for _, w := range dec.Writes {
			if strings.Contains(strings.ToLower(w.Value), "nan") || strings.Contains(strings.ToLower(w.Value), "inf") {
				t.Fatalf("level %v: wrote %+v", v, w)
			}
		}
		if writeIndex(dec, "battery_first_grid_charge", "Disabled") < 0 {
			t.Fatalf("level %v: grid charge must still be switched off: %+v", v, dec.Writes)
		}
	}
}

func TestDecideChargeEnablesGridCharge(t *testing.T) {
	st := statusAt(40, map[string]string{"battery_first_grid_charge": "Disabled"})
	d := DesiredMode{Mode: planner.BatteryFirst, BFRate: 60, BFStop: 90, Source: "plan"}
	dec, err := decideDesired(d, testNow, planner.DefaultSettings(), st)
	if err != nil {
		t.Fatal(err)
	}
	gc, en := writeIndex(dec, "battery_first_grid_charge", "Enabled"), writeIndex(dec, "work_mode_slot_1_enabled", "true")
	if gc < 0 || gc > en {
		t.Fatalf("want grid charge Enabled before the slot is on: %+v", dec.Writes)
	}
}

// Load first and Grid first leave grid charging alone; Grid first never
// discharges below the floor.
func TestDecideOtherModesKeepGridCharge(t *testing.T) {
	set := planner.DefaultSettings()
	set.MinSOC = 15
	st := statusAt(50, map[string]string{"battery_first_grid_charge": "Enabled"})
	for _, m := range []planner.Mode{planner.LoadFirst, planner.GridFirst} {
		dec, err := decideDesired(DesiredMode{Mode: m, Source: "plan"}, testNow, set, st)
		if err != nil {
			t.Fatal(err)
		}
		if writeIndex(dec, "battery_first_grid_charge", "") >= 0 {
			t.Fatalf("%v touched grid charge: %+v", m, dec.Writes)
		}
		if m == planner.GridFirst && writeIndex(dec, "grid_first_stop_discharge", "15") < 0 {
			t.Fatalf("grid first stop not clamped to the floor: %+v", dec.Writes)
		}
	}
}

// A plan half hour that is Battery first but not charging is a hold: writing
// the plan's stop (90) made it charge from the grid whenever the battery was
// below that.
func TestPlanHoldSlotIsHold(t *testing.T) {
	set := planner.DefaultSettings()
	p := &planner.Plan{BFRate: 60, BFStop: 90,
		Slots: []planner.SlotView{{Mode: planner.BatteryFirst, Charging: false}}}
	d := desiredFromPlan(p, set)
	if !d.Hold {
		t.Fatalf("plan hold slot = %+v", d)
	}
	dec, err := decideDesired(d, testNow, set, statusAt(40, map[string]string{"battery_first_grid_charge": "Enabled"}))
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "39") < 0 || writeIndex(dec, "battery_first_stop_charge", "90") >= 0 {
		t.Fatalf("hold wrote the plan's stop: %+v", dec.Writes)
	}
	p.Slots[0].Charging = true
	if desiredFromPlan(p, set).Hold {
		t.Fatal("a charging slot is not a hold")
	}
}

// The guard's "hold" used to send stop 0, which decideDesired turned into the
// maximum stop charge: it charged from the grid during an overcurrent trip.
func TestGuardHoldNeverCharges(t *testing.T) {
	set := planner.DefaultSettings()
	set.GuardAction = "hold"
	// Same construction as applyGuardAction.
	d := DesiredMode{Source: "guard", Mode: planner.BatteryFirst, Hold: true}
	dec, err := decideDesired(d, testNow, set, statusAt(30, map[string]string{"battery_first_grid_charge": "Enabled"}))
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_stop_charge", "90") >= 0 || writeIndex(dec, "battery_first_stop_charge", "29") < 0 ||
		writeIndex(dec, "battery_first_grid_charge", "Disabled") < 0 {
		t.Fatalf("guard hold charges: %+v", dec.Writes)
	}
}

// Battery first with a stop at or below the measured level can't charge,
// so it is a hold whoever asked (here an AI block).
func TestAIBatteryFirstBelowLevelIsHold(t *testing.T) {
	set := planner.DefaultSettings()
	now := testNow
	ov := &planner.Override{Kind: "ai", Blocks: []planner.OverrideBlock{{
		Start: now.Add(-time.Minute), End: now.Add(time.Hour), Mode: "battery_first", ChargeRate: 50, StopCharge: 35}}}
	d, ok := desiredFromOverride(ov, set, now)
	if !ok {
		t.Fatal("no desired mode")
	}
	st := statusAt(40, map[string]string{"battery_first_grid_charge": "Enabled"})
	dec, err := decideDesired(d, now, set, st)
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Hold || writeIndex(dec, "battery_first_grid_charge", "Disabled") < 0 {
		t.Fatalf("stop 35 at SOC 40 must hold: %+v", dec)
	}
	// Above the level it charges. A setting the inverter doesn't report is not
	// written at all (it may not exist), but the slot is still a charge.
	dec, err = decideDesired(d, now, set, statusAt(20, nil))
	if err != nil || dec.Hold || writeIndex(dec, "battery_first_grid_charge", "") >= 0 ||
		writeIndex(dec, "battery_first_stop_charge", "35") < 0 || writeIndex(dec, "work_mode_slot_1_enabled", "true") < 0 {
		t.Fatalf("stop 35 at SOC 20 must charge: %+v err=%v", dec, err)
	}
	// A grid charge setting that is reported and off is switched on again.
	dec, err = decideDesired(d, now, set, statusAt(20, map[string]string{"battery_first_grid_charge": "Disabled"}))
	if err != nil || dec.Hold || writeIndex(dec, "battery_first_grid_charge", "Enabled") < 0 {
		t.Fatalf("stop 35 at SOC 20 must charge with grid charging on: %+v err=%v", dec, err)
	}
}

// A charge that reached the plan's level early stays off while the level reads
// a percent lower, minute by minute as on the night it switched 11 times.
func TestReachedStopDoesNotFlap(t *testing.T) {
	set := planner.DefaultSettings()
	plan := DesiredMode{Mode: planner.BatteryFirst, Source: "plan", BFRate: 50, BFStop: 29}
	hold := func(d DesiredMode, soc float64, grid string) bool {
		t.Helper()
		dec, err := decideDesired(d, testNow, set, statusAt(soc, map[string]string{"battery_first_grid_charge": grid}))
		if err != nil {
			t.Fatal(err)
		}
		return dec.Hold
	}
	grid, switched := "Enabled", 0
	for _, soc := range []float64{27, 28, 29, 28, 29, 28, 28, 29, 28} {
		next := "Enabled"
		if hold(plan, soc, grid) {
			next = "Disabled"
		}
		if next != grid {
			switched++
		}
		grid = next
	}
	if switched != 1 || grid != "Disabled" {
		t.Fatalf("grid charging switched %d times and ended %s, want once, off", switched, grid)
	}
	if hold(plan, 27, "Disabled") {
		t.Fatal("two percent below the level must charge again")
	}
	manual := plan
	manual.Source = "manual"
	if hold(manual, 28, "Disabled") {
		t.Fatal("a manual charge must start one percent below its level")
	}
}

// fakeInv stands in for the inverter connection: it records every write
// attempted, in order. fail makes a topic's write fail; ignore makes it accept
// the write while Status keeps reporting the old value (a setting the inverter
// silently drops).
type fakeInv struct {
	attempted []string
	fail      map[string]bool
	ignore    map[string]bool
	vals      map[string]string
}

func (f *fakeInv) Set(topic, value string) error {
	f.attempted = append(f.attempted, topic+"="+value)
	if f.fail[topic] {
		return errors.New("write rejected")
	}
	if !f.ignore[topic] {
		f.vals[topic] = value
	}
	return nil
}

func (f *fakeInv) Status() (*solar.Status, error) {
	st := fakeStatus()
	for k, v := range f.vals {
		st.Values[k] = v
	}
	return st, nil
}

// index of the first attempted write whose topic ends in suffix, -1 if none.
func (f *fakeInv) index(suffix string) int {
	for i, s := range f.attempted {
		if strings.HasPrefix(s, solar.Inverter) && strings.Contains(s, suffix+"=") {
			return i
		}
	}
	return -1
}

func testApp(inv inverterAPI) *App {
	return &App{inv: inv, sleep: func(time.Duration) {}}
}

// Load first turns an enabled slot off with a verified write: an inverter that
// accepts the write and keeps the slot on (the MOD 10KTL3-XH did with a
// function 06 write) is an error, not "ok" every minute while the old mode
// runs on.
func TestLoadFirstVerifiesSlotOff(t *testing.T) {
	st := statusAt(85, nil)
	st.Slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "14:00", End: "14:29"}
	topic := solar.SlotTopic(1, "enabled")
	st.Values[topic] = "true"
	dec, err := decideDesired(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, testNow, planner.DefaultSettings(), st)
	if err != nil {
		t.Fatal(err)
	}
	i := writeIndex(dec, "work_mode_slot_1_enabled", "false")
	if i < 0 || !dec.Writes[i].Verify {
		t.Fatalf("slot off must be a verified write: %+v", dec.Writes)
	}
	ignored := &fakeInv{ignore: map[string]bool{topic: true}, vals: map[string]string{topic: "true"}}
	if _, err := testApp(ignored).writeDecision(dec); err == nil {
		t.Fatal("a slot that stays on was reported as turned off")
	}
	applied := &fakeInv{vals: map[string]string{topic: "true"}}
	if _, err := testApp(applied).writeDecision(dec); err != nil {
		t.Fatalf("applied slot off: %v", err)
	}
}

// A grid-charge write that fails, or that the inverter accepts without reading
// back as Disabled, stops the sequence before the slot is enabled. Asserted on
// what was attempted, so it fails if the slot write ever moves before it.
func TestHoldNeverEnablesSlotBeforeGridChargeIsOff(t *testing.T) {
	st := statusAt(40, map[string]string{"battery_first_grid_charge": "Enabled"})
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"},
		testNow, planner.DefaultSettings(), st)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		inv  *fakeInv
	}{
		{"write fails", &fakeInv{fail: map[string]bool{gridChargeTopic: true}, vals: map[string]string{}}},
		{"write is ignored", &fakeInv{ignore: map[string]bool{gridChargeTopic: true}, vals: map[string]string{gridChargeTopic: "Enabled"}}},
	} {
		if _, err := testApp(tc.inv).writeDecision(dec); err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
		if tc.inv.index("work_mode_slot_1_enabled") >= 0 {
			t.Fatalf("%s: the slot was enabled: %v", tc.name, tc.inv.attempted)
		}
		if len(tc.inv.attempted) != 1 || tc.inv.attempted[0] != gridChargeTopic+"=Disabled" {
			t.Fatalf("%s: attempted %v; want only the grid charge write", tc.name, tc.inv.attempted)
		}
	}
}

// The hold's write order on a real sequence: grid charge off, then the stop,
// and the slot enabled last.
func TestHoldWriteOrder(t *testing.T) {
	st := statusAt(40.6, map[string]string{"battery_first_grid_charge": "Enabled"})
	dec, err := decideDesired(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"},
		testNow, planner.DefaultSettings(), st)
	if err != nil {
		t.Fatal(err)
	}
	inv := &fakeInv{vals: map[string]string{gridChargeTopic: "Enabled"}}
	if _, err := testApp(inv).writeDecision(dec); err != nil {
		t.Fatal(err)
	}
	gc, stop, on := inv.index("battery_first_grid_charge"), inv.index("battery_first_stop_charge"), inv.index("work_mode_slot_1_enabled")
	if gc != 0 || stop < 0 || on != len(inv.attempted)-1 || !strings.HasSuffix(inv.attempted[on], "=true") || gc >= stop || stop >= on {
		t.Fatalf("want grid charge, stop, … then slot on; attempted %v", inv.attempted)
	}
}

// The guard's hold degrades without a battery level: grid charging is still
// switched off and the action counts as applied (so the 10 s retry loop stops
// instead of hammering the inverter), and no stop charge is written.
func TestGuardHoldWithoutLevelStillApplies(t *testing.T) {
	stopTopic := solar.Inverter + "/battery_first_stop_charge"
	inv := &fakeInv{vals: map[string]string{gridChargeTopic: "Enabled", stopTopic: "90"}}
	a := lockTestApp(t)
	a.inv, a.sleep = inv, func(time.Duration) {}
	set := planner.DefaultSettings()
	set.GuardAction = "hold"
	a.applyGuardAction(set, testNow, 0, "test")
	if !a.GuardApplied {
		t.Fatal("the guard action must count as applied without a battery level")
	}
	if inv.index("battery_first_grid_charge") != 0 || strings.HasSuffix(inv.attempted[0], "=Enabled") {
		t.Fatalf("grid charging must be switched off first: %v", inv.attempted)
	}
	if inv.index("battery_first_stop_charge") >= 0 {
		t.Fatalf("no stop charge may be written without a level: %v", inv.attempted)
	}
	if inv.vals[stopTopic] != "90" {
		t.Fatalf("the stop charge changed to %q", inv.vals[stopTopic])
	}
	if inv.index("work_mode_slot_1_enabled") < 0 {
		t.Fatalf("the hold slot must be enabled: %v", inv.attempted)
	}
}

func TestSettingsFloor(t *testing.T) {
	set := planner.DefaultSettings()
	set.MinSOC = 10
	if f := set.Floor(); f != 10 {
		t.Fatalf("floor = %v, want min SOC 10", f)
	}
}

func TestFloorAdjust(t *testing.T) {
	set := planner.DefaultSettings()
	set.MinSOC = 15
	lf := DesiredMode{Mode: planner.LoadFirst, Source: "plan"}
	short := &planner.SlotView{Slot: planner.Slot{PV: 0.2, Load: 1.0}}
	sunny := &planner.SlotView{Slot: planner.Slot{PV: 3, Load: 1.0}}

	d := floorAdjust(lf, set, statusAt(11, nil), short)
	if d.Mode != planner.BatteryFirst || !d.Hold || d.Source != "plan+floor" || !strings.Contains(d.Note, "battery at 11 %, floor 15 %: holding") {
		t.Fatalf("at the floor with a PV shortfall: %+v", d)
	}
	if d := floorAdjust(lf, set, statusAt(11, nil), sunny); d != lf {
		t.Fatalf("PV covers the load, nothing to hold: %+v", d)
	}
	if d := floorAdjust(DesiredMode{Mode: planner.LoadFirst, Source: "guard"}, set, statusAt(11, nil), short); d.Mode != planner.LoadFirst || d.Hold {
		t.Fatalf("the guard's Load first is exempt: %+v", d)
	}
	// One percent of margin: the level is an integer and control runs once a
	// minute, so the hold starts at floor + 1 to stop the battery at the floor.
	if d := floorAdjust(lf, set, statusAt(16, nil), short); !d.Hold {
		t.Fatalf("at floor + margin: %+v", d)
	}
	if d := floorAdjust(lf, set, statusAt(16.5, nil), short); d != lf {
		t.Fatalf("above floor + margin: %+v", d)
	}
	if d := floorAdjust(lf, set, statusAt(17, nil), short); d != lf {
		t.Fatalf("above the floor: %+v", d)
	}
	if d := floorAdjust(lf, set, statusAt(math.NaN(), nil), short); d != lf {
		t.Fatalf("NaN level: %+v", d)
	}
	if d := floorAdjust(lf, set, fakeStatus(), short); d != lf {
		t.Fatalf("unknown level: %+v", d)
	}
	// Without a plan slot the measured PV and load decide.
	st := statusAt(11, nil)
	st.PVPowerW, st.LoadPowerW = 100, 900
	if d := floorAdjust(lf, set, st, nil); !d.Hold {
		t.Fatalf("measured shortfall: %+v", d)
	}
	st.PVPowerW = 2000
	if d := floorAdjust(lf, set, st, nil); d.Hold {
		t.Fatalf("measured surplus: %+v", d)
	}
}

func TestDesiredFromManualHold(t *testing.T) {
	set := planner.DefaultSettings()
	ov := &planner.Override{Kind: "manual", Mode: "hold"}
	d, ok := desiredFromOverride(ov, set, time.Now())
	if !ok || d.Mode != planner.BatteryFirst || !d.Hold {
		t.Fatalf("hold desired = %+v, ok=%v", d, ok)
	}
}

func TestDisplayMode(t *testing.T) {
	now := time.Date(2026, 12, 7, 14, 10, 0, 0, time.UTC)
	st := &solar.Status{DeviceMode: "Normal", Slots: map[int]solar.Slot{
		1: {N: 1, Enabled: true, Priority: "Battery first", Start: "14:00", End: "14:29"},
		2: {N: 2, Enabled: true, Priority: "Grid first", Start: "17:00", End: "17:59"},
	}}
	if got := DisplayMode(st, now); got != "Battery first" {
		t.Fatalf("in a Battery first slot: %q", got)
	}
	if got := DisplayMode(st, now.Add(time.Hour)); got != "Load first" {
		t.Fatalf("outside every slot: %q", got)
	}
	st.DeviceMode = "Fault"
	if got := DisplayMode(st, now); got != "Fault" {
		t.Fatalf("a fault must show: %q", got)
	}
	if got := DisplayMode(nil, now); got != "" {
		t.Fatalf("no status: %q", got)
	}
}
