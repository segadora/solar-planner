package recorder

import (
	"context"
	"errors"
	"math"
	"net/url"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/db"
	"solar-planner/internal/dbtest"
	"solar-planner/internal/solar"
)

// openStore is a Store over a fresh, migrated test database.
func openStore(t *testing.T) *Store {
	t.Helper()
	return New(dbtest.New(t))
}

var t0 = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

func TestCodecRoundTrip(t *testing.T) {
	hour := t0.UnixMilli()
	rows := []Sample{{hour + 1000, 12.5}, {hour + 2000, 12.5}, {hour + 61_000, -300}, {hour + 3_599_000, 0}}
	blob, err := EncodeSamples(hour, rows)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSamples(CodecSamples, hour, blob)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rows) {
		t.Fatalf("got %d rows, want %d", len(got), len(rows))
	}
	for i := range rows {
		if got[i] != rows[i] {
			t.Errorf("row %d = %v, want %v", i, got[i], rows[i])
		}
	}
}

func TestCodecEmptyHourAndNonFinite(t *testing.T) {
	blob, err := EncodeSamples(t0.UnixMilli(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSamples(CodecSamples, t0.UnixMilli(), blob)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty hour: %v, %v", got, err)
	}
	if _, err := EncodeSamples(t0.UnixMilli(), []Sample{{t0.UnixMilli(), math.NaN()}}); err == nil {
		t.Error("NaN was encoded")
	}
	if _, err := DecodeSamples("nope", 0, blob); err == nil {
		t.Error("unknown codec decoded")
	}
	if _, err := DecodeSamples(CodecSamples, 0, []byte("garbage")); err == nil {
		t.Error("garbage decoded")
	}
}

func TestRawCodecRoundTrip(t *testing.T) {
	hour := t0.UnixMilli()
	rows := []RawSample{{hour + 5, []byte{1, 2, 3}}, {hour + 1005, nil}, {hour + 2005, []byte("registers")}}
	blob, err := EncodeRaw(hour, rows)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRaw(CodecRaw, hour, blob)
	if err != nil || len(got) != len(rows) {
		t.Fatalf("%v %v", got, err)
	}
	for i := range rows {
		if got[i].TS != rows[i].TS || string(got[i].Data) != string(rows[i].Data) {
			t.Errorf("row %d = %v, want %v", i, got[i], rows[i])
		}
	}
}

func flush(t *testing.T, w *Writer, now time.Time, final bool) {
	t.Helper()
	if err := w.Flush(now, final); err != nil {
		t.Fatal(err)
	}
}

func TestWriterStoresChangesAndKeepalive(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	// Flat 100 for 130 s, then a change, and a NaN that must be dropped.
	for i := 0; i < 130; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Second), Values: map[string]float64{"pv_w": 100, "bad": math.NaN()}})
	}
	w.Add(Reading{At: t0.Add(130 * time.Second), Values: map[string]float64{"pv_w": 101}})
	flush(t, w, t0.Add(131*time.Second), true)

	got, err := st.Samples("pv_w", t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []Sample{{t0.UnixMilli(), 100}, {t0.Add(60 * time.Second).UnixMilli(), 100}, {t0.Add(120 * time.Second).UnixMilli(), 100}, {t0.Add(130 * time.Second).UnixMilli(), 101}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %v, want %v", i, got[i], want[i])
		}
	}
	if s, err := st.Samples("bad", t0, t0.Add(time.Hour)); err != nil || len(s) != 0 {
		t.Errorf("NaN metric stored: %v %v", s, err)
	}
}

