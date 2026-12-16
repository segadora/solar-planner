package planner

import (
	"strings"
	"testing"
	"time"
)

// two is two plugged-in cars on their own chargers, each needing 22 kWh from
// the grid (60 kWh, 47 → 80 %): two hours at 11 kW.
func two(readyA, readyB string) []CarInput {
	car := func(id int, name, ready string) CarInput {
		return CarInput{ID: id, Name: name, CapacityKWh: 60, MaxKW: 11, ReadyBy: ready,
			Plugged: true, SOC: 47, SOCKnown: true, TargetSOC: 80}
	}
	return []CarInput{car(1, "Blue", readyA), car(2, "Red", readyB)}
}

func slotsOf(slots []Slot, id int) []int {
	var out []int
	for i, s := range slots {
		if s.CarKW > 0 && s.CarID == id {
			out = append(out, i)
		}
	}
	return out
}

func unbroken(idx []int) bool {
	return len(idx) > 0 && idx[len(idx)-1]-idx[0] == len(idx)-1
}

func energy(slots []Slot, id int) (kwh float64) {
	for _, i := range slotsOf(slots, id) {
		kwh += slots[i].CarKW * slots[i].Hours
	}
	return kwh
}

// Cars never share a half hour, and the one that must be ready first gets the
// cheapest window.
func TestTwoCarsTakeTurns(t *testing.T) {
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name           string
		readyA, readyB string
		first          int // the car that gets the cheap window
	}{
		{"red is ready first", "08:00", "07:00", 2},
		{"blue is ready first", "06:00", "07:00", 1},
		{"no ready-by goes last", "", "07:00", 2},
		{"a tie goes by number", "07:00", "07:00", 1},
	} {
		slots := readySlots(now, 30, 2)
		for i := 10; i < 14; i++ {
			slots[i].Buy = 0.1 // 01:00–03:00
		}
		for i := 16; i < 20; i++ {
			slots[i].Buy = 0.5 // 04:00–06:00
		}
		planCars(fuse35(), slots, two(c.readyA, c.readyB), now)
		other := 3 - c.first
		if got := slotsOf(slots, c.first); len(got) != 4 || got[0] != 10 {
			t.Errorf("%s: car %d has slots %v, want 10–13", c.name, c.first, got)
		}
		if got := slotsOf(slots, other); len(got) != 4 || got[0] != 16 {
			t.Errorf("%s: car %d has slots %v, want 16–19", c.name, other, got)
		}
		for _, id := range []int{1, 2} {
			if e := energy(slots, id); absDiff(e, 22) > 0.01 {
				t.Errorf("%s: car %d gets %.1f kWh, want 22", c.name, id, e)
			}
		}
	}
}

// A car already charging keeps the half hour running now, whatever the other
// car's ready-by is.
func TestRunningCarIsNotInterrupted(t *testing.T) {
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	slots := readySlots(now, 30, 2)
	cars := two("22:00", "07:00")
	cars[1].Charging = true
	planCars(fuse35(), slots, cars, now)
	if got := slotsOf(slots, 2); len(got) != 4 || got[0] != 0 {
		t.Fatalf("the charging car has %v, want 0–3", got)
	}
	if got := slotsOf(slots, 1); len(got) != 4 || got[0] != 4 || !unbroken(got) {
		t.Fatalf("the other has %v, want 4–7", got)
	}
}

// Without time for both before their ready-by the second one still gets
// charged, afterwards, and the plan says so.
func TestNotEnoughTimeForBoth(t *testing.T) {
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	slots := readySlots(now, 30, 2)
	msgs := planCars(fuse35(), slots, two("23:00", "23:00"), now)
	for _, id := range []int{1, 2} {
		if e := energy(slots, id); absDiff(e, 22) > 0.01 {
			t.Fatalf("car %d gets %.1f kWh, want 22", id, e)
		}
	}
	if a, b := slotsOf(slots, 1), slotsOf(slots, 2); a[0] != 0 || b[0] != 4 {
		t.Fatalf("slots %v and %v, want one after the other", a, b)
	}
	all := strings.Join(msgs, "\n")
	if !strings.Contains(all, "Red: ") || !strings.Contains(all, "Only") {
		t.Fatalf("no warning for the late car: %q", all)
	}
}

// A charging car the app can't stop is named when the others have a ready-by.
func TestAnUnstoppableChargeIsWarnedAbout(t *testing.T) {
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	cars := append(two("07:00", "07:00"), CarInput{External: true, Name: "Guest", Plugged: true, Charging: true})
	msgs := planCars(fuse35(), readySlots(now, 30, 2), cars, now)
	if all := strings.Join(msgs, "\n"); !strings.Contains(all, "Guest is charging") {
		t.Fatalf("no warning: %q", all)
	}
}

// The plan shows each car's own sessions and level, and the fuse counts the
// car that charges in the half hour.
func TestPlanShowsEachCar(t *testing.T) {
	st := fuse35()
	svc, _ := carTestService(t, st)
	cars := two("", "")
	cars[1].MaxKW, cars[1].SOC, cars[1].Assumed = 7, 0, true
	doc, err := svc.Build(50, true, LoadFirst, cars...)
	if err != nil {
		t.Fatal(err)
	}
	for _, sl := range doc.Slots {
		want := map[int]float64{0: 0, 1: 11, 2: 7}[sl.CarID]
		if sl.CarDraw != want {
			t.Fatalf("slot of car %d draws %v, want %v", sl.CarID, sl.CarDraw, want)
		}
	}
	p, err := svc.RenderWith(doc, nil, doc.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.CarBlocks) != 2 {
		t.Fatalf("car rows %+v, want one per car", p.CarBlocks)
	}
	rows := map[string]Block{}
	for _, b := range p.CarBlocks {
		rows[b.CarName] = b
	}
	blue, red := rows["Blue"], rows["Red"]
	if blue.CarID != 1 || !blue.CarSOCKnown || absDiff(blue.CarSOC0, 47) > 0.01 || absDiff(blue.CarSOC1, 80) > 0.01 {
		t.Errorf("blue %+v", blue)
	}
	// Never reported: charged as if empty, its level not shown.
	if red.CarID != 2 || red.CarSOCKnown || absDiff(red.GridKWh, 60*0.8/CarChargeEff) > 0.01 {
		t.Errorf("red %+v", red)
	}
}

// A car that can't make its ready-by still charges in one unbroken session,
// not around another car's.
func TestALateCarStillChargesInOneSession(t *testing.T) {
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	slots := readySlots(now, 30, 2)
	for i := 2; i < 6; i++ {
		slots[i].Buy = 0.1
	}
	planCars(fuse35(), slots, two("23:00", "23:00"), now)
	for _, id := range []int{1, 2} {
		if got := slotsOf(slots, id); !unbroken(got) {
			t.Fatalf("car %d is split: %v", id, got)
		}
	}
}
