package app

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/planner"
)

// yard is chargers the test sets up; commands change them the way the real
// ones do.
type yard struct {
	mu   sync.Mutex
	cs   []charger.Charger
	cmds []string
}

func (y *yard) Chargers(context.Context) ([]charger.Charger, error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	return slices.Clone(y.cs), nil
}

func (y *yard) Command(_ context.Context, id, action string) error {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.cmds = append(y.cmds, id+" "+action)
	for i := range y.cs {
		if y.cs[i].ID != id {
			continue
		}
		paused := action == charger.Pause
		y.cs[i].OperatingMode, y.cs[i].Paused = charger.ModeCharging, &paused
		if paused {
			y.cs[i].OperatingMode = charger.ModeFinished
		}
	}
	return nil
}

func (y *yard) Configured() bool { return true }

func (y *yard) set(id string, mode int, paused bool) {
	y.mu.Lock()
	defer y.mu.Unlock()
	for i := range y.cs {
		if y.cs[i].ID == id {
			y.cs[i].OperatingMode, y.cs[i].Paused = mode, &paused
		}
	}
}

// took returns the commands since the last call.
func (y *yard) took() string {
	y.mu.Lock()
	defer y.mu.Unlock()
	s := strings.Join(y.cmds, ", ")
	y.cmds = nil
	return s
}

const (
	blue = 1 // on charger c1
	red  = 2 // on charger c2
)

// yardApp has two cars, each on its own charger with a car plugged in and
// waiting, both at 40 %; c3 is a charger without a car, with nothing on it.
func yardApp(t *testing.T) (*App, *yard) {
	t.Helper()
	clearOfHalfHour(t) // its tests plan the current half hour
	a := integrationApp(t)
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.NewService(planner.Config{Location: time.UTC}, ps)
	a.inv, a.sleep = &fakeInv{vals: map[string]string{}}, func(time.Duration) {}
	waiting := func(id, name string) charger.Charger {
		return charger.Charger{ID: id, Name: name, OperatingMode: charger.ModeRequesting, IsOnline: true, Paused: ptr(false)}
	}
	y := &yard{cs: []charger.Charger{waiting("c1", "Left"), waiting("c2", "Right"), waiting("c3", "Guest")}}
	y.set("c3", charger.ModeDisconnected, false)
	a.Chargers = y
	a.Car.loop = true
	for _, c := range []Car{{Name: "Blue", CapacityKWh: 60, ChargerID: "c1"}, {Name: "Red", CapacityKWh: 60, ChargerID: "c2"}} {
		saved, err := a.SaveCar(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.PushCarState(saved.ID, CarState{SOC: ptr(40.0)}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return a, y
}

// planFor stores a plan whose running half hour charges car now (0 = none)
// and whose later half hours charge the later cars.
func planFor(t *testing.T, a *App, now int, later ...int) {
	t.Helper()
	set, err := a.Planner.Store().Settings()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().In(a.Location).Truncate(30 * time.Minute)
	const n = 48
	doc := &planner.Doc{CreatedAt: start, SOC: 50, SOCKnown: true, Start: start, End: start.Add(n * 30 * time.Minute),
		Settings: set, Modes: make([]planner.Mode, n), Rates: make([]float64, n), Stops: make([]float64, n)}
	for i := range n {
		s := planner.Slot{Start: start.Add(time.Duration(i) * 30 * time.Minute), Hours: 0.5, Buy: 1, Load: 1}
		s.End = s.Start.Add(30 * time.Minute)
		car := 0
		if i == 0 {
			car = now
		} else if i >= 10 && i-10 < len(later) {
			car = later[i-10]
		}
		if car != 0 {
			s.CarKW, s.CarID, s.CarDraw = 11, car, 11
		}
		doc.Slots = append(doc.Slots, s)
	}
	if err := a.Planner.Store().SavePlanDoc(doc); err != nil {
		t.Fatal(err)
	}
}

func check(a *App) { a.carCheck(context.Background(), time.Now().In(a.Location)) }

func expect(t *testing.T, y *yard, want, when string) {
	t.Helper()
	if got := y.took(); got != want {
		t.Fatalf("%s: commands %q, want %q", when, got, want)
	}
}

func TestOnlyThePlansCarIsStarted(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, red, blue)
	check(a)
	expect(t, y, "c2 resume", "red's window")
	check(a)
	check(a)
	expect(t, y, "", "it is charging")
}

func TestTheNextCarStartsWhenTheWindowMoves(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, red, blue)
	check(a)
	y.took()
	planFor(t, a, blue)
	check(a)
	expect(t, y, "c2 pause", "red's window is over")
	check(a)
	expect(t, y, "c1 resume", "blue's turn")
}

func TestASecondCarThatStartsByItselfIsPaused(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, blue, red)
	check(a)
	y.took()
	y.set("c2", charger.ModeCharging, false)
	check(a)
	expect(t, y, "c2 pause", "red started beside blue")
}

