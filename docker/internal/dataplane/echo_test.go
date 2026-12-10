package dataplane

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// fakeEcho is an ICMP socket whose container answers, or does not, as a test
// decides.
type fakeEcho struct {
	mu       sync.Mutex
	sent     []fakeEchoSend
	closed   chan struct{}
	recvFrom chan fakeEchoRecv
	sendErr  error
}

type fakeEchoSend struct {
	msg []byte
	dst netip.Addr
}

type fakeEchoRecv struct {
	msg  []byte
	from netip.Addr
}

func newFakeEcho() *fakeEcho {
	return &fakeEcho{closed: make(chan struct{}), recvFrom: make(chan fakeEchoRecv, 16)}
}

func (f *fakeEcho) SendTo(b []byte, dst netip.Addr) error {
	f.mu.Lock()
	f.sent = append(f.sent, fakeEchoSend{append([]byte(nil), b...), dst})
	err := f.sendErr
	f.mu.Unlock()
	return err
}

func (f *fakeEcho) RecvFrom(p []byte) (int, netip.Addr, error) {
	select {
	case r := <-f.recvFrom:
		return copy(p, r.msg), r.from, nil
	case <-f.closed:
		return 0, netip.Addr{}, errors.New("closed")
	}
}

func (f *fakeEcho) Close() error {
	close(f.closed)
	return nil
}

func (f *fakeEcho) requests() []fakeEchoSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeEchoSend(nil), f.sent...)
}

// start runs the relay's reader until the test ends.
func startRelay(t *testing.T, sock EchoSocket, timeout time.Duration) *EchoRelay {
	t.Helper()
	r := NewEchoRelay(sock, timeout)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.Start(ctx)
	return r
}

// waitSent waits for the socket to see its n-th request.
func waitSent(t *testing.T, f *fakeEcho, n int) fakeEchoSend {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sent := f.requests(); len(sent) >= n {
			return sent[n-1]
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the socket got %d requests, want at least %d", len(f.requests()), n)
	return fakeEchoSend{}
}

func TestRelayAnswersWithWhatTheDestinationEchoed(t *testing.T) {
	sock := newFakeEcho()
	r := startRelay(t, sock, 500*time.Millisecond)
	request := echoRequestPacket(hostAddr, ctrAddr, 0xb504, 0, "hello", 0)

	result := make(chan []byte, 1)
	go func() {
		reply, _ := r.Relay(context.Background(), append([]byte(nil), request...))
		result <- reply
	}()

	sent := waitSent(t, sock, 1)
	if sent.dst != ctrAddr || sent.msg[0] != icmpEchoRequest || checksum(sent.msg) != 0 {
		t.Fatalf("the socket got % x for %v; want a valid echo request for %s", sent.msg, sent.dst, ctrAddr)
	}
	sock.recvFrom <- fakeEchoRecv{icmpMessage(icmpEchoReply, 0, echoRelayID, binary.BigEndian.Uint16(sent.msg[6:8]), []byte("hello")), ctrAddr}

	reply := <-result
	if len(reply) == 0 {
		t.Fatal("no reply packet: the echo was not handed to the waiting request")
	}
	validChecksums(t, reply)
	hl := int(reply[0]&0x0f) * 4
	if id, seq := binary.BigEndian.Uint16(reply[hl+4:]), binary.BigEndian.Uint16(reply[hl+6:]); id != 0xb504 || seq != 0 || string(reply[hl+8:]) != "hello" {
		t.Errorf("reply carries id %d seq %d payload %q; want the host's 0xb504, 0 and its payload", id, seq, reply[hl+8:])
	}
}

func TestRelayAnswersNothingWhenNoEchoComesBack(t *testing.T) {
	sock := newFakeEcho()
	r := startRelay(t, sock, 20*time.Millisecond)

	if reply, ok := r.Relay(context.Background(), echoRequestPacket(hostAddr, ctrAddr, 1, 0, "hello", 0)); ok || reply != nil {
		t.Fatalf("Relay = % x, %v; want nothing when the destination is silent", reply, ok)
	}
	if len(sock.requests()) != 1 || sock.requests()[0].dst != ctrAddr {
		t.Errorf("requests = %+v", sock.requests())
	}
}

// A late echo of an earlier request must not pass for the answer to this one.
func TestALateEchoDoesNotAnswerAnotherRequest(t *testing.T) {
	sock := newFakeEcho()
	r := startRelay(t, sock, 40*time.Millisecond)

	// The first request times out, and only then does its echo arrive.
	if _, ok := r.Relay(context.Background(), echoRequestPacket(hostAddr, ctrAddr, 1, 0, "first", 0)); ok {
		t.Fatal("the first request was answered")
	}
	first := waitSent(t, sock, 1)
	late := icmpMessage(icmpEchoReply, 0, echoRelayID, binary.BigEndian.Uint16(first.msg[6:8]), []byte("first"))

	result := make(chan bool, 1)
	go func() {
		_, ok := r.Relay(context.Background(), echoRequestPacket(hostAddr, ctrAddr, 2, 0, "second", 0))
		result <- ok
	}()
	waitSent(t, sock, 2)
	sock.recvFrom <- fakeEchoRecv{late, ctrAddr}

	if ok := <-result; ok {
		t.Fatal("the second request was answered by the first one's late echo")
	}
}

func TestRelayRefusesAPacketThatIsNotAnEchoRequestAndNeverSends(t *testing.T) {
	sock := newFakeEcho()
	r := startRelay(t, sock, 50*time.Millisecond)

	if _, ok := r.Relay(context.Background(), testIPv4(hostAddr, ctrAddr, 6, 0, 0, make([]byte, 20))); ok {
		t.Fatal("Relay accepted a TCP packet")
	}
	if _, ok := r.Relay(context.Background(), echoRequestPacket(hostAddr, ctrAddr, 1, 0, "x", 0x20)); ok {
		t.Fatal("Relay accepted a fragment")
	}
	if len(sock.requests()) != 0 {
		t.Fatalf("the socket got %d requests", len(sock.requests()))
	}
}

func TestRelayIsSilentWhenTheSocketFails(t *testing.T) {
	sock := newFakeEcho()
	sock.sendErr = errors.New("sendto: operation not permitted")
	r := startRelay(t, sock, 50*time.Millisecond)

	if reply, ok := r.Relay(context.Background(), echoRequestPacket(hostAddr, ctrAddr, 1, 0, "hello", 0)); ok || reply != nil {
		t.Fatalf("Relay = % x, %v; want nothing when the request cannot be sent", reply, ok)
	}
}

func TestRelayStopsWithContext(t *testing.T) {
	sock := newFakeEcho()
	r := startRelay(t, sock, 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())

	result := make(chan bool, 1)
	go func() {
		_, ok := r.Relay(ctx, echoRequestPacket(hostAddr, ctrAddr, 1, 0, "hello", 0))
		result <- ok
	}()
	waitSent(t, sock, 1)
	cancel()

	if ok := <-result; ok {
		t.Fatal("Relay answered after its context was cancelled")
	}
}
