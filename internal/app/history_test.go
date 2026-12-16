package app

import (
	"errors"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/recorder"
	"solar-planner/internal/solar"
)

// historyApp is an App on a fresh database and its recording, and no
// inverter: history comes from the recording and nothing else.
func historyApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	rs, err := recorder.NewSettingsStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return &App{
		DB:          d,
		RecSettings: rs, Raw: recorder.New(d),
	}
}

// History comes from the local recorder and nowhere else: an empty recording
// is ErrNoData (not "not configured" and not a read of the inverter), a topic with no
// rows is ErrNoHistory, and an empty window is an empty result.
func TestHistoryIsLocalOnly(t *testing.T) {
	a := historyApp(t)
	from := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)

	if _, err := a.history("total/pv_power", from, to); !errors.Is(err, recorder.ErrNoData) {
		t.Fatalf("empty recording: err = %v, want ErrNoData", err)
	}
	if _, err := a.history("total/pv_power", from, to); errors.Is(err, solar.ErrNotConfigured) {
		t.Fatal("history fell back to the inverter")
	}

	// A corrupt recorder settings row does not matter any more: history is
	// always the recorder, so the jobs keep working while the card repairs the
	// settings.
	if _, err := a.DB.Exec(`INSERT INTO recorder_settings (id, settings) VALUES (1, 'not json')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RecSettings.Load(); err == nil {
		t.Fatal("setup: the row loads")
	}

	w := recorder.NewWriter(a.Raw, "test", from)
	for s := 0; s < 1800; s++ {
		w.Add(recorder.Reading{At: from.Add(time.Duration(s) * time.Second), Values: map[string]float64{recorder.MetricPV: 750}})
	}
	if err := w.Flush(from.Add(time.Hour), true); err != nil {
		t.Fatal(err)
	}
	pts, err := a.history("total/pv_power", from, to)
	if err != nil || len(pts) != 1 || pts[0].Value != 750 || !pts[0].Start.Equal(from) {
		t.Fatalf("local history = %v, %v", pts, err)
	}
	// The recording has data but a metric was never recorded: "no history" (so
	// aggregator samples the battery level), still no fallback.
	if _, err := a.history("total/load_power", from, to); !errors.Is(err, solar.ErrNoHistory) || errors.Is(err, solar.ErrNotConfigured) {
		t.Fatalf("unrecorded metric: err = %v, want ErrNoHistory", err)
	}
	// A recorded metric with nothing in the window is an empty result.
	if pts, err := a.history("total/pv_power", from.Add(48*time.Hour), to.Add(48*time.Hour)); err != nil || len(pts) != 0 {
		t.Fatalf("empty window = %v, %v", pts, err)
	}
}

// The PV actuals request ends at the last completed half hour: at 12:21 the
// history is asked up to 12:00, and a bucket the source returns anyway for the
// half hour in progress is not stored with a future period end.
func TestPVActualsDoNotCutIntoCurrentBucket(t *testing.T) {
	a := historyApp(t)
	raw := a.Raw
	start := time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC)
	now := time.Date(2026, 3, 10, 12, 21, 0, 0, time.UTC) // 21 min into the 12:00 bucket = 70 % coverage
	w := recorder.NewWriter(raw, "test", start)
	for s := 0; s < int(now.Sub(start).Seconds()); s++ {
		w.Add(recorder.Reading{At: start.Add(time.Duration(s) * time.Second), Values: map[string]float64{recorder.MetricPV: 2000}})
	}
	if err := w.Flush(now, true); err != nil {
		t.Fatal(err)
	}
	got, err := a.pvActuals(start, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 { // 11:00 and 11:30, ending 11:30 and 12:00
		t.Fatalf("actuals = %+v, want two complete half hours", got)
	}
	for _, g := range got {
		if g.PeriodEnd.After(now.Truncate(30 * time.Minute)) {
			t.Fatalf("period end %s is after the last completed half hour", g.PeriodEnd)
		}
		if g.KW != 2 {
			t.Errorf("kW = %v", g.KW)
		}
	}
}
