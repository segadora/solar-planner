package app

import (
	"errors"
	"fmt"
	"solar-planner/internal/dbtest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/forecast"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// socInv is an inverter that answers one battery level (as the read shows
// it: a number, or something that is not a usable level) and counts the
// reads.
type socInv struct {
	value string
	hits  *int32
	err   error
}

func (f socInv) Set(string, string) error { return errors.New("read-only fake") }

func (f socInv) Status() (*solar.Status, error) {
	atomic.AddInt32(f.hits, 1)
	if f.err != nil {
		return nil, f.err
	}
	st := &solar.Status{SOC: f.value, Slots: map[int]solar.Slot{}, Values: map[string]string{}}
	st.SOCPercent, st.SOCKnown = solar.UsableSOC(f.value)
	return st, nil
}

// socInverter is an inverter reporting the battery level value; hits counts
// the reads.
func socInverter(value string) (socInv, *int32) {
	hits := new(int32)
	return socInv{value: value, hits: hits}, hits
}

// sampleTestApp builds an app for the sampler: it stores soc_history and reads
// an inverter; the history has no battery level.
func sampleTestApp(t *testing.T, soc string) (*App, *planner.Store, *int32) {
	t.Helper()
	a, st, hits, _ := actualsTestApp(t, soc, noSOCHistory)
	return a, st, hits
}

func noSOCHistory(time.Time, time.Time) ([]planner.SOCPoint, error) {
	return nil, fmt.Errorf("history %s: %w: unknown topic", solar.TopicSOC, solar.ErrNoHistory)
}

// actualsTestApp builds an app for the whole job: a planner whose SOC history
// answers with socErr (nil = a working history), a forecast with no upstream
// source and an inverter reporting the battery level soc.
func actualsTestApp(t *testing.T, soc string, socErr func(time.Time, time.Time) ([]planner.SOCPoint, error)) (*App, *planner.Store, *int32, *int32) {
	t.Helper()
	d := dbtest.New(t)
	st, err := planner.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	fstore, err := forecast.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	inv, hits := socInverter(soc)
	loads := new(int32)
	return &App{
		Location: time.UTC, DB: d,
		Planner: planner.NewService(planner.Config{
			LoadHistory: func(time.Time, time.Time) ([]planner.LoadPoint, error) {
				atomic.AddInt32(loads, 1)
				return nil, nil
			},
			SOCHistory: socErr,
		}, st),
		Forecast: forecast.NewService(forecast.Config{}, fstore),
		inv:      inv,
	}, st, hits, loads
}

// fixedClock pins the jobs' clock for the duration of a test.
func fixedClock(t *testing.T, now time.Time) {
	t.Helper()
	was := timeNow
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = was })
}

// A connection whose history has no battery level still feeds the measured
// curve: the level the app reads is stored as the half hour in progress.
func TestSampleSOCStoresTheHalfHourInProgress(t *testing.T) {
	a, st, _ := sampleTestApp(t, "11")
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)

	pct, stored, err := a.sampleSOC(now)
	if err != nil || !stored || pct != 11 {
		t.Fatalf("sample = %v (stored %v), want 11 stored", pct, stored)
	}

	pts, err := st.SOC(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	wantEnd := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC)
	if len(pts) != 1 || !pts[0].PeriodEnd.Equal(wantEnd) || pts[0].Pct != 11 {
		t.Fatalf("SOC history = %+v, want one point at %s with 11 %%", pts, wantEnd.Format(time.RFC3339))
	}
}

