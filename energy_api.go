package main

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"solar-planner/internal/app"
)

// energyMaxSpan bounds a totals period: a year and a bit is plenty for the
// Overview, and keeps one request from summing the whole recording.
const energyMaxSpan = 400 * 24 * time.Hour

// energyResponse is what /api/energy answers: kWh per line of the energy
// flow over [From, To).
type energyResponse struct {
	From, To            time.Time
	SolarKWh            float64
	LoadKWh             float64
	GridImportKWh       float64
	GridExportKWh       float64
	BatteryChargeKWh    float64
	BatteryDischargeKWh float64
	Coverage            float64
}

// energyDay is one local day of /api/energy/days: the recorder's kWh per
// line of the energy flow over [From, To). Today's To is now.
type energyDay struct {
	Day                 string // "2026-12-07", in the display time zone
	From, To            time.Time
	SolarKWh            float64
	LoadKWh             float64
	GridImportKWh       float64
	GridExportKWh       float64
	BatteryChargeKWh    float64
	BatteryDischargeKWh float64
	Coverage            float64
}

type energyDaysResponse struct {
	Days []energyDay // newest first
}

// energyDaysMax bounds ?days= on /api/energy/days.
const energyDaysMax = 62

// energyDaysHandler serves GET /api/energy/days?days=N (default 14): the
// recorded totals per local day, today first.
func energyDaysHandler(a *app.App, now func() time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days := 14
		if s := r.URL.Query().Get("days"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > energyDaysMax {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("days must be 1–%d", energyDaysMax)})
				return
			}
			days = n
		}
		t := now().In(a.Location)
		start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, a.Location)
		res := energyDaysResponse{Days: make([]energyDay, 0, days)}
		for i := 0; i < days; i++ {
			from := start.AddDate(0, 0, -i)
			to := from.AddDate(0, 0, 1)
			if i == 0 {
				to = t
			}
			d := energyDay{Day: from.Format("2006-01-02"), From: from, To: to}
			if a.Raw != nil {
				tot, err := a.Raw.EnergyTotals(from, to)
				if err != nil {
					log.Printf("energy days: %v", err)
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not read the recorded energy"})
					return
				}
				d.SolarKWh, d.LoadKWh = tot.SolarKWh, tot.LoadKWh
				d.GridImportKWh, d.GridExportKWh = tot.GridImportKWh, tot.GridExportKWh
				d.BatteryChargeKWh, d.BatteryDischargeKWh = tot.BatteryChargeKWh, tot.BatteryDischargeKWh
				d.Coverage = tot.Coverage
			}
			res.Days = append(res.Days, d)
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// energyHandler serves GET /api/energy?from=<RFC3339>&to=<RFC3339>: the
// energy flow's totals for a period. to is clamped to now.
func energyHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bad := func(msg string) { writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg}) }
		from, err := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		if err != nil {
			bad("from must be an RFC 3339 time")
			return
		}
		to, err := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
		if err != nil {
			bad("to must be an RFC 3339 time")
			return
		}
		if !to.After(from) {
			bad("to must be after from")
			return
		}
		if to.Sub(from) > energyMaxSpan {
			bad("the period may be at most 400 days")
			return
		}
		if now := time.Now(); to.After(now) {
			to = now
		}
		res := energyResponse{From: from, To: to}
		if to.After(from) && a.Raw != nil {
			tot, err := a.Raw.EnergyTotals(from, to)
			if err != nil {
				log.Printf("energy totals: %v", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not read the recorded energy"})
				return
			}
			res.SolarKWh, res.LoadKWh = tot.SolarKWh, tot.LoadKWh
			res.GridImportKWh, res.GridExportKWh = tot.GridImportKWh, tot.GridExportKWh
			res.BatteryChargeKWh, res.BatteryDischargeKWh = tot.BatteryChargeKWh, tot.BatteryDischargeKWh
			res.Coverage = tot.Coverage
		}
		writeJSON(w, http.StatusOK, res)
	}
}
