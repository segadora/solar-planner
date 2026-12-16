package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// POST /api/planner/car-ready-by saves only the ready-by time and rebuilds
// the plan; it refuses a bad time and a planner without car charging.
func TestCarReadyByAPI(t *testing.T) {
	a := openTestApp(t)
	if a.Planner == nil {
		t.Fatal("test app has no planner")
	}
	store := a.Planner.Store()
	rebuilds := 0
	h := carReadyByHandler(a, func() { rebuilds++ })
	post := func(v string) int {
		req := httptest.NewRequest(http.MethodPost, "/planner/car-ready-by",
			strings.NewReader(url.Values{"car_ready_by": {v}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	// Car charging off: nothing to be ready for.
	if got := post("07:30"); got != http.StatusBadRequest || rebuilds != 0 {
		t.Fatalf("without car charging: %d (rebuilds %d), want 400 and none", got, rebuilds)
	}

	st, err := store.Settings()
	if err != nil {
		t.Fatal(err)
	}
	st.CarCapacityKWh, st.CarMaxKW, st.BatteryKWh = 73.9, 11, 25
	if err := store.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	if got := post("7:30"); got != http.StatusOK || rebuilds != 1 {
		t.Fatalf("7:30: %d (rebuilds %d), want 200 and one", got, rebuilds)
	}
	got, err := store.Settings()
	if err != nil {
		t.Fatal(err)
	}
	if got.CarReadyBy != "07:30" || got.CarMaxKW != 11 || got.CarCapacityKWh != 73.9 || got.BatteryKWh != 25 {
		t.Fatalf("saved %+v, want 07:30 and the rest untouched", got)
	}
	if code := post("25:00"); code != http.StatusBadRequest || rebuilds != 1 {
		t.Fatalf("25:00: %d (rebuilds %d), want 400 and no rebuild", code, rebuilds)
	}
	if code := post(""); code != http.StatusOK {
		t.Fatalf("empty: %d, want 200", code)
	}
	if got, _ := store.Settings(); got.CarReadyBy != "" {
		t.Fatalf("empty kept %q, want no deadline", got.CarReadyBy)
	}
}
