package app

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/forecast"
	"solar-planner/internal/planner"
	"solar-planner/internal/recorder"
)

// localSourceApp is an app wired the way New wires it: history always comes
// from the local recorder (the planner's battery history goes through
// socHistory(a.history)). The recording holds three hours of the given metrics,
// ending at the last complete half hour. The inverter answers the battery
// level 11 %, and hits counts the reads.
func localSourceApp(t *testing.T, metrics map[string]float64) (*App, *planner.Store, *int32) {
	t.Helper()
	d := dbtest.New(t)
	rs, err := recorder.NewSettingsStore(d)
	if err != nil {
		t.Fatal(err)
	}
	st, err := planner.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	fstore, err := forecast.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	inv, hits := socInverter("11")
	a := &App{
		Location: time.UTC, DB: d, inv: inv,
		RecSettings: rs, Raw: recorder.New(d),
	}
	a.Planner = planner.NewService(planner.Config{
		LoadHistory: func(from, to time.Time) ([]planner.LoadPoint, error) {
			_, err := a.history("total/load_power", from, to)
			return nil, err
		},
		SOCHistory: socHistory(a.history),
	}, st)
	a.Forecast = forecast.NewService(forecast.Config{}, fstore)

	raw := a.Raw
	end := time.Now().Truncate(30 * time.Minute)
	start := end.Add(-3 * time.Hour)
	w := recorder.NewWriter(raw, "test", start)
	for s := 0; s < 3*3600; s++ {
		w.Add(recorder.Reading{At: start.Add(time.Duration(s) * time.Second), Values: metrics})
	}
	if err := w.Flush(end, true); err != nil {
		t.Fatal(err)
	}
	return a, st, hits
}

// The recording has PV and load but never a battery level: the local history says so
// (ErrNoHistory), and the job stores the measured level instead
// of believing a healthy but empty history.
func TestFetchActualsLocalSourceWithoutBatteryLevel(t *testing.T) {
	now := time.Now()
	fixedClock(t, now)
	a, st, _ := localSourceApp(t, map[string]float64{recorder.MetricPV: 900, recorder.MetricLoad: 400})

	msg, err := aggregate(a, false)
	if err != nil {
		t.Fatalf("aggregator failed: %v", err)
	}
	if !strings.Contains(msg, "records no battery level history") || !strings.Contains(msg, "stored the measured 11 %") {
		t.Fatalf("message = %q, want the missing history and the stored level", msg)
	}
	end := now.Truncate(30 * time.Minute).Add(30 * time.Minute)
	pts, err := st.SOC(end.Add(-time.Minute), end)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Pct != 11 {
		t.Fatalf("SOC history for the half hour = %+v, want the measured 11 %%", pts)
	}
}

// With battery rows in the recording the job uses the recorder's own means for the
// completed half hours; the half hour in progress has no completed mean yet,
// so it still gets one sample.
func TestFetchActualsLocalSourceWithBatteryLevel(t *testing.T) {
	now := time.Now()
	fixedClock(t, now)
	a, st, hits := localSourceApp(t, map[string]float64{recorder.MetricPV: 900, recorder.MetricLoad: 400, recorder.MetricSOC: 77})

	msg, err := aggregate(a, false)
	if err != nil {
		t.Fatalf("aggregator failed: %v", err)
	}
	if !strings.Contains(msg, "the half hour in progress has no recorded level yet") || !strings.Contains(msg, "stored the measured 11 %") {
		t.Fatalf("message = %q, want the in-progress sample and the stored level", msg)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("the inverter was read %d times, want the one sample's read", got)
	}
	pts, err := st.SOC(now.Add(-4*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) < 2 {
		t.Fatalf("SOC history = %+v, want recorded means plus the in-progress sample", pts)
	}
	// Every completed half hour is a recorded mean; the last point is the
	// half hour in progress, which no recording can have completed yet.
	for _, p := range pts[:len(pts)-1] {
		if p.Pct != 77 {
			t.Errorf("recorded point %+v, want 77 %%", p)
		}
	}
	last := pts[len(pts)-1]
	if want := now.Truncate(30 * time.Minute).Add(30 * time.Minute); last.Pct != 11 || last.PeriodEnd.Unix() != want.Unix() {
		t.Errorf("last point %+v, want the sampled 11 %% at %s", last, want.Format(time.RFC3339))
	}
}
