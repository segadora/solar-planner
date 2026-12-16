package main

import (
	"errors"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/app"
	"solar-planner/internal/integrations"
)

// integrationsAPI serves the per-integration switch and status:
//
//	GET  /         the state of every covered integration
//	POST /{name}   form field enabled=on|off; returns the list, 404 for an unknown name,
//	               403 for a cross-site request
func integrationsAPI(a *app.App) http.Handler {
	r := chi.NewRouter()
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.IntegrationStates())
	})
	r.Post("/{name}", func(w http.ResponseWriter, r *http.Request) {
		if !sameSite(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-site request refused"})
			return
		}
		name := chi.URLParam(r, "name")
		if !integrations.Known(name) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown integration"})
			return
		}
		var enabled bool
		switch r.FormValue("enabled") {
		case "on":
			enabled = true
		case "off":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "enabled must be on or off"})
			return
		}
		if err := a.SetIntegration(name, enabled); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, a.IntegrationStates())
	})
	return r
}

// sameSite refuses cross-site requests by the browser's Sec-Fetch-Site header:
// "same-origin" (the app's own page) and "none" (typed or bookmarked) pass, so
// do clients that send no header (curl, scripts). Origin is not compared with
// Host because a reverse proxy may rewrite Host.
func sameSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

// healthHandler serves GET /api/health: the jobs (with each one's enabled
// flag, so the page can show a stopped one as such instead of late), and the
// state of the integration behind each fetch job so the page can show a
// disabled one as such instead of green.
func healthHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		if h, err := a.JobHealth(); err != nil {
			log.Printf("health: %v", err)
			data["HealthError"] = err.Error()
		} else {
			data["Health"] = h
		}
		data["Integrations"] = a.JobIntegrations() // job name -> integration state
		writeJSON(w, http.StatusOK, data)
	}
}

// aiChatGate decides whether /api/ai/chat may proceed: 400 when AI is not
// configured, 409 while the AI integration is disabled (a chat failure is the
// user's own request and does not count towards disabling it). Status 0 means
// go ahead.
func aiChatGate(a *app.App) (status int, msg string) {
	if a.AI == nil || !a.AI.Configured() {
		return http.StatusBadRequest, "AI is not configured"
	}
	if err := a.CheckIntegration(integrations.AI); err != nil {
		return http.StatusConflict, err.Error()
	}
	return 0, ""
}

// reviewErrorStatus is the status of a failed /api/planner/review: 409 while
// the AI integration is disabled, the same as /api/ai/chat, otherwise 400.
func reviewErrorStatus(err error) int {
	if errors.Is(err, integrations.ErrDisabled) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}
