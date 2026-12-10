package tunnel

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memConn is an in-memory datagram socket with message boundaries, and a read
// deadline, as a connected UDP socket has.
type memConn struct {
	toClient   chan []byte
	fromClient chan []byte
	deadline   atomic.Value // time.Time
	closed     chan struct{}
	closeOnce  sync.Once
}

func newMemConn() *memConn {
	return &memConn{toClient: make(chan []byte, 16), fromClient: make(chan []byte, 16), closed: make(chan struct{})}
}

func (m *memConn) Read(p []byte) (int, error) {
	var expired <-chan time.Time
	if d, ok := m.deadline.Load().(time.Time); ok && !d.IsZero() {
		timer := time.NewTimer(time.Until(d))
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case b := <-m.toClient:
		return copy(p, b), nil
	case <-expired:
		return 0, os.ErrDeadlineExceeded
	case <-m.closed:
		return 0, net.ErrClosed
	}
}

func (m *memConn) Write(p []byte) (int, error) {
	select {
	case <-m.closed:
		return 0, net.ErrClosed
	default:
	}
	select {
	case m.fromClient <- append([]byte(nil), p...):
		return len(p), nil
	case <-m.closed:
		return 0, net.ErrClosed
	}
}

func (m *memConn) Close() error {
	m.closeOnce.Do(func() { close(m.closed) })
	return nil
}

func (m *memConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(192, 168, 65, 3), Port: 40000}
}
func (m *memConn) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(198, 19, 248, 254), Port: 2521}
}
func (m *memConn) SetDeadline(time.Time) error       { return nil }
func (m *memConn) SetWriteDeadline(time.Time) error  { return nil }
func (m *memConn) SetReadDeadline(t time.Time) error { m.deadline.Store(t); return nil }

// control builds the first datagram of a control message and its continuation
// chunks the way the server sends them (desktop/service.go, sendLegacyControls).
func control(payload string, first, rest int) (datagrams [][]byte) {
	n := len(payload)
	if n > first {
		n = first
	}
	head := []byte{1, byte(len(payload) >> 8), byte(len(payload))}
	datagrams = append(datagrams, append(head, payload[:n]...))
	for i := n; i < len(payload); i += rest {
		end := i + rest
		if end > len(payload) {
			end = len(payload)
		}
		datagrams = append(datagrams, []byte(payload[i:end]))
	}
	return datagrams
}

var ipPacket = append([]byte{0x45, 0, 0, 20, 1, 2, 3, 4, 64, 6, 0, 0}, make([]byte, 8)...)

func TestRecvSkipsHeartbeatsAndReturnsPackets(t *testing.T) {
	m, c := newTunnel(t)
	m.toClient <- []byte{0}
	m.toClient <- ipPacket
	m.toClient <- []byte{0x60}

	for _, want := range [][]byte{ipPacket, {0x60}} {
		d, err := c.Recv()
		if err != nil || d.Kind != Packet {
			t.Fatalf("Recv = %+v, %v; want a packet", d, err)
		}
		if string(d.Packet) != string(want) {
			t.Fatalf("packet = % x, want % x", d.Packet, want)
		}
	}
}

func TestControlIsReassembledAndPacketsArrivingMeanwhileFollow(t *testing.T) {
	m, c := newTunnel(t)
	payload := "host a.example 10.0.0.1,dns b.example 10.0.0.2,dns c.example 10.0.0.3"
	for i, d := range control(payload, 20, 12) {
		m.toClient <- d
		if i == 0 {
			m.toClient <- ipPacket // arrives while the message is still being read
		}
	}

	d, err := c.Recv()
	if err != nil || d.Kind != Control {
		t.Fatalf("Recv = %+v, %v; want the control message", d, err)
	}
	if string(d.Control) != payload {
		t.Fatalf("control = %q, want %q", d.Control, payload)
	}
	wantCmds := []string{"host a.example 10.0.0.1", "dns b.example 10.0.0.2", "dns c.example 10.0.0.3"}
	if cmds := d.Commands(); len(cmds) != len(wantCmds) {
		t.Fatalf("Commands = %q, want %q", cmds, wantCmds)
	} else {
		for i := range wantCmds {
			if cmds[i] != wantCmds[i] {
				t.Fatalf("Commands[%d] = %q, want %q", i, cmds[i], wantCmds[i])
			}
		}
	}
	d, err = c.Recv()
	if err != nil || d.Kind != Packet || string(d.Packet) != string(ipPacket) {
		t.Fatalf("Recv = %+v, %v; want the packet that arrived meanwhile", d, err)
	}
}

