package app

import (
	"testing"
	"time"

	"solar-planner/internal/planner"
)

// TestRefreshKeepsPlanWithoutAI checks that an applied AI plan is left alone
// when no AI is configured: the scheduled refresh must never clear it.
func TestRefreshKeepsPlanWithoutAI(t *testing.T) {
	a := lockTestApp(t)
	now := time.Now().In(a.Location).Truncate(time.Minute)
	ov := &planner.Override{Kind: "ai", Until: now.Add(3 * time.Hour), CreatedAt: now,
		Blocks: []planner.OverrideBlock{{Start: now, End: now.Add(3 * time.Hour), Mode: "battery_first"}}}
	if err := a.Planner.Store().SaveOverride(ov); err != nil {
		t.Fatal(err)
	}

	p := &planner.Plan{Start: now, End: now.Add(6 * time.Hour)}
	a.refreshActiveAIPlan(p) // AI is nil: must be a no-op

	got, err := a.Planner.Store().Override()
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Kind != "ai" || len(got.Blocks) != 1 {
		t.Fatalf("override after refresh = %+v, want the original AI plan", got)
	}
}

// TestSaveAIPlanSetsUntilFromLastBlock checks the override lifetime follows the
// plan's final period, so a refreshed plan stays in charge for its full span.
func TestSaveAIPlanSetsUntilFromLastBlock(t *testing.T) {
	a := lockTestApp(t)
	now := time.Now().In(a.Location).Truncate(time.Minute)
	end := now.Add(5 * time.Hour)
	blocks := []planner.OverrideBlock{
		{Start: now.Add(time.Hour), End: now.Add(3 * time.Hour), Mode: "load_first"},
		{Start: now.Add(3 * time.Hour), End: end, Mode: "battery_first"},
	}
	if err := a.saveAIPlan(blocks, now); err != nil {
		t.Fatal(err)
	}
	got, err := a.Planner.Store().Override()
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Kind != "ai" || !got.Until.Equal(end) || len(got.Blocks) != 2 {
		t.Fatalf("override = %+v, want until %v", got, end)
	}
	if got := a.ActiveAIPlan(now.Add(time.Hour)); got == nil {
		t.Fatal("saved plan should be active")
	}
	if err := a.saveAIPlan(nil, now); err == nil {
		t.Fatal("expected an error for an empty plan")
	}
}
