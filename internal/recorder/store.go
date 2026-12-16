package recorder

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNoData is returned by History when the local recorder has nothing to
// serve: the recorder's tables hold no roll-ups and no recent samples (the
// minute tier is what History reads; samples stand in only for the first
// minute after a start), or the recording stopped. Callers must surface it; it
// is never a reason to read another source silently.
var ErrNoData = errors.New("the local recorder has no history yet (no rolled-up minutes, no minute in progress)")

// minuteUpsertTail merges a minute roll-up into the row already stored for it
// (a restart inside a minute, or an import over a live minute). Every
// right-hand side reads the OLD row (minute.*), so n in the mean is the old n.
// n is the seconds of the minute that had a value and never passes 60; a
// complete row is left alone. The incoming side is weighted by the seconds it
// can add (LEAST(EXCLUDED.n, 60 - n)), not by its own n: a full imported
// minute merged into a row with 40 s contributes only the 20 s the row lacked.
// min and max deliberately merge the whole incoming minute (those extremes
// were really seen) while the mean counts only the seconds the row lacked; for
// an import the incoming mean stands in for those missing seconds, an
// approximation.
const minuteUpsertTail = `ON CONFLICT (metric_id, minute_ts) DO UPDATE SET
		mean = CASE WHEN minute.n >= 60 THEN minute.mean
			ELSE (minute.mean * minute.n + EXCLUDED.mean * LEAST(EXCLUDED.n, 60 - minute.n)) / (minute.n + LEAST(EXCLUDED.n, 60 - minute.n)) END,
		min  = CASE WHEN minute.n >= 60 THEN minute.min ELSE LEAST(minute.min, EXCLUDED.min) END,
		max  = CASE WHEN minute.n >= 60 THEN minute.max ELSE GREATEST(minute.max, EXCLUDED.max) END,
		n    = LEAST(minute.n + EXCLUDED.n, 60)`

const minuteInsertHead = `INSERT INTO minute (metric_id, minute_ts, n, mean, min, max)`

// recorderTables are the tables the recorder owns (its schema is in the
// shared database's migrations). Info sums their size.
var recorderTables = []string{
	"metric", "sample", "minute", "live_start", "archive", "raw_block", "raw_archive",
	"recorder_stats", "recorder_state",
}

// Store is the recording: the recorder service writes it, the web process and
// the commands read it. It lives in the shared PostgreSQL database, so a Store
// is only a view over a pool the caller owns (and closes).
type Store struct {
	db *sql.DB

	mu       sync.Mutex       // guards metricID
	metricID map[string]int64 // cache; ids never change

	// arch says how far each stream is archived, so a maintenance pass costs
	// the hours since the last one instead of recent_days of them. It is
	// in memory: the first pass after a start reconciles everything.
	arch archiveState

	// now is the clock History's fresh-install window reads; nil is time.Now.
	// Tests set it instead of sleeping.
	now func() time.Time
}

// New is the recording in d, whose schema the migrations already created. It
// does not take ownership of d: the caller closes the pool.
func New(d *sql.DB) *Store {
	return &Store{db: d, metricID: map[string]int64{}}
}

