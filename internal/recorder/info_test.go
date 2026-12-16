package recorder

import (
	"fmt"
	"testing"
	"time"
)

// Before the recorder has finished a maintenance pass there is a table size, a
// state and a metric count, and nothing else: the estimates are absent, not 0.
func TestInfoWithoutStats(t *testing.T) {
	empty := openStore(t)
	info, err := empty.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.State != nil || info.Samples != nil || info.StatsAt != nil || info.EstimatedBytes != nil || info.MetricCount != 0 || info.GrowthPerYear(DefaultRetention) != nil {
		t.Fatalf("empty store: %+v", info)
	}

	st := openStore(t)
	writeHours(t, st, t0, 3)
	info, err = st.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.MetricCount != 1 || info.State == nil || info.State.Source != "fake" || info.DBBytes == 0 {
		t.Fatalf("info = %+v", info)
	}
	if info.Samples != nil || info.Archive != nil || info.Minutes != nil || info.StatsAt != nil || info.EstimatedBytes != nil || info.GrowthPerYear(DefaultRetention) != nil {
		t.Fatalf("figures that need a scan are present before the recorder measured: %+v", info)
	}
}

// The maintenance pass measures the tiers and stores the row; Info then
// answers from the row alone.
func TestMaintainWritesStatsAndInfoReadsOnlyThem(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3) // 12:00-14:59, a row a minute
	now := t0.Add(3*time.Hour + 30*time.Minute)
	(&Recorder{Store: st}).Maintain(now) // archives the 12:00 and 13:00 hours

	info, err := st.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.StatsAt == nil || !info.StatsAt.Equal(now) || info.EstimatedBytes == nil {
		t.Fatalf("stats not stored: %+v", info)
	}
	if want := (Span{t0, t0.Add(2*time.Hour + 59*time.Minute)}); info.Samples == nil || *info.Samples != want {
		t.Errorf("samples span = %+v, want %+v", info.Samples, want)
	}
	// The archive span ends where its last hour ends.
	if want := (Span{t0, t0.Add(2 * time.Hour)}); info.Archive == nil || *info.Archive != want {
		t.Errorf("archive span = %+v, want %+v", info.Archive, want)
	}
	if want := (Span{t0, t0.Add(2*time.Hour + 59*time.Minute)}); info.Minutes == nil || *info.Minutes != want {
		t.Errorf("minute span = %+v, want %+v", info.Minutes, want)
	}
	if e := info.EstimatedBytes; e.Samples != 180*sampleRowBytes || e.Minutes != 180*minuteRowBytes || e.Archive <= 0 {
		t.Errorf("estimates = %+v", *e)
	}
	if g := info.GrowthPerYear(DefaultRetention); g == nil {
		t.Error("no growth figure")
	}

	// Empty every tier: the answer must still come from the row, so Info runs
	// no query on the tier tables.
	for _, table := range []string{"sample", "minute", "archive", "raw_block", "raw_archive"} {
		if _, err := st.db.Exec(`DELETE FROM ` + table); err != nil {
			t.Fatal(err)
		}
	}
	again, err := st.Info()
	if err != nil {
		t.Fatal(err)
	}
	if again.Samples == nil || *again.Samples != *info.Samples || *again.EstimatedBytes != *info.EstimatedBytes || again.StatsAt == nil {
		t.Fatalf("info after emptying the tiers = %+v, want the stored figures", again)
	}
}

