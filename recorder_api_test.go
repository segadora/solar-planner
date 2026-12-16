package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"solar-planner/internal/recorder"
)

func TestRecorderAPI(t *testing.T) {
	a := openTestApp(t)
	h := recorderAPI(a)

	do := func(method, path string, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder) recorderStatus {
		t.Helper()
		var s recorderStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		return s
	}

	// Nothing recorded yet: unavailable, but defaults are there.
	rec := do(http.MethodGet, "/", nil, nil)
	if s := decode(rec); rec.Code != 200 || s.Available || s.Retention.RecentDays != 14 {
		t.Fatalf("fresh: %d %s", rec.Code, rec.Body)
	}

	bad := []url.Values{
		{"recent_days": {"0"}},
		{"recent_days": {"x"}},
		{"archive_days": {"-1"}},
		{"minute_days": {"1.5"}},
	}
	for _, f := range bad {
		if rec := do(http.MethodPost, "/settings", f, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%v: status %d, want 400", f, rec.Code)
		}
	}
	// Nothing invalid was saved.
	if s := decode(do(http.MethodGet, "/", nil, nil)); s.Retention.RecentDays != 14 {
		t.Fatalf("invalid post changed settings: %+v", s)
	}
	if rec := do(http.MethodPost, "/settings", url.Values{"recent_days": {"3"}}, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", rec.Code)
	}

	rec = do(http.MethodPost, "/settings", url.Values{"recent_days": {"3"}, "archive_days": {"0"}, "minute_days": {"365"}}, nil)
	if s := decode(rec); rec.Code != 200 || s.Retention != (recorder.Retention{RecentDays: 3, MinuteDays: 365}) {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	// archive_days below recent_days would delete the archive before the
	// samples it holds.
	rec = do(http.MethodPost, "/settings", url.Values{"recent_days": {"30"}, "archive_days": {"7"}}, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "archive_days") {
		t.Fatalf("archive_days < recent_days: %d %s", rec.Code, rec.Body)
	}
	if s := decode(do(http.MethodGet, "/", nil, nil)); s.Retention.RecentDays != 3 {
		t.Fatalf("refused post changed the retention: %+v", s.Retention)
	}

	// With a recording the status carries the figures.
	st := a.Raw
	now := time.Now()
	w := recorder.NewWriter(st, "fake", now)
	w.Add(recorder.Reading{At: now, Values: map[string]float64{recorder.MetricPV: 5}})
	if err := w.Flush(now, true); err != nil {
		t.Fatal(err)
	}
	s := decode(do(http.MethodGet, "/", nil, nil))
	// The recorder has not finished a maintenance pass: what needs a scan is
	// "not measured", not 0 and not a wrong span.
	if !s.Available || s.StatsAt != nil || s.EstimatedBytes != nil || s.GrowthPerYearBytes != nil || s.Samples != nil {
		t.Fatalf("without a stats row: %+v", s)
	}
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	s = decode(do(http.MethodGet, "/", nil, nil))
	if !s.Available || s.MetricCount != 1 || s.State == nil || s.State.Source != "fake" || s.State.Phase != recorder.PhaseWaiting || s.Samples == nil || s.DBBytes == 0 {
		t.Fatalf("status with data: %+v", s)
	}

	// A partial post keeps the rest of the retention.
	if s := decode(do(http.MethodPost, "/settings", url.Values{"recent_days": {"5"}}, nil)); s.Retention.MinuteDays != 365 || s.Retention.RecentDays != 5 {
		t.Fatalf("partial: %+v", s)
	}
}

// A recording that cannot be read (the database is gone) answers 200 with a
// fixed note: the page must stay usable.
func TestRecorderStatusWithAnUnreadableRecording(t *testing.T) {
	a := openTestApp(t)
	gone, err := sql.Open("pgx", "postgres://solar@127.0.0.1:1/solar?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	_ = gone.Close()
	a.Raw = recorder.New(gone)
	h := recorderAPI(a)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var s recorderStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || rec.Code != 200 || s.Available || s.Retention.RecentDays != 14 {
		t.Fatalf("unreadable recording: %d %s (%v)", rec.Code, rec.Body, err)
	}
	// A fixed sentence, so the card can translate it; the driver's error
	// stays in the log (the endpoint has no auth).
	if s.Note != noteUnreadable {
		t.Fatalf("the note = %q, want the unreadable sentence", s.Note)
	}
}

// A saved settings row that cannot be used is reported, the defaults are
// served and a save repairs it.
func TestRecorderStatusWithCorruptSettings(t *testing.T) {
	a := openTestApp(t)
	if _, err := a.DB.Exec(`INSERT INTO recorder_settings (id, settings) VALUES (1, '{"retention": ')
		ON CONFLICT (id) DO UPDATE SET settings = EXCLUDED.settings`); err != nil {
		t.Fatal(err)
	}
	h := recorderAPI(a)
	get := func() recorderStatus {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		var s recorderStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || rec.Code != 200 {
			t.Fatalf("%d %s (%v)", rec.Code, rec.Body, err)
		}
		return s
	}
	if s := get(); s.SettingsError == "" || s.Retention.RecentDays != 14 {
		t.Fatalf("corrupt settings: %+v", s)
	}
	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(url.Values{"recent_days": {"7"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("save over a corrupt row: %d %s", rec.Code, rec.Body)
	}
	if s := get(); s.SettingsError != "" || s.Retention.RecentDays != 7 {
		t.Fatalf("after the save: %+v", s)
	}
}

// With a day of recording and a tier kept forever the status carries the
// yearly growth estimate, as the recorder measured it; with everything bounded
// it is 0. The estimate follows the saved retention without a new measurement.
func TestRecorderStatusGrowthEstimate(t *testing.T) {
	a := openTestApp(t)
	st := a.Raw
	now := time.Now()
	w := recorder.NewWriter(st, "fake", now.Add(-26*time.Hour))
	for m := 26 * 60; m > 0; m-- {
		w.Add(recorder.Reading{At: now.Add(-time.Duration(m) * time.Minute), Values: map[string]float64{recorder.MetricPV: float64(m)}})
	}
	if err := w.Flush(now, true); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	h := recorderAPI(a)
	get := func() recorderStatus {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		var s recorderStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || rec.Code != 200 {
			t.Fatalf("%d %s (%v)", rec.Code, rec.Body, err)
		}
		return s
	}
	if s := get(); s.GrowthPerYearBytes == nil || *s.GrowthPerYearBytes <= 0 {
		t.Fatalf("default retention keeps minutes forever, estimate = %v", s.GrowthPerYearBytes)
	}
	if err := a.RecSettings.Save(recorder.Settings{Retention: recorder.Retention{RecentDays: 7, ArchiveDays: 30, MinuteDays: 30}}); err != nil {
		t.Fatal(err)
	}
	if s := get(); s.GrowthPerYearBytes == nil || *s.GrowthPerYearBytes != 0 {
		t.Fatalf("everything bounded, estimate = %v", s.GrowthPerYearBytes)
	}
}

// The status is answered from the recorder_stats row: with every tier table
// emptied behind it, the figures are still the stored ones.
func TestRecorderStatusReadsOnlyTheStatsRow(t *testing.T) {
	a := openTestApp(t)
	st := a.Raw
	now := time.Now()
	w := recorder.NewWriter(st, "fake", now.Add(-26*time.Hour))
	for m := 26 * 60; m > 0; m-- {
		w.Add(recorder.Reading{At: now.Add(-time.Duration(m) * time.Minute), Values: map[string]float64{recorder.MetricPV: float64(m)}})
	}
	if err := w.Flush(now, true); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshStats(now); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"sample", "minute", "archive", "raw_block", "raw_archive"} {
		if _, err := a.DB.Exec(`DELETE FROM ` + table); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	recorderAPI(a).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var s recorderStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s (%v)", rec.Code, rec.Body, err)
	}
	if !s.Available || s.Samples == nil || s.Minutes == nil || s.EstimatedBytes == nil || s.EstimatedBytes.Minutes == 0 || s.GrowthPerYearBytes == nil || *s.GrowthPerYearBytes <= 0 {
		t.Fatalf("status = %+v, want the stored figures", s)
	}
}

// Mounted under /api/recorder like in main, the status answers without a
// trailing slash too.
func TestRecorderMountedWithoutTrailingSlash(t *testing.T) {
	a := openTestApp(t)
	api := chi.NewRouter()
	api.Mount("/recorder", recorderAPI(a))
	root := chi.NewRouter()
	root.Mount("/api", api)
	for _, path := range []string{"/api/recorder", "/api/recorder/"} {
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var s recorderStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || rec.Code != 200 || s.Retention.RecentDays != 14 {
			t.Fatalf("GET %s: %d %s (%v)", path, rec.Code, rec.Body, err)
		}
	}
}
