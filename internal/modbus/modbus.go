// Package modbus is a small Modbus TCP client for talking to an inverter
// through an RS485-to-Ethernet serial server running as a Modbus TCP gateway
// (port 502; the server translates to RTU on the wire).
//
// It covers the function codes the inverter integration needs: read input
// registers (0x04), read holding registers (0x03), write a single register
// (0x06) and write multiple registers (0x10). One serial server serves one
// bus, so a Client serializes its requests: Modbus RTU has no interleaving,
// and a gateway forwards one request at a time anyway. A connection is kept
// across requests and redialed after an I/O error.
package modbus

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// DefaultPort is the Modbus TCP port of a serial server in gateway mode.
const DefaultPort = "502"

// The function codes this client speaks.
const (
	fcReadHolding   = 3
	fcReadInput     = 4
	fcWriteSingle   = 6
	fcWriteMultiple = 16
)

// Exception is a Modbus exception reply: function code | 0x80 followed by the
// exception code. Codes 1–11 are the standard ones; a serial server typically
// produces 11 (gateway target failed to respond) when the RTU device behind
// it is unreachable.
type Exception struct {
	// Function is the function code the exception is for, without 0x80.
	Function byte
	// Code is the exception code (1..11 plus vendor-specific ones).
	Code byte
}

func (e *Exception) Error() string {
	name := ""
	switch e.Code {
	case 1:
		name = " (illegal function)"
	case 2:
		name = " (illegal data address)"
	case 3:
		name = " (illegal data value)"
	case 4:
		name = " (server device failure)"
	case 11:
		name = " (no response from the device behind the gateway)"
	}
	return fmt.Sprintf("modbus exception %d on function %d%s", e.Code, e.Function, name)
}

// timeout is the default per-request deadline.
const timeout = 5 * time.Second

// Client is one connection to a Modbus TCP endpoint (one serial server).
// It is safe for concurrent use; requests are serialized.
type Client struct {
	// Addr is host:port of the serial server ("192.168.1.50:502" — a bare
	// host gets the default port).
	Addr string
	// Unit is the Modbus unit (slave) id the requests are for. Gateways
	// route it to the matching RS485 line or device id; 1 is the usual id.
	Unit byte
	// Timeout bounds one request (dial, write and read each). Defaults to
	// 5 s when zero.
	Timeout time.Duration

	mu   sync.Mutex
	conn net.Conn
}

// New returns a client for addr ("host" or "host:port") with unit id.
func New(addr string, unit byte) *Client {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, DefaultPort)
	}
	return &Client{Addr: addr, Unit: unit, Timeout: timeout}
}

func (c *Client) reqTimeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return timeout
}

// Close drops the connection, if one is open. The next call redials.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

// ReadInput reads n input registers from addr (function 0x04).
func (c *Client) ReadInput(ctx context.Context, addr, n uint16) ([]uint16, error) {
	return c.read(ctx, fcReadInput, addr, n)
}

// ReadHolding reads n holding registers from addr (function 0x03).
func (c *Client) ReadHolding(ctx context.Context, addr, n uint16) ([]uint16, error) {
	return c.read(ctx, fcReadHolding, addr, n)
}

func (c *Client) read(ctx context.Context, fc byte, addr, n uint16) ([]uint16, error) {
	if n < 1 || n > 125 {
		return nil, fmt.Errorf("modbus read: count %d out of range 1–125", n)
	}
	pdu := []byte{fc, byte(addr >> 8), byte(addr), byte(n >> 8), byte(n)}
	raw, err := c.roundTrip(ctx, pdu)
	if err != nil {
		return nil, err
	}
	// A reply is the function code, the byte count and the registers.
	if len(raw) < 2 || raw[0] != fc {
		return nil, fmt.Errorf("modbus read: short reply (%d bytes)", len(raw))
	}
	count := int(raw[1])
	if count != int(n)*2 {
		return nil, fmt.Errorf("modbus read: got %d bytes for %d registers", count, n)
	}
	if len(raw) != count+2 {
		return nil, fmt.Errorf("modbus read: reply says %d bytes but carries %d", count, len(raw)-2)
	}
	out := make([]uint16, n)
	for i := range out {
		out[i] = uint16(raw[2+i*2])<<8 | uint16(raw[2+i*2+1])
	}
	return out, nil
}

// WriteRegister writes one register (function 0x06).
func (c *Client) WriteRegister(ctx context.Context, addr, value uint16) error {
	pdu := []byte{fcWriteSingle, byte(addr >> 8), byte(addr), byte(value >> 8), byte(value)}
	raw, err := c.roundTrip(ctx, pdu)
	if err != nil {
		return err
	}
	// The echo of the request is the reply.
	if len(raw) != 5 || raw[0] != fcWriteSingle || uint16(raw[1])<<8|uint16(raw[2]) != addr || uint16(raw[3])<<8|uint16(raw[4]) != value {
		return fmt.Errorf("modbus write: unexpected reply % x", raw)
	}
	return nil
}

