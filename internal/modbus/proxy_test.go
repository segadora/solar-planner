package modbus

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

// startProxy runs a Proxy in front of upstream for the test and returns its
// address to connect a Client to.
func startProxy(t *testing.T, upstream string) (addr string, stop func()) {
	return startProxyTimeout(t, upstream, time.Second)
}

func startProxyTimeout(t *testing.T, upstream string, timeout time.Duration) (addr string, stop func()) {
	t.Helper()
	p := &Proxy{Upstream: upstream, Timeout: timeout}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("proxy: %v", err)
		}
	})
	return ln.Addr().String(), cancel
}

func TestProxyForwardsReads(t *testing.T) {
	holding := []uint16{1000, 65535, 42}
	input := []uint16{7, 8, 9, 10}
	up := newFakeServer(t, echo(&holding, &input))
	proxyAddr, _ := startProxy(t, up.addr())
	c := New(proxyAddr, 1)

	got, err := c.ReadHolding(context.Background(), 0, 3)
	if err != nil || !gotEqual(got, holding) {
		t.Fatalf("holding: %v, %v", got, err)
	}
	got, err = c.ReadInput(context.Background(), 0, 4)
	if err != nil || !gotEqual(got, input) {
		t.Fatalf("input: %v, %v", got, err)
	}
	// A window into the middle, like a read again in chunks after an
	// exception span.
	got, err = c.ReadInput(context.Background(), 1, 2)
	if err != nil || !gotEqual(got, input[1:3]) {
		t.Fatalf("window: %v, %v", got, err)
	}
}

func TestProxyRefusesWrites(t *testing.T) {
	holding := []uint16{0, 0, 0}
	input := []uint16{0}
	up := newFakeServer(t, echo(&holding, &input))
	proxyAddr, _ := startProxy(t, up.addr())
	c := New(proxyAddr, 1)

	// Both write function codes come back as exceptions without being
	// forwarded.
	err := c.WriteRegister(context.Background(), 1, 5000)
	var ex *Exception
	if !errors.As(err, &ex) || ex.Function != fcWriteSingle || ex.Code != excIllegalFunction {
		t.Fatalf("single write: want exception 1, got %v", err)
	}
	err = c.WriteRegisters(context.Background(), 0, []uint16{10, 20, 30})
	if !errors.As(err, &ex) || ex.Function != fcWriteMultiple || ex.Code != excIllegalFunction {
		t.Fatalf("multi write: want exception 1, got %v", err)
	}
	// The upstream register bank is untouched, and reads still work through
	// the same connection (the proxy does not drop it on a refused write).
	if got, err := c.ReadHolding(context.Background(), 0, 3); err != nil || !gotEqual(got, holding) {
		t.Fatalf("holding after writes: %v, %v", got, err)
	}
}

func TestProxyRefusesUnknownFunction(t *testing.T) {
	up := newFakeServer(t, echo(new([]uint16), new([]uint16)))
	proxyAddr, _ := startProxy(t, up.addr())
	c := New(proxyAddr, 1)

	// A raw request with a function code neither a read nor a write.
	_, err := c.roundTrip(context.Background(), []byte{5, 0, 0})
	var ex *Exception
	if !errors.As(err, &ex) || ex.Function != 5 || ex.Code != excIllegalFunction {
		t.Fatalf("want exception 1 on function 5, got %v", err)
	}
}

func TestProxyUpstreamUnreachable(t *testing.T) {
	// No upstream at all: reads read like an unreachable device behind a
	// gateway (exception 11), not like an I/O error.
	proxyAddr, _ := startProxy(t, "127.0.0.1:1")
	c := New(proxyAddr, 1)
	_, err := c.ReadInput(context.Background(), 0, 1)
	var ex *Exception
	if !errors.As(err, &ex) || ex.Function != fcReadInput || ex.Code != excGatewayNoReponse {
		t.Fatalf("want exception 11, got %v", err)
	}
}

