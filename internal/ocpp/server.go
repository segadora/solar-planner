// Package ocpp is a small OCPP 1.6J central system: the server a charger
// connects to over a WebSocket. It knows no charger make. Server is a
// charger.SpeedSource, so a bridge (cmd/foxess-bridge) can hand it to
// charger.Run.
//
// It controls connector 1 of each charge point: start and stop with
// RemoteStartTransaction and RemoteStopTransaction, the current with
// SetChargingProfile. A command counts as done when the charger accepted it
// and then reported the state it leads to.
package ocpp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"solar-planner/internal/charger"
)

// Options configure a Server.
type Options struct {
	// IDs are the charge point ids that may connect, Password the Basic auth
	// password they send. Both are needed, unless Insecure is set.
	IDs      []string
	Password string
	// Insecure allows an empty IDs or Password, for a network where every
	// device is trusted. What is set is still checked.
	Insecure bool
	// PathPrefix is what comes before the id in the URL, e.g. "/ocpp".
	PathPrefix string

	// Name and Key start the name and the id solar-planner shows and stores.
	Name, Key string
	// IDTag is the card number a remote start is made with (at most 20
	// characters). Some chargers take only a card they know.
	IDTag string
	// Cards are the RFID cards accepted besides IDTag; empty accepts any.
	Cards []string
	// MinA and MaxA are the range of the speed limit, in amps per phase.
	MinA, MaxA int
	// MeterInterval is how often a charging charger reports its meter.
	MeterInterval time.Duration
	// ReadOnly reports the chargers and refuses every command.
	ReadOnly bool
}

const (
	subprotocol = "ocpp1.6"
	maxMessage  = 64 << 10
	writeWait   = 10 * time.Second
	heartbeat   = time.Minute
	maxStrikes  = 10 // malformed frames before the connection is closed
	maxConns    = 64 // open TCP connections
	maxStations = 8  // charge points without a list of IDs
	slowRefusal = 8  // refusals answered slowly at the same time
)

// timings are the waits, shorter in the tests.
type timings struct {
	command time.Duration // all of one command; below the 20 s of charger.Run
	call    time.Duration // one answer
	settle  time.Duration // for the car to draw current after a start
	recheck time.Duration // between readings while confirming a limit
	boot    time.Duration // for a BootNotification after connecting
	ping    time.Duration // keeps proxies and NAT from closing an idle connection
	silence time.Duration // without any sign of life
	probe   time.Duration // for a sign of life when a second connection comes
	refuse  time.Duration // before a refusal is answered
}

var defaultTimings = timings{command: 17 * time.Second, call: 8 * time.Second, settle: 8 * time.Second, recheck: 2 * time.Second,
	boot: 3 * time.Second, ping: 25 * time.Second, silence: 3 * time.Minute, probe: 5 * time.Second, refuse: time.Second}

// Server is the central system. It serves the charge points' connections.
type Server struct {
	opts    Options
	t       timings
	changed chan struct{}
	slow    chan struct{}

	mu       sync.Mutex
	stations map[string]*station
	refusals map[string]time.Time // when each reason was logged last
}

var _ charger.SpeedSource = (*Server)(nil)

// idRe is what an id may look like: it ends up in a URL.
var idRe = regexp.MustCompile(`^[A-Za-z0-9._:*+=|@-]{1,64}$`)

// New checks the options. It refuses a server anyone could connect to, unless
// Insecure says that is meant.
func New(o Options) (*Server, error) {
	if !o.Insecure && (len(o.IDs) == 0 || o.Password == "") {
		return nil, errors.New("the charge point ids and a password are needed")
	}
	for _, id := range o.IDs {
		if !idRe.MatchString(id) {
			return nil, errors.New("a charge point id has characters that don't fit in a URL, or is longer than 64")
		}
	}
	if o.Password != "" && (len(o.Password) < 16 || len(o.Password) > 40) {
		return nil, errors.New("the password must have 16 to 40 characters")
	}
	if o.PathPrefix = strings.Trim(o.PathPrefix, "/"); o.PathPrefix != "" {
		o.PathPrefix = "/" + o.PathPrefix
	}
	if o.IDTag == "" || len(o.IDTag) > 20 {
		return nil, errors.New("the id tag must have 1 to 20 characters")
	}
	if o.MinA < 6 || o.MaxA < o.MinA || o.MaxA > 80 {
		return nil, errors.New("the current limits must be at least 6 A, and the highest not below the lowest")
	}
	o.MeterInterval = cmp.Or(o.MeterInterval, 10*time.Second)
	return &Server{opts: o, t: defaultTimings, changed: make(chan struct{}, 1), slow: make(chan struct{}, slowRefusal),
		stations: map[string]*station{}, refusals: map[string]time.Time{}}, nil
}

