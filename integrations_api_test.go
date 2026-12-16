package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"solar-planner/internal/dbtest"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/appconfig"
	"solar-planner/internal/integrations"
)

func TestIntegrationsAPI(t *testing.T) {
	_, dsn := dbtest.NewWithURL(t)
	t.Setenv("DATABASE_URL", dsn)
	a, err := app.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	h := integrationsAPI(a)

	post := func(name, enabled string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/"+name, strings.NewReader(url.Values{"enabled": {enabled}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	state := func(rec *httptest.ResponseRecorder, name string) integrations.State {
		t.Helper()
		var list []integrations.State
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		if len(list) != len(integrations.Names) {
			t.Fatalf("%d integrations, want %d", len(list), len(integrations.Names))
		}
		for _, s := range list {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("%s missing", name)
		return integrations.State{}
	}

	if rec := post("solcast", "off"); rec.Code != http.StatusOK || !state(rec, "solcast").Disabled {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if s := state(rec, "solcast"); !s.Disabled || s.Auto || s.Title != "Solcast" {
		t.Fatalf("GET after disable: %+v", s)
	}
	if rec := post("solcast", "on"); rec.Code != http.StatusOK || state(rec, "solcast").Disabled {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body)
	}
	if rec := post("nope", "on"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown name: %d", rec.Code)
	}
	if rec := post("solcast", "maybe"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad value: %d", rec.Code)
	}
	// The switch is logged.
	es, _ := a.Events.List("integration", 10)
	if len(es) != 2 || es[0].Detail != "Solcast enabled again" || es[1].Detail != "Solcast disabled by the user" {
		t.Fatalf("activity: %+v", es)
	}
}

// A cross-site POST is refused; same-origin, "none" and header-less ones pass.
func TestIntegrationsAPIRefusesCrossSite(t *testing.T) {
	a := openTestApp(t)
	h := integrationsAPI(a)
	post := func(site string) int {
		req := httptest.NewRequest(http.MethodPost, "/solcast", strings.NewReader(url.Values{"enabled": {"off"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, site := range []string{"cross-site", "same-site"} {
		if got := post(site); got != http.StatusForbidden {
			t.Fatalf("Sec-Fetch-Site %q: %d, want 403", site, got)
		}
	}
	for _, s := range a.IntegrationStates() {
		if s.Disabled {
			t.Fatalf("a refused request changed %s", s.Name)
		}
	}
	for _, site := range []string{"same-origin", "none", ""} {
		if got := post(site); got != http.StatusOK {
			t.Fatalf("Sec-Fetch-Site %q: %d, want 200", site, got)
		}
	}
}

// The Overview page reads Integrations from /api/overview, so the handler
// itself must carry the states, an auto-disabled one included.
func TestOverviewCarriesIntegrationStates(t *testing.T) {
	a := openTestApp(t)
	for i := 0; i < integrations.Threshold; i++ {
		if _, err := a.Integrations.Failure(integrations.Carnot, errors.New("HTTP 502"), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	overviewHandler(a, func() *app.JobHealth { return nil }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got struct{ Integrations []integrations.State }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if len(got.Integrations) != len(integrations.Names) {
		t.Fatalf("%d integrations, want %d: %s", len(got.Integrations), len(integrations.Names), rec.Body)
	}
	for _, s := range got.Integrations {
		if s.Name == integrations.Carnot {
			if !s.Disabled || !s.Auto || s.LastError != "HTTP 502" {
				t.Fatalf("carnot: %+v", s)
			}
			return
		}
	}
	t.Fatal("carnot missing")
}

func openTestApp(t *testing.T) *app.App {
	t.Helper()
	_, dsn := dbtest.NewWithURL(t)
	t.Setenv("DATABASE_URL", dsn)
	a, err := app.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// A broken state read answers [] (and logs), never null.
func TestIntegrationsAPIListIsAnArrayOnError(t *testing.T) {
	a := openTestApp(t)
	h := integrationsAPI(a)
	_ = a.Close()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("%d %q, want 200 []", rec.Code, rec.Body)
	}
}

// The Health page gets the integration behind each fetch job, so a disabled
// one can be shown as such.
func TestHealthCarriesIntegrationState(t *testing.T) {
	a := openTestApp(t)
	if err := a.SetIntegration(integrations.Solcast, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < integrations.Threshold; i++ {
		if _, err := a.Integrations.Failure(integrations.Carnot, errors.New("HTTP 502"), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	healthHandler(a).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var got struct {
		Health       []struct{ Name string }
		Integrations map[string]integrations.State
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Health) == 0 {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if len(got.Integrations) != 3 {
		t.Fatalf("integrations: %+v", got.Integrations)
	}
	if s := got.Integrations["fetch-solcast"]; s.Name != "solcast" || !s.Disabled || s.Auto {
		t.Fatalf("fetch-solcast: %+v", s)
	}
	if s := got.Integrations["fetch-carnot"]; s.Name != "carnot" || !s.Disabled || !s.Auto || s.LastError != "HTTP 502" {
		t.Fatalf("fetch-carnot: %+v", s)
	}
	if s := got.Integrations["fetch-prices"]; s.Name != "energidataservice" || s.Disabled {
		t.Fatalf("fetch-prices: %+v", s)
	}
}

// With AI disabled, chat and review answer the same status (409).
func TestAIDisabledAnswers409(t *testing.T) {
	a := openTestApp(t)
	if status, _ := aiChatGate(a); status != http.StatusBadRequest {
		t.Fatalf("not configured: %d, want 400", status)
	}
	a.ConfigureAI(appconfig.Credentials{AIProvider: "deepseek", AIAPIKey: "k", AIModel: "m"})
	if status, msg := aiChatGate(a); status != 0 {
		t.Fatalf("enabled: %d %q", status, msg)
	}
	if err := a.SetIntegration(integrations.AI, false); err != nil {
		t.Fatal(err)
	}
	status, msg := aiChatGate(a)
	if status != http.StatusConflict || msg != "integration disabled by the user" {
		t.Fatalf("chat: %d %q, want 409", status, msg)
	}
	_, err := a.StartAIReview(nil)
	if got := reviewErrorStatus(err); got != http.StatusConflict {
		t.Fatalf("review: %d (%v), want 409", got, err)
	}
	if got := reviewErrorStatus(errors.New("the plan is empty")); got != http.StatusBadRequest {
		t.Fatalf("other review errors: %d, want 400", got)
	}
}
