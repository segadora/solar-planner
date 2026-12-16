package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
)

// Without a serial server address the settings page says so (503) instead of
// failing, and GET /inverter (the history) is still its own route.
func TestInverterSettingsAPIWithoutAnInverter(t *testing.T) {
	a := openTestApp(t)
	r := chi.NewRouter()
	r.Get("/inverter", inverterHandler(a))
	routeInverterSettings(r, a)

	for _, path := range []string{"/inverter/settings", "/inverter/registers"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "no inverter is set up") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inverter", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"series"`) {
		t.Fatalf("history route: %d %s", rec.Code, rec.Body)
	}

	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("/inverter/settings", url.Values{"id": {"export_limit"}, "value": {"0"}}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("write without an inverter: %d %s", rec.Code, rec.Body)
	}
	if rec := post("/inverter/tou", url.Values{"n": {"x"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("period without a number: %d %s", rec.Code, rec.Body)
	}

	// A read-only environment refuses writes with 403.
	a.ReadOnly = true
	if rec := post("/inverter/settings", url.Values{"id": {"export_limit"}, "value": {"0"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("read-only write: %d %s", rec.Code, rec.Body)
	}
	if rec := post("/inverter/tou", url.Values{"n": {"2"}, "enabled": {"on"}, "priority": {"Load first"}, "start": {"01:00"}, "end": {"01:29"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("read-only period: %d %s", rec.Code, rec.Body)
	}
}

// The live sockets read on connect; without an inverter the page gets the
// reason as an error message.
func TestInverterSettingsLiveWithoutAnInverter(t *testing.T) {
	a := openTestApp(t)
	r := chi.NewRouter()
	routeInverterSettings(r, a)
	srv := httptest.NewServer(r)
	defer srv.Close()
	for _, path := range []string{"/inverter/settings/live", "/inverter/registers/live"} {
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, nil)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var m struct{ Type, Error string }
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_ = conn.Close()
		if m.Type != "error" || !strings.Contains(m.Error, "no inverter is set up") {
			t.Fatalf("%s: %+v", path, m)
		}
	}
	if !isLiveSettingsPath("/api/inverter/settings/live") || isLiveSettingsPath("/api/inverter/settings") {
		t.Fatal("isLiveSettingsPath")
	}
}
