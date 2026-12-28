// Command skoda-bridge reads one Skoda's state of charge and charge limit from
// the official MyŠkoda Public API and pushes them to solar-planner. It keeps
// nothing on disk and only reads: the charger starts and stops the charge.
//
// It needs SKODA_API_KEY (made in the MyŠkoda app, https://go.skoda.eu/api-keys),
// SKODA_VIN, SOLAR_PLANNER_URL and CAR_ID (the car's number under Settings →
// Car). Optional: POLL_INTERVAL (10m).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"solar-planner/internal/carstate"
	"solar-planner/internal/skoda"
)

const (
	minInterval = 3 * time.Minute  // Skoda allows 20 requests an hour
	maxInterval = 25 * time.Minute // solar-planner forgets a car after 30
	warnBefore  = 14 * 24 * time.Hour
	warnEvery   = 24 * time.Hour
)

type config struct {
	key, vin, url string
	interval      time.Duration
}

var vinRe = regexp.MustCompile(`^[A-Z0-9]{17}$`)

func loadConfig(env func(string) string) (config, error) {
	c := config{key: strings.TrimSpace(env("SKODA_API_KEY")), interval: 10 * time.Minute}
	c.vin = strings.ToUpper(strings.Join(strings.Fields(env("SKODA_VIN")), ""))
	base := strings.TrimRight(strings.TrimSpace(env("SOLAR_PLANNER_URL")), "/")
	id, err := strconv.Atoi(strings.TrimSpace(env("CAR_ID")))
	switch {
	case c.key == "":
		return c, errors.New("set SKODA_API_KEY, a key from https://go.skoda.eu/api-keys")
	case !vinRe.MatchString(c.vin):
		return c, errors.New("SKODA_VIN must be the car's 17 letters and digits")
	case base == "":
		return c, errors.New("set SOLAR_PLANNER_URL")
	case err != nil || id < 1:
		return c, errors.New("CAR_ID must be the car's number under Settings → Car")
	}
	if v := strings.TrimSpace(env("POLL_INTERVAL")); v != "" {
		if c.interval, err = time.ParseDuration(v); err != nil || c.interval < minInterval || c.interval > maxInterval {
			return c, errors.New("POLL_INTERVAL must be 3m to 25m: Skoda allows 20 requests an hour, and solar-planner forgets a car after 30 minutes")
		}
	}
	c.url = fmt.Sprintf("%s/api/cars/%d/state", base, id)
	return c, nil
}

type source interface {
	Status(ctx context.Context, vin string) (skoda.Status, error)
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// run polls until ctx ends. Requests that fail count at Skoda too, so they wait
// for the next poll like the others.
func run(ctx context.Context, src source, vin string, interval time.Duration, push func(context.Context, carstate.Reading) error, logf func(string)) {
	last := ""
	report := func(s string) { // once, not at every poll
		if s != last && ctx.Err() == nil {
			logf(s)
			last = s
		}
	}
	var warned time.Time
	for {
		next := time.Now().Add(interval)
		st, err := src.Status(ctx, vin)
		var limited *skoda.RateError
		if errors.As(err, &limited) && limited.RetryAfter > interval {
			next = time.Now().Add(limited.RetryAfter)
		}
		if err != nil {
			report(err.Error())
		} else {
			if left := time.Until(st.KeyExpires); !st.KeyExpires.IsZero() && left <= warnBefore && time.Since(warned) >= warnEvery {
				logf(fmt.Sprintf("WARNING: the Skoda API key expires on %s: make a new one in the MyŠkoda app and replace SKODA_API_KEY",
					st.KeyExpires.Local().Format("2 Jan 2006 15:04")))
				warned = time.Now()
			}
			deliver(ctx, st, next, push, report)
		}
		if !sleep(ctx, time.Until(next)) {
			return
		}
	}
}

// deliver pushes a reading, again and again until the next poll is due. One
// without a level still shows that the bridge is alive.
func deliver(ctx context.Context, st skoda.Status, until time.Time, push func(context.Context, carstate.Reading) error, report func(string)) {
	r, done := carstate.Reading{SOC: st.SOC, MaxSOC: st.MaxSOC}, "the car's state reached solar-planner"
	if st.SOC == nil {
		done += ", but Skoda has no battery level for it"
	} else if !st.SOCAt.IsZero() {
		r.SOCAt = &st.SOCAt
	}
	for retry := 30 * time.Second; ; retry *= 2 {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := push(pctx, r)
		cancel()
		if err == nil {
			report(done)
			return
		}
		report(err.Error())
		if time.Now().Add(retry).After(until) || !sleep(ctx, retry) {
			return
		}
	}
}

func main() {
	c, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log.Printf("reading the car every %s, reporting to %s", c.interval, c.url)
	run(ctx, skoda.New(c.key), c.vin, c.interval,
		func(ctx context.Context, r carstate.Reading) error { return carstate.Push(ctx, c.url, r) },
		func(s string) { log.Print(s) })
}