func TestMinuteRollup(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	// Minute 1: 10 s of 100, 20 s of 400 -> n 30, mean 300. Minute 2 is open.
	for i := 0; i < 10; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Second), Values: map[string]float64{"pv_w": 100}})
	}
	for i := 10; i < 30; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Second), Values: map[string]float64{"pv_w": 400}})
	}
	w.Add(Reading{At: t0.Add(61 * time.Second), Values: map[string]float64{"pv_w": 7}})
	flush(t, w, t0.Add(62*time.Second), false)

	var n int
	var mean, mn, mx float64
	row := func(ts time.Time) error {
		return st.db.QueryRow(`SELECT n, mean, min, max FROM minute WHERE minute_ts = $1`, ts.Unix()).Scan(&n, &mean, &mn, &mx)
	}
	if err := row(t0); err != nil || n != 30 || mean != 300 || mn != 100 || mx != 400 {
		t.Fatalf("minute 1 = n %d mean %v min %v max %v err %v", n, mean, mn, mx, err)
	}
	if err := row(t0.Add(time.Minute)); err == nil {
		t.Fatal("the minute in progress was written before it ended")
	}
	// Shutdown writes it; a restart in the same minute merges.
	flush(t, w, t0.Add(63*time.Second), true)
	if err := row(t0.Add(time.Minute)); err != nil || n != 1 || mean != 7 {
		t.Fatalf("minute 2 = n %d mean %v err %v", n, mean, err)
	}
	w2 := NewWriter(st, "fake", t0)
	w2.Add(Reading{At: t0.Add(70 * time.Second), Values: map[string]float64{"pv_w": 9}})
	flush(t, w2, t0.Add(71*time.Second), true)
	if err := row(t0.Add(time.Minute)); err != nil || n != 2 || mean != 8 || mn != 7 || mx != 9 {
		t.Fatalf("merged minute = n %d mean %v min %v max %v err %v", n, mean, mn, mx, err)
	}
}

// fillMinutes writes one minute row per minute with the given n.
func fillMinutes(t *testing.T, st *Store, metric string, from time.Time, minutes, n int, mean float64) {
	t.Helper()
	w := NewWriter(st, "fake", from)
	for m := 0; m < minutes; m++ {
		for s := 0; s < n; s++ {
			w.Add(Reading{At: from.Add(time.Duration(m)*time.Minute + time.Duration(s)*time.Second), Values: map[string]float64{metric: mean}})
		}
	}
	flush(t, w, from.Add(time.Duration(minutes+1)*time.Minute), true)
}

