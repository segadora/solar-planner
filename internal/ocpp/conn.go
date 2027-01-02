package ocpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// The frames of OCPP-J: [2, id, action, payload], [3, id, payload] and
// [4, id, code, description, details].
const (
	frameCall   = 2
	frameResult = 3
	frameError  = 4
)

// CallError is a request answered with an error instead of a result.
type CallError struct{ Code, Description string }

func (e *CallError) Error() string {
	if e.Description == "" {
		return e.Code
	}
	return e.Code + ": " + clip(e.Description)
}

var (
	errClosed    = errors.New("the charger disconnected")
	errMalformed = errors.New("malformed frame")
)

type frame struct {
	kind    int
	id      string
	action  string // of a call
	payload json.RawMessage
	err     *CallError
}

// parseFrame reads a frame. A malformed one whose id could be read comes back
// with it, so it can be answered.
func parseFrame(b []byte) (frame, error) {
	var parts []json.RawMessage
	var f frame
	if json.Unmarshal(b, &parts) != nil || len(parts) < 3 {
		return f, errMalformed
	}
	if json.Unmarshal(parts[0], &f.kind) != nil || json.Unmarshal(parts[1], &f.id) != nil || f.id == "" || len(f.id) > 64 {
		return frame{}, errMalformed
	}
	switch f.kind {
	case frameCall:
		if len(parts) != 4 || json.Unmarshal(parts[2], &f.action) != nil || f.action == "" {
			return f, errMalformed
		}
		f.payload = parts[3]
	case frameResult:
		f.payload = parts[2]
	case frameError:
		f.err = &CallError{}
		_ = json.Unmarshal(parts[2], &f.err.Code)
		if len(parts) > 3 {
			_ = json.Unmarshal(parts[3], &f.err.Description)
		}
	default:
		return f, errMalformed
	}
	return f, nil
}

// conn is one connection of a charge point.
type conn struct {
	ws      *websocket.Conn
	timeout time.Duration // for an answer
	writeMu sync.Mutex
	// turn holds the one request that may be outstanding (OCPP-J 4.1.1).
	turn chan struct{}
	seen atomic.Int64 // frames and pongs received
	done chan struct{}

	mu      sync.Mutex
	seq     int
	pending map[string]chan frame
}

func newConn(ws *websocket.Conn, timeout time.Duration) *conn {
	return &conn{ws: ws, timeout: timeout, turn: make(chan struct{}, 1), done: make(chan struct{}), pending: map[string]chan frame{}}
}

func (c *conn) write(parts ...any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return c.ws.WriteJSON(parts)
}

func (c *conn) ping() error {
	return c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait))
}

// alive asks the other end for a sign of life.
func (c *conn) alive(within time.Duration) bool {
	before := c.seen.Load()
	if c.ping() != nil {
		return false
	}
	end := time.After(within)
	for {
		select {
		case <-c.done:
			return false
		case <-end:
			return c.seen.Load() != before
		case <-time.After(20 * time.Millisecond):
			if c.seen.Load() != before {
				return true
			}
		}
	}
}

// call sends a request and decodes the answer into res (nil to ignore it).
func (c *conn) call(ctx context.Context, action string, req, res any) error {
	select {
	case c.turn <- struct{}{}:
	case <-c.done:
		return errClosed
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", action, ctx.Err())
	}
	defer func() { <-c.turn }()

	reply := make(chan frame, 1)
	c.mu.Lock()
	c.seq++
	id := strconv.Itoa(c.seq)
	c.pending[id] = reply
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.write(frameCall, id, action, req); err != nil {
		// A socket that fails a write is gone, whether or not the reader
		// has seen it yet (c.done): the caller must treat it as closed,
		// not as a charger that refused or lost something.
		var ne net.Error
		if errors.As(err, &ne) || errors.Is(err, websocket.ErrCloseSent) {
			return fmt.Errorf("%s: %w (%v)", action, errClosed, err)
		}
		return fmt.Errorf("%s: %w", action, err)
	}
	timeout := time.NewTimer(c.timeout)
	defer timeout.Stop()
	select {
	case f := <-reply:
		if f.err != nil {
			return fmt.Errorf("%s: the charger answered %w", action, f.err)
		}
		if res == nil {
			return nil
		}
		if err := json.Unmarshal(f.payload, res); err != nil {
			return fmt.Errorf("%s: unreadable answer", action)
		}
		return nil
	case <-c.done:
		return errClosed
	case <-timeout.C:
		return fmt.Errorf("%s: no answer from the charger", action)
	case <-ctx.Done():
		return fmt.Errorf("%s: no answer from the charger: %w", action, ctx.Err())
	}
}

// answered hands an answer to the call waiting for it; a late one is dropped.
func (c *conn) answered(f frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reply := c.pending[f.id]; reply != nil {
		reply <- f
		delete(c.pending, f.id)
	}
}

// clip shortens a text from the charger to one that fits a log line.
func clip(s string) string {
	r := []rune(s)
	for i, c := range r {
		if c < ' ' {
			r[i] = ' '
		}
	}
	if len(r) > 100 {
		return string(r[:99]) + "…"
	}
	return string(r)
}
