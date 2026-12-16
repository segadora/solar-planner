package planner

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// readySlots are n half hours from start with the given buy prices
// (repeating), no PV and a 1 kW load.
func readySlots(start time.Time, n int, buy ...float64) []Slot {
	out := make([]Slot, n)
	for i := range out {
		t := start.Add(time.Duration(i) * 30 * time.Minute)
		out[i] = Slot{Start: t, End: t.Add(30 * time.Minute), Hours: 0.5, Buy: buy[i%len(buy)], Load: 1}
	}
	return out
}

func TestCarDeadline(t *testing.T) {
	st := Settings{CarReadyBy: "07:00"}
	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	if d, ok := st.CarDeadline(now); !ok || !d.Equal(time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("evening: deadline = %v %v, want tomorrow 07:00", d, ok)
	}
	early := time.Date(2026, 11, 29, 5, 0, 0, 0, time.UTC)
	if d, _ := st.CarDeadline(early); !d.Equal(time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("early morning: deadline = %v, want today 07:00", d)
	}
	if _, ok := (Settings{}).CarDeadline(now); ok {
		t.Fatal("deadline without a ready-by time")
	}
}

// With a ready-by time the car is charged before it, even when the hours
// after it are cheaper.
func TestPlanCarChargesBeforeTheDeadline(t *testing.T) {
	now := time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC)
	// 22:00–07:00 at 2 kr, 07:00 onwards at 0.5 kr.
	slots := readySlots(now, 40, 2)
	for i := range slots {
		if !slots[i].Start.Before(time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)) {
			slots[i].Buy = 0.5
		}
	}
	st := Settings{CarCapacityKWh: 60, CarMaxKW: 11, CarReadyBy: "07:00"}
	need := 20.0
	msgs, left := planCar(st, slots, need, 50, now, false)
	deadline, _ := st.CarDeadline(now)
	var planned float64
	for i, s := range slots {
		if s.CarKW > 0 {
			planned += s.CarKW * s.Hours
			if s.End.After(deadline) {
				t.Fatalf("slot %d (%s) charges after the deadline", i, s.Start.Format("15:04"))
			}
		}
	}
	if left > 0.005 || absDiff(planned, need) > 1e-9 {
		t.Fatalf("planned %.2f, left %.2f; want %.2f before the deadline", planned, left, need)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0], "before Mon 07:00") {
		t.Fatalf("msgs = %q", msgs)
	}

	// Without the ready-by time the cheap morning hours win.
	for i := range slots {
		slots[i].CarKW, slots[i].Hold = 0, false
	}
	st.CarReadyBy = ""
	planCar(st, slots, need, 50, now, false)
	for i, s := range slots {
		if s.CarKW > 0 && s.End.Before(deadline.Add(time.Second)) {
			t.Fatalf("slot %d (%s): no deadline, yet a dear hour was used", i, s.Start.Format("15:04"))
		}
	}
}

// What does not fit before the ready-by time is charged after it, and the
// note says so.
func TestPlanCarSpillsPastTheDeadline(t *testing.T) {
	now := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	slots := readySlots(now, 20, 1)
	st := Settings{CarCapacityKWh: 60, CarMaxKW: 11, CarReadyBy: "07:00"}
	msgs, left := planCar(st, slots, 30, 50, now, false)
	if left > 0.005 {
		t.Fatalf("left %.2f kWh unplanned", left)
	}
	if !slots[0].Hold || absDiff(slots[0].CarKW, 11) > 1e-9 || absDiff(slots[1].CarKW, 11) > 1e-9 {
		t.Fatalf("the two half hours before 07:00 must charge at full power: %+v %+v", slots[0], slots[1])
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0], "charged after it") {
		t.Fatalf("msgs = %q", msgs)
	}
}

// carRun returns the indexes of the slots that charge the car.
func carRun(slots []Slot) []int {
	var out []int
	for i, s := range slots {
		if s.CarKW > 0 {
			out = append(out, i)
		}
	}
	return out
}

// The car charges in one unbroken session: the cheapest consecutive half
// hours, not the cheapest ones wherever they are.
func TestPlanCarChargesInOneSession(t *testing.T) {
	now := time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC)
	slots := readySlots(now, 30, 2)
	slots[2].Buy, slots[10].Buy = 0.1, 0.1 // single cheap half hours
	for i := 20; i < 24; i++ {
		slots[i].Buy = 0.5
	}
	st := Settings{CarCapacityKWh: 60, CarMaxKW: 11}
	if _, left := planCar(st, slots, 22, 50, now, false); left > 0.005 {
		t.Fatalf("left %.2f kWh unplanned", left)
	}
	if got := carRun(slots); !slices.Equal(got, []int{20, 21, 22, 23}) {
		t.Fatalf("car slots = %v, want the cheap block 20–23", got)
	}
}