func TestHistoryCoverageAndAlignment(t *testing.T) {
	st := openStore(t)
	// Bucket 12:00: 21 minutes of full seconds = 1260 s = 70 %. Bucket 12:30: 20 min + 59 s... = 1259 < 1260 -> 69.9 %.
	fillMinutes(t, st, MetricPV, t0, 21, 60, 500)
	b2 := t0.Add(30 * time.Minute)
	fillMinutes(t, st, MetricPV, b2, 20, 60, 800)
	w := NewWriter(st, "fake", b2)
	for s := 0; s < 59; s++ {
		w.Add(Reading{At: b2.Add(20*time.Minute + time.Duration(s)*time.Second), Values: map[string]float64{MetricPV: 800}})
	}
	flush(t, w, b2.Add(30*time.Minute), true)

	pts, err := st.History("total/pv_power", t0.Add(-time.Hour), t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || !pts[0].Start.Equal(t0) || pts[0].Value != 500 {
		t.Fatalf("points = %v, want only the 12:00 bucket at 500", pts)
	}
	// A from in the middle of a bucket still aligns to its start.
	pts, err = st.History("total/pv_power", t0.Add(10*time.Minute), t0.Add(time.Hour))
	if err != nil || len(pts) != 1 || !pts[0].Start.Equal(t0) {
		t.Fatalf("mid-bucket from: %v %v", pts, err)
	}
}

func TestHistoryWeightedMean(t *testing.T) {
	st := openStore(t)
	fillMinutes(t, st, MetricLoad, t0, 10, 60, 100)
	fillMinutes(t, st, MetricLoad, t0.Add(10*time.Minute), 20, 60, 400)
	pts, err := st.History("total/load_power", t0, t0.Add(30*time.Minute))
	if err != nil || len(pts) != 1 {
		t.Fatalf("%v %v", pts, err)
	}
	if want := (10*100.0 + 20*400.0) / 30; math.Abs(pts[0].Value-want) > 1e-9 {
		t.Errorf("mean = %v, want %v", pts[0].Value, want)
	}
}

func TestHistoryTopicsAndNoData(t *testing.T) {
	st := openStore(t)
	if _, err := st.History("total/pv_power", t0, t0.Add(time.Hour)); !errors.Is(err, ErrNoData) {
		t.Fatalf("empty store: %v, want ErrNoData", err)
	}
	for _, m := range []string{MetricPV, MetricLoad, MetricGrid, MetricSOC} {
		fillMinutes(t, st, m, t0, 30, 60, map[string]float64{MetricPV: 1, MetricLoad: 2, MetricGrid: 3, MetricSOC: 4}[m])
	}
	for topic, want := range map[string]float64{"total/pv_power": 1, "total/load_power": 2, "total/grid_power": 3, solar.TopicSOC: 4} {
		pts, err := st.History(topic, t0, t0.Add(30*time.Minute))
		if errors.Is(err, solar.ErrNoHistory) {
			t.Fatalf("%s: a recorded metric must not be ErrNoHistory", topic)
		}
		if err != nil || len(pts) != 1 || pts[0].Value != want {
			t.Errorf("%s = %v, %v; want %v", topic, pts, err, want)
		}
	}
	// The recording has data but no row for this topic: the inverter reports no such
	// metric, which is "no history", not a healthy empty one.
	if _, err := st.History("total/unknown", t0, t0.Add(time.Hour)); !errors.Is(err, solar.ErrNoHistory) {
		t.Errorf("an unmapped topic: err = %v, want ErrNoHistory", err)
	}
	if _, err := st.History("total/battery_power", t0, t0.Add(time.Hour)); !errors.Is(err, solar.ErrNoHistory) {
		t.Errorf("a metric never recorded: err = %v, want ErrNoHistory", err)
	}
	// A metric that has rows but none in the window is a normal empty result.
	pts, err := st.History("total/pv_power", t0.Add(48*time.Hour), t0.Add(49*time.Hour))
	if err != nil || len(pts) != 0 {
		t.Errorf("empty window of a recorded metric = %v, %v; want no points and no error", pts, err)
	}
}

// writeHours stores a value every minute for the hours starting at start.
func writeHours(t *testing.T, st *Store, start time.Time, hours int) {
	t.Helper()
	w := NewWriter(st, "fake", start)
	for m := 0; m < hours*60; m++ {
		w.Add(Reading{At: start.Add(time.Duration(m) * time.Minute), Values: map[string]float64{MetricPV: float64(m)}})
	}
	flush(t, w, start.Add(time.Duration(hours)*time.Hour), true)
}

func countRows(t *testing.T, st *Store, table string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestArchiveIdempotentAndReadable(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3) // 12:00-15:00
	now := t0.Add(3*time.Hour + 30*time.Minute)

	res, err := st.Archive(now)
	if err != nil || res.Hours != 2 { // now 15:30 − 1 h = 14:30, so the 12:00 and 13:00 hours qualify
		t.Fatalf("first pass = %+v, %v (want the 12:00 and 13:00 hours)", res, err)
	}
	again, err := st.Archive(now)
	if err != nil || again.Hours != 0 {
		t.Fatalf("second pass = %+v, %v; want nothing new", again, err)
	}
	// A fresh Store on the same database (a restart) also skips them.
	st2 := New(st.db)
	if r, err := st2.Archive(now); err != nil || r.Hours != 0 {
		t.Fatalf("restart pass = %+v, %v", r, err)
	}
	if n := countRows(t, st, "archive"); n != int(res.Hours) {
		t.Errorf("archive rows = %d, want %d", n, res.Hours)
	}
	// Reads are the same whether a row is in sample or only in archive.
	want, err := st.Samples(MetricPV, t0, t0.Add(3*time.Hour))
	if err != nil || len(want) != 180 {
		t.Fatalf("before prune: %d rows, %v", len(want), err)
	}
	if _, err := st.Prune(now.AddDate(0, 0, 20), Retention{RecentDays: 14}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Samples(MetricPV, t0, t0.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// Only the archived hours are gone from sample; the unarchived hour stays.
	if len(got) != len(want) {
		t.Fatalf("after prune: %d rows, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestPruneNeverDeletesUnarchived(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 2)
	before := countRows(t, st, "sample")
	// Far past recent_days, but nothing was archived.
	res, err := st.Prune(t0.AddDate(0, 0, 400), Retention{RecentDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Samples != 0 || countRows(t, st, "sample") != before {
		t.Fatalf("unarchived samples deleted: %+v", res)
	}
	// After archiving they may go.
	if _, err := st.Archive(t0.AddDate(0, 0, 400)); err != nil {
		t.Fatal(err)
	}
	if res, err = st.Prune(t0.AddDate(0, 0, 400), Retention{RecentDays: 1}); err != nil || res.Samples != int64(before) {
		t.Fatalf("prune after archive = %+v, %v; want %d samples", res, err, before)
	}
}

func TestRetentionZeroKeepsForever(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 2)
	far := t0.AddDate(10, 0, 0)
	if _, err := st.Archive(far); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Prune(far, Retention{RecentDays: 1, ArchiveDays: 0, MinuteDays: 0}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, "archive") == 0 || countRows(t, st, "minute") == 0 {
		t.Fatal("0 days deleted data")
	}
	res, err := st.Prune(far, Retention{RecentDays: 1, ArchiveDays: 30, MinuteDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, "archive") != 0 || countRows(t, st, "minute") != 0 || res.Archive == 0 || res.Minutes == 0 {
		t.Fatalf("limits not applied: %+v", res)
	}
}

func TestRawBlocksArchiveAndPrune(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	for i := 0; i < 5; i++ {
		w.Add(Reading{At: t0.Add(time.Duration(i) * time.Minute), Raw: []RawBlock{{Name: "regs", Data: []byte{byte(i)}}}})
	}
	flush(t, w, t0.Add(time.Hour), true)
	far := t0.AddDate(0, 0, 30)
	if r, err := st.Archive(far); err != nil || r.RawHours != 1 {
		t.Fatalf("archive = %+v, %v", r, err)
	}
	if _, err := st.Prune(far, Retention{RecentDays: 1}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, "raw_block") != 0 || countRows(t, st, "raw_archive") != 1 {
		t.Fatal("raw blocks not moved to the archive")
	}
}

func TestSettingsValidationAndStore(t *testing.T) {
	cases := []struct {
		form url.Values
		ok   bool
	}{
		{url.Values{"recent_days": {"7"}, "archive_days": {"0"}, "minute_days": {"365"}}, true},
		{url.Values{"recent_days": {"0"}}, false},
		{url.Values{"archive_days": {"-1"}}, false},
		{url.Values{"minute_days": {"abc"}}, false},
		{url.Values{"recent_days": {"1.5"}}, false},
		{url.Values{"recent_days": {"99999"}}, false},
		{url.Values{"recent_days": {"30"}, "archive_days": {"7"}}, false}, // archive shorter than the samples it holds
		{url.Values{"recent_days": {"30"}, "archive_days": {"30"}}, true},
		{url.Values{"recent_days": {"30"}, "archive_days": {"0"}}, true},
		{url.Values{"recent_days": {"30"}, "minute_days": {"7"}}, false}, // minute tier shorter than full resolution
		{url.Values{"recent_days": {"30"}, "minute_days": {"30"}}, true},
		{url.Values{"recent_days": {"30"}, "minute_days": {"0"}}, true},
		{url.Values{}, true},
	}
	for _, c := range cases {
		_, err := FromForm(c.form, Defaults())
		if (err == nil) != c.ok {
			t.Errorf("%v: err = %v, want ok=%v", c.form, err, c.ok)
		}
	}

	d := dbtest.New(t)
	ss, err := NewSettingsStore(d)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ss.Load(); err != nil || got != Defaults() {
		t.Fatalf("fresh load = %+v, %v", got, err)
	}
	want := Settings{Retention: Retention{RecentDays: 3, ArchiveDays: 0, MinuteDays: 90}}
	if err := ss.Save(want); err != nil {
		t.Fatal(err)
	}
	if got, err := ss.Load(); err != nil || got != want {
		t.Fatalf("load = %+v, %v", got, err)
	}
	if err := ss.Save(Settings{Retention: Retention{RecentDays: 0}}); err == nil {
		t.Error("invalid settings saved")
	}

	// A row saved while the removed history-source setting existed still
	// loads: the unknown field is ignored, not an error, so the live
	// database's row (and the card that shows it) keeps working.
	old := `{"retention":{"recent_days":7,"archive_days":0,"minute_days":30},"history_source":"local"}`
	if _, err := d.Exec(`UPDATE recorder_settings SET settings = $1 WHERE id = 1`, old); err != nil {
		t.Fatal(err)
	}
	if got, err := ss.Load(); err != nil || got != (Settings{Retention: Retention{RecentDays: 7, MinuteDays: 30}}) {
		t.Fatalf("row with history_source: %+v, %v", got, err)
	}

	// A saved row that is corrupt or no longer valid is an error the caller
	// sees, with the defaults still to hand.
	for name, raw := range map[string]string{
		"corrupt json": `{"retention": `,
		"invalid row":  `{"retention":{"recent_days":0},"history_source":"local"}`,
	} {
		if _, err := d.Exec(`UPDATE recorder_settings SET settings = $1 WHERE id = 1`, raw); err != nil {
			t.Fatal(err)
		}
		got, err := ss.Load()
		if err == nil {
			t.Errorf("%s: Load returned no error", name)
		}
		if got != Defaults() {
			t.Errorf("%s: Load = %+v, want the defaults alongside the error", name, got)
		}
	}
}

type fakeSource struct {
	runs   int
	script func(ctx context.Context, emit func(Reading)) error
}

func (f *fakeSource) Name() string { return "fake" }
func (f *fakeSource) Run(ctx context.Context, emit func(Reading)) error {
	f.runs++
	return f.script(ctx, emit)
}

func TestRecorderWithFakeSource(t *testing.T) {
	st := openStore(t)
	src := &fakeSource{script: func(ctx context.Context, emit func(Reading)) error {
		now := time.Now()
		emit(Reading{At: now, Values: map[string]float64{MetricPV: 123}})
		<-ctx.Done()
		return ctx.Err()
	}}
	r := &Recorder{Source: src, Store: st}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s, err := st.Samples(MetricPV, time.Now().Add(-time.Minute), time.Now().Add(time.Minute))
	if err != nil || len(s) != 1 || s[0].Value != 123 {
		t.Fatalf("samples = %v, %v", s, err)
	}
	state, ok, err := st.State()
	if err != nil || !ok || state.Source != "fake" || state.Connected || state.LastReading.IsZero() {
		t.Fatalf("state = %+v ok %v err %v", state, ok, err)
	}
	if has, _ := st.HasData(); !has {
		t.Error("shutdown did not write the minute in progress")
	}
}

// "No data" means no history in any tier; a recording whose minutes were
// pruned but still has samples or archived hours has data, though History
// (which reads minutes) has nothing to serve and says so.
func TestHasDataAnyTier(t *testing.T) {
	empty := openStore(t)
	if has, err := empty.HasData(); err != nil || has {
		t.Fatalf("empty recording: HasData = %v, %v", has, err)
	}

	st := openStore(t)
	writeHours(t, st, t0, 3)
	if _, err := st.Archive(t0.Add(10 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Archive rows only: drop the samples and the minutes.
	for _, tbl := range []string{"sample", "minute"} {
		if _, err := st.db.Exec(`DELETE FROM ` + tbl); err != nil {
			t.Fatal(err)
		}
	}
	if has, err := st.HasData(); err != nil || !has {
		t.Fatalf("archive rows only: HasData = %v, %v", has, err)
	}
	if has, err := st.HasMinutes(); err != nil || has {
		t.Fatalf("archive rows only: HasMinutes = %v, %v", has, err)
	}
	_, err := st.History("total/pv_power", t0, t0.Add(3*time.Hour))
	if !errors.Is(err, ErrNoData) || !strings.Contains(err.Error(), "no history yet") {
		t.Fatalf("History = %v, want ErrNoData with the no-history message", err)
	}

	// Samples without roll-ups are only a first minute if they are recent: a
	// recorder that wrote a few rows and stopped must turn the history jobs
	// red, not read as an empty window forever.
	st2 := openStore(t)
	writeHours(t, st2, t0, 1)
	if _, err := st2.db.Exec(`DELETE FROM minute`); err != nil {
		t.Fatal(err)
	}
	if has, err := st2.HasData(); err != nil || !has {
		t.Fatalf("samples only: HasData = %v, %v", has, err)
	}
	if _, err := st2.History("total/pv_power", t0, t0.Add(time.Hour)); !errors.Is(err, ErrNoData) {
		t.Fatalf("a recording that stopped mid-minute = %v, want ErrNoData", err)
	}

	// ...while a start whose first minute has not closed is an empty window
	// for a moment, not "no recorder": a fresh install must not make every
	// history job red for a minute.
	st3 := openStore(t)
	now := time.Now()
	w := NewWriter(st3, "fake", now)
	w.Add(Reading{At: now, Values: map[string]float64{MetricPV: 5}})
	flush(t, w, now, false) // final=false: the minute in progress is not closed
	if has, err := st3.HasMinutes(); err != nil || has {
		t.Fatalf("fresh start: HasMinutes = %v, %v; want no roll-up yet", has, err)
	}
	pts, err := st3.History("total/pv_power", now.Add(-time.Hour), now)
	if err != nil || len(pts) != 0 {
		t.Fatalf("History with samples but no roll-ups = %v, %v; want an empty window", pts, err)
	}
	// A topic the recorder never wrote is still "no history", so aggregator
	// stores the measured battery level during that first minute.
	if _, err := st3.History("total/grid_power", now.Add(-time.Hour), now); !errors.Is(err, solar.ErrNoHistory) {
		t.Fatalf("an unwritten topic = %v, want solar.ErrNoHistory", err)
	}
}

// The production shape: the recorder writes through its own pool while the
// web process reads through another. The reader sees what a flush committed,
// while the writer is still writing.
func TestReaderSeesALiveWriter(t *testing.T) {
	wd, dsn := dbtest.NewWithURL(t)
	st := New(wd)
	rdb, err := db.Connect(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()
	w := NewWriter(st, "fake", t0)
	// Two complete half hours of 1 Hz readings.
	for s := 0; s < 3600; s++ {
		w.Add(Reading{At: t0.Add(time.Duration(s) * time.Second), Values: map[string]float64{MetricPV: 250}})
	}
	if err := w.Flush(t0.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}

	rd := New(rdb)
	if has, err := rd.HasMinutes(); err != nil || !has {
		t.Fatalf("reader sees no minutes: %v %v", has, err)
	}
	pts, err := rd.History("total/pv_power", t0, t0.Add(time.Hour))
	if err != nil || len(pts) != 2 || pts[0].Value != 250 {
		t.Fatalf("history through the reader = %v, %v", pts, err)
	}
	if state, ok, err := rd.State(); err != nil || !ok || state.Source != "fake" {
		t.Fatalf("state = %+v %v %v", state, ok, err)
	}

	// The writer keeps going; a later flush shows up for the same reader.
	for s := 3600; s < 5400; s++ {
		w.Add(Reading{At: t0.Add(time.Duration(s) * time.Second), Values: map[string]float64{MetricPV: 300}})
	}
	if err := w.Flush(t0.Add(2*time.Hour), false); err != nil {
		t.Fatal(err)
	}
	pts, err = rd.History("total/pv_power", t0, t0.Add(2*time.Hour))
	if err != nil || len(pts) != 3 || pts[2].Value != 300 {
		t.Fatalf("history after the second flush = %v, %v", pts, err)
	}
	if _, err := rd.Samples(MetricPV, t0, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// A recorder that keeps writing samples for hours but never closes a minute
// (a deleted roll-up tier, a writer that stopped) must not serve an endless
// empty window: the carve-out is the metric's first minute, nothing more.
func TestHistoryWithoutMinutesAfterTheFirstMinuteIsNoData(t *testing.T) {
	st := openStore(t)
	old := time.Now().Add(-3 * time.Hour)
	w := NewWriter(st, "fake", old)
	w.Add(Reading{At: old, Values: map[string]float64{MetricPV: 1}})
	flush(t, w, old, false)
	w.Add(Reading{At: time.Now(), Values: map[string]float64{MetricPV: 2}})
	flush(t, w, time.Now(), false)
	if _, err := st.db.Exec(`DELETE FROM minute`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.History("total/pv_power", old, time.Now()); !errors.Is(err, ErrNoData) {
		t.Fatalf("History = %v, want ErrNoData (samples for hours, no roll-ups)", err)
	}
}

// The fresh-install window is read through the store's clock: inside
// freshWindow of the metric's first sample an unclosed first minute is an empty
// window, past it the same rows are ErrNoData. No sleeping, no old timestamps.
func TestHistoryFreshWindowUsesTheInjectedClock(t *testing.T) {
	st := openStore(t)
	first := t0
	w := NewWriter(st, "fake", first)
	w.Add(Reading{At: first, Values: map[string]float64{MetricPV: 5}})
	flush(t, w, first, false) // the minute in progress is not closed
	if has, err := st.HasMinutes(); err != nil || has {
		t.Fatalf("HasMinutes = %v, %v; want no roll-up yet", has, err)
	}

	st.now = func() time.Time { return first.Add(freshWindow) }
	pts, err := st.History("total/pv_power", first.Add(-time.Hour), first.Add(time.Hour))
	if err != nil || len(pts) != 0 {
		t.Fatalf("inside the window = %v, %v; want an empty result", pts, err)
	}

	st.now = func() time.Time { return first.Add(freshWindow + time.Second) }
	if _, err := st.History("total/pv_power", first.Add(-time.Hour), first.Add(time.Hour)); !errors.Is(err, ErrNoData) {
		t.Fatalf("past the window = %v, want ErrNoData", err)
	}
}

// A topic the recorder never wrote, on a recording with samples for another metric
// and no roll-ups, stands on the tier's NEWEST sample: within freshWindow of it
// the answer is solar.ErrNoHistory (a running recorder), past it ErrNoData.
func TestHistoryUnknownMetricFreshWindowUsesTheInjectedClock(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	w.Add(Reading{At: t0, Values: map[string]float64{MetricPV: 5}})
	flush(t, w, t0, false) // the minute in progress is not closed
	if has, err := st.HasMinutes(); err != nil || has {
		t.Fatalf("HasMinutes = %v, %v; want no roll-up yet", has, err)
	}

	st.now = func() time.Time { return t0.Add(freshWindow) }
	if _, err := st.History("total/battery_state_of_charge", t0.Add(-time.Hour), t0.Add(time.Hour)); !errors.Is(err, solar.ErrNoHistory) {
		t.Fatalf("inside the window = %v, want solar.ErrNoHistory", err)
	}
	st.now = func() time.Time { return t0.Add(freshWindow + time.Second) }
	if _, err := st.History("total/battery_state_of_charge", t0.Add(-time.Hour), t0.Add(time.Hour)); !errors.Is(err, ErrNoData) {
		t.Fatalf("past the window = %v, want ErrNoData", err)
	}
}
