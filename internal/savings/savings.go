// Package savings works out what the solar system saved, from measured
// half-hour energy flows and the prices that applied at the time.
//
// For every half hour with measured load, PV and grid power, three costs are
// compared:
//
//   - Without solar: all consumption bought from the grid (load × buy).
//   - Solar only:    PV covers the load directly, the surplus is sold, the
//     rest is bought; no battery.
//   - Actual:        measured grid import × buy − measured export × sell.
//
// Total saving = without solar − actual. It splits into the solar part
// (without solar − solar only) and the battery + planner part (solar only −
// actual), which includes battery losses and grid charging.
package savings

import (
	"database/sql"
	"sort"
	"time"
)

type Store struct{ db *sql.DB }

// NewStore wraps db; the tables come from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

// Point is a 30-minute mean ending at PeriodEnd.
type Point struct {
	PeriodEnd time.Time
	KW        float64
}

func (s *Store) SaveGrid(ps []Point, at time.Time) error {
	return s.saveSeries("grid_history", ps, at)
}

// SaveBattery stores measured battery power the same way SaveGrid does.
func (s *Store) SaveBattery(ps []Point, at time.Time) error {
	return s.saveSeries("battery_history", ps, at)
}

func (s *Store) saveSeries(table string, ps []Point, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO ` + table + ` (period_end, kw, fetched_at) VALUES ($1, $2, $3)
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

// latestSeries is the end of the last stored period of one history table
// (zero if none).
func (s *Store) latestSeries(table string) (time.Time, error) {
	var v sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(period_end) FROM ` + table).Scan(&v); err != nil || !v.Valid {
		return time.Time{}, err
	}
	return time.Unix(v.Int64, 0), nil
}

// LatestGrid is the end of the last stored grid period (zero if none).
func (s *Store) LatestGrid() (time.Time, error) { return s.latestSeries("grid_history") }

// LatestBattery is the end of the last stored battery period (zero if none).
func (s *Store) LatestBattery() (time.Time, error) { return s.latestSeries("battery_history") }

// Earliest is the start of the first half hour with measured load (zero if
// none); savings can't go further back than that.
func (s *Store) Earliest() (time.Time, error) {
	var v sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(period_end) FROM load_history`).Scan(&v); err != nil || !v.Valid {
		return time.Time{}, err
	}
	return time.Unix(v.Int64, 0).Add(-30 * time.Minute), nil
}

// Period is one measured half hour, joined over the stored tables. Load, PV
// and battery are kW means; energy is kW × 0.5 h.
type Period struct {
	End          time.Time
	LoadKW, PVKW float64
	GridKW       float64 // + import, − export
	BattKW       float64 // + charging, − discharging; 0 when not measured
	HasPV        bool
}