// The whole job, not just the sampler: a unit that records no battery level
// history must still complete, say so, and store the level it measured.
func TestFetchActualsStoresTheMeasuredSOCWhenHistoryHasNone(t *testing.T) {
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)
	fixedClock(t, now)
	a, st, _, _ := actualsTestApp(t, "11", noSOCHistory)

	msg, err := aggregate(a, false)
	if err != nil {
		t.Fatalf("aggregator failed: %v", err)
	}
	if !strings.Contains(msg, "records no battery level history") || !strings.Contains(msg, "stored the measured 11 %") {
		t.Fatalf("message = %q, want it to report the missing history and the stored level", msg)
	}

	end := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC)
	pts, err := st.SOC(end.Add(-time.Minute), end)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Pct != 11 {
		t.Fatalf("SOC history for the half hour = %+v, want the measured 11 %%", pts)
	}
}

// With a working history the completed half hour keeps the recorded mean: the
// sampler stores nothing over it. The half hour in progress is a different
// bucket — a recording never has a completed mean for one still running — so
// it gets the one sample, which is what keeps the measured curve reaching now.
func TestFetchActualsLeavesAWorkingHistoryAlone(t *testing.T) {
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)
	fixedClock(t, now)
	a, st, hits, _ := actualsTestApp(t, "11", func(_ time.Time, _ time.Time) ([]planner.SOCPoint, error) {
		// The last complete half hour is what a healthy recording always
		// has (timeNow, the clock the jobs and the sampler share).
		return []planner.SOCPoint{{PeriodEnd: timeNow().Truncate(30 * time.Minute), Pct: 42}}, nil
	})

	msg, err := aggregate(a, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(msg, "PV, load and grid up to date; the half hour in progress has no recorded level yet") {
		t.Fatalf("message = %q, want the summary with the in-progress sample", msg)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("the inverter was read %d times, want the sample's one read", got)
	}
	pts, err := st.SOC(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	completed := time.Date(2026, 11, 20, 20, 0, 0, 0, time.UTC)
	inProgress := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC)
	if len(pts) != 2 || pts[0].PeriodEnd.Unix() != completed.Unix() || pts[0].Pct != 42 ||
		pts[1].PeriodEnd.Unix() != inProgress.Unix() || pts[1].Pct != 11 {
		t.Fatalf("SOC history = %+v, want the recorded 42 %% at %s and the sampled 11 %% at %s",
			pts, completed.Format(time.RFC3339), inProgress.Format(time.RFC3339))
	}
}

// The recorder has battery-level rows, but the inverter reports the level so
// sparsely that every half-hour bucket falls below the coverage rule: the
// sync succeeds and stores nothing, which must not freeze the measured curve
// (that is how it stopped on the Overview chart). The job then fills the
// level from the read the control path uses, and says so.
func TestFetchActualsSamplesWhenTheLevelBucketsAreTooSparse(t *testing.T) {
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)
	fixedClock(t, now)
	a, st, hits, _ := actualsTestApp(t, "11", func(time.Time, time.Time) ([]planner.SOCPoint, error) {
		return nil, nil // rows exist for the topic, but no bucket averages
	})

	msg, err := aggregate(a, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "the half hour in progress has no recorded level yet") || !strings.Contains(msg, "stored the measured 11 %") {
		t.Fatalf("message = %q, want it to report the sparse history and the stored level", msg)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("the inverter was read %d times, want the sample's one read", got)
	}
	end := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC)
	pts, err := st.SOC(end.Add(-time.Minute), end)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Pct != 11 {
		t.Fatalf("SOC history for the half hour = %+v, want the measured 11 %%", pts)
	}
}

// A history that breaks is not the expected "this unit records none": it must
// still fail the job.
func TestFetchActualsFailsOnABrokenSOCHistory(t *testing.T) {
	fixedClock(t, time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC))
	a, _, _, _ := actualsTestApp(t, "11", func(time.Time, time.Time) ([]planner.SOCPoint, error) {
		return nil, errors.New("history total/battery_state_of_charge: HTTP 500: boom")
	})

	if _, err := aggregate(a, false); err == nil || !strings.Contains(err.Error(), "soc:") {
		t.Fatalf("err = %v, want the SOC failure", err)
	}
}

