package app

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

func TestSurplusW(t *testing.T) {
	for _, c := range []struct {
		grid, bat string
		want      float64
		ok        bool
	}{
		{"-5000", "0", 5000, true},
		{"-5000", "2000", 5000, true},  // the battery charges too: still exported
		{"-5000", "-3000", 2000, true}, // 3 kW of it is sold from the battery
		{"-2000", "-3000", -1000, true},
		{"1500", "0", -1500, true},
		{"-5000", "", 0, false},
		{"", "0", 0, false},
		{"NaN", "0", 0, false},
	} {
		w, ok := surplusW(map[string]string{solar.TopicGrid: c.grid, solar.TopicBattery: c.bat})
		if w != c.want || ok != c.ok {
			t.Errorf("grid %q battery %q: %v %v, want %v %v", c.grid, c.bat, w, ok, c.want, c.ok)
		}
	}
}

func TestSurplusMeter(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var m surplusMeter
	if w, covered := m.avg(t0, t0.Add(time.Minute)); w != 0 || covered != 0 {
		t.Fatalf("empty: %v %v", w, covered)
	}
	m.add(t0, 1000)
	m.add(t0.Add(30*time.Second), 3000)
	if w, covered := m.avg(t0, t0.Add(time.Minute)); w != 2000 || covered != time.Minute {
		t.Fatalf("two halves: %v %v", w, covered)
	}
	if w, covered := m.avg(t0.Add(30*time.Second), t0.Add(time.Minute)); w != 3000 || covered != 30*time.Second {
		t.Fatalf("clipped: %v %v", w, covered)
	}
	// One reading counts for a minute, not for the whole gap.
	if _, covered := m.avg(t0, t0.Add(5*time.Minute)); covered != 90*time.Second {
		t.Fatalf("gap: %v", covered)
	}
	m.add(t0.Add(time.Hour), 1)
	if len(m.readings) != 1 {
		t.Fatalf("%d old readings kept", len(m.readings))
	}
}

// sunCharger is a charger with a speed, and what was asked of it.
type sunCharger struct {
	cs       []charger.Charger
	cmds     []string
	limitErr error
	slow     bool   // a start isn't confirmed in time
	stuck    string // the charger whose pause fails
	down     bool   // the chargers can't be read
}

func (s *sunCharger) Configured() bool { return true }
func (s *sunCharger) Chargers(context.Context) ([]charger.Charger, error) {
	if s.down {
		return nil, errors.New("the other bridge is not connected")
	}
	return slices.Clone(s.cs), nil
}
func (s *sunCharger) set(id string, mode int, paused bool) {
	for i := range s.cs {
		if s.cs[i].ID == id {
			s.cs[i].OperatingMode, s.cs[i].Paused = mode, &paused
		}
	}
}
func (s *sunCharger) Command(_ context.Context, id, action string) error {
	s.cmds = append(s.cmds, action+" "+id)
	if action == charger.Resume && s.slow {
		return errors.New("the charger accepted the start, but the car doesn't charge")
	}
	if action == charger.Pause && s.stuck == id {
		return errors.New("no answer")
	}
	if action == charger.Resume {
		s.set(id, charger.ModeCharging, false)
	} else {
		s.set(id, charger.ModeFinished, true)
	}
	return nil
}
func (s *sunCharger) SetLimit(_ context.Context, id string, amps int) error {
	s.cmds = append(s.cmds, strconv.Itoa(amps)+"A "+id)
	if s.limitErr != nil {
		return s.limitErr
	}
	for i := range s.cs {
		if s.cs[i].ID == id {
			sp := *s.cs[i].Speed
			sp.LimitA = amps
			s.cs[i].Speed = &sp
		}
	}
	return nil
}
func (s *sunCharger) take() []string {
	c := s.cmds
	s.cmds = nil
	return c
}

// sunInv is an inverter with a grid and battery power, or none that answers.
type sunInv struct {
	*fakeInv
	down bool
}

func (s *sunInv) Status() (*solar.Status, error) {
	if s.down {
		return nil, errors.New("no answer")
	}
	return s.fakeInv.Status()
}

type sunny struct {
	*App
	t   *testing.T
	ch  *sunCharger
	inv *sunInv
	now time.Time
}

