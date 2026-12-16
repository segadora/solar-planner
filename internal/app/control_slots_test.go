package app

import (
	"strings"
	"testing"
	"time"

	"solar-planner/internal/growatt"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// apply plays a decision's writes onto a status, like the inverter would.
func apply(st *solar.Status, dec decision) {
	for _, w := range dec.Writes {
		rest, ok := strings.CutPrefix(w.Topic, solar.Inverter+"/work_mode_slot_")
		if !ok {
			st.Values[w.Topic] = w.Value
			continue
		}
		var n int
		var field string
		for i, c := range rest {
			if c == '_' {
				n, field = atoiOr(rest[:i]), rest[i+1:]
				break
			}
		}
		sl := st.Slots[n]
		switch field {
		case "enabled":
			sl.Enabled = w.Value == "true"
		case "priority":
			sl.Priority = w.Value
		case "start":
			sl.Start = w.Value
		case "end":
			sl.End = w.Value
		}
		st.Slots[n] = sl
	}
}

// slotWrites counts the writes to slot n (0: any slot).
func slotWrites(dec decision, n int) int {
	prefix := solar.Inverter + "/work_mode_slot_"
	if n > 0 {
		prefix = solar.SlotTopic(n, "")
	}
	c := 0
	for _, w := range dec.Writes {
		if strings.HasPrefix(w.Topic, prefix) {
			c++
		}
	}
	return c
}

func atoiOr(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

// stretch is the plan's current stretch as schedule hands it to decide.
func stretch(m planner.Mode, start, end string) *slotSchedule {
	return &slotSchedule{Slots: []planner.WorkSlot{{Mode: m, Start: start, End: end}}}
}

// The current stretch goes into slot 1; the user's slots (2–8) are left as
// they are. The inverter-wide settings come before turning slot 1 on. The
// next minute nothing is written.
func TestDecidePutsTheStretchInSlot1(t *testing.T) {
	st := statusAt(50, map[string]string{"battery_first_grid_charge": "Enabled"})
	st.Slots[4] = solar.Slot{N: 4, Enabled: true, Priority: "Grid first", Start: "20:00", End: "20:59"}
	now := time.Date(2026, 12, 7, 14, 10, 0, 0, time.UTC)
	d := DesiredMode{Mode: planner.BatteryFirst, BFRate: 50, BFStop: 90, Source: "plan"}
	sched := stretch(planner.BatteryFirst, "14:00", "15:29")
	dec, err := decide(d, now, planner.DefaultSettings(), st, sched)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Slot != 1 || dec.Start != "14:00" || dec.End != "15:29" {
		t.Fatalf("current slot = %d %s–%s, want slot 1 14:00–15:29", dec.Slot, dec.Start, dec.End)
	}
	rate := writeIndex(dec, "battery_first_charge_rate", "50")
	on1 := writeIndex(dec, "work_mode_slot_1_enabled", "true")
	if rate < 0 || on1 != len(dec.Writes)-1 || rate > on1 {
		t.Fatalf("writes %+v", dec.Writes)
	}
	for n := 2; n <= planner.Slots; n++ {
		if slotWrites(dec, n) > 0 {
			t.Fatalf("the user's slot %d written: %+v", n, dec.Writes)
		}
	}
	apply(st, dec)
	if want := (solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "14:00", End: "15:29"}); st.Slots[1] != want {
		t.Fatalf("slot 1 = %+v, want %+v", st.Slots[1], want)
	}
	if !st.Slots[4].Enabled {
		t.Fatal("the user's slot 4 was turned off")
	}
	dec, err = decide(d, now.Add(time.Minute), planner.DefaultSettings(), st, sched)
	if err != nil || len(dec.Writes) != 0 {
		t.Fatalf("second minute wrote %+v (err %v)", dec.Writes, err)
	}
	if !strings.HasSuffix(dec.String(), ": no change") {
		t.Fatalf("decision = %q", dec.String())
	}

	// The hold half hour inside the same Battery first stretch: only the
	// inverter-wide settings change, grid charging off first.
	dec, err = decide(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "plan"}, now.Add(time.Hour), planner.DefaultSettings(), st, sched)
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "battery_first_grid_charge", "Disabled") != 0 || slotWrites(dec, 0) > 0 {
		t.Fatalf("hold in the slot wrote %+v", dec.Writes)
	}
}

