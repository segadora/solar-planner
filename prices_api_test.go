package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"solar-planner/internal/prices"
)

func TestPricesOptions(t *testing.T) {
	for q, want := range map[string]prices.SummaryOptions{
		"":                  {},
		"past=1":            {Past: true},
		"carnot=all":        {AllForecast: true},
		"past=1&carnot=all": {Past: true, AllForecast: true},
		"past=0&carnot=x":   {},
	} {
		v, _ := url.ParseQuery(q)
		if got := pricesOptions(v); got != want {
			t.Errorf("%q = %+v, want %+v", q, got, want)
		}
	}
}

// The app's request leaves out the web's chart; the web's request is as
// before.
func TestPricesAPIAppShape(t *testing.T) {
	a := openTestApp(t)
	if a.Prices == nil {
		t.Fatal("test app has no prices service")
	}
	h := pricesHandler(a.Prices)
	get := func(q string) map[string]json.RawMessage {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/prices?"+q, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: %d %s", q, rec.Code, rec.Body)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	app := get("past=1&carnot=all")
	if _, ok := app["PricesChart"]; ok {
		t.Error("app request carries PricesChart")
	}
	if _, ok := app["Prices"]; !ok {
		t.Error("app request has no Prices")
	}
	web := get("")
	if string(web["Prices"]) != "null" {
		if _, ok := web["PricesChart"]; !ok {
			t.Error("web request lost PricesChart")
		}
	}
}
