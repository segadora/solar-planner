package app

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
)

// fastLeader shortens the lock's poll and check intervals for a test.
func fastLeader(t *testing.T, poll, check time.Duration) {
	t.Helper()
	oldPoll, oldCheck := leaderPoll, leaderCheck
	leaderPoll, leaderCheck = poll, check
	t.Cleanup(func() { leaderPoll, leaderCheck = oldPoll, oldCheck })
}

// leaderRun is one web server's RunLeader with loops that only record
// whether they run.
type leaderRun struct {
	running atomic.Bool
	starts  atomic.Int32
	cancel  context.CancelFunc
	done    chan struct{}
}

func startLeader(d *sql.DB) *leaderRun {
	r := &leaderRun{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	a := &App{DB: d}
	go func() {
		defer close(r.done)
		a.RunLeader(ctx, func(ctx context.Context) {
			r.starts.Add(1)
			r.running.Store(true)
			<-ctx.Done()
			r.running.Store(false)
		})
	}()
	return r
}

func (r *leaderRun) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunLeader didn't return after its context ended")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// During a rollout the old and the new web server run side by side: the
// control loops run only in the one holding the lock, and the new one starts
// them once the old one stopped them and let the lock go.
func TestLeaderHandsOverOnStop(t *testing.T) {
	d := dbtest.New(t)
	fastLeader(t, 20*time.Millisecond, 50*time.Millisecond)

	old := startLeader(d)
	eventually(t, "the first server leads", old.running.Load)
	next := startLeader(d)
	time.Sleep(300 * time.Millisecond)
	if next.running.Load() {
		t.Fatal("the loops run in two servers at once")
	}

	old.stop(t)
	if old.running.Load() {
		t.Fatal("RunLeader returned before its loops stopped")
	}
	eventually(t, "the second server takes over", next.running.Load)
	next.stop(t)
}

// A leader whose lock connection breaks keeps its loops running (the guard
// must not stop for a database hiccup) and takes the lock again; if another
// server got it first, its loops stop and it waits as the standby.
func TestLeaderLosesItsConnection(t *testing.T) {
	d := dbtest.New(t)
	killHolder := func() {
		t.Helper()
		var pid int
		if err := d.QueryRow(`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND objid = $1 AND granted`,
			leaderLock).Scan(&pid); err != nil {
			t.Fatalf("find the lock holder: %v", err)
		}
		if _, err := d.Exec(`SELECT pg_terminate_backend($1)`, pid); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("alone", func(t *testing.T) {
		fastLeader(t, 20*time.Millisecond, 50*time.Millisecond)
		r := startLeader(d)
		eventually(t, "the server leads", r.running.Load)
		killHolder()
		time.Sleep(300 * time.Millisecond)
		if !r.running.Load() || r.starts.Load() != 1 {
			t.Fatalf("the loops stopped or restarted: running %v, starts %d", r.running.Load(), r.starts.Load())
		}
		var held int
		if err := d.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = $1 AND granted`,
			leaderLock).Scan(&held); err != nil || held != 1 {
			t.Fatalf("lock not taken again: %d %v", held, err)
		}
		r.stop(t)
	})

	t.Run("taken over", func(t *testing.T) {
		// The standby polls far more often than the leader checks, so it
		// gets the lock first.
		fastLeader(t, 10*time.Millisecond, 300*time.Millisecond)
		lead := startLeader(d)
		eventually(t, "the first server leads", lead.running.Load)
		standby := startLeader(d)
		killHolder()
		eventually(t, "the standby takes over", standby.running.Load)
		eventually(t, "the old leader stops its loops", func() bool { return !lead.running.Load() })
		time.Sleep(time.Second)
		if lead.running.Load() || !standby.running.Load() {
			t.Fatalf("after the takeover: old leader running %v, new one %v", lead.running.Load(), standby.running.Load())
		}
		standby.stop(t)
		eventually(t, "the old leader leads again", lead.running.Load)
		lead.stop(t)
	})
}

func TestLeaderWithoutDatabase(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() {
		<-ran
		cancel()
	}()
	(&App{}).RunLeader(ctx, func(ctx context.Context) {
		close(ran)
		<-ctx.Done()
	})
}
