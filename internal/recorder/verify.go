package recorder

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

// Metrics lists the recorded metric names, sorted.
func (s *Store) Metrics() ([]string, error) {
	ids, err := s.metricIDs()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ids))
	for n := range ids {
		names = append(names, n)
	}
	slices.Sort(names)
	return names, nil
}

// archivedThrough is the end of a metric's newest archived hour; false when
// it has no archive row.
func (s *Store) archivedThrough(metric string) (time.Time, bool, error) {
	id, ok, err := s.lookupMetric(metric)
	if err != nil || !ok {
		return time.Time{}, false, err
	}
	var hour sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(hour_ts) FROM archive WHERE metric_id = $1`, id).Scan(&hour); err != nil {
		return time.Time{}, false, err
	}
	if !hour.Valid {
		return time.Time{}, false, nil
	}
	return time.Unix(hour.Int64, 0).UTC().Add(time.Hour), true, nil
}

// SeriesCheck is what Verify found in one metric's window.
type SeriesCheck struct {
	Metric string
	Rows   int
	Newest time.Time // zero when there are no rows
	// ArchivedTo is the end of the metric's last archived hour (zero: none).
	ArchivedTo time.Time
	// MissingHours are the hours before ArchivedTo, from the first hour with a
	// row on, that have no row at all.
	MissingHours []time.Time
	// Backwards counts rows whose timestamp is earlier than the previous
	// one's, Duplicates rows with the same timestamp as the previous one, in
	// each source (sample rows, every archive blob) on its own.
	Backwards, Duplicates int
	// CountMismatch counts archive blobs whose decoded row count differs from
	// the n column.
	CountMismatch int
}

// Broken is true when the series is not strictly ascending: a defect, unlike
// a gap, which can be a quiet unit.
func (c SeriesCheck) Broken() bool { return c.Backwards > 0 || c.Duplicates > 0 || c.CountMismatch > 0 }

// checkSeries inspects one series of rows (merged by Samples, or one source) for the window ending
// at to; archivedTo is the end of the last archived hour (zero: none).
func checkSeries(metric string, rows []Sample, archivedTo time.Time) SeriesCheck {
	c := SeriesCheck{Metric: metric, Rows: len(rows), ArchivedTo: archivedTo}
	if len(rows) == 0 {
		return c
	}
	hours := map[int64]bool{}
	prev := rows[0].TS
	for i, r := range rows {
		if i > 0 {
			switch {
			case r.TS < prev:
				c.Backwards++
			case r.TS == prev:
				c.Duplicates++
			}
		}
		prev = r.TS
		if r.TS > c.Newest.UnixMilli() {
			c.Newest = time.UnixMilli(r.TS).UTC()
		}
		hours[r.TS/hourMs] = true
	}
	if !archivedTo.IsZero() {
		first := rows[0].TS / hourMs
		for _, r := range rows {
			first = min(first, r.TS/hourMs)
		}
		for h := first; h < archivedTo.UnixMilli()/hourMs; h++ {
			if !hours[h] {
				c.MissingHours = append(c.MissingHours, time.UnixMilli(h*hourMs).UTC())
			}
		}
	}
	return c
}

// sourceRows are a metric's rows as stored, per source and without the merge
// Samples does: the sample rows of the window, and every archive blob of an
// hour of the window as decoded (a whole hour, so a defect in a part of it
// outside the window is still seen). blobs lists the blobs in hour order with
// the row count each claims in its n column.
type sourceRows struct {
	sample []Sample
	blobs  []archiveBlob
}

type archiveBlob struct {
	hourTS int64
	n      int64
	rows   []Sample
}

func (s *Store) sourceRows(name string, from, to time.Time) (sourceRows, error) {
	var out sourceRows
	id, ok, err := s.lookupMetric(name)
	if err != nil || !ok {
		return out, err
	}
	fromMs, toMs := from.UnixMilli(), to.UnixMilli()
	if out.sample, err = s.readSamples(id, fromMs, toMs); err != nil {
		return out, err
	}
	rows, err := s.db.Query(`SELECT hour_ts, n, codec, data FROM archive WHERE metric_id = $1 AND hour_ts >= $2 AND hour_ts <= $3 ORDER BY hour_ts`,
		id, (fromMs/hourMs)*3600, ((toMs-1)/hourMs)*3600)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var b archiveBlob
		var codec string
		var data []byte
		if err := rows.Scan(&b.hourTS, &b.n, &codec, &data); err != nil {
			return out, err
		}
		if b.rows, err = DecodeSamples(codec, b.hourTS*1000, data); err != nil {
			return out, fmt.Errorf("archive %s hour %d: %w", name, b.hourTS, err)
		}
		out.blobs = append(out.blobs, b)
	}
	return out, rows.Err()
}

// Verify checks the last hours up to now for every metric. Ordering and
// repeats are checked on the SOURCE data: the sample rows, and each archive
// blob as decoded, because the merged result of Samples is sorted and
// de-duplicated by construction and could never show them. The merged result
// is used for what it is for: the newest row, the row count and the
// continuity report (an archived row or samples for every hour up to the end
// of the last archived one). An archive blob that does not hold the number of
// rows its n column says is counted with the ordering defects.
func (s *Store) Verify(now time.Time, hours int) ([]SeriesCheck, error) {
	if hours < 1 {
		return nil, errors.New("hours must be at least 1")
	}
	names, err := s.Metrics()
	if err != nil {
		return nil, err
	}
	from := now.Add(-time.Duration(hours) * time.Hour)
	var out []SeriesCheck
	for _, name := range names {
		merged, err := s.Samples(name, from, now)
		if err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		src, err := s.sourceRows(name, from, now)
		if err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		through, _, err := s.archivedThrough(name)
		if err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		if through.After(now) {
			through = now.Truncate(time.Hour)
		}
		c := checkSeries(name, merged, through)
		add := func(rows []Sample) {
			o := checkSeries(name, rows, time.Time{})
			c.Backwards += o.Backwards
			c.Duplicates += o.Duplicates
		}
		add(src.sample)
		for _, b := range src.blobs {
			add(b.rows)
			if int64(len(b.rows)) != b.n {
				c.CountMismatch++
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// VerifyReport prints one line per metric and returns an error when any has a
// backwards step or a duplicate timestamp. Missing hours are reported but are
// not an error: a unit can be quiet.
func VerifyReport(w io.Writer, checks []SeriesCheck, now time.Time, hours int) error {
	_, _ = fmt.Fprintf(w, "local recorder, last %d h up to %s (ordering checked per source, continuity through Store.Samples)\n", hours, now.UTC().Format("2006-01-02 15:04"))
	if len(checks) == 0 {
		_, _ = fmt.Fprintln(w, "no metrics recorded")
		return nil
	}
	broken := 0
	for _, c := range checks {
		newest, archive := "none", "nothing archived"
		if !c.Newest.IsZero() {
			newest = c.Newest.Format("2006-01-02 15:04:05")
		}
		if !c.ArchivedTo.IsZero() {
			archive = "archived to " + c.ArchivedTo.Format("2006-01-02 15:04")
		}
		cont := "continuous"
		switch {
		case c.ArchivedTo.IsZero():
			cont = "continuity n/a"
		case len(c.MissingHours) > 0:
			cont = fmt.Sprintf("GAP: %d hour(s) without rows, first %s", len(c.MissingHours), c.MissingHours[0].Format("2006-01-02 15:04"))
		}
		order := ""
		if c.Broken() {
			broken++
			order = fmt.Sprintf("  BROKEN: %d backwards, %d duplicate, %d archive count mismatch", c.Backwards, c.Duplicates, c.CountMismatch)
		}
		_, _ = fmt.Fprintf(w, "%-40s rows %7d  newest %s  %s  %s%s\n", c.Metric, c.Rows, newest, archive, cont, order)
	}
	if broken > 0 {
		return fmt.Errorf("%d metric(s) are broken (rows out of order, repeated, or an archive row count that is wrong)", broken)
	}
	return nil
}
