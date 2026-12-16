package zaptec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestChargersTokenCacheAndFilter(t *testing.T) {
	var logins, lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			logins.Add(1)
			_ = r.ParseForm()
			if r.PostForm.Get("grant_type") != "password" || r.PostForm.Get("username") != "u" || r.PostForm.Get("password") != "p" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprint(w, `{"access_token":"tok","token_type":"Bearer","expires_in":86400}`)
		case "/api/chargers":
			lists.Add(1)
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("InstallationId") != "inst" {
				t.Errorf("filter = %q", r.URL.Query().Get("InstallationId"))
			}
			_, _ = fmt.Fprint(w, `{"pages":1,"data":[{"id":"c1","name":"Garage","operatingMode":3,"isOnline":true},{"id":"c2","operatingMode":1}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New("u", "p")
	c.BaseURL = srv.URL
	for i := 0; i < 3; i++ {
		cs, err := c.Chargers(context.Background(), "inst")
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 2 || !cs[0].Charging() || cs[1].Charging() || cs[0].Name != "Garage" {
			t.Fatalf("chargers = %+v", cs)
		}
	}
	if logins.Load() != 1 || lists.Load() != 3 {
		t.Fatalf("logins=%d lists=%d", logins.Load(), lists.Load())
	}
}

func TestWrongPassword(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
	}))
	defer srv.Close()
	c := New("u", "bad")
	c.BaseURL = srv.URL
	if _, err := c.Chargers(context.Background(), ""); err == nil {
		t.Fatal("expected a login error")
	}
}

func TestRateLimitBackoff(t *testing.T) {
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			_, _ = fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		lists.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	c := New("u", "p")
	c.BaseURL = srv.URL
	c.now = func() time.Time { return now }
	if _, err := c.Chargers(context.Background(), ""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.Chargers(context.Background(), ""); !errors.Is(err, ErrRateLimited) || lists.Load() != 1 {
		t.Fatalf("no backoff: err=%v calls=%d", err, lists.Load())
	}
	now = now.Add(31 * time.Second)
	// The test server always rate limits, so the retry gets another 429; the
	// call going out at all proves the first backoff expired.
	if _, err := c.Chargers(context.Background(), ""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("after Retry-After: err = %v", err)
	}
	if lists.Load() != 2 {
		t.Fatalf("still backing off after Retry-After: %d", lists.Load())
	}
}

func TestReloginOn401(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			n := logins.Add(1)
			_, _ = fmt.Fprintf(w, `{"access_token":"tok%d","expires_in":3600}`, n)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, `{"pages":1,"data":[]}`)
	}))
	defer srv.Close()
	c := New("u", "p")
	c.BaseURL = srv.URL
	if _, err := c.Chargers(context.Background(), ""); err != nil || logins.Load() != 2 {
		t.Fatalf("err=%v logins=%d", err, logins.Load())
	}
}

// Power reads the TotalChargePower observation from the charger state, with
// the observation id resolved from /api/constants — fetched once and cached
// across polls.
func TestPowerReadsTotalChargePower(t *testing.T) {
	var consts, states atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			_, _ = fmt.Fprint(w, `{"access_token":"tok","expires_in":86400}`)
		case "/api/constants":
			consts.Add(1)
			_, _ = fmt.Fprint(w, `{
				"ObservationIds": {"ChargerOperationMode": 710},
				"Schema": {
					"3": {"Observations": {"TotalChargePower": 402, "TotalConsumePower": 403}}
				}}`)
		case "/api/chargers/c1/state":
			states.Add(1)
			_, _ = fmt.Fprint(w, `[{"StateId":402,"Value":"6600"},{"StateId":710,"Value":"3"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New("u", "p")
	c.BaseURL = srv.URL
	ctx := context.Background()
	w, ok, err := c.Power(ctx, "c1")
	if err != nil || !ok || w != 6600 {
		t.Fatalf("power = %v, ok %v, err %v, want 6600 W", w, ok, err)
	}
	if _, _, err = c.Power(ctx, "c1"); err != nil || consts.Load() != 1 {
		t.Fatalf("constants must be fetched once: consts=%d err=%v", consts.Load(), err)
	}
}

// A state without the observation, or with a nonsense value, is no value —
// not an error.
func TestPowerWithoutObservation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			_, _ = fmt.Fprint(w, `{"access_token":"tok","expires_in":86400}`)
		case "/api/constants":
			_, _ = fmt.Fprint(w, `{"ObservationIds": {"TotalChargePower": 402}}`)
		case "/api/chargers/c1/state":
			_, _ = fmt.Fprint(w, `[{"StateId":710,"Value":"3"}]`)
		case "/api/chargers/c2/state":
			_, _ = fmt.Fprint(w, `[{"StateId":402,"ValueAsString":"not a number"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New("u", "p")
	c.BaseURL = srv.URL
	ctx := context.Background()
	if w, ok, err := c.Power(ctx, "c1"); err != nil || ok || w != 0 {
		t.Fatalf("c1: power %v ok %v err %v, want no value", w, ok, err)
	}
	if w, ok, err := c.Power(ctx, "c2"); err != nil || ok || w != 0 {
		t.Fatalf("c2: power %v ok %v err %v, want no value", w, ok, err)
	}
}
