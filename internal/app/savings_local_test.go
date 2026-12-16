package app

import (
	"strings"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/planner"
	"solar-planner/internal/recorder"
	"solar-planner/internal/savings"
)

func localGridApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	if _, err := planner.NewStore(d); err != nil { // creates load_history
		t.Fatal(err)
	}
	rs, err := recorder.NewSettingsStore(d)
	if err != nil {
		t.Fatal(err)
	}
	sv, err := savings.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return &App{Location: time.UTC, DB: d, RecSettings: rs, Raw: recorder.New(d), Savings: sv}
}

// The savings grid sync reads total/grid_power from the local recorder.
func TestSyncGridFromTheLocalRecorder(t *testing.T) {
	a := localGridApp(t)
	raw := a.Raw
	end := time.Now().Truncate(30 * time.Minute)
	start := end.Add(-3 * time.Hour)
	w := recorder.NewWriter(raw, "test", start)
	for s := 0; s < 3*3600; s++ {
		w.Add(recorder.Reading{At: start.Add(time.Duration(s) * time.Second), Values: map[string]float64{recorder.MetricGrid: -1500}})
	}
	if err := w.Flush(end, true); err != nil {
		t.Fatal(err)
	}

	if _, err := a.syncGrid(a.Since); err != nil {
		t.Fatalf("syncGrid: %v", err)
	}
	latest, err := a.Savings.LatestGrid()
	if err != nil || !latest.Equal(end) {
		t.Fatalf("latest grid period = %v, %v; want %v", latest, err, end)
	}
	var n int
	var kw float64
	if err := a.DB.QueryRow(`SELECT COUNT(*), AVG(kw) FROM grid_history`).Scan(&n, &kw); err != nil || n != 6 || kw != -1.5 {
		t.Fatalf("stored %d periods averaging %v kW, %v; want 6 at -1.5 (export)", n, kw, err)
	}
}

// The savings battery sync reads total/battery_power from the local recorder
// the same way the grid sync does; a unit that never published the topic is
// not an error.
func TestSyncBatteryFromTheLocalRecorder(t *testing.T) {
	a := localGridApp(t)
	raw := a.Raw
	end := time.Now().Truncate(30 * time.Minute)
	start := end.Add(-3 * time.Hour)
	w := recorder.NewWriter(raw, "test", start)
	for s := 0; s < 3*3600; s++ {
		w.Add(recorder.Reading{At: start.Add(time.Duration(s) * time.Second), Values: map[string]float64{
			recorder.MetricGrid: -1500, recorder.MetricBattery: 2000,
		}})
	}
	if err := w.Flush(end, true); err != nil {
		t.Fatal(err)
	}

	if _, err := a.syncGrid(a.Since); err != nil {
		t.Fatalf("syncGrid: %v", err)
	}
	var n int
	var kw float64
	if err := a.DB.QueryRow(`SELECT COUNT(*), AVG(kw) FROM battery_history`).Scan(&n, &kw); err != nil || n != 6 || kw != 2 {
		t.Fatalf("stored %d periods averaging %v kW, %v; want 6 at 2 (charging)", n, kw, err)
	}
}

// Without a recording the sync fails with the reason and stores nothing;
// there is no other source to fall back to.
func TestSyncGridLocalSourceWithoutData(t *testing.T) {
	a := localGridApp(t) // nothing recorded
	_, err := a.syncGrid(a.Since)
	if err == nil || !strings.Contains(err.Error(), "local recorder") {
		t.Fatalf("syncGrid = %v, want the local recorder named", err)
	}
	var n int
	if err := a.DB.QueryRow(`SELECT COUNT(*) FROM grid_history`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d grid rows after a failed sync, %v", n, err)
	}
}
