package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"solar-planner/internal/activity"
	"solar-planner/internal/charger"
	"solar-planner/internal/dbtest"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/zaptec"
)

// While the car charges the mode is always a battery hold, whatever the
// decision was; the guard keeps priority; without a charge nothing changes.
func TestCarAdjustHoldsWhileCharging(t *testing.T) {
	a := lockTestApp(t)
	set := planner.DefaultSettings()
	bf := DesiredMode{Mode: planner.BatteryFirst, BFRate: 50, BFStop: 90, Source: "plan"}
	gf := DesiredMode{Mode: planner.GridFirst, Source: "plan"}
	hold := DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "plan"}

	if d := a.carAdjust(bf, set); d != bf {
		t.Fatalf("not charging: %+v", d)
	}
	carMu.Lock()
	a.Car.loop, a.Car.Active = true, true
	carMu.Unlock()
	if d := a.carAdjust(gf, set); d.Mode != planner.BatteryFirst || !d.Hold || d.Source != "plan+car" {
		t.Fatalf("charging grid first: %+v", d)
	}
	if d := a.carAdjust(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, set); d.Mode != planner.BatteryFirst || !d.Hold || d.Source != "plan+car" {
		t.Fatalf("charging load first: %+v", d)
	}
	// An already-charging-from-grid decision just gets the hold; a hold
	// keeps its source.
	if d := a.carAdjust(bf, set); !d.Hold || d.Source != "plan+car" {
		t.Fatalf("charging battery first: %+v", d)
	}
	if d := a.carAdjust(hold, set); d != hold {
		t.Fatalf("charging hold: %+v", d)
	}
	// The guard keeps priority.
	guard := DesiredMode{Mode: planner.LoadFirst, Source: "guard"}
	if d := a.carAdjust(guard, set); d != guard {
		t.Fatalf("guard: %+v", d)
	}
}

// Without a charger nothing is read and no unreachable rows are logged.
func TestCarCheckWithoutAChargerDoesNothing(t *testing.T) {
	a := lockTestApp(t)
	var err error
	if a.Events, err = activity.NewStore(a.DB); err != nil {
		t.Fatal(err)
	}
	a.Car.loop = true
	a.carCheck(t.Context(), testNow)
	if es := eventsOf(t, a, "car"); len(es) != 0 {
		t.Fatalf("unconfigured Zaptec logged %+v", es)
	}
}

func TestStoredCarState(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web, cron := &App{DB: d}, &App{DB: d}
	now := time.Now()
	if cron.carActive() {
		t.Fatal("active without a row")
	}
	web.saveCarState(true, now, now)
	if !cron.carActive() {
		t.Fatal("cron process doesn't see the car charging")
	}
	// A stale row (web server stopped) is ignored.
	web.saveCarState(true, now, now.Add(-carStateMaxAge-time.Second))
	if cron.carActive() {
		t.Fatal("stale car state trusted")
	}
	web.saveCarState(false, time.Time{}, now)
	if cron.carActive() {
		t.Fatal("inactive state read as active")
	}
}

// The jobs run in their own processes and read the car's plan input the web
// server's car loop stored.
func TestStoredCarInput(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web, cron := &App{DB: d}, &App{DB: d}
	web.Car.loop = true
	now := time.Now()
	if _, _, ok := cron.storedCarInput(now); ok {
		t.Fatal("input without a row")
	}
	web.saveCarInput(planner.CarInput{Plugged: true, SOC: 38, SOCKnown: true}, 80, now)
	ci, maxSOC, ok := cron.storedCarInput(now)
	if !ok || !ci.Plugged || !ci.SOCKnown || ci.SOC != 38 || maxSOC != 80 {
		t.Fatalf("stored input = %+v max %v ok %v, want plugged at 38 %%, max 80", ci, maxSOC, ok)
	}
	// An unknown SOC is stored as NULL, not as an empty battery.
	web.saveCarInput(planner.CarInput{}, 80, now)
	web.saveCarInput(planner.CarInput{Plugged: true}, 80, now)
	if ci, _, ok := cron.storedCarInput(now); !ok || !ci.Plugged || ci.SOCKnown {
		t.Fatalf("unknown SOC read as %+v ok %v", ci, ok)
	}
	var null bool
	if err := d.QueryRow(`SELECT soc IS NULL FROM car_input WHERE id = 1`).Scan(&null); err != nil || !null {
		t.Fatalf("soc IS NULL = %v (%v), want true", null, err)
	}
	// A stale row (web server stopped) is ignored.
	later := now.Add(carStateMaxAge + time.Second)
	if _, _, ok := cron.storedCarInput(later); ok {
		t.Fatal("stale car input trusted")
	}
	// Only the process that runs the car loop writes.
	cron.saveCarInput(planner.CarInput{Plugged: true}, 80, later)
	if _, _, ok := cron.storedCarInput(later); ok {
		t.Fatal("a process without the car loop wrote the car input")
	}
}

