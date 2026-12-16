package charger

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeSource struct {
	mu    sync.Mutex
	cs    []Charger
	err   error
	cmds  []string
	cmdFn func(id, action string) error
}

func (f *fakeSource) Chargers(context.Context) ([]Charger, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Charger(nil), f.cs...), f.err
}

func (f *fakeSource) Command(_ context.Context, id, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, id+" "+action)
	if f.cmdFn != nil {
		return f.cmdFn(id, action)
	}
	return nil
}

func (f *fakeSource) set(cs []Charger, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cs, f.err = cs, err
}

func serve(t *testing.T, h *Hub) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(func() { h.DropAll(); srv.Close() })
	return srv.URL
}

// bridge runs a bridge until the test ends, or until the returned stop.
func bridge(t *testing.T, url, name string, src Source) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Options{URL: url, Name: name, Source: src, Poll: 20 * time.Millisecond, Retry: 20 * time.Millisecond})
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func listed(h *Hub) []Charger {
	cs, err := h.Chargers(context.Background())
	if err != nil {
		return nil
	}
	return cs
}

func TestBridgeReportsChargersAndRunsCommands(t *testing.T) {
	paused := true
	src := &fakeSource{cs: []Charger{{ID: "c1", Name: "Garage", OperatingMode: ModeFinished, IsOnline: true, PowerW: 7, Paused: &paused}}}
	h := NewHub()
	var reported []Charger
	var mu sync.Mutex
	h.OnChargers = func(cs []Charger) { mu.Lock(); reported = cs; mu.Unlock() }
	if h.Configured() {
		t.Fatal("configured before any bridge")
	}
	bridge(t, serve(t, h), "zaptec", src)
	eventually(t, "the charger is listed", func() bool { return len(listed(h)) == 1 })
	got := listed(h)[0]
	if got.ID != "c1" || got.Name != "Garage" || got.OperatingMode != ModeFinished || !got.IsOnline || got.PowerW != 7 || got.Paused == nil || !*got.Paused {
		t.Fatalf("charger %+v", got)
	}
	if !h.Configured() {
		t.Fatal("not configured")
	}
	select {
	case <-h.Changed():
	case <-time.After(time.Second):
		t.Fatal("no change signalled")
	}
	mu.Lock()
	n := len(reported)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("OnChargers got %d", n)
	}

	if err := h.Command(context.Background(), "c1", Resume); err != nil {
		t.Fatal(err)
	}
	src.mu.Lock()
	cmds := strings.Join(src.cmds, ",")
	src.cmdFn = func(string, string) error { return ErrNoOp }
	src.mu.Unlock()
	if cmds != "c1 resume" {
		t.Fatalf("commands %q", cmds)
	}
	if err := h.Command(context.Background(), "c1", Pause); !errors.Is(err, ErrNoOp) {
		t.Fatalf("no-op came back as %v", err)
	}
	src.mu.Lock()
	src.cmdFn = func(string, string) error { return errors.New("access denied") }
	src.mu.Unlock()
	if err := h.Command(context.Background(), "c1", Pause); err == nil || errors.Is(err, ErrNoOp) || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("failure came back as %v", err)
	}
	if err := h.Command(context.Background(), "other", Pause); err == nil {
		t.Fatal("a command for an unknown charger succeeded")
	}

	// The charger's state follows the bridge's polls.
	src.set([]Charger{{ID: "c1", OperatingMode: ModeCharging}}, nil)
	eventually(t, "the new state arrives", func() bool { cs := listed(h); return len(cs) == 1 && cs[0].OperatingMode == ModeCharging })

	// A bridge that cannot read its chargers is an error, not an empty list.
	src.set(nil, errors.New("zaptec is down"))
	eventually(t, "the error arrives", func() bool {
		_, err := h.Chargers(context.Background())
		return err != nil && strings.Contains(err.Error(), "zaptec is down")
	})
}

func TestHubWithoutABridge(t *testing.T) {
	h := NewHub()
	if _, err := h.Chargers(context.Background()); !errors.Is(err, ErrStarting) {
		t.Fatalf("a hub that just started: %v, want ErrStarting", err)
	}
	h.started = time.Now().Add(-time.Hour)
	if _, err := h.Chargers(context.Background()); err == nil || errors.Is(err, ErrStarting) {
		t.Fatalf("no bridge: %v", err)
	}
	if err := h.Command(context.Background(), "c1", Pause); err == nil {
		t.Fatal("a command without a bridge succeeded")
	}
	h.Known = func() bool { return true }
	if !h.Configured() {
		t.Fatal("a remembered charger is not configured")
	}
}

func TestLostBridgeIsAnError(t *testing.T) {
	h := NewHub()
	stop := bridge(t, serve(t, h), "zaptec", &fakeSource{cs: []Charger{{ID: "c1"}}})
	eventually(t, "connected", func() bool { return len(listed(h)) == 1 })
	stop()
	eventually(t, "the loss is noticed", func() bool { _, err := h.Chargers(context.Background()); return err != nil })
}

func TestSilentBridgeIsAnError(t *testing.T) {
	h := NewHub()
	bridge(t, serve(t, h), "zaptec", &fakeSource{cs: []Charger{{ID: "c1"}}})
	eventually(t, "connected", func() bool { return len(listed(h)) == 1 })
	h.now = func() time.Time { return time.Now().Add(staleAfter + time.Second) }
	if _, err := h.Chargers(context.Background()); err == nil {
		t.Fatal("a status older than staleAfter still counts")
	}
}

