package recorder

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

const (
	flushEvery       = 5 * time.Second
	maintenanceEvery = 10 * time.Minute
	minBackoff       = time.Second
	maxBackoff       = time.Minute
)

// Recorder wires a Source to the Writer and keeps the store tidy.
type Recorder struct {
	Source   Source
	Store    *Store
	Settings *SettingsStore // retention; nil = defaults
	Now      func() time.Time
	// Reconnect backoff bounds; zero = 1 s .. 60 s. Tests shorten them.
	MinBackoff, MaxBackoff time.Duration
	// Tap, when set, sees every Reading (the live stream feed). StatusTap,
	// when set, sees every source phase change.
	Tap       func(Reading)
	StatusTap func(phase, errText string)
}

// StatusReporter is implemented by a source that knows more about its state
// than "running" and "failed": it is waiting for its setup, or its feed went
// silent. The recorder hands it a function that records the phase.
type StatusReporter interface {
	SetStatusFunc(func(phase, errText string))
}

// Run records until ctx is done, then flushes what is pending. It reconnects
// the source with a 1 s .. 60 s backoff, archives and prunes every 10 minutes
// (and once at the start).
func (r *Recorder) Run(ctx context.Context) error {
	now := r.Now
	if now == nil {
		now = time.Now
	}
	w := NewWriter(r.Store, r.Source.Name(), now())
	if r.StatusTap != nil {
		w.StatusTap = r.StatusTap
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); r.flushLoop(ctx, w, now) }()
	go func() { defer wg.Done(); r.maintenanceLoop(ctx, now) }()

	r.sourceLoop(ctx, w, now)
	wg.Wait() // both loops flush / stop on ctx

	// Final flush, with the minute in progress.
	if err := w.Flush(now(), true); err != nil {
		return err
	}
	return nil
}

func (r *Recorder) sourceLoop(ctx context.Context, w *Writer, now func() time.Time) {
	minB, maxB := r.MinBackoff, r.MaxBackoff
	if minB <= 0 {
		minB = minBackoff
	}
	if maxB <= 0 {
		maxB = maxBackoff
	}
	sr, reports := r.Source.(StatusReporter)
	if reports {
		sr.SetStatusFunc(w.SetStatus)
	}
	backoff := minB
	for ctx.Err() == nil {
		start := now()
		// A source that reports its own phase decides when it is running (and
		// stalled). For any other, running means readings are arriving.
		err := r.Source.Run(ctx, func(rd Reading) {
			if !reports && len(rd.Values) > 0 {
				w.SetStatus(PhaseRunning, "")
			}
			if r.Tap != nil {
				r.Tap(rd)
			}
			w.Add(rd)
		})
		if ctx.Err() != nil {
			w.setDisconnected()
			return
		}
		if now().Sub(start) > time.Minute {
			backoff = minB
		}
		switch {
		case errors.Is(err, ErrCredentialsChanged):
			// Not a failure: the connection is set up again from the new
			// credentials (or, when they were cleared, waits for them).
			log.Print("recorder: credentials changed, reconnecting")
			w.SetStatus(PhaseWaiting, "")
			backoff = minB
		case err == nil:
			log.Printf("recorder: source %s stopped (retry in %s)", r.Source.Name(), backoff)
			w.SetStatus(PhaseError, "source stopped")
		default:
			log.Printf("recorder: source %s: %v (retry in %s)", r.Source.Name(), err, backoff)
			w.SetStatus(PhaseError, err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxB)
	}
}

func (r *Recorder) flushLoop(ctx context.Context, w *Writer, now func() time.Time) {
	t := time.NewTicker(flushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := w.Flush(now(), false); err != nil {
				log.Printf("recorder: flush: %v", err)
			}
		}
	}
}

func (r *Recorder) maintenanceLoop(ctx context.Context, now func() time.Time) {
	r.maintain(ctx, now())
	t := time.NewTicker(maintenanceEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.maintain(ctx, now())
		}
	}
}

// Maintain archives complete hours, prunes under the saved retention and
// refreshes the recorder_stats row the status endpoint reads (also after a
// failed archive or prune: the spans and sizes are then still worth having).
func (r *Recorder) Maintain(now time.Time) {
	r.maintain(context.Background(), now)
}

// maintain is Maintain bound to the recorder's context: a pass checks it
// between metrics and hours, so the shutdown flush is never stuck behind one.
func (r *Recorder) maintain(ctx context.Context, now time.Time) {
	defer r.refreshStats(ctx, now)
	ar, err := r.Store.ArchiveContext(ctx, now)
	if err != nil {
		if ctx.Err() != nil {
			return // shutting down: the flush matters, the pass does not
		}
		log.Printf("recorder: archive: %v", err)
		return // never prune after a failed archive
	}
	if ar.Hours+ar.RawHours > 0 {
		log.Printf("recorder: archived %d metric-hours, %d raw hours", ar.Hours, ar.RawHours)
	}
	ret := DefaultRetention
	if r.Settings != nil {
		set, err := r.Settings.Load()
		if err != nil {
			log.Printf("recorder: retention settings: %v (using the default)", err)
		} else {
			ret = set.Retention
		}
	}
	pr, err := r.Store.PruneContext(ctx, now, ret)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Printf("recorder: prune: %v", err)
		return
	}
	if pr.total() > 0 {
		log.Printf("recorder: pruned %+v", pr)
	}
}

// refreshStats measures the tiers for GET /api/recorder. A failure is logged;
// the previous figures stay. It is skipped while shutting down: a cancelled
// pass leaves the previous row alone rather than measuring a partial tier.
func (r *Recorder) refreshStats(ctx context.Context, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	if err := r.Store.RefreshStats(now); err != nil {
		log.Printf("recorder: stats: %v", err)
	}
}