func TestControlThatCompletesInItsFirstDatagramIsClampedToItsLength(t *testing.T) {
	m, c := newTunnel(t)
	m.toClient <- append([]byte{1, 0, 5}, "host a.example 10.0.0.1"...)

	d, err := c.Recv()
	if err != nil || d.Kind != Control || string(d.Control) != "host " {
		t.Fatalf("Recv = %+v, %v; want the first 5 bytes", d, err)
	}
}

func TestEmptyControlIsDropped(t *testing.T) {
	m, c := newTunnel(t)
	m.toClient <- []byte{1, 0, 0}
	m.toClient <- ipPacket

	d, err := c.Recv()
	if err != nil || d.Kind != Packet {
		t.Fatalf("Recv = %+v, %v; want the packet after the empty control message", d, err)
	}
}

func TestUnfinishedControlIsDroppedAfterTimeout(t *testing.T) {
	m, c := newTunnel(t)
	parts := control("dns b.example 10.0.0.2", 10, 8)
	m.toClient <- parts[0] // the rest never comes
	m.toClient <- ipPacket

	start := time.Now()
	d, err := c.Recv()
	if err != nil || d.Kind != Packet {
		t.Fatalf("Recv = %+v, %v; want the packet, after the control message was given up", d, err)
	}
	if waited := time.Since(start); waited < controlTimeout-50*time.Millisecond {
		t.Fatalf("Recv returned after %v; it must wait %v for the missing chunk", waited, controlTimeout)
	}
}

func TestNewControlMessageSupersedesTheUnfinishedOne(t *testing.T) {
	m, c := newTunnel(t)
	old := control("dns old.example 10.0.0.9", 10, 8)
	m.toClient <- old[0]
	fresh := control("dns new.example 10.0.0.1", 10, 8)
	for _, d := range fresh { // the server moved on to its next message
		m.toClient <- d
	}

	d, err := c.Recv()
	if err != nil || d.Kind != Control || string(d.Control) != "dns new.example 10.0.0.1" {
		t.Fatalf("Recv = %+v, %v; want the new message", d, err)
	}
}

func TestSenderSendsHelloPacketsAndHeartbeatsWhenIdle(t *testing.T) {
	m, c := newTunnel(t)

	if err := c.SendHello(); err != nil {
		t.Fatal(err)
	}
	if err := c.SendPacket(ipPacket); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.KeepAlive(ctx, 20*time.Millisecond, 5*time.Millisecond)

	written := <-m.fromClient
	if string(written) != "\x00" {
		t.Fatalf("first write = % x, want the hello", written)
	}
	if written = <-m.fromClient; string(written) != string(ipPacket) {
		t.Fatalf("second write = % x, want the packet", written)
	}
	var hello []byte
	for range 10 {
		if hello = <-m.fromClient; hello[0] == 0 && len(hello) == 1 {
			break
		}
	}
	if len(hello) != 1 || hello[0] != 0 {
		t.Fatalf("idle KeepAlive wrote % x, want a heartbeat", hello)
	}
}

func TestRecvReportsAClosedSocketAndSendFails(t *testing.T) {
	m, c := newTunnel(t)

	m.Close()

	if _, err := c.Recv(); err == nil {
		t.Fatal("Recv on a closed socket = nil error")
	}
	if err := c.SendPacket(ipPacket); err == nil {
		t.Fatal("SendPacket on a closed socket = nil error")
	}
}

// newTunnel is the client end of a tunnel over an in-memory socket, m.
func newTunnel(t *testing.T) (*memConn, *Conn) {
	t.Helper()
	m := newMemConn()
	t.Cleanup(func() { m.Close() })
	return m, NewConn(m)
}
