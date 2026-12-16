package app

import (
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/forecast"
	"solar-planner/internal/planner"
	"solar-planner/internal/recorder"
	"solar-planner/internal/savings"
)

// sinceApp wires the app the way Open does, with the stores aggregator
// writes to.
func sinceApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	rs, err := recorder.NewSettingsStore(d)
	if err != nil {
		t.Fatal(err)
	}
	pst, err := planner.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	fstore, err := forecast.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	sv, err := savings.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{Location: time.UTC, DB: d, RecSettings: rs, Raw: recorder.New(d), Savings: sv}
	a.Forecast = forecast.NewService(forecast.Config{Actuals: a.pvActuals, ActualsBackfill: 30 * 24 * time.Hour}, fstore)
	a.Planner = planner.NewService(planner.Config{
		LoadHistory: func(from, to time.Time) ([]planner.LoadPoint, error) {
			pts, err := a.history("total/load_power", from, to)
			if err != nil {
				return nil, err
			}
			out := make([]planner.LoadPoint, 0, len(pts))
			for _, p := range pts {
				if end := p.Start.Add(30 * time.Minute); !end.After(to) {
					out = append(out, planner.LoadPoint{PeriodEnd: end, KW: p.Value / 1000})
				}
			}
			return out, nil
		},
		SOCHistory: socHistory(a.history),
	}, pst)
	return a
}

// importSinceData puts two full hours of 2024 measurements into the recording
// the way import-from-solar-assistant.md tells an AI to: one fully covered
// minute row (n = 60) per minute and canonical metric, written with plain SQL.
func importSinceData(t *testing.T, a *App) time.Time {
	t.Helper()
	start := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	values := map[string]float64{
		"pv_w":    1000,
		"load_w":  400,
		"grid_w":  -500,
		"soc_pct": 55,
	}
	for metric, v := range values {
		if _, err := a.DB.Exec(`INSERT INTO metric (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`, metric); err != nil {
			t.Fatal(err)
		}
		for m := int64(0); m < 120; m++ { // two hours of minutes
			if _, err := a.DB.Exec(`INSERT INTO minute (metric_id, minute_ts, n, mean, min, max)
				SELECT id, $2, 60, $3, $3, $3 FROM metric WHERE name = $1
				ON CONFLICT (metric_id, minute_ts) DO NOTHING`, metric, start.Unix()+m*60, v); err != nil {
				t.Fatalf("insert %s: %v", metric, err)
			}
		}
	}
	return start
}

func tableRows(t *testing.T, a *App, table string) int {
	t.Helper()
	var n int
	if err := a.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// aggregator -since rebuilds actual, load_history, soc_history and
// grid_history over an imported range that lies far outside the jobs' normal
// windows; without -since those windows stay as they are and store nothing
// from 2024.
func TestAggregateSinceRebuildsTheOldRange(t *testing.T) {
	a := sinceApp(t)
	start := importSinceData(t, a)

	// The zero value keeps today's short windows: 2024 is outside all of them.
	if _, err := aggregate(a, false); err != nil {
		t.Fatalf("aggregator without -since: %v", err)
	}
	for _, table := range []string{"actual", "load_history", "soc_history", "grid_history"} {
		if n := tableRows(t, a, table); n != 0 {
			t.Fatalf("%s has %d rows from the normal window, want 0", table, n)
		}
	}

	a.Since = start
	if _, err := aggregate(a, false); err != nil {
		t.Fatalf("aggregator -since: %v", err)
	}
	for _, table := range []string{"actual", "load_history", "soc_history", "grid_history"} {
		if n := tableRows(t, a, table); n != 4 {
			t.Fatalf("%s has %d rows, want the four half hours of 2024", table, n)
		}
	}

	var pv, load, grid, soc float64
	if err := a.DB.QueryRow(`SELECT pv_kw FROM actual LIMIT 1`).Scan(&pv); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.QueryRow(`SELECT kw FROM load_history LIMIT 1`).Scan(&load); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.QueryRow(`SELECT kw FROM grid_history LIMIT 1`).Scan(&grid); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.QueryRow(`SELECT pct FROM soc_history LIMIT 1`).Scan(&soc); err != nil {
		t.Fatal(err)
	}
	if pv != 1 || load != 0.4 || grid != -0.5 || soc != 55 {
		t.Fatalf("stored pv %v kW, load %v kW, grid %v kW, soc %v %%, want 1, 0.4, -0.5, 55", pv, load, grid, soc)
	}
}

// -since is aggregator only, and an invalid value is an error, not a zero
// time that silently falls back to the short windows.
func TestParseSince(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	got, err := parseSince("2024-03-01", "aggregator", loc)
	if err != nil || !got.Equal(time.Date(2024, 3, 1, 0, 0, 0, 0, loc)) {
		t.Fatalf("date = %v, %v; want midnight local", got, err)
	}
	at := time.Date(2024, 3, 1, 12, 30, 0, 0, time.UTC)
	if got, err := parseSince(at.Format(time.RFC3339), "aggregator", loc); err != nil || !got.Equal(at) {
		t.Fatalf("RFC3339 = %v, %v; want %v", got, err, at)
	}
	if got, err := parseSince("", "plan", loc); err != nil || !got.IsZero() {
		t.Fatalf("empty = %v, %v; want zero", got, err)
	}
	if _, err := parseSince("2024-03-01", "plan", loc); err == nil {
		t.Fatal("-since was accepted for plan")
	}
	if _, err := parseSince("yesterday", "aggregator", loc); err == nil {
		t.Fatal("a bad -since value was accepted")
	}
}
