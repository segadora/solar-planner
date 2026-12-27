package app

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/ocpp"
	"solar-planner/internal/ocpp/ocpptest"
	"solar-planner/internal/planner"
)

// ocppApp is an app with no inverter, no plan and no car, whose charger is an
// OCPP one behind its own bridge.
func ocppApp(t *testing.T) (*App, *ocpptest.ChargePoint) {
	t.Helper()
	a := integrationApp(t)
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.NewService(planner.Config{Location: time.UTC}, ps)
	a.inverterWired = true // as Open does; no address is entered
	hub := a.newChargerHub()
	a.Chargers, a.ChargerHub, a.Car.loop = hub, hub, true
	web := httptest.NewServer(hub)

	server, err := ocpp.New(ocpp.Options{Insecure: true, Name: "Test", Key: "test", IDTag: "solar-planner", MinA: 6, MaxA: 16})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served, ran := make(chan struct{}), make(chan struct{})
	go func() { defer close(served); _ = server.Serve(ctx, l) }()
	go func() {
		defer close(ran)
		charger.Run(ctx, charger.Options{URL: web.URL, Name: "ocpp", Source: server, Changed: server.Changed(), Retry: 10 * time.Millisecond})
	}()
	t.Cleanup(func() { cancel(); <-served; <-ran; hub.DropAll(); web.Close() })

	cp := &ocpptest.ChargePoint{URL: "ws://" + l.Addr().String() + "/", ID: "TESTCHARGER0001"}
	for _, f := range []func() error{cp.Connect, cp.Boot, cp.Plug} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(cp.Drop)
	return a, cp
}

// until runs the car loop's check until the charger is in the mode.
func until(t *testing.T, a *App, mode int) charger.Charger {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		a.carCheck(t.Context(), time.Now().In(a.Location))
		if st := a.CarStatus(); len(st.Chargers) == 1 && st.Chargers[0].OperatingMode == mode && st.Err == "" {
			return st.Chargers[0]
		}
	}
	t.Fatalf("never %s: %+v", charger.ModeName(mode), a.CarStatus())
	return charger.Charger{}
}

// A house without an inverter (and so without a plan) can still start and stop
// the charger and limit its speed.
func TestChargerWithoutAnInverterOrPlan(t *testing.T) {
	a, cp := ocppApp(t)
	if _, err := a.CurrentPlan(); err == nil {
		t.Fatal("there is a plan")
	}
	if _, err := a.inverter().Status(); err == nil {
		t.Fatal("there is an inverter")
	}
	id := until(t, a, charger.ModeRequesting).ID
	if err := a.CarLimit(t.Context(), id, 8); err != nil {
		t.Fatal(err)
	}
	if st := a.CarStatus(); st.Chargers[0].Speed == nil || st.Chargers[0].Speed.LimitA != 8 {
		t.Fatalf("speed %+v right after the limit", st.Chargers[0].Speed)
	}
	if err := a.CarCharge(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	until(t, a, charger.ModeCharging)
	for range 5 { // the loop leaves the user's charge running
		a.carCheck(t.Context(), time.Now().In(a.Location))
	}
	if got := cp.Amps(); got != 8 {
		t.Fatalf("the car draws %v A, want 8", got)
	}
	if err := a.CarLimit(t.Context(), id, 12); err != nil {
		t.Fatal(err)
	}
	if got := cp.Amps(); got != 12 {
		t.Fatalf("the car draws %v A, want 12", got)
	}
	if err := a.CarCharge(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	until(t, a, charger.ModeFinished)
	// There is no battery to hold: nothing about it fails.
	for _, kind := range []string{"car", "control"} {
		for _, e := range eventsOf(t, a, kind) {
			if e.Error != "" {
				t.Errorf("logged %+v", e)
			}
		}
	}
}

func TestCarLimitRefuses(t *testing.T) {
	a := integrationApp(t)
	if err := a.CarLimit(t.Context(), "c1", 10); !errors.Is(err, errNoCharger) {
		t.Fatalf("no charger: %v", err)
	}
	src := &limitedChargers{cs: []charger.Charger{{ID: "zaptec"}, {ID: "fox", Speed: &charger.Speed{MinA: 6, MaxA: 16}}}}
	a.Chargers = src
	a.Car.Chargers = src.cs
	if err := a.CarLimit(t.Context(), "zaptec", 10); !errors.Is(err, charger.ErrNoSpeed) {
		t.Fatalf("a charger without a speed: %v", err)
	}
	for _, amps := range []int{0, 5, 17} {
		if err := a.CarLimit(t.Context(), "fox", amps); err == nil || !strings.Contains(err.Error(), "6") {
			t.Fatalf("%d A: %v", amps, err)
		}
	}
	if err := a.CarLimit(t.Context(), "other", 10); err == nil {
		t.Fatal("an unknown charger was limited")
	}
	src.err = errors.New("the charger answered Rejected")
	if err := a.CarLimit(t.Context(), "fox", 10); err == nil || a.Car.Chargers[1].Speed.LimitA != 0 {
		t.Fatalf("a failed limit: %v, %+v", err, a.Car.Chargers[1].Speed)
	}
	a.ReadOnly = true
	src.sent = 0
	if err := a.CarLimit(t.Context(), "fox", 10); !errors.Is(err, ErrReadOnly) || src.sent != 0 {
		t.Fatalf("read-only: %v, %d sent", err, src.sent)
	}
}

type limitedChargers struct {
	cs   []charger.Charger
	err  error
	sent int
}

func (l *limitedChargers) Chargers(context.Context) ([]charger.Charger, error) { return l.cs, nil }
func (l *limitedChargers) Command(context.Context, string, string) error       { return nil }
func (l *limitedChargers) SetLimit(_ context.Context, _ string, amps int) error {
	l.sent++
	return l.err
}
func (l *limitedChargers) Configured() bool { return true }
