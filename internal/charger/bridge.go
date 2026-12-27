package charger

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Options configure a bridge.
type Options struct {
	URL    string // solar-planner's address, e.g. http://web:8080
	Name   string // the bridge's name; a second one with it replaces the first
	Source Source

	// Poll is how often the chargers are read (default 30 s), PollConnected
	// while a car is plugged in (default Poll). After a command they are read
	// again after each of FollowUp. Retry is the first wait before
	// reconnecting (default 1 s), doubling up to 30 s.
	Poll          time.Duration
	PollConnected time.Duration
	FollowUp      []time.Duration
	Retry         time.Duration

	// Changed, for a source that is told about changes instead of polling
	// for them, makes the bridge read it at once.
	Changed <-chan struct{}
}

// sourceTimeout bounds one read or command at the charger make.
const sourceTimeout = 20 * time.Second

const maxRetry = 30 * time.Second

// maxBackoff is the longest wait between reads of a source that keeps
// failing: a wrong password must not be tried every Poll forever.
const maxBackoff = 10 * time.Minute

// Run keeps a connection to solar-planner until ctx ends: it reports the
// chargers and carries out the commands it is sent. The chargers are only read
// while connected.
func Run(ctx context.Context, o Options) {
	if o.Poll <= 0 {
		o.Poll = 30 * time.Second
	}
	if o.PollConnected <= 0 {
		o.PollConnected = o.Poll
	}
	if o.Retry <= 0 {
		o.Retry = time.Second
	}
	wait, lastErr := o.Retry, ""
	for ctx.Err() == nil {
		connectedAt := time.Now()
		err := session(ctx, o)
		if ctx.Err() != nil {
			return
		}
		if time.Since(connectedAt) > time.Minute {
			wait, lastErr = o.Retry, ""
		}
		// A server that is down answers the same every time: said once.
		if msg := err.Error(); msg != lastErr {
			log.Printf("not connected to solar-planner, retrying: %v", err)
			lastErr = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, max(maxRetry, o.Retry))
	}
}

func endpoint(base string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("%q is not an http(s) address", base)
	}
	u.Path += Path
	return u.String(), nil
}

// session is one connection, until it fails or ctx ends.
func session(ctx context.Context, o Options) error {
	target, err := endpoint(o.URL)
	if err != nil {
		return err
	}
	ws, res, err := websocket.DefaultDialer.DialContext(ctx, target, nil)
	if err != nil {
		if res != nil && res.StatusCode != http.StatusSwitchingProtocols {
			return fmt.Errorf("%w (HTTP %d)", err, res.StatusCode)
		}
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	defer func() { _ = ws.Close() }()
	log.Print("connected to solar-planner")

	c := &conn{ws: ws}
	alive := func() { _ = ws.SetReadDeadline(time.Now().Add(readTimeout)) }
	ws.SetPingHandler(func(data string) error {
		alive()
		return ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
	})
	alive()

	commands := make(chan message, 16)
	ran := make(chan struct{}, 1)
	// Commands run one at a time, away from the reader, which must keep
	// answering pings.
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-commands:
				_ = c.write(run(ctx, o.Source, m))
				select {
				case ran <- struct{}{}:
				default:
				}
			}
		}
	})
	wg.Go(func() {
		defer func() { _ = ws.Close() }() // ends the reader
		var followUp []time.Duration
		lastErr, fails := "", 0
		for {
			status := message{Type: typeStatus, Bridge: o.Name}
			readCtx, done := context.WithTimeout(ctx, sourceTimeout)
			cs, err := o.Source.Chargers(readCtx)
			done()
			wait := o.Poll
			if err != nil {
				fails++
				status.Error = err.Error()
				if status.Error != lastErr {
					log.Printf("reading the chargers: %v", err)
				}
			} else {
				if lastErr != "" {
					log.Print("reading the chargers works again")
				}
				fails = 0
				status.Chargers = toWire(cs)
				for _, ch := range cs {
					if ch.Connected() {
						wait = o.PollConnected
					}
				}
			}
			lastErr = status.Error
			if ctx.Err() != nil || c.write(status) != nil {
				return
			}
			if fails > 1 {
				wait = min(o.Poll<<min(fails-1, 10), max(maxBackoff, o.Poll))
			}
			if len(followUp) > 0 {
				wait, followUp = followUp[0], followUp[1:]
			}
			next := time.After(wait)
		idle:
			for {
				// While backing off the error is sent again every Poll,
				// so the server knows the bridge is still there.
				var again <-chan time.Time
				if fails > 0 && wait > o.Poll {
					again = time.After(o.Poll)
				}
				select {
				case <-ctx.Done():
					return
				case <-ran:
					followUp = o.FollowUp
					break idle
				case <-next:
					break idle
				case <-o.Changed:
					break idle
				case <-again:
					if c.write(status) != nil {
						return
					}
				}
			}
		}
	})

	for {
		var m message
		if err := ws.ReadJSON(&m); err != nil {
			return fmt.Errorf("connection closed: %w", err)
		}
		alive()
		if m.Type == typeCommand {
			select {
			case commands <- m:
			default:
				_ = c.write(message{Type: typeResult, ID: m.ID, Error: "the bridge is busy"})
			}
		}
	}
}

func run(ctx context.Context, src Source, m message) message {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	res := message{Type: typeResult, ID: m.ID}
	var err error
	switch m.Action {
	case Resume, Pause:
		err = src.Command(ctx, m.Charger, m.Action)
	case limitAction:
		s, ok := src.(SpeedSource)
		if !ok {
			err = ErrNoSpeed
			break
		}
		err = s.SetLimit(ctx, m.Charger, m.Amps)
	default:
		err = fmt.Errorf("unknown action %q", m.Action)
	}
	if err != nil {
		res.Error, res.NoOp = err.Error(), errors.Is(err, ErrNoOp)
		log.Printf("%s %s: %v", m.Action, m.Charger, err)
		return res
	}
	res.OK = true
	log.Printf("%s %s: done", m.Action, m.Charger)
	return res
}
