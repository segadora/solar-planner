package main

import (
	"log"
	"net/http"
	"net/url"

	"solar-planner/internal/chart"
	"solar-planner/internal/prices"
)

// pricesOptions reads /api/prices' optional parameters: past=1 starts at
// yesterday, carnot=all shows every cached Carnot hour (the iOS Prices tab).
func pricesOptions(q url.Values) prices.SummaryOptions {
	return prices.SummaryOptions{Past: q.Get("past") == "1", AllForecast: q.Get("carnot") == "all"}
}

// pricesHandler is GET /api/prices. Without parameters it answers what the
// web's Prices page has always got; with any, it is the app's request and
// leaves out the web's chart geometry (the app draws its own).
func pricesHandler(pr *prices.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		if pr != nil {
			o := pricesOptions(r.URL.Query())
			sum, err := pr.SummaryWith(o)
			if err != nil {
				log.Printf("prices: %v", err)
				data["PricesError"] = err.Error()
			}
			app := o != (prices.SummaryOptions{})
			if sum != nil && app {
				sum.Bars, sum.Hovers, sum.Ticks, sum.DayLines = nil, nil, nil, nil
			}
			data["Prices"] = sum
			if sum != nil && !app {
				data["PricesChart"] = chart.Prices(sum)
			}
		}
		writeJSON(w, http.StatusOK, data)
	}
}
