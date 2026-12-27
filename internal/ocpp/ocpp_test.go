package ocpp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"solar-planner/internal/charger"
	"solar-planner/internal/ocpp/ocpptest"
)

const (
	testID       = "TESTCHARGER0001"
	testPassword = "0123456789abcdef-test"
)

func testOptions() Options {
	return Options{IDs: []string{testID}, Password: testPassword, Name: "Test charger", Key: "test", IDTag: "solar-planner", MinA: 6, MaxA: 16}
}

// start serves a Server with short waits, and returns it with its ws:// URL.
func start(t *testing.T, o Options) (*Server, string) {
	t.Helper()
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	s.t = timings{command: 1500 * time.Millisecond, call: 500 * time.Millisecond, settle: 300 * time.Millisecond, recheck: 50 * time.Millisecond,
		boot: 20 * time.Millisecond, ping: 50 * time.Millisecond, silence: 2 * time.Second, probe: 200 * time.Millisecond, refuse: 10 * time.Millisecond}
	return s, serveOn(t, s, "127.0.0.1:0")
}

// serveOn listens on addr until the test ends.
func serveOn(t *testing.T, s *Server, addr string) string {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return "ws://" + l.Addr().String() + "/"
}

// connected is a charge point that is connected, booted and, with a car,
// plugged in.
func connected(t *testing.T, s *Server, url string, car bool, b ocpptest.Behaviour) *ocpptest.ChargePoint {
	t.Helper()
	cp := &ocpptest.ChargePoint{URL: url, ID: testID, Password: s.opts.Password, Behaviour: b}
	must(t, cp.Connect())
	t.Cleanup(cp.Drop)
	must(t, cp.Boot())
	if car {
		must(t, cp.Plug())
	}
	settled(t, cp)
	return cp
}