func sunApp(t *testing.T) *sunny {
	t.Helper()
	a := integrationApp(t)
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.NewService(planner.Config{Location: time.UTC}, ps)
	no := false
	ch := &sunCharger{cs: []charger.Charger{{ID: "fox", IsOnline: true, OperatingMode: charger.ModeRequesting,
		Paused: &no, Speed: &charger.Speed{MinA: 6, MaxA: 16, LimitA: 13}}}}
	inv := &sunInv{fakeInv: &fakeInv{vals: map[string]string{}}}
	a.Chargers, a.inv, a.sleep, a.Car.loop = ch, inv, func(time.Duration) {}, true
	s := &sunny{App: a, t: t, ch: ch, inv: inv, now: time.Now().UTC().Truncate(time.Hour)}
	s.sun(0)
	s.run(15 * time.Second)
	if err := a.CarSetMode(t.Context(), "surplus"); err != nil {
		t.Fatal(err)
	}
	return s
}

// sun has the house export w.
func (s *sunny) sun(w int) {
	s.inv.vals[solar.TopicGrid], s.inv.vals[solar.TopicBattery] = strconv.Itoa(-w), "0"
}

// run runs the car loop's checks for the time, one every 15 s.
func (s *sunny) run(d time.Duration) {
	s.t.Helper()
	for end := s.now.Add(d); s.now.Before(end); {
		s.now = s.now.Add(15 * time.Second)
		s.carCheck(s.t.Context(), s.now)
	}
}

func (s *sunny) want(state string, cmds ...string) {
	s.t.Helper()
	if got := s.ch.take(); !slices.Equal(got, cmds) {
		s.t.Errorf("asked the charger %q, want %q", got, cmds)
	}
	st := s.CarStatus()
	if st.Mode != "surplus" || st.Surplus == nil || st.Surplus.State != state {
		s.t.Errorf("mode %q, %+v, want %s", st.Mode, st.Surplus, state)
	}
}

func TestSurplusStartsFollowsAndStops(t *testing.T) {
	s := sunApp(t)
	s.sun(4000) // under 4.14 kW
	s.run(20 * time.Minute)
	s.want("waiting")
	if st := s.CarStatus().Surplus; st.NeedW != 4140 || st.AvgW != 4000 {
		t.Errorf("status %+v", st)
	}
	s.sun(6500) // 9.4 A
	s.run(2 * time.Minute)
	s.want("charging", "7A fox", "resume fox", "9A fox") // the last minute was still mixed at the start
	if s.carActive() && s.settings().HoldsForCar() {
		t.Error("the battery is held")
	}
	s.sun(20000)
	s.run(2 * time.Minute)
	if got := s.ch.take(); len(got) == 0 || len(got) > 2 || got[len(got)-1] != "16A fox" {
		t.Errorf("more sun: %q", got)
	}
	// A short cloud: the lowest speed, no stop.
	s.sun(0)
	s.run(2 * time.Minute)
	if got := s.ch.take(); got[len(got)-1] != "6A fox" {
		t.Errorf("a cloud: %q", got)
	}
	s.sun(7000)
	s.run(5 * time.Minute)
	if got := s.ch.take(); slices.Contains(got, "pause fox") || got[len(got)-1] != "10A fox" {
		t.Errorf("after the cloud: %q", got)
	}
	s.sun(1000)
	s.run(6 * time.Minute)
	if got := s.ch.take(); got[len(got)-1] != "pause fox" {
		t.Errorf("no sun: %q", got)
	}
	s.want("waiting")
}

func TestSurplusRunsAndPausesFiveMinutes(t *testing.T) {
	s := sunApp(t)
	s.sun(9000)
	s.run(3 * time.Minute)
	s.want("waiting") // not enough readings yet
	s.run(3 * time.Minute)
	s.want("charging", "resume fox") // 13 A is set already
	s.sun(0)
	started := s.now
	for s.ch.cs[0].Charging() {
		s.run(15 * time.Second)
	}
	if d := s.now.Sub(started); d < 3*time.Minute || d > 6*time.Minute {
		t.Errorf("ran %v without sun", d)
	}
	s.ch.take()
	s.sun(16000)
	paused := s.now
	for !s.ch.cs[0].Charging() && s.now.Sub(paused) < time.Hour {
		s.run(15 * time.Second)
	}
	if d := s.now.Sub(paused); d < 5*time.Minute || d > 6*time.Minute {
		t.Errorf("paused %v", d)
	}
}

