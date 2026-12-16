package integrations

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"solar-planner/internal/db"
	"solar-planner/internal/dbtest"
)

var t0 = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	d, url := dbtest.NewWithURL(t)
	s, err := NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return s, url
}

func TestBackoffSchedule(t *testing.T) {
	want := []time.Duration{1, 2, 4, 8, 16, 32, 64, 120, 120, 120}
	for i, w := range want {
		if got := Backoff(i + 1); got != w*time.Minute {
			t.Errorf("Backoff(%d) = %v, want %v min", i+1, got, w)
		}
	}
	if Backoff(0) != 0 || Backoff(1000) != 2*time.Hour {
		t.Errorf("edges: %v %v", Backoff(0), Backoff(1000))
	}
}

func TestTenthFailureDisablesOnce(t *testing.T) {
	s, _ := open(t)
	now := t0
	disabled := 0
	for i := 1; i <= Threshold+3; i++ {
		if err := s.Allow(Solcast, now, true); i <= Threshold && err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		auto, err := s.Failure(Solcast, errors.New("boom"), now)
		if err != nil {
			t.Fatal(err)
		}
		if auto {
			disabled++
			if i != Threshold {
				t.Fatalf("disabled at failure %d", i)
			}
		}
		now = now.Add(3 * time.Hour)
	}
	if disabled != 1 {
		t.Fatalf("auto-disabled %d times, want once", disabled)
	}
	err := s.Allow(Solcast, now, false)
	if !errors.Is(err, ErrDisabled) || !strings.Contains(err.Error(), "disabled automatically after 10 failed attempts in a row: boom") {
		t.Fatalf("Allow = %v", err)
	}
	st, _ := s.List(t0)
	for _, e := range st {
		if e.Name == Solcast && (!e.Disabled || !e.Auto || e.Failures != Threshold || e.NextAttempt != nil || e.LastError != "boom") {
			t.Fatalf("state %+v", e)
		}
	}
}

func TestSuccessResets(t *testing.T) {
	s, _ := open(t)
	for i := 0; i < 5; i++ {
		_, _ = s.Failure(Carnot, errors.New("x"), t0)
	}
	if err := s.Success(Carnot); err != nil {
		t.Fatal(err)
	}
	if err := s.Allow(Carnot, t0, false); err != nil {
		t.Fatalf("Allow after success: %v", err)
	}
	// A streak that restarts counts from one again, so 9 more don't disable.
	for i := 0; i < Threshold-1; i++ {
		if auto, _ := s.Failure(Carnot, errors.New("x"), t0); auto {
			t.Fatal("disabled although the streak was reset")
		}
	}
}

func TestAllowBackoffWindow(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Failure(Solcast, errors.New("down"), t0); err != nil {
		t.Fatal(err)
	}
	err := s.Allow(Solcast, t0.Add(30*time.Second), false)
	if !errors.Is(err, ErrBackoff) || !strings.Contains(err.Error(), "backing off after 1 failed attempt, next attempt at 12:01") {
		t.Fatalf("inside the window: %v", err)
	}
	if err := s.Allow(Solcast, t0.Add(time.Minute), false); err != nil {
		t.Fatalf("after the window: %v", err)
	}
	if err := s.Allow(Solcast, t0.Add(30*time.Second), true); err != nil {
		t.Fatalf("force inside the window: %v", err)
	}
	if _, err := s.SetEnabled(Solcast, false, t0); err != nil {
		t.Fatal(err)
	}
	err = s.Allow(Solcast, t0.Add(time.Hour), true)
	if !errors.Is(err, ErrDisabled) || !strings.Contains(err.Error(), "disabled by the user") {
		t.Fatalf("force on a disabled integration: %v", err)
	}
}

