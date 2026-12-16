package app

// The cars. solar-planner knows nothing about makes: a bridge (such as
// cmd/mercedes-bridge) pushes a car's state of charge.
// The plan charges the default car; the planner settings' car fields mirror
// it (mirrorDefaultCar), so the planner reads only its settings. Once any car
// has a charger of its own, the plan is per car instead (carmulti.go).

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"solar-planner/internal/planner"
)

// carStaleAfter is how long after the last push a car's SOC still counts.
const carStaleAfter = 30 * time.Minute

var ErrCarNotFound = errors.New("no such car")

// Car is one car as the API shows it.
type Car struct {
	ID          int        `json:"id"`
	Name        string     `json:"name"`
	CapacityKWh float64    `json:"capacity_kwh"`
	MaxKW       float64    `json:"max_kw"`
	ReadyBy     string     `json:"ready_by"`
	Default     bool       `json:"default"`
	ChargerID   string     `json:"charger_id"` // the car's own charger; "" = none
	SOC         *float64   `json:"soc"`
	MaxSOC      float64    `json:"max_soc"`
	SOCAt       *time.Time `json:"soc_at"`
	SeenAt      *time.Time `json:"seen_at"`
}

// Fresh reports whether the car was heard from recently enough to trust it.
func (c Car) Fresh(now time.Time) bool {
	return c.SeenAt != nil && now.Sub(*c.SeenAt) < carStaleAfter
}

// CarState is what a bridge pushes. A nil SOC means the car reported none
// (asleep): the last one is kept.
type CarState struct {
	SOC    *float64   `json:"soc"`
	SOCAt  *time.Time `json:"soc_at"`
	MaxSOC float64    `json:"max_soc"`
}

const carColumns = `id, name, capacity_kwh, max_kw, ready_by, is_default, soc, max_soc, soc_at, seen_at, charger_id`

func scanCar(row interface{ Scan(...any) error }) (Car, error) {
	var c Car
	var soc sql.NullFloat64
	var socAt, seenAt sql.NullInt64
	err := row.Scan(&c.ID, &c.Name, &c.CapacityKWh, &c.MaxKW, &c.ReadyBy, &c.Default, &soc, &c.MaxSOC, &socAt, &seenAt, &c.ChargerID)
	if soc.Valid {
		c.SOC = &soc.Float64
	}
	if socAt.Valid {
		t := time.UnixMilli(socAt.Int64)
		c.SOCAt = &t
	}
	if seenAt.Valid {
		t := time.UnixMilli(seenAt.Int64)
		c.SeenAt = &t
	}
	return c, err
}

// Cars lists the cars, oldest first.
func (a *App) Cars() ([]Car, error) {
	rows, err := a.DB.Query(`SELECT ` + carColumns + ` FROM cars ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cars := []Car{}
	for rows.Next() {
		c, err := scanCar(rows)
		if err != nil {
			return nil, err
		}
		cars = append(cars, c)
	}
	return cars, rows.Err()
}

func (a *App) car(where string, args ...any) (Car, error) {
	c, err := scanCar(a.DB.QueryRow(`SELECT `+carColumns+` FROM cars WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrCarNotFound
	}
	return c, err
}

// DefaultCar is the car the plan charges.
func (a *App) DefaultCar() (Car, error) {
	if a.DB == nil {
		return Car{}, ErrCarNotFound
	}
	return a.car(`is_default`)
}

func validCar(c *Car) error {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		return errors.New("the car needs a name")
	}
	if c.CapacityKWh < 0 || c.CapacityKWh > 500 || c.MaxKW < 0 || c.MaxKW > 500 {
		return errors.New("battery capacity and charging power must be between 0 and 500")
	}
	if c.MaxKW == 0 {
		c.MaxKW = 11
	}
	c.ChargerID = strings.TrimSpace(c.ChargerID)
	v, err := planner.ParseReadyBy(c.ReadyBy)
	c.ReadyBy = v
	return err
}

// CarCharger is the charger a car has ("" = none).
func (a *App) CarCharger(id int) (string, error) {
	c, err := a.car(`id = $1`, id)
	return c.ChargerID, err
}

