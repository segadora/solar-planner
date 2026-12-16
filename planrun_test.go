package main

import (
	"testing"
	"time"

	"solar-planner/internal/app"
)

func TestNextPlanRunDelegatesToPlanJob(t *testing.T) {
	job, ok := app.JobByName("plan")
	if !ok {
		t.Fatal("no plan job")
	}
	now := time.Date(2026, 11, 20, 13, 0, 0, 0, time.UTC)
	got, ok := nextPlanRun(now)
	if want := job.NextRun(now); !ok || !got.Equal(want) {
		t.Errorf("nextPlanRun = %s, %v; want %s", got, ok, want)
	}
}

// Without a plan job with Hours the page must show no next run, not "now".
func TestNextPlanRunWithoutPlanJob(t *testing.T) {
	saved := app.Jobs
	t.Cleanup(func() { app.Jobs = saved })
	now := time.Date(2026, 11, 20, 13, 0, 0, 0, time.UTC)

	app.Jobs = nil
	if got, ok := nextPlanRun(now); ok {
		t.Errorf("no plan job: nextPlanRun = %s, want ok=false", got)
	}
	app.Jobs = []app.Job{{Name: "plan", Every: 12 * time.Hour}}
	if got, ok := nextPlanRun(now); ok {
		t.Errorf("plan job without Hours: nextPlanRun = %s, want ok=false", got)
	}
}
