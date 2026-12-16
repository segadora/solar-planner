package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/app"
	"solar-planner/internal/growatt"
	"solar-planner/internal/live"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// inverterSettingsData is the body of GET /api/inverter/settings.
type inverterSettingsData struct {
	*growatt.SettingsView
	// ReadOnly: writes are refused here (CONTROL_ENABLED=false).
	ReadOnly bool `json:"readOnly"`
	// PlannerSlots is the number of time-of-use periods the planner owns
	// (1–PlannerSlots; it runs the plan in period 1). While Managed
	// (automatic control or an override is on, or an AI plan is applied)
	// those periods and the Managed settings are the planner's and refused
	// here; the other periods are the user's.
	PlannerSlots int  `json:"plannerSlots"`
	Managed      bool `json:"managed"`
	// GuardTripped: every write is refused until the guard is reset.
	GuardTripped bool `json:"guardTripped"`
}

// routeInverterSettings adds the Inverter → Settings page's routes to the
// API router (explicit paths: a mount on /inverter would take over GET
// /inverter, the history):
//
//	GET  /inverter/settings   every setting, decoded, and the time-of-use periods
//	POST /inverter/settings   id, value: write one setting ("now" sets the clock)
//	POST /inverter/tou        n, enabled, priority, start, end: write one period
//	GET  /inverter/registers  the raw holding and input register ranges
//	GET  /inverter/settings/live, /inverter/registers/live
//	                          the same, live over a WebSocket (live.Poller)
//
// A write reads both again at once, so every open page shows it.
func routeInverterSettings(r chi.Router, a *app.App) {
	settingsLive := live.NewPoller(settingsLiveEvery, liveReadTimeout, func(ctx context.Context) (any, error) {
		return inverterSettingsPayload(ctx, a)
	})
	registersLive := live.NewPoller(registersLiveEvery, liveReadTimeout, func(ctx context.Context) (any, error) {
		blocks, err := a.InverterRegisters(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"blocks": blocks}, nil
	})
	written := func() {
		settingsLive.Kick()
		registersLive.Kick()
	}
	r.Get("/inverter/settings/live", settingsLive.ServeHTTP)
	r.Get("/inverter/registers/live", registersLive.ServeHTTP)

	r.Get("/inverter/settings", func(w http.ResponseWriter, r *http.Request) {
		out, err := inverterSettingsPayload(r.Context(), a)
		if err != nil {
			writeJSON(w, inverterErrorStatus(err), map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	r.Post("/inverter/settings", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		got, err := a.WriteInverterSetting(r.Context(), r.PostForm.Get("id"), r.PostForm.Get("value"), "manual")
		written()
		if err != nil {
			writeJSON(w, inverterErrorStatus(err), map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "setting": got})
	})
	r.Post("/inverter/tou", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		f := r.PostForm
		n, err := strconv.Atoi(f.Get("n"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "the period number is missing"})
			return
		}
		enabled := false
		switch strings.ToLower(f.Get("enabled")) {
		case "1", "true", "on":
			enabled = true
		}
		got, err := a.WriteInverterTou(r.Context(), n, enabled, f.Get("priority"), f.Get("start"), f.Get("end"))
		written()
		if err != nil {
			writeJSON(w, inverterErrorStatus(err), map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "period": got})
	})
	r.Get("/inverter/registers", func(w http.ResponseWriter, r *http.Request) {
		blocks, err := a.InverterRegisters(r.Context())
		if err != nil {
			writeJSON(w, inverterErrorStatus(err), map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"blocks": blocks})
	})
}

// The live pages' read intervals: the settings (three block reads) every 5 s,
// the raw dump (six) every 10 s. The recorder polls the same RS485 bus once a
// second, and a read is only made while a page is open.
const (
	settingsLiveEvery  = 5 * time.Second
	registersLiveEvery = 10 * time.Second
	liveReadTimeout    = 20 * time.Second
)

// inverterSettingsPayload reads the settings with the page's lock state.
func inverterSettingsPayload(ctx context.Context, a *app.App) (*inverterSettingsData, error) {
	v, err := a.InverterSettings(ctx)
	if err != nil {
		return nil, err
	}
	out := &inverterSettingsData{SettingsView: v, ReadOnly: a.ReadOnly, GuardTripped: a.GuardStatus().Tripped,
		PlannerSlots: planner.PlanSlots, Managed: a.PlannerManagesInverter(time.Now())}
	return out, nil
}

// inverterErrorStatus is the HTTP status of an inverter read or write error.
func inverterErrorStatus(err error) int {
	switch {
	case errors.Is(err, solar.ErrNotConfigured):
		return http.StatusServiceUnavailable
	case errors.Is(err, app.ErrReadOnly), errors.Is(err, growatt.ErrReadOnlySetting):
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}

// isLiveSettingsPath is a settings page WebSocket: long-lived, so outside the
// request timeout.
func isLiveSettingsPath(p string) bool {
	return p == "/api/inverter/settings/live" || p == "/api/inverter/registers/live"
}
