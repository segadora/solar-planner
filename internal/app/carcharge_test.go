package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
	"solar-planner/internal/zaptec"
)

// chargeServer is a controllable Zaptec cloud: the test sets the charger's
// operating mode and paused flag, and the server records every command. The
// mode flips the way the real charger does when a command lands.
type chargeServer struct {
	mu      sync.Mutex
	mode    int
	paused  bool
	noPause bool // the charger does not report FinalStopActive (older firmware)
	cmds    []string
	// flipAfter > 0: the charger list answers the old mode this many more
	// times before switching to flipTo, like Zaptec settling after a command.
	flipAfter, flipTo int
	lists             int
}

func (s *chargeServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
		case r.URL.Path == "/api/constants":
			_, _ = w.Write([]byte(`{"ObservationIds":{"TotalChargePower":402,"FinalStopActive":403}}`))
		case strings.HasSuffix(r.URL.Path, "/state"):
			s.mu.Lock()
			p := "0"
			if s.paused {
				p = "1"
			}
			noPause := s.noPause
			s.mu.Unlock()
			if noPause {
				_, _ = w.Write([]byte(`[{"StateId":402,"Value":"6600"}]`))
				return
			}
			_, _ = fmt.Fprintf(w, `[{"StateId":402,"Value":"6600"},{"StateId":403,"Value":"%s"}]`, p)
		case strings.HasSuffix(r.URL.Path, "/api/chargers"):
			s.mu.Lock()
			defer s.mu.Unlock()
			s.lists++
			if s.flipAfter > 0 && s.lists > s.flipAfter {
				s.mode, s.flipAfter = s.flipTo, 0
			}
			_, _ = fmt.Fprintf(w, `{"pages":1,"data":[{"id":"c1","name":"Lader","operatingMode":%d,"isOnline":true}]}`, s.mode)
		case strings.Contains(r.URL.Path, "/sendCommand/"),
			strings.HasSuffix(r.URL.Path, "/authorizecharge"):
			s.mu.Lock()
			defer s.mu.Unlock()
			cmd := strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/"):], "/")
			if cmd == "authorizecharge" { // approve: charging starts
				cmd, s.mode = "approve", zaptec.ModeCharging
			}
			s.cmds = append(s.cmds, cmd)
			switch cmd {
			case "506": // pause: charging stops, the pause flag goes on
				s.mode, s.paused = zaptec.ModeFinished, true
			case "507": // resume: charging starts, the pause flag goes off
				s.mode, s.paused = zaptec.ModeCharging, false
			}
			_, _ = w.Write([]byte(`{"Code":200}`))
		default:
			w.WriteHeader(404)
		}
	}
}

func (s *chargeServer) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

// chargeApp is an App with a controlled charger, a car that has reported and car
// charging in the plan enabled (60 kWh, 11 kW) and a car that reports an
// 80 % charge limit. The car's SOC starts unknown; setSOC sets it.
func chargeApp(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	clearOfHalfHour(t) // its tests plan the current half hour
	a := integZaptecApp(t, srv)
	st := planner.DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW = 60, 11
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	carMu.Lock()
	a.Car.MaxSOC, a.Car.carSeen = 80, true
	carMu.Unlock()
	return a
}

func setSOC(a *App, v float64) {
	carMu.Lock()
	a.Car.SOC = &v
	carMu.Unlock()
}

func session(a *App) (string, bool) {
	carMu.Lock()
	defer carMu.Unlock()
	return a.Car.session, a.Car.manual
}

// storePlan saves a plan doc covering now; want says whether the current
// half hour charges the car. Every plan charges the car later (slot 10), so
// the plan has car charging ahead.
func storePlan(a *App, now time.Time, want bool) {
	storePlanSlots(a, now, want, true)
}