// Two cars charging with no session of the app's (a restart): one stays.
func TestOneOfTwoSelfStartedChargesStays(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, red, blue)
	y.set("c1", charger.ModeCharging, false)
	y.set("c2", charger.ModeCharging, false)
	check(a)
	expect(t, y, "c1 pause", "the plan's car stays")
	check(a)
	expect(t, y, "", "settled")
}

// A guest on a charger without a car is never commanded, and blocks the
// others while it charges.
func TestAChargerWithoutACarIsLeftAloneAndBlocks(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, blue)
	y.set("c3", charger.ModeCharging, false)
	check(a)
	check(a)
	expect(t, y, "", "the guest charges")
	err := a.CarCharge(context.Background(), "start", "c1")
	if err == nil || !strings.Contains(err.Error(), "Guest") {
		t.Fatalf("start beside the guest: %v, want a refusal naming it", err)
	}
	expect(t, y, "", "the button refused")
	y.set("c3", charger.ModeFinished, false)
	check(a)
	expect(t, y, "c1 resume", "the guest is done")
}

func TestStartButtonSwitchesCars(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, blue)
	check(a)
	check(a) // sees it charging
	y.took()
	if err := a.CarCharge(context.Background(), "start", "c2"); err != nil {
		t.Fatal(err)
	}
	expect(t, y, "c1 pause, c2 resume", "start on the waiting car")
	check(a)
	check(a)
	expect(t, y, "", "the manual charge keeps going and blue stays paused")
}

func TestStopButtonHoldsForTheWindow(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, blue)
	check(a)
	check(a)
	y.took()
	if err := a.CarCharge(context.Background(), "stop", ""); err != nil {
		t.Fatal(err)
	}
	expect(t, y, "c1 pause", "stop")
	check(a)
	check(a)
	expect(t, y, "", "stopped for the rest of its window")
}

func TestNowModeChargesOneAfterTheOther(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, 0)
	saveCarMode(t, a, "now")
	check(a)
	expect(t, y, "c1 resume", "the first car")
	check(a)
	expect(t, y, "", "one at a time")
	y.set("c1", charger.ModeFinished, false) // full
	check(a)
	check(a)
	expect(t, y, "c2 resume", "the second car")
}

func TestReadOnlySendsNoCommandToAnyCharger(t *testing.T) {
	a, y := yardApp(t)
	a.ReadOnly = true
	planFor(t, a, blue)
	y.set("c2", charger.ModeCharging, false)
	check(a)
	check(a)
	expect(t, y, "", "read-only")
}

func inputOf(a *App, id int) (planner.CarInput, bool) {
	for _, in := range a.carPlanInputs() {
		if in.ID == id {
			return in, true
		}
	}
	return planner.CarInput{}, false
}

func TestEachCarHasItsOwnPlanInput(t *testing.T) {
	a, y := yardApp(t)
	y.set("c2", charger.ModeDisconnected, false)
	check(a)
	if in, ok := inputOf(a, blue); !ok || !in.Plugged || !in.SOCKnown || in.SOC != 40 || in.CapacityKWh != 60 || in.Name != "Blue" || in.Assumed {
		t.Fatalf("blue %+v", in)
	}
	if in, ok := inputOf(a, red); !ok || in.Plugged {
		t.Fatalf("red is unplugged: %+v", in)
	}
	// A job in another process reads what the web server stored.
	job := &App{DB: a.DB, Planner: a.Planner, Location: a.Location, Chargers: &yard{}}
	if in, ok := inputOf(job, blue); !ok || !in.Plugged {
		t.Fatalf("the job's blue %+v", in)
	}
}

