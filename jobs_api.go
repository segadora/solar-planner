package main

import (
	"fmt"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/app"
)

// jobStateHandler serves POST /api/jobs/{name}/start and /stop: it sets the
// job's enabled flag in the jobs store. The scheduled runs (-scheduled and
// -loop) read that flag when they fire, so a stop takes effect
// at the next scheduled time and survives restarts.
func jobStateHandler(a *app.App, enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if _, ok := app.JobByName(name); !ok {
			http.Error(w, fmt.Sprintf("unknown job %q", name), http.StatusNotFound)
			return
		}
		if err := a.Jobs.SetEnabled(name, enabled); err != nil {
			log.Printf("jobs: set enabled %s = %v: %v", name, enabled, err)
			http.Error(w, "could not store the job state", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "Name": name, "Enabled": enabled})
	}
}

// jobRunHandler serves POST /api/jobs/{name}/run: one immediate run of the
// job in the background of the web process, outside its scheduled times.
func jobRunHandler(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if _, ok := app.JobByName(name); !ok {
			http.Error(w, fmt.Sprintf("unknown job %q", name), http.StatusNotFound)
			return
		}
		if err := a.RunNow(name); err != nil {
			log.Printf("jobs: run now %s: %v", name, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "Name": name, "Queued": true})
	}
}