func TestHubRefusesWhenNotAccepting(t *testing.T) {
	h := NewHub()
	var mu sync.Mutex
	accept := false
	h.Accept = func() bool { mu.Lock(); defer mu.Unlock(); return accept }
	bridge(t, serve(t, h), "zaptec", &fakeSource{cs: []Charger{{ID: "c1"}}})
	time.Sleep(100 * time.Millisecond)
	if len(listed(h)) != 0 {
		t.Fatal("accepted while not leading")
	}
	mu.Lock()
	accept = true
	mu.Unlock()
	eventually(t, "the retry gets in", func() bool { return len(listed(h)) == 1 })
}

// A bridge that reconnects, or a second one with its name, replaces the first.
func TestNewestBridgeOfANameWins(t *testing.T) {
	h := NewHub()
	url := serve(t, h)
	stop := bridge(t, url, "zaptec", &fakeSource{cs: []Charger{{ID: "old"}}})
	eventually(t, "the first", func() bool { cs := listed(h); return len(cs) == 1 && cs[0].ID == "old" })
	second := &fakeSource{cs: []Charger{{ID: "new"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A long retry for the first one would let it take the name back, so
	// it is stopped as soon as the second is in.
	go Run(ctx, Options{URL: url, Name: "zaptec", Source: second, Poll: 20 * time.Millisecond, Retry: time.Hour})
	eventually(t, "the second", func() bool { cs := listed(h); return len(cs) == 1 && cs[0].ID == "new" })
	stop()
}

// Two bridges with different names both count.
func TestTwoBridgesAreMerged(t *testing.T) {
	h := NewHub()
	url := serve(t, h)
	bridge(t, url, "a", &fakeSource{cs: []Charger{{ID: "1"}}})
	b := &fakeSource{cs: []Charger{{ID: "2"}}}
	bridge(t, url, "b", b)
	eventually(t, "both", func() bool { cs := listed(h); return len(cs) == 2 && cs[0].ID == "1" && cs[1].ID == "2" })
	if err := h.Command(context.Background(), "2", Pause); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.cmds) != 1 {
		t.Fatalf("bridge b got %v", b.cmds)
	}
}

// A bridge that never answers a command does not hang the caller.
func TestCommandGivesUp(t *testing.T) {
	h := NewHub()
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	src := &fakeSource{cs: []Charger{{ID: "c1"}}}
	src.cmdFn = func(string, string) error { <-block; return nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Run(ctx, Options{URL: serve(t, h), Name: "x", Source: &slowCommands{src, block}, Poll: 20 * time.Millisecond, Retry: 20 * time.Millisecond})
	eventually(t, "connected", func() bool { return len(listed(h)) == 1 })
	cmdCtx, done := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer done()
	if err := h.Command(cmdCtx, "c1", Pause); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

// slowCommands blocks in Command without holding the source's lock.
type slowCommands struct {
	Source
	block chan struct{}
}

func (s *slowCommands) Command(context.Context, string, string) error { <-s.block; return nil }

// A process that stops leading between a bridge's connection and its first
// status must not keep it: the new leader would never get one.
func TestHubDropsABridgeThatReportsAfterLeadingEnded(t *testing.T) {
	h := NewHub()
	var accept atomic.Bool
	accept.Store(true)
	h.Accept = accept.Load
	url := serve(t, h)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(url, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	accept.Store(false)
	h.DropAll()
	if err := ws.WriteJSON(message{Type: typeStatus, Bridge: "late", Chargers: []wireOne{{ID: "c1"}}}); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err = ws.ReadMessage()
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatalf("the connection stayed open: %v", err)
	}
	if h.Configured() {
		t.Fatal("its chargers were taken")
	}
}

// Commands racing a disconnecting bridge fail; they don't crash (run with
// -race).
func TestCommandWhileTheBridgeLeaves(t *testing.T) {
	h := NewHub()
	url := serve(t, h)
	for range 10 {
		stop := bridge(t, url, "zaptec", &fakeSource{cs: []Charger{{ID: "c1"}}})
		eventually(t, "connected", func() bool { return len(listed(h)) == 1 })
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 200 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = h.Command(ctx, "c1", Pause)
				cancel()
			}
		}()
		stop()
		<-done
	}
}

// A source that keeps failing (a wrong password) is asked less and less often,
// while the error keeps being reported.
func TestFailingSourceIsReadLessOften(t *testing.T) {
	h := NewHub()
	src := &countingSource{}
	bridge(t, serve(t, h), "zaptec", src)
	time.Sleep(600 * time.Millisecond)
	// Every 20 ms would be 30 reads; doubling it is about 5.
	if n := src.reads.Load(); n > 8 {
		t.Fatalf("%d reads in 600 ms", n)
	}
	first := h.Reading()
	eventually(t, "the error is sent again", func() bool { return h.Reading().After(first) })
	if _, err := h.Chargers(context.Background()); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Fatalf("got %v", err)
	}
}

type countingSource struct{ reads atomic.Int32 }

func (c *countingSource) Chargers(context.Context) ([]Charger, error) {
	c.reads.Add(1)
	return nil, errors.New("wrong password")
}
func (c *countingSource) Command(context.Context, string, string) error { return nil }
