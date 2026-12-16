// The read-only proxy: a Modbus TCP endpoint that forwards register reads to
// a real serial server but refuses every write with an exception. Staging
// points the inverter connection at it (a Service in front of cmd/
// modbus-proxy) instead of at the serial server itself, so a write cannot
// reach the inverter's registers over the staging connection even if
// CONTROL_ENABLED were on: defense in depth on top of App.ReadOnly.
//
// Reads pass through as-is; the downstream unit id is kept, so no unit
// configuration is needed (each unit gets its own serialized upstream
// connection, like a Client does). Writes and unknown function codes get
// exception 1 (illegal function: this server does not implement them)
// without touching the upstream; an upstream failure becomes exception 11
// (gateway target failed to respond), the code a serial server answers with
// when the RTU device behind it is unreachable.

package modbus

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// The exception codes the proxy answers with.
const (
	excIllegalFunction  = 1 // refused writes and unknown function codes
	excGatewayNoReponse = 11
)

// idleTimeout is how long a downstream connection may sit without a request
// before the proxy closes it. The client keeps its one connection across
// requests (a Client serializes them), and the app's live pages read every
// 5–10 s with long quiet stretches between, so this must outlast the client's
// silence — closing earlier shows up on the client as a broken pipe or EOF on
// its next request instead of an answer.
const idleTimeout = 5 * time.Minute

// Proxy is a read-only Modbus TCP proxy in front of one serial server. The
// zero value is usable with defaults; call Serve on a listener (cmd/
// modbus-proxy does, from a signal context).
type Proxy struct {
	// Upstream is host:port of the serial server to forward reads to (a bare
	// host gets the default port, like New).
	Upstream string
	// Timeout bounds one forwarded read (dial, write and read each).
	// Defaults to 5 s when zero.
	Timeout time.Duration

	// One upstream client per downstream unit id, created on first use;
	// guarded by mu. Each client keeps its own connection and serializes its
	// requests, like any other reader of the server.
	mu      sync.Mutex
	clients map[byte]*Client
}

// Serve accepts connections on ln until ctx is done, serving each with
// handle: reads forwarded upstream, writes refused. It returns ctx's error
// on shutdown.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		go p.serveConn(conn)
	}
}

// serveConn handles one downstream connection: requests until it closes or
// misbehaves (a bad frame just drops the connection, like a server given
// garbage).
func (p *Proxy) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	head := make([]byte, 7)
	for {
		// Waiting for the next request: a connection may idle far longer
		// than one request takes, so only the idle timeout applies here.
		_ = conn.SetDeadline(time.Now().Add(idleTimeout))
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		if head[2] != 0 || head[3] != 0 {
			return // not Modbus TCP
		}
		// length counts the unit id plus the PDU, at least a function code.
		length := int(head[4])<<8 | int(head[5])
		if length < 2 || length > 256 {
			return
		}
		pdu := make([]byte, length-1)
		if _, err := io.ReadFull(conn, pdu); err != nil {
			return
		}
		reply := p.handle(pdu, head[6])
		// The forwarded read inside handle carries its own deadline (the
		// upstream client's timeout); only the reply write is bounded here,
		// from after the round trip, not from the request's start.
		_ = conn.SetDeadline(time.Now().Add(p.reqTimeout()))
		out := []byte{head[0], head[1], 0, 0, byte((len(reply) + 1) >> 8), byte(len(reply) + 1), head[6]}
		if _, err := conn.Write(append(out, reply...)); err != nil {
			return
		}
	}
}

// handle answers one request PDU (without the unit id): reads go upstream,
// everything else is refused. The reply keeps the request's function code
// and the caller keeps the transaction and unit ids.
func (p *Proxy) handle(pdu []byte, unit byte) []byte {
	switch pdu[0] {
	case fcReadHolding, fcReadInput:
		addr := uint16(pdu[1])<<8 | uint16(pdu[2])
		n := uint16(pdu[3])<<8 | uint16(pdu[4])
		regs, err := p.clientFor(unit).read(context.Background(), pdu[0], addr, n)
		if err != nil {
			// The device's own exception (a read of registers it does not
			// implement) is forwarded; anything else (a dial or I/O error)
			// reads like an unreachable device behind a gateway.
			var ex *Exception
			if errors.As(err, &ex) {
				return []byte{pdu[0] | 0x80, ex.Code}
			}
			return []byte{pdu[0] | 0x80, excGatewayNoReponse}
		}
		out := make([]byte, 2, 2+len(regs)*2)
		out[0], out[1] = pdu[0], byte(len(regs)*2)
		for _, r := range regs {
			out = append(out, byte(r>>8), byte(r))
		}
		return out
	default:
		// Writes (0x06, 0x10) and every other function code: refused without
		// reaching the upstream.
		return []byte{pdu[0] | 0x80, excIllegalFunction}
	}
}

// clientFor returns the upstream client for a downstream unit id, creating
// it on first use.
func (p *Proxy) clientFor(unit byte) *Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clients == nil {
		p.clients = map[byte]*Client{}
	}
	c, ok := p.clients[unit]
	if !ok {
		c = New(p.Upstream, unit)
		if p.Timeout > 0 {
			c.Timeout = p.Timeout
		}
		p.clients[unit] = c
	}
	return c
}

func (p *Proxy) reqTimeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return timeout
}
