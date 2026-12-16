package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func energyGet(t *testing.T, h http.Handler, from, to string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/energy?"+q.Encode(), nil))
	return rec
}

func TestEnergyAPIRejectsBadPeriods(t *testing.T) {
	h := energyHandler(openTestApp(t))
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f := func(t time.Time) string { return t.Format(time.RFC3339) }
	for name, p := range map[string][2]string{
		"no from":    {"", f(day)},
		"no to":      {f(day), ""},
		"bad from":   {"yesterday", f(day)},
		"to <= from": {f(day), f(day)},
		"over 400 d": {f(day.AddDate(0, 0, -401)), f(day)},
		"to before":  {f(day), f(day.Add(-time.Hour))},
	} {
		if rec := energyGet(t, h, p[0], p[1]); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
}

func TestEnergyAPIShape(t *testing.T) {
	a := openTestApp(t)
	h := energyHandler(a)
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	from, to := day.Format(time.RFC3339), day.Add(24*time.Hour).Format(time.RFC3339)

	rec := energyGet(t, h, from, to)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"From", "To", "SolarKWh", "LoadKWh", "GridImportKWh", "GridExportKWh",
		"BatteryChargeKWh", "BatteryDischargeKWh", "Coverage"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing %s in %s", k, rec.Body)
		}
	}
}
