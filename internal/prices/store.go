package prices

import (
	"database/sql"
	"encoding/json"
	"time"
)

type Store struct {
	db *sql.DB
}

// NewStore wraps db; the tables come from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

func (s *Store) SaveSpot(area string, ps []SpotPrice, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO spot_price (area, start, resolution_s, dkk_per_mwh, eur_per_mwh, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (area, start) DO UPDATE SET resolution_s = EXCLUDED.resolution_s,
			dkk_per_mwh = EXCLUDED.dkk_per_mwh, eur_per_mwh = EXCLUDED.eur_per_mwh, fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	var first, end time.Time
	for _, p := range ps {
		if _, err := stmt.Exec(area, p.Start.Unix(), int(p.Resolution.Seconds()), p.DKKPerMWh, p.EURPerMWh, at.Unix()); err != nil {
			return err
		}
		if first.IsZero() || p.Start.Before(first) {
			first = p.Start
		}
		if e := p.Start.Add(p.Resolution); e.After(end) {
			end = e
		}
	}
	// The published prices replace Carnot's forecast for the hours they
	// cover in full.
	if !first.IsZero() {
		if _, err := tx.Exec(`DELETE FROM spot_forecast WHERE area = $1 AND start >= $2 AND start + 3600 <= $3`,
			area, first.Truncate(time.Hour).Unix(), end.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Spot returns cached spot prices starting in [from, to).
func (s *Store) Spot(area string, from, to time.Time) ([]SpotPrice, error) {
	rows, err := s.db.Query(`SELECT start, resolution_s, dkk_per_mwh, eur_per_mwh FROM spot_price
		WHERE area = $1 AND start >= $2 AND start < $3 ORDER BY start`, area, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SpotPrice
	for rows.Next() {
		var start, res int64
		var p SpotPrice
		if err := rows.Scan(&start, &res, &p.DKKPerMWh, &p.EURPerMWh); err != nil {
			return nil, err
		}
		p.Start, p.Resolution = time.Unix(start, 0).UTC(), time.Duration(res)*time.Second
		out = append(out, p)
	}
	return out, rows.Err()
}

// LatestSpotEnd returns the end of the last cached spot interval (zero if none).
func (s *Store) LatestSpotEnd(area string) (time.Time, error) {
	var start, res sql.NullInt64
	err := s.db.QueryRow(`SELECT start, resolution_s FROM spot_price WHERE area = $1 ORDER BY start DESC LIMIT 1`, area).Scan(&start, &res)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(start.Int64+res.Int64, 0), nil
}

func (s *Store) SaveTariffs(ts []Tariff, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO tariff (gln, charge_type_code, note, valid_from, valid_to, prices, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (gln, charge_type_code, note, valid_from) DO UPDATE SET
			valid_to = EXCLUDED.valid_to, prices = EXCLUDED.prices, fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, t := range ts {
		var validTo any
		if !t.ValidTo.IsZero() {
			validTo = t.ValidTo.Unix()
		}
		prices, _ := json.Marshal(t.Prices)
		if _, err := stmt.Exec(t.GLN, t.ChargeTypeCode, t.Note, t.ValidFrom.Unix(), validTo, string(prices), at.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CoversGridTariff reports whether a cached tariff of the charge owner gln
// is valid at at. Rows that exist but have expired (or start later) do not
// count: they add nothing to the price.
func (s *Store) CoversGridTariff(gln string, at time.Time) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM tariff WHERE gln = $1
		AND valid_from <= $2 AND (valid_to IS NULL OR valid_to > $2))`, gln, at.Unix()).Scan(&ok)
	return ok, err
}

// Tariffs returns all cached tariff entries overlapping [from, to).
func (s *Store) Tariffs(from, to time.Time) ([]Tariff, error) {
	rows, err := s.db.Query(`SELECT gln, charge_type_code, note, valid_from, valid_to, prices FROM tariff
		WHERE valid_from < $1 AND (valid_to IS NULL OR valid_to > $2)`, to.Unix(), from.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Tariff
	for rows.Next() {
		var t Tariff
		var vf int64
		var vt sql.NullInt64
		var prices string
		if err := rows.Scan(&t.GLN, &t.ChargeTypeCode, &t.Note, &vf, &vt, &prices); err != nil {
			return nil, err
		}
		t.ValidFrom = time.Unix(vf, 0)
		if vt.Valid {
			t.ValidTo = time.Unix(vt.Int64, 0)
		}
		if err := json.Unmarshal([]byte(prices), &t.Prices); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) LogFetch(kind string, at time.Time, rows int, fetchErr error) error {
	var errText any
	ok := 1
	if fetchErr != nil {
		errText, ok = fetchErr.Error(), 0
	}
	_, err := s.db.Exec(`INSERT INTO price_fetch_log (kind, fetched_at, ok, rows, error) VALUES ($1, $2, $3, $4, $5)`,
		kind, at.Unix(), ok, rows, errText)
	return err
}

// LastFetch returns the latest attempt and latest successful fetch of kind.
func (s *Store) LastFetch(kind string) (attempt, success time.Time, err error) {
	var a, ok sql.NullInt64
	err = s.db.QueryRow(`SELECT MAX(fetched_at), MAX(CASE WHEN ok = 1 THEN fetched_at END)
		FROM price_fetch_log WHERE kind = $1`, kind).Scan(&a, &ok)
	if a.Valid {
		attempt = time.Unix(a.Int64, 0)
	}
	if ok.Valid {
		success = time.Unix(ok.Int64, 0)
	}
	return
}

// LastError returns the error of the latest attempt of kind, if it failed.
func (s *Store) LastError(kind string) string {
	var ok bool
	var msg sql.NullString
	if s.db.QueryRow(`SELECT ok, error FROM price_fetch_log WHERE kind = $1 ORDER BY id DESC LIMIT 1`, kind).Scan(&ok, &msg) != nil || ok {
		return ""
	}
	return msg.String
}

func (s *Store) SaveForecast(area string, fs []SpotForecast, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO spot_forecast (area, start, dkk_per_mwh, fetched_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (area, start) DO UPDATE SET dkk_per_mwh = EXCLUDED.dkk_per_mwh, fetched_at = EXCLUDED.fetched_at`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, f := range fs {
		if _, err := stmt.Exec(area, f.Start.Unix(), f.DKKPerMWh, at.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Forecast returns cached forecasts for hours starting in [from, to).
func (s *Store) Forecast(area string, from, to time.Time) ([]SpotForecast, error) {
	rows, err := s.db.Query(`SELECT start, dkk_per_mwh FROM spot_forecast
		WHERE area = $1 AND start >= $2 AND start < $3 ORDER BY start`, area, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SpotForecast
	for rows.Next() {
		var ts int64
		var f SpotForecast
		if err := rows.Scan(&ts, &f.DKKPerMWh); err != nil {
			return nil, err
		}
		f.Start = time.Unix(ts, 0).UTC()
		out = append(out, f)
	}
	return out, rows.Err()
}