func storePlanSlots(a *App, now time.Time, want, later bool) {
	set, _ := a.Planner.Store().Settings()
	n := 48
	slots := make([]planner.Slot, n)
	modes := make([]planner.Mode, n)
	rates, stops := make([]float64, n), make([]float64, n)
	for i := range slots {
		slots[i] = planner.Slot{
			Start: now.Truncate(30 * time.Minute).Add(time.Duration(i) * 30 * time.Minute),
			End:   now.Truncate(30 * time.Minute).Add(time.Duration(i+1) * 30 * time.Minute),
			Hours: 0.5, Buy: 1, PV: 0, Load: 1,
		}
		if i == 0 && want || i == 10 && later {
			slots[i].CarKW, slots[i].Hold = 11, true
			stops[i] = planner.HoldStop
		}
		modes[i] = planner.LoadFirst
	}
	doc := &planner.Doc{CreatedAt: now, SOC: 50, SOCKnown: true, Start: slots[0].Start,
		End: slots[n-1].End, Settings: set, Slots: slots, Modes: modes, Rates: rates, Stops: stops}
	if err := a.Planner.Store().SavePlanDoc(doc); err != nil {
		panic(err)
	}
}

func TestCarChargeControlPausesAnOrganicChargeThePlanCoversLater(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeCharging}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlan(a, time.Now().In(a.Location), false) // car charging later, not now

	a.carCheck(context.Background(), time.Now().In(a.Location))
	cmds := srvState.commands()
	if len(cmds) != 1 || cmds[0] != "506" {
		t.Fatalf("commands = %v, want one pause", cmds)
	}
	if id, _ := session(a); id != "" {
		t.Error("organic charge adopted as the app's own")
	}
}

