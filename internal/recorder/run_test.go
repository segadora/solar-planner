package recorder

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/solar"
)

func storedState(t *testing.T, st *Store) State {
	t.Helper()
	s, ok, err := st.State()
	if err != nil || !ok {
		t.Fatalf("state: ok %v err %v", ok, err)
	}
	return s
}

// A source that says nothing leaves the recorder waiting: not connected, and
// not an error.
func TestRecorderStateOfASilentSource(t *testing.T) {
	st := openStore(t)
	src := &fakeSource{script: func(ctx context.Context, _ func(Reading)) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	r := &Recorder{Source: src, Store: st}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s := storedState(t, st)
	if s.Phase != PhaseWaiting || s.Connected || s.LastError != "" || !s.LastReading.IsZero() {
		t.Fatalf("state = %+v, want waiting, not connected, no error, no reading", s)
	}
}

// Two failures and then a working session: the phases land in the store, the
// backoff is the injected one, and ErrCredentialsChanged is never an error.
func TestSourceLoopPhases(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	phase := func() (string, string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.state.Phase, w.state.LastError
	}
	var runs []time.Time
	var seen []string
	src := &fakeSource{}
	src.script = func(ctx context.Context, emit func(Reading)) error {
		runs = append(runs, time.Now())
		p, e := phase()
		seen = append(seen, p+":"+e)
		switch src.runs {
		case 1:
			return errors.New("dial: connection refused")
		case 2:
			return errors.New("dial: no route to host")
		case 3:
			return ErrCredentialsChanged
		}
		emit(Reading{At: time.Now(), Values: map[string]float64{MetricPV: 5}})
		<-ctx.Done()
		return ctx.Err()
	}
	r := &Recorder{Source: src, Store: st, MinBackoff: 2 * time.Millisecond, MaxBackoff: 8 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.sourceLoop(ctx, w, time.Now); close(done) }()
	eventually(t, "the working session", func() bool { p, _ := phase(); return p == PhaseRunning })
	flush(t, w, time.Now(), false)
	if s := storedState(t, st); s.Phase != PhaseRunning || !s.Connected || s.LastError != "" || s.LastReading.IsZero() {
		t.Fatalf("running state = %+v", s)
	}
	cancel()
	<-done

	// What the writer showed when each run began: nothing yet, then each
	// failure, then (after the credentials changed) waiting again, not an error.
	want := []string{"waiting:", "error:dial: connection refused", "error:dial: no route to host", "waiting:"}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("phase at the start of each run = %q, want %q", seen, want)
	}
	// The backoff doubled from the injected minimum: 2 ms, 4 ms, then reset by the
	// credentials change.
	if gap := runs[1].Sub(runs[0]); gap < 2*time.Millisecond || gap > 500*time.Millisecond {
		t.Errorf("first retry after %v", gap)
	}
	if gap := runs[2].Sub(runs[1]); gap < 4*time.Millisecond {
		t.Errorf("second retry after %v, want the backoff to have doubled", gap)
	}
	// Shutdown leaves the phase and clears connected.
	flush(t, w, time.Now(), true)
	if s := storedState(t, st); s.Connected {
		t.Errorf("state after shutdown = %+v", s)
	}
}

// reportingSource tells the recorder its phase itself, as GrowattSource does.
type reportingSource struct {
	runs   atomic.Int32
	report func(phase, errText string)
}

func (r *reportingSource) Name() string                                { return "fake" }
func (r *reportingSource) SetStatusFunc(f func(phase, errText string)) { r.report = f }
func (r *reportingSource) Run(ctx context.Context, _ func(Reading)) error {
	if r.runs.Add(1) == 1 {
		return errors.New("boom")
	}
	r.report(PhaseWaiting, "") // credentials cleared: nothing to connect to
	<-ctx.Done()
	return ctx.Err()
}

func TestSourceLoopUsesTheSourcesOwnPhase(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	src := &reportingSource{}
	r := &Recorder{Source: src, Store: st, MinBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.sourceLoop(ctx, w, time.Now); close(done) }()
	eventually(t, "waiting after the failure", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return src.runs.Load() >= 2 && w.state.Phase == PhaseWaiting && w.state.LastError == ""
	})
	cancel()
	<-done
}

// A flat battery level gives full coverage; a feed that goes silent does not.
func TestFlatSOCCoverageAndSilentFeed(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "fake", t0)
	for sec := 0; sec < 3600; sec++ {
		at := t0.Add(time.Duration(sec) * time.Second)
		if sec >= 1800+10*60 {
			continue // second half hour: the feed is silent after 10 minutes
		}
		// The level never changes: every reading repeats it.
		w.Add(Reading{At: at, Values: map[string]float64{MetricSOC: 80, MetricPV: 0}})
	}
	flush(t, w, t0.Add(2*time.Hour), true)

	pts, err := st.History(solar.TopicSOC, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || !pts[0].Start.Equal(t0) || pts[0].Value != 80 {
		t.Fatalf("SOC history = %v, want the flat first half hour only (the silent one is a gap)", pts)
	}
	if pv, err := st.History("total/pv_power", t0, t0.Add(30*time.Minute)); err != nil || len(pv) != 1 || pv[0].Value != 0 {
		t.Fatalf("night-time PV of 0 = %v, %v; want a point at 0", pv, err)
	}
}

// A maintenance pass that is running when the recorder stops must give up
// between hours instead of holding the shutdown flush behind it: the archive
// and the prune take the context, and a cancelled pass neither prunes nor
// writes a partial stats row.
func TestMaintainStopsWhenTheContextIsDone(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 3)
	now := t0.Add(3*time.Hour + 30*time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := st.ArchiveContext(ctx, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("ArchiveContext on a cancelled context = %v, want context.Canceled", err)
	}
	if _, err := st.PruneContext(ctx, now, DefaultRetention); !errors.Is(err, context.Canceled) {
		t.Fatalf("PruneContext on a cancelled context = %v, want context.Canceled", err)
	}

	// The recorder's own loop path: no archive, no prune, no stats.
	r := &Recorder{Store: st}
	r.maintain(ctx, now)
	if n := countRows(t, st, "archive"); n != 0 {
		t.Fatalf("a cancelled pass archived %d hours", n)
	}
	if _, ok, err := st.Stats(); err != nil || ok {
		t.Fatalf("a cancelled pass wrote stats: ok %v err %v", ok, err)
	}
	if n := countRows(t, st, "sample"); n == 0 {
		t.Fatal("a cancelled pass removed the samples")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