// A replan rebuilds the plan from now, so the stretch's start moves while its
// mode and end stay: slot 1 keeps the start it has and nothing is written.
// A new end or mode is written.
func TestDecideKeepsSlot1StartAcrossReplans(t *testing.T) {
	st := statusAt(37, map[string]string{"battery_first_grid_charge": "Disabled", "battery_first_stop_charge": "36"})
	st.Slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "01:01", End: "08:29"}
	now := time.Date(2026, 12, 7, 1, 20, 0, 0, time.UTC)
	hold := DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "plan"}
	dec, err := decide(hold, now, planner.DefaultSettings(), st, stretch(planner.BatteryFirst, "01:16", "08:29"))
	if err != nil {
		t.Fatal(err)
	}
	if slotWrites(dec, 0) != 0 || dec.Start != "01:01" {
		t.Fatalf("a moved start rewrote slot 1: %+v (window %s–%s)", dec.Writes, dec.Start, dec.End)
	}
	dec, _ = decide(hold, now, planner.DefaultSettings(), st, stretch(planner.BatteryFirst, "01:16", "07:59"))
	if writeIndex(dec, "work_mode_slot_1_start", "01:16") < 0 || writeIndex(dec, "work_mode_slot_1_end", "07:59") < 0 {
		t.Fatalf("a new end: %+v", dec.Writes)
	}
	dec, _ = decide(DesiredMode{Mode: planner.GridFirst, Source: "plan"}, now, planner.DefaultSettings(), st, stretch(planner.GridFirst, "01:16", "08:29"))
	if writeIndex(dec, "work_mode_slot_1_priority", "Grid first") < 0 || writeIndex(dec, "work_mode_slot_1_start", "01:16") < 0 {
		t.Fatalf("a new mode: %+v", dec.Writes)
	}
}

// A Load first half hour the guard or the car asks for turns slot 1 off; once
// the plan runs again it comes back as it was.
func TestDecideLoadFirstTurnsSlot1Off(t *testing.T) {
	st := statusAt(50, nil)
	now := time.Date(2026, 12, 7, 2, 30, 0, 0, time.UTC)
	sched := stretch(planner.BatteryFirst, "02:00", "04:59")
	dec, _ := decide(DesiredMode{Mode: planner.BatteryFirst, BFRate: 50, Source: "plan"}, now, planner.DefaultSettings(), st, sched)
	apply(st, dec)
	dec, err := decide(DesiredMode{Mode: planner.LoadFirst, Source: "car"}, now, planner.DefaultSettings(), st, sched)
	if err != nil {
		t.Fatal(err)
	}
	if i := writeIndex(dec, "work_mode_slot_1_enabled", "false"); i < 0 || !dec.Writes[i].Verify || slotWrites(dec, 0) != 1 {
		t.Fatalf("want only slot 1 off (verified): %+v", dec.Writes)
	}
	if !strings.HasPrefix(dec.String(), "Load first (slot 1 off): ") {
		t.Fatalf("decision = %q", dec.String())
	}
	apply(st, dec)
	dec, _ = decide(DesiredMode{Mode: planner.BatteryFirst, BFRate: 50, Source: "plan"}, now.Add(time.Minute), planner.DefaultSettings(), st, sched)
	if writeIndex(dec, "work_mode_slot_1_enabled", "true") < 0 || writeIndex(dec, "work_mode_slot_1_start", "") >= 0 {
		t.Fatalf("slot 1 not turned back on as it was: %+v", dec.Writes)
	}
}

// When the plan runs Load first now, another mode asked for this half hour
// (the floor's or the car's hold) takes slot 1 for the half hour.
func TestDecideHalfHourWithoutAStretch(t *testing.T) {
	set := planner.DefaultSettings()
	now := time.Date(2026, 12, 7, 10, 5, 0, 0, time.UTC)
	hold := DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "plan+car"}
	st := statusAt(30, map[string]string{"battery_first_grid_charge": "Disabled", "battery_first_stop_charge": "20"})
	st.Slots[1] = solar.Slot{N: 1, Enabled: false, Priority: "Battery first", Start: "02:00", End: "04:59"}
	dec, err := decide(hold, now, set, st, &slotSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Slot != 1 || dec.Start != "10:00" || dec.End != "10:29" {
		t.Fatalf("hold in slot %d %s–%s, want slot 1 10:00–10:29", dec.Slot, dec.Start, dec.End)
	}
}

