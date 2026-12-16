// Package jobs records when each scheduled job ran and how it went, for
// the health card.
package jobs

import (
	"database/sql"
	"errors"
	"time"
)

const (
	OK      = "ok"
	Skipped = "skipped"
	Failed  = "failed"
)

// keep is how many runs are kept per job.
const keep = 500

type Run struct {
	Job, Source       string
	Started, Finished time.Time
	Status, Message   string
}

func (r Run) Duration() time.Duration { return r.Finished.Sub(r.Started) }

type Store struct{ db *sql.DB }

// NewStore wraps db; the tables come from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

func (s *Store) Record(r Run) error {
	_, err := s.db.Exec(`INSERT INTO job_runs (job, source, started, finished, status, message) VALUES ($1, $2, $3, $4, $5, $6)`,
		r.Job, r.Source, r.Started.UnixMilli(), r.Finished.UnixMilli(), r.Status, r.Message)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM job_runs WHERE job = $1 AND id <= (
		SELECT id FROM job_runs WHERE job = $1 ORDER BY id DESC LIMIT 1 OFFSET $2)`, r.Job, keep)
	return err
}

// Health is the latest state of one job.
type Health struct {
	Last        Run
	HasRun      bool
	LastOK      time.Time // last run that wasn't a failure
	LastFailure Run
	Failures24h int
	Runs24h     int
}

// SetEnabled marks a job as scheduled (true) or stopped by the user (false).
// The scheduled runs (the job commands with -scheduled or -loop) read it
// before each run, so a stop takes effect at the next scheduled time and
// survives restarts.
func (s *Store) SetEnabled(job string, enabled bool) error {
	flag := 0
	if enabled {
		flag = 1
	}
	_, err := s.db.Exec(`INSERT INTO job_state (job, enabled, updated) VALUES ($1, $2, $3)
		ON CONFLICT (job) DO UPDATE SET enabled = EXCLUDED.enabled, updated = EXCLUDED.updated`,
		job, flag, time.Now().UnixMilli())
	return err
}

// Enabled reports whether job is scheduled. A job with no row (never touched,
// or new since the table was created) is enabled.
func (s *Store) Enabled(job string) (bool, error) {
	var enabled bool
	err := s.db.QueryRow(`SELECT enabled FROM job_state WHERE job = $1`, job).Scan(&enabled)
	switch {
	case err == nil:
		return enabled, nil
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	default:
		return false, err
	}
}

// EnabledMap is the enabled flag for every job that has a row; jobs missing
// from the map are enabled.
func (s *Store) EnabledMap() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT job, enabled FROM job_state`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var job string
		var enabled bool
		if err := rows.Scan(&job, &enabled); err != nil {
			return nil, err
		}
		out[job] = enabled
	}
	return out, rows.Err()
}

// Health returns the latest state per job name.
func (s *Store) Health(now time.Time) (map[string]Health, error) {
	out := map[string]Health{}
	rows, err := s.db.Query(`SELECT job, source, started, finished, status, message FROM job_runs
		WHERE id IN (SELECT MAX(id) FROM job_runs GROUP BY job)
		   OR id IN (SELECT MAX(id) FROM job_runs WHERE status = 'failed' GROUP BY job)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r Run
		var st, fin int64
		if err := rows.Scan(&r.Job, &r.Source, &st, &fin, &r.Status, &r.Message); err != nil {
			return nil, err
		}
		r.Started, r.Finished = time.UnixMilli(st), time.UnixMilli(fin)
		h := out[r.Job]
		if r.Status == Failed && (h.LastFailure.Started.IsZero() || r.Started.After(h.LastFailure.Started)) {
			h.LastFailure = r
		}
		if !h.HasRun || r.Started.After(h.Last.Started) {
			h.Last, h.HasRun = r, true
		}
		out[r.Job] = h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows2, err := s.db.Query(`SELECT job,
			MAX(CASE WHEN status != 'failed' THEN started END),
			SUM(CASE WHEN status = 'failed' AND started >= $1 THEN 1 ELSE 0 END),
			SUM(CASE WHEN started >= $1 THEN 1 ELSE 0 END)
		FROM job_runs GROUP BY job`, now.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows2.Close() }()
	for rows2.Next() {
		var job string
		var lastOK sql.NullInt64
		var fails, runs int
		if err := rows2.Scan(&job, &lastOK, &fails, &runs); err != nil {
			return nil, err
		}
		h := out[job]
		if lastOK.Valid {
			h.LastOK = time.UnixMilli(lastOK.Int64)
		}
		h.Failures24h, h.Runs24h = fails, runs
		out[job] = h
	}
	return out, rows2.Err()
}
