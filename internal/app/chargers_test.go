package app

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/charger"
	"solar-planner/internal/dbtest"
	"solar-planner/internal/planner"
	"solar-planner/internal/zaptec"
)

// testChargers is a charger source that is always there.
type testChargers struct{ charger.Source }

func (testChargers) Configured() bool { return true }

// zaptecChargers is the chargers of a fake Zaptec cloud, read the way the
// bridge reads the real one.
func zaptecChargers(url string) testChargers {
	c := zaptec.New("u", "p")
	c.BaseURL = url
	return testChargers{zaptec.NewSource(c, "inst")}
}

// integZaptecApp is an app whose charger is the fake Zaptec cloud at srv.
func integZaptecApp(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	a := integrationApp(t)
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.NewService(planner.Config{Location: time.UTC}, ps)
	a.inv, a.sleep = &fakeInv{vals: map[string]string{}}, func(time.Duration) {}
	a.Cred = appconfig.Credentials{}
	a.Chargers = zaptecChargers(srv.URL)
	return a
}

// A reported charger is remembered, so the jobs and a restarted web server
// know there is one.
func TestChargerIsRemembered(t *testing.T) {
	d := dbtest.New(t)
	defer func() { _ = d.Close() }()
	web, cron := &App{DB: d}, &App{DB: d}
	hub := web.newChargerHub()
	web.Chargers, cron.Chargers = hub, cron.newChargerHub()
	if web.carConfigured() || cron.carConfigured() {
		t.Fatal("configured before any bridge reported")
	}
	hub.OnChargers([]charger.Charger{{ID: "c1", Name: "Garage"}})
	hub.OnChargers([]charger.Charger{{ID: "c1", Name: "Carport"}})
	if !cron.carConfigured() {
		t.Fatal("another process doesn't know the charger")
	}
}

// Only the car loop's process takes bridges, or a read-only one.
func TestChargerHubAcceptsOnlyTheController(t *testing.T) {
	a := &App{}
	hub := a.newChargerHub()
	if hub.Accept() {
		t.Fatal("a standby accepts bridges")
	}
	a.Car.loop = true
	if !hub.Accept() {
		t.Fatal("the leader refuses bridges")
	}
	a.Car.loop, a.ReadOnly = false, true
	if !hub.Accept() {
		t.Fatal("a read-only instance refuses bridges")
	}
}

// The whole way: a bridge connects to the app's hub, the car loop sees its
// charger and the start button's command reaches Zaptec.
func TestCarChargeThroughABridge(t *testing.T) {
	cloud := &chargeServer{mode: zaptec.ModeRequesting}
	zap := httptest.NewServer(cloud.handler())
	defer zap.Close()
	a := chargeApp(t, zap)
	hub := a.newChargerHub()
	a.Chargers, a.ChargerHub = hub, hub
	a.Car.loop = true
	web := httptest.NewServer(hub)
	defer web.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		charger.Run(ctx, charger.Options{URL: web.URL, Name: "zaptec", Source: zaptecChargers(zap.URL).Source, Poll: 50 * time.Millisecond})
	}()
	defer func() { cancel(); <-done; hub.DropAll() }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if cs, err := hub.Chargers(ctx); err == nil && len(cs) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the bridge never reported")
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.carCheck(ctx, time.Now().In(a.Location))
	if st := a.CarStatus(); !st.Configured || len(st.Chargers) != 1 || st.Chargers[0].Name != "Lader" {
		t.Fatalf("status %+v", st)
	}
	if err := a.CarCharge(ctx, "start"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cloud.commands(), ","); got != "approve" {
		t.Fatalf("Zaptec got %q, want approve", got)
	}
}

// Right after a start the bridge is still connecting: that is not an outage.
func TestCarCheckWaitsForTheBridgeQuietly(t *testing.T) {
	a := integrationApp(t)
	hub := a.newChargerHub()
	hub.Known = func() bool { return true }
	a.Chargers = hub
	a.Car.loop = true
	a.carCheck(t.Context(), time.Now())
	if es := eventsOf(t, a, "car"); len(es) != 0 {
		t.Fatalf("logged %+v", es)
	}
	if st := a.CarStatus(); st.Err != "" {
		t.Fatalf("status error %q", st.Err)
	}
}

// cachedChargers answers like the hub: the same reading until a new one.
type cachedChargers struct {
	mode    int
	reading time.Time
}

func (c *cachedChargers) Chargers(context.Context) ([]charger.Charger, error) {
	return []charger.Charger{{ID: "c1", OperatingMode: c.mode, IsOnline: true}}, nil
}
func (c *cachedChargers) Command(context.Context, string, string) error { return nil }
func (c *cachedChargers) Configured() bool                              { return true }
func (c *cachedChargers) Reading() time.Time                            { return c.reading }

// Charging ends after two readings without it, not after looking at one twice.
func TestCarStopNeedsTwoReadings(t *testing.T) {
	srv := httptest.NewServer((&chargeServer{}).handler())
	defer srv.Close()
	a := chargeApp(t, srv)
	now := time.Now().In(a.Location)
	src := &cachedChargers{mode: charger.ModeCharging, reading: now}
	a.Chargers = src
	a.Car.loop = true
	check := func(want bool, when string) {
		t.Helper()
		a.carCheck(t.Context(), now)
		if a.carActive() != want {
			t.Fatalf("%s: active = %v, want %v", when, !want, want)
		}
	}
	check(true, "charging")
	src.mode, src.reading = charger.ModeFinished, now.Add(15*time.Second)
	check(true, "one reading without charging")
	check(true, "the same reading again")
	src.reading = now.Add(30 * time.Second)
	check(false, "a second reading")
}

// A new leader keeps what the previous one saw until its bridge reports, so
// the jobs don't write over the battery hold in between.
func TestRunCarKeepsChargingStateUntilTheBridgeReports(t *testing.T) {
	a := integrationApp(t)
	hub := a.newChargerHub()
	hub.Known = func() bool { return true }
	a.Chargers, a.ChargerHub = hub, hub
	ps, err := planner.NewStore(a.DB)
	if err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.NewService(planner.Config{Location: time.UTC}, ps)
	since := time.Now().Add(-time.Hour)
	a.saveCarState(true, since, time.Now())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.RunCar(ctx)
	}()
	defer func() { cancel(); <-done }()
	time.Sleep(300 * time.Millisecond)
	if !a.carActive() || !a.storedCarActive(time.Now()) {
		t.Fatal("the charging state was dropped before the bridge reported")
	}
}