// Periods returns half hours ending in (from, to] that have both load and
// grid measurements. Missing PV and battery count as 0; PV is flagged.
func (s *Store) Periods(from, to time.Time) ([]Period, error) {
	rows, err := s.db.Query(`SELECT l.period_end, l.kw, g.kw, a.pv_kw, b.kw
		FROM load_history l
		JOIN grid_history g ON g.period_end = l.period_end
		LEFT JOIN actual a ON a.period_end = l.period_end
		LEFT JOIN battery_history b ON b.period_end = l.period_end
		WHERE l.period_end > $1 AND l.period_end <= $2
		ORDER BY l.period_end`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Period
	for rows.Next() {
		var end int64
		var p Period
		var pv, batt sql.NullFloat64
		if err := rows.Scan(&end, &p.LoadKW, &p.GridKW, &pv, &batt); err != nil {
			return nil, err
		}
		p.End, p.PVKW, p.HasPV = time.Unix(end, 0), pv.Float64, pv.Valid
		p.BattKW = batt.Float64
		out = append(out, p)
	}
	return out, rows.Err()
}

// Price is the buy and sell price (kr/kWh) for the half hour ending at End.
type Price struct {
	Buy, Sell float64
}

// Totals are kWh and kr over a range.
type Totals struct {
	Periods int

	LoadKWh, PVKWh       float64
	ImportKWh, ExportKWh float64

	// BattKWh is the net energy into the battery measured over the range:
	// positive when the battery was charged more than discharged. It comes
	// from the energy balance (PV + import − load − export), so charging on
	// one day and discharging on the next shows up here and explains why a
	// charging day can look like a loss.
	BattKWh float64

	// BattInKWh and BattOutKWh are the measured flows split by direction
	// (from total/battery_power): what was charged into the battery and what
	// it delivered, over the range.
	BattInKWh, BattOutKWh float64

	CostNoSolar   float64 // kr: everything bought
	CostSolarOnly float64 // kr: PV direct use and export, no battery
	CostActual    float64 // kr: measured grid exchange

	MissingPrice int // half hours skipped: no price known
}

func (t Totals) Saved() float64        { return t.CostNoSolar - t.CostActual }
func (t Totals) SolarSaved() float64   { return t.CostNoSolar - t.CostSolarOnly }
func (t Totals) BatterySaved() float64 { return t.CostSolarOnly - t.CostActual }

// Hours is the measured time covered.
func (t Totals) Hours() float64 { return float64(t.Periods) / 2 }

func (t *Totals) add(p Period, pr Price) {
	const h = 0.5
	load, pv := p.LoadKW*h, p.PVKW*h
	imp, exp := 0.0, 0.0
	if p.GridKW > 0 {
		imp = p.GridKW * h
	} else {
		exp = -p.GridKW * h
	}
	t.Periods++
	t.LoadKWh += load
	t.PVKWh += pv
	t.ImportKWh += imp
	t.ExportKWh += exp
	// Everything that went in (PV, grid import) and didn't come out (load,
	// export) ended up in the battery; the reverse means it was discharged.
	t.BattKWh += pv + imp - load - exp
	if p.BattKW > 0 {
		t.BattInKWh += p.BattKW * h
	} else {
		t.BattOutKWh += -p.BattKW * h
	}

	t.CostNoSolar += load * pr.Buy
	direct := min(load, pv)
	t.CostSolarOnly += (load-direct)*pr.Buy - (pv-direct)*pr.Sell
	t.CostActual += imp*pr.Buy - exp*pr.Sell
}

// Day is one local calendar day.
type Day struct {
	Date time.Time // local midnight
	Totals
	// Rolling7 is the total saved over this day and the six before it, so a
	// charge on one night and the discharge that follows cancel out.
	Rolling7 float64
}

// Report is everything the savings page shows.
type Report struct {
	From, To time.Time // measured range
	All      Totals
	Today    Totals
	Last7    Totals
	Month    Totals // this calendar month
	Days     []Day  // newest first
}

// Compute builds the report. price returns false when no price is known
// for the half hour ending at end.
func Compute(ps []Period, price func(end time.Time) (Price, bool), now time.Time, loc *time.Location) Report {
	now = now.In(loc)
	today := midnight(now)
	week := today.AddDate(0, 0, -6)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)

	var r Report
	days := map[time.Time]*Day{}
	for _, p := range ps {
		pr, ok := price(p.End)
		start := p.End.Add(-30 * time.Minute).In(loc)
		d := midnight(start)
		day := days[d]
		if day == nil {
			day = &Day{Date: d}
			days[d] = day
		}
		if !ok {
			r.All.MissingPrice++
			day.MissingPrice++
			continue
		}
		if r.From.IsZero() || start.Before(r.From) {
			r.From = start
		}
		if p.End.After(r.To) {
			r.To = p.End.In(loc)
		}
		r.All.add(p, pr)
		day.add(p, pr)
		if !start.Before(today) {
			r.Today.add(p, pr)
		}
		if !start.Before(week) {
			r.Last7.add(p, pr)
		}
		if !start.Before(month) {
			r.Month.add(p, pr)
		}
	}
	for _, d := range days {
		r.Days = append(r.Days, *d)
	}
	sort.Slice(r.Days, func(i, j int) bool { return r.Days[i].Date.After(r.Days[j].Date) })

	// Rolling 7-day total per day (this day and the six before).
	for i := range r.Days {
		var sum float64
		for k := 0; k < 7; k++ {
			if x := days[r.Days[i].Date.AddDate(0, 0, -k)]; x != nil {
				sum += x.Saved()
			}
		}
		r.Days[i].Rolling7 = sum
	}
	return r
}

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
