package recorder

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"
)

// Byte sizes below are ESTIMATES, not measurements of the tables: a sample row
// counts sampleRowBytes and a minute row minuteRowBytes (about the row plus
// its share of the b-tree); the archive tiers are the sum of their blobs.
const (
	sampleRowBytes = 16
	minuteRowBytes = 40
)

// Span is the first and last time a table has data for.
type Span struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// TierBytes are the estimated sizes of the tiers (see sampleRowBytes).
type TierBytes struct {
	Samples   int64 `json:"samples"`
	Minutes   int64 `json:"minutes"`
	Archive   int64 `json:"archive"` // archive and raw_archive blobs
	RawBlocks int64 `json:"raw_blocks"`
}

// Stats are the figures that cost a scan of the tier tables. The recorder
// computes them in its 10-minute maintenance pass and keeps them in the
// recorder_stats row; the web process only reads that row, so a status request
// stays cheap however much has been recorded.
type Stats struct {
	MeasuredAt time.Time `json:"measured_at"`
	Samples    *Span     `json:"samples,omitempty"`
	Archive    *Span     `json:"archive,omitempty"`
	Minutes    *Span     `json:"minutes,omitempty"`
	// EstimatedBytes: estimates, see sampleRowBytes.
	EstimatedBytes TierBytes `json:"estimated_bytes"`
	// MinuteBytesPerYear and ArchiveBytesPerYear are what each of those tiers
	// would add in a year at the rate of the last 24 hours (0 when there is
	// less than an hour of recording to extrapolate from). Whether a tier
	// grows without bound is the retention's business: see GrowthPerYear.
	MinuteBytesPerYear  int64 `json:"minute_bytes_per_year"`
	ArchiveBytesPerYear int64 `json:"archive_bytes_per_year"`
}

// GrowthPerYear is what the tiers ret keeps forever are estimated to add in a
// year; 0 when every tier that grows is bounded.
func (s Stats) GrowthPerYear(ret Retention) int64 {
	var n int64
	if ret.MinuteDays == 0 {
		n += s.MinuteBytesPerYear
	}
	if ret.ArchiveDays == 0 {
		n += s.ArchiveBytesPerYear
	}
	return n
}

// spanOf is the first and last value of col over every metric's rows in table
// (unix seconds, or ms with unitMs): one query, one index seek per metric.
func (s *Store) spanOf(table, col string, unitMs bool) (*Span, error) {
	q := fmt.Sprintf(`SELECT MIN(lo), MAX(hi) FROM (SELECT
		(SELECT MIN(%[1]s) FROM %[2]s WHERE metric_id = m.id) AS lo,
		(SELECT MAX(%[1]s) FROM %[2]s WHERE metric_id = m.id) AS hi FROM metric m) AS spans`, col, table)
	var lo, hi sql.NullInt64
	if err := s.db.QueryRow(q).Scan(&lo, &hi); err != nil {
		return nil, err
	}
	if !lo.Valid || !hi.Valid {
		return nil, nil
	}
	conv := func(v int64) time.Time { return time.Unix(v, 0).UTC() }
	if unitMs {
		conv = func(v int64) time.Time { return time.UnixMilli(v).UTC() }
	}
	return &Span{From: conv(lo.Int64), To: conv(hi.Int64)}, nil
}

func (s *Store) count(q string, args ...any) (int64, error) {
	var n int64
	err := s.db.QueryRow(q, args...).Scan(&n)
	return n, err
}

// countPerMetric counts a tier's rows since a time, one indexed range per
// metric. ts_ms and minute_ts are not the leading column of either primary key
// (metric_id is), so a plain WHERE on them would read the whole tier; this way
// each count is a seek into that metric's slice.
func (s *Store) countPerMetric(table, col string, since int64) (int64, error) {
	var n int64
	q := fmt.Sprintf(`SELECT COALESCE(SUM((SELECT COUNT(*) FROM %s WHERE metric_id = m.id AND %s >= $1)), 0)::bigint FROM metric m`, table, col)
	err := s.db.QueryRow(q, since).Scan(&n)
	return n, err
}

// statsWindow bounds what computeStats reads: the last day of each tier, scaled
// to the tier's span. A pass never walks a whole tier — the sample and minute
// counts, and the archive byte sums, grew with the recording, and this runs on
// the database the web process shares every ten minutes. The figures are estimates
// already (see sampleRowBytes) and a day of the current rate is enough for the
// card. The span scaling assumes the last 24 h is representative of the whole
// span: after a multi-year import the recent window holds dense live data for
// all topics while the old span holds sparser imported 10 s data for fewer
// topics, so the Minutes and Archive estimates overstate those tiers.
const statsWindow = 24 * time.Hour

