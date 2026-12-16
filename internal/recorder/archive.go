package recorder

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"
)

// archiveUpsertSQL writes one metric-hour's blob, replacing the one stored.
const archiveUpsertSQL = `INSERT INTO archive (metric_id, hour_ts, codec, n, data) VALUES ($1, $2, $3, $4, $5)
	ON CONFLICT (metric_id, hour_ts) DO UPDATE SET codec = EXCLUDED.codec, n = EXCLUDED.n, data = EXCLUDED.data`

// ArchiveResult counts what one Archive pass wrote.
type ArchiveResult struct {
	Hours    int // metric-hours compressed
	RawHours int // raw block hours compressed
}

const (
	// archiveOverlapHours is how many hours below a stream's watermark a pass
	// re-checks, so a flush that straddles an hour boundary or a source whose
	// clock steps back a little still heals. It costs one hour per metric.
	archiveOverlapHours = 1
	// archiveFullScanEvery is how often a pass re-checks every hour that
	// still has rows in sample instead of only those at or above the
	// watermark. It is the safety net for a row that arrives much later than
	// its own hour (a clock jump), which otherwise cannot happen: samples are
	// written within one flush interval of their timestamp. Without it a pass
	// would re-read and re-decode recent_days of full-resolution data every
	// ten minutes.
	archiveFullScanEvery = 24 * time.Hour
)

// archiveState remembers how far each stream has been archived.
type archiveState struct {
	mu      sync.Mutex
	metric  map[int64]int64  // metric id -> highest hour archived
	raw     map[string]int64 // raw block name -> highest hour archived
	fullAt  time.Time        // when every hour was last reconciled
	lastRun time.Time        // when the previous pass started
}

// begin starts a pass and reports whether it must look at every hour that
// still has rows in sample. A clock that steps forward and is then corrected
// leaves the marks and fullAt in the future, where no pass would ever be due
// again — the archiver would stop for good. A pass that fails records no
// scan, so the next one reconciles in full again.
func (a *archiveState) begin(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.lastRun.IsZero() && now.Before(a.lastRun) {
		a.metric = nil
		a.raw = nil
		a.fullAt = time.Time{}
	}
	a.lastRun = now
	return a.fullAt.IsZero() || now.Sub(a.fullAt) >= archiveFullScanEvery
}

// window is the lowest hour a pass must scan for a stream whose highest
// archived hour is mark. Hours below it are already archived, unchanged.
func (a *archiveState) window(full bool, mark int64) int64 {
	if full {
		return math.MinInt64
	}
	return mark - archiveOverlapHours
}

func (a *archiveState) markMetric(id, hour int64) {
	a.mu.Lock()
	if a.metric == nil {
		a.metric = map[int64]int64{}
	}
	a.metric[id] = max(a.metric[id], hour)
	a.mu.Unlock()
}

func (a *archiveState) markRaw(name string, hour int64) {
	a.mu.Lock()
	if a.raw == nil {
		a.raw = map[string]int64{}
	}
	a.raw[name] = max(a.raw[name], hour)
	a.mu.Unlock()
}

func (a *archiveState) metricMark(id int64) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.metric[id]
}

func (a *archiveState) rawMark(name string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.raw[name]
}

func (a *archiveState) doneFull(now time.Time) {
	a.mu.Lock()
	a.fullAt = now
	a.mu.Unlock()
}

// Archive compresses every complete hour older than one hour from sample into
// archive, and raw_block into raw_archive. The archive heals itself: each pass
// compares each hour that still has rows in sample with its archive blob, value
// by value, and re-encodes the hour when a row is missing or differs, so a row
// that lands in an hour that was already archived (or replaces one in it) is
// picked up by the next pass instead of being lost when the hour is pruned. An
// hour whose archive already holds all its rows unchanged is not touched, so
// it is safe to run as often as wanted and again after a crash.
//
// A pass normally scans only the hours since the previous one (see
// archiveState): the hours below a stream's watermark were verified at an
// earlier pass and samples are written within a flush interval of their
// timestamps, so re-reading recent_days of them every ten minutes would only
// load the database the flush and the web process share. A full reconciliation runs
// every archiveFullScanEvery and after every start, so a row that still
// arrives late is not lost.
func (s *Store) Archive(now time.Time) (ArchiveResult, error) {
	return s.ArchiveContext(context.Background(), now)
}

