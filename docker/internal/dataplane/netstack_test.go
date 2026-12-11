package dataplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	flagFIN = 0x01
	flagSYN = 0x02
	flagRST = 0x04
	flagPSH = 0x08
	flagACK = 0x10
)

// onesComplement is the inverse of the sum of parts, as their checksum.
func onesComplement(parts ...[]byte) uint16 {
	var all []byte
	for _, p := range parts {
		all = append(all, p...)
	}
	return checksum(all)
}

// segment is a TCP or UDP packet with correct checksums.
func segment(src, dst netip.Addr, transport []byte, proto byte) []byte {
	pkt := make([]byte, 20+len(transport))
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	binary.BigEndian.PutUint16(pkt[4:6], 0x1234)
	pkt[6], pkt[8], pkt[9] = 0x40, 64, proto // DF
	srcBytes, dstBytes := src.As4(), dst.As4()
	copy(pkt[12:16], srcBytes[:])
	copy(pkt[16:20], dstBytes[:])
	copy(pkt[20:], transport)
	pseudo := []byte{srcBytes[0], srcBytes[1], srcBytes[2], srcBytes[3], dstBytes[0], dstBytes[1], dstBytes[2], dstBytes[3], 0, 0, 0, proto, byte(len(transport) >> 8), byte(len(transport))}
	offset := 16 // the TCP checksum
	if proto == 17 {
		offset = 6 // the UDP checksum
	}
	putChecksum(pkt[20+offset:22+offset], onesComplement(pseudo, transport))
	putChecksum(pkt[10:12], checksum(pkt[:20]))
	return pkt
}

func tcpPacket(src, dst netip.Addr, sport, dport uint16, seq, ack uint32, flags byte, payload []byte) []byte {
	t := make([]byte, 20+len(payload))
	binary.BigEndian.PutUint16(t[0:2], sport)
	binary.BigEndian.PutUint16(t[2:4], dport)
	binary.BigEndian.PutUint32(t[4:8], seq)
	binary.BigEndian.PutUint32(t[8:12], ack)
	t[12], t[13] = 0x50, flags
	binary.BigEndian.PutUint16(t[14:16], 0xffff)
	copy(t[20:], payload)
	return segment(src, dst, t, 6)
}

func udpPacket(src, dst netip.Addr, sport, dport uint16, payload []byte) []byte {
	u := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint16(u[0:2], sport)
	binary.BigEndian.PutUint16(u[2:4], dport)
	binary.BigEndian.PutUint16(u[4:6], uint16(len(u)))
	copy(u[8:], payload)
	return segment(src, dst, u, 17)
}

// tcpOf is a TCP packet the stack sent, read.
type tcpOf struct {
	src, dst     netip.Addr
	sport, dport uint16
	seq, ack     uint32
	flags        byte
	payload      []byte
}

func parseTCP(t *testing.T, pkt []byte) tcpOf {
	t.Helper()
	if len(pkt) < 40 || pkt[9] != 6 {
		t.Fatalf("not a TCP packet: % x", pkt)
	}
	hl := int(pkt[0]&0x0f) * 4
	h := pkt[hl:]
	return tcpOf{
		src: netip.AddrFrom4([4]byte(pkt[12:16])), dst: netip.AddrFrom4([4]byte(pkt[16:20])),
		sport: binary.BigEndian.Uint16(h[0:2]), dport: binary.BigEndian.Uint16(h[2:4]),
		seq: binary.BigEndian.Uint32(h[4:8]), ack: binary.BigEndian.Uint32(h[8:12]),
		flags: h[13], payload: pkt[hl+int(h[12]>>4)*4:],
	}
}

func udpPayload(pkt []byte) (src netip.Addr, sport uint16, payload []byte) {
	hl := int(pkt[0]&0x0f) * 4
	return netip.AddrFrom4([4]byte(pkt[12:16])), binary.BigEndian.Uint16(pkt[hl : hl+2]), pkt[hl+8:]
}

func isTCPWith(flag byte) func([]byte) bool {
	return func(pkt []byte) bool { return pkt[9] == 6 && pkt[33]&flag != 0 }
}