// The whole job, run across two half hours: each half hour in progress gets
// its own sample. This is the alternating-hole bug: a gate that asked about
// the just-completed half hour while the sampler fills the one running made
// every second half hour go without a point (the recorded curve only had the
// hours, never the half hours).
func TestFetchActualsSamplesEveryHalfHourInProgress(t *testing.T) {
	a, st, hits, _ := actualsTestApp(t, "11", func(time.Time, time.Time) ([]planner.SOCPoint, error) {
		return nil, nil // buckets too sparse to average: the sampler is the source
	})
	start := time.Date(2026, 11, 20, 20, 7, 0, 0, time.UTC)
	fixedClock(t, start)

	// Four runs across two half hours: 20:07 and 20:22 see the half hour
	// ending 20:30, 20:37 and 20:52 the one ending 21:00.
	for _, min := range []int{7, 22, 37, 52} {
		fixedClock(t, time.Date(2026, 11, 20, 20, min, 0, 0, time.UTC))
		if _, err := aggregate(a, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(hits); got != 2 {
		t.Fatalf("the inverter was read %d times, want one read per stored half hour", got)
	}
	pts, err := st.SOC(start.Add(-time.Hour), start.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		end time.Time
		pct float64
	}{
		{time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC), 11},
		{time.Date(2026, 11, 20, 21, 0, 0, 0, time.UTC), 11},
	}
	if len(pts) != len(want) {
		t.Fatalf("SOC history = %+v, want one point per half hour in progress", pts)
	}
	for i, w := range want {
		if pts[i].PeriodEnd.Unix() != w.end.Unix() || pts[i].Pct != w.pct {
			t.Fatalf("point %d = %s %.0f %%, want %s %.0f %%", i,
				pts[i].PeriodEnd.Format(time.RFC3339), pts[i].Pct, w.end.Format(time.RFC3339), w.pct)
		}
	}
}

// A half hour that already has a recorded point is left alone, and asking for
// a sample then costs no inverter read.
func TestSampleSOCLeavesARecordedHalfHourAlone(t *testing.T) {
	a, st, hits := sampleTestApp(t, "11")
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)
	end := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC)
	if err := st.SaveSOC([]planner.SOCPoint{{PeriodEnd: end, Pct: 42}}, now); err != nil {
		t.Fatal(err)
	}
	before := atomic.LoadInt32(hits)

	pct, stored, err := a.sampleSOC(now)

	if err != nil || stored || pct != 0 {
		t.Fatalf("sample = %v (stored %v), want nothing", pct, stored)
	}
	if got := atomic.LoadInt32(hits); got != before {
		t.Fatalf("the inverter was read %d times for nothing", got-before)
	}
	pts, err := st.SOC(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Pct != 42 {
		t.Fatalf("SOC history = %+v, want the recorded 42", pts)
	}
}

// An unreadable or impossible level writes nothing at all: an invented point
// would be worse than a gap in the curve.
func TestSampleSOCSkipsAnUnreadableLevel(t *testing.T) {
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)
	for _, v := range []string{`null`, "250", "-3", "NaN"} {
		a, st, _ := sampleTestApp(t, v)
		if pct, stored, err := a.sampleSOC(now); err == nil || stored || pct != 0 {
			t.Fatalf("%s: sample = %v (stored %v, err %v), want an error and nothing stored", v, pct, stored, err)
		}
		pts, err := st.SOC(now.Add(-time.Hour), now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if len(pts) != 0 {
			t.Fatalf("%s: SOC history = %+v, want nothing", v, pts)
		}
	}
}

