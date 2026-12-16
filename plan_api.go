package main

import (
	"log"
	"net/http"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/chart"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

// planHandler is GET /api/plan, for the web's Plan page and the iOS Plan tab:
// the whole plan, the table's Slots for the asked range, and PriceTail, the
// prices of the next 48 h that come after the plan's end.
func planHandler(a *app.App, pl *planner.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		if pl == nil {
			data["PlannerError"] = "planner disabled"
		} else {
			plan, err := a.DisplayPlan(a.CachedStatus())
			if err != nil {
				log.Printf("planner: %v", err)
				data["PlannerError"] = err.Error()
			}
			data["Plan"] = plan
			if plan != nil {
				rng, slots := parseSlotsRange(r, plan)
				data["SlotsRange"], data["Slots"] = rng, slots
				now := time.Now()
				to := now.Add(48 * time.Hour)
				var ps []prices.Price
				if a.Prices != nil {
					var perr error
					if ps, perr = a.Prices.Prices(plan.End, to); perr != nil {
						log.Printf("prices: %v", perr)
					}
				}
				data["PriceTail"] = chart.PriceTail(plan, ps, now, to)
			}
		}
		writeJSON(w, http.StatusOK, data)
	}
}
