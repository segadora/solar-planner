package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/planner"
)

func TestCarSessionsDays(t *testing.T) {
	for q, want := range map[string]int{"": 14, "7": 7, "90": 90, "0": -1, "91": -1, "x": -1} {
		got, err := carSessionsDays(q)
		if want < 0 {
			if err == nil {
				t.Errorf("days=%q: no error", q)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("days=%q = %d %v, want %d", q, got, err, want)
		}
	}
}

// The history answers an empty list, never null.
func TestCarSessionsAPINotConfigured(t *testing.T) {
	h := carSessionsHandler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/car/sessions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got struct {
		Configured bool
		Sessions   []any
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Configured || got.Sessions == nil || len(got.Sessions) != 0 {
		t.Fatalf("got %s, want Configured false and Sessions []", rec.Body)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/car/sessions?days=0", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("days=0: %d, want 400", rec.Code)
	}
}

// The Car page's plan: the half hours that end after now, for 24 h at most,
// with the price and the car's planned power.
func TestCarPlanSlots(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)
	p := &planner.Plan{}
	for i := range 60 { // 30 h of half hours
		s := planner.SlotView{}
		s.Start, s.End = t0.Add(time.Duration(i)*30*time.Minute), t0.Add(time.Duration(i+1)*30*time.Minute)
		s.Buy, s.Hours = float64(i)/10, 0.5
		if i == 8 {
			s.CarKW, s.Forecast, s.CarID = 11, true, 2
		}
		p.Slots = append(p.Slots, s)
	}
	now := t0.Add(40 * time.Minute) // inside the second half hour
	got := carPlanSlots(p, now)
	if len(got) != 48 {
		t.Fatalf("%d slots, want 48 (24 h)", len(got))
	}
	if !got[0].Start.Equal(t0.Add(30*time.Minute)) || got[0].Buy != 0.1 {
		t.Errorf("first slot %+v, want the current half hour", got[0])
	}
	if got[7].CarKW != 11 || !got[7].Forecast || got[7].CarID != 2 {
		t.Errorf("slot 8 %+v, want 11 kW forecast", got[7])
	}
	if carPlanSlots(nil, now) == nil {
		t.Error("nil plan gave nil, want []")
	}
}

// The charge speed's handler checks the number, and a refusal reaches the
// page as an error.
func TestCarLimitAPI(t *testing.T) {
	h := carLimitHandler(&app.App{ReadOnly: true})
	for body, want := range map[string]string{
		"charger=c1&amps=x":  "amps must be a whole number",
		"charger=c1":         "amps must be a whole number",
		"charger=c1&amps=10": app.ErrReadOnly.Error(),
	} {
		req := httptest.NewRequest(http.MethodPost, "/car/limit", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want %q", body, rec.Code, rec.Body, want)
		}
	}
}
