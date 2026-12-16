package live

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialPoller(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func readPoll(t *testing.T, conn *websocket.Conn) pollMessage {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, b, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var m pollMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// One read loop for every page, only while a page is connected; a kick reads
// at once; an error is sent as such.
func TestPoller(t *testing.T) {
	var reads atomic.Int64
	var fail atomic.Bool
	p := NewPoller(time.Hour, time.Second, func(ctx context.Context) (any, error) {
		n := reads.Add(1)
		if fail.Load() {
			return nil, errors.New("inverter unreachable")
		}
		return map[string]int64{"n": n}, nil
	})
	srv := httptest.NewServer(p)
	defer srv.Close()

	a := dialPoller(t, srv)
	if m := readPoll(t, a); m.Type != "data" || m.Data.(map[string]any)["n"] != float64(1) {
		t.Fatalf("first page: %+v", m)
	}
	// A second page gets the latest read without another one.
	b := dialPoller(t, srv)
	if m := readPoll(t, b); m.Type != "data" || m.Data.(map[string]any)["n"] != float64(1) {
		t.Fatalf("second page: %+v", m)
	}
	if reads.Load() != 1 {
		t.Fatalf("%d reads for two pages", reads.Load())
	}

	p.Kick()
	for _, c := range []*websocket.Conn{a, b} {
		if m := readPoll(t, c); m.Data.(map[string]any)["n"] != float64(2) {
			t.Fatalf("after a kick: %+v", m)
		}
	}
	fail.Store(true)
	p.Kick()
	if m := readPoll(t, a); m.Type != "error" || m.Error != "inverter unreachable" {
		t.Fatalf("error: %+v", m)
	}

	// The last page leaving stops the reads.
	_ = a.Close()
	_ = b.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		stopped := p.cancel == nil && len(p.clients) == 0
		p.mu.Unlock()
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the read loop still runs without pages")
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := reads.Load()
	p.Kick()
	time.Sleep(50 * time.Millisecond)
	if reads.Load() != before {
		t.Fatal("read without a page")
	}
}