func TestProxyUnitPassthrough(t *testing.T) {
	// The downstream unit id is kept: a client addressing unit 7 gets its own
	// upstream connection for unit 7 and works like one connected directly.
	holding := []uint16{3}
	input := []uint16{0}
	up := newFakeServer(t, echo(&holding, &input))
	proxyAddr, _ := startProxy(t, up.addr())

	c7 := New(proxyAddr, 7)
	if got, err := c7.ReadHolding(context.Background(), 0, 1); err != nil || got[0] != 3 {
		t.Fatalf("unit 7: %v, %v", got, err)
	}
	c1 := New(proxyAddr, 1)
	if _, err := c1.ReadInput(context.Background(), 0, 1); err != nil {
		t.Fatalf("unit 1: %v", err)
	}
	// Both connections stay alive (two entries in the proxy's client map).
	if got, err := c7.ReadHolding(context.Background(), 0, 1); err != nil || got[0] != 3 {
		t.Fatalf("unit 7 again: %v, %v", got, err)
	}
}

func TestProxyForwardsDeviceException(t *testing.T) {
	// The device's own exception (illegal data address, what an inverter
	// answers for registers it does not implement) passes through as such,
	// not as an upstream failure.
	up := newFakeServer(t, func(pdu []byte, _ byte) []byte {
		return []byte{pdu[0] | 0x80, 2}
	})
	proxyAddr, _ := startProxy(t, up.addr())
	c := New(proxyAddr, 1)
	_, err := c.ReadInput(context.Background(), 9999, 1)
	var ex *Exception
	if !errors.As(err, &ex) || ex.Code != 2 {
		t.Fatalf("want exception 2 forwarded, got %v", err)
	}
}

// TestProxyIdleConnectionSurvives: the client keeps its one connection
// across requests, and the app's live pages can be quiet far longer than one
// request takes (the register pages poll every 5–10 s). The proxy must not
// close a connection between requests: it used to enforce the request
// timeout as an idle timeout, and the next request then died on a broken
// pipe instead of an answer.
func TestProxyIdleConnectionSurvives(t *testing.T) {
	holding := []uint16{5}
	input := []uint16{0}
	up := newFakeServer(t, echo(&holding, &input))
	proxyAddr, _ := startProxyTimeout(t, up.addr(), 200*time.Millisecond)
	c := New(proxyAddr, 1)
	c.Timeout = time.Second

	if _, err := c.ReadInput(context.Background(), 0, 1); err != nil {
		t.Fatal(err)
	}
	// Quiet for far longer than the proxy's request timeout.
	time.Sleep(600 * time.Millisecond)
	if _, err := c.ReadInput(context.Background(), 0, 1); err != nil {
		t.Fatalf("the connection did not survive the quiet stretch: %v", err)
	}
}

// TestProxySlowUpstreamReplyStillAnswers: the reply write is bounded from
// after the upstream round trip, not from the request's start, so a slow
// upstream (an RTU round trip on a busy serial bus) does not eat the
// downstream deadline.
func TestProxySlowUpstreamReplyStillAnswers(t *testing.T) {
	holding := []uint16{7}
	input := []uint16{0}
	up := newFakeServer(t, func(pdu []byte, unit byte) []byte {
		time.Sleep(150 * time.Millisecond)
		return echo(&holding, &input)(pdu, unit)
	})
	proxyAddr, _ := startProxyTimeout(t, up.addr(), 200*time.Millisecond)
	c := New(proxyAddr, 1)
	c.Timeout = time.Second

	got, err := c.ReadHolding(context.Background(), 0, 1)
	if err != nil || len(got) != 1 || got[0] != 7 {
		t.Fatalf("read through a slow upstream: %v, %v", got, err)
	}
}

func TestProxyConcurrent(t *testing.T) {
	// Two downstream connections (what a staging rollout's two web pods are)
	// read through the proxy without mixed-up replies.
	holding := []uint16{1, 2, 3}
	input := []uint16{4, 5, 6}
	up := newFakeServer(t, echo(&holding, &input))
	proxyAddr, _ := startProxy(t, up.addr())
	a, b := New(proxyAddr, 1), New(proxyAddr, 1)
	var wg sync.WaitGroup
	for _, c := range []*Client{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				got, err := c.ReadInput(context.Background(), 0, 3)
				if err != nil {
					t.Errorf("read: %v", err)
					return
				}
				if !gotEqual(got, input) {
					t.Errorf("mixed-up reply: %v", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}
