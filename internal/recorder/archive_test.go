package recorder

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

// archiveRow reads a metric-hour's archive row.
func archiveRow(t *testing.T, st *Store, metric string, hour time.Time) (n int, blob []Sample, ok bool) {
	t.Helper()
	id, known, err := st.lookupMetric(metric)
	if err != nil || !known {
		t.Fatalf("metric %s: %v %v", metric, known, err)
	}
	var codec string
	var data []byte
	err = st.db.QueryRow(`SELECT codec, n, data FROM archive WHERE metric_id = $1 AND hour_ts = $2`, id, hour.Unix()).Scan(&codec, &n, &data)
	if err != nil {
		return 0, nil, false
	}
	rows, err := DecodeSamples(codec, hour.UnixMilli(), data)
	if err != nil {
		t.Fatal(err)
	}
	return n, rows, true
}

// insertSample adds a row straight into sample, the way a late flush would.
func insertSample(t *testing.T, st *Store, metric string, ts time.Time, v float64) {
	t.Helper()
	id, _, err := st.lookupMetric(metric)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO sample (metric_id, ts_ms, value) VALUES ($1, $2, $3)
		ON CONFLICT (metric_id, ts_ms) DO UPDATE SET value = EXCLUDED.value`, id, ts.UnixMilli(), v); err != nil {
		t.Fatal(err)
	}
}

func containsTS(rows []Sample, ts time.Time) bool {
	for _, r := range rows {
		if r.TS == ts.UnixMilli() {
			return true
		}
	}
	return false
}

// A row that lands in an hour that is already archived is picked up by the
// next pass, and pruning keeps it.
func TestArchiveHealsALateRow(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3) // 12:00-15:00, one row a minute
	now := t0.Add(3*time.Hour + 30*time.Minute)
	if r, err := st.Archive(now); err != nil || r.Hours != 2 {
		t.Fatalf("first pass = %+v, %v", r, err)
	}
	if n, _, ok := archiveRow(t, st, MetricPV, t0); !ok || n != 60 {
		t.Fatalf("hour 12 archived with n = %d (ok %v), want 60", n, ok)
	}

	late := t0.Add(30 * time.Second)
	insertSample(t, st, MetricPV, late, 999)
	r, err := st.Archive(now)
	if err != nil || r.Hours != 1 {
		t.Fatalf("pass after a late row = %+v, %v; want that one hour re-encoded", r, err)
	}
	n, rows, _ := archiveRow(t, st, MetricPV, t0)
	if n != 61 || len(rows) != 61 || !containsTS(rows, late) {
		t.Fatalf("hour 12 after the late row: n %d, %d rows, has late row %v", n, len(rows), containsTS(rows, late))
	}

	// Nothing changed since: no churn.
	if r, err := st.Archive(now); err != nil || r.Hours != 0 {
		t.Fatalf("pass with no change wrote %+v, %v", r, err)
	}

	// Pruning keeps every row, the late one included.
	want, err := st.Samples(MetricPV, t0, t0.Add(3*time.Hour))
	if err != nil || len(want) != 181 {
		t.Fatalf("before prune: %d rows, %v", len(want), err)
	}
	if _, err := st.Prune(now.AddDate(0, 0, 30), Retention{RecentDays: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Samples(MetricPV, t0, t0.Add(3*time.Hour))
	if err != nil || len(got) != len(want) || !containsTS(got, late) {
		t.Fatalf("after prune: %d rows (late row %v), want %d", len(got), containsTS(got, late), len(want))
	}
}

// Prune must not delete an hour whose archive does not hold all of its rows.
func TestPruneWaitsForTheArchiveToCatchUp(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 2)
	now := t0.Add(5 * time.Hour)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	insertSample(t, st, MetricPV, t0.Add(10*time.Second), 5) // archived hour, row not in the blob
	far := now.AddDate(0, 0, 30)
	res, err := st.Prune(far, Retention{RecentDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Hour 13 was archived whole and goes; hour 12 has a row the blob lacks.
	if res.Samples != 60 {
		t.Fatalf("pruned %d samples, want only hour 13's 60", res.Samples)
	}
	if n := countRows(t, st, "sample"); n != 61 {
		t.Fatalf("%d sample rows left, want hour 12's 61", n)
	}
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	if res, err = st.Prune(far, Retention{RecentDays: 1}); err != nil || res.Samples != 61 {
		t.Fatalf("prune after the archive caught up = %+v, %v", res, err)
	}
}

// A late row in an hour that was already archived AND pruned must neither
// shrink the archive nor stay in sample forever.
func TestLateRowInAPrunedHour(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 2)
	far := t0.AddDate(0, 0, 30)
	if _, err := st.Archive(far); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Prune(far, Retention{RecentDays: 1}); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, st, "sample"); n != 0 {
		t.Fatalf("%d samples left after prune", n)
	}
	late := t0.Add(15 * time.Second)
	insertSample(t, st, MetricPV, late, 42)

	if r, err := st.Archive(far); err != nil || r.Hours != 1 {
		t.Fatalf("pass = %+v, %v", r, err)
	}
	n, rows, _ := archiveRow(t, st, MetricPV, t0)
	if n != 61 || len(rows) != 61 || !containsTS(rows, late) || !containsTS(rows, t0) {
		t.Fatalf("archive lost rows: n %d, %d rows", n, len(rows))
	}
	if r, err := st.Archive(far); err != nil || r.Hours != 0 {
		t.Fatalf("second pass rewrote the hour: %+v, %v", r, err)
	}
	if res, err := st.Prune(far, Retention{RecentDays: 1}); err != nil || res.Samples != 1 {
		t.Fatalf("prune = %+v, %v; want the late row gone", res, err)
	}
	got, err := st.Samples(MetricPV, t0, t0.Add(2*time.Hour))
	if err != nil || len(got) != 121 {
		t.Fatalf("%d rows, %v; want 121", len(got), err)
	}
}

func TestRawArchiveHealsALateBlock(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	for i := 0; i < 5; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Minute), Raw: []RawBlock{{Name: "regs", Data: []byte{byte(i)}}}})
	}
	flush(t, w, t0.Add(time.Hour), true)
	far := t0.AddDate(0, 0, 30)
	if r, err := st.Archive(far); err != nil || r.RawHours != 1 {
		t.Fatalf("first pass = %+v, %v", r, err)
	}
	if _, err := st.db.Exec(`INSERT INTO raw_block (name, ts_ms, data) VALUES ('regs', $1, '\xff'::bytea)`, t0.Add(10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// The hour is not pruned until the archive holds all of it.
	if res, err := st.Prune(far, Retention{RecentDays: 1}); err != nil || res.RawBlocks != 0 {
		t.Fatalf("prune = %+v, %v; want nothing deleted", res, err)
	}
	if r, err := st.Archive(far); err != nil || r.RawHours != 1 {
		t.Fatalf("pass after the late block = %+v, %v", r, err)
	}
	var n int
	var codec string
	var data []byte
	if err := st.db.QueryRow(`SELECT codec, n, data FROM raw_archive WHERE name = 'regs'`).Scan(&codec, &n, &data); err != nil || n != 6 {
		t.Fatalf("n = %d, %v; want 6", n, err)
	}
	if rows, err := DecodeRaw(codec, t0.UnixMilli(), data); err != nil || len(rows) != 6 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	if r, err := st.Archive(far); err != nil || r.RawHours != 0 {
		t.Fatalf("no-change pass wrote %+v, %v", r, err)
	}
	if res, err := st.Prune(far, Retention{RecentDays: 1}); err != nil || res.RawBlocks != 6 {
		t.Fatalf("prune = %+v, %v; want all 6", res, err)
	}
}

func TestDecodeRefusesImplausibleRowCounts(t *testing.T) {
	huge := binary.AppendUvarint(nil, maxHourRows+1)
	blob, err := deflate(huge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSamples(CodecSamples, 0, blob); err == nil || !strings.Contains(err.Error(), "plausible") {
		t.Errorf("DecodeSamples: %v", err)
	}
	if _, err := DecodeRaw(CodecRaw, 0, blob); err == nil || !strings.Contains(err.Error(), "plausible") {
		t.Errorf("DecodeRaw: %v", err)
	}
}

// A late write that replaces the value at an archived timestamp (same row
// count) is re-encoded, and pruning afterwards keeps the new value.
func TestArchiveHealsAReplacedValue(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3)
	now := t0.Add(3*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(5 * time.Minute) // written by writeHours with value 5
	insertSample(t, st, MetricPV, at, 777)

	// Prune must not drop the hour while the blob holds the old value.
	far := now.AddDate(0, 0, 30)
	if res, err := st.Prune(far, Retention{RecentDays: 1}); err != nil || res.Samples != 60 {
		t.Fatalf("prune with a differing value = %+v, %v; want only hour 13's 60 rows", res, err)
	}
	r, err := st.Archive(now)
	if err != nil || r.Hours != 1 {
		t.Fatalf("pass after the replaced value = %+v, %v; want one hour re-encoded", r, err)
	}
	n, rows, _ := archiveRow(t, st, MetricPV, t0)
	if n != 60 || len(rows) != 60 {
		t.Fatalf("n %d, %d rows; want 60 (replaced, not added)", n, len(rows))
	}
	for _, s := range rows {
		if s.TS == at.UnixMilli() && s.Value != 777 {
			t.Fatalf("archive kept the old value %v", s.Value)
		}
	}
	if r, err := st.Archive(now); err != nil || r.Hours != 0 {
		t.Fatalf("no-change pass wrote %+v, %v", r, err)
	}
	if _, err := st.Prune(far, Retention{RecentDays: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Samples(MetricPV, t0, t0.Add(time.Hour))
	if err != nil || len(got) != 60 {
		t.Fatalf("%d rows, %v", len(got), err)
	}
	for _, s := range got {
		if s.TS == at.UnixMilli() && s.Value != 777 {
			t.Fatalf("after prune the value is %v, want 777", s.Value)
		}
	}
}

func TestRawArchiveHealsAReplacedBlock(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	for i := 0; i < 3; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Minute), Raw: []RawBlock{{Name: "regs", Data: []byte{byte(i)}}}})
	}
	flush(t, w, t0.Add(time.Hour), true)
	far := t0.AddDate(0, 0, 30)
	if _, err := st.Archive(far); err != nil {
		t.Fatal(err)
	}
	ts := t0.Add(time.Minute).UnixMilli()
	if _, err := st.db.Exec(`INSERT INTO raw_block (name, ts_ms, data) VALUES ('regs', $1, '\xee'::bytea)
		ON CONFLICT (name, ts_ms) DO UPDATE SET data = EXCLUDED.data`, ts); err != nil {
		t.Fatal(err)
	}
	if res, err := st.Prune(far, Retention{RecentDays: 1}); err != nil || res.RawBlocks != 0 {
		t.Fatalf("prune with a differing block = %+v, %v", res, err)
	}
	if r, err := st.Archive(far); err != nil || r.RawHours != 1 {
		t.Fatalf("pass = %+v, %v", r, err)
	}
	var codec string
	var n int
	var data []byte
	if err := st.db.QueryRow(`SELECT codec, n, data FROM raw_archive WHERE name = 'regs'`).Scan(&codec, &n, &data); err != nil || n != 3 {
		t.Fatalf("n = %d, %v", n, err)
	}
	rows, err := DecodeRaw(codec, t0.UnixMilli(), data)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.TS == ts && string(r.Data) != "\xee" {
			t.Fatalf("archive kept the old block %x", r.Data)
		}
	}
	if res, err := st.Prune(far, Retention{RecentDays: 1}); err != nil || res.RawBlocks != 3 {
		t.Fatalf("prune = %+v, %v", res, err)
	}
}

// The seam between the tiers: the oldest sample row sits in the middle of the
// window (the earlier rows were pruned), so the hours before it come from the
// archive, in order, with one row per timestamp, and where the two overlap the
// sample row wins.
func TestSamplesAcrossTheSampleArchiveSeam(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 4) // 12:00-15:59, a row a minute, value = minute index
	now := t0.Add(4*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil { // hours 12, 13 and 14
		t.Fatal(err)
	}
	seam := t0.Add(2*time.Hour + 30*time.Minute) // 14:30, in the middle of an archived hour
	if _, err := st.db.Exec(`DELETE FROM sample WHERE ts_ms < $1`, seam.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// A row the sample tier holds in the overlap with a value the archive
	// does not have: the sample row wins.
	if _, err := st.db.Exec(`UPDATE sample SET value = 9999 WHERE ts_ms = $1`, t0.Add(2*time.Hour+45*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	from := t0.Add(30 * time.Minute) // 12:30
	rows, err := st.Samples(MetricPV, from, t0.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 210 { // 12:30 .. 15:59
		t.Fatalf("%d rows, want 210", len(rows))
	}
	for i, r := range rows {
		wantTS := from.Add(time.Duration(i) * time.Minute).UnixMilli()
		if r.TS != wantTS {
			t.Fatalf("row %d at %d, want %d (out of order, a gap or a duplicate)", i, r.TS, wantTS)
		}
		want := float64(30 + i)
		if r.TS == t0.Add(2*time.Hour+45*time.Minute).UnixMilli() {
			want = 9999
		}
		if r.Value != want {
			t.Fatalf("row %d value %v, want %v", i, r.Value, want)
		}
	}
}

// A pass normally re-reads only the hours since the previous one: a row that
// lands far behind that watermark is not seen until the daily full
// reconciliation. Until then pruning keeps the hour, because its archive does
// not hold every row of it.
func TestArchiveWatermarkAndTheDailyFullScan(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 4) // 12:00-15:59, one row a minute
	now := t0.Add(4*time.Hour + 30*time.Minute)
	if r, err := st.Archive(now); err != nil || r.Hours != 3 {
		t.Fatalf("first pass = %+v, %v", r, err)
	}

	// A row in the oldest archived hour, behind the watermark's overlap.
	late := t0.Add(30 * time.Second)
	insertSample(t, st, MetricPV, late, 999)
	if r, err := st.Archive(now); err != nil || r.Hours != 0 {
		t.Fatalf("pass inside the window = %+v, %v; want the old hour skipped", r, err)
	}
	if n, rows, _ := archiveRow(t, st, MetricPV, t0); n != 60 || containsTS(rows, late) {
		t.Fatalf("old hour touched by the short pass: n %d, has late row %v", n, containsTS(rows, late))
	}
	// ... and the row is still in sample, so pruning cannot drop it unseen.
	if _, err := st.Prune(now.AddDate(0, 0, 30), Retention{RecentDays: 1}); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sample WHERE ts_ms = $1`, late.UnixMilli()).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Fatalf("the late row was pruned before its hour was archived")
	}

	// The daily full reconciliation is what picks it up.
	if _, err := st.Archive(now.Add(archiveFullScanEvery + time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, rows, _ := archiveRow(t, st, MetricPV, t0); n != 61 || !containsTS(rows, late) {
		t.Fatalf("full pass: n %d, has late row %v; want the late row archived", n, containsTS(rows, late))
	}
}

// A corrupt archive blob stops the pass, and Maintain must not prune on top of
// an archive it could not read: the samples are the only copy of those hours.
func TestMaintainDoesNotPruneAfterAFailedArchive(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 2)
	samples := countRows(t, st, "sample")
	id, _, err := st.lookupMetric(MetricPV)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO archive (metric_id, hour_ts, codec, n, data) VALUES ($1, $2, 'gone', 1, $3)
		ON CONFLICT (metric_id, hour_ts) DO UPDATE SET codec = EXCLUDED.codec, n = EXCLUDED.n, data = EXCLUDED.data`,
		id, t0.Unix(), []byte{1}); err != nil {
		t.Fatal(err)
	}
	now := t0.AddDate(0, 0, 40) // far past the default retention
	(&Recorder{Store: st}).Maintain(now)
	if got := countRows(t, st, "sample"); got != samples {
		t.Fatalf("a failed archive pruned samples: %d rows, want %d", got, samples)
	}
}

// A clock that steps forward and is then corrected must not stop archiving:
// the watermark and the full-scan time would both sit in the future.
func TestArchiveRecoversFromACorrectedClock(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 1) // 12:00-12:59
	jumped := t0.Add(48 * time.Hour)
	insertSample(t, st, MetricPV, jumped.Add(-2*time.Hour), 5) // a row at the jumped time
	if _, err := st.Archive(jumped); err != nil {
		t.Fatal(err)
	}
	// The clock comes back and a row arrives at real time.
	late := t0.Add(90 * time.Minute)
	insertSample(t, st, MetricPV, late, 7)
	now := t0.Add(3 * time.Hour)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := archiveRow(t, st, MetricPV, t0.Add(time.Hour)); !ok {
		t.Fatal("the hour written after the clock correction was never archived")
	}
}

// stepCtx reports nil for its first n Err calls and then context.Canceled, so
// the between-hours check inside a pass can be exercised without an injection
// point in the store.
type stepCtx struct {
	context.Context
	left int
}

func (c *stepCtx) Err() error {
	if c.left <= 0 {
		return context.Canceled
	}
	c.left--
	return nil
}

// The pass checks ctx between hours, not only before it starts: a shutdown
// landing inside a pass must not wait for the rest of it (the flush needs the
// store's one connection and Docker's grace period is short).
func TestArchiveStopsBetweenHours(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 5)                    // 12:00-16:59
	now := t0.Add(5*time.Hour + 30*time.Minute) // four hours qualify

	// The pass makes two checks before the first hour's work: the per-metric
	// loop and the hour loop's own. Naming the constant here makes a new early
	// check show up as a test change instead of silently shifting what this
	// proves.
	const checksBeforeFirstHour = 2
	ctx := &stepCtx{Context: context.Background(), left: checksBeforeFirstHour}
	res, err := st.ArchiveContext(ctx, now)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ArchiveContext = %+v, %v; want context.Canceled", res, err)
	}
	if res.Hours != 1 {
		t.Fatalf("archived %d hours before stopping, want 1", res.Hours)
	}
	if n := countRows(t, st, "sample"); n == 0 {
		t.Fatal("a cancelled pass removed the samples")
	}

	// The next pass finishes the job: an interrupted pass advanced nothing it
	// did not write.
	res, err = st.ArchiveContext(context.Background(), now)
	if err != nil || res.Hours != 3 {
		t.Fatalf("the follow-up pass = %+v, %v; want the other three hours", res, err)
	}
	if n := countRows(t, st, "archive"); n != 4 {
		t.Fatalf("archive holds %d hours after both passes, want 4", n)
	}
}