// ArchiveContext is Archive that stops when ctx is done, between metrics and
// between hours, so a long pass cannot hold up the shutdown flush.
func (s *Store) ArchiveContext(ctx context.Context, now time.Time) (ArchiveResult, error) {
	limit := now.Add(-time.Hour).Truncate(time.Hour).UnixMilli() // hours ending at or before now − 1 h
	var res ArchiveResult
	full := s.arch.begin(now)
	ids, err := s.metricIDs()
	if err != nil {
		return res, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		n, err := s.archiveMetric(ctx, id, limit, full)
		res.Hours += n
		if err != nil {
			return res, err
		}
	}
	names, err := s.rawNames()
	if err != nil {
		return res, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		n, err := s.archiveRaw(ctx, name, limit, full)
		res.RawHours += n
		if err != nil {
			return res, err
		}
	}
	if full {
		s.arch.doneFull(now)
	}
	return res, nil
}

// mergeByTS is the union of old and fresh by timestamp, ascending; where both
// have a row for one timestamp, fresh wins.
func mergeByTS[T any](old, fresh []T, ts func(T) int64) []T {
	by := make(map[int64]T, len(old)+len(fresh))
	for _, r := range old {
		by[ts(r)] = r
	}
	for _, r := range fresh {
		by[ts(r)] = r
	}
	out := make([]T, 0, len(by))
	for _, r := range by {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b T) int { return cmp.Compare(ts(a), ts(b)) })
	return out
}

// coveredBy reports whether every row of rows is in held, unchanged.
func coveredBy[T any](held, rows []T, ts func(T) int64, same func(a, b T) bool) bool {
	by := make(map[int64]T, len(held))
	for _, r := range held {
		by[ts(r)] = r
	}
	for _, r := range rows {
		h, ok := by[ts(r)]
		if !ok || !same(h, r) {
			return false
		}
	}
	return true
}

func sampleTS(r Sample) int64     { return r.TS }
func sameSample(a, b Sample) bool { return a == b }
func rawTS(r RawSample) int64     { return r.TS }
func sameRaw(a, b RawSample) bool { return a.TS == b.TS && bytes.Equal(a.Data, b.Data) }

func (s *Store) archiveMetric(ctx context.Context, id, limitMs int64, full bool) (int, error) {
	fromHour := s.arch.window(full, s.arch.metricMark(id))
	fromMs := int64(math.MinInt64)
	if fromHour != math.MinInt64 {
		fromMs = max(fromHour*hourMs, 0)
	}
	hours, err := queryInts(s.db, `SELECT DISTINCT ts_ms / 3600000 FROM sample WHERE metric_id = $1 AND ts_ms < $2 AND ts_ms >= $3 ORDER BY 1`, id, limitMs, fromMs)
	if err != nil {
		return 0, err
	}
	done := 0
	highest := int64(math.MinInt64)
	for _, h := range hours {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		wrote, err := s.archiveSampleHour(id, h)
		if err != nil {
			return done, err
		}
		highest = max(highest, h)
		if wrote {
			done++
		}
	}
	if highest != math.MinInt64 {
		s.arch.markMetric(id, highest)
	}
	return done, nil
}

