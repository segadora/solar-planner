package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"solar-planner/internal/carstate"
	"solar-planner/internal/skoda"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfig(t *testing.T) {
	good := map[string]string{"SKODA_API_KEY": " key\n", "SKODA_VIN": "tmbjb9ny5rf 999999", "SOLAR_PLANNER_URL": "http://web:8080/", "CAR_ID": "2"}
	c, err := loadConfig(env(good))
	if err != nil || c.key != "key" || c.vin != "TMBJB9NY5RF999999" || c.url != "http://web:8080/api/cars/2/state" || c.interval != 10*time.Minute {
		t.Fatalf("%+v, %v", c, err)
	}
	for k, bad := range map[string][]string{
		"SKODA_API_KEY": {""}, "SKODA_VIN": {"", "TMB", "TMBJB9NY5RF99999/"}, "SOLAR_PLANNER_URL": {""}, "CAR_ID": {"", "x", "0"},
		"POLL_INTERVAL": {"soon", "2m59s", "26m"}, // over the quota, and longer than a car is remembered
	} {
		for _, v := range bad {
			m := map[string]string{}
			for k, v := range good {
				m[k] = v
			}
			m[k] = v
			if _, err := loadConfig(env(m)); err == nil || !strings.Contains(err.Error(), k) {
				t.Errorf("%s=%q: %v", k, v, err)
			}
		}
	}
}

// fake answers in turn, the last one again and again.
type fake struct {
	answers []any // skoda.Status or error
	asked   []time.Duration
	pushed  []carstate.Reading
	pushErr int // that many pushes fail
	start   time.Time
}

func (f *fake) Status(context.Context, string) (skoda.Status, error) {
	f.asked = append(f.asked, time.Since(f.start))
	a := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	if err, ok := a.(error); ok {
		return skoda.Status{}, err
	}
	return a.(skoda.Status), nil
}

func (f *fake) push(_ context.Context, r carstate.Reading) error {
	if f.pushErr > 0 {
		f.pushErr--
		return errors.New("web server away")
	}
	f.pushed = append(f.pushed, r)
	return nil
}

func (f *fake) run(t *testing.T, d time.Duration) (logged string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f.start = time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		var b strings.Builder
		run(ctx, f, "VIN", 10*time.Minute, f.push, func(s string) { b.WriteString(s + "\n") })
		logged = b.String()
	})
	return logged
}

func level(soc float64) skoda.Status {
	return skoda.Status{SOC: &soc, MaxSOC: 80, SOCAt: time.Date(1999, 12, 31, 0, 0, 0, 0, time.UTC)}
}

func TestRunPushesEveryPoll(t *testing.T) {
	f := &fake{answers: []any{level(50), level(51), skoda.Status{}}}
	f.run(t, 25*time.Minute)
	if len(f.pushed) != 3 || *f.pushed[0].SOC != 50 || f.pushed[0].MaxSOC != 80 || f.pushed[0].SOCAt == nil || *f.pushed[1].SOC != 51 {
		t.Fatalf("%+v", f.pushed)
	}
	if f.pushed[2].SOC != nil || f.pushed[2].SOCAt != nil {
		t.Errorf("no level was pushed as one: %+v", f.pushed[2])
	}
}

// A web server that is away for a moment gets the reading soon, without
// another of the 20 requests an hour.
func TestRunRepeatsThePushOnly(t *testing.T) {
	f := &fake{answers: []any{level(50)}, pushErr: 3}
	f.run(t, 9*time.Minute)
	if len(f.asked) != 1 || len(f.pushed) != 1 {
		t.Errorf("asked %d times, pushed %d", len(f.asked), len(f.pushed))
	}
}

func TestRunWaitsAsLongAsSkodaSays(t *testing.T) {
	f := &fake{answers: []any{&skoda.RateError{RetryAfter: 40 * time.Minute}, &skoda.RateError{}, level(50)}}
	f.run(t, 55*time.Minute)
	if len(f.asked) != 3 || f.asked[1] != 40*time.Minute || f.asked[2] != 50*time.Minute || len(f.pushed) != 1 {
		t.Errorf("asked at %v, pushed %d", f.asked, len(f.pushed))
	}
}

func TestRunLogsTroubleOnce(t *testing.T) {
	f := &fake{answers: []any{skoda.ErrKeyRefused, skoda.ErrKeyRefused, skoda.ErrKeyRefused, level(50)}}
	log := f.run(t, 35*time.Minute)
	if strings.Count(log, skoda.ErrKeyRefused.Error()) != 1 || strings.Count(log, "reached solar-planner") != 1 || len(f.pushed) != 1 {
		t.Errorf("pushed %d, log:\n%s", len(f.pushed), log)
	}
}

func TestRunWarnsDailyBeforeTheKeyExpires(t *testing.T) {
	st := level(50)
	synctest.Test(t, func(*testing.T) { st.KeyExpires = time.Now().Add(16 * 24 * time.Hour) })
	f := &fake{answers: []any{st}}
	if log := f.run(t, 47*time.Hour); strings.Contains(log, "expires") {
		t.Errorf("warned over 14 days before:\n%s", log)
	}
	f = &fake{answers: []any{st}}
	if n := strings.Count(f.run(t, 97*time.Hour), "expires"); n != 3 {
		t.Errorf("%d warnings in the first two days and an hour, want 3", n)
	}
}

func TestPushesToTheCarsAPI(t *testing.T) {
	var body, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body, path = string(b), r.Method+" "+r.URL.Path
	}))
	defer srv.Close()
	soc := 63.0
	if err := carstate.Push(t.Context(), srv.URL+"/api/cars/2/state", carstate.Reading{SOC: &soc, MaxSOC: 80}); err != nil {
		t.Fatal(err)
	}
	if path != "PUT /api/cars/2/state" || body != `{"soc":63,"max_soc":80}` {
		t.Errorf("%s %s", path, body)
	}
}
