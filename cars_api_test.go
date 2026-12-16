package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/app"
)

// A save that doesn't mention the charger (an older page, a script) keeps it;
// an empty one clears it.
func TestSavingACarKeepsItsCharger(t *testing.T) {
	a := openTestApp(t)
	saved, err := a.SaveCar(app.Car{Name: "Blue", CapacityKWh: 60, ChargerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	carRoutes(r, a, func() {})
	put := func(body string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/cars/"+strconv.Itoa(saved.ID), strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		c, err := a.Cars()
		if err != nil || len(c) == 0 {
			t.Fatal(err)
		}
		return c[len(c)-1].ChargerID
	}
	if got := put(`{"name":"Blue","capacity_kwh":60}`); got != "c1" {
		t.Fatalf("charger %q after a save without it, want c1", got)
	}
	if got := put(`{"name":"Blue","capacity_kwh":60,"charger_id":""}`); got != "" {
		t.Fatalf("charger %q after clearing it", got)
	}
}