// settled waits until the server has asked the charger all it wants to know.
func settled(t *testing.T, cp *ocpptest.ChargePoint) {
	t.Helper()
	n, since := -1, time.Now()
	eventually(t, "the setup ends", func() bool {
		if now := len(cp.Calls("")); now != n {
			n, since = now, time.Now()
		}
		return n > 0 && time.Since(since) > 60*time.Millisecond
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func one(t *testing.T, s *Server) charger.Charger {
	t.Helper()
	cs, err := s.Chargers(t.Context())
	if err != nil || len(cs) != 1 {
		t.Fatalf("chargers %+v, %v", cs, err)
	}
	return cs[0]
}

func wantState(t *testing.T, s *Server, mode int, paused bool) {
	t.Helper()
	c := one(t, s)
	if c.OperatingMode != mode || c.Paused == nil || *c.Paused != paused {
		t.Fatalf("mode %s, paused %v; want %s, %v", charger.ModeName(c.OperatingMode), c.Paused != nil && *c.Paused, charger.ModeName(mode), paused)
	}
}

func command(t *testing.T, s *Server, action string) error {
	t.Helper()
	return s.Command(t.Context(), one(t, s).ID, action)
}

func limit(t *testing.T, s *Server, amps int) error {
	t.Helper()
	return s.SetLimit(t.Context(), one(t, s).ID, amps)
}

func wantError(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), part) {
		t.Fatalf("got %v, want an error with %q", err, part)
	}
}

// logs collects the log until the test ends.
func logs(t *testing.T) func() string {
	t.Helper()
	b := &syncBuffer{}
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return b.String
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// ---- a charge ----

func TestStartAndStop(t *testing.T) {
	s, url := start(t, testOptions())
	if _, err := s.Chargers(t.Context()); err == nil {
		t.Fatal("chargers before any connected")
	}
	cp := connected(t, s, url, false, ocpptest.Behaviour{})
	wantState(t, s, charger.ModeDisconnected, false)
	if err := command(t, s, charger.Resume); !errors.Is(err, charger.ErrNoOp) {
		t.Fatalf("start without a car: %v", err)
	}
	must(t, cp.Plug())
	wantState(t, s, charger.ModeRequesting, false)
	if err := command(t, s, charger.Pause); !errors.Is(err, charger.ErrNoOp) {
		t.Fatalf("stop without a charge: %v", err)
	}

	must(t, command(t, s, charger.Resume))
	wantState(t, s, charger.ModeCharging, false)
	eventually(t, "the power", func() bool { return one(t, s).PowerW == 11040 })
	if err := command(t, s, charger.Resume); !errors.Is(err, charger.ErrNoOp) {
		t.Fatalf("start while charging: %v", err)
	}
	if c := cp.Calls("RemoteStartTransaction"); len(c) != 1 || !strings.Contains(string(c[0].Payload), `"idTag":"solar-planner"`) {
		t.Fatalf("starts %s", c)
	}

	must(t, command(t, s, charger.Pause))
	wantState(t, s, charger.ModeFinished, true)
	if p := one(t, s).PowerW; p != 0 {
		t.Fatalf("%v W after the stop", p)
	}
	must(t, command(t, s, charger.Resume))
	wantState(t, s, charger.ModeCharging, false)
	must(t, cp.Unplug())
	wantState(t, s, charger.ModeDisconnected, false)
}

// A charge the charger starts by itself is seen and can be stopped.
func TestChargerStartsByItself(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	must(t, cp.Start("A1B2C3D4"))
	wantState(t, s, charger.ModeCharging, false)
	must(t, command(t, s, charger.Pause))
	wantState(t, s, charger.ModeFinished, true)
}

// The stop button on the charger is the user's word: not a pause the plan
// may end. Pressing start in the app still works.
func TestStoppedAtTheCharger(t *testing.T) {
	for _, reason := range []string{"Local", ""} {
		s, url := start(t, testOptions())
		cp := connected(t, s, url, true, ocpptest.Behaviour{})
		must(t, command(t, s, charger.Resume))
		must(t, cp.Stop(reason))
		wantState(t, s, charger.ModeFinished, false)
		must(t, cp.SetStatus("Preparing"))
		wantState(t, s, charger.ModeFinished, false)
		must(t, command(t, s, charger.Resume))
		wantState(t, s, charger.ModeCharging, false)
		must(t, cp.Unplug())
		must(t, cp.Plug())
		wantState(t, s, charger.ModeRequesting, false)
	}
}

// A charge ended by a power cut goes on when the plan wants it, and a remote
// stop counts as a pause whatever reason the charger gives.
func TestStopReasons(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{StopReason: "Local"})
	must(t, command(t, s, charger.Resume))
	must(t, command(t, s, charger.Pause))
	wantState(t, s, charger.ModeFinished, true)
	must(t, command(t, s, charger.Resume))
	must(t, cp.Stop("PowerLoss"))
	wantState(t, s, charger.ModeFinished, true)
}

// A full car takes no current: the start worked, and nothing more to do.
func TestFullCar(t *testing.T) {
	s, url := start(t, testOptions())
	connected(t, s, url, true, ocpptest.Behaviour{CarFull: true})
	must(t, command(t, s, charger.Resume))
	wantState(t, s, charger.ModeFinished, false)
	if err := command(t, s, charger.Resume); !errors.Is(err, charger.ErrNoOp) {
		t.Fatalf("start again: %v", err)
	}
}

// A transaction another backend held at 0 A is let go.
func TestSuspendedByTheCharger(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	must(t, cp.Start("A1B2C3D4"))
	must(t, cp.SetStatus("SuspendedEVSE"))
	wantState(t, s, charger.ModeFinished, true)
	must(t, command(t, s, charger.Resume))
	wantState(t, s, charger.ModeCharging, false)
	if n := len(cp.Calls("RemoteStartTransaction")); n != 0 {
		t.Fatalf("%d remote starts during a transaction", n)
	}
}

func TestRejected(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{Reject: map[string]string{
		"RemoteStartTransaction": "Rejected", "RemoteStopTransaction": "Rejected", "SetChargingProfile": "Rejected"}})
	err := command(t, s, charger.Resume)
	wantError(t, err, "Rejected")
	if errors.Is(err, charger.ErrNoOp) {
		t.Fatal("a rejection must be logged and tried again")
	}
	wantState(t, s, charger.ModeRequesting, false)
	must(t, cp.Start("A1B2C3D4"))
	wantError(t, command(t, s, charger.Pause), "Rejected")
	wantState(t, s, charger.ModeCharging, false)
	wantError(t, limit(t, s, 10), "Rejected")
	if a := one(t, s).Speed.LimitA; a != 16 {
		t.Fatalf("limit %d after a rejected one", a)
	}
	// The refused stop was not ours: the button counts as the user's.
	must(t, cp.Stop("Local"))
	wantState(t, s, charger.ModeFinished, false)
}

