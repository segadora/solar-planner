package planner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

type Store struct {
	settingsMu sync.Mutex // UpdateSettings
	db         *sql.DB
}

// NewStore wraps db; the tables come from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

// PlanDoc returns the stored plan, or nil when none has been made yet.
func (s *Store) PlanDoc() (*Doc, error) {
	var raw string
	err := s.db.QueryRow(`SELECT doc FROM planner_plan WHERE id = 1`).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d Doc
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, fmt.Errorf("read stored plan: %w", err)
	}
	return &d, nil
}

// SavePlanDoc replaces the stored plan.
func (s *Store) SavePlanDoc(d *Doc) error {
	if d == nil {
		return errors.New("there is no plan to save")
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("encode plan: %w", err)
	}
	_, err = s.db.Exec(`INSERT INTO planner_plan (id, created_at, doc) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET created_at = EXCLUDED.created_at, doc = EXCLUDED.doc`,
		d.CreatedAt.Unix(), string(raw))
	return err
}

// GuardState is the stored overcurrent guard state.
type GuardState struct {
	Tripped bool
	Since   time.Time // when the current trip began; zero when not tripped
	Reason  string
}

// GuardState returns the stored guard state; no row means not tripped.
func (s *Store) GuardState() (GuardState, error) {
	var tripped, since int64
	var reason string
	err := s.db.QueryRow(`SELECT tripped, since, reason FROM guard_state WHERE id = 1`).Scan(&tripped, &since, &reason)
	if err == sql.ErrNoRows {
		return GuardState{}, nil
	}
	if err != nil {
		return GuardState{}, err
	}
	if tripped == 0 {
		return GuardState{}, nil
	}
	return GuardState{Tripped: true, Since: time.Unix(since, 0), Reason: reason}, nil
}

// SetGuardTripped marks the guard tripped. It is one upsert (web and cron
// share the row). A trip that is already stored is left as it is, so its
// start and the reason it tripped survive the guard's re-assert every check.
func (s *Store) SetGuardTripped(now time.Time, reason string) error {
	_, err := s.db.Exec(`INSERT INTO guard_state (id, tripped, since, reason, updated_at, skip_logged) VALUES (1, 1, $1, $2, $1, 0)
		ON CONFLICT (id) DO UPDATE SET
			tripped = 1, since = EXCLUDED.since, reason = EXCLUDED.reason, updated_at = EXCLUDED.updated_at, skip_logged = 0
		WHERE guard_state.tripped = 0`,
		now.Unix(), reason)
	return err
}