// archiveSampleHour brings one metric-hour's archive row up to date with
// sample and reports whether it wrote one.
func (s *Store) archiveSampleHour(id, h int64) (bool, error) {
	hourTS := h * 3600
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sample WHERE metric_id = $1 AND ts_ms >= $2 AND ts_ms < $3`, id, h*hourMs, (h+1)*hourMs).Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		return false, nil
	}
	var codec string
	var data []byte
	err := s.db.QueryRow(`SELECT codec, data FROM archive WHERE metric_id = $1 AND hour_ts = $2`, id, hourTS).Scan(&codec, &data)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	rows, err := s.readSamples(id, h*hourMs, (h+1)*hourMs)
	if err != nil {
		return false, err
	}
	if exists {
		// Compare values, not counts: a late write may replace a row at an
		// archived timestamp. The blob may also hold rows sample no longer
		// has (an hour that was pruned and then got a late row): keep them,
		// never shrink it.
		old, err := DecodeSamples(codec, h*hourMs, data)
		if err != nil {
			return false, fmt.Errorf("archive metric %d hour %d: %w", id, hourTS, err)
		}
		if coveredBy(old, rows, sampleTS, sameSample) {
			return false, nil // every row is archived, unchanged
		}
		rows = mergeByTS(old, rows, sampleTS)
	}
	blob, err := EncodeSamples(h*hourMs, rows)
	if err != nil {
		return false, fmt.Errorf("archive metric %d hour %d: %w", id, hourTS, err)
	}
	if _, err := s.db.Exec(archiveUpsertSQL, id, hourTS, CodecSamples, len(rows), blob); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) rawNames() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT name FROM raw_block`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) archiveRaw(ctx context.Context, name string, limitMs int64, full bool) (int, error) {
	fromHour := s.arch.window(full, s.arch.rawMark(name))
	fromMs := int64(math.MinInt64)
	if fromHour != math.MinInt64 {
		fromMs = max(fromHour*hourMs, 0)
	}
	hours, err := queryInts(s.db, `SELECT DISTINCT ts_ms / 3600000 FROM raw_block WHERE name = $1 AND ts_ms < $2 AND ts_ms >= $3 ORDER BY 1`, name, limitMs, fromMs)
	if err != nil {
		return 0, err
	}
	done := 0
	highest := int64(math.MinInt64)
	for _, h := range hours {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		wrote, err := s.archiveRawHour(name, h)
		if err != nil {
			return done, err
		}
		highest = max(highest, h)
		if wrote {
			done++
		}
	}
	if highest != math.MinInt64 {
		s.arch.markRaw(name, highest)
	}
	return done, nil
}

