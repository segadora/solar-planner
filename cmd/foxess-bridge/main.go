// Command foxess-bridge connects a Fox ESS wall charger (L11P and its
// relatives) to solar-planner. The charger connects to it with OCPP 1.6J
// (internal/ocpp); it reports the charger's state and carries out resume,
// pause and the speed limit (internal/charger). It keeps nothing on disk.
//
// It needs SOLAR_PLANNER_URL, FOXESS_CHARGER_IDS and FOXESS_OCPP_PASSWORD; the
// README has the rest. It speaks plain ws:// and belongs behind a proxy that
// ends TLS when the charger reaches it over the internet.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/ocpp"
)

type config struct {
	url, listen string
	ocpp        ocpp.Options
}

func list(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func loadConfig(env func(string) string) (config, error) {
	get := func(k, def string) string { return cmp.Or(strings.TrimSpace(env(k)), def) }
	c := config{url: get("SOLAR_PLANNER_URL", ""), listen: get("FOXESS_LISTEN_ADDR", ":8887")}
	if c.url == "" {
		return c, errors.New("set SOLAR_PLANNER_URL")
	}
	insecure, err := strconv.ParseBool(get("FOXESS_ALLOW_UNAUTHENTICATED", "false"))
	if err != nil {
		return c, errors.New("FOXESS_ALLOW_UNAUTHENTICATED must be true or false")
	}
	control, err := strconv.ParseBool(get("CONTROL_ENABLED", "true"))
	c.ocpp = ocpp.Options{
		IDs: list(env("FOXESS_CHARGER_IDS")), Password: env("FOXESS_OCPP_PASSWORD"), Insecure: insecure,
		PathPrefix: get("FOXESS_PATH_PREFIX", ""),
		Name:       "Fox ESS", Key: "foxess",
		IDTag: get("FOXESS_ID_TAG", "solar-planner"), Cards: list(env("FOXESS_RFID_CARDS")),
		// Like the web server: a value that can't be read turns control off.
		ReadOnly: err != nil || !control,
	}
	if !insecure && (len(c.ocpp.IDs) == 0 || c.ocpp.Password == "") {
		return c, errors.New("set FOXESS_CHARGER_IDS and FOXESS_OCPP_PASSWORD, or FOXESS_ALLOW_UNAUTHENTICATED=true on a network where every device is trusted")
	}
	for _, v := range []struct {
		name, def string
		to        *int
	}{{"FOXESS_MIN_A", "6", &c.ocpp.MinA}, {"FOXESS_MAX_A", "16", &c.ocpp.MaxA}} {
		if *v.to, err = strconv.Atoi(get(v.name, v.def)); err != nil {
			return c, fmt.Errorf("%s must be a whole number of amps", v.name)
		}
	}
	if _, err := ocpp.New(c.ocpp); err != nil {
		return c, fmt.Errorf("check the FOXESS_ settings: %w", err)
	}
	return c, nil
}

func main() {
	c, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	server, err := ocpp.New(c.ocpp)
	if err != nil {
		log.Fatal(err)
	}
	if len(c.ocpp.IDs) == 0 || c.ocpp.Password == "" {
		log.Print("WARNING: FOXESS_ALLOW_UNAUTHENTICATED is set and the charge point ids or the password are not: whoever reaches this port can pose as a charger")
	}
	if c.ocpp.ReadOnly {
		log.Print("CONTROL_ENABLED=false: the charger is only read")
	}
	l, err := net.Listen("tcp", c.listen)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log.Printf("waiting for the charger on %s (OCPP 1.6J), reporting to %s", l.Addr(), c.url)
	done := make(chan struct{})
	go func() {
		defer close(done)
		charger.Run(ctx, charger.Options{
			URL: c.url, Name: "foxess", Source: server, Changed: server.Changed(),
			Poll: 30 * time.Second, PollConnected: 10 * time.Second,
		})
	}()
	err = server.Serve(ctx, l)
	stop()
	<-done
	if err != nil {
		log.Fatal(err)
	}
}
