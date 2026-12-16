package planner

import (
	"net/url"
	"testing"
	"time"
)

// fuse35 is a three-phase 35 A house: 10 A below the fuse is 17.25 kW.
func fuse35() Settings {
	st := DefaultSettings()
	st.GuardMaxAmps, st.GuardVoltage, st.GuardPhases = 35, 230, 3
	st.GuardChargeFactor, st.InverterKW = 1.2, 10
	st.CarCapacityKWh, st.CarMaxKW = 60, 11
	st.CarBattery = CarBatteryNothing
	return st
}

func TestChargeRateCapKeepsTenAmpsBelowTheFuse(t *testing.T) {
	small := fuse35()
	small.GuardMaxAmps = 25
	onePhase := fuse35()
	onePhase.GuardPhases = 1
	guarded := fuse35()
	guarded.GuardEnabled, guarded.GuardLimitW, guarded.GuardMarginW = true, 14000, 500
	tiny := fuse35()
	tiny.GuardMaxAmps = 6
	for _, c := range []struct {
		name      string
		st        Settings
		load, car float64
		want      float64
	}{
		{"35 A: 17.25 − 1 − 11 kW is 43 %", fuse35(), 1, 11, 40},
		{"25 A: the car alone is over", small, 1, 11, 0},
		{"one phase: no room", onePhase, 1, 11, 0},
		{"the guard's lower limit wins", guarded, 1, 11, 10},
		{"a fuse under the headroom", tiny, 0, 1, 0},
		{"no car: the fuse rule does not apply", small, 1, 0, 100},
	} {
		if got := c.st.ChargeRateCap(c.load, c.car); got != c.want {
			t.Errorf("%s: ChargeRateCap(%v, %v) = %v, want %v", c.name, c.load, c.car, got, c.want)
		}
	}
}

func TestCarBatteryForm(t *testing.T) {
	st := DefaultSettings()
	if !st.HoldsForCar() {
		t.Fatal("the default must hold the battery")
	}
	st, err := FromForm(url.Values{"car_battery": {"nothing"}}, st)
	if err != nil || st.HoldsForCar() {
		t.Fatalf("nothing: %q, err %v", st.CarBattery, err)
	}
	if st, err = FromForm(url.Values{"car_battery": {"hold"}}, st); err != nil || !st.HoldsForCar() {
		t.Fatalf("hold: %q, err %v", st.CarBattery, err)
	}
	if _, err := FromForm(url.Values{"car_battery": {"drain"}}, st); err == nil {
		t.Fatal("drain accepted")
	}
}

// The charger sits before the inverter: whatever the mode, the battery covers
// the house only, and the car comes from the grid.
func TestTheBatteryNeverServesTheCar(t *testing.T) {
	st := fuse35()
	slot := []Slot{{Hours: 0.5, Buy: 1, Load: 1, CarKW: 11}}
	steps, _ := simulateModes(st, slot, 80, []Mode{LoadFirst}, nil, nil)
	if absDiff(steps[0].Discharge, 0.5) > 1e-9 || absDiff(steps[0].Import, 5.5) > 1e-9 {
		t.Fatalf("load first: discharge %.2f import %.2f, want 0.5 and 5.5", steps[0].Discharge, steps[0].Import)
	}
}

// Both charge at once, the battery at what the fuse leaves.
func TestBatteryChargesNextToTheCarUnderTheFuse(t *testing.T) {
	st := fuse35()
	slot := []Slot{{Hours: 0.5, Buy: 1, Load: 1, CarKW: 11}}
	steps, _ := simulateModes(st, slot, 20, []Mode{BatteryFirst}, []float64{80}, []float64{90})
	// 40 % of 10 kW for half an hour, plus house and car.
	if absDiff(steps[0].Charge, 2) > 1e-9 || absDiff(steps[0].Import, 8) > 1e-9 {
		t.Fatalf("charge %.2f import %.2f, want 2 and 8", steps[0].Charge, steps[0].Import)
	}
}

func TestPlanCarHoldsOnlyWhenAskedTo(t *testing.T) {
	now := time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC)
	for _, hold := range []bool{true, false} {
		st := fuse35()
		if hold {
			st.CarBattery = ""
		}
		slots := readySlots(now, 30, 2)
		planCar(st, slots, 22, 50, now, false)
		for _, i := range carRun(slots) {
			if slots[i].Hold != hold {
				t.Fatalf("hold setting %v: slot %d Hold = %v", hold, i, slots[i].Hold)
			}
		}
	}
}

