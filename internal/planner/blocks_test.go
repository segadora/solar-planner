package planner

import (
	"testing"
	"time"
)

func slotAt(start time.Time, charging bool, rate, soc0, soc1 float64, grid float64) SlotView {
	return SlotView{
		Slot:      Slot{Start: start, End: start.Add(30 * time.Minute), Hours: 0.5},
		Mode:      BatteryFirst,
		Charging:  charging,
		Rate:      rate,
		SOC0:      soc0,
		SOC1:      soc1,
		Step:      Step{Import: grid, Charge: grid},
		ModeClass: modeClass(BatteryFirst, charging),
	}
}

// A charge period followed by a hold must not collapse into "Battery first":
// the labels differ, Charging follows the slot, and only the table row carries
// the 0 % rate a hold actually uses. The AI prompt reads these blocks, so a
// hold that kept the configured rate is what made it look like a charge.
func TestBuildBlocksSplitsChargeAndHold(t *testing.T) {
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	slots := []SlotView{
		slotAt(start, true, 50, 31, 46, 4),
		slotAt(start.Add(30*time.Minute), true, 50, 46, 60, 4),
		slotAt(start.Add(time.Hour), false, 50, 60, 60, 0.2),
	}
	blocks, table, _ := buildBlocks(slots)

	if len(blocks) != 2 || len(table) != 2 {
		t.Fatalf("blocks/table = %d/%d, want 2/2: %+v %+v", len(blocks), len(table), blocks, table)
	}
	if blocks[0].Label != "Battery first · charge from grid" || !blocks[0].Charging || blocks[0].GridKWh != 8 {
		t.Fatalf("charge block = %+v", blocks[0])
	}
	if blocks[1].Label != "Battery first · hold battery" || blocks[1].Charging {
		t.Fatalf("hold block = %+v", blocks[1])
	}
	if table[0].Rate != 50 || table[1].Rate != 0 {
		t.Fatalf("table rates = %v/%v, want 50/0", table[0].Rate, table[1].Rate)
	}
	if table[1].End.Sub(table[1].Start) != 30*time.Minute || table[1].SOC0 != 60 || table[1].SOC1 != 60 {
		t.Fatalf("hold row = %+v", table[1])
	}
}

// A car session is one row of the car plan, whatever the house battery's rate
// does under it.
func TestBuildBlocksKeepsACarSessionInOneRow(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	slots := []SlotView{
		slotAt(start, true, 50, 60, 62, 4),
		slotAt(start.Add(30*time.Minute), false, 50, 62, 62, 4),
	}
	for i := range slots {
		slots[i].ModeClass, slots[i].CarRate, slots[i].CarKW = CarClass, 100, 11
	}
	if _, _, car := buildBlocks(slots); len(car) != 1 || car[0].GridKWh != 11 {
		t.Fatalf("car rows = %+v, want one of 11 kWh", car)
	}
}