// SaveCar creates the car (ID 0) or updates its settings. The first car is
// the default; making another one the default moves the mark.
func (a *App) SaveCar(c Car) (Car, error) {
	if err := validCar(&c); err != nil {
		return c, err
	}
	if c.ChargerID != "" {
		var other string
		err := a.DB.QueryRow(`SELECT name FROM cars WHERE charger_id = $1 AND id <> $2`, c.ChargerID, c.ID).Scan(&other)
		if err == nil {
			return c, fmt.Errorf("%s already uses that charger", other)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return c, err
		}
	}
	tx, err := a.DB.Begin()
	if err != nil {
		return c, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.Default {
		if _, err := tx.Exec(`UPDATE cars SET is_default = FALSE WHERE id <> $1`, c.ID); err != nil {
			return c, err
		}
	}
	if c.ID == 0 {
		err = tx.QueryRow(`INSERT INTO cars (name, capacity_kwh, max_kw, ready_by, is_default, charger_id)
			VALUES ($1, $2, $3, $4, $5 OR NOT EXISTS (SELECT 1 FROM cars WHERE is_default), $6) RETURNING id`,
			c.Name, c.CapacityKWh, c.MaxKW, c.ReadyBy, c.Default, c.ChargerID).Scan(&c.ID)
	} else {
		// The default mark is only ever moved, not removed.
		err = tx.QueryRow(`UPDATE cars SET name = $2, capacity_kwh = $3, max_kw = $4, ready_by = $5, is_default = is_default OR $6,
			charger_id = $7 WHERE id = $1 RETURNING id`, c.ID, c.Name, c.CapacityKWh, c.MaxKW, c.ReadyBy, c.Default, c.ChargerID).Scan(&c.ID)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrCarNotFound
		}
	}
	if err != nil {
		return c, err
	}
	if err := tx.Commit(); err != nil {
		return c, err
	}
	if err := a.mirrorDefaultCar(); err != nil {
		return c, err
	}
	return a.car(`id = $1`, c.ID)
}