// A broken SOC history must not take the rest of the job down with it: PV,
// load and grid still sync, and the failure is still reported.
func TestFetchActualsKeepsSyncingWhenSOCHistoryBreaks(t *testing.T) {
	fixedClock(t, time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC))
	a, _, hits, loads := actualsTestApp(t, "11", func(time.Time, time.Time) ([]planner.SOCPoint, error) {
		return nil, errors.New("history total/battery_state_of_charge: HTTP 500: boom")
	})

	_, err := aggregate(a, false)
	if err == nil || !strings.Contains(err.Error(), "soc:") {
		t.Fatalf("err = %v, want the SOC failure", err)
	}
	if got := atomic.LoadInt32(loads); got == 0 {
		t.Fatal("the load sync was skipped after the SOC failure")
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Fatalf("the inverter was read %d times for a history that is not the expected 404", got)
	}
}

// A level the job cannot read must be reported: a measured curve that stops
// being recorded is not a healthy job.
func TestFetchActualsReportsASampleItCouldNotRead(t *testing.T) {
	fixedClock(t, time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC))
	a, _, _, _ := actualsTestApp(t, "11", noSOCHistory)
	a.inv = socInv{hits: new(int32), err: errors.New("modbus: i/o timeout")}

	_, err := aggregate(a, false)
	if err == nil || !strings.Contains(err.Error(), "soc sample:") {
		t.Fatalf("err = %v, want the unreadable level reported", err)
	}
}

// An empty window is an empty window: a healthy history can have no points in
// it, and saying "this topic has no history" then would write samples into a
// history that works. Only ErrNoHistory means that.
func TestSOCPointsLeavesAnEmptyWindowAlone(t *testing.T) {
	to := time.Date(2026, 11, 20, 21, 0, 0, 0, time.UTC)
	pts, err := socPoints(nil, to)
	if err != nil {
		t.Fatalf("err = %v, want no error for an empty window", err)
	}
	if len(pts) != 0 {
		t.Fatalf("points = %+v, want none", pts)
	}

	pts, err = socPoints([]solar.HistoryPoint{
		{Start: to.Add(-time.Hour), Value: 11},
		{Start: to.Add(-30 * time.Minute), Value: 12},
		{Start: to, Value: 13}, // the bucket in progress is not stored yet
	}, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 || pts[0].Pct != 11 || pts[1].Pct != 12 || !pts[1].PeriodEnd.Equal(to) {
		t.Fatalf("points = %+v, want two buckets ending at %s", pts, to.Format(time.RFC3339))
	}
}

// Two runs inside one half hour store one point, and a run at exactly the
// boundary samples the half hour it starts.
func TestSampleSOCStoresOnePointPerHalfHour(t *testing.T) {
	a, st, _ := sampleTestApp(t, "11")
	now := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC) // the boundary itself

	pct, stored, err := a.sampleSOC(now)
	if err != nil || !stored || pct != 11 {
		t.Fatalf("sample = %v (stored %v, err %v), want 11 stored", pct, stored, err)
	}
	end := time.Date(2026, 11, 20, 21, 0, 0, 0, time.UTC)
	pts, err := st.SOC(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || !pts[0].PeriodEnd.Equal(end) {
		t.Fatalf("SOC history = %+v, want one point at %s", pts, end.Format(time.RFC3339))
	}

	if _, stored, err := a.sampleSOC(now.Add(5 * time.Minute)); err != nil || stored {
		t.Fatalf("second run in the same half hour: stored %v, err %v", stored, err)
	}
}

// A row in the future (a clock that was wrong, a container with a bad RTC)
// must not stall the sampler: the check is about this half hour, not the
// table's newest row.
func TestSampleSOCIsNotStalledByAFutureRow(t *testing.T) {
	a, st, _ := sampleTestApp(t, "11")
	now := time.Date(2026, 11, 20, 20, 22, 0, 0, time.UTC)
	if err := st.SaveSOC([]planner.SOCPoint{{PeriodEnd: now.Add(24 * time.Hour), Pct: 50}}, now); err != nil {
		t.Fatal(err)
	}

	pct, stored, err := a.sampleSOC(now)
	if err != nil || !stored || pct != 11 {
		t.Fatalf("sample = %v (stored %v, err %v), want the measured 11 stored", pct, stored, err)
	}
}
