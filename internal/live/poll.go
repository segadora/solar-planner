package live

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Poller serves a value that has to be read (polled) rather than streamed —
// the inverter's settings and its raw registers — live over a WebSocket. It
// reads only while at least one page is connected, once for all of them:
// the inverter sits on a slow RS485 bus that the recorder shares. A new page
// gets the latest read at once; Kick reads again now (after a write).
//
// Messages to the browser (JSON):
//
//	{"type":"data","at":1700000000000,"data":{...}}
//	{"type":"error","at":1700000000000,"error":"..."}
//
// An error leaves the page showing its last data.
type Poller struct {
	every   time.Duration
	timeout time.Duration
	fetch   func(ctx context.Context) (any, error)

	mu      sync.Mutex
	clients map[*pollClient]struct{}
	last    []byte             // the latest message, sent to a page as it connects
	cancel  context.CancelFunc // non-nil while the read loop runs
	kick    chan struct{}
}

type pollClient struct{ send chan []byte }

type pollMessage struct {
	Type  string `json:"type"`
	At    int64  `json:"at"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

// NewPoller reads with fetch every interval while a page is connected; one
// read may take at most timeout.
func NewPoller(every, timeout time.Duration, fetch func(ctx context.Context) (any, error)) *Poller {
	return &Poller{every: every, timeout: timeout, fetch: fetch,
		clients: map[*pollClient]struct{}{}, kick: make(chan struct{}, 1)}
}

// Kick asks for a read now (when a page is connected); a read already asked
// for is not doubled.
func (p *Poller) Kick() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *Poller) add(c *pollClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clients[c] = struct{}{}
	if p.last != nil {
		c.send <- p.last
	}
	if p.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		p.cancel = cancel
		go p.loop(ctx)
	}
}

func (p *Poller) remove(c *pollClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.clients[c]; !ok {
		return
	}
	delete(p.clients, c)
	if len(p.clients) == 0 && p.cancel != nil {
		p.cancel()
		p.cancel = nil
		// The next page reads afresh rather than seeing a value from
		// whenever the last one closed.
		p.last = nil
	}
}

// loop reads now, then every interval or on a kick, until cancelled.
func (p *Poller) loop(ctx context.Context) {
	t := time.NewTicker(p.every)
	defer t.Stop()
	select { // a kick from while no page was connected: this read covers it
	case <-p.kick:
	default:
	}
	for {
		p.read(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.kick:
			t.Reset(p.every)
		}
	}
}

func (p *Poller) read(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, p.timeout)
	data, err := p.fetch(rctx)
	cancel()
	if ctx.Err() != nil {
		return // the last page left during the read
	}
	m := pollMessage{Type: "data", At: time.Now().UnixMilli(), Data: data}
	if err != nil {
		m = pollMessage{Type: "error", At: m.At, Error: err.Error()}
	}
	b, err := json.Marshal(m)
	if err != nil {
		log.Printf("live poll: %v", err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if m.Type == "data" {
		p.last = b
	}
	for c := range p.clients {
		select {
		case c.send <- b:
		default: // a page that doesn't keep up skips a read; the next one replaces it
		}
	}
}

// ServeHTTP is the WebSocket endpoint.
func (p *Poller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already replied
	}
	c := &pollClient{send: make(chan []byte, 4)}
	p.add(c)
	done := make(chan struct{})

	go func() { // writer
		ping := time.NewTicker(pingEvery)
		defer func() { ping.Stop(); _ = conn.Close() }()
		for {
			select {
			case <-done:
				return
			case b := <-c.send:
				_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
				if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
					p.remove(c)
					return
				}
			case <-ping.C:
				_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					p.remove(c)
					return
				}
			}
		}
	}()

	// Reader: the page sends nothing; this handles pongs and close.
	conn.SetReadLimit(512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * pingEvery))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(2 * pingEvery)) })
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	p.remove(c)
	close(done)
}
