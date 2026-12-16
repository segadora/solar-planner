package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// POST /api/guard/reset: refused cross-site, clears a stored trip same-site.
func TestGuardResetAPI(t *testing.T) {
	a := openTestApp(t)
	if a.Planner == nil {
		t.Fatal("test app has no planner")
	}
	store := a.Planner.Store()
	if err := store.SetGuardTripped(time.Now(), "test"); err != nil {
		t.Fatal(err)
	}
	post := func(h http.HandlerFunc, site string) int {
		req := httptest.NewRequest(http.MethodPost, "/guard/reset", nil)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	h := guardResetHandler(a, true)
	for _, site := range []string{"cross-site", "same-site"} {
		if got := post(h, site); got != http.StatusForbidden {
			t.Fatalf("Sec-Fetch-Site %q: %d, want 403", site, got)
		}
		if gs, err := store.GuardState(); err != nil || !gs.Tripped {
			t.Fatalf("a refused reset cleared the trip: %+v, %v", gs, err)
		}
	}
	if got := post(guardResetHandler(a, false), ""); got != http.StatusNotFound {
		t.Fatalf("planner disabled: %d, want 404", got)
	}
	if got := post(h, "same-origin"); got != http.StatusOK {
		t.Fatalf("same-origin: %d, want 200", got)
	}
	if gs, err := store.GuardState(); err != nil || gs.Tripped {
		t.Fatalf("stored trip after reset = %+v, %v; want cleared", gs, err)
	}
}