// ClearGuardTripped marks the guard not tripped (one statement; a no-op when
// it already is). cleared is true when a stored trip was actually cleared.
func (s *Store) ClearGuardTripped(now time.Time) (cleared bool, err error) {
	res, err := s.db.Exec(`UPDATE guard_state SET tripped = 0, updated_at = $1 WHERE id = 1 AND tripped = 1`, now.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ClaimGuardSkipLog says whether the caller should log the "skipped: guard
// tripped" row for the current trip: true for the first caller after the trip
// began (cron processes share the row), false for every later one.
func (s *Store) ClaimGuardSkipLog() (bool, error) {
	res, err := s.db.Exec(`UPDATE guard_state SET skip_logged = 1 WHERE id = 1 AND tripped = 1 AND skip_logged = 0`)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Settings returns the saved settings, falling back to defaults for
// anything not saved yet.
func (s *Store) Settings() (Settings, error) {
	st := DefaultSettings()
	var raw string
	err := s.db.QueryRow(`SELECT settings FROM planner_settings WHERE id = 1`).Scan(&raw)
	if err == sql.ErrNoRows {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return st, err
	}
	return st, nil
}

// UpdateSettings changes the saved settings, one change at a time, so changes
// made at once don't undo each other. An error from change saves nothing.
func (s *Store) UpdateSettings(change func(*Settings) error) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	st, err := s.Settings()
	if err != nil {
		return err
	}
	if err := change(&st); err != nil {
		return err
	}
	return s.SaveSettings(st)
}

func (s *Store) SaveSettings(st Settings) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO planner_settings (id, settings) VALUES (1, $1)
		ON CONFLICT (id) DO UPDATE SET settings = EXCLUDED.settings`, string(raw))
	return err
}

type LoadPoint struct {
	PeriodEnd time.Time
	KW        float64
}

func (s *Store) SaveLoad(ps []LoadPoint, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO load_history (period_end, kw, fetched_at) VALUES ($1, $2, $3)
		ON CONFLICT (period_end) DO UPDATE SET kw = EXCLUDED.kw, fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range ps {
		if _, err := stmt.Exec(p.PeriodEnd.Unix(), p.KW, at.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) LatestLoad() (time.Time, error) {
	var ts sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(period_end) FROM load_history`).Scan(&ts); err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

func (s *Store) Load(from, to time.Time) ([]LoadPoint, error) {
	rows, err := s.db.Query(`SELECT period_end, kw FROM load_history
		WHERE period_end > $1 AND period_end <= $2 ORDER BY period_end`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LoadPoint
	for rows.Next() {
		var ts int64
		var p LoadPoint
		if err := rows.Scan(&ts, &p.KW); err != nil {
			return nil, err
		}
		p.PeriodEnd = time.Unix(ts, 0).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// SOCPoint is a measured battery state of charge ending at PeriodEnd.
type SOCPoint struct {
	PeriodEnd time.Time
	Pct       float64 // 0–100
}

func (s *Store) SaveSOC(ps []SOCPoint, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO soc_history (period_end, pct, fetched_at) VALUES ($1, $2, $3)
		ON CONFLICT (period_end) DO UPDATE SET pct = EXCLUDED.pct, fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range ps {
		if _, err := stmt.Exec(p.PeriodEnd.Unix(), p.Pct, at.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveSOCSample stores a measured level for a half hour the device has not
// recorded one for, e.g. from a unit in local mode whose history has no
// battery level at all. Unlike SaveSOC it never replaces an existing point:
// a single sampled level must not overwrite a recorded period mean. It
// reports whether it stored anything.
func (s *Store) SaveSOCSample(p SOCPoint, at time.Time) (bool, error) {
	res, err := s.db.Exec(`INSERT INTO soc_history (period_end, pct, fetched_at) VALUES ($1, $2, $3)
		ON CONFLICT (period_end) DO NOTHING`, p.PeriodEnd.Unix(), p.Pct, at.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// HasSOC reports whether the half hour ending at periodEnd already has a
// point, recorded or sampled.
func (s *Store) HasSOC(periodEnd time.Time) (bool, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM soc_history WHERE period_end = $1`, periodEnd.Unix()).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) LatestSOC() (time.Time, error) {
	var ts sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(period_end) FROM soc_history`).Scan(&ts); err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

func (s *Store) SOC(from, to time.Time) ([]SOCPoint, error) {
	rows, err := s.db.Query(`SELECT period_end, pct FROM soc_history
		WHERE period_end > $1 AND period_end <= $2 ORDER BY period_end`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SOCPoint
	for rows.Next() {
		var ts int64
		var p SOCPoint
		if err := rows.Scan(&ts, &p.Pct); err != nil {
			return nil, err
		}
		p.PeriodEnd = time.Unix(ts, 0).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// ModeSpan is a stretch of time automatic control ran one mode.
type ModeSpan struct {
	Start, End           time.Time
	Mode                 string
	Class, Label, Source string
}

const (
	modeRecordGap  = 5 * time.Minute // longest gap a span is extended across
	modeRecordStep = time.Minute     // what one recording covers
	modeRetention  = 30 * 24 * time.Hour
)

// modeRecordTimeout is the longest a recording may wait for the database
// (a variable so a test can shorten it).
var modeRecordTimeout = 2 * time.Second

// modeLock is the advisory lock key that serializes mode recordings.
const modeLock = 0x6d_6f_64_65 // "mode"

// afterModeBegin runs right after the transaction took modeLock; tests use
// it to let the deadline expire inside the transaction.
var afterModeBegin = func() {}

// RecordMode notes that mode ran at at. Recording the same class and source
// again within five minutes extends the latest span; anything else starts a
// new span and trims the previous one so spans never overlap.
func (s *Store) RecordMode(at time.Time, mode Mode, class, label, source string) (err error) {
	// The web and cron processes share the table, so the read-modify-write
	// must hold a lock from the first read: a transaction-scoped advisory
	// lock, released by the commit or rollback.
	// The history is display-only: give up after a short wait rather than
	// queue behind a long query or the other process's lock.
	ctx, cancel := context.WithTimeout(context.Background(), modeRecordTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// database/sql also rolls back by itself once ctx expires, and discards a
	// connection a cancelled query left in an unknown state.
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, modeLock); err != nil {
		return err
	}
	afterModeBegin()
	if err = recordMode(ctx, tx, at, mode, class, label, source); err != nil {
		return err
	}
	return tx.Commit()
}

func recordMode(ctx context.Context, tx *sql.Tx, at time.Time, mode Mode, class, label, source string) error {
	var id, start, end int64
	var lastClass, lastSource string
	err := tx.QueryRowContext(ctx, `SELECT id, start, "end", class, source FROM mode_history
		ORDER BY "end" DESC, id DESC LIMIT 1`).Scan(&id, &start, &end, &lastClass, &lastSource)
	have := err == nil
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	atU, newEnd := at.Unix(), at.Add(modeRecordStep).Unix()
	// A recording older than the start of the latest span (two writers whose
	// applies finished out of order, or clock skew between them) can't be
	// placed without overlapping newer history: drop it.
	var latestStart int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(start), 0) FROM mode_history`).Scan(&latestStart); err != nil {
		return err
	}
	if atU < max(start, latestStart) {
		return nil
	}
	if have && lastClass == class && lastSource == source && atU-end <= int64(modeRecordGap/time.Second) {
		if newEnd > end {
			if _, err := tx.ExecContext(ctx, `UPDATE mode_history SET "end" = $1 WHERE id = $2`, newEnd, id); err != nil {
				return err
			}
		}
		return nil
	}
	// Trim every span still open past at, not just the latest, so no two
	// rows ever cover the same moment. All of them start at or before at
	// (checked above), so none becomes negative.
	if _, err := tx.ExecContext(ctx, `UPDATE mode_history SET "end" = $1 WHERE "end" > $1`, atU); err != nil {
		return err
	}
	// A span that started at at itself is now empty: the new one replaces it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM mode_history WHERE "end" <= start`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mode_history (start, "end", mode, class, label, source)
		VALUES ($1, $2, $3, $4, $5, $6)`, atU, newEnd, mode.String(), class, label, source); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM mode_history WHERE "end" < $1`, at.Add(-modeRetention).Unix())
	return err
}

// ModeHistory returns the recorded spans that overlap [from, to), by start.
func (s *Store) ModeHistory(from, to time.Time) ([]ModeSpan, error) {
	rows, err := s.db.Query(`SELECT start, "end", mode, class, label, source FROM mode_history
		WHERE "end" > $1 AND start < $2 ORDER BY start`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ModeSpan
	for rows.Next() {
		var a, b int64
		var m ModeSpan
		if err := rows.Scan(&a, &b, &m.Mode, &m.Class, &m.Label, &m.Source); err != nil {
			return nil, err
		}
		m.Start, m.End = time.Unix(a, 0).UTC(), time.Unix(b, 0).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}