// Without a layout (automatic control off, no override) a run of half hours
// stays in one slot, and the last one is turned off when it ends.
func TestDecideUnmanagedReusesItsSlot(t *testing.T) {
	set := planner.DefaultSettings()
	st := statusAt(40, map[string]string{"battery_first_grid_charge": "Disabled"})
	st.Slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Grid first", Start: "06:00", End: "06:59"}
	hold := DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "guard"}
	t0 := time.Date(2026, 12, 7, 14, 10, 0, 0, time.UTC)
	dec, _ := decideDesired(hold, t0, set, st)
	if dec.Slot != 2 {
		t.Fatalf("hold in slot %d, want the first spare (2)", dec.Slot)
	}
	apply(st, dec)
	dec, _ = decideDesired(hold, t0.Add(30*time.Minute), set, st)
	if dec.Slot != 2 || dec.Start != "14:30" {
		t.Fatalf("next half hour in slot %d %s, want slot 2 14:30", dec.Slot, dec.Start)
	}
	apply(st, dec)
	dec, _ = decideDesired(DesiredMode{Mode: planner.LoadFirst, Source: "car"}, t0.Add(time.Hour), set, st)
	if writeIndex(dec, "work_mode_slot_2_enabled", "false") < 0 || slotWrites(dec, 1) > 0 {
		t.Fatalf("want slot 2 off and the user's slot 1 left: %+v", dec.Writes)
	}
}

// The stretch comes from the stored plan while automatic control or an
// override is on; the guard keeps every planner slot off; a release lays out
// nothing.
func TestScheduleFromTheStoredPlan(t *testing.T) {
	a := lockTestApp(t)
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	set := planner.DefaultSettings()
	doc := &planner.Doc{Settings: set, Start: now, CreatedAt: now}
	for i, m := range []planner.Mode{planner.BatteryFirst, planner.BatteryFirst, planner.LoadFirst, planner.GridFirst} {
		s := now.Add(time.Duration(i) * 30 * time.Minute)
		doc.Slots = append(doc.Slots, planner.Slot{Start: s, End: s.Add(30 * time.Minute), Hours: 0.5})
		doc.Modes, doc.Rates, doc.Stops = append(doc.Modes, m), append(doc.Rates, 50), append(doc.Stops, 90)
	}
	doc.End = doc.Slots[len(doc.Slots)-1].End
	if err := a.Planner.Store().SavePlanDoc(doc); err != nil {
		t.Fatal(err)
	}
	plan := DesiredMode{Mode: planner.BatteryFirst, Source: "plan"}

	if s, err := a.schedule(set, plan, now); err != nil || s != nil {
		t.Fatalf("automatic control off: %+v, %v; want no layout", s, err)
	}
	set.AutoControl = true
	s, err := a.schedule(set, plan, now)
	if err != nil || s == nil || len(s.Slots) != 1 || s.Slots[0] != (planner.WorkSlot{Mode: planner.BatteryFirst, Start: "01:00", End: "01:59"}) {
		t.Fatalf("stretch = %+v, %v", s, err)
	}
	if s, err := a.schedule(set, plan, now.Add(70*time.Minute)); err != nil || s == nil || len(s.Slots) != 0 {
		t.Fatalf("Load first now: %+v, %v; want no stretch", s, err)
	}
	for _, d := range []DesiredMode{{Mode: planner.LoadFirst, Source: "guard"}, {Mode: planner.LoadFirst, Source: "manual", Release: true}} {
		if s, err := a.schedule(set, d, now); err != nil || s == nil || len(s.Slots) != 0 {
			t.Fatalf("%+v: layout = %+v, %v; want every slot off", d, s, err)
		}
	}
}

