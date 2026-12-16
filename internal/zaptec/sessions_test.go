package zaptec

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestArchivedSessionsPages(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
		case "/api/sessions/archived":
			queries = append(queries, r.URL.RawQuery)
			q := r.URL.Query()
			if q.Get("InstallationId") != "inst" || q.Get("PageSize") != "200" ||
				q.Get("From") != "2026-12-01T00:00:00Z" || q.Get("To") != "2026-12-08T00:00:00Z" {
				t.Errorf("query %q", r.URL.RawQuery)
			}
			if q.Get("Cursor") == "" {
				_, _ = w.Write([]byte(`{"hasMore":true,"cursor":"c2","sessions":[{"id":"s1","chargerId":"ch",
					"startDateTime":"2026-12-01T22:00:00Z","endDateTime":"2026-12-02T02:00:00Z","energy":8,
					"energyDetails":[{"timestamp":"2026-12-01T23:00:00Z","energy":2}]}]}`))
				return
			}
			if q.Get("Cursor") != "c2" {
				t.Errorf("cursor %q, want c2", q.Get("Cursor"))
			}
			_, _ = w.Write([]byte(`{"hasMore":false,"sessions":[{"id":"s2","chargerId":"ch",
				"startDateTime":"2026-12-03T10:00:00Z","endDateTime":"2026-12-03T11:00:00Z","energy":3,
				"replacedBySessionId":"s9"}]}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New("u", "p")
	c.BaseURL = srv.URL
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ss, err := c.ArchivedSessions(context.Background(), "inst", from, from.AddDate(0, 0, 7))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 2 || len(queries) != 2 {
		t.Fatalf("got %d sessions in %d requests, want 2 in 2", len(ss), len(queries))
	}
	s := ss[0]
	if s.ID != "s1" || s.ChargerID != "ch" || s.KWh != 8 || len(s.Details) != 1 || s.Details[0].KWh != 2 ||
		!s.Start.Equal(from.Add(22*time.Hour)) || !s.End.Equal(from.Add(26*time.Hour)) || s.Void {
		t.Errorf("first session %+v", s)
	}
	if !ss[1].Void {
		t.Error("replaced session not void")
	}
}

func TestEnergyIn(t *testing.T) {
	d := func(h int) time.Time {
		return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(h) * time.Hour)
	}
	s := Session{Start: d(22), End: d(26), KWh: 8, Details: []EnergyPoint{
		{d(22), 0}, {d(23), 2}, {d(24), 4}, {d(25), 6}, {d(26), 8}}}
	check := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	check("next day", EnergyIn(s, d(24), d(48)), 4)
	check("evening", EnergyIn(s, d(20), d(24)), 4)
	plain := s
	plain.Details = nil
	check("no details, next day", EnergyIn(plain, d(24), d(48)), 4)
	check("inside", EnergyIn(s, d(0), d(48)), 8)
	v := s
	v.Void = true
	check("void", EnergyIn(v, d(0), d(48)), 0)
	check("outside", EnergyIn(s, d(30), d(40)), 0)
}

func TestStateReadsSessionEnergy(t *testing.T) {
	srv := stateServer(t, func(string) (int, string) {
		return 200, `[{"StateId":402,"Value":"6600"},{"StateId":553,"Value":"12.5"}]`
	})
	c := New("u", "p")
	c.BaseURL = srv.URL
	st, err := c.State(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.SessionOK || st.SessionKWh != 12.5 {
		t.Errorf("session = %v ok=%v, want 12.5", st.SessionKWh, st.SessionOK)
	}
	if !st.PowerOK || st.PowerW != 6600 {
		t.Errorf("power = %v ok=%v, want 6600", st.PowerW, st.PowerOK)
	}
}
