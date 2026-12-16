package main

import (
	"testing"
	"time"

	"solar-planner/internal/ai"
)

// A review older than the current plan is stale and hidden from the page, so
// a rejection does not keep showing after the plan moved on. A running review
// is never stale, and an applied one stays visible while its override runs.
func TestReviewIsStale(t *testing.T) {
	a := openTestApp(t)
	if a.Planner == nil {
		t.Fatal("test app has no planner")
	}
	doc := storeTestPlan(t, a)
	pl := a.Planner
	old := doc.CreatedAt.Add(-time.Hour)

	for _, c := range []struct {
		name     string
		rev      ai.Review
		activeAI bool
		want     bool
	}{
		{"made before the plan", ai.Review{CreatedAt: old, Status: "ok"}, false, true},
		{"made after the plan", ai.Review{CreatedAt: time.Now(), Status: "ok"}, false, false},
		{"running is never stale", ai.Review{CreatedAt: old, Status: "running"}, false, false},
		{"applied with an active override", ai.Review{CreatedAt: old, Status: "ok", AppliedAt: old.Add(time.Minute)}, true, false},
		{"applied but the override ended", ai.Review{CreatedAt: old, Status: "ok", AppliedAt: old.Add(time.Minute)}, false, true},
	} {
		if got := reviewIsStale(&c.rev, pl, c.activeAI); got != c.want {
			t.Errorf("%s: stale = %v, want %v", c.name, got, c.want)
		}
	}
}