// A plan built outside the web server (fetch-prices, plan, plan-check) has
// the plugged-in car too: the car loop stores it after each Zaptec poll and
// Mercedes read.
func TestCarPlanInputFromAnotherProcess(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	web := chargeApp(t, srv)
	web.Car.loop = true
	job := &App{DB: web.DB, Planner: web.Planner, Location: web.Location, Chargers: web.Chargers}
	job.Car.carSeen = true
	stored := job.carPlanInput
	if ci := stored(); ci != (planner.CarInput{}) {
		t.Fatalf("input before the first poll = %+v, want empty", ci)
	}

	// A Zaptec poll stores the plugged car; its SOC is not known yet.
	web.carCheck(context.Background(), time.Now().In(web.Location))
	if ci := stored(); !ci.Plugged || ci.SOCKnown || ci.TargetSOC != planner.CarTargetSOC(80) {
		t.Fatalf("input after the Zaptec poll = %+v, want the plugged car, SOC unknown", ci)
	}

	web.saveCarInput(planner.CarInput{Plugged: true, SOC: 38, SOCKnown: true}, 90, time.Now())
	if ci := stored(); !ci.Plugged || !ci.SOCKnown || ci.SOC != 38 || ci.TargetSOC != planner.CarTargetSOC(90) {
		t.Fatalf("stored input = %+v, want 38 %% towards 90", ci)
	}
	// The loop's own process plans from its memory, not the row.
	if ci := web.carPlanInput(); !ci.Plugged || ci.SOCKnown || ci.TargetSOC != planner.CarTargetSOC(80) {
		t.Fatalf("car loop's input = %+v, want its memory", ci)
	}
	// A car that is charging says so in both processes, so a replan does not
	// pause it.
	if stored().Charging || web.carPlanInput().Charging {
		t.Fatal("input says charging while the car is not")
	}
	web.Car.Active = true
	web.saveCarState(true, time.Now(), time.Now())
	if !stored().Charging || !web.carPlanInput().Charging {
		t.Fatalf("charging car: job %+v, web %+v, want both charging", stored(), web.carPlanInput())
	}
	// A stale row (web server stopped): the plan runs without the car.
	if _, err := web.DB.Exec(`UPDATE car_input SET updated = $1`, time.Now().Add(-carStateMaxAge-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if ci := stored(); ci != (planner.CarInput{}) {
		t.Fatalf("input from a stale row = %+v, want empty", ci)
	}
}

// The heartbeat writes only while this process knows the chargers: after a
// successful Zaptec poll, and not for longer than the loop itself trusts it.
func TestCarHeartbeat(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web := &App{DB: d}
	web.Car.loop = true
	now := time.Now()
	web.carHeartbeat(now)
	if _, _, ok := web.storedCarInput(now); ok {
		t.Fatal("wrote before the first successful Zaptec poll")
	}
	web.Car.Chargers = []charger.Charger{{ID: "c1", OperatingMode: zaptec.ModeCharging}}
	web.Car.LastAt = now.Add(-carErrorRelease)
	web.carHeartbeat(now)
	if _, _, ok := web.storedCarInput(now); ok {
		t.Fatal("wrote chargers the loop no longer trusts")
	}
	web.Car.LastAt = now.Add(-carErrorRelease + time.Second)
	web.carHeartbeat(now)
	if ci, _, ok := web.storedCarInput(now); !ok || !ci.Plugged {
		t.Fatalf("stored input = %+v ok %v, want the plugged car", ci, ok)
	}
}

// The car loop keeps the row fresh while Zaptec fails: it still plans from the
// chargers it read last, and so must the jobs.
func TestRunCarKeepsCarInputFreshWhileZaptecFails(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		srvState.handler()(w, r)
	}))
	defer srv.Close()
	web := chargeApp(t, srv)
	web.Car.loop = true
	web.carCheck(context.Background(), time.Now().Add(-2*time.Minute).In(web.Location))
	if _, _, ok := web.storedCarInput(time.Now()); ok {
		t.Fatal("the row from two minutes ago is still fresh")
	}
	down.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		web.RunCar(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if ci, _, ok := web.storedCarInput(time.Now()); ok {
			if !ci.Plugged {
				t.Fatalf("stored input = %+v, want the plugged car", ci)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the car loop did not refresh the car input")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A new leader's first Zaptec poll sees the plug before the first Mercedes
// read: the SOC the previous leader stored stays until the car is unplugged.
func TestStoredCarInputKeepsSOCWhilePlugged(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web := &App{DB: d}
	web.Car.loop = true
	now := time.Now()
	web.saveCarInput(planner.CarInput{Plugged: true, SOC: 38, SOCKnown: true}, 90, now)
	now = now.Add(time.Second)
	web.saveCarInput(planner.CarInput{Plugged: true}, 0, now)
	ci, maxSOC, ok := web.storedCarInput(now)
	if !ok || !ci.SOCKnown || ci.SOC != 38 || maxSOC != 90 {
		t.Fatalf("stored input = %+v max %v ok %v, want 38 %% kept, max 90", ci, maxSOC, ok)
	}
	now = now.Add(time.Second)
	web.saveCarInput(planner.CarInput{}, 0, now)
	if ci, maxSOC, ok := web.storedCarInput(now); !ok || ci.Plugged || ci.SOCKnown || maxSOC != 0 {
		t.Fatalf("unplugged input = %+v max %v ok %v, want no SOC", ci, maxSOC, ok)
	}
}

// A SOC from a row nobody kept fresh (the web server was down, and the car may
// have been driven since) is not carried over.
func TestStoredCarInputDropsStaleSOC(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web := &App{DB: d}
	web.Car.loop = true
	now := time.Now()
	web.saveCarInput(planner.CarInput{Plugged: true, SOC: 38, SOCKnown: true}, 90, now.Add(-carStateMaxAge-time.Second))
	web.saveCarInput(planner.CarInput{Plugged: true}, 0, now)
	if ci, _, ok := web.storedCarInput(now); !ok || !ci.Plugged || ci.SOCKnown {
		t.Fatalf("stored input = %+v ok %v, want the SOC unknown", ci, ok)
	}
}

// A late write (a leader that lost the lock, or two polls overlapping) does not
// replace a newer one.
func TestStoredCarInputIgnoresOlderSnapshot(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web := &App{DB: d}
	web.Car.loop = true
	now := time.Now()
	web.saveCarInput(planner.CarInput{Plugged: true, SOC: 38, SOCKnown: true}, 90, now)
	web.saveCarInput(planner.CarInput{}, 0, now.Add(-10*time.Second))
	ci, maxSOC, ok := web.storedCarInput(now)
	if !ok || !ci.Plugged || ci.SOC != 38 || maxSOC != 90 {
		t.Fatalf("stored input = %+v max %v ok %v, want the newer one", ci, maxSOC, ok)
	}
	var updated int64
	if err := d.QueryRow(`SELECT updated FROM car_input WHERE id = 1`).Scan(&updated); err != nil || updated != now.UnixMilli() {
		t.Fatalf("updated = %d (%v), want %d", updated, err, now.UnixMilli())
	}
}

// A read-only instance runs no car loop but polls the car into memory itself
// (CarCheckNow), so it plans from that, not from a stored row.
func TestCarPlanInputReadOnly(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	a.ReadOnly = true
	a.Car.Chargers = []charger.Charger{{ID: "c1", OperatingMode: zaptec.ModeCharging}}
	setSOC(a, 38)
	check := func(when string) {
		t.Helper()
		if ci := a.carPlanInput(); !ci.Plugged || !ci.SOCKnown || ci.SOC != 38 || ci.TargetSOC != planner.CarTargetSOC(80) {
			t.Fatalf("%s: input = %+v, want the car in memory at 38 %%", when, ci)
		}
	}
	check("no stored row")
	// Another process's row doesn't replace what this one polled.
	web := &App{DB: a.DB}
	web.Car.loop = true
	web.saveCarInput(planner.CarInput{}, 90, time.Now())
	check("other stored row")
}
