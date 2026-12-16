package app

import (
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/planner"
)

func carsApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	ps, err := planner.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return &App{DB: d, Location: time.UTC, Planner: planner.NewService(planner.Config{Location: time.UTC}, ps)}
}

// The car settings from before the cars list become the default car, once.
func TestSeedCar(t *testing.T) {
	a := carsApp(t)
	st := planner.DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW, st.CarReadyBy = 73.9, 11, "07:00"
	if err := a.Planner.Store().SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.SeedCar(); err != nil {
			t.Fatal(err)
		}
	}
	cars, err := a.Cars()
	if err != nil || len(cars) != 1 || !cars[0].Default || cars[0].CapacityKWh != 73.9 || cars[0].ReadyBy != "07:00" {
		t.Fatalf("cars = %+v, err %v", cars, err)
	}
	// Deleting it turns car charging off, so it is not seeded again.
	if err := a.DeleteCar(cars[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := a.SeedCar(); err != nil {
		t.Fatal(err)
	}
	if cars, _ = a.Cars(); len(cars) != 0 {
		t.Fatalf("seeded again: %+v", cars)
	}
}

// The planner settings follow the default car.
func TestDefaultCarIsMirrored(t *testing.T) {
	a := carsApp(t)
	one, err := a.SaveCar(Car{Name: "one", CapacityKWh: 60})
	if err != nil || !one.Default {
		t.Fatalf("first car = %+v, err %v", one, err)
	}
	two, err := a.SaveCar(Car{Name: "two", CapacityKWh: 40, MaxKW: 7, ReadyBy: "06:30"})
	if err != nil || two.Default {
		t.Fatalf("second car = %+v, err %v", two, err)
	}
	if st := a.settings(); st.CarCapacityKWh != 60 {
		t.Fatalf("capacity = %v, want the default car's 60", st.CarCapacityKWh)
	}
	two.Default = true
	if _, err := a.SaveCar(two); err != nil {
		t.Fatal(err)
	}
	if st := a.settings(); st.CarCapacityKWh != 40 || st.CarMaxKW != 7 || st.CarReadyBy != "06:30" {
		t.Fatalf("settings = %+v, want car two", st)
	}
	if err := a.DeleteCar(two.ID); err != nil {
		t.Fatal(err)
	}
	if c, err := a.DefaultCar(); err != nil || c.ID != one.ID {
		t.Fatalf("default after delete = %+v, err %v", c, err)
	}
}

func TestPushCarState(t *testing.T) {
	a := carsApp(t)
	c, err := a.SaveCar(Car{Name: "car", CapacityKWh: 60})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	soc := func(v float64) *float64 { return &v }
	if err := a.PushCarState(c.ID, CarState{SOC: soc(101)}, now); err == nil {
		t.Fatal("accepted 101 %")
	}
	if err := a.PushCarState(c.ID, CarState{SOC: soc(50), MaxSOC: 90}, now); err != nil {
		t.Fatal(err)
	}
	// An older reading and a sleeping car both keep the SOC.
	old := now.Add(-time.Hour)
	for _, s := range []CarState{{SOC: soc(20), SOCAt: &old}, {}} {
		if err := a.PushCarState(c.ID, s, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	a.carRefresh(now.Add(2 * time.Minute))
	if a.Car.SOC == nil || *a.Car.SOC != 50 || a.Car.MaxSOC != 90 || !a.Car.carSeen {
		t.Fatalf("car state = %v max %v seen %v", a.Car.SOC, a.Car.MaxSOC, a.Car.carSeen)
	}
	a.carRefresh(now.Add(time.Minute + carStaleAfter))
	if a.Car.SOC != nil {
		t.Fatalf("stale SOC = %v, want unknown", *a.Car.SOC)
	}
}