// WriteRegisters writes a run of registers (function 0x10). 1–123 registers.
func (c *Client) WriteRegisters(ctx context.Context, addr uint16, values []uint16) error {
	n := len(values)
	if n < 1 || n > 123 {
		return fmt.Errorf("modbus write: count %d out of range 1–123", n)
	}
	pdu := make([]byte, 6, 6+n*2)
	pdu[0] = fcWriteMultiple
	pdu[1], pdu[2] = byte(addr>>8), byte(addr)
	pdu[3], pdu[4] = byte(n>>8), byte(n)
	pdu[5] = byte(n * 2)
	for _, v := range values {
		pdu = append(pdu, byte(v>>8), byte(v))
	}
	raw, err := c.roundTrip(ctx, pdu)
	if err != nil {
		return err
	}
	if len(raw) != 5 || raw[0] != fcWriteMultiple || uint16(raw[1])<<8|uint16(raw[2]) != addr || uint16(raw[3])<<8|uint16(raw[4]) != uint16(n) {
		return fmt.Errorf("modbus write: unexpected reply % x", raw)
	}
	return nil
}

// roundTrip sends a PDU and returns the reply PDU (function code and data),
// with exceptions returned as *Exception. The request deadline is the request
// timeout, or the context's, whichever is sooner.
func (c *Client) roundTrip(ctx context.Context, pdu []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(c.reqTimeout())
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	tx := uint16(time.Now().UnixNano())
	req := []byte{
		byte(tx >> 8), byte(tx), // transaction id
		0, 0, // protocol id: Modbus TCP
		byte((len(pdu) + 1) >> 8), byte(len(pdu) + 1), // length: unit id + PDU
		c.Unit,
	}
	req = append(req, pdu...)
	if _, err := conn.Write(req); err != nil {
		c.drop(conn)
		return nil, fmt.Errorf("modbus write to %s: %w", c.Addr, err)
	}
	// A reply is the 7-byte MBAP header (transaction id, protocol id, length,
	// unit id) followed by length-1 bytes of PDU.
	head := make([]byte, 7)
	if err := readFull(conn, head); err != nil {
		c.drop(conn)
		return nil, fmt.Errorf("modbus reply from %s: %w", c.Addr, err)
	}
	if uint16(head[0])<<8|uint16(head[1]) != tx {
		c.drop(conn)
		return nil, fmt.Errorf("modbus reply from %s: transaction id mismatch", c.Addr)
	}
	if head[2] != 0 || head[3] != 0 {
		c.drop(conn)
		return nil, fmt.Errorf("modbus reply from %s: protocol id %d", c.Addr, uint16(head[2])<<8|uint16(head[3]))
	}
	if head[6] != c.Unit {
		c.drop(conn)
		return nil, fmt.Errorf("modbus reply from %s: unit id %d in reply", c.Addr, head[6])
	}
	length := int(head[4])<<8 | int(head[5])
	if length < 3 || length > 256 {
		c.drop(conn)
		return nil, fmt.Errorf("modbus reply from %s: length %d out of range", c.Addr, length)
	}
	body := make([]byte, length-1) // minus the unit id
	if err := readFull(conn, body); err != nil {
		c.drop(conn)
		return nil, fmt.Errorf("modbus reply from %s: %w", c.Addr, err)
	}
	// An exception reply is the function code with the top bit set, then the
	// exception code.
	if len(body) >= 2 && body[0]&0x80 != 0 {
		c.drop(conn)
		return nil, &Exception{Function: body[0] &^ 0x80, Code: body[1]}
	}
	return body, nil
}

// connection returns the open connection, dialing when there is none. It is
// called with mu held.
func (c *Client) connection() (net.Conn, error) {
	if c.conn != nil {
		return c.conn, nil
	}
	d := net.Dialer{Timeout: c.reqTimeout()}
	conn, err := d.Dial("tcp", c.Addr)
	if err != nil {
		return nil, fmt.Errorf("modbus dial %s: %w", c.Addr, err)
	}
	c.conn = conn
	return conn, nil
}

// drop closes a connection after an I/O error, so the next request redials.
// It is called with mu held.
func (c *Client) drop(conn net.Conn) {
	_ = conn.Close()
	if c.conn == conn {
		c.conn = nil
	}
}

func readFull(conn net.Conn, buf []byte) error {
	_, err := io.ReadFull(conn, buf)
	return err
}