// The spans cover every metric, not a few of them: the oldest and the newest
// row may belong to the first and to the last metric recorded.
func TestStatsSpansCoverAllMetrics(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	first := t0.Add(-48 * time.Hour)
	w.Add(Reading{At: first, Values: map[string]float64{"a_first": 1}})
	for i := 0; i < 30; i++ {
		w.Add(Reading{At: t0, Values: map[string]float64{fmt.Sprintf("m%02d", i): 1}})
	}
	last := t0.Add(5 * time.Hour)
	w.Add(Reading{At: last, Values: map[string]float64{"z_last": 1}})
	flush(t, w, last.Add(time.Minute), true)

	stats, err := st.computeStats(last.Add(time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Samples == nil || !stats.Samples.From.Equal(first) || !stats.Samples.To.Equal(last) {
		t.Fatalf("samples span = %+v, want %s to %s", stats.Samples, first, last)
	}
}

// Growth: what the last 24 hours added, per tier, and only for the tiers the
// retention keeps forever.
func TestStatsGrowth(t *testing.T) {
	st := openStore(t)
	// Nothing recorded, or under an hour: no estimate.
	if s, err := st.computeStats(t0, nil); err != nil || s.GrowthPerYear(DefaultRetention) != 0 {
		t.Fatalf("empty = %+v, %v", s, err)
	}
	writeHours(t, st, t0, 24) // a day of one row a minute
	now := t0.Add(25 * time.Hour)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	s, err := st.computeStats(now, nil)
	if err != nil {
		t.Fatal(err)
	}
	forever := s.GrowthPerYear(Retention{RecentDays: 14})
	// about 1400 minute rows a day for one metric (the window is 24 h back from now), 40 B each, 365 days.
	if floor := int64(1300 * 365 * minuteRowBytes); forever < floor {
		t.Errorf("estimate %d is below %d", forever, floor)
	}
	minOnly := s.GrowthPerYear(Retention{RecentDays: 14, ArchiveDays: 30})
	if minOnly <= 0 || minOnly >= forever {
		t.Errorf("minute tier alone = %d (all kept: %d)", minOnly, forever)
	}
	if g := s.GrowthPerYear(Retention{RecentDays: 14, ArchiveDays: 30, MinuteDays: 90}); g != 0 {
		t.Errorf("everything bounded = %d; want 0", g)
	}
}

// The estimates are measured over the last day and scaled to each tier's span:
// a pass must not count a whole tier that grows without bound.
func TestStatsScaleTheLastDayToTheTierSpan(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 48) // two days of one row a minute
	now := t0.Add(48 * time.Hour)
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	stats, ok, err := st.Stats()
	if err != nil || !ok {
		t.Fatalf("stats: ok %v err %v", ok, err)
	}
	// 2880 rows in the tier, and the measurement saw one day of them. The
	// span ends at the last row's minute, so the scale is a hair under two:
	// allow a row.
	want := int64(48 * 60 * sampleRowBytes)
	if got := stats.EstimatedBytes.Samples; got < want-2*sampleRowBytes || got > want {
		t.Fatalf("samples estimate = %d, want about %d (the last day scaled by two)", got, want)
	}
	want = int64(48 * 60 * minuteRowBytes)
	if got := stats.EstimatedBytes.Minutes; got < want-2*minuteRowBytes || got > want {
		t.Fatalf("minutes estimate = %d, want about %d", got, want)
	}
}

// The archive-tier sums are bound by their own clock: hour_ts is seconds and
// raw_block's ts_ms is milliseconds. Comparing one against the other would
// count the whole raw_block tier.
func TestStatsRawBlockUsesMilliseconds(t *testing.T) {
	st := openStore(t)
	now := t0.Add(24 * time.Hour)
	recent := t0.Add(22 * time.Hour)
	old := t0.Add(-200 * time.Hour)
	for _, ts := range []time.Time{recent, old} {
		if _, err := st.db.Exec(`INSERT INTO raw_block (name, ts_ms, data) VALUES ('regs', $1, $2)`, ts.UnixMilli(), make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	stats, ok, err := st.Stats()
	if err != nil || !ok {
		t.Fatalf("stats: ok %v err %v", ok, err)
	}
	// No samples, so nothing scales: only the blob inside the window counts.
	if got := stats.EstimatedBytes.RawBlocks; got != 1000 {
		t.Fatalf("raw_block estimate = %d, want 1000 (only the blob in the last day)", got)
	}
}

// Two consecutive passes see the same archive blobs; the figure must not add
// the previous total again. archive and raw_archive share one estimate, and
// raw_archive is always empty today (no Modbus source yet), so a per-table
// carry-over re-added the whole archive size every ten minutes.
func TestStatsRepeatedRefreshKeepsArchiveFigure(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3)
	now := t0.Add(3*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	var prev int64
	for pass := 0; pass < 3; pass++ {
		if err := st.RefreshStats(now.Add(time.Duration(pass) * 10 * time.Minute)); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		stats, ok, err := st.Stats()
		if err != nil || !ok {
			t.Fatalf("pass %d: ok %v, err %v", pass, ok, err)
		}
		if got := stats.EstimatedBytes.Archive; got == 0 || (pass > 0 && got != prev) {
			t.Fatalf("pass %d: archive estimate = %d, want the previous %d", pass, got, prev)
		}
		prev = stats.EstimatedBytes.Archive
	}
}

// An empty day on a tier that does hold rows keeps the previous figure: a
// recorder that was down for a day must not read as an empty tier.
func TestStatsEmptyWindowKeepsThePreviousFigure(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3)
	if err := st.RefreshStats(t0.Add(3 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	first, ok, err := st.Stats()
	if err != nil || !ok || first.EstimatedBytes.Samples == 0 {
		t.Fatalf("first measurement: %+v, ok %v, err %v", first, ok, err)
	}
	// A day later nothing was written in the last 24 h.
	if err := st.RefreshStats(t0.Add(30 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	later, ok, err := st.Stats()
	if err != nil || !ok {
		t.Fatalf("second measurement: ok %v err %v", ok, err)
	}
	if later.EstimatedBytes.Samples != first.EstimatedBytes.Samples || later.EstimatedBytes.Minutes != first.EstimatedBytes.Minutes {
		t.Fatalf("an empty window reported %+v, want the previous %+v", later.EstimatedBytes, first.EstimatedBytes)
	}
}

// A stray row with a very old timestamp stretches the span; the scale is
// capped so the card cannot report hundreds of times the tier.
func TestStatsScaleIsCappedForAWildSpan(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 1)
	insertSample(t, st, MetricPV, time.Unix(1, 0), 1)
	now := t0.Add(2 * time.Hour)
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	stats, ok, err := st.Stats()
	if err != nil || !ok {
		t.Fatalf("stats: ok %v err %v", ok, err)
	}
	// 60 rows in the window, scaled by at most maxStatsScale.
	if max := int64(61 * maxStatsScale * sampleRowBytes); stats.EstimatedBytes.Samples > max {
		t.Fatalf("samples estimate = %d, want at most %d", stats.EstimatedBytes.Samples, max)
	}
}

// An empty window on the archive tiers keeps the previous figure, counted
// once: archive and raw_archive share one estimate, so a per-table carry-over
// would double it on a pass that sees no blobs.
func TestStatsEmptyWindowKeepsTheArchiveFigure(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3)
	now := t0.Add(3*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	first, ok, err := st.Stats()
	if err != nil || !ok || first.EstimatedBytes.Archive == 0 {
		t.Fatalf("first measurement: %+v, ok %v, err %v", first, ok, err)
	}
	// A day and a bit later nothing is inside the 24 h window.
	if err := st.RefreshStats(now.Add(30 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	later, ok, err := st.Stats()
	if err != nil || !ok {
		t.Fatalf("second measurement: ok %v, err %v", ok, err)
	}
	if later.EstimatedBytes.Archive != first.EstimatedBytes.Archive {
		t.Fatalf("archive estimate = %d after an empty window, want the previous %d", later.EstimatedBytes.Archive, first.EstimatedBytes.Archive)
	}
}

// A recorder_stats row that cannot be read is replaced, not fatal: otherwise
// one corrupt row pins the figures for good.
func TestRefreshStatsReplacesAnUnreadableRow(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 1)
	if _, err := st.db.Exec(`INSERT INTO recorder_stats (id, stats) VALUES (1, '{"measured_at": ')
		ON CONFLICT (id) DO UPDATE SET stats = EXCLUDED.stats`); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshStats(t0.Add(2 * time.Hour)); err != nil {
		t.Fatalf("RefreshStats over a corrupt row: %v", err)
	}
	stats, ok, err := st.Stats()
	if err != nil || !ok || stats.Samples == nil {
		t.Fatalf("stats after the remeasure = %+v, ok %v, err %v", stats, ok, err)
	}
}