// Changed signals that a charger's state changed (charger.Options.Changed).
func (s *Server) Changed() <-chan struct{} { return s.changed }

func (s *Server) signal() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// ---- charger.SpeedSource ----

func (s *Server) list() []*station {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*station, 0, len(s.stations))
	for _, st := range s.stations {
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b *station) int { return cmp.Compare(a.key, b.key) })
	return out
}

// Chargers is what the chargers last reported. It fails while one of them is
// not connected: a list without it would look like an unplugged car.
func (s *Server) Chargers(context.Context) ([]charger.Charger, error) {
	list := s.list()
	if len(list) == 0 {
		return nil, errors.New("no charger has connected to the bridge yet")
	}
	if n := len(s.opts.IDs); len(list) < n {
		return nil, fmt.Errorf("%d of %d chargers have connected to the bridge", len(list), n)
	}
	out := make([]charger.Charger, len(list))
	for i, st := range list {
		st.mu.Lock()
		c, status, since := st.c, st.status, st.offSince
		out[i] = st.view()
		st.mu.Unlock()
		switch {
		case c == nil && since.IsZero():
			return nil, fmt.Errorf("%s has not connected to the bridge", st.name)
		case c == nil:
			return nil, fmt.Errorf("%s is not connected to the bridge since %s", st.name, since.Format("15:04"))
		case status == "":
			return nil, fmt.Errorf("%s has not reported its state yet", st.name)
		}
	}
	return out, nil
}

var errReadOnly = errors.New("control is disabled in this bridge (CONTROL_ENABLED=false)")

func (s *Server) find(key string) (*station, error) {
	if s.opts.ReadOnly {
		return nil, errReadOnly
	}
	for _, st := range s.list() {
		if st.key == key {
			return st, nil
		}
	}
	return nil, errors.New("no such charger is connected to the bridge")
}

// Command starts or stops a charge.
func (s *Server) Command(ctx context.Context, key, action string) error {
	st, err := s.find(key)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.t.command)
	defer cancel()
	if action == charger.Resume {
		return st.resume(ctx)
	}
	return st.pause(ctx)
}

// SetLimit limits the current, for the running charge and the coming ones.
func (s *Server) SetLimit(ctx context.Context, key string, amps int) error {
	st, err := s.find(key)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.t.command)
	defer cancel()
	return st.setLimit(ctx, amps)
}

// ---- connections ----

// equal compares in a time that tells no more than the length.
func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// tail is the end of an id, enough to recognize it by without giving it away.
func tail(id string) string {
	if len(id) < 12 {
		return ""
	}
	return " …" + id[len(id)-4:]
}

// authorize finds the charge point id of a connection, or why it is refused.
// Nothing a proxy adds (X-Forwarded-*) is looked at. The reasons are for the
// log: they hold no path, password or whole id.
func (s *Server) authorize(r *http.Request) (id, reason string) {
	path := r.URL.Path
	i := strings.LastIndex(path, "/")
	if i < 0 {
		return "", "no path"
	}
	prefix, id := strings.TrimRight(path[:i], "/"), path[i+1:]
	if !equal(prefix, s.opts.PathPrefix) {
		return "", "wrong path before the charge point id"
	}
	if !idRe.MatchString(id) {
		return "", "no usable charge point id at the end of the path"
	}
	known := len(s.opts.IDs) == 0
	for _, k := range s.opts.IDs {
		if equal(k, id) {
			known = true
		}
	}
	if !known {
		return "", "unknown charge point id" + tail(id)
	}
	if s.opts.Password != "" {
		// OCPP says the user is the charge point id. It is not a secret and
		// chargers differ, so only the password counts.
		_, password, ok := r.BasicAuth()
		if !ok {
			return "", "no password sent (Basic auth)"
		}
		if !equal(password, s.opts.Password) {
			return "", "wrong password"
		}
	} else if !sameOrigin(r) {
		// Without a password a web page in someone's browser could pose as
		// the charger.
		return "", "the connection comes from a web page"
	}
	return id, ""
}