// lookupMetric returns a metric's id, or false when it was never recorded.
func (s *Store) lookupMetric(name string) (int64, bool, error) {
	s.mu.Lock()
	id, ok := s.metricID[name]
	s.mu.Unlock()
	if ok {
		return id, true, nil
	}
	err := s.db.QueryRow(`SELECT id FROM metric WHERE name = $1`, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	s.mu.Lock()
	s.metricID[name] = id
	s.mu.Unlock()
	return id, true, nil
}

// metricIDs lists every recorded metric.
func (s *Store) metricIDs() (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT id, name FROM metric`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[name] = id
	}
	return out, rows.Err()
}

// What the recorder is doing, as the settings card and the health row show it.
const (
	PhaseRunning = "running" // readings are arriving
	PhaseWaiting = "waiting" // nothing to connect to yet (no inverter address entered, or it was cleared)
	PhaseStalled = "stalled" // connected, but the source has been silent for too long
	PhaseError   = "error"   // the source failed; LastError says why
)

// State is the recorder_state row.
type State struct {
	Source      string    `json:"source"`
	Connected   bool      `json:"connected"`
	Phase       string    `json:"phase"`
	LastReading time.Time `json:"last_reading"` // zero before the first reading
	LastError   string    `json:"last_error"`
	StartedAt   time.Time `json:"started_at"`
}

// State reads the recorder_state row; ok is false when the recorder never ran.
func (s *Store) State() (st State, ok bool, err error) {
	var conn int
	var last, started int64
	err = s.db.QueryRow(`SELECT source, connected, phase, last_reading_ms, last_error, started_ms FROM recorder_state WHERE id = 1`).
		Scan(&st.Source, &conn, &st.Phase, &last, &st.LastError, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, err
	}
	st.Connected = conn != 0
	if last > 0 {
		st.LastReading = time.UnixMilli(last).UTC()
	}
	st.StartedAt = time.UnixMilli(started).UTC()
	return st, true, nil
}

// hasRows reports whether table has any row.
func (s *Store) hasRows(table string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM ` + table + ` LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// HasData reports whether any tier (1-minute roll-ups, full-resolution
// samples, archived hours or raw blocks) holds a row. It says whether the
// recording has anything at all; History serves minutes, or samples younger
// than freshWindow for a metric whose first minute has not closed yet.
func (s *Store) HasData() (bool, error) {
	for _, table := range []string{"minute", "sample", "archive", "raw_block", "raw_archive"} {
		has, err := s.hasRows(table)
		if err != nil || has {
			return has, err
		}
	}
	return false, nil
}

// HasMinutes reports whether any 1-minute roll-up exists: the history the
// planner reads.
func (s *Store) HasMinutes() (bool, error) { return s.hasRows("minute") }

// execer is what insertRows runs on: a transaction or the pool.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

const (
	// maxParams is PostgreSQL's limit of bind parameters in one statement.
	maxParams = 65535
	// maxRowsPerInsert bounds one statement's VALUES list well below that,
	// so a statement stays a size the server parses quickly.
	maxRowsPerInsert = 1000
)

// insertRows writes rows (width values each) as multi-row INSERTs: head is
// "INSERT INTO t (cols)", tail the ON CONFLICT clause. One statement per chunk
// keeps a flush at a few round trips instead of one per row, and each chunk
// stays under PostgreSQL's parameter limit. With a DO UPDATE tail a statement
// must not name one key twice (PostgreSQL refuses to update a row twice in one
// command), so callers pass rows with unique keys (lastPerKey, uniqueRuns). It
// returns the rows inserted or updated.
func insertRows(ex execer, head, tail string, width int, rows [][]any) (int64, error) {
	per := min(maxParams/width, maxRowsPerInsert)
	var total int64
	var b strings.Builder
	for len(rows) > 0 {
		chunk := rows[:min(per, len(rows))]
		rows = rows[len(chunk):]
		b.Reset()
		b.WriteString(head)
		b.WriteString(" VALUES ")
		args := make([]any, 0, len(chunk)*width)
		for i, r := range chunk {
			if len(r) != width {
				return total, fmt.Errorf("insert: row has %d values, want %d", len(r), width)
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteByte('(')
			for j, v := range r {
				if j > 0 {
					b.WriteString(", ")
				}
				args = append(args, v)
				b.WriteByte('$')
				b.WriteString(strconv.Itoa(len(args)))
			}
			b.WriteByte(')')
		}
		b.WriteByte(' ')
		b.WriteString(tail)
		res, err := ex.Exec(b.String(), args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// lastPerKey keeps the last row of each key, which is what writing the rows
// one by one with a replacing upsert leaves behind.
func lastPerKey[T any, K comparable](rows []T, key func(T) K) []T {
	at := make(map[K]int, len(rows))
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		k := key(r)
		if i, ok := at[k]; ok {
			out[i] = r
			continue
		}
		at[k] = len(out)
		out = append(out, r)
	}
	return out
}

// uniqueRuns cuts rows into consecutive runs in which no key repeats, for a
// merging upsert: rows of one key must be applied one after the other, in
// order, so a repeat starts the next statement. Each run is sorted by cmpKey,
// so concurrent writers take the row locks in one order and do not deadlock.
func uniqueRuns[T any, K comparable](rows []T, key func(T) K, cmpKey func(a, b T) int) [][]T {
	rows = slices.Clone(rows) // sorted below; the caller's order must stay
	var out [][]T
	seen := map[K]bool{}
	start := 0
	for i, r := range rows {
		k := key(r)
		if seen[k] {
			out = append(out, rows[start:i])
			start = i
			clear(seen)
		}
		seen[k] = true
	}
	if start < len(rows) {
		out = append(out, rows[start:])
	}
	for _, run := range out {
		slices.SortFunc(run, cmpKey)
	}
	return out
}

// metricIDTx is lookupMetric and the recorder's "insert if missing" for one
// transaction. A name that is not cached yet is inserted (or found) inside the
// transaction, so the row commits with the rows that use it, and the caller
// remembers it after commit. ON CONFLICT DO NOTHING waits for another
// transaction inserting the same name and then skips; the SELECT, a new
// statement, sees that row once it committed.
func (s *Store) metricIDTx(tx *sql.Tx, name string) (int64, error) {
	s.mu.Lock()
	id, ok := s.metricID[name]
	s.mu.Unlock()
	if ok {
		return id, nil
	}
	if _, err := tx.Exec(`INSERT INTO metric (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`, name); err != nil {
		return 0, err
	}
	if err := tx.QueryRow(`SELECT id FROM metric WHERE name = $1`, name).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// rememberMetric caches a committed metric id.
func (s *Store) rememberMetric(name string, id int64) {
	s.mu.Lock()
	s.metricID[name] = id
	s.mu.Unlock()
}
