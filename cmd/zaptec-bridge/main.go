// Command zaptec-bridge connects a Zaptec installation's chargers to
// solar-planner: it reports their state and carries out resume and pause
// (internal/charger). It keeps nothing on disk and opens no port.
//
// It needs SOLAR_PLANNER_URL, ZAPTEC_USERNAME, ZAPTEC_PASSWORD and
// ZAPTEC_INSTALLATION_ID. The account needs owner or service access to the
// installation.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/zaptec"
)

const (
	poll          = 30 * time.Second
	pollConnected = 15 * time.Second
)

// followUp is when the chargers are read again after a command: Zaptec takes
// a few seconds to settle, and the pages should show the result sooner than
// the next poll.
var followUp = []time.Duration{2 * time.Second, 3 * time.Second, 5 * time.Second, 5 * time.Second, 10 * time.Second}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type config struct{ url, user, password, installation string }

func loadConfig(env func(string) string) (config, error) {
	c := config{
		url:          strings.TrimSpace(env("SOLAR_PLANNER_URL")),
		user:         strings.TrimSpace(env("ZAPTEC_USERNAME")),
		password:     env("ZAPTEC_PASSWORD"),
		installation: strings.ToLower(strings.TrimSpace(env("ZAPTEC_INSTALLATION_ID"))),
	}
	var missing []string
	for _, v := range []struct{ name, value string }{
		{"SOLAR_PLANNER_URL", c.url}, {"ZAPTEC_USERNAME", c.user},
		{"ZAPTEC_PASSWORD", c.password}, {"ZAPTEC_INSTALLATION_ID", c.installation},
	} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("set %s", strings.Join(missing, ", "))
	}
	if !uuidRe.MatchString(c.installation) {
		return c, fmt.Errorf("ZAPTEC_INSTALLATION_ID must be a UUID (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx)")
	}
	return c, nil
}

func main() {
	c, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log.Printf("connecting Zaptec installation %s to %s", c.installation, c.url)
	charger.Run(ctx, charger.Options{
		URL: c.url, Name: "zaptec",
		Source: zaptec.NewSource(zaptec.New(c.user, c.password), c.installation),
		Poll:   poll, PollConnected: pollConnected, FollowUp: followUp,
	})
}
