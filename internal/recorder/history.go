package recorder

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"solar-planner/internal/solar"
)

const (
	bucket = 30 * time.Minute
	// minCoverage is the share of a bucket's 1800 seconds that must have a
	// fresh value for the bucket to count; below it the bucket is a gap.
	minCoverage = 0.7
	// freshWindow is how old a start may be for "samples but no roll-ups yet"
	// to mean a recorder whose first minute has not closed. For a known metric
	// it is measured from that metric's OLDEST (first) sample; for a metric the
	// recorder never wrote, from the newest sample of the whole tier. It
	// matches the source's own stall window; anything older is a recording
	// that stopped or never closed a minute, and that must not pass for a
	// quiet house.
	freshWindow = 2 * time.Minute
)

// History is the planner's measured history from the local roll-ups: means over
// absolute half hours (bucket start = time.Truncate(30m)), in W (powers) and %
// (battery level). Each mean is weighted by the seconds that had a value, and
// a bucket with less than 70 % coverage is omitted — a gap, not a number.
//
// It returns ErrNoData when there are no roll-ups at all, so a recorder that
// is not running cannot pass for a quiet house. The one carve-out is a start
// whose first minute has not closed: samples and no roll-ups is an empty
// window for a moment, because a fresh install must not turn every history job
// red. It is bounded by the metric's own first sample (freshWindow, 2 minutes),
// not by "some sample is recent": a recorder that keeps writing samples for
// hours without a roll-up (a deleted minute tier, a writer that stopped
// closing minutes) is ErrNoData, not an endless empty window.
//
// A topic the recording has data for but never a row of its own — the inverter
// does not report a battery level, or the topic has no canonical metric — is
// solar.ErrNoHistory, so aggregator stores the measured level instead. An empty window for a metric that does have rows is a normal empty
// result: a healthy history can have no points in a window.
func (s *Store) History(topic string, from, to time.Time) ([]solar.HistoryPoint, error) {
	noHistory := fmt.Errorf("local history: %w: the recorder has no rows for %s", solar.ErrNoHistory, topic)
	metric, ok := CanonicalMetric(topic)
	if !ok {
		return nil, noHistory
	}
	id, known, err := s.lookupMetric(metric)
	if err != nil {
		return nil, fmt.Errorf("local history: %w", err)
	}
	has, err := s.HasMinutes()
	if err != nil {
		return nil, fmt.Errorf("local history: %w", err)
	}
	clock := time.Now
	if s.now != nil {
		clock = s.now
	}
	if !has {
		// A recorder that has started but has not closed its first minute
		// yet has samples, not roll-ups: an empty window, not "no recorder".
		// Treating that first minute as an error would make every history
		// job red for a minute after a fresh install. Anything else without
		// roll-ups (an empty recording, archive-only rows) has nothing to serve.
		first, err := s.firstSample(known, id)
		if err != nil {
			return nil, fmt.Errorf("local history: %w", err)
		}
		if !known {
			// The recorder never wrote this metric: aggregator stores the
			// measured level for it instead of leaving the curve flat — but
			// only while it is running.
			if !first.Valid || clock().Sub(time.UnixMilli(first.Int64)) > freshWindow {
				return nil, ErrNoData
			}
			return nil, noHistory
		}
		// The carve-out is one start, not any samples: it is bounded by this
		// metric's own first sample, so a recorder that keeps writing samples
		// for hours without closing a minute (a deleted or broken roll-up
		// tier) is ErrNoData rather than an empty window forever.
		if !first.Valid || clock().Sub(time.UnixMilli(first.Int64)) > freshWindow {
			return nil, ErrNoData
		}
		return nil, nil
	}
	if !known {
		return nil, noHistory
	}
	rows, err := s.db.Query(`SELECT minute_ts / 1800 AS b, SUM(n), SUM(mean * n) FROM minute
		WHERE metric_id = $1 AND minute_ts >= $2 AND minute_ts < $3 GROUP BY b ORDER BY b`,
		id, from.Truncate(bucket).Unix(), to.Unix())
	if err != nil {
		return nil, fmt.Errorf("local history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []solar.HistoryPoint
	for rows.Next() {
		var b, n int64
		var weighted float64
		if err := rows.Scan(&b, &n, &weighted); err != nil {
			return nil, fmt.Errorf("local history: %w", err)
		}
		if float64(n) < minCoverage*bucket.Seconds() {
			continue
		}
		out = append(out, solar.HistoryPoint{Start: time.Unix(b*1800, 0).UTC(), Value: weighted / float64(n)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		// An empty window is normal; a metric with no roll-up at all is not.
		var one int
		err := s.db.QueryRow(`SELECT 1 FROM minute WHERE metric_id = $1 LIMIT 1`, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, noHistory
		}
		if err != nil {
			return nil, fmt.Errorf("local history: %w", err)
		}
	}
	return out, nil
}

// SeriesPoint is one bucket of a topic's series: the coverage-weighted mean
// of its minute roll-ups and the bucket's absolute start.
type SeriesPoint struct {
	Start time.Time
	Mean  float64
}

// TopicSeries is History for any recorded topic, not just the planner's five:
// minute means weighted by the seconds each minute covered, grouped into
// absolute step-sized buckets. It serves graphs, so it is lenient where
// History is strict: a bucket with any row is plotted (a recording that
// started mid-bucket must not blank the start of a graph), a topic the
// recorder never wrote is an empty series instead of an error, and a stalled
// feed — the recorder writes no minutes without values — is a hole between
// buckets, not a flat line.
func (s *Store) TopicSeries(topic string, from, to time.Time, step time.Duration) ([]SeriesPoint, error) {
	if step < time.Minute {
		return nil, fmt.Errorf("local series: step must be at least a minute, got %s", step)
	}
	// A topic with a canonical metric reads that: the Growatt source writes
	// only the canonical name, so the topic's own rows stop at the switch.
	name := topic
	if m, ok := CanonicalMetric(topic); ok {
		name = m
	}
	id, known, err := s.lookupMetric(name)
	if err != nil {
		return nil, fmt.Errorf("local series: %w", err)
	}
	if !known {
		return nil, nil
	}
	secs := int64(step / time.Second)
	// The lower bound is the start of from's minute: a roll-up that overlaps
	// the window but began before it is in, so a "now minus 6 h" query does
	// not drop the one minute it partially covers. The bucket grouping itself
	// is absolute, so the graph's shape does not depend on from.
	rows, err := s.db.Query(`SELECT minute_ts / $1::bigint AS b, SUM(n), SUM(mean * n) FROM minute
		WHERE metric_id = $2 AND minute_ts >= $3 AND minute_ts < $4 GROUP BY b ORDER BY b`,
		secs, id, from.Truncate(time.Minute).Unix(), to.Unix())
	if err != nil {
		return nil, fmt.Errorf("local series: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SeriesPoint
	for rows.Next() {
		var b, n int64
		var weighted float64
		if err := rows.Scan(&b, &n, &weighted); err != nil {
			return nil, fmt.Errorf("local series: %w", err)
		}
		if n <= 0 {
			continue
		}
		out = append(out, SeriesPoint{Start: time.Unix(b*secs, 0).UTC(), Mean: weighted / float64(n)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("local series: %w", err)
	}
	return out, nil
}

// firstSample is when this metric was first written to the sample tier, or
// false when it has no row there. For a metric the recorder never wrote (no id
// to look up) the newest sample of the whole tier stands in, so an unknown
// topic on a running recorder stays "no history" and an empty recording stays
// ErrNoData.
func (s *Store) firstSample(known bool, id int64) (sql.NullInt64, error) {
	var first sql.NullInt64
	if known {
		err := s.db.QueryRow(`SELECT MIN(ts_ms) FROM sample WHERE metric_id = $1`, id).Scan(&first)
		return first, err
	}
	sp, err := s.spanOf("sample", "ts_ms", true)
	if err != nil || sp == nil {
		return sql.NullInt64{}, err
	}
	return sql.NullInt64{Int64: sp.To.UnixMilli(), Valid: true}, nil
}
