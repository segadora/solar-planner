package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// /api/plan has one shape for the web and the iOS app: the whole plan, the
// 24 h table data and the prices after the plan's end.
func TestPlanAPI(t *testing.T) {
	a := openTestApp(t)
	if a.Planner == nil {
		t.Fatal("test app has no planner")
	}
	storeTestPlan(t, a)
	rec := httptest.NewRecorder()
	planHandler(a, a.Planner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plan", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// The web's PlanChart reads the chart package's MaxPrice off Plan.
	if !jsonKeyExists(got["Plan"], "MaxPrice") {
		t.Error("no Plan.MaxPrice")
	}
	for _, key := range []string{"Slots", "SlotsRange"} {
		if _, ok := got[key]; !ok {
			t.Errorf("no top-level %s", key)
		}
	}
	// The 72 h plan reaches past the 48 h the tail covers.
	if tail := string(got["PriceTail"]); tail != "[]" {
		t.Errorf("PriceTail = %q, want []", tail)
	}
}

func jsonKeyExists(raw json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}
