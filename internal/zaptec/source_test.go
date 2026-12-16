package zaptec

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"solar-planner/internal/charger"
)

// Resume resumes a paused charger and approves one that waits for it; pause
// pauses. The charger's state and power come along with the list.
func TestSource(t *testing.T) {
	paused, status := "0", 200
	var cmds []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
		case r.URL.Path == "/api/constants":
			_, _ = w.Write([]byte(`{"ObservationIds":{"TotalChargePower":402,"FinalStopActive":403}}`))
		case strings.HasSuffix(r.URL.Path, "/state"):
			_, _ = w.Write([]byte(`[{"StateId":402,"Value":"6600"},{"StateId":403,"Value":"` + paused + `"}]`))
		case r.URL.Path == "/api/chargers":
			_, _ = w.Write([]byte(`{"pages":1,"data":[{"id":"c1","name":"Garage","operatingMode":2,"isOnline":true}]}`))
		default:
			cmds = append(cmds, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			w.WriteHeader(status)
		}
	}))
	defer srv.Close()
	c := New("u", "p")
	c.BaseURL = srv.URL
	s := NewSource(c, "inst")
	ctx := context.Background()

	// A command before the first list reads it itself.
	if err := s.Command(ctx, "c1", charger.Resume); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Chargers(ctx)
	if err != nil || len(cs) != 1 {
		t.Fatalf("%v %+v", err, cs)
	}
	got := cs[0]
	if got.ID != "c1" || got.Name != "Garage" || got.OperatingMode != charger.ModeRequesting || !got.IsOnline || got.PowerW != 6600 || got.Paused == nil || *got.Paused {
		t.Fatalf("charger %+v", got)
	}
	paused = "1"
	if _, err := s.Chargers(ctx); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{charger.Resume, charger.Pause} {
		if err := s.Command(ctx, "c1", action); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(cmds, ","); got != "authorizecharge,507,506" {
		t.Fatalf("commands %s", got)
	}
	status = 528
	if err := s.Command(ctx, "c1", charger.Pause); !errors.Is(err, charger.ErrNoOp) {
		t.Fatalf("HTTP 528 = %v, want ErrNoOp", err)
	}
}
