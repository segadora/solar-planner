package app

import (
	"strings"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

func setCarCharging(a *App, on bool) {
	carMu.Lock()
	a.Car.loop, a.Car.Active = true, on
	carMu.Unlock()
}

// With "do nothing" the battery keeps its decision while the car charges, and
// carries the car's draw for the fuse cap.
func TestCarAdjustLeavesTheBatteryAlone(t *testing.T) {
	a := lockTestApp(t)
	set := planner.DefaultSettings()
	set.CarBattery, set.CarMaxKW = planner.CarBatteryNothing, 11
	bf := DesiredMode{Mode: planner.BatteryFirst, BFRate: 50, BFStop: 90, Source: "plan"}
	if d := a.carAdjust(bf, set); d != bf {
		t.Fatalf("not charging: %+v", d)
	}
	setCarCharging(a, true)
	want := bf
	want.CarKW = 11
	if d := a.carAdjust(bf, set); d != want {
		t.Fatalf("charging: %+v, want %+v", d, want)
	}
	guard := DesiredMode{Mode: planner.LoadFirst, Source: "guard"}
	if d := a.carAdjust(guard, set); d != guard {
		t.Fatalf("guard: %+v", d)
	}
}

// A manual charge while the car charges: the battery gets what is left 10 A
// below the 35 A fuse, and waits when nothing is left.
func TestChargeNextToTheCarIsCappedByTheFuse(t *testing.T) {
	a, inv, set := capApp(t)
	set.GuardEnabled = false
	set.GuardMaxAmps, set.GuardVoltage, set.GuardPhases = 35, 230, 3
	set.CarCapacityKWh, set.CarMaxKW = 60, 11
	set.CarBattery = planner.CarBatteryNothing
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	setCarCharging(a, true)
	defer setCarCharging(a, false)
	now := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	inv.setLoad(700)
	if _, err := a.ApplyMode(manualCharge(t, set, now), now); err != nil {
		t.Fatal(err)
	}
	// 17.25 kW − 0.7 kW house − 11 kW car = 5.55 kW: 40 % of 10 kW × 1.2.
	if got := inv.val("battery_first_charge_rate"); got != "40" {
		t.Fatalf("charge rate = %q next to the car, want 40; writes %v", got, inv.writes)
	}
	if got := inv.val("battery_first_grid_charge"); got != "Enabled" {
		t.Fatalf("grid charge = %q, want Enabled", got)
	}

	// A 25 A fuse has no room beside the car: hold.
	set.GuardMaxAmps = 25
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	msg, err := a.ApplyMode(manualCharge(t, set, now), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_grid_charge"); got != "Disabled" {
		t.Fatalf("grid charge = %q on a 25 A fuse, want Disabled (%s)", got, msg)
	}
	if !strings.Contains(msg, "car") {
		t.Fatalf("the message does not say the car is why: %s", msg)
	}
}

// Without automatic control or an override, "do nothing" writes nothing when
// the car starts.
func TestCarStartWritesNothingWhenAskedToDoNothing(t *testing.T) {
	a, inv, set := capApp(t)
	set.AutoControl = false
	set.CarBattery = planner.CarBatteryNothing
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	setCarCharging(a, true)
	defer setCarCharging(a, false)
	n := inv.writeCount()
	a.carResume(time.Now().In(a.Location))
	if got := inv.writeCount(); got != n {
		t.Fatalf("%d writes, want none: %v", got-n, inv.writes)
	}
}

// A half hour the plan charges the car in is capped for the car before the
// charger is seen charging.
func TestPlannedCarSlotIsCappedBeforeTheCarStarts(t *testing.T) {
	a, inv, set := capApp(t)
	set.GuardEnabled = false
	set.GuardMaxAmps, set.GuardVoltage, set.GuardPhases = 35, 230, 3
	set.CarCapacityKWh, set.CarMaxKW = 60, 11
	set.CarBattery = planner.CarBatteryNothing
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	inv.setLoad(700)
	start := time.Now().In(a.Location).Truncate(30 * time.Minute)
	slot := planner.Slot{Start: start, End: start.Add(30 * time.Minute), Hours: 0.5, Buy: 1, Load: 0.7, CarKW: 11}
	if err := a.Planner.Store().SavePlanDoc(&planner.Doc{CreatedAt: start, SOC: 30, SOCKnown: true,
		Start: slot.Start, End: slot.End, Settings: set, Slots: []planner.Slot{slot},
		Modes: []planner.Mode{planner.BatteryFirst}, Rates: []float64{80}, Stops: []float64{90},
		BFRate: 80, BFStop: 90}); err != nil {
		t.Fatal(err)
	}
	p, err := a.CurrentPlan()
	if err != nil {
		t.Fatal(err)
	}
	msg, err := a.Control(p, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := inv.val("battery_first_charge_rate"); got != "40" {
		t.Fatalf("charge rate = %q in a planned car slot, want 40 (%s)", got, msg)
	}
}

// The lower rate is on the inverter before grid charging is switched on: the
// other order charges at the old rate next to the car until the next write.
func TestChargeRateIsSetBeforeGridChargingIsEnabled(t *testing.T) {
	a, inv, set := capApp(t)
	inv.mu.Lock()
	inv.vals[gridChargeTopic] = "Disabled"
	inv.vals[solar.Inverter+"/battery_first_charge_rate"] = "100"
	inv.mu.Unlock()
	inv.setLoad(700)
	now := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	if _, err := a.ApplyMode(manualCharge(t, set, now), now); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(inv.writes, "\n")
	rate, enable := strings.Index(all, "battery_first_charge_rate="), strings.Index(all, "battery_first_grid_charge=Enabled")
	if rate < 0 || enable < 0 || rate > enable {
		t.Fatalf("writes %v, want the charge rate before grid charging", inv.writes)
	}
}
