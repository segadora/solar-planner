package recorder

import (
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func pvAt(i int) Reading {
	return Reading{At: t0.Add(time.Duration(i) * time.Millisecond), Values: map[string]float64{MetricPV: float64(i)}}
}

func storedPV(t *testing.T, st *Store) map[int64]bool {
	t.Helper()
	rows, err := st.Samples(MetricPV, t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, r := range rows {
		got[r.TS] = true
	}
	return got
}

// Rows added (and a trim) while a flush writes must not make the flush drop
// rows it did not write.
func TestFlushDropsExactlyWhatItWrote(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	w.maxPending = 10
	for i := 0; i < 8; i++ {
		w.Add(pvAt(i))
	}
	// While the first flush writes its 8 rows, 8 more arrive: 16 pending, so
	// the trim removes the 6 oldest — rows the flush is writing anyway.
	w.beforeWrite = func(samples, _, _ int) {
		if samples != 8 {
			t.Errorf("first flush took %d samples, want 8", samples)
		}
		w.beforeWrite = nil
		for i := 8; i < 16; i++ {
			w.Add(pvAt(i))
		}
	}
	flush(t, w, t0, false)
	flush(t, w, t0, false)

	got := storedPV(t, st)
	for i := 0; i < 16; i++ {
		if !got[t0.Add(time.Duration(i)*time.Millisecond).UnixMilli()] {
			t.Errorf("row %d is missing", i)
		}
	}
	if len(w.samples) != 0 {
		t.Errorf("%d rows still pending", len(w.samples))
	}
}

// A live_start row an earlier process wrote makes the flush's insert a no-op;
// the metric must still be marked started, or every flush would re-run it.
func TestFlushMarksAMetricWhoseLiveStartAlreadyExists(t *testing.T) {
	st := openStore(t)
	if _, err := st.db.Exec(`INSERT INTO metric (name) VALUES ($1)`, MetricPV); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := st.db.QueryRow(`SELECT id FROM metric WHERE name = $1`, MetricPV).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO live_start (metric_id, ts_ms) VALUES ($1, $2)`, id, t0.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	w := NewWriter(st, "fake", t0)
	w.Add(pvAt(0))
	flush(t, w, t0, false)
	if !w.started[MetricPV] {
		t.Fatal("the metric was not marked started although its live_start row exists")
	}
}

// With a trim that really loses rows, the survivors are the newest ones.
func TestTrimKeepsTheNewestRows(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	w.maxPending = 5
	for i := 0; i < 12; i++ {
		w.Add(pvAt(i))
	}
	flush(t, w, t0, true)
	got := storedPV(t, st)
	if len(got) != 5 {
		t.Fatalf("%d rows stored, want 5", len(got))
	}
	for i := 7; i < 12; i++ {
		if !got[t0.Add(time.Duration(i)*time.Millisecond).UnixMilli()] {
			t.Errorf("newest row %d lost", i)
		}
	}
}

// Run with -race: one goroutine adds a row every millisecond while flushes
// run against a slowed database. Everything added is written exactly once.
func TestConcurrentAddAndSlowFlush(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	var written atomic.Int64
	w.beforeWrite = func(samples, _, _ int) {
		written.Add(int64(samples))
		time.Sleep(15 * time.Millisecond)
	}
	var added atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tick.C:
				w.Add(pvAt(i))
				added.Add(1)
			}
		}
	}()
	for i := 0; i < 12; i++ {
		flush(t, w, t0, false)
		time.Sleep(3 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	flush(t, w, t0, true)

	if added.Load() < 50 {
		t.Fatalf("only %d rows were added; the test did not exercise anything", added.Load())
	}
	if written.Load() != added.Load() {
		t.Fatalf("%d rows written for %d added: a row was lost or written twice", written.Load(), added.Load())
	}
	if n := int64(len(storedPV(t, st))); n != added.Load() {
		t.Fatalf("%d rows stored, want %d", n, added.Load())
	}
}

func TestDropLogIsRateLimited(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	w.maxPending = 2
	for i := 0; i < 20; i++ {
		w.Add(pvAt(i))
	}
	// The first report went out and reset the counters; later drops within
	// the minute only accumulate.
	if w.droppedSamples == 0 || w.droppedSamples > 17 {
		t.Fatalf("droppedSamples = %d, want the drops since the first report", w.droppedSamples)
	}
	before := w.lastDropLog
	w.Add(pvAt(21))
	if !w.lastDropLog.Equal(before) {
		t.Error("a second report went out within the minute")
	}
	// The limit follows the clock the writer is given, not the wall clock: a
	// reading a minute later reports again.
	w.Add(Reading{At: t0.Add(61 * time.Second), Values: map[string]float64{MetricPV: 12345}})
	if !w.lastDropLog.Equal(t0.Add(61 * time.Second)) {
		t.Errorf("no report a minute later: last report at %v", w.lastDropLog)
	}
	w.mu.Lock()
	w.logDropsLocked(t0, true)
	w.mu.Unlock()
	if w.droppedSamples != 0 {
		t.Errorf("forced report left %d counted", w.droppedSamples)
	}
}

// minuteN is the n of the PV minute row starting at m.
func minuteN(t *testing.T, st *Store, m time.Time) (n int, ok bool) {
	t.Helper()
	id, known, err := st.lookupMetric(MetricPV)
	if err != nil || !known {
		return 0, false
	}
	err = st.db.QueryRow(`SELECT n FROM minute WHERE metric_id = $1 AND minute_ts = $2`, id, m.Unix()).Scan(&n)
	return n, err == nil
}

// secondsOfPV adds one reading a second for secs seconds from t0.
func secondsOfPV(w *Writer, secs int) {
	for i := 0; i < secs; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Second), Values: map[string]float64{MetricPV: 5}})
	}
}

// Two flushes at once must not both write the same pending rows: the minute
// upsert merges, so a second write of a minute row would double n.
func TestConcurrentFlushesWriteOnce(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	secondsOfPV(w, 30)
	var entered atomic.Int32
	release := make(chan struct{})
	w.beforeWrite = func(_, _, _ int) {
		if entered.Add(1) == 1 {
			<-release
		}
	}
	errs := make(chan error, 2)
	go func() { errs <- w.Flush(t0.Add(time.Minute), true) }()
	for entered.Load() < 1 {
		time.Sleep(time.Millisecond)
	}
	go func() { errs <- w.Flush(t0.Add(time.Minute), true) }()
	time.Sleep(50 * time.Millisecond)
	if got := entered.Load(); got != 1 {
		t.Fatalf("%d flushes are writing at once", got)
	}
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n, ok := minuteN(t, st, t0); !ok || n != 30 {
		t.Fatalf("minute row n = %d (found %v), want 30", n, ok)
	}
}

// A failed write keeps the rows pending; the next flush writes each exactly
// once, so the minute roll-up is not merged twice.
func TestFlushFailureThenRetryWritesOnce(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	secondsOfPV(w, 30)
	// Fail the minute insert, after the sample rows were written in the same
	// transaction: the whole transaction must roll back.
	for _, q := range []string{
		`CREATE FUNCTION no_minutes() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$`,
		`CREATE TRIGGER no_minutes BEFORE INSERT ON minute FOR EACH ROW EXECUTE FUNCTION no_minutes()`,
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(t0.Add(time.Minute), true); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("flush error = %v, want the failure", err)
	}
	if len(w.minutes) != 1 || len(w.samples) != 1 {
		t.Fatalf("pending after the failure: %d minutes, %d samples; want the rows kept", len(w.minutes), len(w.samples))
	}
	if countRows(t, st, "sample") != 0 || countRows(t, st, "minute") != 0 {
		t.Fatal("a failed flush left rows behind")
	}
	if _, err := st.db.Exec(`DROP TRIGGER no_minutes ON minute`); err != nil {
		t.Fatal(err)
	}
	flush(t, w, t0.Add(time.Minute), true)
	flush(t, w, t0.Add(2*time.Minute), true) // nothing pending: must not write again
	if n, ok := minuteN(t, st, t0); !ok || n != 30 {
		t.Fatalf("minute row n = %d (found %v), want 30", n, ok)
	}
	if got := countRows(t, st, "sample"); got != 1 {
		t.Fatalf("%d sample rows, want 1 (the value never changed)", got)
	}
	if len(w.minutes) != 0 || len(w.samples) != 0 {
		t.Errorf("still pending: %d minutes, %d samples", len(w.minutes), len(w.samples))
	}
}

// A restart inside a minute whose new run saw more seconds than the stored row
// lacks may only add the missing ones: 40 s at 20 plus 20 s of the new 50 is 30.
func TestWriterWeighsAMergeByTheSecondsItCanAdd(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "test", t0)
	w.Add(Reading{At: t0, Values: map[string]float64{MetricPV: 5}})
	flush(t, w, t0, true)

	id, _, err := st.lookupMetric(MetricPV)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE minute SET n = 40, mean = 20, min = 20, max = 20 WHERE metric_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	w2 := NewWriter(st, "test", t0)
	for i := 0; i < 60; i++ {
		w2.Add(Reading{At: t0.Add(time.Duration(i) * time.Second), Values: map[string]float64{MetricPV: 50}})
	}
	flush(t, w2, t0.Add(time.Minute), true)

	var n int
	var mean float64
	if err := st.db.QueryRow(`SELECT n, mean FROM minute WHERE metric_id = $1 AND minute_ts = $2`, id, t0.Unix()).Scan(&n, &mean); err != nil {
		t.Fatal(err)
	}
	if n != 60 || math.Abs(mean-30) > 1e-9 {
		t.Fatalf("merged minute = n %d mean %v, want 60/30", n, mean)
	}
}

// n is the seconds of a minute that had a value, so a merge never makes it
// more than 60 and a complete minute is left as it is.
func TestWriterCapsAndLeavesACompleteMinuteAlone(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "test", t0)
	w.Add(Reading{At: t0, Values: map[string]float64{MetricPV: 5}})
	flush(t, w, t0, true)

	id, _, err := st.lookupMetric(MetricPV)
	if err != nil {
		t.Fatal(err)
	}
	// The row a minute of 1 Hz readings would leave behind.
	if _, err := st.db.Exec(`UPDATE minute SET n = 60, mean = 5, min = 5, max = 5 WHERE metric_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	// A restart in the same minute adds another reading to it.
	w2 := NewWriter(st, "test", t0)
	w2.Add(Reading{At: t0, Values: map[string]float64{MetricPV: 99}})
	flush(t, w2, t0, true)

	var n int
	var mean, lo, hi float64
	if err := st.db.QueryRow(`SELECT n, mean, min, max FROM minute WHERE metric_id = $1`, id).Scan(&n, &mean, &lo, &hi); err != nil {
		t.Fatal(err)
	}
	if n != 60 || mean != 5 || lo != 5 || hi != 5 {
		t.Fatalf("a complete minute changed: n %d mean %v min %v max %v, want 60/5/5/5", n, mean, lo, hi)
	}
}