// A car that never reports is assumed empty; once it has stopped by itself, or
// had its window, it is not started again until it is unplugged.
func TestACarThatNeverReports(t *testing.T) {
	a, y := yardApp(t)
	if _, err := a.DB.Exec(`UPDATE cars SET soc = NULL, soc_at = NULL, seen_at = NULL WHERE id = $1`, red); err != nil {
		t.Fatal(err)
	}
	check(a)
	if in, _ := inputOf(a, red); !in.Plugged || !in.Assumed || !in.SOCKnown || in.SOC != 0 || in.TargetSOC != 80 {
		t.Fatalf("assumed empty: %+v", in)
	}
	planFor(t, a, red)
	check(a)
	expect(t, y, "c2 resume", "its window")
	planFor(t, a, 0)
	check(a)
	expect(t, y, "c2 pause", "its window is over")
	if in, _ := inputOf(a, red); in.Plugged {
		t.Fatalf("planned again after its window: %+v", in)
	}
	y.set("c2", charger.ModeDisconnected, false)
	check(a)
	y.set("c2", charger.ModeRequesting, false)
	check(a)
	if in, _ := inputOf(a, red); !in.Plugged {
		t.Fatalf("plugged in again: %+v", in)
	}
	// Full: it stops by itself.
	y.set("c2", charger.ModeFinished, false)
	check(a)
	if in, _ := inputOf(a, red); in.Plugged {
		t.Fatalf("a full car is planned: %+v", in)
	}
}

// The fuse limit counts every car that is charging, here and in the jobs.
func TestCarDrawCountsEveryChargingCar(t *testing.T) {
	a, y := yardApp(t)
	a.ReadOnly = true // so the second car is not paused
	if _, err := a.DB.Exec(`UPDATE cars SET max_kw = 7 WHERE id = $1`, red); err != nil {
		t.Fatal(err)
	}
	y.set("c1", charger.ModeCharging, false)
	y.set("c2", charger.ModeCharging, false)
	check(a)
	set := a.settings()
	if got := a.carDrawKW(set); got != 18 {
		t.Fatalf("draw %v kW, want 11 + 7", got)
	}
	job := &App{DB: a.DB, Planner: a.Planner, Location: a.Location}
	a.ReadOnly = false
	a.carHeartbeat(time.Now())
	if got := job.carDrawKW(set); got != 18 {
		t.Fatalf("the job's draw %v kW, want 18", got)
	}
}

func TestTwoCarsCannotShareACharger(t *testing.T) {
	a, _ := yardApp(t)
	_, err := a.SaveCar(Car{Name: "Green", CapacityKWh: 40, ChargerID: "c1"})
	if err == nil || !strings.Contains(err.Error(), "charger") {
		t.Fatalf("got %v", err)
	}
}

// The status describes the car that is charging, else the default car.
func TestCarStatusListsTheCars(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, red)
	check(a)
	check(a)
	y.took()
	st := a.CarStatus()
	if len(st.Cars) != 2 || st.Cars[0].Name != "Blue" || st.Cars[1].Name != "Red" || st.Cars[1].OperatingMode != charger.ModeCharging {
		t.Fatalf("cars %+v", st.Cars)
	}
	if st.Mercedes.Name != "Red" {
		t.Fatalf("described car %q, want the charging one", st.Mercedes.Name)
	}
}

// The first car was just started and doesn't report charging yet: starting the
// second still pauses it first.
func TestStartButtonRightAfterAnotherCarWasStarted(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, blue)
	check(a) // starts blue; the app still has the reading from before
	y.took()
	if err := a.CarCharge(context.Background(), "start", "c2"); err != nil {
		t.Fatal(err)
	}
	expect(t, y, "c1 pause, c2 resume", "start on red")
}

// slow is a yard whose commands to one charger wait until the test lets them
// through.
type slow struct {
	*yard
	id          string
	started, ok chan struct{}
}

func (s slow) Command(ctx context.Context, id, action string) error {
	if id == s.id && action == charger.Resume {
		close(s.started)
		<-s.ok
	}
	return s.yard.Command(ctx, id, action)
}

