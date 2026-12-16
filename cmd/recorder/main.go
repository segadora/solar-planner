// Command recorder records the inverter's values locally (the recorder's
// tables of the shared PostgreSQL database) at up to 1 Hz, archives and prunes them under the retention saved in Settings → Data
// recording, and exits cleanly on SIGTERM after a final flush.
//
// With -verify it does not record: it reads the last -hours hours through the
// store's Samples and checks every metric's series (the check to run after a
// deploy); it exits non-zero when one has a backwards step or a duplicate
// timestamp.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/db"
	"solar-planner/internal/recorder"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout)) }

func run(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("recorder", flag.ContinueOnError)
	verify := fs.Bool("verify", false, "check the recorded series of the last -hours hours and exit")
	hours := fs.Int("hours", 24, "with -verify: how many hours back")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	log.SetFlags(log.LstdFlags)

	// One database holds the settings and the recording; opening it also
	// brings its schema up to date (the web server does the same, under the
	// same lock).
	mainDB, err := db.Open(db.DSN())
	if err != nil {
		log.Printf("open the database: %v", err)
		return 1
	}
	defer func() { _ = mainDB.Close() }()
	st := recorder.New(mainDB)

	if *verify {
		if err := runVerify(st, *hours, time.Now(), out); err != nil {
			log.Print(err)
			return 1
		}
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := record(ctx, mainDB, st); err != nil {
		log.Print(err)
		return 1
	}
	log.Print("recorder: stopped")
	return 0
}

// record records into st until ctx is done, then makes the final flush (the
// minute in progress and the state row) before returning. The settings in use
// are logged first.
func record(ctx context.Context, mainDB *sql.DB, st *recorder.Store) error {
	settings, err := recorder.NewSettingsStore(mainDB)
	if err != nil {
		return err
	}
	set, err := settings.Load()
	if err != nil {
		log.Printf("recorder: saved settings: %v (using the defaults for retention)", err)
	}
	log.Printf("recorder: retention %+v", set.Retention)

	// The live stream serves the recordings as they happen, so the web
	// server's pages get live values without talking to the inverter themselves.
	stream := recorder.NewStream()
	streamSrv := &http.Server{Addr: app.Env("RECORDER_LISTEN", ":8081")}
	streamSrv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live" {
			http.NotFound(w, r)
			return
		}
		stream.ServeHTTP(w, r)
	})
	go func() {
		if err := streamSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("recorder: stream server: %v", err)
		}
	}()
	defer func() {
		_ = streamSrv.Shutdown(context.Background())
	}()

	// The Growatt source re-reads its connection every 30 s and ends its
	// session with ErrCredentialsChanged on a change, so a settings save takes
	// effect without a restart.
	cfg, err := recorder.GrowattConfigFromDB(mainDB)
	if err != nil {
		return err
	}
	src := recorder.NewGrowattSource(cfg)
	r := &recorder.Recorder{Source: src, Store: st, Settings: settings,
		Tap: stream.Readings, StatusTap: stream.Status}
	if err := r.Run(ctx); err != nil {
		return fmt.Errorf("recorder: final flush: %w", err)
	}
	return nil
}

// runVerify prints the series check of the last hours and fails when a series
// is out of order.
func runVerify(st *recorder.Store, hours int, now time.Time, out io.Writer) error {
	if hours < 1 {
		return errors.New("-hours must be at least 1")
	}
	checks, err := st.Verify(now, hours)
	if err != nil {
		return err
	}
	return recorder.VerifyReport(out, checks, now, hours)
}
