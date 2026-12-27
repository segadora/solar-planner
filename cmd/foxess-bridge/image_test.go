package main

import (
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/ocpp/ocpptest"
)

// TestRunningBridge drives a bridge that runs elsewhere (the image) with the
// fake charger: TEST_FOXESS_BRIDGE_URL is its address up to the id, for example
// ws://bridge:8887/, TEST_FOXESS_ID and TEST_FOXESS_PASSWORD what it was given.
// The bridge's SOLAR_PLANNER_URL must point at port 8080 here.
func TestRunningBridge(t *testing.T) {
	url := os.Getenv("TEST_FOXESS_BRIDGE_URL")
	if url == "" {
		t.Skip("TEST_FOXESS_BRIDGE_URL is not set")
	}
	hub := charger.NewHub()
	l, err := net.Listen("tcp", ":8080")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(charger.Path, hub)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
	defer func() { hub.DropAll(); _ = srv.Close() }()

	cp := &ocpptest.ChargePoint{URL: url, ID: os.Getenv("TEST_FOXESS_ID"), Password: "not-the-password-1",
		TLS: &tls.Config{InsecureSkipVerify: true}} // the test proxy's own certificate
	if err := cp.Connect(); err == nil {
		t.Fatal("a wrong password was accepted")
	}
	cp.Password = os.Getenv("TEST_FOXESS_PASSWORD")
	step := func(what string, f func() error) {
		t.Helper()
		begin := time.Now()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%s: done in %s", what, time.Since(begin).Round(time.Millisecond))
	}
	var id string
	reported := func(mode int) func() error {
		return func() error {
			var cs []charger.Charger
			var err error
			for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if cs, err = hub.Chargers(t.Context()); err == nil && len(cs) == 1 && cs[0].OperatingMode == mode && cs[0].Speed != nil {
					id = cs[0].ID
					return nil
				}
			}
			t.Logf("last report: %+v", cs)
			return err
		}
	}
	step("connect", cp.Connect)
	defer cp.Drop()
	step("boot", cp.Boot)
	step("plug in", cp.Plug)
	step("reported as waiting", reported(charger.ModeRequesting))
	step("limit to 10 A", func() error { return hub.SetLimit(t.Context(), id, 10) })
	step("start", func() error { return hub.Command(t.Context(), id, charger.Resume) })
	step("reported as charging", reported(charger.ModeCharging))
	step("limit to 6 A while charging", func() error { return hub.SetLimit(t.Context(), id, 6) })
	if a := cp.Amps(); a != 6 {
		t.Fatalf("draws %v A", a)
	}
	cp.Drop()
	step("reconnect during the charge", cp.Connect)
	step("reported as charging again", reported(charger.ModeCharging))
	step("stop", func() error { return hub.Command(t.Context(), id, charger.Pause) })
	step("reported as finished", reported(charger.ModeFinished))
}
