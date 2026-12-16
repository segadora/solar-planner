package app

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/solar"
)

// captureLog redirects the standard logger into a buffer for the duration
// of fn.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	was := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(was)
	fn()
	return buf.String()
}

// A run that changed nothing is apply-plan's every-minute norm: it is
// recorded for the health card but stays out of the log unless LOG_DEBUG is
// on. Everything else logs as before.
func TestRecordQuietRun(t *testing.T) {
	a := jobStateApp(t)

	out := captureLog(t, func() {
		if !a.Record("apply-plan", "cron", time.Now(), "Load first (slot 1 off): no change", nil) {
			t.Fatal("an unchanged run is not a failure")
		}
	})
	if strings.Contains(out, "no change") {
		t.Errorf("the quiet run was logged: %q", out)
	}
	if out != "" {
		t.Errorf("the quiet run logged something else: %q", out)
	}

	// The run is still recorded: the health card must show it ran.
	hs, err := a.JobHealth()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		if h.Name == "apply-plan" && (!h.HasRun || h.Last.Status != "ok" || !strings.Contains(h.Last.Message, "no change")) {
			t.Fatalf("apply-plan health = %+v, want the recorded run", h)
		}
	}

	// A real change is logged as before.
	out = captureLog(t, func() {
		a.Record("apply-plan", "cron", time.Now(), "Battery first 01:00–02:30 in slot 1: slot 1 on", nil)
	})
	if !strings.Contains(out, "Battery first 01:00–02:30 in slot 1") {
		t.Errorf("a changing run was not logged: %q", out)
	}

	// With LOG_DEBUG the quiet run is logged too.
	t.Setenv("LOG_DEBUG", "1")
	out = captureLog(t, func() {
		a.Record("apply-plan", "cron", time.Now(), "Load first (slot 1 off): no change", nil)
	})
	if !strings.Contains(out, "no change") {
		t.Errorf("LOG_DEBUG did not log the quiet run: %q", out)
	}

	// And 0 keeps it quiet again (the env is read per call).
	t.Setenv("LOG_DEBUG", "0")
	out = captureLog(t, func() {
		a.Record("apply-plan", "cron", time.Now(), "Load first (slot 1 off): no change", nil)
	})
	if out != "" {
		t.Errorf("LOG_DEBUG=0 logged the quiet run: %q", out)
	}
}

// A failure and a skip are never demoted to debug, whatever LOG_DEBUG says.
func TestRecordQuietRunNeverHidesFailures(t *testing.T) {
	a := jobStateApp(t)
	t.Setenv("LOG_DEBUG", "0")

	out := captureLog(t, func() {
		a.Record("apply-plan", "cron", time.Now(), "", os.ErrPermission)
	})
	if !strings.Contains(out, "FAILED") {
		t.Errorf("the failure was not logged: %q", out)
	}
	out = captureLog(t, func() {
		a.Record("fetch-prices", "cron", time.Now(), "", solar.ErrNotConfigured)
	})
	if !strings.Contains(out, "skipped") {
		t.Errorf("the skip was not logged: %q", out)
	}
}