// A check that runs while the start button's commands are under way must not
// start the car the button just paused.
func TestStartButtonDoesNotRaceTheCarLoop(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, blue)
	check(a)
	check(a)
	y.took()
	s := slow{yard: y, id: "c2", started: make(chan struct{}), ok: make(chan struct{})}
	a.Chargers = s
	done := make(chan error)
	go func() { done <- a.CarCharge(context.Background(), "start", "c2") }()
	<-s.started
	checked := make(chan struct{})
	go func() { defer close(checked); check(a) }()
	time.Sleep(100 * time.Millisecond)
	close(s.ok)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-checked
	expect(t, y, "c1 pause, c2 resume", "start with a check in between")
}

// deaf accepts commands without the chargers changing, like a car that has not
// started drawing yet.
type deaf struct{ *yard }

func (d deaf) Command(_ context.Context, id, action string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cmds = append(d.cmds, id+" "+action)
	return nil
}

func checkAt(a *App, after time.Duration) {
	a.carCheck(context.Background(), time.Now().Add(after).In(a.Location))
}

// A car that was started but never draws (full, or on its own timer) gives up
// its turn after a few minutes instead of blocking the other for good.
func TestACarThatNeverDrawsDoesNotBlockTheOther(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, 0)
	saveCarMode(t, a, "now")
	check(a)
	expect(t, y, "c1 resume", "blue first")
	y.set("c1", charger.ModeFinished, false) // it was full
	check(a)
	expect(t, y, "", "give it a moment")
	checkAt(a, startGrace+time.Second)
	expect(t, y, "c1 pause, c2 resume", "blue gives up its turn")
	checkAt(a, startGrace+2*time.Second)
	expect(t, y, "", "red keeps it")
}

// The window moves on before the first car reports charging: it is paused, not
// forgotten, before the next one starts.
func TestAnUnconfirmedStartIsPausedBeforeTheNext(t *testing.T) {
	a, y := yardApp(t)
	a.Chargers = deaf{y}
	planFor(t, a, blue)
	check(a)
	expect(t, y, "c1 resume", "blue")
	planFor(t, a, red)
	check(a)
	expect(t, y, "c1 pause", "blue is paused first, red not yet started")
	check(a)
	expect(t, y, "c2 resume", "then red")
}

func TestLaterModePausesACarThatDoesNotReportChargingYet(t *testing.T) {
	a, y := yardApp(t)
	a.Chargers = deaf{y}
	planFor(t, a, blue)
	check(a)
	y.took()
	if err := a.CarSetMode(context.Background(), "later"); err != nil {
		t.Fatal(err)
	}
	if got := y.took(); !strings.Contains(got, "c1 pause") {
		t.Fatalf("commands %q, want blue paused", got)
	}
}

// Only the app's own charge counts as running for the plan: a car that started
// by itself is still planned into the cheap hours.
func TestASelfStartedChargeIsNotRunningForThePlan(t *testing.T) {
	a, y := yardApp(t)
	a.ReadOnly = true
	y.set("c1", charger.ModeCharging, false)
	check(a)
	if in, _ := inputOf(a, blue); in.Charging {
		t.Fatalf("a self-started charge counts as running: %+v", in)
	}
	a.ReadOnly = false
	planFor(t, a, blue)
	check(a) // adopted
	if in, _ := inputOf(a, blue); !in.Charging {
		t.Fatalf("the app's own charge: %+v", in)
	}
	job := &App{DB: a.DB, Planner: a.Planner, Location: a.Location, Chargers: &yard{}}
	if in, _ := inputOf(job, blue); !in.Charging {
		t.Fatalf("the job's view: %+v", in)
	}
}

// A car that stopped reporting keeps its planned charging in a new plan.
func TestAStaleCarKeepsItsPlannedCharging(t *testing.T) {
	a, _ := yardApp(t)
	check(a)
	if _, err := a.DB.Exec(`UPDATE cars SET seen_at = $1 WHERE id = $2`, time.Now().Add(-time.Hour).UnixMilli(), blue); err != nil {
		t.Fatal(err)
	}
	planFor(t, a, 0)
	if in, _ := inputOf(a, blue); in.SOCKnown {
		t.Fatalf("stale and not planned: %+v", in)
	}
	planFor(t, a, 0, blue)
	if in, _ := inputOf(a, blue); !in.SOCKnown || in.SOC != 40 {
		t.Fatalf("stale with planned charging: %+v", in)
	}
}