func TestSetEnabledClearsAutoDisable(t *testing.T) {
	s, _ := open(t)
	for i := 0; i < Threshold; i++ {
		_, _ = s.Failure(AI, errors.New("x"), t0)
	}
	if _, err := s.SetEnabled(AI, true, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.Allow(AI, t0, false); err != nil {
		t.Fatalf("still refused: %v", err)
	}
	st, _ := s.List(t0)
	for _, e := range st {
		if e.Name == AI && (e.Disabled || e.Auto || e.Failures != 0 || e.LastError != "" || e.NextAttempt != nil) {
			t.Fatalf("state not cleared: %+v", e)
		}
	}
	// A manual disable is not an automatic one.
	_, _ = s.SetEnabled(AI, false, t0)
	st, _ = s.List(t0)
	for _, e := range st {
		if e.Name == AI && (!e.Disabled || e.Auto) {
			t.Fatalf("manual disable: %+v", e)
		}
	}
}

func TestStateSurvivesReopen(t *testing.T) {
	s, path := open(t)
	for i := 0; i < 3; i++ {
		_, _ = s.Failure(Solcast, errors.New("x"), t0)
	}
	_, _ = s.SetEnabled(EnergiDataService, false, t0)

	d2, err := db.Connect(path) // another process on the same database
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d2.Close() }()
	s2, err := NewStore(d2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Allow(Solcast, t0.Add(time.Second), false); !errors.Is(err, ErrBackoff) {
		t.Fatalf("backoff lost: %v", err)
	}
	if err := s2.Allow(EnergiDataService, t0, true); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disable lost: %v", err)
	}
	// Both stores count into the same streak.
	_, _ = s2.Failure(Solcast, errors.New("y"), t0)
	st, _ := s.List(t0)
	for _, e := range st {
		if e.Name == Solcast && e.Failures != 4 {
			t.Fatalf("failures = %d, want 4", e.Failures)
		}
	}
}

func TestCompact(t *testing.T) {
	if got := Compact("<html><head><title> 502  Bad\nGateway </title></head></html>"); got != "502 Bad Gateway" {
		t.Fatalf("got %q", got)
	}
}

// Compact caps in runes, not bytes: a long multi-byte message is cut at
// MaxErrorLen characters and never in the middle of one.
func TestCompactCapsInRunes(t *testing.T) {
	got := Compact(strings.Repeat("æøå", 200))
	if n := utf8.RuneCountInString(got); n != MaxErrorLen {
		t.Fatalf("%d runes, want %d", n, MaxErrorLen)
	}
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("bad cut: %q", got)
	}
}

func state(t *testing.T, s *Store, name string) State {
	t.Helper()
	st, err := s.List(t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range st {
		if e.Name == name {
			return e
		}
	}
	t.Fatalf("%s not listed", name)
	return State{}
}

func TestSuccessClearsLastFailure(t *testing.T) {
	s, _ := open(t)
	_, _ = s.Failure(Carnot, errors.New("x"), t0)
	if state(t, s, Carnot).LastFailure == 0 {
		t.Fatal("last failure not recorded")
	}
	if err := s.Success(Carnot); err != nil {
		t.Fatal(err)
	}
	if e := state(t, s, Carnot); e.LastFailure != 0 || e.Failures != 0 || e.LastError != "" {
		t.Fatalf("not cleared: %+v", e)
	}
}

func TestSetEnabledReportsChange(t *testing.T) {
	s, _ := open(t)
	for i, c := range []struct {
		enabled, want bool
	}{{true, false}, {false, true}, {false, false}, {true, true}, {true, false}} {
		got, err := s.SetEnabled(Solcast, c.enabled, t0)
		if err != nil || got != c.want {
			t.Fatalf("step %d (enabled=%v): changed=%v err=%v, want %v", i, c.enabled, got, err, c.want)
		}
	}
	// Enabling an enabled integration changes nothing, a running streak included.
	_, _ = s.Failure(Solcast, errors.New("x"), t0)
	if changed, _ := s.SetEnabled(Solcast, true, t0); changed {
		t.Fatal("enable of an enabled integration reported a change")
	}
	if e := state(t, s, Solcast); e.Failures != 1 || e.LastError != "x" || e.NextAttempt == nil {
		t.Fatalf("streak cleared: %+v", e)
	}
	if err := s.Allow(Solcast, t0.Add(time.Second), false); !errors.Is(err, ErrBackoff) {
		t.Fatalf("backoff cleared by a no-op enable: %v", err)
	}
	_, _ = s.Failure(Solcast, errors.New("x"), t0)
	if e := state(t, s, Solcast); e.Failures != 2 {
		t.Fatalf("streak did not continue: %+v", e)
	}
	_ = s.Success(Solcast)
	// Disabling by hand what failed automatically is a change.
	for i := 0; i < Threshold; i++ {
		_, _ = s.Failure(Solcast, errors.New("x"), t0)
	}
	if changed, _ := s.SetEnabled(Solcast, false, t0); !changed {
		t.Fatal("auto -> manual disable not reported")
	}
}

// Two stores on one database stand for the web server and a cron command: their
// increments must add up, and the threshold crossing is reported once.
func TestConcurrentFailuresFromTwoStores(t *testing.T) {
	run := func(t *testing.T, each int) (s1 *Store, disabled int32) {
		s1, path := open(t)
		d2, err := db.Connect(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d2.Close() })
		s2, err := NewStore(d2)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var n atomic.Int32
		for _, s := range []*Store{s1, s2} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < each; i++ {
					auto, err := s.Failure(Solcast, errors.New("down"), t0)
					if err != nil {
						t.Error(err)
						return
					}
					if auto {
						n.Add(1)
					}
				}
			}()
		}
		wg.Wait()
		return s1, n.Load()
	}

	t.Run("no lost updates", func(t *testing.T) {
		s, disabled := run(t, 4)
		if e := state(t, s, Solcast); e.Failures != 8 || e.Disabled {
			t.Fatalf("%+v, want exactly 8 failures", e)
		}
		if disabled != 0 {
			t.Fatalf("auto-disabled %d times below the threshold", disabled)
		}
	})
	t.Run("threshold reported once", func(t *testing.T) {
		s, disabled := run(t, 6)
		if disabled != 1 {
			t.Fatalf("auto-disabled reported %d times, want once", disabled)
		}
		if e := state(t, s, Solcast); !e.Disabled || !e.Auto || e.Failures != Threshold {
			t.Fatalf("%+v", e)
		}
	})
}