// A car that is charging when the plan is made keeps charging, though cheaper
// hours come later.
func TestPlanCarDoesNotPauseARunningCharge(t *testing.T) {
	now := time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC)
	slots := readySlots(now, 30, 2)
	for i := 20; i < 24; i++ {
		slots[i].Buy = 0.5
	}
	st := Settings{CarCapacityKWh: 60, CarMaxKW: 11, CarReadyBy: "07:00"}
	planCar(st, slots, 22, 50, now, true)
	if got := carRun(slots); !slices.Equal(got, []int{0, 1, 2, 3}) {
		t.Fatalf("car slots = %v, want it to continue from now", got)
	}
}

func TestCarReadyByForm(t *testing.T) {
	base := url.Values{"round_trip_eff": {"90"}, "wear_cost": {"0.1"}, "sell_fee": {"0"}, "switch_cost": {"0"},
		"load_days": {"14"}, "default_load_kw": {"0.5"}, "soc_drift_pct": {"10"},
		"car_capacity_kwh": {"60"}, "car_max_kw": {"11"}}
	f := url.Values{}
	for k, v := range base {
		f[k] = v
	}
	f.Set("car_ready_by", "7:30")
	st, err := FromForm(f, DefaultSettings())
	if err != nil || st.CarReadyBy != "07:30" {
		t.Fatalf("ready by = %q, err %v", st.CarReadyBy, err)
	}
	f.Set("car_ready_by", "")
	if st, err = FromForm(f, st); err != nil || st.CarReadyBy != "" {
		t.Fatalf("clearing: ready by = %q, err %v", st.CarReadyBy, err)
	}
	f.Set("car_ready_by", "25:00")
	if _, err := FromForm(f, st); err == nil {
		t.Fatal("25:00 accepted")
	}
}

// A slot the car charges in renders as its own class and row.
func TestRenderMarksCarSlots(t *testing.T) {
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW = 60, 11
	svc, _ := carTestService(t, st)
	doc, err := svc.Build(50, true, LoadFirst, CarInput{Plugged: true, SOC: 50, SOCKnown: true, TargetSOC: 80})
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.RenderWith(doc, nil, doc.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	cars := 0
	for _, v := range p.Slots {
		if (v.CarKW > 0) != (v.ModeClass == CarClass) {
			t.Fatalf("slot %s: CarKW %.1f class %q", v.Start.Format("15:04"), v.CarKW, v.ModeClass)
		}
		if v.CarKW > 0 {
			cars++
		}
	}
	found := false
	for _, b := range p.Blocks {
		if b.Class == CarClass && b.Label == CarLabel {
			found = true
		}
	}
	if cars == 0 || !found {
		t.Fatalf("no car slots (%d) or car block (%v)", cars, found)
	}
}

// A car row shows the car: always charging at 100 % (its speed can't be
// controlled; a last half hour it only needs part of is not a slower one), so
// one session is one row, and the car's level rising from the level the plan
// was made with to the target (not the house battery's, flat while it holds).
func TestCarRowsShowTheCarsRateAndLevel(t *testing.T) {
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW = 60, 11
	svc, _ := carTestService(t, st)
	doc, err := svc.Build(50, true, LoadFirst, CarInput{Plugged: true, SOC: 33, SOCKnown: true, TargetSOC: 80})
	if err != nil {
		t.Fatal(err)
	}
	if !doc.CarSOCKnown || doc.CarSOC != 33 {
		t.Fatalf("doc car level = %v (known %v), want 33", doc.CarSOC, doc.CarSOCKnown)
	}
	p, err := svc.RenderWith(doc, nil, doc.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	rows := p.CarBlocks
	if len(rows) != 1 {
		t.Fatalf("car rows = %d, want the one session in one row: %+v", len(rows), rows)
	}
	for _, b := range rows {
		if !b.CarSOCKnown || b.CarSOC1 <= b.CarSOC0 {
			t.Errorf("row %s: car level %.1f → %.1f (known %v), want it rising", b.Start.Format("15:04"), b.CarSOC0, b.CarSOC1, b.CarSOCKnown)
		}
		if b.CarRate != 100 {
			t.Errorf("row %s: car rate %.1f, want 100", b.Start.Format("15:04"), b.CarRate)
		}
	}
	if rows[0].CarSOC0 != 33 {
		t.Errorf("the first car row starts at %.1f, want the car's 33 %%", rows[0].CarSOC0)
	}
	if last := rows[len(rows)-1].CarSOC1; absDiff(last, 80) > 1e-6 {
		t.Errorf("the last car row ends at %.2f, want the 80 %% target", last)
	}

	// A plan stored before the car's level was kept shows the car's power
	// but no level.
	doc.CarSOC, doc.CarSOCKnown = 0, false
	p, err = svc.RenderWith(doc, nil, doc.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range p.CarBlocks {
		if b.CarSOCKnown || b.CarRate <= 0 {
			t.Errorf("old plan row %s: %+v", b.Start.Format("15:04"), b)
		}
	}
}