// Accepted is not done: the state has to follow.
func TestAcceptedButNothingHappens(t *testing.T) {
	s, url := start(t, testOptions())
	connected(t, s, url, true, ocpptest.Behaviour{NeverStarts: true})
	wantError(t, command(t, s, charger.Resume), "still Preparing")
}

func TestNoAnswer(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{Silent: map[string]bool{"RemoteStartTransaction": true}})
	begin := time.Now()
	wantError(t, command(t, s, charger.Resume), "no answer")
	if d := time.Since(begin); d > time.Second {
		t.Fatalf("gave up after %s", d)
	}
	// The next command isn't blocked by the unanswered one.
	cp.Set(func(b *ocpptest.Behaviour) { b.Silent = nil })
	must(t, command(t, s, charger.Resume))
}

// ---- the speed ----

func TestLimit(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	if sp := one(t, s).Speed; sp == nil || *sp != (charger.Speed{MinA: 6, MaxA: 16, LimitA: 16}) {
		t.Fatalf("speed %+v", sp)
	}
	must(t, limit(t, s, 10)) // before the charge
	must(t, command(t, s, charger.Resume))
	eventually(t, "10 A", func() bool { return cp.Amps() == 10 })
	must(t, limit(t, s, 6)) // during it
	if cp.Amps() != 6 || one(t, s).Speed.LimitA != 6 {
		t.Fatalf("draws %v A, limit %+v", cp.Amps(), one(t, s).Speed)
	}
	must(t, limit(t, s, 16))
	for _, a := range []int{0, 5, 17, -1} {
		wantError(t, limit(t, s, a), "6 to 16 A")
	}
	if c := cp.Calls("SetChargingProfile"); !strings.Contains(string(c[0].Payload), `"stackLevel":8`) {
		t.Fatalf("profile %s", c[0].Payload)
	}
}

// Fox ESS chargers have been seen to accept a limit and charge on at full
// speed: that is a failure, not a limit.
func TestIgnoredLimit(t *testing.T) {
	s, url := start(t, testOptions())
	connected(t, s, url, true, ocpptest.Behaviour{IgnoreLimit: true})
	must(t, command(t, s, charger.Resume))
	wantError(t, limit(t, s, 8), "still draws 16 A")
	if a := one(t, s).Speed.LimitA; a != 0 {
		t.Fatalf("limit shown as %d A", a)
	}
}

func TestNoSpeedControl(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{NoSmart: true})
	if sp := one(t, s).Speed; sp != nil {
		t.Fatalf("speed %+v", sp)
	}
	if err := limit(t, s, 10); !errors.Is(err, charger.ErrNoSpeed) {
		t.Fatalf("got %v", err)
	}
	if n := len(cp.Calls("SetChargingProfile")); n != 0 {
		t.Fatalf("%d profiles sent", n)
	}
	must(t, command(t, s, charger.Resume)) // start and stop still work
	must(t, command(t, s, charger.Pause))
}

// ---- connections ----

func TestReconnectDuringACharge(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	must(t, limit(t, s, 9))
	must(t, command(t, s, charger.Resume))
	key := one(t, s).ID
	cp.Drop()
	eventually(t, "the loss is an error", func() bool { _, err := s.Chargers(t.Context()); return err != nil })
	if err := s.Command(t.Context(), key, charger.Pause); err == nil {
		t.Fatal("a stop reached a charger that is gone")
	}
	profiles := len(cp.Calls("SetChargingProfile"))
	must(t, cp.Connect()) // without a boot
	settled(t, cp)
	wantState(t, s, charger.ModeCharging, false)
	if len(cp.Calls("SetChargingProfile")) == profiles {
		t.Fatal("the limit was not set again")
	}
	if a := one(t, s).Speed.LimitA; a != 9 {
		t.Fatalf("limit %d", a)
	}
	must(t, s.Command(t.Context(), key, charger.Pause))
	wantState(t, s, charger.ModeFinished, true)
}

