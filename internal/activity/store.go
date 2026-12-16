// Package activity stores the planner's action log: what it wrote, what it
// decided, what it skipped and why. It is separate from job_runs (which only
// records scheduled-job outcomes) so the log page can show the control path.
package activity

import (
	"database/sql"
	"fmt"
	"time"
)

const keep = 1000

type Event struct {
	ID     int64
	At     time.Time
	Kind   string // plan | control | override | guard | ai | settings
	Source string // cron | server | manual | guard | ai
	Action string // short verb, e.g. apply, trip, release
	Detail string // human-readable one line
	Result string // ok | error | skipped
	Error  string
}

type Store struct {
	db *sql.DB
}

// NewStore wraps db; the table comes from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

// Add records one event and prunes the oldest rows beyond keep.
func (s *Store) Add(e Event) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	if e.Result == "" {
		e.Result = "ok"
	}
	_, err := s.db.Exec(`INSERT INTO activity (at, kind, source, action, detail, result, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		e.At.Unix(), e.Kind, e.Source, e.Action, e.Detail, e.Result, e.Error)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM activity WHERE id NOT IN
		(SELECT id FROM activity ORDER BY id DESC LIMIT $1)`, keep)
	return err
}

// Latest returns the newest events, newest first.
func (s *Store) Latest(limit int) ([]Event, error) { return s.List("", limit) }

// List returns events of one kind (empty = all), newest first.
func (s *Store) List(kind string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT id, at, kind, source, action, detail, result, error FROM activity`
	args := []any{}
	if kind != "" {
		args = append(args, kind)
		q += fmt.Sprintf(` WHERE kind = $%d`, len(args))
	}
	args = append(args, limit)
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args))
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var (
			e  Event
			at int64
		)
		if err := rows.Scan(&e.ID, &at, &e.Kind, &e.Source, &e.Action, &e.Detail, &e.Result, &e.Error); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}
