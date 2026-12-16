package modbus

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeServer is a minimal Modbus TCP endpoint. handle sees the request PDU
// (without the unit id) and returns the reply PDU, or nil to close the
// connection without replying.
type fakeServer struct {
	handle func(pdu []byte, unit byte) []byte
	ln     net.Listener
	wg     sync.WaitGroup
	closed atomic.Bool
	// conns counts accepted connections, to test the redial.
	conns atomic.Int32

	mu   sync.Mutex
	open []net.Conn // every accepted connection, closed on cleanup
	// replyUnit, when non-zero, is sent as the reply's unit id instead of
	// the request's (a server answering for the wrong slave).
	replyUnit byte
}

func newFakeServer(t *testing.T, handle func(pdu []byte, unit byte) []byte) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{handle: handle, ln: ln}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(func() {
		s.closed.Store(true)
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.open {
			_ = c.Close()
		}
		s.open = nil
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

func (s *fakeServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.open = append(s.open, conn)
		s.mu.Unlock()
		s.conns.Add(1)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { _ = conn.Close() }()
			for {
				head := make([]byte, 7)
				if err := readFull(conn, head); err != nil {
					return
				}
				length := int(head[4])<<8 | int(head[5])
				pdu := make([]byte, length-1)
				if err := readFull(conn, pdu); err != nil {
					return
				}
				unit := head[6]
				if s.replyUnit != 0 {
					unit = s.replyUnit
				}
				reply := s.handle(pdu, unit)
				if reply == nil {
					return // close without a reply
				}
				out := []byte{head[0], head[1], 0, 0, byte((len(reply) + 1) >> 8), byte(len(reply) + 1), unit}
				if _, err := conn.Write(append(out, reply...)); err != nil {
					return
				}
			}
		}()
	}
}

// addr is the server's address for a client.
func (s *fakeServer) addr() string { return s.ln.Addr().String() }

// echo implements the read/write function codes against a register bank:
// holding and input registers at 0.., writes into the holding bank.
func echo(holding, input *[]uint16) func([]byte, byte) []byte {
	return func(pdu []byte, _ byte) []byte {
		switch pdu[0] {
		case fcReadHolding, fcReadInput:
			addr := uint16(pdu[1])<<8 | uint16(pdu[2])
			n := uint16(pdu[3])<<8 | uint16(pdu[4])
			bank := *holding
			if pdu[0] == fcReadInput {
				bank = *input
			}
			out := []byte{pdu[0], byte(n * 2)}
			for i := uint16(0); i < n; i++ {
				v := bank[addr+i]
				out = append(out, byte(v>>8), byte(v))
			}
			return out
		case fcWriteSingle:
			addr := uint16(pdu[1])<<8 | uint16(pdu[2])
			v := uint16(pdu[3])<<8 | uint16(pdu[4])
			for len(*holding) <= int(addr) {
				*holding = append(*holding, 0)
			}
			(*holding)[addr] = v
			return pdu // the echo
		case fcWriteMultiple:
			addr := uint16(pdu[1])<<8 | uint16(pdu[2])
			n := int(uint16(pdu[3])<<8 | uint16(pdu[4]))
			for i := 0; i < n; i++ {
				off := 6 + i*2
				v := uint16(pdu[off])<<8 | uint16(pdu[off+1])
				for len(*holding) <= int(addr)+i {
					*holding = append(*holding, 0)
				}
				(*holding)[int(addr)+i] = v
			}
			return pdu[:5]
		}
		return []byte{pdu[0] | 0x80, 4} // server device failure
	}
}

