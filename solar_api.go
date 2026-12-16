package main

import (
	"log"
	"net/http"

	"solar-planner/internal/chart"
	"solar-planner/internal/forecast"
)

// solarHandler is GET /api/solar, for the web's Solar page and the iOS Solar
// tab: the forecast, and the SolarChart payload the web draws.
func solarHandler(fc *forecast.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		sum, err := fc.Summary()
		if err != nil {
			log.Printf("forecast: %v", err)
			data["ForecastError"] = err.Error()
		}
		data["Forecast"] = sum
		if sum != nil {
			data["SolarChart"] = chart.Solar(sum)
		}
		writeJSON(w, http.StatusOK, data)
	}
}
