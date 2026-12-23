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

// The battery counts as charged from its level now or a stored half hour since
// the full charge started; being full earlier in the night doesn't count.
func TestFullyChargedReadsTheHistorySinceTheStart(t *testing.T) {
	store := socTestStore(t)
	svc := NewService(Config{Location: time.UTC}, store)
	st := DefaultSettings()
	st.FullCharge = true
	now := time.Date(2026, 11, 28, 7, 40, 0, 0, time.UTC)
	check := func(what string, soc float64, known, want bool) {
		t.Helper()
		if got, err := svc.fullyCharged(st, now, soc, known); err != nil || got != want {
			t.Fatalf("%s: %v, %v; want %v", what, got, err, want)
		}
	}
	at := func(h, m int, pct float64) {
		t.Helper()
		if err := store.SaveSOC([]SOCPoint{{PeriodEnd: time.Date(2026, 11, 28, h, m, 0, 0, time.UTC), Pct: pct}}, now); err != nil {
			t.Fatal(err)
		}
	}
	at(4, 0, 100) // 03:30–04:00
	at(5, 0, 70)
	check("full only before the start", 85, true, false)
	check("full now", 98, true, true)
	check("unknown level", 100, false, false)
	at(6, 30, 99.6)
	check("full at 06:00", 85, true, true)
	st.FullCharge = false
	check("switched off", 100, true, false)
}