// The app never pauses a charge it has no plan to resume: not without a
// known SOC, not when the plan has no car charging ahead, not at the target,
// and not on a charger that cannot report its pause flag.
func TestCarChargeControlLeavesAnOrganicChargeItCannotPlan(t *testing.T) {
	cases := map[string]struct {
		soc     *float64
		later   bool
		noPause bool
	}{
		"soc unknown":     {soc: nil, later: true},
		"nothing planned": {soc: ptr(50.0), later: false},
		"at the target":   {soc: ptr(85.0), later: true},
		"no pause flag":   {soc: ptr(50.0), later: true, noPause: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srvState := &chargeServer{mode: zaptec.ModeCharging, noPause: tc.noPause}
			srv := httptest.NewServer(srvState.handler())
			defer srv.Close()
			a := chargeApp(t, srv)
			if tc.soc != nil {
				setSOC(a, *tc.soc)
			}
			storePlanSlots(a, time.Now().In(a.Location), false, tc.later)
			a.carCheck(context.Background(), time.Now().In(a.Location))
			for _, c := range srvState.commands() {
				if c == "506" {
					t.Fatalf("paused a charge the plan cannot resume (commands %v)", srvState.commands())
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestCarChargeControlResumesInAPlanSlot(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlan(a, time.Now().In(a.Location), true) // this half hour charges the car

	a.carCheck(context.Background(), time.Now().In(a.Location))
	cmds := srvState.commands()
	if len(cmds) != 1 || cmds[0] != "507" {
		t.Fatalf("commands = %v, want one resume", cmds)
	}
	carMu.Lock()
	id, planKW := a.Car.session, a.Car.planKW
	carMu.Unlock()
	if id != "c1" {
		t.Errorf("session = %q, want the app's charge on c1", id)
	}
	if planKW <= 0 {
		t.Error("planKW not recorded for the UI")
	}
	// The next poll sees the charge running: still the app's, not paused.
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if got := srvState.commands(); len(got) != 1 {
		t.Fatalf("commands = %v, want only the resume", got)
	}
}

// Regression (night of 5–6 Dec): the car was plugged in at 23:30 and the
// charger sat in "connected, waiting" — a charge request waiting for
// approval, not paused — through the whole planned window. The plan only
// knew Resume, which needs a paused charger, so it never started. A freshly
// plugged-in car must be approved when its plan slot comes.
func TestCarChargeControlApprovesAPluggedInCarInAPlanSlot(t *testing.T) {
	for name, noPause := range map[string]bool{"pause flag off": false, "no pause flag": true} {
		t.Run(name, func(t *testing.T) {
			srvState := &chargeServer{mode: zaptec.ModeRequesting, noPause: noPause}
			srv := httptest.NewServer(srvState.handler())
			defer srv.Close()
			a := chargeApp(t, srv)
			setSOC(a, 34)
			now := time.Now().In(a.Location)

			// Plugged in before the window: the car waits for the plan.
			storePlan(a, now, false)
			a.carCheck(context.Background(), now)
			if cmds := srvState.commands(); len(cmds) != 0 {
				t.Fatalf("commands before the plan window = %v, want none", cmds)
			}

			// The window comes: the waiting charge request is approved.
			storePlan(a, now, true)
			a.carCheck(context.Background(), now)
			if cmds := srvState.commands(); len(cmds) != 1 || cmds[0] != "approve" {
				t.Fatalf("commands = %v, want one approve", cmds)
			}
			if id, manual := session(a); id != "c1" || manual {
				t.Fatalf("session = %q manual=%v, want the plan's charge on c1", id, manual)
			}
			// The next poll sees it charging: no more commands, still the app's.
			a.carCheck(context.Background(), now)
			if cmds := srvState.commands(); len(cmds) != 1 {
				t.Fatalf("commands = %v, want only the approve", cmds)
			}
			if id, _ := session(a); id != "c1" {
				t.Fatal("the approved charge was not kept as the app's session")
			}
		})
	}
}

// A car that finished by itself (connected, finished, not paused) has no
// charge request to approve and nothing to resume: the plan leaves it alone.
func TestCarChargeControlLeavesAFinishedCar(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlan(a, time.Now().In(a.Location), true)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if cmds := srvState.commands(); len(cmds) != 0 {
		t.Fatalf("commands = %v, want none for a finished car", cmds)
	}
}

func TestCanStart(t *testing.T) {
	cases := []struct {
		name   string
		ch     charger.Charger
		starts bool
	}{
		{"plugged in, waiting", charger.Charger{OperatingMode: charger.ModeRequesting, Paused: ptr(false)}, true},
		{"plugged in, no pause flag", charger.Charger{OperatingMode: charger.ModeRequesting}, true},
		{"paused by the app", charger.Charger{OperatingMode: charger.ModeFinished, Paused: ptr(true)}, true},
		{"paused while requesting", charger.Charger{OperatingMode: charger.ModeRequesting, Paused: ptr(true)}, true},
		{"finished by itself", charger.Charger{OperatingMode: charger.ModeFinished, Paused: ptr(false)}, false},
		{"finished, no pause flag", charger.Charger{OperatingMode: charger.ModeFinished}, false},
	}
	for _, tc := range cases {
		if got := canStart(tc.ch); got != tc.starts {
			t.Errorf("%s: canStart = %v, want %v", tc.name, got, tc.starts)
		}
	}
}

func TestCarChargeControlStopsAtTheTarget(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeCharging}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 70)
	storePlan(a, time.Now().In(a.Location), true)
	now := time.Now().In(a.Location)
	a.carCheck(context.Background(), now.Add(-time.Minute))
	if id, _ := session(a); id != "c1" {
		t.Fatalf("the charge inside the plan window was not adopted (session %q)", id)
	}
	// The car reaches the target: the charge keeps running until the car
	// stops by itself.
	setSOC(a, 85)
	a.carCheck(context.Background(), now)
	if cmds := srvState.commands(); len(cmds) != 0 {
		t.Fatalf("commands = %v, want none: a running charge is not stopped for its SOC", cmds)
	}
	if id, _ := session(a); id != "c1" {
		t.Error("the app's charge was dropped at the target")
	}
}

// The charge limit set in the Mercedes app is the target for the plan and
// the UI.
func TestCarChargeControlChargesToTheCarsOwnLimit(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeCharging}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	a.Car.loop = true // the web server: plans from its own car state
	carMu.Lock()
	a.Car.MaxSOC = 90
	carMu.Unlock()
	setSOC(a, 70)
	storePlan(a, time.Now().In(a.Location), true)
	now := time.Now().In(a.Location)
	a.carCheck(context.Background(), now.Add(-time.Minute))
	setSOC(a, 80)
	a.carCheck(context.Background(), now)
	if cmds := srvState.commands(); len(cmds) != 0 {
		t.Fatalf("commands = %v at 80 %%, want none below the car's 90 %%", cmds)
	}
	if got := a.carPlanInput().TargetSOC; got != 90 {
		t.Errorf("plan input target = %v, want the car's 90", got)
	}
	if got := a.CarStatus().TargetSOC; got != 90 {
		t.Errorf("status target = %v, want the car's 90", got)
	}
}

// A car that reports no charge limit, or one below 80 %, is planned to 80 %:
// plugging it in still replans (the 18:21 plug-in on 30 Nov had no limit
// from Mercedes and got no plan).
func TestCarTargetIsAtLeast80(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	for _, limit := range []float64{0, 60} {
		a := chargeApp(t, srv)
		a.Car.loop = true // the web server: plans from its own car state
		a.Planner = planner.NewService(planner.Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: flatPrices}, a.Planner.Store())
		carMu.Lock()
		a.Car.MaxSOC = limit
		carMu.Unlock()
		setSOC(a, 63)
		if got := a.carPlanInput().TargetSOC; got != 80 {
			t.Errorf("limit %v: plan input target = %v, want 80", limit, got)
		}
		if got := a.CarStatus().TargetSOC; got != 80 {
			t.Errorf("limit %v: status target = %v, want 80", limit, got)
		}
		now := time.Now().In(a.Location)
		storePlanSlots(a, now, false, false) // made before the car was plugged in
		a.carCheck(context.Background(), now)
		if _, ahead := a.carPlanView(now); !ahead {
			t.Errorf("limit %v: no car charging planned after plug-in", limit)
		}
	}
}

func TestCarChargeButton(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlanSlots(a, time.Now().In(a.Location), false, false)
	a.carCheck(context.Background(), time.Now().In(a.Location))

	// Start: a paused, connected charger is resumed and marked manual.
	if err := a.CarCharge(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	if id, manual := session(a); id != "c1" || !manual {
		t.Fatal("the start button did not mark a manual session")
	}
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if id, manual := session(a); id != "c1" || !manual {
		t.Fatal("the next poll ended the manual session")
	}
	if d := a.carAdjust(DesiredMode{Mode: planner.LoadFirst, Source: "plan"}, a.settings()); d.Mode != planner.BatteryFirst || !d.Hold {
		t.Fatalf("carAdjust with a started charge = %+v, want Battery first hold", d)
	}
	// Stop: the charging car is paused again.
	if err := a.CarCharge(context.Background(), "stop"); err != nil {
		t.Fatal(err)
	}
	if id, manual := session(a); id != "" || manual {
		t.Fatal("the stop button did not clear the session")
	}
	// Unknown action, and starting with nothing connected.
	if err := a.CarCharge(context.Background(), "restart"); err == nil {
		t.Fatal("unknown action accepted")
	}
}

// After a command the app reads the charger again until the change shows,
// then stops: the flow chart must not wait for the next regular poll.
// Start on a charger waiting for approval (the car plugged in, requesting
// to charge, not paused): resuming is rejected there, so the start button
// approves the charge request instead.
func TestCarChargeButtonApprovesAPendingCharge(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeRequesting}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlanSlots(a, time.Now().In(a.Location), false, false)
	a.carCheck(context.Background(), time.Now().In(a.Location))

	if err := a.CarCharge(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	if cmds := srvState.commands(); len(cmds) != 1 || cmds[0] != "approve" {
		t.Fatalf("commands = %v, want one approve", cmds)
	}
	if id, manual := session(a); id != "c1" || !manual {
		t.Fatal("the approved charge was not marked as the app's manual session")
	}
	// The next poll sees the charge running and keeps the session.
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if id, manual := session(a); id != "c1" || !manual {
		t.Fatal("the next poll ended the manual session")
	}
}

// The stop button holds for the rest of the planned window: the next poll
// must not resume the car the user just stopped.
func TestCarStopButtonSticksInAPlanWindow(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlan(a, time.Now().In(a.Location), true)
	a.carCheck(context.Background(), time.Now().In(a.Location)) // the plan resumes it
	a.carCheck(context.Background(), time.Now().In(a.Location)) // and sees it charge
	if err := a.CarCharge(context.Background(), "stop"); err != nil {
		t.Fatal(err)
	}
	n := len(srvState.commands())
	for i := 0; i < 3; i++ {
		a.carCheck(context.Background(), time.Now().In(a.Location))
	}
	if got := srvState.commands()[n:]; len(got) != 0 {
		t.Fatalf("commands after the stop button = %v, want none", got)
	}
}

// Started at or above the target, the start button charges past it until
// stopped ("just this once").
func TestCarStartButtonAboveTheTarget(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 85)
	storePlanSlots(a, time.Now().In(a.Location), false, false)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if err := a.CarCharge(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	setSOC(a, 90)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if got := srvState.commands(); len(got) != 1 || got[0] != "507" {
		t.Fatalf("commands = %v, want only the start", got)
	}
}

// Started below the target, a manual session does not stop there either:
// it runs until the car stops by itself.
func TestCarStartButtonRunsPastTheTarget(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlanSlots(a, time.Now().In(a.Location), false, false)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if err := a.CarCharge(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	setSOC(a, 95)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if got := srvState.commands(); len(got) != 1 || got[0] != "507" {
		t.Fatalf("commands = %v, want only the start", got)
	}
	if id, manual := session(a); id != "c1" || !manual {
		t.Fatalf("session = %q manual=%v, want the manual charge still running", id, manual)
	}
}

// A charging car still counts as plugged in for the plan: a replan during
// the app's own charge keeps planning the rest of it.
func TestCarPlanInputCountsACharge(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeCharging}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	a.Car.loop = true // the web server: plans from its own car state
	setSOC(a, 60)
	storePlan(a, time.Now().In(a.Location), true)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	ci := a.carPlanInput()
	if !ci.Plugged || !ci.SOCKnown || ci.SOC != 60 {
		t.Fatalf("car plan input = %+v, want the charging car with its SOC", ci)
	}
}

// Plugging in a car that needs charging replans at once when the stored plan
// has no car charging, instead of waiting for the next day's plan run; and a
// plan that still charges a car that no longer needs it is replanned too.
func TestCarReplanFollowsThePlug(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	a.Car.loop = true // the web server: plans from its own car state
	ps := a.Planner.Store()
	a.Planner = planner.NewService(planner.Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: flatPrices}, ps)
	setSOC(a, 50)
	storePlanSlots(a, time.Now().In(a.Location), false, false) // made before the car was plugged in

	a.carCheck(context.Background(), time.Now().In(a.Location))
	if _, ahead := a.carPlanView(time.Now()); !ahead {
		t.Fatal("no car charging planned after the car was plugged in")
	}
	// The car is full: the car charging is planned away again.
	setSOC(a, 80)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if _, ahead := a.carPlanView(time.Now()); ahead {
		t.Fatal("the plan still charges a full car")
	}
}

// A web server that just started knows the car is plugged in before it has
// read its SOC. It waits for the SOC instead of planning the car away; an
// unplugged car is still planned away.
func TestCarReplanWaitsForTheSOC(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeRequesting}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	a.Car.loop = true // the web server: plans from its own car state
	ps := a.Planner.Store()
	a.Planner = planner.NewService(planner.Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: flatPrices}, ps)
	storePlan(a, time.Now().In(a.Location), false) // car charging later, SOC not read yet

	a.carCheck(context.Background(), time.Now().In(a.Location))
	if _, ahead := a.carPlanView(time.Now()); !ahead {
		t.Fatal("the car charging was planned away before the SOC was read")
	}
	events, err := a.Events.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if strings.Contains(e.Detail, "no longer needs it") {
			t.Errorf("replanned before the SOC was read: %s", e.Detail)
		}
	}

	srvState.mu.Lock()
	srvState.mode = zaptec.ModeDisconnected
	srvState.mu.Unlock()
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if _, ahead := a.carPlanView(time.Now()); ahead {
		t.Fatal("the plan still charges an unplugged car")
	}
}