// archiveRawHour is archiveSampleHour for raw blocks.
func (s *Store) archiveRawHour(name string, h int64) (bool, error) {
	hourTS := h * 3600
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM raw_block WHERE name = $1 AND ts_ms >= $2 AND ts_ms < $3`, name, h*hourMs, (h+1)*hourMs).Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		return false, nil
	}
	var codec string
	var data []byte
	err := s.db.QueryRow(`SELECT codec, data FROM raw_archive WHERE name = $1 AND hour_ts = $2`, name, hourTS).Scan(&codec, &data)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	rows, err := s.readRaw(name, h*hourMs, (h+1)*hourMs)
	if err != nil {
		return false, err
	}
	if exists {
		old, err := DecodeRaw(codec, h*hourMs, data)
		if err != nil {
			return false, fmt.Errorf("archive raw %s hour %d: %w", name, hourTS, err)
		}
		if coveredBy(old, rows, rawTS, sameRaw) {
			return false, nil
		}
		rows = mergeByTS(old, rows, rawTS)
	}
	blob, err := EncodeRaw(h*hourMs, rows)
	if err != nil {
		return false, fmt.Errorf("archive raw %s hour %d: %w", name, hourTS, err)
	}
	if _, err := s.db.Exec(`INSERT INTO raw_archive (name, hour_ts, codec, n, data) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (name, hour_ts) DO UPDATE SET codec = EXCLUDED.codec, n = EXCLUDED.n, data = EXCLUDED.data`,
		name, hourTS, CodecRaw, len(rows), blob); err != nil {
		return false, err
	}
	return true, nil
}

func queryInts(db *sql.DB, q string, args ...any) ([]int64, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// readSamples returns a metric's sample rows with from <= ts < to (unix ms).
func (s *Store) readSamples(id, from, to int64) ([]Sample, error) {
	rows, err := s.db.Query(`SELECT ts_ms, value FROM sample WHERE metric_id = $1 AND ts_ms >= $2 AND ts_ms < $3 ORDER BY ts_ms`, id, from, to)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Sample
	for rows.Next() {
		var r Sample
		if err := rows.Scan(&r.TS, &r.Value); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) readRaw(name string, from, to int64) ([]RawSample, error) {
	rows, err := s.db.Query(`SELECT ts_ms, data FROM raw_block WHERE name = $1 AND ts_ms >= $2 AND ts_ms < $3 ORDER BY ts_ms`, name, from, to)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RawSample
	for rows.Next() {
		var r RawSample
		if err := rows.Scan(&r.TS, &r.Data); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneResult counts the rows one Prune pass deleted.
type PruneResult struct {
	Samples, RawBlocks, Archive, RawArchive, Minutes int64
}

func (p PruneResult) total() int64 {
	return p.Samples + p.RawBlocks + p.Archive + p.RawArchive + p.Minutes
}

// Prune deletes what is past the retention limits (autovacuum reclaims the
// space). Full-resolution rows are only deleted when they are
// past recent_days AND their whole hour is in the archive — the archive row
// holds every row sample has for that hour — so a stalled archiver, or a row
// that arrived after its hour was archived, can never cost data. Only whole
// hours are deleted, so an hour's count never shrinks under the archive's n.
// archive_days applies to the compressed hours (samples and raw blocks),
// minute_days to the roll-ups; 0 keeps them forever.
func (s *Store) Prune(now time.Time, ret Retention) (PruneResult, error) {
	return s.PruneContext(context.Background(), now, ret)
}

// PruneContext is Prune that stops when ctx is done, between metrics and
// between hours.
func (s *Store) PruneContext(ctx context.Context, now time.Time, ret Retention) (PruneResult, error) {
	var res PruneResult
	recent := max(ret.RecentDays, 1)
	cutoff := now.AddDate(0, 0, -recent).Truncate(time.Hour).UnixMilli() // whole hours only

	ids, err := s.metricIDs()
	if err != nil {
		return res, err
	}
	// One statement per hour: each is its own short transaction, so the
	// recorder's 5 s flush is never held up behind one huge delete.
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		hours, err := queryInts(s.db, `SELECT DISTINCT ts_ms / 3600000 FROM sample WHERE metric_id = $1 AND ts_ms < $2 ORDER BY 1`, id, cutoff)
		if err != nil {
			return res, err
		}
		for _, h := range hours {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			ok, err := s.sampleHourArchived(id, h)
			if err != nil {
				return res, err
			}
			if !ok {
				continue
			}
			r, err := s.db.Exec(`DELETE FROM sample WHERE metric_id = $1 AND ts_ms >= $2 AND ts_ms < $3`, id, h*hourMs, (h+1)*hourMs)
			if err != nil {
				return res, err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return res, err
			}
			res.Samples += n
		}
	}
	names, err := s.rawNames()
	if err != nil {
		return res, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		hours, err := queryInts(s.db, `SELECT DISTINCT ts_ms / 3600000 FROM raw_block WHERE name = $1 AND ts_ms < $2 ORDER BY 1`, name, cutoff)
		if err != nil {
			return res, err
		}
		for _, h := range hours {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			ok, err := s.rawHourArchived(name, h)
			if err != nil {
				return res, err
			}
			if !ok {
				continue
			}
			r, err := s.db.Exec(`DELETE FROM raw_block WHERE name = $1 AND ts_ms >= $2 AND ts_ms < $3`, name, h*hourMs, (h+1)*hourMs)
			if err != nil {
				return res, err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return res, err
			}
			res.RawBlocks += n
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if ret.ArchiveDays > 0 {
		// Whole hours: an archive row is dropped only once its whole hour is
		// past the limit.
		c := now.AddDate(0, 0, -ret.ArchiveDays).Truncate(time.Hour).Unix()
		r, err := s.db.Exec(`DELETE FROM archive WHERE hour_ts < $1`, c)
		if err != nil {
			return res, err
		}
		if res.Archive, err = r.RowsAffected(); err != nil {
			return res, err
		}
		r, err = s.db.Exec(`DELETE FROM raw_archive WHERE hour_ts < $1`, c)
		if err != nil {
			return res, err
		}
		if res.RawArchive, err = r.RowsAffected(); err != nil {
			return res, err
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if ret.MinuteDays > 0 {
		r, err := s.db.Exec(`DELETE FROM minute WHERE minute_ts < $1`, now.AddDate(0, 0, -ret.MinuteDays).Unix())
		if err != nil {
			return res, err
		}
		if res.Minutes, err = r.RowsAffected(); err != nil {
			return res, err
		}
	}
	// The space the deletes free is reused by autovacuum; nothing to give
	// back by hand.
	return res, nil
}

// sampleHourArchived reports whether the archive holds every sample row of
// the metric's hour h: its n equals the hour's row count, or (a late row in an
// hour that was already pruned) every row is in the blob.
func (s *Store) sampleHourArchived(id, h int64) (bool, error) {
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sample WHERE metric_id = $1 AND ts_ms >= $2 AND ts_ms < $3`, id, h*hourMs, (h+1)*hourMs).Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		return true, nil
	}
	var codec string
	var data []byte
	err := s.db.QueryRow(`SELECT codec, data FROM archive WHERE metric_id = $1 AND hour_ts = $2`, id, h*3600).Scan(&codec, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	held, err := DecodeSamples(codec, h*hourMs, data)
	if err != nil {
		return false, fmt.Errorf("archive metric %d hour %d: %w", id, h*3600, err)
	}
	rows, err := s.readSamples(id, h*hourMs, (h+1)*hourMs)
	if err != nil {
		return false, err
	}
	return coveredBy(held, rows, sampleTS, sameSample), nil
}

