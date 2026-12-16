package main

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/recorder"
)

// openMain is a fresh database and the recording in it.
func openMain(t *testing.T) (*sql.DB, *recorder.Store) {
	t.Helper()
	d := dbtest.New(t)
	return d, recorder.New(d)
}

// A database that cannot be reached is exit 1, whatever the mode.
func TestRunFailsWithoutADatabase(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://solar:x@127.0.0.1:1/solar?sslmode=disable&connect_timeout=2")
	var out bytes.Buffer
	for _, args := range [][]string{{"-verify"}, nil} {
		if code := run(args, &out); code != 1 {
			t.Fatalf("%v: exit %d, want 1", args, code)
		}
	}
}

// run opens the database DATABASE_URL names: -verify on an empty recording
// reports no metrics and succeeds.
func TestRunVerifyThroughTheEnvironment(t *testing.T) {
	_, dsn := dbtest.NewWithURL(t)
	t.Setenv("DATABASE_URL", dsn)
	var out bytes.Buffer
	if code := run([]string{"-verify", "-hours", "6"}, &out); code != 0 || !strings.Contains(out.String(), "no metrics recorded") {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
}

// Stopping (the context a SIGTERM cancels) ends with the final flush: the
// state row is written, and says the source is no longer connected.
func TestRecordFlushesOnStop(t *testing.T) {
	mainDB, st := openMain(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- record(ctx, mainDB, st) }()
	time.Sleep(100 * time.Millisecond) // let it start
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("record = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("record did not stop")
	}
	// A reader's own Store, as the web process has.
	state, ok, err := recorder.New(mainDB).State()
	if err != nil || !ok || state.Source != "growatt" || state.Connected {
		t.Fatalf("state after the stop = %+v ok %v err %v", state, ok, err)
	}
}

func TestVerifyCommand(t *testing.T) {
	_, st := openMain(t)
	var out bytes.Buffer
	if err := runVerify(st, 0, time.Now(), &out); err == nil || !strings.Contains(err.Error(), "-hours") {
		t.Fatalf("0 hours: %v", err)
	}
	if err := runVerify(st, 24, time.Now(), &out); err != nil || !strings.Contains(out.String(), "no metrics recorded") {
		t.Fatalf("empty recording: %v\n%s", err, out.String())
	}

	now := time.Now().Truncate(time.Minute)
	w := recorder.NewWriter(st, "fake", now.Add(-5*time.Hour))
	for m := 5 * 60; m > 0; m-- {
		w.Add(recorder.Reading{At: now.Add(-time.Duration(m) * time.Minute), Values: map[string]float64{recorder.MetricPV: float64(m)}})
	}
	if err := w.Flush(now, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runVerify(st, 6, now, &out); err != nil || !strings.Contains(out.String(), "pv_w") || !strings.Contains(out.String(), "continuous") {
		t.Fatalf("verify = %v\n%s", err, out.String())
	}
}

// -verify exits non-zero on a series that is really out of order.
func TestVerifyCommandFailsOnABrokenSeries(t *testing.T) {
	d, st := openMain(t)
	now := time.Now().Truncate(time.Hour).Add(30 * time.Minute)
	hour := now.Add(-3 * time.Hour).Truncate(time.Hour)
	w := recorder.NewWriter(st, "fake", hour)
	w.Add(recorder.Reading{At: hour, Values: map[string]float64{recorder.MetricPV: 1}})
	if err := w.Flush(now, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	// Replace the archived hour with a blob that decodes backwards.
	blob, err := recorder.EncodeSamples(hour.UnixMilli(), []recorder.Sample{{TS: hour.UnixMilli() + 2000, Value: 1}, {TS: hour.UnixMilli() + 1000, Value: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE archive SET data = $1, n = 2`, blob); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = runVerify(st, 6, now, &out)
	if err == nil || !strings.Contains(out.String(), "BROKEN") {
		t.Fatalf("verify = %v\n%s", err, out.String())
	}
}
