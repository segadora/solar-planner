package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// /api/solar has one shape for the web and the iOS app.
func TestSolarAPI(t *testing.T) {
	a := openTestApp(t)
	if a.Forecast == nil {
		t.Fatal("test app has no forecast service")
	}
	rec := httptest.NewRecorder()
	solarHandler(a.Forecast).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/solar", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	fc, ok := got["Forecast"]
	if !ok || string(fc) == "null" {
		t.Fatalf("no Forecast: %s", got["ForecastError"])
	}
	if _, ok := got["SolarChart"]; !ok {
		t.Error("no SolarChart")
	}
	// The web's SVG-era chart fields no longer exist at all: it draws
	// from the SolarChart payload.
	for _, dead := range []string{"Bars", "ActualPath", "Hovers", "Ticks", "DayLines", "NowX", "MaxKW", "ChartW"} {
		if jsonKeyExists(fc, dead) {
			t.Errorf("forecast carries %s", dead)
		}
	}
}