// sameOrigin allows no Origin, or this host's: some chargers send the address
// they connect to, without the port.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	host := r.Host
	if h, _, splitErr := net.SplitHostPort(r.Host); splitErr == nil {
		host = h
	}
	return err == nil && u.Hostname() != "" && strings.EqualFold(u.Hostname(), host)
}

// logRefusal logs each reason at most once a minute.
func (s *Server) logRefusal(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, at := range s.refusals {
		if now.Sub(at) >= time.Minute {
			delete(s.refusals, k)
		}
	}
	if _, ok := s.refusals[reason]; ok || len(s.refusals) >= 20 {
		return
	}
	s.refusals[reason] = now
	log.Printf("connection refused: %s", reason)
}

// refuse answers a connection that isn't authorized, the same whatever was
// wrong, and late, to make guessing slow. When many wait already it answers at
// once with 429. The right credentials are never locked out: behind a proxy
// every connection has the same address, so anyone could keep the charger out.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, reason string) {
	s.logRefusal(reason)
	w.Header().Set("Connection", "close")
	select {
	case s.slow <- struct{}{}:
		defer func() { <-s.slow }()
	default:
		http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
		return
	}
	select {
	case <-r.Context().Done():
	case <-time.After(s.t.refuse):
	}
	if s.opts.Password == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="ocpp"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// claim decides whether a new connection becomes the charge point's. While the
// present one answers a ping it stays: a second device with the same id cannot
// take a charger over. One that is dead (the charger lost its network and
// comes back) makes room.
func (s *Server) claim(id string) (st *station, reason string) {
	s.mu.Lock()
	st = s.stations[id]
	if st == nil {
		if len(s.opts.IDs) == 0 && len(s.stations) >= maxStations {
			s.mu.Unlock()
			return nil, "too many charge points"
		}
		sum := sha256.Sum256([]byte("solar-planner charge point " + id))
		st = &station{opts: &s.opts, t: &s.t, id: id, key: s.opts.Key + "-" + hex.EncodeToString(sum[:6]),
			name: s.opts.Name + tail(id), changed: make(chan struct{}), notify: s.signal}
		s.stations[id] = st
	}
	s.mu.Unlock()

	st.mu.Lock()
	old, busy := st.c, st.claiming
	if !busy {
		st.claiming = true
	}
	st.mu.Unlock()
	if busy {
		return nil, "the charge point is connecting already"
	}
	if old != nil && old.alive(s.t.probe) {
		st.unclaim()
		return nil, "the charge point is connected already"
	}
	if old != nil {
		_ = old.ws.Close()
	}
	return st, ""
}

func (st *station) unclaim() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.claiming = false
}

// forget undoes a claim that came to nothing.
func (s *Server) forget(st *station) {
	st.unclaim()
	s.mu.Lock()
	defer s.mu.Unlock()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.c == nil && st.offSince.IsZero() && !st.claiming {
		delete(s.stations, st.id)
	}
}

// ServeHTTP is a charge point's connection, for as long as it lasts.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, reason := s.authorize(r)
	if reason != "" {
		s.refuse(w, r, reason)
		return
	}
	offered := websocket.Subprotocols(r)
	if len(offered) > 0 && !slices.Contains(offered, subprotocol) {
		s.logRefusal("the charger doesn't offer OCPP 1.6J (" + clip(strings.Join(offered, ", ")) + "): choose 1.6 in its app")
		http.Error(w, "only "+subprotocol+" is supported", http.StatusBadRequest)
		return
	}
	st, reason := s.claim(id)
	if reason != "" {
		s.logRefusal(reason + tail(id))
		http.Error(w, reason, http.StatusConflict)
		return
	}
	// The origin was checked with the credentials.
	up := websocket.Upgrader{Subprotocols: []string{subprotocol}, HandshakeTimeout: writeWait, CheckOrigin: func(*http.Request) bool { return true }}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		s.forget(st)
		return // Upgrade has answered
	}
	s.serve(st, ws)
}

