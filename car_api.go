package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/planner"
)

// carSessionsDays parses the history's ?days= (1–90, default 14).
func carSessionsDays(q string) (int, error) {
	if q == "" {
		return 14, nil
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 1 || n > 90 {
		return 0, errors.New("days must be 1–90")
	}
	return n, nil
}

// carSessionsHandler is GET /api/car/sessions. There is no charging history
// at the moment; the shipped iOS app still asks, so it gets "not configured"
// and an empty list.
func carSessionsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days, err := carSessionsDays(r.URL.Query().Get("days"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"Configured": false, "Days": days, "Sessions": []any{}})
	}
}

// carPlanSlot is one half hour of the Car page's price chart.
type carPlanSlot struct {
	Start, End time.Time
	Buy        float64 // kr/kWh
	CarKW      float64 // the car's planned charging power, 0 = not charging
	Forecast   bool    // priced from Carnot's forecast
	CarID      int     // with several cars, whose charging it is; 0 otherwise
}

// carPlanMaxSlots: the chart shows the coming 24 h at most.
const carPlanMaxSlots = 48

// carPlanSlots is the plan's half hours that end after now, 24 h at most.
func carPlanSlots(p *planner.Plan, now time.Time) []carPlanSlot {
	out := []carPlanSlot{}
	if p == nil {
		return out
	}
	for _, s := range p.Slots {
		if !s.End.After(now) {
			continue
		}
		if len(out) == carPlanMaxSlots {
			break
		}
		out = append(out, carPlanSlot{Start: s.Start, End: s.End, Buy: s.Buy, CarKW: s.CarKW, Forecast: s.Forecast, CarID: s.CarID})
	}
	return out
}

// carPlanHandler is GET /api/car/plan: the coming hours' prices with the
// car's planned charging, for the Car page. The car's status (mode, ready-by,
// target) comes with /api/app.
func carPlanHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"Slots": []carPlanSlot{}}
		if a.Planner == nil {
			out["PlanErr"] = "planner disabled"
			writeJSON(w, http.StatusOK, out)
			return
		}
		p, err := a.CurrentPlan()
		if err != nil {
			out["PlanErr"] = err.Error()
		} else {
			out["Slots"] = carPlanSlots(p, time.Now())
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// carSurplusGridHandler is POST /api/car/surplus-grid with watts= (query or
// form): how much charging with surplus may take from the grid.
func carSurplusGridHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		watts, err := strconv.Atoi(r.FormValue("watts"))
		if err != nil {
			err = errors.New("watts must be a whole number")
		} else {
			err = a.CarSurplusGrid(watts)
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "watts": watts})
	}
}

// carLimitHandler is POST /api/car/limit with charger= and amps= (query or
// form): the charge speed of a charger that reports a "speed" in /api/app.
func carLimitHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		amps, err := strconv.Atoi(r.FormValue("amps"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "amps must be a whole number"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := a.CarLimit(ctx, r.FormValue("charger"), amps); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "amps": amps})
	}
}
