package planner

import (
	"testing"
	"time"

	"solar-planner/internal/dbtest"
)

func socTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := NewStore(dbtest.New(t))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func socPct(t *testing.T, st *Store, at time.Time) float64 {
	t.Helper()
	pts, err := st.SOC(at.Add(-time.Minute), at)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 {
		t.Fatalf("SOC history at %s = %+v, want one point", at.Format(time.RFC3339), pts)
	}
	return pts[0].Pct
}

// A sampled level fills a half hour the device has not recorded, and never
// replaces one it has: the recorded period mean is always the better value.
func TestSaveSOCSampleNeverReplacesARecordedPoint(t *testing.T) {
	st := socTestStore(t)
	now := time.Date(2026, 11, 20, 20, 20, 0, 0, time.UTC)
	end := time.Date(2026, 11, 20, 20, 30, 0, 0, time.UTC)

	if err := st.SaveSOC([]SOCPoint{{PeriodEnd: end, Pct: 42}}, now); err != nil {
		t.Fatal(err)
	}
	stored, err := st.SaveSOCSample(SOCPoint{PeriodEnd: end, Pct: 11}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if stored {
		t.Fatal("the sample replaced a recorded point")
	}
	if got := socPct(t, st, end); got != 42 {
		t.Fatalf("recorded point = %v, want 42", got)
	}
	// The whole row is left alone, not just the value: a skipped sample must
	// not look like a fresh read.
	var fetched int64
	if err := st.db.QueryRow(`SELECT fetched_at FROM soc_history WHERE period_end = $1`, end.Unix()).Scan(&fetched); err != nil {
		t.Fatal(err)
	}
	if fetched != now.Unix() {
		t.Fatalf("fetched_at = %d, want the recorded %d", fetched, now.Unix())
	}

	// The other way round, the device's mean does replace an earlier sample:
	// it is the value the period actually had.
	next := end.Add(30 * time.Minute)
	if stored, err = st.SaveSOCSample(SOCPoint{PeriodEnd: next, Pct: 11}, now); err != nil || !stored {
		t.Fatalf("sample: stored %v, err %v; want stored", stored, err)
	}
	if err := st.SaveSOC([]SOCPoint{{PeriodEnd: next, Pct: 40}}, now); err != nil {
		t.Fatal(err)
	}
	if got := socPct(t, st, next); got != 40 {
		t.Fatalf("point after the recorded mean = %v, want 40", got)
	}
}

// fullToday reads today's measured history: a full half hour before
// midnight belongs to yesterday, one after it to today.
func TestFullTodayReadsTodaysHistory(t *testing.T) {
	store := socTestStore(t)
	svc := NewService(Config{Location: time.UTC}, store)
	now := time.Date(2026, 11, 28, 2, 52, 0, 0, time.UTC)
	midnight := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	if err := store.SaveSOC([]SOCPoint{
		{PeriodEnd: midnight, Pct: 100},                       // yesterday 23:30–00:00
		{PeriodEnd: midnight.Add(2 * time.Hour), Pct: 42},     // today
		{PeriodEnd: midnight.Add(150 * time.Minute), Pct: 48}, // today
	}, now); err != nil {
		t.Fatal(err)
	}
	if full, err := svc.fullToday(now, 48, true); err != nil || full {
		t.Fatalf("fullToday = %v, %v; yesterday's full charge must not count", full, err)
	}
	if full, err := svc.fullToday(now, 90, true); err != nil || full {
		t.Fatalf("fullToday at 90 %% now = %v, %v; want not full", full, err)
	}
	if full, err := svc.fullToday(now, 91, true); err != nil || !full {
		t.Fatalf("fullToday at 91 %% now = %v, %v; want full", full, err)
	}
	if full, err := svc.fullToday(now, 100, false); err != nil || full {
		t.Fatalf("fullToday with an unknown level = %v, %v; want not full", full, err)
	}
	if err := store.SaveSOC([]SOCPoint{{PeriodEnd: midnight.Add(90 * time.Minute), Pct: 97}}, now); err != nil {
		t.Fatal(err)
	}
	if full, err := svc.fullToday(now, 48, true); err != nil || !full {
		t.Fatalf("fullToday = %v, %v; today's 97 %% half hour counts", full, err)
	}
}
