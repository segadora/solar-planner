package app

import (
	"strings"
	"testing"
	"time"

	"solar-planner/internal/planner"
)

// Unreadable settings fall back to defaults with the guard off. That must not
// clear a live trip, and no writer may act on those defaults (no guard, no
// fuse cap).
func TestGuardUnreadableSettingsKeepTheTrip(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	set := guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	var good string
	if err := web.DB.QueryRow(`SELECT settings FROM planner_settings WHERE id = 1`).Scan(&good); err != nil {
		t.Fatal(err)
	}
	if _, err := web.DB.Exec(`UPDATE planner_settings SET settings = '{broken' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	inv.setGrid(500) // well below the release level, for longer than any delay
	for i := 1; i <= 12; i++ {
		web.guardCheck(t0.Add(time.Duration(i) * time.Minute))
	}
	if gs, err := web.Planner.Store().GuardState(); err != nil || !gs.Tripped {
		t.Fatalf("stored trip = %+v, %v; an unreadable configuration must keep it", gs, err)
	}
	before := inv.writeCount()
	if msg, _ := cron.Control(chargingPlan(set), false); !strings.Contains(msg, "guard is tripped") {
		t.Fatalf("cron applied the plan while tripped: %q", msg)
	}
	manual := DesiredMode{Mode: planner.BatteryFirst, BFRate: 100, BFStop: 90, Source: "manual"}
	if _, err := cron.ApplyMode(manual, t0.Add(13*time.Minute)); err == nil {
		t.Fatal("a manual write went through while tripped")
	}
	if inv.writeCount() != before {
		t.Fatalf("inverter written with unreadable settings: %v", inv.writes[before:])
	}

	// Not tripped any more, settings still unreadable: writers fail closed.
	if err := web.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	web.guardCheck(t0.Add(14 * time.Minute))
	web.guardCheck(t0.Add(20 * time.Minute))
	if web.guardTripped() {
		t.Fatal("with readable settings the guard must release")
	}
	if _, err := web.DB.Exec(`UPDATE planner_settings SET settings = '{broken' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	before = inv.writeCount()
	if _, err := cron.Control(chargingPlan(set), false); err == nil || !strings.Contains(err.Error(), "read settings") {
		t.Fatalf("Control with unreadable settings: err = %v, want a read-settings error", err)
	}
	if _, err := cron.ApplyMode(manual, t0.Add(21*time.Minute)); err == nil {
		t.Fatal("ApplyMode with unreadable settings must fail")
	}
	if inv.writeCount() != before {
		t.Fatalf("inverter written with unreadable settings: %v", inv.writes[before:])
	}
	if _, err := web.DB.Exec(`UPDATE planner_settings SET settings = $1 WHERE id = 1`, good); err != nil {
		t.Fatal(err)
	}
}

// A guard action decided before a manual reset must not land after the
// reset's resume, nor touch the streak state the reset cleared.
func TestStaleGuardActionAfterResetIsDropped(t *testing.T) {
	path := newDSN(t)
	inv := newLiveInv()
	web := openSharedApp(t, path, inv)
	cron := openSharedApp(t, path, inv)
	set := guardSettings(t, web, true)
	t0 := time.Date(2026, 11, 18, 2, 0, 0, 0, time.UTC)
	tripGuard(t, web, inv, t0)

	gen := web.guardGen // the generation an in-flight check started with
	if err := web.ResetGuard(t0.Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// The harness has no stored plan for the reset's own resume; the plan
	// comes back through the cron path instead.
	assertCronResumes(t, web, cron, inv, set)
	before := inv.writeCount()
	web.applyGuardAction(set, t0.Add(21*time.Second), gen, "stale check")
	if inv.writeCount() != before || !inv.slot1().Enabled {
		t.Fatalf("a stale guard action was written after the reset: %v", inv.writes[before:])
	}
	if web.GuardApplied || web.guardLogged {
		t.Fatalf("a stale guard action changed the guard state: applied=%v logged=%v", web.GuardApplied, web.guardLogged)
	}
	// The current generation still acts.
	web.applyGuardAction(set, t0.Add(22*time.Second), web.guardGen, "current")
	if inv.slot1().Enabled {
		t.Fatal("a current guard action must still be written")
	}
}
