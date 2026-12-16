package main

// The cars: managed from Settings, and each car's state pushed by its bridge.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/app"
)

func carRoutes(api chi.Router, a *app.App, rebuild func()) {
	fail := func(w http.ResponseWriter, err error) {
		code := http.StatusBadRequest
		if errors.Is(err, app.ErrCarNotFound) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error()})
	}
	id := func(r *http.Request) int {
		n, _ := strconv.Atoi(chi.URLParam(r, "id"))
		return n
	}
	decode := func(w http.ResponseWriter, r *http.Request, v any) error {
		return json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v)
	}
	save := func(w http.ResponseWriter, r *http.Request, carID int) {
		var body struct {
			app.Car
			ChargerID *string `json:"charger_id"`
		}
		err := decode(w, r, &body)
		c := body.Car
		c.ID = carID
		// Not mentioned (an older page, a script): the charger stays.
		if body.ChargerID != nil {
			c.ChargerID = *body.ChargerID
		} else if err == nil && carID > 0 {
			c.ChargerID, err = a.CarCharger(carID)
		}
		if err == nil {
			err = a.CheckAILock(time.Now().In(a.Location))
		}
		if err == nil {
			c, err = a.SaveCar(c)
		}
		if err != nil {
			fail(w, err)
			return
		}
		a.LogEvent("settings", "manual", "save", "car "+c.Name+" saved", nil)
		rebuild()
		writeJSON(w, http.StatusOK, c)
	}
	api.Get("/cars", func(w http.ResponseWriter, r *http.Request) {
		cars, err := a.Cars()
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"cars": cars})
	})
	api.Post("/cars", func(w http.ResponseWriter, r *http.Request) { save(w, r, 0) })
	api.Put("/cars/{id}", func(w http.ResponseWriter, r *http.Request) {
		if id(r) <= 0 {
			fail(w, app.ErrCarNotFound)
			return
		}
		save(w, r, id(r))
	})
	api.Delete("/cars/{id}", func(w http.ResponseWriter, r *http.Request) {
		err := a.CheckAILock(time.Now().In(a.Location))
		if err == nil {
			err = a.DeleteCar(id(r))
		}
		if err != nil {
			fail(w, err)
			return
		}
		a.LogEvent("settings", "manual", "save", "car deleted", nil)
		rebuild()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// A car's bridge reports here.
	api.Put("/cars/{id}/state", func(w http.ResponseWriter, r *http.Request) {
		var s app.CarState
		err := decode(w, r, &s)
		if err == nil {
			err = a.PushCarState(id(r), s, time.Now())
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
}
