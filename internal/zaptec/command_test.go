package zaptec

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stateServer is a Zaptec cloud with one charger whose mode, paused flag
// and command outcome the test controls. It answers the constants with the
// two observations the app reads and counts the commands.
func stateServer(t *testing.T, state func(path string) (int, string)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
		case r.URL.Path == "/api/constants":
			_, _ = w.Write([]byte(`{"ObservationIds":{"TotalChargePower":402,"FinalStopActive":403,"TotalChargePowerSession":553}}`))
		case strings.HasSuffix(r.URL.Path, "/state"):
			code, body := state(r.URL.Path)
			if code != 200 {
				w.WriteHeader(code)
				return
			}
			_, _ = w.Write([]byte(body))
		case strings.Contains(r.URL.Path, "/sendCommand/"),
			strings.HasSuffix(r.URL.Path, "/authorizecharge"):
			code, body := state(r.URL.Path)
			if code != 200 {
				w.WriteHeader(code)
			}
			_, _ = w.Write([]byte(body))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
}

const chargingState = `[{"StateId":402,"Value":"6600"},{"StateId":403,"Value":"0"}]`

func TestStateReadsPowerAndPaused(t *testing.T) {
	srv := stateServer(t, func(string) (int, string) { return 200, chargingState })
	c := New("u", "p")
	c.BaseURL = srv.URL
	st, err := c.State(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.PowerOK || st.PowerW != 6600 {
		t.Errorf("power = %v ok=%v, want 6600", st.PowerW, st.PowerOK)
	}
	if !st.PausedOK || st.Paused {
		t.Errorf("paused = %v ok=%v, want false", st.Paused, st.PausedOK)
	}
}

func TestStateWithoutFinalStopObservation(t *testing.T) {
	srv := stateServer(t, func(string) (int, string) { return 200, `[{"StateId":402,"ValueAsString":"0"}]` })
	c := New("u", "p")
	c.BaseURL = srv.URL
	st, err := c.State(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if st.PausedOK {
		t.Error("paused known without the observation")
	}
	if !st.PowerOK || st.PowerW != 0 {
		t.Errorf("power = %v ok=%v, want a valid 0 (idle)", st.PowerW, st.PowerOK)
	}
}

func TestCommandPauseAndResume(t *testing.T) {
	var cmds []string
	srv := stateServer(t, func(path string) (int, string) {
		if i := strings.LastIndex(path, "/sendCommand/"); i >= 0 {
			cmds = append(cmds, path[i+len("/sendCommand/"):])
		}
		return 200, `{"Code":200,"Details":"ok"}`
	})
	c := New("u", "p")
	c.BaseURL = srv.URL
	if err := c.Command(context.Background(), "c1", ChargePause); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(context.Background(), "c1", ChargeResume); err != nil {
		t.Fatal(err)
	}
	if strings.Join(cmds, ",") != "506,507" {
		t.Errorf("commands = %v", cmds)
	}
}

func TestCommandAuthorizeCharge(t *testing.T) {
	var posts []string
	srv := stateServer(t, func(path string) (int, string) {
		if strings.HasSuffix(path, "/authorizecharge") {
			posts = append(posts, path)
		}
		return 200, ``
	})
	c := New("u", "p")
	c.BaseURL = srv.URL
	if err := c.Command(context.Background(), "c1", ChargeAuthorize); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 1 || !strings.HasSuffix(posts[0], "/api/chargers/c1/authorizecharge") {
		t.Errorf("posts = %v, want one authorizecharge", posts)
	}
}

func TestCommandNoOpIsTyped(t *testing.T) {
	srv := stateServer(t, func(path string) (int, string) {
		if strings.Contains(path, "/sendCommand/") {
			return 528, `{"Code":528,"Details":"Charging is not Paused nor Scheduled"}`
		}
		return 200, `{}`
	})
	c := New("u", "p")
	c.BaseURL = srv.URL
	err := c.Command(context.Background(), "c1", ChargeResume)
	if !errors.Is(err, ErrNoOp) {
		t.Fatalf("err = %v, want ErrNoOp", err)
	}
}

func TestCommandForbiddenAndHTTPError(t *testing.T) {
	srv := stateServer(t, func(path string) (int, string) {
		if strings.Contains(path, "/sendCommand/") {
			return 403, `{}`
		}
		return 200, `{}`
	})
	c := New("u", "p")
	c.BaseURL = srv.URL
	if err := c.Command(context.Background(), "c1", ChargePause); err == nil ||
		!strings.Contains(err.Error(), "owner or service") {
		t.Fatalf("err = %v", err)
	}
}