func (s *Server) serve(st *station, ws *websocket.Conn) {
	defer func() { _ = ws.Close() }()
	ws.SetReadLimit(maxMessage)
	c := newConn(ws, s.t.call)
	alive := func() {
		c.seen.Add(1)
		_ = ws.SetReadDeadline(time.Now().Add(s.t.silence))
	}
	alive()
	ws.SetPongHandler(func(string) error { alive(); return nil })
	pong := ws.PingHandler()
	ws.SetPingHandler(func(data string) error { alive(); return pong(data) })

	st.update(func() { st.c, st.claiming = c, false })
	log.Printf("%s: connected", st.name)
	booted := make(chan struct{}, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(c.done)
	wg.Go(func() {
		t := time.NewTicker(s.t.ping)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				_ = c.ping()
			}
		}
	})
	// A charger that starts boots first; one that only lost the connection
	// may say nothing at all.
	wg.Go(func() {
		wait := time.After(s.t.boot)
		for {
			select {
			case <-c.done:
				return
			case <-booted:
			case <-wait:
			}
			wait = nil
			st.setup(c)
		}
	})

	err := s.read(st, c, alive, booted)
	st.update(func() {
		if st.c == c {
			st.c, st.offSince = nil, time.Now()
		}
	})
	log.Printf("%s: disconnected: %v", st.name, err)
}

// read answers the charger until the connection fails.
func (s *Server) read(st *station, c *conn, alive func(), booted chan<- struct{}) error {
	strikes := 0
	for {
		kind, b, err := c.ws.ReadMessage()
		if err != nil {
			return err
		}
		alive()
		f, err := parseFrame(b)
		if err != nil || kind != websocket.TextMessage {
			// The connection stays: some chargers take minutes to come back.
			if strikes++; strikes >= maxStrikes {
				_ = c.ws.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "malformed frames"), time.Now().Add(writeWait))
				return errMalformed
			}
			if strikes == 1 {
				log.Printf("%s: malformed frame of %d bytes ignored", st.name, len(b))
			}
			if f.kind == frameCall {
				_ = c.write(frameError, f.id, "FormationViolation", "", struct{}{})
			}
			continue
		}
		if f.kind != frameCall {
			c.answered(f)
			continue
		}
		res, callErr := st.request(c, f.action, f.payload)
		if callErr != nil {
			err = c.write(frameError, f.id, callErr.Code, callErr.Description, struct{}{})
		} else {
			err = c.write(frameResult, f.id, res)
		}
		if err != nil {
			return err
		}
		if f.action == "BootNotification" {
			select {
			case booted <- struct{}{}:
			default:
			}
		}
	}
}

// Serve listens until ctx ends, then says goodbye to the chargers so they
// connect again soon.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		end, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for _, st := range s.list() {
			st.mu.Lock()
			c := st.c
			st.mu.Unlock()
			if c != nil {
				_ = c.ws.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseServiceRestart, ""), time.Now().Add(time.Second))
				_ = c.ws.Close()
			}
		}
		_ = srv.Shutdown(end)
	}()
	err := srv.Serve(&limitListener{Listener: l, slots: make(chan struct{}, maxConns)})
	if ctx.Err() != nil {
		<-stopped
		return nil
	}
	return err
}

// limitListener bounds the open connections; further ones wait.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitConn{Conn: c, release: sync.OnceFunc(func() { <-l.slots })}, nil
}

type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// timestamp is a time the way every charger can read it.
func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

var (
	txMu   sync.Mutex
	lastTx int
)

// nextTransaction is a transaction id no earlier run has used: the seconds
// since 1970, counted on.
func nextTransaction() int {
	txMu.Lock()
	defer txMu.Unlock()
	lastTx = max(lastTx+1, int(time.Now().Unix()))
	return lastTx
}
