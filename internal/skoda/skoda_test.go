package skoda

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const vin = "TMBJB9NY5RF999999"

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New("secret-key")
	c.Base = srv.URL
	return c
}

func answer(code int, header map[string]string, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

func TestStatus(t *testing.T) {
	var got *http.Request
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		answer(200, map[string]string{"X-API-Key-Expires-At": "2027-03-01T10:00:00Z"}, `{"vehicle":{"vin":"`+vin+`","charging":{
			"isVehicleInSavedLocation":true,"carCapturedTimestamp":"2026-12-28T01:02:03.456Z",
			"status":{"state":"CONNECT_CABLE","battery":{"stateOfChargeInPercent":63,"remainingCruisingRangeInMeters":250000}},
			"settings":{"targetStateOfChargeInPercent":80}}},"errors":[]}`)(w, r)
	})
	st, err := c.Status(t.Context(), vin)
	if err != nil {
		t.Fatal(err)
	}
	if st.SOC == nil || *st.SOC != 63 || st.MaxSOC != 80 ||
		!st.SOCAt.Equal(time.Date(2026, 12, 28, 1, 2, 3, 456e6, time.UTC)) ||
		!st.KeyExpires.Equal(time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v", st)
	}
	if got.URL.Path != "/api/v1/vehicles/"+vin || got.URL.RawQuery != "include=charging" || got.Header.Get("X-API-Key") != "secret-key" {
		t.Errorf("asked %s with key %q", got.URL, got.Header.Get("X-API-Key"))
	}
}

// Skoda leaves out what the car didn't report: unknown, not 0 %.
func TestStatusWithoutALevel(t *testing.T) {
	for _, body := range []string{
		`{"vehicle":{"charging":{"isVehicleInSavedLocation":false}}}`,
		`{"vehicle":{"charging":{"status":{"battery":{}},"settings":{}}}}`,
		`{"vehicle":{"charging":{"status":{"battery":{"stateOfChargeInPercent":127}},"settings":{"targetStateOfChargeInPercent":-1}}}}`,
	} {
		st, err := serve(t, answer(200, nil, body)).Status(t.Context(), vin)
		if err != nil || st.SOC != nil || st.MaxSOC != 0 {
			t.Errorf("%s: %+v, %v", body, st, err)
		}
	}
}

func TestStatusWithoutChargingData(t *testing.T) {
	c := serve(t, answer(200, nil, `{"vehicle":{"vin":"x"},"errors":[{"type":"CHARGING_DISABLED","description":"off"}]}`))
	if _, err := c.Status(t.Context(), vin); err == nil || !strings.Contains(err.Error(), "CHARGING_DISABLED") {
		t.Errorf("%v", err)
	}
}

func TestErrors(t *testing.T) {
	const problems = "https://public.api.connect.skoda-auto.cz/problems/"
	c := serve(t, answer(401, nil, `{"type":"`+problems+`api-key-expired","status":401}`))
	if _, err := c.Status(t.Context(), vin); !errors.Is(err, ErrKeyExpired) {
		t.Errorf("expired: %v", err)
	}
	for _, code := range []int{401, 403} {
		c = serve(t, answer(code, nil, `{"type":"about:blank"}`))
		if _, err := c.Status(t.Context(), vin); !errors.Is(err, ErrKeyRefused) {
			t.Errorf("%d: %v", code, err)
		}
	}
	c = serve(t, answer(503, nil, "<html>down</html>"))
	if _, err := c.Status(t.Context(), vin); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("503: %v", err)
	}
	c = serve(t, answer(200, nil, "<html>"))
	if _, err := c.Status(t.Context(), vin); err == nil {
		t.Error("a web page was taken for an answer")
	}
}

func TestRateLimit(t *testing.T) {
	for header, want := range map[string]time.Duration{"1200": 20 * time.Minute, "": 0, "soon": 0, "-5": 0} {
		c := serve(t, answer(429, map[string]string{"Retry-After": header}, `{}`))
		_, err := c.Status(t.Context(), vin)
		var limited *RateError
		if !errors.As(err, &limited) || limited.RetryAfter != want {
			t.Errorf("Retry-After %q: %v", header, err)
		}
	}
}

// The key must not follow a redirect to another host, nor it or the VIN reach the log.
func TestNothingLeaks(t *testing.T) {
	asked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer other.Close()
	c := serve(t, answer(302, map[string]string{"Location": other.URL}, ""))
	if _, err := c.Status(t.Context(), vin); err == nil || asked {
		t.Errorf("redirect: %v, followed %v", err, asked)
	}
	c.Base = "http://127.0.0.1:1"
	_, err := c.Status(t.Context(), vin)
	if err == nil || strings.Contains(err.Error(), vin) || strings.Contains(err.Error(), "secret") {
		t.Errorf("%v", err)
	}
}