// maxStatsScale caps the extrapolation: a stray row with an old timestamp (a
// clock glitch, a bad source) would otherwise stretch the span to decades and
// multiply the estimate by the same factor.
const maxStatsScale = 3650 // ten years

// scaleFor is how much bigger a tier is than its last statsWindow, from the
// span the tier's rows cover. A tier narrower than the window is measured
// whole.
func scaleFor(sp *Span) float64 {
	if sp == nil {
		return 1
	}
	d := sp.To.Sub(sp.From)
	if d <= statsWindow {
		return 1
	}
	return min(d.Hours()/statsWindow.Hours(), maxStatsScale)
}

// scaled is what a tier holds, from what it wrote in the last statsWindow and
// its span. An empty window on a tier that does hold rows (the recorder was
// down for a day, or stalled) keeps the previous figure instead of reporting
// an empty tier; without one it is 0, because nothing says any better.
func scaled(inWindow, prev int64, sp *Span) int64 {
	if sp == nil {
		return inWindow // no span to scale by: the window is all there is
	}
	if inWindow == 0 {
		return prev
	}
	return int64(float64(inWindow) * scaleFor(sp))
}

// computeStats scans the tier tables. It is the expensive part of the status:
// a COUNT(*) of the samples and the minutes, the archive blobs of the last 24
// hours and one span query per tier — each bounded to the last statsWindow and
// scaled from the tier's span. Only the recorder calls it.
func (s *Store) computeStats(now time.Time, p *Stats) (Stats, error) {
	st := Stats{MeasuredAt: now.UTC()}
	var err error
	if st.Samples, err = s.spanOf("sample", "ts_ms", true); err != nil {
		return st, err
	}
	if st.Archive, err = s.spanOf("archive", "hour_ts", false); err != nil {
		return st, err
	}
	if st.Archive != nil {
		st.Archive.To = st.Archive.To.Add(time.Hour) // the hour's end
	}
	if st.Minutes, err = s.spanOf("minute", "minute_ts", false); err != nil {
		return st, err
	}

	var prev TierBytes
	if p != nil {
		prev = p.EstimatedBytes
	}
	sinceMs := now.Add(-statsWindow).UnixMilli()
	since := now.Add(-statsWindow).Unix()
	sampleRows, err := s.countPerMetric("sample", "ts_ms", sinceMs)
	if err != nil {
		return st, err
	}
	minuteRows, err := s.countPerMetric("minute", "minute_ts", since)
	if err != nil {
		return st, err
	}
	st.EstimatedBytes = TierBytes{
		Samples: scaled(sampleRows*sampleRowBytes, prev.Samples, st.Samples),
		Minutes: scaled(minuteRows*minuteRowBytes, prev.Minutes, st.Minutes),
	}
	// The archive tiers: the bytes of the last day's blobs, scaled to the
	// tier's span. archive and raw_archive share one figure, so they are
	// summed first and scaled and carried over once: doing it per table would
	// re-add the previous total for every table that is empty in the window.
	// raw_block has no span of its own; it is pruned on the same recent_days
	// clock as sample, so it is scaled by that span — and its timestamps are
	// milliseconds, unlike hour_ts.
	var archivedBytes int64
	for _, table := range []string{"archive", "raw_archive"} {
		n, err := s.count(`SELECT COALESCE(SUM(octet_length(data)), 0)::bigint FROM `+table+` WHERE hour_ts >= $1`, since)
		if err != nil {
			return st, err
		}
		archivedBytes += n
	}
	st.EstimatedBytes.Archive = scaled(archivedBytes, prev.Archive, st.Archive)
	rawBlockBytes, err := s.count(`SELECT COALESCE(SUM(octet_length(data)), 0)::bigint FROM raw_block WHERE ts_ms >= $1`, sinceMs)
	if err != nil {
		return st, err
	}
	st.EstimatedBytes.RawBlocks = scaled(rawBlockBytes, prev.RawBlocks, st.Samples)

	// Growth: what the last 24 hours added, extrapolated to a year.
	first := now
	for _, sp := range []*Span{st.Minutes, st.Archive} {
		if sp != nil && sp.From.Before(first) {
			first = sp.From
		}
	}
	observed := min(now.Sub(first), 24*time.Hour)
	if observed < time.Hour {
		return st, nil
	}
	perYear := func(bytes int64) int64 { return int64(float64(bytes) / observed.Hours() * 24 * 365) }
	st.MinuteBytesPerYear = perYear(minuteRows * minuteRowBytes) // the same window, already counted
	st.ArchiveBytesPerYear = perYear(archivedBytes)              // the same window, already read
	return st, nil
}

