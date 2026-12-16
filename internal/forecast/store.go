package forecast

import (
	"database/sql"
	"errors"
	"time"
)

type Store struct {
	db *sql.DB
}

// NewStore wraps db; the tables come from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

// SavePeriods upserts forecast periods. Newer fetches overwrite older values
// for the same period; periods no longer returned by Solcast (the past) are kept.
func (s *Store) SavePeriods(resourceID string, periods []Period, fetchedAt time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO forecast
		(resource_id, period_end, pv_estimate, pv_estimate10, pv_estimate90, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (resource_id, period_end) DO UPDATE SET
			pv_estimate = EXCLUDED.pv_estimate,
			pv_estimate10 = EXCLUDED.pv_estimate10,
			pv_estimate90 = EXCLUDED.pv_estimate90,
			fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range periods {
		if _, err := stmt.Exec(resourceID, p.PeriodEnd.Unix(), p.PVEstimate, p.PVEstimate10, p.PVEstimate90, fetchedAt.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LogFetch records one forecast call. keyID identifies the API key (KeyID);
// a fetchErr wrapping ErrRateLimited is marked as a 429.
func (s *Store) LogFetch(resourceID, keyID string, at time.Time, periods int, fetchErr error) error {
	var errText any
	if fetchErr != nil {
		errText = fetchErr.Error()
	}
	_, err := s.db.Exec(`INSERT INTO fetch_log (resource_id, fetched_at, ok, periods, error, rate_limited, key_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		resourceID, at.Unix(), flag(fetchErr == nil), periods, errText, flag(errors.Is(fetchErr, ErrRateLimited)), keyID)
	return err
}

// LastAttempt returns the time of the most recent fetch attempt (zero if none).
func (s *Store) LastAttempt(resourceID string) (time.Time, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(fetched_at) FROM fetch_log WHERE resource_id = $1`, resourceID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

// LastSuccess returns the time of the most recent successful fetch (zero if none).
func (s *Store) LastSuccess(resourceID string) (time.Time, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(fetched_at) FROM fetch_log WHERE resource_id = $1 AND ok = 1`, resourceID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

// LastError returns the error text of the latest attempt, if it failed.
func (s *Store) LastError(resourceID string) (string, error) {
	var ok bool
	var msg sql.NullString
	err := s.db.QueryRow(`SELECT ok, error FROM fetch_log WHERE resource_id = $1 ORDER BY id DESC LIMIT 1`, resourceID).Scan(&ok, &msg)
	if err == sql.ErrNoRows || ok {
		return "", nil
	}
	return msg.String, err
}

// AttemptsSince counts fetch attempts (all API calls) since t.
func (s *Store) AttemptsSince(t time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM fetch_log WHERE fetched_at >= $1`, t.Unix()).Scan(&n)
	return n, err
}

// RateLimitedSince returns the time of the latest call since t that Solcast
// answered with HTTP 429 for the API key keyID (zero if none). It spans every
// site, because the quota belongs to the key, and ignores other keys, so a
// replaced key is not held back by the old one's 429.
func (s *Store) RateLimitedSince(t time.Time, keyID string) (time.Time, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(fetched_at) FROM fetch_log WHERE fetched_at >= $1 AND rate_limited = 1 AND key_id = $2`, t.Unix(), keyID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

// Actual is measured average PV power for the 30 min period ending at PeriodEnd.
type Actual struct {
	PeriodEnd time.Time
	KW        float64
}

func (s *Store) SaveActuals(actuals []Actual, fetchedAt time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO actual (period_end, pv_kw, fetched_at) VALUES ($1, $2, $3)
		ON CONFLICT (period_end) DO UPDATE SET pv_kw = EXCLUDED.pv_kw, fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, a := range actuals {
		if _, err := stmt.Exec(a.PeriodEnd.Unix(), a.KW, fetchedAt.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LatestActual returns the period_end of the newest stored actual (zero if none).
func (s *Store) LatestActual() (time.Time, error) {
	var ts sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(period_end) FROM actual`).Scan(&ts); err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

// Actuals returns stored actuals with period_end in (from, to].
func (s *Store) Actuals(from, to time.Time) ([]Actual, error) {
	rows, err := s.db.Query(`SELECT period_end, pv_kw FROM actual
		WHERE period_end > $1 AND period_end <= $2 ORDER BY period_end`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Actual
	for rows.Next() {
		var ts int64
		var a Actual
		if err := rows.Scan(&ts, &a.KW); err != nil {
			return nil, err
		}
		a.PeriodEnd = time.Unix(ts, 0).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// Periods returns stored periods with period_end in (from, to].
func (s *Store) Periods(resourceID string, from, to time.Time) ([]Period, error) {
	rows, err := s.db.Query(`SELECT period_end, pv_estimate, pv_estimate10, pv_estimate90
		FROM forecast WHERE resource_id = $1 AND period_end > $2 AND period_end <= $3
		ORDER BY period_end`, resourceID, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Period
	for rows.Next() {
		var ts int64
		var p Period
		if err := rows.Scan(&ts, &p.PVEstimate, &p.PVEstimate10, &p.PVEstimate90); err != nil {
			return nil, err
		}
		p.PeriodEnd = time.Unix(ts, 0).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// flag is b as the 0/1 the INTEGER flag columns hold.
func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}