// NextAttempt is only reported while the backoff window is still open.
func TestNextAttemptOnlyWhileBackingOff(t *testing.T) {
	s, _ := open(t)
	_, _ = s.Failure(Solcast, errors.New("down"), t0) // next attempt 12:01
	find := func(now time.Time) State {
		st, err := s.List(now)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range st {
			if e.Name == Solcast {
				return e
			}
		}
		t.Fatal("not listed")
		return State{}
	}
	if e := find(t0.Add(30 * time.Second)); e.NextAttempt == nil || !e.NextAttempt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("inside the window: %+v", e)
	}
	for _, now := range []time.Time{t0.Add(time.Minute), t0.Add(time.Hour)} {
		if e := find(now); e.NextAttempt != nil || e.Failures != 1 {
			t.Fatalf("at %v: %+v, want no NextAttempt and the streak kept", now, e)
		}
	}
}

// A failure on a disabled integration is a no-op: nothing counted, nothing
// reported (the UPDATE finds no enabled row).
func TestFailureOnDisabledIsNoop(t *testing.T) {
	s, _ := open(t)
	if _, err := s.SetEnabled(EnergiDataService, false, t0); err != nil {
		t.Fatal(err)
	}
	auto, err := s.Failure(EnergiDataService, errors.New("x"), t0)
	if err != nil || auto {
		t.Fatalf("Failure = %v, %v, want false, nil", auto, err)
	}
	if e := state(t, s, EnergiDataService); !e.Disabled || e.Auto || e.Failures != 0 || e.LastError != "" || e.LastFailure != 0 {
		t.Fatalf("state changed: %+v", e)
	}
	// Also when it is auto-disabled: no second report, the count stays at the threshold.
	for i := 0; i < Threshold; i++ {
		_, _ = s.Failure(Solcast, errors.New("x"), t0)
	}
	if auto, err := s.Failure(Solcast, errors.New("later"), t0); err != nil || auto {
		t.Fatalf("Failure on auto-disabled = %v, %v", auto, err)
	}
	if e := state(t, s, Solcast); e.Failures != Threshold || e.LastError != "x" {
		t.Fatalf("state changed: %+v", e)
	}
}

// A success does not enable a disabled integration, nor wipe why it was disabled.
func TestSuccessOnDisabledLeavesItDisabled(t *testing.T) {
	s, _ := open(t)
	for i := 0; i < Threshold; i++ {
		_, _ = s.Failure(AI, errors.New("boom"), t0)
	}
	if err := s.Success(AI); err != nil {
		t.Fatal(err)
	}
	if e := state(t, s, AI); !e.Disabled || !e.Auto || e.Failures != Threshold || e.LastError != "boom" {
		t.Fatalf("auto-disabled state changed: %+v", e)
	}
	_, _ = s.SetEnabled(Solcast, false, t0)
	if err := s.Success(Solcast); err != nil {
		t.Fatal(err)
	}
	if e := state(t, s, Solcast); !e.Disabled || e.Auto {
		t.Fatalf("manual disable lost: %+v", e)
	}
}