// A new bridge process knows nothing: the charger's answers bring it back.
func TestBridgeRestartDuringACharge(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	must(t, limit(t, s, 9))
	must(t, command(t, s, charger.Resume))
	key := one(t, s).ID
	cp.Drop()

	next, url := start(t, testOptions())
	cp.URL = url
	must(t, cp.Connect())
	settled(t, cp)
	wantState(t, next, charger.ModeCharging, false)
	if c := one(t, next); c.ID != key || c.Speed.LimitA != 9 {
		t.Fatalf("charger %+v, speed %+v; id was %s", c, c.Speed, key)
	}
	must(t, command(t, next, charger.Pause))
	must(t, command(t, next, charger.Resume))
}

// Paused before the restart: the plan must still be able to go on.
func TestBridgeRestartWhilePaused(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	must(t, command(t, s, charger.Resume))
	must(t, command(t, s, charger.Pause))
	cp.Drop()
	next, url := start(t, testOptions())
	cp.URL = url
	must(t, cp.Connect())
	settled(t, cp)
	wantState(t, next, charger.ModeFinished, true)
}

// A charger that restarted has lost its transaction.
func TestChargerRestart(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	must(t, command(t, s, charger.Resume))
	cp.Drop()
	again := &ocpptest.ChargePoint{URL: url, ID: testID, Password: testPassword}
	must(t, again.Connect())
	defer again.Drop()
	must(t, again.Plug()) // Preparing only
	must(t, again.Boot())
	settled(t, again)
	wantState(t, s, charger.ModeRequesting, false)
	must(t, command(t, s, charger.Resume))
}

// The connection in use stays while it answers; a dead one makes room.
func TestSecondConnectionWithTheSameID(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	second := &ocpptest.ChargePoint{URL: url, ID: testID, Password: testPassword}
	wantError(t, second.Connect(), "HTTP 409")
	must(t, command(t, s, charger.Resume)) // still the first one's
	if len(second.Calls("")) != 0 || cp.Amps() == 0 {
		t.Fatal("the second connection got the command")
	}
	cp.Drop()

	// One that no longer answers: a socket nobody reads.
	h := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+testPassword))}}
	dead, _, err := (&websocket.Dialer{Subprotocols: []string{"ocpp1.6"}}).Dial(url+testID, h)
	must(t, err)
	defer func() { _ = dead.Close() }()
	must(t, second.Connect())
	second.Drop()
}

