package dataplane

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// EchoSocket is what the relayer needs of an ICMP socket: echo requests go
// out, echo replies come back with who sent them.
type EchoSocket interface {
	SendTo(b []byte, dst netip.Addr) error
	RecvFrom(p []byte) (n int, from netip.Addr, err error)
	Close() error
}

// echoRelayID is the id the relayer puts in its echo requests, which come
// back in the replies: the host's own id stays in the packets it sees.
const echoRelayID = 0x4b49

// ErrNoEchoSocket says this process may not open an ICMP socket: without
// NET_RAW, and without an unprivileged ping socket, echo is not relayed.
var ErrNoEchoSocket = errors.New("no ICMP socket: it needs NET_RAW, or an unprivileged ping socket")

type echoKey struct {
	dst netip.Addr
	seq uint16
}

// EchoRelay answers the host's echo requests with what the destination itself
// answered, so a ping that succeeds means the destination is up. A request
// whose echo does not come back within the timeout gets no reply.
type EchoRelay struct {
	sock    EchoSocket
	timeout time.Duration

	seq     atomic.Uint32
	mu      sync.Mutex
	pending map[echoKey]chan []byte
}

// NewEchoRelay relays through the socket. The socket is not owned: Close is
// the caller's.
func NewEchoRelay(sock EchoSocket, timeout time.Duration) *EchoRelay {
	return &EchoRelay{sock: sock, timeout: timeout, pending: make(map[echoKey]chan []byte)}
}

// Start reads the socket's replies and hands each to the request waiting for
// it, until ctx is done. A reply nobody waits for is dropped: it is late.
func (r *EchoRelay) Start(ctx context.Context) {
	buf := make([]byte, 1500)
	for {
		n, from, err := r.sock.RecvFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(50 * time.Millisecond) // the socket fails: do not spin
			continue
		}
		if n < icmpHeader || buf[0] != icmpEchoReply || buf[1] != 0 {
			continue // an error report, or another message of the protocol
		}
		key := echoKey{from, binary.BigEndian.Uint16(buf[6:8])}
		r.mu.Lock()
		waiting := r.pending[key]
		delete(r.pending, key)
		r.mu.Unlock()
		if waiting != nil {
			waiting <- buf[icmpHeader:n] // buffered by one: never blocks
		}
	}
}

// Relay sends the host's echo request on, with a sequence number of its own,
// and returns the reply packet once that very request was answered. Requests
// run concurrently; a late echo of an earlier one finds nobody waiting.
func (r *EchoRelay) Relay(ctx context.Context, request []byte) (reply []byte, ok bool) {
	e, ok := parseEchoRequest(request)
	if !ok {
		return nil, false
	}
	key := echoKey{e.dst, uint16(r.seq.Add(1))}
	waiting := make(chan []byte, 1)
	r.mu.Lock()
	r.pending[key] = waiting
	r.mu.Unlock()
	defer r.forget(key)

	if err := r.sock.SendTo(echoRequest(echoRelayID, key.seq, e.payload), e.dst); err != nil {
		return nil, false
	}
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case payload := <-waiting:
		return echoReply(request, payload), true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

func (r *EchoRelay) forget(key echoKey) {
	r.mu.Lock()
	delete(r.pending, key)
	r.mu.Unlock()
}