// The battery has its own plan and the car its own: the car's session is not a
// row of the battery's, and the battery's rows cover the whole horizon.
func TestBatteryAndCarHaveTheirOwnRows(t *testing.T) {
	for _, setting := range []string{"", CarBatteryNothing} {
		st := fuse35()
		st.CarBattery = setting
		svc, _ := carTestService(t, st)
		doc, err := svc.Build(33, true, LoadFirst, CarInput{Plugged: true, SOC: 33, SOCKnown: true, TargetSOC: 80})
		if err != nil {
			t.Fatal(err)
		}
		p, err := svc.RenderWith(doc, nil, doc.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.CarBlocks) != 1 || p.CarBlocks[0].Class != CarClass {
			t.Fatalf("%q: car rows = %+v, want one", setting, p.CarBlocks)
		}
		// 60 kWh · 47 % / 0.9
		if absDiff(p.CarBlocks[0].GridKWh, 60*0.47/CarChargeEff) > 0.01 {
			t.Fatalf("%q: car energy %.2f", setting, p.CarBlocks[0].GridKWh)
		}
		at := p.Start
		for _, b := range p.TableBlocks {
			if b.Class == CarClass || !b.Start.Equal(at) {
				t.Fatalf("%q: battery row %+v, want battery rows without gaps", setting, b)
			}
			at = b.End
		}
		if !at.Equal(p.End) {
			t.Fatalf("%q: battery rows end %v, plan ends %v", setting, at, p.End)
		}
		for _, v := range p.Slots {
			if v.BatteryClass == CarClass || v.BatteryClass == "" {
				t.Fatalf("%q: battery class %q", setting, v.BatteryClass)
			}
			if setting == "" && v.CarKW > 0 && v.BatteryClass != "hold" {
				t.Fatalf("hold: car slot's battery is %q", v.BatteryClass)
			}
			if v.CarKW > 0 && v.Mode == BatteryFirst && v.Charging && v.Rate > 40 {
				t.Fatalf("%q: charges at %.0f %% next to the car", setting, v.Rate)
			}
		}
	}
}

// PV charging the battery while the car draws from the grid is not grid
// charging, and the car's energy is the car plan's, not the battery's.
func TestCarImportIsNotBatteryGridCharging(t *testing.T) {
	st := fuse35()
	svc, _ := carTestService(t, st)
	start := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	slot := Slot{Start: start, End: start.Add(30 * time.Minute), Hours: 0.5, Buy: 1, PV: 5, Load: 0.5, CarKW: 11}
	p, err := svc.RenderWith(Doc{CreatedAt: start, SOC: 80, SOCKnown: true, Settings: st, Slots: []Slot{slot},
		Modes: []Mode{BatteryFirst}, Rates: []float64{40}, Stops: []float64{50}}, nil, start)
	if err != nil {
		t.Fatal(err)
	}
	v := p.Slots[0]
	if v.Step.Import <= 0 || v.Step.Charge <= 0 {
		t.Fatalf("test setup: import %.2f charge %.2f, want both", v.Step.Import, v.Step.Charge)
	}
	if v.Charging || p.GridChargeKWh != 0 {
		t.Fatalf("charging %v, grid charge %.2f kWh; the grid only feeds the car", v.Charging, p.GridChargeKWh)
	}
	if want := v.Step.Import - v.Step.Export - 5.5; absDiff(p.TableBlocks[0].GridKWh, want) > 1e-9 {
		t.Fatalf("battery row grid %.2f kWh, want %.2f without the car", p.TableBlocks[0].GridKWh, want)
	}
}

// What is reported as "the mode" (MQTT, the AI review): the car session while
// the battery is held for it, else what the battery does.
func TestModeBlocks(t *testing.T) {
	p := &Plan{Blocks: []Block{{Label: CarLabel}}, TableBlocks: []Block{{Label: "Load first"}}}
	if got := p.ModeBlocks()[0].Label; got != CarLabel {
		t.Fatalf("hold: %q", got)
	}
	p.Settings.CarBattery = CarBatteryNothing
	if got := p.ModeBlocks()[0].Label; got != "Load first" {
		t.Fatalf("do nothing: %q", got)
	}
}
