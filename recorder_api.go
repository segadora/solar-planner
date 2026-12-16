package main

import (
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/app"
	"solar-planner/internal/recorder"
)

// Fixed sentences for the card, which translates them (the wording is the
// key of the translation, so it changes together with web/src/lib/da.ts). The
// endpoint has no auth, so nothing derived from the driver goes into either.
const (
	noteUnreadable     = "The recorded data could not be read; the web log has the reason."
	settingsUnreadable = "The saved recording settings could not be read; the defaults are shown and the web log has the reason."
)

// recorderStatus is the body of GET /api/recorder.
type recorderStatus struct {
	// Available is false until the recorder has written anything (its state
	// row or a metric); the figures below are then absent but the settings
	// are still there.
	Available bool `json:"available"`
	recorder.Info
	Retention recorder.Retention `json:"retention"`
	Now       time.Time          `json:"now"`
	// GrowthPerYearBytes is an ESTIMATE of what the tiers kept forever add in
	// a year, from the last 24 hours as the recorder measured them in its
	// last maintenance pass; 0 when nothing grows without bound or there is
	// too little data to tell, null when the recorder has not measured yet.
	// Like Info's estimated_bytes it is not read from the database per request.
	GrowthPerYearBytes *int64 `json:"growth_per_year_bytes"`
	// Note says the recording could not be read without echoing the
	// driver's message; it is a fixed sentence, so the card can translate it. SettingsError that the saved settings are unusable and
	// the defaults are shown. The page stays usable either way.
	Note          string `json:"note,omitempty"`
	SettingsError string `json:"settings_error,omitempty"`
}

func recorderState(a *app.App) (recorderStatus, error) {
	// A saved row that cannot be read leaves the defaults and a message: the
	// card must still render so the settings can be saved again.
	set, setErr := a.RecSettings.Load()
	out := recorderStatus{Retention: set.Retention, Now: time.Now().UTC()}
	if setErr != nil {
		log.Printf("recorder: read recording settings: %v", setErr)
		out.SettingsError = settingsUnreadable
	}
	if a.Raw == nil {
		return out, nil
	}
	info, err := a.Raw.Info()
	if err != nil {
		// A database that is down or refuses the query: say so, do not fail.
		// The caller gets a fixed sentence; the driver's wording stays in the
		// log (the endpoint has no auth, and the card translates the sentence
		// instead of appending English to Danish).
		log.Printf("recorder status: %v", err)
		out.Note = noteUnreadable
		return out, nil
	}
	if info.State == nil && info.MetricCount == 0 {
		return out, nil // the recorder never ran: nothing to show yet
	}
	out.Available, out.Info = true, info
	out.GrowthPerYearBytes = info.GrowthPerYear(set.Retention)
	return out, nil
}

// recorderAPI serves the data recording card and the health row:
//
//	GET  /           recorder state, disk use, spans, retention
//	POST /settings   form fields recent_days, archive_days, minute_days
//	                 (any subset); returns the same as GET, 400 when a value is
//	                 invalid, 403 for a cross-site request
func recorderAPI(a *app.App) http.Handler {
	r := chi.NewRouter()
	get := func(w http.ResponseWriter, status int) {
		s, err := recorderState(a)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, status, s)
	}
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) { get(w, http.StatusOK) })
	r.Post("/settings", func(w http.ResponseWriter, r *http.Request) {
		if !sameSite(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-site request refused"})
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// A saved row that is corrupt or invalid is replaced by what is posted
		// on top of the defaults (Load returns them with the error).
		cur, _ := a.RecSettings.Load()
		next, err := recorder.FromForm(r.PostForm, cur)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := a.RecSettings.Save(next); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		get(w, http.StatusOK)
	})
	return r
}