func TestRefusedConnections(t *testing.T) {
	output := logs(t)
	o := testOptions()
	o.PathPrefix = "/secret-path/ocpp/"
	s, url := start(t, o)
	good := url + "secret-path/ocpp/"
	for _, tc := range []struct{ name, url, id, password, want string }{
		{"wrong password", good, testID, "wrong-password-123", "HTTP 401"},
		{"no password", good, testID, "", "HTTP 401"},
		{"unknown id", good, "UNKNOWNCHARGER99", testPassword, "HTTP 401"},
		{"id in another case", good, strings.ToLower(testID), testPassword, "HTTP 401"},
		{"no id", good, "", testPassword, "HTTP 401"},
		{"no prefix", url, testID, testPassword, "HTTP 401"},
		{"wrong prefix", url + "secret-path/", testID, testPassword, "HTTP 401"},
	} {
		cp := &ocpptest.ChargePoint{URL: tc.url, ID: tc.id, Password: tc.password}
		if err := cp.Connect(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
	}
	// What a proxy, or anyone, puts in these headers opens nothing.
	cp := &ocpptest.ChargePoint{URL: good, ID: testID, Header: http.Header{"X-Forwarded-For": {"127.0.0.1"}, "X-Forwarded-User": {testID}}}
	wantError(t, cp.Connect(), "HTTP 401")
	if n := len(s.list()); n != 0 {
		t.Fatalf("%d stations from refused connections", n)
	}
	cp = &ocpptest.ChargePoint{URL: good, ID: testID, Password: testPassword}
	must(t, cp.Connect())
	must(t, cp.Boot())
	cp.Drop()

	text := output()
	for _, secret := range []string{"secret-path", testPassword, "wrong-password-123", testID, "UNKNOWNCHARGER99",
		base64.StdEncoding.EncodeToString([]byte(testID + ":" + testPassword))} {
		if strings.Contains(text, secret) {
			t.Errorf("the log holds %q:\n%s", secret, text)
		}
	}
	for _, hint := range []string{"wrong password", "no password sent", "unknown charge point id …ER99", "wrong path"} {
		if !strings.Contains(text, hint) {
			t.Errorf("the log doesn't say %q:\n%s", hint, text)
		}
	}
}

// Many wrong attempts are cut short, and don't keep the charger out.
func TestManyFailedAttempts(t *testing.T) {
	s, url := start(t, testOptions())
	s.t.refuse = time.Second
	h := "http" + strings.TrimPrefix(url, "ws") + testID
	codes := make(chan int, 30)
	for range cap(codes) {
		go func() {
			res, err := http.Get(h)
			if err != nil {
				codes <- 0
				return
			}
			_ = res.Body.Close()
			codes <- res.StatusCode
		}()
	}
	eventually(t, "an attempt is cut short", func() bool { return <-codes == http.StatusTooManyRequests })
	cp := &ocpptest.ChargePoint{URL: url, ID: testID, Password: testPassword}
	must(t, cp.Connect())
	cp.Drop()
}

func TestSubprotocol(t *testing.T) {
	_, url := start(t, testOptions())
	cp := &ocpptest.ChargePoint{URL: url, ID: testID, Password: testPassword, Protocols: []string{"ocpp2.0.1"}}
	wantError(t, cp.Connect(), "HTTP 400")
	cp.Protocols = []string{"ocpp2.0.1", "ocpp1.6"} // "auto"
	must(t, cp.Connect())
	must(t, cp.Boot())
	cp.Drop()
}

func TestMalformedFrames(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	for _, f := range []string{"", "{", "[]", "[2]", `[2,"x"]`, `[2,"x","Heartbeat"]`, `["2","x","Heartbeat",{}]`, `[9,"x","y",{}]`, `[3,"unknown",{}]`} {
		must(t, cp.Raw([]byte(f)))
	}
	if _, err := cp.Send("StatusNotification", "not an object"); err == nil {
		t.Fatal("an unreadable payload was accepted")
	}
	if _, err := cp.Send("SomethingElse", map[string]any{}); err == nil {
		t.Fatal("an unknown action was accepted")
	}
	must(t, command(t, s, charger.Resume)) // it takes that
	for range maxStrikes {
		_ = cp.Raw([]byte("{"))
	}
	select {
	case <-cp.Gone():
	case <-time.After(2 * time.Second):
		t.Fatal("endless malformed frames are taken")
	}
}

func TestOversizedFrame(t *testing.T) {
	s, url := start(t, testOptions())
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	_ = cp.Raw([]byte(`[2,"x","DataTransfer",{"data":"` + strings.Repeat("x", maxMessage) + `"}]`))
	select {
	case <-cp.Gone():
	case <-time.After(2 * time.Second):
		t.Fatal("the connection survived")
	}
	must(t, cp.Connect())
	settled(t, cp)
	wantState(t, s, charger.ModeRequesting, false)
}

// Pings keep an idle connection open, and a silent one is noticed.
func TestIdleConnection(t *testing.T) {
	s, url := start(t, testOptions())
	s.t.silence = 300 * time.Millisecond
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	select {
	case <-cp.Gone():
		t.Fatal("an idle connection was closed")
	case <-time.After(800 * time.Millisecond):
	}
	cp.Drop()
	h := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+testPassword))}}
	dead, _, err := (&websocket.Dialer{}).Dial(url+testID, h)
	must(t, err)
	defer func() { _ = dead.Close() }()
	eventually(t, "the silent one counts as gone", func() bool {
		st := s.list()[0]
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.c == nil
	})
}

// ---- options ----

