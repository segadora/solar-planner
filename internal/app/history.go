package app

import (
	"fmt"
	"time"

	"solar-planner/internal/forecast"
	"solar-planner/internal/recorder"
	"solar-planner/internal/solar"
)

// historyFunc is the measured 30-minute means of one metric
// (total/pv_power, total/load_power, total/grid_power, solar.TopicSOC).
type historyFunc func(topic string, from, to time.Time) ([]solar.HistoryPoint, error)

// history is the one way the app reads measured history: from the local
// recorder's tables (a.Raw). There is no other source and no fallback, so an
// unreadable or empty recording is an error the job reports (and the health
// card shows) instead of a quiet switch to another source.
//
// A topic the recorder has no row for is solar.ErrNoHistory (aggregator
// stores the measured battery level then); an empty window for a metric that
// does have rows is a normal empty result. The 70 % coverage and complete
// half-hour rules live in recorder.Store.History.
func (a *App) history(topic string, from, to time.Time) ([]solar.HistoryPoint, error) {
	if a.Raw == nil {
		return nil, fmt.Errorf("local recorder: %w", recorder.ErrNoData)
	}
	pts, err := a.Raw.History(topic, from, to)
	if err != nil {
		return nil, fmt.Errorf("local recorder: %w", err)
	}
	return pts, nil
}

// pvActuals is the measured PV as Solcast-aligned periods (bucket start +
// 30 min = period end) for forecast.SyncActuals. The request ends at the last
// completed half hour, as SyncLoad and SyncSOC do, so the history is never
// asked for a bucket that is still filling: a half hour is served once it is
// complete. (The recorder's 70 % coverage rule only filters gaps; it does not
// decide when a bucket is complete.)
func (a *App) pvActuals(from, to time.Time) ([]forecast.Actual, error) {
	to = to.Truncate(30 * time.Minute)
	if !to.After(from) {
		return nil, nil
	}
	pts, err := a.history(solar.TopicPV, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]forecast.Actual, 0, len(pts))
	for _, p := range pts {
		end := p.Start.Add(30 * time.Minute)
		if end.After(to) {
			continue // a source that returned a bucket still in progress
		}
		out = append(out, forecast.Actual{PeriodEnd: end, KW: p.Value / 1000})
	}
	return out, nil
}
