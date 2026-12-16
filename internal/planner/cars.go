package planner

import (
	"fmt"
	"slices"
	"time"
)

// DocCar is a car the stored plan charges: what the renderer needs to show its
// level.
type DocCar struct {
	ID          int     `json:"id"`
	Name        string  `json:"name"`
	CapacityKWh float64 `json:"capacity_kwh"`
	SOC         float64 `json:"soc"`
	SOCKnown    bool    `json:"soc_known"`
}

// forCar is the settings as they apply to one car: its own battery, power and
// ready-by instead of the settings' car. An input without a capacity is that
// car.
func (st Settings) forCar(car CarInput) Settings {
	if car.CapacityKWh > 0 {
		st.CarCapacityKWh, st.CarMaxKW, st.CarReadyBy = car.CapacityKWh, car.MaxKW, car.ReadyBy
		if st.CarMaxKW <= 0 {
			st.CarMaxKW = 11
		}
	}
	return st
}

// planCars gives each car that needs charging its own session, never two in
// the same half hour. A car already charging is placed first (a plan never
// interrupts it), then the car that must be ready first; no ready-by goes
// last, ties by number. Each gets the cheapest unbroken window left (see
// planCar). It returns the plan notes.
func planCars(st Settings, slots []Slot, cars []CarInput, now time.Time) []string {
	type job struct {
		car      CarInput
		st       Settings
		need     float64
		deadline time.Time // zero = none
	}
	var jobs []job
	var blockers []string
	for _, car := range cars {
		if car.External {
			if car.Charging {
				blockers = append(blockers, car.Name)
			}
			continue
		}
		cs := st.forCar(car)
		need, ok := cs.CarNeed(car)
		if !ok || need <= 0.05 {
			continue
		}
		j := job{car: car, st: cs, need: need}
		j.deadline, _ = cs.CarDeadline(now)
		jobs = append(jobs, j)
	}
	slices.SortStableFunc(jobs, func(a, b job) int {
		switch {
		case a.car.Charging != b.car.Charging:
			if a.car.Charging {
				return -1
			}
			return 1
		case a.deadline.IsZero() != b.deadline.IsZero():
			if b.deadline.IsZero() {
				return -1
			}
			return 1
		case !a.deadline.Equal(b.deadline):
			return a.deadline.Compare(b.deadline)
		}
		return a.car.ID - b.car.ID
	})

	var msgs []string
	waiting := false
	for _, j := range jobs {
		taken := make([]bool, len(slots))
		for i := range slots {
			taken[i] = slots[i].CarKW > 0
		}
		notes, _ := planCar(j.st, slots, j.need, j.car.SOC, now, j.car.Charging)
		for i := range slots {
			if !taken[i] && slots[i].CarKW > 0 {
				slots[i].CarID, slots[i].CarDraw = j.car.ID, j.st.CarDrawKW()
			}
		}
		for _, n := range notes {
			if j.car.Name != "" {
				n = j.car.Name + ": " + n
			}
			msgs = append(msgs, n)
		}
		waiting = waiting || !j.deadline.IsZero()
	}
	if waiting {
		for _, name := range blockers {
			msgs = append(msgs, fmt.Sprintf("%s is charging and the app can't stop it; the other car waits until it is done.", name))
		}
	}
	return msgs
}

// carLevels is each slot's car level at its start and end: the level the plan
// was made with plus what the car's slots before add. A plan from before
// several cars has one car, number 0.
func carLevels(doc Doc) (before, after []float64) {
	cars := map[int]DocCar{}
	if len(doc.Cars) == 0 {
		cars[0] = DocCar{CapacityKWh: doc.Settings.CarCapacityKWh, SOC: doc.CarSOC, SOCKnown: doc.CarSOCKnown}
	}
	for _, c := range doc.Cars {
		cars[c.ID] = c
	}
	before, after = make([]float64, len(doc.Slots)), make([]float64, len(doc.Slots))
	for i, sl := range doc.Slots {
		c, ok := cars[sl.CarID]
		if !ok || sl.CarKW <= 0 {
			continue
		}
		before[i] = c.SOC
		if c.CapacityKWh > 0 {
			c.SOC = min(100, c.SOC+sl.CarKW*sl.Hours*CarChargeEff/c.CapacityKWh*100)
		}
		after[i] = c.SOC
		cars[sl.CarID] = c
	}
	return before, after
}

// car is the stored plan's car of that number.
func (d Doc) car(id int) DocCar {
	for _, c := range d.Cars {
		if c.ID == id {
			return c
		}
	}
	return DocCar{SOCKnown: d.CarSOCKnown}
}