func TestNewFailsClosed(t *testing.T) {
	for name, change := range map[string]func(*Options){
		"no ids":         func(o *Options) { o.IDs = nil },
		"no password":    func(o *Options) { o.Password = "" },
		"short password": func(o *Options) { o.Password = "short" },
		"id with a path": func(o *Options) { o.IDs = []string{"a/b"} },
		"no id tag":      func(o *Options) { o.IDTag = "" },
		"below 6 A":      func(o *Options) { o.MinA = 5 },
		"max below min":  func(o *Options) { o.MaxA = 5 },
	} {
		o := testOptions()
		change(&o)
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	o := testOptions()
	o.IDs, o.Password, o.Insecure = nil, "", true
	if _, err := New(o); err != nil {
		t.Errorf("the explicit opt-out: %v", err)
	}
}

// Without a password a page in a browser on the network is still refused.
func TestInsecure(t *testing.T) {
	o := testOptions()
	o.IDs, o.Password, o.Insecure = nil, "", true
	s, url := start(t, o)
	cp := &ocpptest.ChargePoint{URL: url, ID: testID, Header: http.Header{"Origin": {"http://evil.example"}}}
	wantError(t, cp.Connect(), "HTTP 404")
	cp.Header = http.Header{"Origin": {"http://127.0.0.1"}} // the charger's own way
	must(t, cp.Connect())
	must(t, cp.Boot())
	wantState(t, s, charger.ModeDisconnected, false)
	cp.Drop()
	// A plain request leaves no charger behind.
	res, err := http.Get("http" + strings.TrimPrefix(url, "ws") + "SOMETHINGELSE")
	must(t, err)
	_ = res.Body.Close()
	if n := len(s.list()); n != 1 {
		t.Fatalf("%d stations", n)
	}
}

func TestReadOnly(t *testing.T) {
	o := testOptions()
	o.ReadOnly = true
	s, url := start(t, o)
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	wantState(t, s, charger.ModeRequesting, false)
	if one(t, s).Speed != nil {
		t.Fatal("a read-only bridge offers a limit")
	}
	for _, err := range []error{command(t, s, charger.Resume), command(t, s, charger.Pause), limit(t, s, 10)} {
		if !errors.Is(err, errReadOnly) {
			t.Fatalf("got %v", err)
		}
	}
	for _, c := range cp.Calls("") {
		if c.Action != "TriggerMessage" && c.Action != "GetConfiguration" {
			t.Errorf("sent %s %s", c.Action, c.Payload)
		}
	}
}

func TestCards(t *testing.T) {
	o := testOptions()
	o.Cards = []string{"A1B2C3D4"}
	s, url := start(t, o)
	cp := connected(t, s, url, true, ocpptest.Behaviour{})
	for tag, want := range map[string]string{"A1B2C3D4": accepted, "solar-planner": accepted, "FFFFFFFF": "Invalid"} {
		b, err := cp.Send("Authorize", map[string]any{"idTag": tag})
		must(t, err)
		if !strings.Contains(string(b), `"`+want+`"`) {
			t.Errorf("card %s: %s, want %s", tag, b, want)
		}
	}
}

// ---- readings ----

func TestMeterReadings(t *testing.T) {
	for name, tc := range map[string]struct {
		samples     string
		power, amps float64
	}{
		"total":        {`[{"value":"7000","measurand":"Power.Active.Import","unit":"W"},{"value":"10.5","measurand":"Current.Import","phase":"L2"}]`, 7000, 10.5},
		"kW, a number": {`[{"value":7.25,"measurand":"Power.Active.Import","unit":"kW"}]`, 7250, 7250. / 690},
		"per phase":    {`[{"value":"2000","measurand":"Power.Active.Import","phase":"L1"},{"value":"2100","measurand":"Power.Active.Import","phase":"L2-N"}]`, 4100, 4100. / 690},
		"only current": {`[{"value":"10","measurand":"Current.Import","phase":"L1"},{"value":"10","measurand":"Current.Import","phase":"L2"},{"value":"240","measurand":"Voltage","phase":"L1"}]`, 4700, 10},
		"at the start": {`[{"value":"0","measurand":"Power.Active.Import","context":"Transaction.Begin"},{"value":"5000","measurand":"Power.Active.Import"}]`, 5000, 5000. / 690},
		"nonsense":     {`[{"value":"NaN","measurand":"Power.Active.Import"},{"value":"x","measurand":"Current.Import"}]`, 0, 0},
	} {
		st := &station{opts: &Options{}, changed: make(chan struct{}), notify: func() {}, status: charging}
		var samples []sample
		if err := json.Unmarshal([]byte(tc.samples), &samples); err != nil {
			t.Fatal(err)
		}
		st.meter(5, samples)
		if st.powerW != tc.power || st.amps != tc.amps {
			t.Errorf("%s: %v W, %v A; want %v, %v", name, st.powerW, st.amps, tc.power, tc.amps)
		}
	}
}

// A reading that arrives after the stop doesn't bring the transaction back.
func TestLateReading(t *testing.T) {
	st := &station{opts: &Options{}, changed: make(chan struct{}), notify: func() {}, status: charging, tx: 5}
	st.stopTransaction(4, "Local") // an older one, sent late
	if st.tx != 5 {
		t.Fatal("another transaction's stop ended this one")
	}
	st.stopTransaction(5, "Remote")
	st.meter(5, nil)
	if st.tx != 0 {
		t.Fatal("the ended transaction came back")
	}
}

// ---- behind a proxy, and the whole way ----

// proxy is a reverse proxy that ends TLS, with the bridge on plain ws.
func TestBehindATLSProxy(t *testing.T) {
	o := testOptions()
	o.PathPrefix = "/ocpp"
	s, url := start(t, o)
	proxy := httptest.NewTLSServer(reverseProxy(t, "http"+strings.TrimPrefix(url, "ws")))
	defer proxy.Close()
	d := websocket.Dialer{Subprotocols: []string{"ocpp1.6"}, TLSClientConfig: proxy.Client().Transport.(*http.Transport).TLSClientConfig}
	h := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(testID+":"+testPassword))}}
	ws, res, err := d.Dial("wss"+strings.TrimPrefix(proxy.URL, "https")+"/ocpp/"+testID, h)
	if err != nil {
		t.Fatalf("%v %+v", err, res)
	}
	defer func() { _ = ws.Close() }()
	if ws.Subprotocol() != "ocpp1.6" {
		t.Fatalf("subprotocol %q", ws.Subprotocol())
	}
	must(t, ws.WriteMessage(websocket.TextMessage, []byte(`[2,"1","StatusNotification",{"connectorId":1,"errorCode":"NoError","status":"Available"}]`)))
	eventually(t, "the state through the proxy", func() bool { cs, err := s.Chargers(t.Context()); return err == nil && len(cs) == 1 })
	_, res, err = d.Dial("wss"+strings.TrimPrefix(proxy.URL, "https")+"/ocpp/"+testID, nil)
	if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a password through the proxy: %v %+v", err, res)
	}
}

