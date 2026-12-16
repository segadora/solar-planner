package app

import (
	"errors"
	"solar-planner/internal/dbtest"
	"testing"
	"time"

	"solar-planner/internal/planner"
)

func lockTestApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	st, err := planner.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return &App{Location: time.UTC, DB: d, Planner: planner.NewService(planner.Config{}, st)}
}

func TestAIPlanLocksManualChanges(t *testing.T) {
	a := lockTestApp(t)
	now := time.Date(2026, 11, 18, 17, 0, 0, 0, time.UTC)
	ov := &planner.Override{Kind: "ai", Until: now.Add(2 * time.Hour), CreatedAt: now,
		Blocks: []planner.OverrideBlock{{Start: now, End: now.Add(2 * time.Hour), Mode: "battery_first"}}}
	if err := a.Planner.Store().SaveOverride(ov); err != nil {
		t.Fatal(err)
	}

	if a.ActiveAIPlan(now) == nil {
		t.Fatal("AI plan not active")
	}
	if _, err := a.SetManualOverride("charge", time.Time{}, now); !errors.Is(err, ErrAILocked) {
		t.Fatalf("manual override: err = %v, want ErrAILocked", err)
	}
	if _, err := a.ClearOverride(now); !errors.Is(err, ErrAILocked) {
		t.Fatalf("release: err = %v, want ErrAILocked", err)
	}
	if err := a.ApplyAIReview(1, now); !errors.Is(err, ErrAILocked) {
		t.Fatalf("apply another AI plan: err = %v, want ErrAILocked", err)
	}
	if got, _ := a.Planner.Store().Override(); got == nil || got.Kind != "ai" {
		t.Fatalf("AI override was replaced: %+v", got)
	}

	// Once the plan is done, the lock is gone.
	if a.ActiveAIPlan(now.Add(2*time.Hour)) != nil || a.CheckAILock(now.Add(2*time.Hour)) != nil {
		t.Fatal("lock still active after the AI plan ended")
	}
}
