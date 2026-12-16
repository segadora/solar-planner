package guard

import (
	"testing"
	"time"
)

func TestTripAndRelease(t *testing.T) {
	cfg := Config{LimitW: 8000, ReleaseW: 6500, TripDelay: 10 * time.Second, ReleaseDelay: 60 * time.Second}
	t0 := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st := State{}

	r := Evaluate(cfg, st, t0, 9000)
	if r.Action != None || r.State.Tripped {
		t.Fatalf("tripped before the delay: %+v", r)
	}
	st = r.State
	r = Evaluate(cfg, st, t0.Add(9*time.Second), 9000)
	if r.Action != None || r.State.Tripped {
		t.Fatalf("tripped before 10 s: %+v", r)
	}
	st = r.State
	r = Evaluate(cfg, st, t0.Add(10*time.Second), 9000)
	if r.Action != Trip || !r.State.Tripped {
		t.Fatalf("expected trip, got %+v", r)
	}
	st = r.State

	// Between release and limit stays tripped.
	r = Evaluate(cfg, st, t0.Add(20*time.Second), 7000)
	if r.Action != None || !r.State.Tripped {
		t.Fatalf("released in the hysteresis band: %+v", r)
	}
	st = r.State

	r = Evaluate(cfg, st, t0.Add(30*time.Second), 6000)
	if r.Action != None || !r.State.Tripped {
		t.Fatalf("released before the release delay: %+v", r)
	}
	st = r.State
	r = Evaluate(cfg, st, t0.Add(90*time.Second), 6000)
	if r.Action != Release || r.State.Tripped {
		t.Fatalf("expected release, got %+v", r)
	}
}

func TestStale(t *testing.T) {
	st := State{}
	now := time.Now()
	if r := Stale(st, now.Add(-2*time.Minute), 60*time.Second, now); r.Action != Trip {
		t.Fatalf("expected a stale trip, got %+v", r)
	}
	if r := Stale(State{Tripped: true}, time.Time{}, 60*time.Second, now); r.Action != None {
		t.Fatalf("already tripped should be a no-op, got %+v", r)
	}
}