// DeleteCar removes a car; the oldest remaining one becomes the default if
// it was.
func (a *App) DeleteCar(id int) error {
	res, err := a.DB.Exec(`DELETE FROM cars WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrCarNotFound
	}
	if _, err := a.DB.Exec(`UPDATE cars SET is_default = TRUE WHERE id = (SELECT min(id) FROM cars)
		AND NOT EXISTS (SELECT 1 FROM cars WHERE is_default)`); err != nil {
		return err
	}
	if _, err := a.DefaultCar(); errors.Is(err, ErrCarNotFound) {
		carMu.Lock()
		a.Car.SOC, a.Car.SOCAt, a.Car.MaxSOC, a.Car.carSeen = nil, time.Time{}, 0, false
		carMu.Unlock()
	}
	return a.mirrorDefaultCar()
}

// mirrorDefaultCar copies the default car into the planner settings' car
// fields (capacity 0 without a car: no car charging in the plan).
func (a *App) mirrorDefaultCar() error {
	if a.Planner == nil {
		return nil
	}
	c, err := a.DefaultCar()
	if err != nil && !errors.Is(err, ErrCarNotFound) {
		return err
	}
	st, err := a.Planner.Store().Settings()
	if err != nil {
		return err
	}
	st.CarCapacityKWh, st.CarMaxKW, st.CarReadyBy = c.CapacityKWh, c.MaxKW, c.ReadyBy
	return a.Planner.Store().SaveSettings(st)
}

// SeedCar turns the car settings from before the cars list into the first,
// default car. It does nothing once there is a car, or without car charging.
func (a *App) SeedCar() error {
	if a.DB == nil || a.Planner == nil {
		return nil
	}
	st, err := a.Planner.Store().Settings()
	if err != nil || st.CarCapacityKWh <= 0 {
		return err
	}
	maxKW := st.CarMaxKW
	if maxKW <= 0 {
		maxKW = 11
	}
	_, err = a.DB.Exec(`INSERT INTO cars (name, capacity_kwh, max_kw, ready_by, is_default)
		SELECT 'Car', $1, $2, $3, TRUE WHERE NOT EXISTS (SELECT 1 FROM cars)
		ON CONFLICT DO NOTHING`, st.CarCapacityKWh, maxKW, st.CarReadyBy)
	return err
}

// SetCarReadyBy sets a car's ready-by time (already parsed); without an id,
// the default car's.
func (a *App) SetCarReadyBy(v string, id ...int) error {
	if err := a.SeedCar(); err != nil {
		return err
	}
	c, err := a.DefaultCar()
	if len(id) > 0 && id[0] > 0 {
		c, err = a.car(`id = $1`, id[0])
	}
	if errors.Is(err, ErrCarNotFound) || (err == nil && c.CapacityKWh <= 0) {
		return errors.New("car charging is not part of the plan; add a car with its battery capacity under Settings → Cars")
	}
	if err != nil {
		return err
	}
	c.ReadyBy = v
	_, err = a.SaveCar(c)
	return err
}

// PushCarState stores what the car's bridge reports. A reading older than the
// stored one only moves "last seen".
func (a *App) PushCarState(id int, s CarState, now time.Time) error {
	c, err := a.car(`id = $1`, id)
	if err != nil {
		return err
	}
	if (s.SOC != nil && !(*s.SOC >= 0 && *s.SOC <= 100)) || s.MaxSOC < 0 || s.MaxSOC > 100 {
		return errors.New("soc and max_soc are percentages")
	}
	var soc, socAt any
	if s.SOC != nil {
		at := now
		if s.SOCAt != nil && !s.SOCAt.IsZero() && s.SOCAt.Before(now) {
			at = *s.SOCAt
		}
		soc, socAt = *s.SOC, at.UnixMilli()
	}
	// One statement, so two pushes at once cannot put an older reading back.
	if _, err := a.DB.Exec(`UPDATE cars SET
			soc = CASE WHEN $2::double precision IS NOT NULL AND (soc_at IS NULL OR soc_at <= $3) THEN $2 ELSE soc END,
			soc_at = CASE WHEN $2::double precision IS NOT NULL AND (soc_at IS NULL OR soc_at <= $3) THEN $3 ELSE soc_at END,
			max_soc = CASE WHEN $4::double precision > 0 THEN $4 ELSE max_soc END,
			seen_at = $5
		WHERE id = $1`, id, soc, socAt, s.MaxSOC, now.UnixMilli()); err != nil {
		return err
	}
	if s.SOC != nil && (c.SOC == nil || *c.SOC != *s.SOC) {
		a.LogEvent("car", "car", "soc", fmt.Sprintf("%s: state of charge %.0f %%", c.Name, *s.SOC), nil)
	}
	return nil
}

// carRefresh loads the default car's state into the car state this process
// plans and controls from. A stale car's SOC counts as unknown. Without a
// default car it changes nothing. The caller must not hold carMu.
func (a *App) carRefresh(now time.Time) {
	c, err := a.DefaultCar()
	if err != nil {
		if !errors.Is(err, ErrCarNotFound) {
			log.Printf("car: %v", err)
		}
		return
	}
	carMu.Lock()
	defer carMu.Unlock()
	a.Car.carSeen = c.SeenAt != nil
	a.Car.SOC, a.Car.SOCAt, a.Car.MaxSOC = nil, time.Time{}, c.MaxSOC
	if c.Fresh(now) && c.SOC != nil {
		a.Car.SOC = c.SOC
		if c.SOCAt != nil {
			a.Car.SOCAt = *c.SOCAt
		}
	}
}

// MercedesStatus is the default car's state as /api/app has always shown it
// (the name stays for the shipped iOS app).
type MercedesStatus struct {
	Configured bool
	Name       string
	SOC        *float64
	SOCAt      time.Time // when the car measured SOC
	SeenAt     time.Time // when its bridge last reported
	VIN        string
	Err        string
	Disabled   bool
}

func (a *App) defaultCarStatus(now time.Time) MercedesStatus {
	c, err := a.DefaultCar()
	if err != nil {
		return MercedesStatus{}
	}
	return a.carAsStatus(c, now)
}

func (a *App) carAsStatus(c Car, now time.Time) MercedesStatus {
	s := MercedesStatus{Configured: c.SeenAt != nil, Name: c.Name, SOC: c.SOC}
	if c.SOCAt != nil {
		s.SOCAt = *c.SOCAt
	}
	if c.SeenAt != nil {
		s.SeenAt = *c.SeenAt
		if !c.Fresh(now) {
			s.Err = "not heard from since " + c.SeenAt.In(a.Location).Format("2 Jan 15:04")
		}
	}
	return s
}