func TestSurplusNotFromTheBattery(t *testing.T) {
	s := sunApp(t)
	s.sun(8000)
	s.inv.vals[solar.TopicBattery] = "-7000"
	s.run(15 * time.Minute)
	s.want("waiting")
}

func TestSurplusWithoutReadings(t *testing.T) {
	s := sunApp(t)
	s.sun(9000)
	s.run(6 * time.Minute)
	s.want("charging", "resume fox")
	s.inv.down = true
	s.run(4 * time.Minute)
	if !s.ch.cs[0].Charging() {
		t.Fatal("stopped too early")
	}
	s.run(3 * time.Minute)
	if got := s.ch.take(); got[len(got)-1] != "pause fox" {
		t.Errorf("%q", got)
	}
	s.want("no_readings")
	s.run(time.Hour)
	s.want("no_readings")
}

func TestSurplusCarStartsByItself(t *testing.T) {
	s := sunApp(t)
	s.ch.set("fox", charger.ModeCharging, false)
	s.run(15 * time.Second)
	s.want("waiting", "pause fox")
}

func TestSurplusAfterARestart(t *testing.T) {
	s := sunApp(t)
	s.sun(9000)
	s.ch.set("fox", charger.ModeCharging, false)
	s.Car.surplus = surplusState{adopt: true} // as RunCar begins
	s.run(10 * time.Minute)
	s.want("charging")
	s.Car.surplus, s.Car.session = surplusState{adopt: true}, ""
	s.sun(0)
	s.run(4 * time.Minute)
	if !s.ch.cs[0].Charging() {
		t.Fatal("a deploy stopped the charge")
	}
	s.run(2 * time.Minute)
	if s.ch.cs[0].Charging() {
		t.Fatal("still charging without sun")
	}
}