// With a planner that really replans: a car that never reports is not given a
// new window as soon as its own ends.
func TestANeverReportingCarsWindowEnds(t *testing.T) {
	a, y := yardApp(t)
	ps := a.Planner.Store()
	a.Planner = planner.NewService(planner.Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: flatPrices}, ps)
	if _, err := a.DB.Exec(`UPDATE cars SET soc = NULL, soc_at = NULL, seen_at = NULL WHERE id = $1`, red); err != nil {
		t.Fatal(err)
	}
	y.set("c1", charger.ModeDisconnected, false)
	planFor(t, a, red)
	check(a)
	check(a)
	y.took()
	planFor(t, a, 0)
	check(a)
	expect(t, y, "c2 pause", "its window is over")
	check(a)
	expect(t, y, "", "and it stays over")
}

// A database hiccup must not drop into single-car control, which would command
// any charger.
func TestAssignmentsSurviveADatabaseError(t *testing.T) {
	a, _ := yardApp(t)
	if n := len(a.assignedCars()); n != 2 {
		t.Fatalf("%d assigned", n)
	}
	if _, err := a.DB.Exec(`ALTER TABLE cars RENAME TO cars_gone`); err != nil {
		t.Fatal(err)
	}
	if n := len(a.assignedCars()); n != 2 {
		t.Fatalf("%d assigned during the error, want the last known 2", n)
	}
}

// restart forgets what the process knew, like a new web server, and restores
// what the previous one stored.
func restart(a *App) {
	a.Car = carState{loop: true}
	a.restoreCar(true)
}

func TestARestartKeepsAStartButtonCharge(t *testing.T) {
	a, y := yardApp(t)
	planFor(t, a, 0, red)
	check(a)
	if err := a.CarCharge(context.Background(), "start", "c1"); err != nil {
		t.Fatal(err)
	}
	check(a)
	y.took()
	restart(a)
	check(a)
	check(a)
	expect(t, y, "", "the manual charge goes on after the restart")
}

// With a single car nothing is restored: as before several cars.
func TestARestartRestoresNoSessionForASingleCar(t *testing.T) {
	a, _ := yardApp(t)
	check(a)
	if err := a.CarCharge(context.Background(), "start", "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(`UPDATE cars SET charger_id = ''`); err != nil {
		t.Fatal(err)
	}
	restart(a)
	if a.Car.session != "" {
		t.Fatalf("restored session %q", a.Car.session)
	}
}

// refusing rejects pauses while a car is not drawing, as Zaptec does.
type refusing struct{ *yard }

func (r refusing) Command(ctx context.Context, id, action string) error {
	r.mu.Lock()
	drawing := false
	for _, c := range r.cs {
		drawing = drawing || c.ID == id && c.Charging()
	}
	if !drawing {
		// Accepted resumes change nothing yet, pauses are rejected.
		r.cmds = append(r.cmds, id+" "+action)
		r.mu.Unlock()
		if action == charger.Pause {
			return charger.ErrNoOp
		}
		return nil
	}
	r.mu.Unlock()
	return r.yard.Command(ctx, id, action)
}

// "Later" right after a start, with the pause rejected: no other car may start,
// and the first is paused as soon as it draws.
func TestARejectedPauseKeepsTheOtherCarWaiting(t *testing.T) {
	a, y := yardApp(t)
	a.Chargers = refusing{y}
	planFor(t, a, blue)
	check(a)
	y.took()
	if err := a.CarSetMode(context.Background(), "later"); err != nil {
		t.Fatal(err)
	}
	planFor(t, a, red)
	check(a)
	if got := y.took(); strings.Contains(got, "c2 resume") {
		t.Fatalf("commands %q: red started beside blue", got)
	}
	y.set("c1", charger.ModeCharging, false)
	check(a)
	if got := y.took(); !strings.Contains(got, "c1 pause") {
		t.Fatalf("commands %q, want blue paused once it draws", got)
	}
}
