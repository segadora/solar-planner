package forecast

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
)

func TestCallDue(t *testing.T) {
	const refresh, limit = 3 * time.Hour, 8
	last := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		last, now time.Time
		used      int
		limited   time.Time
		force     bool
		due       bool
	}{
		{"no call yet", time.Time{}, last, 0, time.Time{}, false, true},
		{"exactly Refresh later", last, last.Add(refresh), 4, time.Time{}, false, true},
		{"a few seconds short (start-up jitter)", last, last.Add(refresh - 3*time.Second), 4, time.Time{}, false, true},
		{"at the grace", last, last.Add(refresh - refreshGrace), 4, time.Time{}, false, true},
		{"before the grace", last, last.Add(refresh - refreshGrace - time.Second), 4, time.Time{}, false, false},
		{"half an hour later", last, last.Add(30 * time.Minute), 4, time.Time{}, false, false},
		{"force skips the wait", last, last.Add(30 * time.Minute), 4, time.Time{}, true, true},
		{"daily limit reached", last, last.Add(refresh), limit, time.Time{}, false, false},
		{"force keeps the daily limit", last, last.Add(refresh), limit, time.Time{}, true, false},
		{"429 earlier today", last, last.Add(refresh), 4, last, false, false},
		{"force keeps the 429 stop", last, last.Add(refresh), 4, last, true, false},
	}
	for _, c := range cases {
		err := callDue(c.now, c.last, c.used, c.limited, refresh, limit, c.force)
		if got := err == nil; got != c.due {
			t.Errorf("%s: due %v, want %v (%v)", c.name, got, c.due, err)
		}
		if err != nil && !errors.Is(err, ErrFresh) {
			t.Errorf("%s: %v is not ErrFresh", c.name, err)
		}
	}
}

// A 429 through the real client and store: the failed call is logged, every
// later call with that key that UTC day is refused without a request (even
// forced), and a new key, a 429 from before UTC midnight or another failure
// blocks nothing.
func TestRateLimitStopsUntilUTCMidnight(t *testing.T) {
	var hits atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusTooManyRequests)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/forecasts") {
			_, _ = w.Write([]byte(`{"sites":[{"resource_id":"site"}]}`))
			return
		}
		hits.Add(1)
		http.Error(w, `{"response_status":{"error_code":"TooManyRequests"}}`, int(status.Load()))
	}))
	defer srv.Close()
	defer SetSolcastBaseURL(srv.URL)()

	newSvc := func(t *testing.T) (*Service, *Store) {
		st, err := NewStore(dbtest.New(t))
		if err != nil {
			t.Fatal(err)
		}
		return NewService(Config{APIKey: "k", ResourceID: "site", DailyLimit: 1000, Hours: 1, Location: time.UTC}, st), st
	}

	svc, st := newSvc(t)
	if err := svc.FetchSolcast(false); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("first call: %v, want ErrRateLimited", err)
	}
	if msg, _ := st.LastError("site"); !strings.Contains(msg, "HTTP 429") {
		t.Fatalf("logged error %q", msg)
	}
	for _, force := range []bool{false, true} {
		if err := svc.FetchSolcast(force); !errors.Is(err, ErrFresh) || !strings.Contains(err.Error(), "429") {
			t.Fatalf("after the 429 (force=%v): %v", force, err)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("%d forecast calls, want 1", n)
	}
	// A replaced key has its own quota: the old key's 429 does not hold it back.
	svc.Configure("k2", "site")
	if err := svc.FetchSolcast(true); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("new key: %v, want a real call", err)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("%d forecast calls after the key change, want 2", n)
	}

	// A 429 logged just before UTC midnight does not block the new day.
	svc, st = newSvc(t)
	hits.Store(0)
	status.Store(http.StatusBadGateway)
	before := time.Now().UTC().Truncate(24 * time.Hour).Add(-time.Minute)
	if err := st.LogFetch("site", KeyID("k"), before, 0, fmt.Errorf("%w: quota", ErrRateLimited)); err != nil {
		t.Fatal(err)
	}
	if err := svc.FetchSolcast(true); err == nil || errors.Is(err, ErrFresh) {
		t.Fatalf("new UTC day: %v, want a real call", err)
	}
	// Any other failure is retried as before.
	if err := svc.FetchSolcast(true); err == nil || errors.Is(err, ErrFresh) {
		t.Fatalf("after a 502: %v, want a real call", err)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("%d forecast calls, want 2", n)
	}
}

func TestRateLimitedSince(t *testing.T) {
	st, err := NewStore(dbtest.New(t))
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	k, other := KeyID("k"), KeyID("other")
	rl := fmt.Errorf("%w: solcast /x: HTTP 429: quota", ErrRateLimited)
	rows := []struct {
		site, key string
		at        time.Time
		err       error
	}{
		{"a", k, day.Add(-time.Hour), rl},                                           // before the window
		{"a", k, day.Add(2 * time.Hour), errors.New("solcast /x: HTTP 502")},        // other failure
		{"a", k, day.Add(3 * time.Hour), nil},                                       // success
		{"b", k, day.Add(4 * time.Hour), rl},                                        // other site, same key
		{"a", k, day.Add(5 * time.Hour), errors.New("timeout mentioning HTTP 429")}, // text alone is not a 429
		{"a", other, day.Add(6 * time.Hour), rl},                                    // other key
	}
	for _, r := range rows {
		if err := st.LogFetch(r.site, r.key, r.at, 0, r.err); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := st.RateLimitedSince(day, k); err != nil || !got.Equal(day.Add(4*time.Hour)) {
		t.Fatalf("key k: %v %v, want %v", got, err, day.Add(4*time.Hour))
	}
	if got, err := st.RateLimitedSince(day.Add(5*time.Hour), k); err != nil || !got.IsZero() {
		t.Fatalf("key k after the window: %v %v, want zero", got, err)
	}
	if got, err := st.RateLimitedSince(day, KeyID("unused")); err != nil || !got.IsZero() {
		t.Fatalf("unused key: %v %v, want zero", got, err)
	}
}
