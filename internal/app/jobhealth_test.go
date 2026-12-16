package app

import (
	"solar-planner/internal/dbtest"
	"testing"
	"time"

	"solar-planner/internal/jobs"
)

// jobStateApp is a minimal App with a jobs store, for the start/stop flags.
func jobStateApp(t *testing.T) *App {
	t.Helper()
	d := dbtest.New(t)
	var err error
	a := &App{DB: d, Location: time.UTC}
	if a.Jobs, err = jobs.NewStore(d); err != nil {
		t.Fatal(err)
	}
	return a
}

// Health reports every job as enabled with no row, Stop/Start persists, and a
// stopped job is never late even when it hasn't run.
func TestJobHealthEnabled(t *testing.T) {
	a := jobStateApp(t)
	hs, err := a.JobHealth()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		if !h.Enabled {
			t.Errorf("%s: Enabled = false with no job_state row", h.Name)
		}
		if !h.Late {
			t.Errorf("%s: a job that never ran is late (yellow until the first run)", h.Name)
		}
	}
	if err := a.Jobs.SetEnabled("plan", false); err != nil {
		t.Fatal(err)
	}
	// A stopped job is not late, however long it has been unscheduled.
	if err := a.Jobs.Record(jobs.Run{Job: "plan", Source: "cron", Started: time.Now().Add(-72 * time.Hour), Finished: time.Now().Add(-72 * time.Hour), Status: jobs.OK}); err != nil {
		t.Fatal(err)
	}
	hs, err = a.JobHealth()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		switch h.Name {
		case "plan":
			if h.Enabled {
				t.Error("plan: Enabled = true after Stop")
			}
			if h.Late {
				t.Error("plan: a stopped job must not be late")
			}
		default:
			if !h.Enabled {
				t.Errorf("%s: Stop(plan) must not touch other jobs", h.Name)
			}
		}
	}
	if err := a.Jobs.SetEnabled("plan", true); err != nil {
		t.Fatal(err)
	}
	hs, err = a.JobHealth()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		if h.Name == "plan" {
			if !h.Enabled {
				t.Error("plan: Enabled = false after Start")
			}
			// Running again: the 72 h old run is far past LateAfter.
			if !h.Late {
				t.Error("plan: should be late again once started (72 h without a run)")
			}
		}
	}
}
