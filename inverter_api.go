package main

import (
	"log"
	"net/http"
	"strconv"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/recorder"
)

// inverterTopics are the topics the inverter page shows, in the order its
// cards appear. The battery figures are the totals (what the planner reads);
// an inverter with one battery has the same numbers under inverter_1 too. A
// topic the inverter does not publish (or the recorder has never stored) comes
// back as an empty series, and the card says so instead of drawing a graph.
var inverterTopics = []string{
	"total/battery_power",
	"total/battery_state_of_charge",
	"inverter_1/pv_voltage_1",
	"inverter_1/pv_current_1",
	"inverter_1/pv_voltage_2",
	"inverter_1/pv_current_2",
	"total/pv_power",
	"total/battery_current",
	"total/battery_voltage",
	"inverter_1/grid_voltage",
	"inverter_1/grid_voltage_2",
	"inverter_1/grid_voltage_3",
	"inverter_1/grid_frequency",
	"total/load_power",
}

// inverterPoint is one bucket of a topic's series.
type inverterPoint struct {
	T int64   `json:"t"` // unix ms, bucket start
	V float64 `json:"v"` // coverage-weighted mean over the bucket
}

// inverterSeries is one topic's stored history.
type inverterSeries struct {
	Unit   string          `json:"unit"`
	Points []inverterPoint `json:"points"`
}

// inverterData is the body of GET /api/inverter.
type inverterData struct {
	From   time.Time                 `json:"from"`
	To     time.Time                 `json:"to"`
	Hours  float64                   `json:"hours"`
	Series map[string]inverterSeries `json:"series"`
}

// seriesStep picks a bucket size that keeps a window to at most ~500 points:
// minute rows for a few hours, coarser the longer the window is. Rounded up
// to whole minutes, so buckets align with the roll-ups the minute tier holds.
func seriesStep(from, to time.Time) time.Duration {
	step := to.Sub(from) / 480
	if step < time.Minute {
		return time.Minute
	}
	return ((step + time.Minute - 1) / time.Minute) * time.Minute
}

// inverterHandler serves GET /api/inverter?hours=24: the recorder's stored
// minute roll-ups of the inverter page's topics, bucketed to a plottable
// number of points. It reads the recording (a.Raw), like the recorder card
// does; without one the series are empty, so every card shows "no data" and
// the page stays up.
func inverterHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hours := 24.0
		if q := r.URL.Query().Get("hours"); q != "" {
			v, err := strconv.ParseFloat(q, 64)
			if err != nil || v <= 0 || v > 24*366 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "hours must be a number from 0 to 8784"})
				return
			}
			hours = v
		}
		to := time.Now()
		from := to.Add(-time.Duration(hours * float64(time.Hour)))
		out := inverterData{From: from.UTC(), To: to.UTC(), Hours: hours, Series: map[string]inverterSeries{}}
		st := a.Raw
		if st == nil {
			writeJSON(w, http.StatusOK, out)
			return
		}
		has, err := st.HasData()
		if err != nil {
			// The recorder card's wording covers the reasons; here the page
			// can show its error note instead.
			log.Printf("inverter history: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the recording could not be read"})
			return
		}
		if !has {
			writeJSON(w, http.StatusOK, out) // nothing recorded yet: no series
			return
		}
		step := seriesStep(from, to)
		for _, topic := range inverterTopics {
			pts, err := st.TopicSeries(topic, from, to, step)
			if err != nil {
				// One unreadable topic must not blank the page; its card
				// shows no data instead.
				log.Printf("inverter history: %v", err)
				continue
			}
			s := inverterSeries{Unit: recorder.MetricUnit(topic)}
			for _, p := range pts {
				s.Points = append(s.Points, inverterPoint{T: p.Start.UnixMilli(), V: p.Mean})
			}
			out.Series[topic] = s
		}
		writeJSON(w, http.StatusOK, out)
	}
}
