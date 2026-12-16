package app

import (
	"errors"
	"fmt"
	"log"
	"time"

	"solar-planner/internal/savings"
	"solar-planner/internal/solar"
)

// syncGrid copies measured grid power (30 min means; + import, − export) and
// battery power (+ charging, − discharging) from the local recorder, back to
// the first measured load period, and makes sure the spot prices for that
// time are cached. With since set (aggregator -since) the rebuild starts
// there instead, so an imported range reaches grid_history.
func (a *App) syncGrid(since time.Time) (string, error) {
	if a.Savings == nil {
		return "", nil
	}
	to := time.Now().Truncate(30 * time.Minute)
	from, err := a.Savings.Earliest()
	if err != nil {
		return "", err
	}
	if from.IsZero() || from.Before(to.AddDate(0, 0, -30)) {
		from = to.AddDate(0, 0, -30)
	}
	latest, err := a.Savings.LatestGrid()
	if err != nil {
		return "", err
	}
	if lb, err := a.Savings.LatestBattery(); err != nil {
		return "", err
	} else if lb.After(latest) {
		latest = lb // whichever series lags decides where the backfill starts
	}
	if latest.After(from) {
		from = latest.Add(-time.Hour) // re-read the last hour in case it was partial
	}
	if !since.IsZero() {
		from = since.Truncate(30 * time.Minute)
	}
	if to.After(from) {
		for topic, save := range map[string]func([]savings.Point, time.Time) error{
			solar.TopicGrid:    a.Savings.SaveGrid,
			solar.TopicBattery: a.Savings.SaveBattery,
		} {
			pts, err := a.history(topic, from, to)
			if errors.Is(err, solar.ErrNoHistory) {
				// A unit that never published the metric (e.g. no battery
				// power) must not stop the other series from syncing.
				continue
			}
			if err != nil {
				return "", err
			}
			out := make([]savings.Point, 0, len(pts))
			for _, p := range pts {
				if end := p.Start.Add(30 * time.Minute); !end.After(to) {
					out = append(out, savings.Point{PeriodEnd: end, KW: p.Value / 1000})
				}
			}
			if err := save(out, time.Now()); err != nil {
				return "", err
			}
		}
	}

	note := ""
	if a.Prices != nil {
		first, err := a.Savings.Earliest()
		if err == nil && !first.IsZero() {
			// Yesterday to tomorrow are fetch-prices' job. The backfill from
			// there stays capped at 30 days whatever -since says: prices are
			// fetch-prices' job, and EDS would be hundreds of calls for the
			// years an import rebuilds grid_history over.
			now := time.Now().In(a.Location)
			if floor := now.AddDate(0, 0, -30); first.Before(floor) {
				first = floor
			}
			yesterday := time.Date(now.Year(), now.Month(), now.Day()-1, 0, 0, 0, 0, a.Location)
			n, err := a.Prices.BackfillSpot(first, yesterday)
			if err != nil {
				log.Printf("savings: %v", err)
				note = "; " + err.Error()
			} else if n > 0 {
				note = fmt.Sprintf("; backfilled %d spot prices", n)
			}
		}
	}
	return note, nil
}

// SavingsReport computes the savings from the stored measurements.
func (a *App) SavingsReport(now time.Time) (*savings.Report, error) {
	if a.Savings == nil || a.Prices == nil {
		return nil, errors.New("savings need prices; they are disabled")
	}
	from, err := a.Savings.Earliest()
	if err != nil {
		return nil, err
	}
	if from.IsZero() {
		return &savings.Report{}, nil
	}
	ps, err := a.Savings.Periods(from, now)
	if err != nil {
		return nil, err
	}
	prices, err := a.Prices.Prices(from, now)
	if err != nil {
		return nil, err
	}
	sellFee := a.settings().SellFee

	// Average the (usually 15 min) prices into the half hour they fall in,
	// keyed by the half hour's end, like the planner does.
	type acc struct {
		buy, sell, spot float64
		n               int
	}
	byEnd := map[int64]*acc{}
	for _, p := range prices {
		if p.Forecast || !p.Complete {
			continue
		}
		end := p.Start.Truncate(30 * time.Minute).Add(30 * time.Minute).Unix()
		x := byEnd[end]
		if x == nil {
			x = &acc{}
			byEnd[end] = x
		}
		x.buy += p.Total
		x.sell += p.Spot - p.FeedIn
		x.spot += p.Spot
		x.n++
	}
	price := func(end time.Time) (savings.Price, bool) {
		x := byEnd[end.Unix()]
		if x == nil || x.n == 0 {
			return savings.Price{}, false
		}
		return savings.Price{Buy: x.buy / float64(x.n), Sell: x.sell/float64(x.n) - sellFee}, true
	}
	r := savings.Compute(ps, price, now, a.Location)
	return &r, nil
}