func TestThroughTheHub(t *testing.T) {
	s, url := start(t, testOptions())
	h := charger.NewHub()
	web := httptest.NewServer(h)
	defer web.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Polls once an hour: what follows arrives because it changed.
		charger.Run(ctx, charger.Options{URL: web.URL, Name: "test", Source: s, Poll: time.Hour, Changed: s.Changed()})
	}()
	defer func() { cancel(); <-done; h.DropAll() }()
	mode := func(want int) func() bool {
		return func() bool {
			cs, err := h.Chargers(ctx)
			return err == nil && len(cs) == 1 && cs[0].OperatingMode == want
		}
	}
	cp := connected(t, s, url, false, ocpptest.Behaviour{})
	eventually(t, "no car", mode(charger.ModeDisconnected))
	must(t, cp.Plug())
	eventually(t, "waiting", mode(charger.ModeRequesting))
	cs, _ := h.Chargers(ctx)
	if strings.Contains(cs[0].ID+cs[0].Name, testID) {
		t.Fatalf("the OCPP id is told on: %+v", cs[0])
	}
	must(t, h.Command(ctx, cs[0].ID, charger.Resume))
	eventually(t, "charging", mode(charger.ModeCharging))
	must(t, h.SetLimit(ctx, cs[0].ID, 7))
	eventually(t, "the limit", func() bool { cs, err := h.Chargers(ctx); return err == nil && cs[0].Speed.LimitA == 7 })
	must(t, h.Command(ctx, cs[0].ID, charger.Pause))
	eventually(t, "paused", mode(charger.ModeFinished))
	cp.Drop()
	eventually(t, "the loss", func() bool {
		_, err := h.Chargers(ctx)
		return err != nil && strings.Contains(err.Error(), "not connected to the bridge")
	})
}

func reverseProxy(t *testing.T, target string) http.Handler {
	t.Helper()
	u, err := url.Parse(target)
	must(t, err)
	return &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u); r.SetXForwarded() }}
}