// fakeDialer records what is dialed and hands out in-memory connections whose
// other end the test holds.
type fakeDialer struct {
	mu       sync.Mutex
	calls    []string
	err      error
	tcp      chan net.Conn
	udp      chan *fakeUDPConn
	udpDelay atomic.Int64 // nanoseconds: how long a UDP connection takes to open
}

func newFakeDialer() *fakeDialer {
	return &fakeDialer{tcp: make(chan net.Conn, 4), udp: make(chan *fakeUDPConn, 4)}
}

func (d *fakeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.calls = append(d.calls, network+" "+addr)
	err := d.err
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	switch network {
	case "tcp4":
		client, container := net.Pipe()
		d.tcp <- container
		return client, nil
	case "udp4":
		if delay := d.udpDelay.Load(); delay > 0 {
			time.Sleep(time.Duration(delay))
		}
		client, container := fakeUDPPair()
		d.udp <- container
		return client, nil
	}
	return nil, errors.New("unsupported network " + network)
}

func (d *fakeDialer) dialed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

// fakeUDPConn is one end of an in-memory datagram connection.
type fakeUDPConn struct {
	recv   chan []byte
	closed chan struct{}
	once   sync.Once
	peer   *fakeUDPConn
}

func fakeUDPPair() (*fakeUDPConn, *fakeUDPConn) {
	a := &fakeUDPConn{recv: make(chan []byte, 16), closed: make(chan struct{})}
	b := &fakeUDPConn{recv: make(chan []byte, 16), closed: make(chan struct{})}
	a.peer, b.peer = b, a
	return a, b
}

func (c *fakeUDPConn) Read(p []byte) (int, error) {
	select {
	case b := <-c.recv:
		return copy(p, b), nil
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *fakeUDPConn) Write(p []byte) (int, error) {
	select {
	case c.peer.recv <- append([]byte(nil), p...):
		return len(p), nil
	case <-c.peer.closed:
		return 0, net.ErrClosed
	}
}

func (c *fakeUDPConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
func (c *fakeUDPConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *fakeUDPConn) RemoteAddr() net.Addr             { return &net.UDPAddr{} }
func (c *fakeUDPConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeUDPConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeUDPConn) SetWriteDeadline(time.Time) error { return nil }

// started is a Netstack running over channels.
type started struct {
	n    *Netstack
	dial *fakeDialer
	echo *fakeEcho
	in   chan []byte
	out  chan []byte
}

func startNetstack(t *testing.T, tune func(*NetstackConfig)) *started {
	t.Helper()
	cfg := NetstackConfig{
		Local:       own,
		Prefix:      netip.MustParsePrefix("192.168.252.0/24"),
		Allowed:     []string{"172.19.0.0/16"},
		LocalPorts:  []uint16{2522},
		EchoTimeout: 200 * time.Millisecond,
		DialTimeout: time.Second,
	}
	if tune != nil {
		tune(&cfg)
	}
	echo := newFakeEcho()
	cfg.Dialer, cfg.Echo = newFakeDialer(), echo
	n, err := NewNetstack(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := &started{n: n, dial: cfg.Dialer.(*fakeDialer), echo: echo, in: make(chan []byte, 16), out: make(chan []byte, 1024)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		n.Close()
	})
	go n.Run(ctx, s.in, s.out)
	return s
}

// collect returns the first packet the stack sends that match accepts.
func (s *started) collect(t *testing.T, what string, match func([]byte) bool) []byte {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case pkt := <-s.out:
			if match(pkt) {
				return pkt
			}
		case <-timer.C:
			t.Fatalf("no %s within 2 s", what)
		}
	}
}

// expectNothing fails on any packet the stack sends within d.
func (s *started) expectNothing(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case pkt := <-s.out:
		t.Fatalf("the stack sent a packet: % x", pkt)
	case <-time.After(d):
	}
}

