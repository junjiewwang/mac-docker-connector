// Package tunnel speaks docker-connector's UDP wire protocol: the server on
// the Mac (desktop-connector's sibling, docker-connector) and the client in
// the VM exchange datagrams that are either a heartbeat, a control message from
// the server, or a raw IP packet.
//
//	heartbeat   one byte, 0x00
//	control     0x01, 2 bytes of total length, then the first chunk; the
//	            rest of the message follows in further datagrams, MTU bytes at
//	            a time, with no header
//	packet      anything else, starting with the IP header
package tunnel

import (
	"context"
	"net"
	"sync/atomic"
	"time"
)

// MTU is the tunnel's, desktop-connector's default.
const MTU = 1400

// controlHeader is 0x01 and the 2-byte total length of a control message.
const controlHeader = 3

// controlTimeout is how long an unfinished control message waits for its next
// chunk before it is dropped.
const controlTimeout = 500 * time.Millisecond

// maxQueued is how many packets that arrive during a control message are kept.
const maxQueued = 64

// Kind classifies a datagram.
type Kind int

const (
	// Heartbeat says the sender is alive; from a client, it makes the server
	// take it as its client.
	Heartbeat Kind = iota + 1
	// Control is a message from the server: its legacy DNS and host entries.
	Control
	// Packet is an IP packet, IPv4 or IPv6, as it was sent.
	Packet
)

// Datagram is one datagram from the tunnel. Control and Packet share the
// Conn's buffer: copy what must outlive the next Recv.
type Datagram struct {
	Kind    Kind
	Control []byte
	Packet  []byte
}

// Commands are the control message's, comma-separated: "host a.b 1.2.3.4" or
// "dns example.com 10.0.0.1".
func (d Datagram) Commands() []string {
	if d.Kind != Control {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i <= len(d.Control); i++ {
		if i == len(d.Control) || d.Control[i] == ',' {
			if cmd := string(d.Control[start:i]); cmd != "" {
				out = append(out, cmd)
			}
			start = i + 1
		}
	}
	return out
}

// datagramConn is what the tunnel needs from its socket: a connected UDP
// socket has it, and so can a test's in-memory one.
type datagramConn interface {
	net.Conn
	SetReadDeadline(t time.Time) error
}

// Conn is the VM end of the tunnel. One goroutine calls Recv; any number may
// send.
type Conn struct {
	pc           datagramConn
	lastActivity atomic.Int64

	queued [][]byte // packets that arrived while a control message was read
	buf    []byte
}

// Dial connects to the server on the Mac, given as "host:port".
func Dial(address string) (*Conn, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return nil, err
	}
	c, err := net.DialUDP("udp", nil, udpAddr)
	if err != nil {
		return nil, err
	}
	return NewConn(c), nil
}

// NewConn wraps a connected datagram socket.
func NewConn(c datagramConn) *Conn {
	return &Conn{pc: c, buf: make([]byte, 65535)}
}

// LocalAddr is this end's address, as the server sees it.
func (c *Conn) LocalAddr() net.Addr {
	return c.pc.LocalAddr()
}

// SendHello is the handshake: it makes the server take this end as its client.
func (c *Conn) SendHello() error {
	return c.send([]byte{0})
}

// SendPacket sends an IP packet to the server.
func (c *Conn) SendPacket(ip []byte) error {
	return c.send(ip)
}

func (c *Conn) send(b []byte) error {
	_, err := c.pc.Write(b)
	c.lastActivity.Store(time.Now().UnixNano())
	return err
}

// KeepAlive sends a heartbeat whenever nothing was sent for idle, until ctx
// is done. The server keeps a silent client; the relay in front of it may
// not, so the heartbeat keeps the path open.
func (c *Conn) KeepAlive(ctx context.Context, every, idle time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if time.Since(time.Unix(0, c.lastActivity.Load())) >= idle {
				_ = c.SendHello()
			}
		}
	}
}

// Close closes the socket.
func (c *Conn) Close() error {
	return c.pc.Close()
}

// Recv reads the next datagram. A control message is returned once it is
// complete; packets that arrived while it was read follow it. A message is
// dropped when its next chunk does not arrive within controlTimeout.
func (c *Conn) Recv() (Datagram, error) {
	for {
		if n := len(c.queued); n > 0 {
			next := c.queued[0]
			c.queued = c.queued[1:]
			return Datagram{Kind: Packet, Packet: next}, nil
		}
		b, err := c.read()
		if err != nil {
			return Datagram{}, err
		}
		switch kindOf(b) {
		case Heartbeat:
			continue
		case Control:
			control, err := c.readControl(b)
			if err != nil {
				return Datagram{}, err
			}
			if control != nil {
				return Datagram{Kind: Control, Control: control}, nil
			}
		default:
			return Datagram{Kind: Packet, Packet: b}, nil
		}
	}
}

func kindOf(b []byte) Kind {
	switch {
	case len(b) == 1 && b[0] == 0:
		return Heartbeat
	case len(b) > 1 && b[0] == 1:
		return Control
	}
	return Packet
}

// readControl reads the rest of a control message. It returns nil when the
// message is empty or is dropped, and a non-nil error only when the socket
// fails.
func (c *Conn) readControl(first []byte) ([]byte, error) {
	msg, want := startControl(first)
	deadline := time.Now().Add(controlTimeout)
	for msg != nil && len(msg) < want {
		_ = c.pc.SetReadDeadline(deadline)
		b, err := c.read()
		_ = c.pc.SetReadDeadline(time.Time{})
		if err != nil {
			return nil, nil // failed or timed out waiting for a chunk: drop it
		}
		switch {
		case kindOf(b) == Heartbeat:
			// The server keeps its client meanwhile; not part of the message.
		case kindOf(b) == Control:
			// The server moved on to its next message: follow it.
			msg, want = startControl(b)
			deadline = time.Now().Add(controlTimeout)
		case isIPPacket(b):
			// Not a chunk: keep it for the next Recv, within reason.
			if len(c.queued) < maxQueued {
				c.queued = append(c.queued, append([]byte(nil), b...))
			}
		default:
			// A continuation chunk: text, with no header to tell it by.
			msg = append(msg, b[:min(len(b), want-len(msg))]...)
		}
	}
	if msg == nil {
		return nil, nil
	}
	return msg, nil
}

// isIPPacket says whether a datagram starts with an IPv4 or IPv6 header, which
// a chunk of a control message, being text, never does.
func isIPPacket(b []byte) bool {
	if len(b) < 20 {
		return false
	}
	switch b[0] >> 4 {
	case 4:
		return true
	case 6:
		return len(b) >= 40
	}
	return false
}

// startControl keeps what the first datagram holds of the message its header
// announces; nil when the message is empty.
func startControl(first []byte) (msg []byte, want int) {
	want = int(first[1])<<8 | int(first[2])
	if want == 0 {
		return nil, 0
	}
	msg = append(make([]byte, 0, want), first[controlHeader:]...)
	if len(msg) > want {
		msg = msg[:want]
	}
	return msg, want
}

func (c *Conn) read() ([]byte, error) {
	n, err := c.pc.Read(c.buf)
	if err != nil {
		return nil, err
	}
	c.lastActivity.Store(time.Now().UnixNano())
	return c.buf[:n], nil
}