func flatPrices(from, to time.Time) ([]prices.Price, error) {
	var out []prices.Price
	for t0 := from.Truncate(30 * time.Minute); t0.Before(to); t0 = t0.Add(30 * time.Minute) {
		out = append(out, prices.Price{Start: t0, End: t0.Add(30 * time.Minute), Spot: 0.5, Total: 1})
	}
	return out, nil
}

// saveCarMode writes the charging mode straight into the planner settings,
// like CarSetMode does, without touching the charger.
func saveCarMode(t *testing.T, a *App, mode string) {
	t.Helper()
	st, err := a.Planner.Store().Settings()
	if err != nil {
		t.Fatal(err)
	}
	st.CarMode = mode
	if err := a.Planner.Store().SaveSettings(st); err != nil {
		t.Fatal(err)
	}
}

// Charging mode "now" overrides the plan: the plugged-in car is approved at
// once, before its plan window, and a charge the car started on its own
// keeps running instead of being paused for the plan's cheapest hours.
func TestCarChargeControlInNowMode(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeRequesting}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	now := time.Now().In(a.Location)
	storePlan(a, now, false) // the plan charges later, not now
	saveCarMode(t, a, "now")

	a.carCheck(context.Background(), now)
	if cmds := srvState.commands(); len(cmds) != 1 || cmds[0] != "approve" {
		t.Fatalf("commands = %v, want one approve outside the plan window", cmds)
	}
	if id, _ := session(a); id != "c1" {
		t.Fatal("the approved charge was not kept as the app's session")
	}
	// The next poll sees it charging and keeps it (the plan window is over
	// before the mode is switched back).
	a.carCheck(context.Background(), now)
	if cmds := srvState.commands(); len(cmds) != 1 {
		t.Fatalf("commands = %v, want only the approve", cmds)
	}
	if id, _ := session(a); id != "c1" {
		t.Error("the charge was dropped although charging mode is now")
	}
}

