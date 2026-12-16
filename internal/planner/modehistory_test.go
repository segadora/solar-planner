package planner

import (
	"context"
	"sync"
	"testing"
	"time"

	"solar-planner/internal/db"
	"solar-planner/internal/dbtest"
)

// twoProcessStores is two stores on separate connection pools to one
// database, standing for the web server and a cron command.
func twoProcessStores(t *testing.T) (*Store, *Store) {
	t.Helper()
	d1, url := dbtest.NewWithURL(t)
	d2, err := db.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d2.Close() })
	a, err := NewStore(d1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewStore(d2)
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func modeSpans(t *testing.T, st *Store) []ModeSpan {
	t.Helper()
	out, err := st.ModeHistory(time.Unix(0, 0), time.Unix(1<<40, 0))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func rec(t *testing.T, st *Store, at time.Time, m Mode, charging bool, src string) {
	t.Helper()
	class, label := ClassifyMode(m, charging)
	if err := st.RecordMode(at, m, class, label, src); err != nil {
		t.Fatal(err)
	}
}

func TestRecordModeExtendsSameClassAndSource(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	rec(t, st, t0, BatteryFirst, false, "plan")
	rec(t, st, t0.Add(time.Minute), BatteryFirst, false, "plan")
	rec(t, st, t0.Add(6*time.Minute), BatteryFirst, false, "plan") // 5 min after end: still extends
	got := modeSpans(t, st)
	if len(got) != 1 || !got[0].Start.Equal(t0) || !got[0].End.Equal(t0.Add(7*time.Minute)) || got[0].Class != "hold" {
		t.Fatalf("spans = %+v", got)
	}
}

func TestRecordModeClassChangeStartsNewRowAndTrims(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	rec(t, st, t0, LoadFirst, false, "plan")
	rec(t, st, t0.Add(time.Minute), LoadFirst, false, "plan")
	// Change while the previous span still reaches past the new start.
	rec(t, st, t0.Add(90*time.Second), GridFirst, false, "plan")
	got := modeSpans(t, st)
	if len(got) != 2 {
		t.Fatalf("spans = %+v", got)
	}
	if !got[0].End.Equal(t0.Add(90*time.Second)) || got[1].Class != "gridfirst" || !got[1].Start.Equal(got[0].End) {
		t.Fatalf("not trimmed: %+v", got)
	}
}

func TestRecordModeSourceChangeAndGapStartNewRows(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	rec(t, st, t0, BatteryFirst, true, "plan")
	rec(t, st, t0.Add(time.Minute), BatteryFirst, true, "manual")
	if n := len(modeSpans(t, st)); n != 2 {
		t.Fatalf("source change: %d spans, want 2", n)
	}
	rec(t, st, t0.Add(10*time.Minute), BatteryFirst, true, "manual") // gap 8 min
	got := modeSpans(t, st)
	if len(got) != 3 || got[2].Class != "batfirst" || got[2].Label != "Battery first · charge from grid" {
		t.Fatalf("gap: %+v", got)
	}
}

func TestRecordModePrunesOldRows(t *testing.T) {
	st := socTestStore(t)
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	rec(t, st, now.Add(-31*24*time.Hour), LoadFirst, false, "plan")
	rec(t, st, now.Add(-10*24*time.Hour), LoadFirst, false, "plan")
	rec(t, st, now, GridFirst, false, "plan")
	got := modeSpans(t, st)
	if len(got) != 2 || !got[0].Start.Equal(now.Add(-10*24*time.Hour)) {
		t.Fatalf("spans = %+v", got)
	}
}

func TestModeHistoryWindowOverlap(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	for i, h := range []int{0, 2, 4} {
		rec(t, st, t0.Add(time.Duration(h)*time.Hour), []Mode{LoadFirst, GridFirst, BatteryFirst}[i], false, "plan")
	}
	// Window starts inside the second span (10:00+2h, 1 min long) at its start and ends before the third.
	got, err := st.ModeHistory(t0.Add(2*time.Hour+30*time.Second), t0.Add(3*time.Hour))
	if err != nil || len(got) != 1 || got[0].Class != "gridfirst" {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Half-open: a window ending at a span's start excludes it.
	got, _ = st.ModeHistory(t0.Add(-time.Hour), t0)
	if len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestRecordModeConcurrentProcesses(t *testing.T) {
	a, b := twoProcessStores(t)
	stores := []*Store{a, b}
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	class, label := ClassifyMode(BatteryFirst, false)
	errs := make(chan error, 100)
	var wg sync.WaitGroup
	for i, st := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 50; n++ {
				errs <- st.RecordMode(t0.Add(time.Duration(n*2+i)*time.Minute), BatteryFirst, class, label, "plan")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	spans := modeSpans(t, stores[0])
	if len(spans) == 0 {
		t.Fatal("no spans recorded")
	}
	for i, sp := range spans {
		if !sp.End.After(sp.Start) {
			t.Fatalf("empty span %+v", sp)
		}
		if i > 0 && sp.Start.Before(spans[i-1].End) {
			t.Fatalf("spans overlap: %+v then %+v", spans[i-1], sp)
		}
	}
}

// A recording older than the latest span's start (two writers finishing out
// of order) is dropped instead of overlapping newer history.
func TestRecordModeDropsBackdatedRecording(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	rec(t, st, t0, LoadFirst, false, "plan")
	rec(t, st, t0.Add(10*time.Minute), GridFirst, false, "plan")
	rec(t, st, t0.Add(5*time.Minute), BatteryFirst, false, "guard") // backdated
	got := modeSpans(t, st)
	if len(got) != 2 || got[1].Class != "gridfirst" {
		t.Fatalf("spans = %+v", got)
	}
	assertNoOverlap(t, got)
}

// A new span trims every row still open past it, not only the latest one.
func TestRecordModeTrimsAllOverlappingRows(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	// Two rows that overlap each other and both run past t0+5m, as an older
	// writer could have left them.
	for _, r := range [][2]time.Duration{{0, 20 * time.Minute}, {2 * time.Minute, 10 * time.Minute}} {
		if _, err := st.db.Exec(`INSERT INTO mode_history (start, "end", mode, class, label, source)
			VALUES ($1, $2, 'Load first', 'loadfirst', 'Load first', 'plan')`,
			t0.Add(r[0]).Unix(), t0.Add(r[1]).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	rec(t, st, t0.Add(5*time.Minute), GridFirst, false, "manual")
	got := modeSpans(t, st)
	for _, s := range got[:len(got)-1] {
		if s.End.After(t0.Add(5 * time.Minute)) {
			t.Fatalf("row still open past the new span: %+v", got)
		}
	}
	if last := got[len(got)-1]; last.Class != "gridfirst" || !last.Start.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("spans = %+v", got)
	}
}

// A span that started at the same instant is replaced, not left empty.
func TestRecordModeReplacesSpanStartingAtSameInstant(t *testing.T) {
	st := socTestStore(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	rec(t, st, t0, LoadFirst, false, "plan")
	rec(t, st, t0, GridFirst, false, "manual")
	got := modeSpans(t, st)
	if len(got) != 1 || got[0].Class != "gridfirst" {
		t.Fatalf("spans = %+v", got)
	}
}

func assertNoOverlap(t *testing.T, spans []ModeSpan) {
	t.Helper()
	for i := 1; i < len(spans); i++ {
		if spans[i].Start.Before(spans[i-1].End) {
			t.Fatalf("spans overlap: %+v", spans)
		}
	}
}

// A deadline that expires inside the transaction must still roll it back:
// otherwise the lock stays held, later writes are invisible to the other
// process and every further recording waits for it.
func TestRecordModeTimeoutInsideTransactionRollsBack(t *testing.T) {
	a, b := twoProcessStores(t)
	oldTimeout, oldHook := modeRecordTimeout, afterModeBegin
	t.Cleanup(func() { modeRecordTimeout, afterModeBegin = oldTimeout, oldHook })
	modeRecordTimeout = 50 * time.Millisecond
	afterModeBegin = func() { time.Sleep(150 * time.Millisecond) }

	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	class, label := ClassifyMode(GridFirst, false)
	if err := a.RecordMode(t0, GridFirst, class, label, "plan"); err == nil {
		t.Fatal("expected the deadline to expire")
	}
	modeRecordTimeout, afterModeBegin = oldTimeout, oldHook
	// The other process can write (no lock left behind) ...
	rec(t, b, t0.Add(time.Minute), LoadFirst, false, "plan")
	// ... and the first one can start a new transaction whose result the
	// other one sees.
	rec(t, a, t0.Add(2*time.Minute), GridFirst, false, "manual")
	got := modeSpans(t, b)
	if len(got) != 2 || got[1].Class != "gridfirst" || got[1].Source != "manual" {
		t.Fatalf("spans seen by the other process = %+v", got)
	}
}

// While another process holds the lock, a recording gives up after
// modeRecordTimeout instead of queueing, and writes nothing.
func TestRecordModeGivesUpWhileAnotherProcessHoldsTheLock(t *testing.T) {
	a, b := twoProcessStores(t)
	old := modeRecordTimeout
	t.Cleanup(func() { modeRecordTimeout = old })
	modeRecordTimeout = 200 * time.Millisecond

	tx, err := b.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, modeLock); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	class, label := ClassifyMode(GridFirst, false)
	began := time.Now()
	if err := a.RecordMode(t0, GridFirst, class, label, "plan"); err == nil {
		t.Fatal("recorded while the other process held the lock")
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("waited %v for the lock", d)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	modeRecordTimeout = old
	rec(t, a, t0, GridFirst, false, "plan")
	if got := modeSpans(t, b); len(got) != 1 {
		t.Fatalf("spans = %+v", got)
	}
}