// planner.Slots is every period the inverter has; the planner owns the
// first planner.PlanSlots of them.
func TestPlannerSlotsMatchTheInverter(t *testing.T) {
	if planner.Slots != growatt.SlotCount {
		t.Fatalf("planner.Slots = %d, the inverter has %d", planner.Slots, growatt.SlotCount)
	}
	if planner.PlanSlots != 1 {
		t.Fatalf("planner.PlanSlots = %d, want 1", planner.PlanSlots)
	}
}

// The plan's Load first turns slot 1 off and leaves a user's slot that runs
// now alone, with a note that it is on.
func TestDecidePlanLoadFirstLeavesUserSlots(t *testing.T) {
	st := statusAt(50, nil)
	st.Slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "13:00", End: "14:29"}
	st.Slots[3] = solar.Slot{N: 3, Enabled: true, Priority: "Battery first", Start: "14:00", End: "15:59"}
	now := time.Date(2026, 12, 7, 14, 40, 0, 0, time.UTC)
	dec, err := decide(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, now, planner.DefaultSettings(), st, &slotSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if writeIndex(dec, "work_mode_slot_1_enabled", "false") < 0 || slotWrites(dec, 3) > 0 {
		t.Fatalf("want slot 1 off and slot 3 left: %+v", dec.Writes)
	}
	if !strings.Contains(dec.String(), "slot 3 (Battery first 14:00–15:59) is also on now") {
		t.Fatalf("no note for the user's slot: %q", dec.String())
	}
}

// The guard's Load first must win over a user's slot running now: slot 1,
// which the inverter runs first, holds Load first for the half hour, and the
// user's slot is left as it is.
func TestDecideGuardOutranksUserSlots(t *testing.T) {
	st := statusAt(50, map[string]string{"battery_first_grid_charge": "Enabled"})
	st.Slots[3] = solar.Slot{N: 3, Enabled: true, Priority: "Battery first", Start: "14:00", End: "15:59"}
	now := time.Date(2026, 12, 7, 14, 40, 0, 0, time.UTC)
	guard := DesiredMode{Mode: planner.LoadFirst, Source: "guard"}
	dec, err := decide(guard, now, planner.DefaultSettings(), st, &slotSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Slot != 1 || dec.Start != "14:30" || dec.End != "14:59" || slotWrites(dec, 3) > 0 {
		t.Fatalf("slot %d %s–%s, writes %+v", dec.Slot, dec.Start, dec.End, dec.Writes)
	}
	apply(st, dec)
	if want := (solar.Slot{N: 1, Enabled: true, Priority: "Load first", Start: "14:30", End: "14:59"}); st.Slots[1] != want {
		t.Fatalf("slot 1 = %+v, want %+v", st.Slots[1], want)
	}
	// A user's slot already in Load first needs nothing.
	st = statusAt(50, nil)
	st.Slots[3] = solar.Slot{N: 3, Enabled: true, Priority: "Load first", Start: "14:00", End: "15:59"}
	if dec, _ := decide(guard, now, planner.DefaultSettings(), st, &slotSchedule{}); slotWrites(dec, 0) > 0 {
		t.Fatalf("wrote %+v", dec.Writes)
	}
	// Once the guard is released the plan's Load first turns slot 1 off.
	st.Slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Load first", Start: "14:30", End: "14:59"}
	dec, _ = decide(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, now, planner.DefaultSettings(), st, &slotSchedule{})
	if writeIndex(dec, "work_mode_slot_1_enabled", "false") < 0 {
		t.Fatalf("slot 1 left on: %+v", dec.Writes)
	}
}

// Periods never set aren't reported by the inverter: they count as off and
// aren't written.
func TestDecideLeavesUnreportedSlots(t *testing.T) {
	st := statusAt(50, nil)
	for n := 2; n <= planner.Slots; n++ {
		delete(st.Slots, n)
	}
	now := time.Date(2026, 12, 7, 1, 5, 0, 0, time.UTC)
	dec, err := decide(DesiredMode{Mode: planner.GridFirst, Source: "plan"}, now, planner.DefaultSettings(), st, stretch(planner.GridFirst, "01:00", "01:59"))
	if err != nil {
		t.Fatal(err)
	}
	if slotWrites(dec, 0) != slotWrites(dec, 1) || slotWrites(dec, 1) == 0 {
		t.Fatalf("want writes to slot 1 only: %+v", dec.Writes)
	}
}