// rawHourArchived is sampleHourArchived for raw blocks.
func (s *Store) rawHourArchived(name string, h int64) (bool, error) {
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM raw_block WHERE name = $1 AND ts_ms >= $2 AND ts_ms < $3`, name, h*hourMs, (h+1)*hourMs).Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		return true, nil
	}
	var codec string
	var data []byte
	err := s.db.QueryRow(`SELECT codec, data FROM raw_archive WHERE name = $1 AND hour_ts = $2`, name, h*3600).Scan(&codec, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	held, err := DecodeRaw(codec, h*hourMs, data)
	if err != nil {
		return false, fmt.Errorf("archive raw %s hour %d: %w", name, h*3600, err)
	}
	rows, err := s.readRaw(name, h*hourMs, (h+1)*hourMs)
	if err != nil {
		return false, err
	}
	return coveredBy(held, rows, rawTS, sameRaw), nil
}

// Samples returns a metric's values with from <= t < to, oldest first: the
// full-resolution rows, and the archived hours up to the end of the hour of
// the oldest of them. The guarantee retention gives is that a sample row is
// deleted only after its hour's archive holds every row of that hour, so the
// two together are complete; where they overlap (rows still in sample that are
// also archived) a timestamp appears once, the sample row winning.
// An unknown metric has no samples, not an error.
func (s *Store) Samples(metric string, from, to time.Time) ([]Sample, error) {
	id, ok, err := s.lookupMetric(metric)
	if err != nil || !ok {
		return nil, err
	}
	fromMs, toMs := from.UnixMilli(), to.UnixMilli()
	if toMs <= fromMs {
		return nil, nil
	}
	recent, err := s.readSamples(id, fromMs, toMs)
	if err != nil {
		return nil, err
	}
	archivedTo := toMs // the archive is read for [from, archivedTo)
	if len(recent) > 0 {
		archivedTo = min(toMs, (recent[0].TS/hourMs+1)*hourMs)
	}
	var out []Sample
	if archivedTo > fromMs {
		firstHour, lastHour := fromMs/hourMs, (archivedTo-1)/hourMs
		rows, err := s.db.Query(`SELECT hour_ts, codec, data FROM archive WHERE metric_id = $1 AND hour_ts >= $2 AND hour_ts <= $3 ORDER BY hour_ts`,
			id, firstHour*3600, lastHour*3600)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var hourTS int64
			var codec string
			var data []byte
			if err := rows.Scan(&hourTS, &codec, &data); err != nil {
				return nil, err
			}
			pts, err := DecodeSamples(codec, hourTS*1000, data)
			if err != nil {
				return nil, fmt.Errorf("archive %s hour %d: %w", metric, hourTS, err)
			}
			for _, p := range pts {
				if p.TS >= fromMs && p.TS < archivedTo {
					out = append(out, p)
				}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return mergeByTS(out, recent, sampleTS), nil
}