func TestCarSetModeNow(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeRequesting}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	storePlan(a, time.Now().In(a.Location), false)
	a.carCheck(context.Background(), time.Now().In(a.Location))
	if cmds := srvState.commands(); len(cmds) != 0 {
		t.Fatalf("commands before the switch = %v, want none", cmds)
	}

	if err := a.CarSetMode(context.Background(), "now"); err != nil {
		t.Fatal(err)
	}
	// The waiting charge request is approved at once, as a manual session.
	if cmds := srvState.commands(); len(cmds) != 1 || cmds[0] != "approve" {
		t.Fatalf("commands = %v, want one approve", cmds)
	}
	if id, manual := session(a); id != "c1" || !manual {
		t.Fatal("the charge was not marked as the app's manual session")
	}
	st, err := a.Planner.Store().Settings()
	if err != nil {
		t.Fatal(err)
	}
	if st.CarMode != "now" {
		t.Errorf("saved mode = %q, want now", st.CarMode)
	}
	if got := a.CarStatus().Mode; got != "now" {
		t.Errorf("status mode = %q, want now", got)
	}
}

// Switching to "later" pauses a charge running now, and inside a planned
// window holds the plan off for the rest of it — the car does not restart
// before the window is over, however cheap it is right now.
func TestCarSetModeLaterPausesACharge(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeCharging}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	setSOC(a, 50)
	now := time.Now().In(a.Location)
	storePlan(a, now, true) // this half hour charges the car
	a.carCheck(context.Background(), now)
	if id, _ := session(a); id != "c1" {
		t.Fatal("the charge inside the plan window was not adopted")
	}

	if err := a.CarSetMode(context.Background(), "later"); err != nil {
		t.Fatal(err)
	}
	if cmds := srvState.commands(); len(cmds) != 1 || cmds[0] != "506" {
		t.Fatalf("commands = %v, want one pause", cmds)
	}
	if id, _ := session(a); id != "" {
		t.Fatal("the session was not cleared")
	}
	st, err := a.Planner.Store().Settings()
	if err != nil {
		t.Fatal(err)
	}
	if st.CarMode != "later" {
		t.Errorf("saved mode = %q, want later", st.CarMode)
	}
	if got := a.CarStatus().Mode; got != "later" {
		t.Errorf("status mode = %q, want later", got)
	}
	// The plan is held off for the rest of its window.
	a.carCheck(context.Background(), now)
	if cmds := srvState.commands(); len(cmds) != 1 {
		t.Fatalf("commands = %v, want only the pause", cmds)
	}
}

func TestCarSetModeRejectsTheImpossible(t *testing.T) {
	srvState := &chargeServer{mode: zaptec.ModeFinished, paused: true}
	srv := httptest.NewServer(srvState.handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	if err := a.CarSetMode(context.Background(), "laterer"); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if cmds := srvState.commands(); len(cmds) != 0 {
		t.Fatalf("commands = %v, want none", cmds)
	}
	// Nothing connected: the mode is still saved.
	if err := a.CarSetMode(context.Background(), "now"); err != nil {
		t.Fatal(err)
	}
	st, err := a.Planner.Store().Settings()
	if err != nil {
		t.Fatal(err)
	}
	if st.CarMode != "now" {
		t.Errorf("saved mode = %q, want now", st.CarMode)
	}
}
