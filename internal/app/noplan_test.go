package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/evopt"
	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/jobs"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

// levelInv is a liveInv that knows its battery level.
type levelInv struct{ *liveInv }

func (l levelInv) Status() (*solar.Status, error) {
	st, err := l.liveInv.Status()
	if err == nil {
		st.SOCPercent, st.SOCKnown = 60, true
	}
	return st, err
}

// outageApp is an App whose optimizer is down, on an inverter where the
// planner's slot 1 still holds yesterday's all-day charge.
func outageApp(t *testing.T, auto bool) (*App, *liveInv, *evopttest.Server) {
	t.Helper()
	inv := newLiveInv()
	inv.slots[1] = solar.Slot{N: 1, Enabled: true, Priority: "Battery first", Start: "00:00", End: "23:59"}
	inv.vals[gridChargeTopic] = "Enabled"
	a := openSharedApp(t, newDSN(t), levelInv{inv})
	opt := evopttest.New(t)
	opt.SetDown(true)
	a.Planner = planner.NewService(planner.Config{Location: time.UTC, Optimizer: opt, Prices: stubPrices}, a.Planner.Store())
	set := planner.DefaultSettings()
	set.AutoControl = auto
	if err := a.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	var err error
	if a.Jobs, err = jobs.NewStore(a.DB); err != nil {
		t.Fatal(err)
	}
	return a, inv, opt
}

// The slot repeats every day, so with no plan left it is turned off instead of
// charging again at yesterday's hours, and the job reports the failure.
func TestNoPlanTurnsTheSlotOff(t *testing.T) {
	a, inv, _ := outageApp(t, true)
	if _, err := a.ApplyPlanJob(); !errors.Is(err, evopt.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if inv.slot1().Enabled {
		t.Fatal("yesterday's slot is still on")
	}
}

func TestNoPlanKeepsAManualOverride(t *testing.T) {
	a, inv, _ := outageApp(t, true)
	if err := a.Planner.Store().SaveOverride(&planner.Override{Kind: "manual", Mode: "charge", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ApplyPlanJob(); !errors.Is(err, evopt.ErrUnavailable) || !strings.Contains(err.Error(), "running") {
		t.Fatalf("err = %v, want ErrUnavailable and what runs instead", err)
	}
	if s := inv.slot1(); !s.Enabled || s.Priority != "Battery first" {
		t.Fatalf("slot 1 = %+v, want the manual charge", s)
	}
}

func TestNoPlanLeavesTheInverterAloneWithControlOff(t *testing.T) {
	a, inv, _ := outageApp(t, false)
	if _, err := a.ApplyPlanJob(); err != nil {
		t.Fatal(err)
	}
	if n := inv.writeCount(); n != 0 {
		t.Fatalf("%d writes with automatic control off", n)
	}
}

// An outage during the daily run keeps the stored plan, and the plan check
// makes a new one as soon as the optimizer is back.
func TestPlanCheckMakesUpForAFailedPlanRun(t *testing.T) {
	a, _, opt := outageApp(t, true)
	opt.SetDown(false)
	if _, _, err := a.PlanJob(); err != nil {
		t.Fatal(err)
	}
	first, err := a.Planner.Store().PlanDoc()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PlanCheckJob(); !errors.Is(err, errOnTrack) || strings.Contains(err.Error(), "unknown") {
		t.Fatalf("nothing failed yet: err = %v, want on track", err)
	}

	opt.SetDown(true)
	start := time.Now()
	_, _, err = a.PlanJob()
	if !errors.Is(err, evopt.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	a.Record("plan", "cron", start, "", err)
	if doc, err := a.Planner.Store().PlanDoc(); err != nil || !doc.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("the failed run touched the stored plan (err %v)", err)
	}

	opt.SetDown(false)
	if _, err := a.PlanCheckJob(); err != nil {
		t.Fatalf("plan check after the outage: %v", err)
	}
	if doc, err := a.Planner.Store().PlanDoc(); err != nil || !doc.CreatedAt.After(first.CreatedAt) {
		t.Fatalf("no new plan after the outage (err %v)", err)
	}
	if _, err := a.PlanCheckJob(); !errors.Is(err, errOnTrack) {
		t.Fatalf("err = %v, want one rebuild only", err)
	}
}