// waitFor fails unless seen becomes true within two seconds.
func waitFor(t *testing.T, what string, seen func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !seen() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 2 s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func isICMP(pkt []byte) bool { return len(pkt) > 20 && pkt[9] == 1 }

func TestTCPToAnAllowedDestinationIsConnectedAndCarriesBothWays(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- tcpPacket(hostAddr, ctrAddr, 40000, 80, 100, 0, flagSYN, nil)

	var container net.Conn
	select {
	case container = <-s.dial.tcp:
	case <-time.After(2 * time.Second):
		t.Fatal("nothing was dialed for the SYN")
	}
	if calls := s.dial.dialed(); len(calls) != 1 || calls[0] != "tcp4 172.19.0.5:80" {
		t.Fatalf("dialed %q, want tcp4 172.19.0.5:80", calls)
	}
	synAck := parseTCP(t, s.collect(t, "SYN-ACK", isTCPWith(flagSYN)))
	if synAck.src != ctrAddr || synAck.sport != 80 || synAck.dst != hostAddr || synAck.dport != 40000 || synAck.ack != 101 {
		t.Errorf("SYN-ACK = %+v", synAck)
	}

	s.in <- tcpPacket(hostAddr, ctrAddr, 40000, 80, 101, synAck.seq+1, flagACK|flagPSH, []byte("ping"))
	got := make([]byte, 4)
	read := make(chan string, 1)
	go func() {
		if _, err := io.ReadFull(container, got); err == nil {
			read <- string(got)
		}
	}()
	if payload := <-read; payload != "ping" {
		t.Fatalf("the container received %q, want \"ping\"", payload)
	}
	if _, err := container.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	pong := parseTCP(t, s.collect(t, "data from the container", func(pkt []byte) bool {
		return pkt[9] == 6 && len(pkt) > 40 && bytes.HasSuffix(pkt, []byte("pong"))
	}))
	if pong.src != ctrAddr || pong.ack != 105 {
		t.Errorf("data segment = %+v", pong)
	}
	if stats := s.n.Stats(); stats.TCPSessions != 1 || stats.TCPClosed != 0 || stats.In != 2 || stats.Denied != 0 || stats.DialErrors != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

// A session ends when both sides are done: the host's FIN alone leaves the
// container's answers their way back.
func TestASessionClosesOnceBothSidesAreDone(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- tcpPacket(hostAddr, ctrAddr, 40000, 80, 100, 0, flagSYN, nil)
	var container net.Conn
	select {
	case container = <-s.dial.tcp:
	case <-time.After(2 * time.Second):
		t.Fatal("nothing was dialed for the SYN")
	}

	s.in <- tcpPacket(hostAddr, ctrAddr, 40000, 80, 101, 0, flagFIN|flagACK, nil)
	time.Sleep(50 * time.Millisecond)
	if closed := s.n.Stats().TCPClosed; closed != 0 {
		t.Fatalf("%d sessions closed on the host's FIN alone; the container's answers must still come back", closed)
	}

	container.Close()
	waitFor(t, "the session to close once the container is done", func() bool { return s.n.Stats().TCPClosed == 1 })
}

func TestTCPToAnUnlistedDestinationIsDroppedWithoutDialing(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- tcpPacket(hostAddr, otherAddr, 40000, 80, 100, 0, flagSYN, nil)

	s.expectNothing(t, 100*time.Millisecond)
	if calls := s.dial.dialed(); len(calls) != 0 {
		t.Fatalf("dialed %q", calls)
	}
	if stats := s.n.Stats(); stats.Denied != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestTCPToTheTunnelAddressIsServedOnLoopback(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- tcpPacket(hostAddr, own, 40000, 2522, 100, 0, flagSYN, nil)

	synAck := parseTCP(t, s.collect(t, "SYN-ACK from the tunnel address", isTCPWith(flagSYN)))
	if synAck.src != own || synAck.sport != 2522 {
		t.Errorf("SYN-ACK = %+v", synAck)
	}
	s.in <- tcpPacket(hostAddr, own, 40000, 2522, 101, synAck.seq+1, flagACK, nil) // the handshake completes

	var loopback net.Conn
	select {
	case loopback = <-s.dial.tcp:
	case <-time.After(2 * time.Second):
		t.Fatal("the local port was not connected once the handshake completed")
	}
	if calls := s.dial.dialed(); calls[len(calls)-1] != "tcp4 127.0.0.1:2522" {
		t.Fatalf("dialed %q, want tcp4 127.0.0.1:2522", calls)
	}
	if _, err := loopback.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	answer := parseTCP(t, s.collect(t, "the local port's answer", func(pkt []byte) bool {
		return pkt[9] == 6 && bytes.HasSuffix(pkt, []byte("pong"))
	}))
	if answer.src != own || answer.sport != 2522 {
		t.Errorf("answer = %+v", answer)
	}
}

func TestTCPToTheTunnelAddressOnAnyOtherPortIsRefused(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- tcpPacket(hostAddr, own, 40000, 22, 100, 0, flagSYN, nil)

	rst := parseTCP(t, s.collect(t, "reset", isTCPWith(flagRST)))
	if rst.src != own || rst.sport != 22 || rst.dst != hostAddr || rst.dport != 40000 {
		t.Errorf("reset = %+v", rst)
	}
	if calls := s.dial.dialed(); len(calls) != 0 {
		t.Fatalf("dialed %q; nothing should be", calls)
	}
}

func TestTCPToAPortNobodyListensOnIsRefused(t *testing.T) {
	s := startNetstack(t, nil)
	s.dial.err = errors.New("dial tcp: connection refused")

	s.in <- tcpPacket(hostAddr, ctrAddr, 40000, 81, 100, 0, flagSYN, nil)

	s.collect(t, "reset", isTCPWith(flagRST))
	if stats := s.n.Stats(); stats.DialErrors != 1 || stats.TCPSessions != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestUDPToAnAllowedDestinationIsRelayedBothWays(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- udpPacket(hostAddr, ctrAddr, 40000, 53, []byte("query"))

	var container *fakeUDPConn
	select {
	case container = <-s.dial.udp:
	case <-time.After(2 * time.Second):
		t.Fatal("nothing was dialed for the datagram")
	}
	if calls := s.dial.dialed(); calls[0] != "udp4 172.19.0.5:53" {
		t.Fatalf("dialed %q", calls)
	}
	buf := make([]byte, 16)
	n, err := container.Read(buf)
	if err != nil || string(buf[:n]) != "query" {
		t.Fatalf("the container received %q, %v; want \"query\"", buf[:n], err)
	}
	if _, err := container.Write([]byte("answer")); err != nil {
		t.Fatal(err)
	}
	pkt := s.collect(t, "the answer", func(pkt []byte) bool { return pkt[9] == 17 && len(pkt) > 28 })
	if src, sport, payload := udpPayload(pkt); src != ctrAddr || sport != 53 || string(payload) != "answer" {
		t.Errorf("answer = %s:%d %q, want 172.19.0.5:53 \"answer\"", src, sport, payload)
	}
	if stats := s.n.Stats(); stats.UDPSessions != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestUDPToAnUnlistedDestinationIsDroppedWithoutDialing(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- udpPacket(hostAddr, otherAddr, 40000, 53, []byte("query"))

	s.expectNothing(t, 100*time.Millisecond)
	if calls := s.dial.dialed(); len(calls) != 0 {
		t.Fatalf("dialed %q", calls)
	}
}

// A burst of datagrams waits in the flow's receive buffer while its
// connection opens: none is dropped, however long the opening takes.
func TestABurstOfDatagramsSurvivesASlowConnection(t *testing.T) {
	s := startNetstack(t, nil)
	s.dial.udpDelay.Store(int64(20 * time.Millisecond))

	// Datagrams of a size a real one has: a burst of them is more than the
	// stack's default 32 KiB buffer holds.
	const burst = 300
	payload := bytes.Repeat([]byte("q"), 1200)
	for i := 0; i < burst; i++ {
		s.in <- udpPacket(hostAddr, ctrAddr, 40000, 53, payload)
	}
	var container *fakeUDPConn
	select {
	case container = <-s.dial.udp:
	case <-time.After(2 * time.Second):
		t.Fatal("no UDP connection was dialed")
	}
	got := make(chan int, 1)
	buf := make([]byte, udpBuffer) // one datagram per read, however short
	go func() {
		n := 0
		for n < burst {
			if _, err := container.Read(buf); err != nil {
				break
			}
			n++
		}
		got <- n
	}()
	select {
	case n := <-got:
		if n != burst {
			t.Errorf("%d of %d datagrams came through the flow", n, burst)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("fewer than %d datagrams came within 3 s: the rest were dropped", burst)
	}
}

func TestAQuietUDPFlowCloses(t *testing.T) {
	s := startNetstack(t, func(cfg *NetstackConfig) { cfg.UDPTimeout = 60 * time.Millisecond })

	s.in <- udpPacket(hostAddr, ctrAddr, 40000, 53, []byte("query"))

	waitFor(t, "the flow to close after its idle timeout", func() bool { return s.n.Stats().UDPClosed == 1 })
}

func TestPingToAnAllowedDestinationIsRelayed(t *testing.T) {
	s := startNetstack(t, nil)
	s.in <- echoRequestPacket(hostAddr, ctrAddr, 0xb504, 4, "is anyone there", 0)

	sent := waitSent(t, s.echo, 1)
	if sent.dst != ctrAddr {
		t.Fatalf("echo request sent to %v, want %v", sent.dst, ctrAddr)
	}
	s.echo.recvFrom <- fakeEchoRecv{icmpMessage(icmpEchoReply, 0, echoRelayID, binary.BigEndian.Uint16(sent.msg[6:8]), []byte("is anyone there")), ctrAddr}

	reply := s.collect(t, "echo reply", isICMP)
	validChecksums(t, reply)
	hl := int(reply[0]&0x0f) * 4
	if id, seq := binary.BigEndian.Uint16(reply[hl+4:]), binary.BigEndian.Uint16(reply[hl+6:]); id != 0xb504 || seq != 4 {
		t.Errorf("reply id, seq = %d, %d; want the host's 0xb504, 4", id, seq)
	}
	if stats := s.n.Stats(); stats.EchoRelayed != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestPingToAnUnlistedDestinationIsDroppedWithoutRelaying(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- echoRequestPacket(hostAddr, otherAddr, 0xb504, 0, "x", 0)

	s.expectNothing(t, 100*time.Millisecond)
	if len(s.echo.requests()) != 0 {
		t.Fatal("an echo request was sent for an unlisted destination")
	}
}

func TestPingToTheTunnelAddressIsAnsweredByTheStack(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- echoRequestPacket(hostAddr, own, 0x1234, 0, "self", 0)

	reply := s.collect(t, "echo reply from the tunnel address", isICMP)
	validChecksums(t, reply)
	if src := netip.AddrFrom4([4]byte(reply[12:16])); src != own {
		t.Errorf("reply from %v, want %v", src, own)
	}
	if len(s.echo.requests()) != 0 {
		t.Error("the tunnel address was pinged through the socket")
	}
}

// The stack would answer a ping to any address itself: it must stay silent
// rather than let a dead container look alive.
func TestPingIsUnansweredWhenEchoCannotBeRelayed(t *testing.T) {
	s := startNetstack(t, nil)
	s.echo.sendErr = errors.New("sendto: operation not permitted")

	s.in <- echoRequestPacket(hostAddr, ctrAddr, 0xb504, 0, "x", 0)

	s.expectNothing(t, 200*time.Millisecond)
	if stats := s.n.Stats(); stats.Dropped != 1 || stats.EchoRelayed != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestIPv6AndFragmentsAreDropped(t *testing.T) {
	s := startNetstack(t, nil)

	s.in <- append([]byte{0x60}, make([]byte, 39)...) // IPv6: not forwarded
	s.in <- echoRequestPacket(hostAddr, ctrAddr, 1, 0, "x", 0x20)
	s.in <- append([]byte{0x60}, make([]byte, 10)...) // and too short to be IPv6

	s.expectNothing(t, 100*time.Millisecond)
	if stats := s.n.Stats(); stats.Dropped != 3 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestDestinationsChangedWhileRunningTakeEffect(t *testing.T) {
	s := startNetstack(t, nil)

	s.n.Destinations().SetDestinations(nil)
	s.in <- tcpPacket(hostAddr, ctrAddr, 40000, 80, 100, 0, flagSYN, nil)
	s.expectNothing(t, 100*time.Millisecond)

	s.n.Destinations().SetDestinations([]string{"10.96.0.0/16"})
	s.in <- tcpPacket(hostAddr, otherAddr, 40001, 80, 100, 0, flagSYN, nil)
	s.collect(t, "SYN-ACK for the newly allowed destination", isTCPWith(flagSYN))
	if calls := s.dial.dialed(); len(calls) != 1 || !strings.HasPrefix(calls[0], "tcp4 10.96.0.10:80") {
		t.Fatalf("dialed %q", calls)
	}
}

func TestNewNetstackRefusesAnInconsistentConfiguration(t *testing.T) {
	base := NetstackConfig{Local: own, Prefix: netip.MustParsePrefix("192.168.252.0/24")}
	for name, tune := range map[string]func(*NetstackConfig){
		"the address outside the prefix": func(c *NetstackConfig) { c.Local = netip.MustParseAddr("192.168.253.1") },
		"an IPv6 address":                func(c *NetstackConfig) { c.Local = netip.MustParseAddr("fd00::1") },
		"no prefix":                      func(c *NetstackConfig) { c.Prefix = netip.Prefix{} },
		"a bad destination":              func(c *NetstackConfig) { c.Allowed = []string{"nope"} },
	} {
		cfg := base
		tune(&cfg)
		if _, err := NewNetstack(cfg); err == nil {
			t.Errorf("%s: NewNetstack = nil error", name)
		}
	}
	if n, err := NewNetstack(base); err != nil {
		t.Errorf("the base configuration: %v", err)
	} else {
		n.Close()
	}
}

// On the real VM the address came from net.ParseCIDR as an IPv4-mapped one,
// the prefix built from it was ::ffff:192.168.252.1/24, and the connector
// refused to start: 192.168.252.1 must be an IPv4 address in it.
func TestNewNetstackReadsAnIPv4MappedAddressAsIPv4(t *testing.T) {
	mapped := netip.MustParseAddr("::ffff:192.168.252.1")
	for name, prefix := range map[string]netip.Prefix{
		"with IPv4 bits":            netip.PrefixFrom(mapped, 24),
		"with bits counted in IPv6": netip.PrefixFrom(mapped, 120),
	} {
		s := startNetstack(t, func(c *NetstackConfig) { c.Local, c.Prefix = mapped, prefix })
		if want := netip.MustParsePrefix("192.168.252.0/24"); s.n.cfg.Local != own || s.n.cfg.Prefix != want {
			t.Errorf("%s: kept %v in %v; want %v in %v", name, s.n.cfg.Local, s.n.cfg.Prefix, own, want)
		}
		// The host's address is in the network: its connection is answered.
		s.in <- tcpPacket(hostAddr, own, 40000, 2522, 100, 0, flagSYN, nil)
		synAck := parseTCP(t, s.collect(t, "SYN-ACK from the tunnel address", isTCPWith(flagSYN)))
		if synAck.src != own || synAck.dst != hostAddr || synAck.sport != 2522 {
			t.Errorf("%s: SYN-ACK = %+v", name, synAck)
		}
	}
}

// With the system's own ICMP socket: on the VM pings were answered while the
// socket's kind, "raw" or "ping", was reported as why echo is off.
func TestNewNetstackSaysEchoIsOffOnlyWhenItIs(t *testing.T) {
	n, err := NewNetstack(NetstackConfig{Local: own, Prefix: netip.MustParsePrefix("192.168.252.0/24")})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	relayed, kind, why := n.echo != nil, n.EchoSocket(), n.EchoOff()
	if relayed == (kind == "") || relayed == (why != "") {
		t.Errorf("echo relayed %t through socket %q, off %q: want a named socket with no reason, or a reason with no socket", relayed, kind, why)
	}
	if !relayed && why != ErrNoEchoSocket.Error() {
		t.Errorf("echo off: %q, want %q", why, ErrNoEchoSocket)
	}
}