// RefreshStats measures the tiers and stores the result in the recorder_stats
// row. The recorder calls it after each maintenance pass.
func (s *Store) RefreshStats(now time.Time) error {
	// A row that cannot be read is replaced, not fatal: the pass must keep
	// writing a fresh one, or a corrupt row would pin the figures for good.
	prev, ok, err := s.Stats()
	if err != nil {
		log.Printf("recorder: previous stats unusable, remeasuring: %v", err)
		prev, ok = Stats{}, false
	}
	if !ok {
		prev = Stats{}
	}
	st, err := s.computeStats(now, &prev)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO recorder_stats (id, stats) VALUES (1, $1)
		ON CONFLICT (id) DO UPDATE SET stats = EXCLUDED.stats`, string(raw))
	return err
}

// Stats reads the recorder_stats row; ok is false when the recorder has not
// finished a maintenance pass yet.
func (s *Store) Stats() (st Stats, ok bool, err error) {
	var raw string
	err = s.db.QueryRow(`SELECT stats FROM recorder_stats WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Stats{}, false, nil
	}
	if err != nil {
		return Stats{}, false, err
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return Stats{}, false, fmt.Errorf("recorder stats: %w", err)
	}
	return st, true, nil
}

// Info is what the settings and health pages show about the recording. It is
// cheap: the metric table, the size the server reports for the recorder's
// tables and the recorder_stats row, no scan of a tier. The figures that need one (spans, byte estimates, growth) are
// absent until the recorder has finished its first maintenance pass.
type Info struct {
	State       *State `json:"state"` // nil when the recorder never ran
	MetricCount int    `json:"metric_count"`
	// DBBytes is the disk the recorder's tables take in PostgreSQL (heap,
	// TOAST and indexes; the UI's "Disk usage"). WALBytes is always 0: the
	// write-ahead log belongs to the whole server, not to the recording. It
	// stays for the UI, which adds the two.
	DBBytes  int64 `json:"db_bytes"`
	WALBytes int64 `json:"wal_bytes"`
	// Samples, Archive and Minutes are the data spans as of StatsAt.
	Samples *Span `json:"samples,omitempty"`
	Archive *Span `json:"archive,omitempty"`
	Minutes *Span `json:"minutes,omitempty"`
	// StatsAt is when the recorder measured the figures below and the spans;
	// null before it first did ("not measured yet").
	StatsAt *time.Time `json:"stats_at"`
	// EstimatedBytes are estimates (a fixed size per row for samples and
	// minutes, the blob sizes for the archive), null when not measured.
	EstimatedBytes *TierBytes `json:"estimated_bytes"`

	stats *Stats
}

// GrowthPerYear is the estimated growth a year under ret, nil when the
// recorder has not measured yet.
func (i Info) GrowthPerYear(ret Retention) *int64 {
	if i.stats == nil {
		return nil
	}
	g := i.stats.GrowthPerYear(ret)
	return &g
}

// Info gathers the figures for the status endpoint.
func (s *Store) Info() (Info, error) {
	var info Info
	// The size functions read the relation's file sizes, not its rows, so
	// this stays cheap however much is recorded. to_regclass is NULL for a
	// table that does not exist, which SUM skips.
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(pg_total_relation_size(to_regclass(t))), 0)::bigint
		FROM unnest($1::text[]) AS t`, recorderTables).Scan(&info.DBBytes); err != nil {
		return info, err
	}
	st, ok, err := s.State()
	if err != nil {
		return info, err
	}
	if ok {
		info.State = &st
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM metric`).Scan(&info.MetricCount); err != nil {
		return info, err
	}
	stats, ok, err := s.Stats()
	if err != nil {
		return info, err
	}
	if ok {
		at, est := stats.MeasuredAt, stats.EstimatedBytes
		info.Samples, info.Archive, info.Minutes = stats.Samples, stats.Archive, stats.Minutes
		info.StatsAt, info.EstimatedBytes, info.stats = &at, &est, &stats
	}
	return info, nil
}