func TestSurplusButtons(t *testing.T) {
	s := sunApp(t)
	if err := s.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	s.now = time.Now().UTC()
	s.run(20 * time.Minute)
	s.want("manual", "resume fox") // no sun, at 13 A as set by hand
	if err := s.CarLimit(t.Context(), "fox", 11); err != nil {
		t.Fatal(err)
	}
	s.run(time.Minute)
	s.want("manual", "11A fox")
	if err := s.CarCharge(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	s.sun(9000)
	s.run(20 * time.Minute)
	s.want("stopped", "pause fox")
	s.ch.set("fox", charger.ModeDisconnected, false)
	s.run(15 * time.Second)
	s.want("unplugged")
	s.ch.set("fox", charger.ModeRequesting, false)
	s.run(6 * time.Minute)
	if !s.ch.cs[0].Charging() {
		t.Error("not charging after it was plugged in again")
	}
}

func TestSurplusChargerIgnoresTheSpeed(t *testing.T) {
	s := sunApp(t)
	s.sun(9000)
	s.run(6 * time.Minute)
	s.want("charging", "resume fox")
	s.ch.limitErr = errors.New("the car still draws 16 A")
	s.sun(4500)
	s.run(5 * time.Minute)
	s.want("speed_failed", "11A fox", "6A fox", "6A fox", "pause fox")
	s.ch.limitErr = nil
	s.run(20 * time.Minute)
	s.want("speed_failed")
	s.run(12 * time.Minute)
	s.want("charging", "6A fox", "resume fox")
}

func TestSurplusLeavingReturnsTheSpeed(t *testing.T) {
	s := sunApp(t)
	s.sun(4500)
	s.run(6 * time.Minute)
	s.want("charging", "6A fox", "resume fox")
	// Set by hand meanwhile: kept for later, the surplus sets the speed.
	if err := s.CarLimit(t.Context(), "fox", 10); err != nil {
		t.Fatal(err)
	}
	s.want("charging")
	if err := s.CarSetMode(t.Context(), "later"); err != nil {
		t.Fatal(err)
	}
	s.run(2 * time.Minute)
	if got := s.ch.take(); !slices.Equal(got, []string{"pause fox", "10A fox"}) {
		t.Errorf("%q", got)
	}
	if st := s.CarStatus(); st.Surplus != nil || len(s.settings().CarSpeedA) != 0 {
		t.Errorf("%+v, speeds %v", st.Surplus, s.settings().CarSpeedA)
	}
}

func TestSurplusSeveralChargers(t *testing.T) {
	s := sunApp(t)
	no := false
	s.ch.cs = append(s.ch.cs, charger.Charger{ID: "two", OperatingMode: charger.ModeRequesting, Paused: &no,
		Speed: &charger.Speed{MinA: 6, MaxA: 16}})
	s.sun(9000)
	s.run(10 * time.Minute)
	s.want("charging", "resume fox")
	s.ch.set("fox", charger.ModeFinished, false) // full: the other car's turn
	s.run(15 * time.Minute)
	s.want("charging", "13A two", "resume two")
}

func TestSurplusNeedsASpeed(t *testing.T) {
	s := sunApp(t)
	s.ch.cs[0].Speed = nil
	s.run(15 * time.Second)
	if err := s.CarSetMode(t.Context(), "surplus"); err == nil {
		t.Error("taken without a charger whose speed can be set")
	}
	s.ReadOnly = true
	if err := s.CarSetMode(t.Context(), "surplus"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("read-only: %v", err)
	}
}

// The planner form of a house without a car keeps the mode, and the plan
// leaves the car out.
func TestSurplusWithoutACar(t *testing.T) {
	s := sunApp(t)
	set, err := planner.FromForm(url.Values{"car_battery": {"hold"}}, s.settings())
	if err != nil || set.CarMode != "surplus" || set.CarSpeedA["fox"] != 13 {
		t.Fatalf("%q %v %v", set.CarMode, set.CarSpeedA, err)
	}
	if set.HoldsForCar() {
		t.Error("the battery would be held")
	}
	if in := s.carPlanInputs(); len(in) != 0 {
		t.Errorf("planned %+v", in)
	}
}

// Through the bridge, to an OCPP charge point.
func TestSurplusOverOCPP(t *testing.T) {
	a, cp := ocppApp(t)
	until(t, a, charger.ModeRequesting)
	inv := &fakeInv{vals: map[string]string{solar.TopicGrid: "-6500", solar.TopicBattery: "0"}}
	a.inv, a.sleep = inv, func(time.Duration) {}
	if err := a.CarSetMode(t.Context(), "surplus"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	step := func(d time.Duration, mode int) {
		t.Helper()
		for end := now.Add(d); now.Before(end); {
			now = now.Add(15 * time.Second)
			a.carCheck(t.Context(), now)
			time.Sleep(5 * time.Millisecond) // the bridge reports
		}
		if st := a.CarStatus(); st.Chargers[0].OperatingMode != mode {
			t.Fatalf("%s, %+v", charger.ModeName(st.Chargers[0].OperatingMode), st.Surplus)
		}
	}
	step(6*time.Minute, charger.ModeCharging)
	if got := cp.Amps(); got != 9 {
		t.Errorf("the car draws %v A, want 9", got)
	}
	inv.vals[solar.TopicGrid] = "200"
	step(8*time.Minute, charger.ModeFinished)
}

// The rest are ways a charge could go on without sun, or a button be ignored.

// restart is a new process on the same database.
func (s *sunny) restart() {
	s.t.Helper()
	carMu.Lock()
	s.Car = carState{loop: true, surplus: surplusState{adopt: true}}
	carMu.Unlock()
	s.restoreCar(true)
}

func charging(t *testing.T) *sunny {
	t.Helper()
	s := sunApp(t)
	s.now = time.Now().UTC()
	s.sun(9000)
	s.run(6 * time.Minute)
	s.want("charging", "resume fox")
	return s
}

func TestSurplusSpeedControlLost(t *testing.T) {
	s := charging(t)
	s.ch.cs[0].Speed = nil
	s.sun(0)
	s.run(time.Minute)
	s.want("no_speed", "pause fox")
}

func TestSurplusOnlyAssignedChargers(t *testing.T) {
	s := sunApp(t)
	if _, err := s.SaveCar(Car{Name: "Blue", CapacityKWh: 60, MaxKW: 11, ChargerID: "zap"}); err != nil {
		t.Fatal(err)
	}
	s.sun(9000)
	s.run(20 * time.Minute)
	if got := s.ch.take(); len(got) != 0 {
		t.Errorf("a charger without a car was asked %q", got)
	}
}

func TestSurplusReadOnlySendsNothing(t *testing.T) {
	s := sunApp(t)
	s.ReadOnly = true
	s.sun(9000)
	s.run(20 * time.Minute)
	if got := s.ch.take(); len(got) != 0 {
		t.Errorf("sent %q", got)
	}
	if err := s.sendCarLimit(t.Context(), s.ch.cs[0], 8); !errors.Is(err, ErrReadOnly) {
		t.Errorf("limit: %v", err)
	}
}

func TestSurplusRestartKeepsTheButtons(t *testing.T) {
	s := charging(t)
	if err := s.CarCharge(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	s.want("charging", "pause fox") // the status is the last check's
	s.restart()
	s.run(20 * time.Minute)
	s.want("stopped")
	if err := s.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	s.sun(0)
	s.run(time.Minute)
	s.want("manual", "resume fox")
	s.restart()
	s.run(30 * time.Minute)
	s.want("manual")
	if !s.ch.cs[0].Charging() {
		t.Error("the restart ended the start button's charge")
	}
}

func TestSurplusSlowStart(t *testing.T) {
	for _, button := range []bool{false, true} {
		s := sunApp(t)
		s.now = time.Now().UTC()
		s.ch.slow = true
		if button {
			if err := s.CarCharge(t.Context(), "start"); err == nil {
				t.Error("an unconfirmed start was reported as done")
			}
		} else {
			s.sun(9000)
			s.run(5 * time.Minute)
		}
		if got := s.ch.take(); !slices.Equal(got, []string{"resume fox"}) {
			t.Errorf("button %v: %q", button, got)
		}
		s.ch.set("fox", charger.ModeCharging, false) // it begins after all
		s.run(20 * time.Minute)
		if got := s.ch.take(); len(got) != 0 || !s.ch.cs[0].Charging() {
			t.Errorf("button %v: the late charge was asked %q", button, got)
		}
	}
}

func TestSurplusManualChargeRests(t *testing.T) {
	s := sunApp(t)
	s.now = time.Now().UTC()
	if err := s.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	s.run(5 * time.Minute)
	s.want("manual", "resume fox")
	s.ch.set("fox", charger.ModeFinished, false) // the car's own timer
	s.run(10 * time.Minute)
	s.want("finished")
	s.ch.set("fox", charger.ModeCharging, false)
	s.run(10 * time.Minute)
	s.want("manual")
}

// The database is away: the mode goes on with the last settings, and so do the
// buttons.
func TestSurplusSettingsUnreadable(t *testing.T) {
	s := charging(t)
	broken := func() {
		t.Helper()
		if _, err := s.DB.Exec(`UPDATE planner_settings SET settings = '{"car_mode": 5}'`); err != nil {
			t.Fatal(err)
		}
	}
	broken()
	s.sun(0)
	s.run(8 * time.Minute)
	s.want2("pause fox")
	if err := s.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	s.run(time.Minute)
	if err := s.CarCharge(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	s.sun(9000)
	s.run(10 * time.Minute)
	s.want2("resume fox", "pause fox")
	if _, err := s.DB.Exec(`UPDATE planner_settings SET settings = '{"car_mode": "surplus", "car_speed_a": {"fox": 13}}'`); err != nil {
		t.Fatal(err)
	}
	s.run(20 * time.Minute)
	s.want("stopped")
}

// want2 checks the last starts and pauses, whatever speeds came between.
func (s *sunny) want2(cmds ...string) {
	s.t.Helper()
	got := slices.DeleteFunc(s.ch.take(), func(c string) bool { return c[0] >= '0' && c[0] <= '9' })
	if !slices.Equal(got, cmds) {
		s.t.Errorf("asked the charger %q, want %q", got, cmds)
	}
}

func (s *sunny) second() {
	no := false
	s.ch.cs = append(s.ch.cs, charger.Charger{ID: "two", OperatingMode: charger.ModeRequesting, Paused: &no,
		Speed: &charger.Speed{MinA: 6, MaxA: 16, LimitA: 16}})
}

func TestSurplusCarGetsAnotherCharger(t *testing.T) {
	s := charging(t)
	s.second()
	if _, err := s.SaveCar(Car{Name: "Blue", CapacityKWh: 60, MaxKW: 11, ChargerID: "two"}); err != nil {
		t.Fatal(err)
	}
	s.run(time.Minute)
	s.want2("pause fox", "resume two") // the car's charger gets the surplus
	s.ch.set("fox", charger.ModeCharging, false)
	s.run(15 * time.Second)
	if err := s.CarCharge(t.Context(), "stop", "fox"); err != nil {
		t.Errorf("stop on a charger without a car: %v", err)
	}
}

func TestSurplusTimerOfTheCar(t *testing.T) {
	s := sunApp(t)
	s.now = time.Now().UTC()
	if err := s.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	s.ch.set("fox", charger.ModeFinished, false) // accepted, but the car waits
	s.run(2 * time.Hour)
	s.want("finished", "resume fox")
	s.ch.set("fox", charger.ModeCharging, false)
	s.run(20 * time.Minute)
	s.want("manual")
}

func TestSurplusTroubleWithAnotherCharger(t *testing.T) {
	// Its pause fails.
	s := charging(t)
	s.second()
	s.ch.stuck = "two"
	s.ch.set("two", charger.ModeCharging, false)
	s.sun(0)
	s.run(8 * time.Minute)
	if s.ch.cs[0].Charging() {
		t.Error("goes on without sun, because the other can't be paused")
	}
	// It keeps starting by itself.
	s = charging(t)
	s.second()
	s.sun(0)
	for range 8 {
		s.ch.set("two", charger.ModeCharging, false)
		s.run(time.Minute)
	}
	if s.ch.cs[0].Charging() {
		t.Error("goes on without sun, because the other keeps starting")
	}
}

func TestSurplusFailedStopWhileUnread(t *testing.T) {
	s := sunApp(t)
	s.now = time.Now().UTC()
	if err := s.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	s.run(time.Minute)
	s.ch.down, s.ch.stuck = true, "fox"
	if err := s.CarCharge(t.Context(), "stop"); err == nil {
		t.Error("a failed stop was reported as done")
	}
	s.ch.stuck = ""
	s.run(3 * time.Minute)
	s.want2("resume fox", "pause fox", "pause fox")
	s.run(10 * time.Minute)
	s.want2()
}

func TestSurplusFailedStopWithoutSpeed(t *testing.T) {
	s := sunApp(t)
	s.now = time.Now().UTC()
	s.ch.cs = append(s.ch.cs, charger.Charger{ID: "plain", OperatingMode: charger.ModeCharging})
	s.run(time.Minute)
	s.want2() // left alone
	s.ch.stuck = "plain"
	if err := s.CarCharge(t.Context(), "stop", "plain"); err == nil {
		t.Error("a failed stop was reported as done")
	}
	s.ch.stuck = ""
	s.run(3 * time.Minute)
	s.want2("pause plain", "pause plain")
}

func TestSurplusLeavingSurvivesARestart(t *testing.T) {
	s := charging(t)
	s.ch.stuck = "fox"
	if err := s.CarSetMode(t.Context(), "later"); err != nil {
		t.Fatal(err)
	}
	s.restart()
	s.ch.stuck = ""
	s.run(3 * time.Minute)
	if s.ch.cs[0].Charging() || s.settings().CarSurplusLeaving != "" {
		t.Errorf("charging %v, leaving %q", s.ch.cs[0].Charging(), s.settings().CarSurplusLeaving)
	}
}

func TestSurplusUnpluggedClearsDone(t *testing.T) {
	s := sunApp(t)
	s.Car.done, s.Car.idle = map[string]bool{"fox": true}, map[string]time.Time{"fox": s.now.Add(time.Hour)}
	s.ch.set("fox", charger.ModeDisconnected, false)
	s.run(15 * time.Second)
	if len(s.Car.done) != 0 || len(s.Car.idle) != 0 {
		t.Errorf("done %v, idle %v", s.Car.done, s.Car.idle)
	}
}

func TestSurplusChargersUnread(t *testing.T) {
	s := charging(t)
	s.ch.down = true
	s.run(4 * time.Minute)
	s.want("no_charger")
	s.run(2 * time.Minute)
	s.want("no_charger", "pause fox")
}

func TestSurplusFaultKeepsTheStop(t *testing.T) {
	s := charging(t)
	if err := s.CarCharge(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	s.ch.set("fox", charger.ModeUnknown, false)
	s.run(time.Minute)
	s.ch.set("fox", charger.ModeFinished, true)
	s.run(20 * time.Minute)
	s.want("stopped", "pause fox")
}

func TestSurplusStopTriesAgain(t *testing.T) {
	s := charging(t)
	s.ch.stuck = "fox"
	if err := s.CarCharge(t.Context(), "stop"); err == nil {
		t.Error("a failed stop was reported as done")
	}
	s.ch.stuck = ""
	s.run(3 * time.Minute)
	if s.ch.cs[0].Charging() {
		t.Error("the stop was given up")
	}
}

func TestSurplusLeavingPausesInTheEnd(t *testing.T) {
	s := charging(t)
	s.ch.stuck = "fox"
	if err := s.CarSetMode(t.Context(), "later"); err != nil {
		t.Fatal(err)
	}
	s.run(30 * time.Second)
	s.ch.stuck = ""
	s.run(3 * time.Minute)
	if s.ch.cs[0].Charging() {
		t.Error("the charge goes on after the mode")
	}
}

func TestSurplusSpeedReturnGivesUp(t *testing.T) {
	s := charging(t)
	s.sun(4500)
	s.run(2 * time.Minute)
	if err := s.CarSetMode(t.Context(), "later"); err != nil {
		t.Fatal(err)
	}
	s.ch.take()
	s.ch.limitErr = errors.New("rejected")
	s.run(20 * time.Minute)
	if got := s.ch.take(); len(got) != surplusFailures {
		t.Errorf("tried %q", got)
	}
}

func TestSurplusRemembersALateCharger(t *testing.T) {
	s := sunApp(t)
	no := false
	s.ch.cs = append(s.ch.cs, charger.Charger{ID: "two", OperatingMode: charger.ModeRequesting, Paused: &no,
		Speed: &charger.Speed{MinA: 6, MaxA: 16, LimitA: 12}})
	s.run(15 * time.Second)
	if got := s.settings().CarSpeedA; got["fox"] != 13 || got["two"] != 12 {
		t.Errorf("speeds %v", got)
	}
}

func TestSurplusFromTheGrid(t *testing.T) {
	s := sunApp(t)
	form := func(w string) (planner.Settings, error) {
		return planner.FromForm(url.Values{"car_battery": {"hold"}, "car_surplus_grid_w": {w}}, s.settings())
	}
	for _, w := range []string{"-1", "3001", "NaN", ""} {
		if _, err := form(w); err == nil {
			t.Errorf("%q W taken", w)
		}
	}
	set, err := form("800")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Planner.Store().SaveSettings(set); err != nil {
		t.Fatal(err)
	}
	s.sun(3300) // 40 W short of 4140 − 800
	s.run(10 * time.Minute)
	s.want("waiting")
	if st := s.CarStatus(); st.Surplus.NeedW != 3340 || st.Surplus.ChargerID != "fox" {
		t.Errorf("%+v", st.Surplus)
	}
	s.sun(3400)
	s.run(6 * time.Minute)
	s.want("charging", "6A fox", "resume fox")
	s.sun(6200) // and 800 are 10.1 A
	s.run(3 * time.Minute)
	if got := s.ch.take(); got[len(got)-1] != "10A fox" {
		t.Errorf("%q", got)
	}
	s.sun(3000)
	s.run(8 * time.Minute)
	if s.ch.cs[0].Charging() {
		t.Error("charging with more than 800 W from the grid")
	}
}

func TestSurplusOldPlanDoesNotHold(t *testing.T) {
	p := &planner.Plan{Slots: make([]planner.SlotView, 1)}
	p.Slots[0].Mode, p.Slots[0].Hold = planner.LoadFirst, true
	if d := desiredFromPlan(p, planner.Settings{CarMode: "surplus"}); d.Hold {
		t.Error("held in surplus mode")
	}
	if d := desiredFromPlan(p, planner.Settings{}); !d.Hold {
		t.Error("not held")
	}
}