func TestReadDecode(t *testing.T) {
	holding := []uint16{1000, 65535, 42}
	input := []uint16{7, 8, 9, 10}
	s := newFakeServer(t, echo(&holding, &input))
	c := New(s.addr(), 1)

	got, err := c.ReadInput(context.Background(), 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !gotEqual(got, input) {
		t.Fatalf("input: %v", got)
	}
	got, err = c.ReadHolding(context.Background(), 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !gotEqual(got, holding) {
		t.Fatalf("holding: %v", got)
	}
	// A window into the middle, not just from 0.
	got, err = c.ReadInput(context.Background(), 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !gotEqual(got, input[1:3]) {
		t.Fatalf("window: %v", got)
	}
}

func gotEqual(a, b []uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestWrite(t *testing.T) {
	holding := []uint16{0, 0, 0}
	input := []uint16{0}
	s := newFakeServer(t, echo(&holding, &input))
	c := New(s.addr(), 1)

	if err := c.WriteRegister(context.Background(), 1, 5000); err != nil {
		t.Fatal(err)
	}
	if holding[1] != 5000 {
		t.Fatalf("single write: %v", holding)
	}
	if err := c.WriteRegisters(context.Background(), 0, []uint16{10, 20, 30}); err != nil {
		t.Fatal(err)
	}
	if !gotEqual(holding[:3], []uint16{10, 20, 30}) {
		t.Fatalf("multi write: %v", holding)
	}
	// The write is readable back through the same connection.
	got, err := c.ReadHolding(context.Background(), 0, 3)
	if err != nil || !gotEqual(got, []uint16{10, 20, 30}) {
		t.Fatalf("read back: %v, %v", got, err)
	}
}

func TestException(t *testing.T) {
	s := newFakeServer(t, func(pdu []byte, _ byte) []byte {
		return []byte{pdu[0] | 0x80, 2} // illegal data address
	})
	c := New(s.addr(), 1)

	err := c.WriteRegister(context.Background(), 0, 1)
	var ex *Exception
	if !errors.As(err, &ex) || ex.Function != fcWriteSingle || ex.Code != 2 {
		t.Fatalf("want exception 2, got %v", err)
	}
	if _, err := c.ReadInput(context.Background(), 0, 1); !errors.As(err, &ex) || ex.Function != fcReadInput {
		t.Fatalf("read: want exception, got %v", err)
	}
	// The out-of-range count never reaches the wire.
	if _, err := c.ReadInput(context.Background(), 0, 126); err == nil {
		t.Fatal("count 126 accepted")
	}
}

func TestWrongUnit(t *testing.T) {
	holding, input := []uint16{0}, []uint16{0}
	s := newFakeServer(t, echo(&holding, &input))
	s.replyUnit = 9 // answers as another slave than the one addressed
	c := New(s.addr(), 1)
	if _, err := c.ReadInput(context.Background(), 0, 1); err == nil {
		t.Fatal("wrong unit id accepted")
	}
	// The same server answering as unit 1 works.
	c2 := New(s.addr(), 9)
	if _, err := c2.ReadInput(context.Background(), 0, 1); err != nil {
		t.Fatalf("right unit id rejected: %v", err)
	}
}

func TestRedial(t *testing.T) {
	holding := []uint16{5}
	input := []uint16{0}
	var handled atomic.Int32
	s := newFakeServer(t, func(pdu []byte, unit byte) []byte {
		// Answer everything except the very first request, which closes the
		// connection without a reply: the client has to redial.
		if handled.Add(1) == 1 {
			return nil
		}
		return echo(&holding, &input)(pdu, unit)
	})
	c := New(s.addr(), 1)
	// The first request fails: the server closed the connection instead of
	// replying. The second has to redial and succeed.
	if _, err := c.ReadInput(context.Background(), 0, 1); err == nil {
		t.Fatal("expected the killed connection to error")
	}
	if _, err := c.ReadInput(context.Background(), 0, 1); err != nil {
		t.Fatalf("no redial: %v", err)
	}
	if s.conns.Load() < 2 {
		t.Fatalf("the connection was reused, %d conns", s.conns.Load())
	}
}

func TestTimeout(t *testing.T) {
	s := newFakeServer(t, func([]byte, byte) []byte {
		time.Sleep(300 * time.Millisecond)
		return []byte{fcReadInput, 2, 0, 0}
	})
	c := New(s.addr(), 1)
	c.Timeout = 100 * time.Millisecond
	start := time.Now()
	if _, err := c.ReadInput(context.Background(), 0, 1); err == nil {
		t.Fatal("no timeout")
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatal("timeout took too long")
	}
}

func TestContextDeadline(t *testing.T) {
	s := newFakeServer(t, func([]byte, byte) []byte {
		time.Sleep(300 * time.Millisecond)
		return []byte{fcReadInput, 2, 0, 0}
	})
	c := New(s.addr(), 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.ReadInput(ctx, 0, 1); err == nil {
		t.Fatal("no context deadline")
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatal("context deadline ignored")
	}
}

func TestConcurrent(t *testing.T) {
	holding := []uint16{1, 2, 3}
	input := []uint16{4, 5, 6}
	s := newFakeServer(t, echo(&holding, &input))
	c := New(s.addr(), 1)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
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

func TestAddrPort(t *testing.T) {
	if c := New("192.168.1.50", 1); c.Addr != "192.168.1.50:"+DefaultPort {
		t.Fatalf("bare host: %s", c.Addr)
	}
	if c := New("192.168.1.50:1502", 1); c.Addr != "192.168.1.50:1502" {
		t.Fatalf("host:port changed: %s", c.Addr)
	}
}

func Example() {
	c := New("192.168.1.50", 1)
	defer c.Close()
	regs, err := c.ReadInput(context.Background(), 1, 2)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(regs[0])
}
