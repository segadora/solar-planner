package recorder

import (
	"math"
	"testing"
	"time"
)

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.02 {
		t.Errorf("%s = %.4f, want %.4f", name, got, want)
	}
}

// EnergyTotals turns an hour of minute roll-ups into kWh per line, with the
// two-way lines split by direction. The readings carry the canonical names,
// as the Growatt source writes them (and the SolarAssistant source and the
// importer did next to the topics).
func TestEnergyTotals(t *testing.T) {
	st := openStore(t)
	start := time.Unix(1_700_000_400, 0).UTC() // on a minute boundary
	w := NewWriter(st, "fake", start)
	for i := 0; i < 3600; i++ {
		grid, bat := 600.0, 1500.0
		if i >= 1800 {
			grid, bat = -1200, -500
		}
		w.Add(Reading{At: start.Add(time.Duration(i) * time.Second), Values: map[string]float64{
			MetricPV: 3000, MetricLoad: 1000,
			MetricGrid: grid, MetricBattery: bat,
		}})
	}
	if err := w.Flush(start.Add(time.Hour), true); err != nil {
		t.Fatal(err)
	}

	ro := New(st.db)
	tot, err := ro.EnergyTotals(start, start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	near(t, "solar", tot.SolarKWh, 3.0)
	near(t, "load", tot.LoadKWh, 1.0)
	near(t, "grid import", tot.GridImportKWh, 0.3)
	near(t, "grid export", tot.GridExportKWh, 0.6)
	near(t, "battery charge", tot.BatteryChargeKWh, 0.75)
	near(t, "battery discharge", tot.BatteryDischargeKWh, 0.25)
	near(t, "coverage", tot.Coverage, 1.0)

	// Twice the window, the same energy, half the coverage.
	tot, err = ro.EnergyTotals(start, start.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	near(t, "solar over 2 h", tot.SolarKWh, 3.0)
	near(t, "coverage over 2 h", tot.Coverage, 0.5)
}

// A period without any recording is zeros with no coverage, not an error.
func TestEnergyTotalsEmpty(t *testing.T) {
	st := openStore(t)
	start := time.Unix(1_700_000_400, 0).UTC()
	tot, err := st.EnergyTotals(start, start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if tot != (EnergyTotals{}) {
		t.Fatalf("empty recording gave %+v, want zeros", tot)
	}
}
