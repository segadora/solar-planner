package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEnergyDaysAPI(t *testing.T) {
	a := openTestApp(t)
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, a.Location)
	h := energyDaysHandler(a, func() time.Time { return now })

	get := func(q string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/energy/days"+q, nil))
		return rec
	}
	for _, q := range []string{"?days=0", "?days=63", "?days=x"} {
		if rec := get(q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, rec.Code)
		}
	}

	rec := get("")
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got energyDaysResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Days) != 14 {
		t.Fatalf("%d days, want 14 by default", len(got.Days))
	}
	// Newest first: today up to now, then whole local days back.
	first, last := got.Days[0], got.Days[13]
	if first.Day != "2026-12-07" || !first.To.Equal(now) ||
		!first.From.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, a.Location)) {
		t.Errorf("today = %+v", first)
	}
	if last.Day != "2026-11-24" || !last.To.Equal(time.Date(2026, 11, 25, 0, 0, 0, 0, a.Location)) {
		t.Errorf("oldest = %+v", last)
	}

	if rec := get("?days=3"); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Days) != 3 {
		t.Fatalf("days=3 gave %d days (%v)", len(got.Days), err)
	}
}
