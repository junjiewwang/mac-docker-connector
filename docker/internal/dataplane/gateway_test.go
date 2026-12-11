package dataplane

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The lab is two bridges with a container on each, wired in memory: kiri0 is
// 172.17.0.0/16 with container a, kiri1 is 172.19.0.0/16 with container b.
var (
	netA    = netip.MustParsePrefix("172.17.0.0/16")
	netB    = netip.MustParsePrefix("172.19.0.0/16")
	gwA     = netip.MustParseAddr("172.17.0.1")
	gwB     = netip.MustParseAddr("172.19.0.1")
	aAddr   = netip.MustParseAddr("172.17.0.3")
	bAddr   = netip.MustParseAddr("172.19.0.5")        // ctrAddr in the stack's tests
	hostNet = netip.MustParsePrefix("192.168.5.10/24") // another of the host's addresses

	macA    = mustMAC("02:b0:00:00:00:a0") // kiri0's
	macB    = mustMAC("02:b0:00:00:00:b0") // kiri1's
	macOfA  = mustMAC("02:c0:17:00:00:03") // container a's
	macOfB  = mustMAC("02:c0:19:00:00:05") // container b's
	macHost = mustMAC("02:c0:63:00:00:01")
)

func mustMAC(s string) net.HardwareAddr {
	m, err := net.ParseMAC(s)
	if err != nil {
		panic(err)
	}
	return m
}

func iface(name string, index int, address netip.Prefix, hw net.HardwareAddr) Interface {
	return Interface{Name: name, Index: index, MTU: 1500, MAC: hw, Address: address}
}

// eth frames an IPv4 packet, as a wire carries it.
func eth(dst, src net.HardwareAddr, pkt []byte) []byte {
	frame := make([]byte, 14+len(pkt))
	copy(frame, dst)
	copy(frame[6:], src)
	binary.BigEndian.PutUint16(frame[12:14], ethIPv4)
	copy(frame[14:], pkt)
	return frame
}

// ipOf is the IPv4 packet of a frame the test built or saw as an IPv4 one.
func ipOf(frame []byte) []byte { return frame[14:] }

// fakeWire is a bridge's link in memory: what is queued for it is read, what
// is sent on it is kept.
type fakeWire struct {
	reads  chan wireRead
	sent   chan []byte
	closes atomic.Uint64
}

type wireRead struct {
	frame    []byte
	outgoing bool
}

func newFakeWire() *fakeWire {
	return &fakeWire{reads: make(chan wireRead, 256), sent: make(chan []byte, 256)}
}

func (w *fakeWire) receive(p []byte) (int, bool, error) {
	select {
	case r := <-w.reads:
		return copy(p, r.frame), r.outgoing, nil
	case <-time.After(5 * time.Millisecond):
		return 0, false, errWireIdle
	}
}

func (w *fakeWire) send(frame []byte) error {
	w.sent <- append([]byte(nil), frame...)
	return nil
}

func (w *fakeWire) close() error {
	w.closes.Add(1)
	return nil
}

// lab is a gateway over two fake bridges, and what the test sees of it.
type lab struct {
	t     *testing.T
	g     *Gateway
	wires map[string]*fakeWire
	dials map[netip.Addr]*fakeDialer // by the source address each bridge dials from
	echos []*fakeEcho

	mu   sync.Mutex
	logs []string
}

// newLab starts a gateway over the two bridges. tune changes its config; the
// bridges are served only once pairs are set.
func newLab(t *testing.T, tune func(*GatewayConfig)) *lab {
	t.Helper()
	l := &lab{t: t, wires: map[string]*fakeWire{"kiri0": newFakeWire(), "kiri1": newFakeWire()}, dials: map[netip.Addr]*fakeDialer{}}
	ifaces := []Interface{
		iface("kiri0", 1, netip.PrefixFrom(gwA, 16), macA),
		iface("kiri1", 2, netip.PrefixFrom(gwB, 16), macB),
		iface("eth0", 3, hostNet, macHost),
	}
	cfg := GatewayConfig{
		Reprobe: 300 * time.Millisecond,
		Hold:    20 * time.Millisecond,
		Interfaces: func() ([]Interface, error) {
			return ifaces, nil
		},
		Wire: func(i Interface) (wire, error) {
			w, ok := l.wires[i.Name]
			if !ok {
				return nil, errors.New("no wire for " + i.Name)
			}
			return w, nil
		},
		EchoSocket: func() (EchoSocket, error) {
			echo := newFakeEcho()
			l.mu.Lock()
			l.echos = append(l.echos, echo)
			l.mu.Unlock()
			return echo, nil
		},
		Dialer: func(src netip.Addr) Dialer {
			d := newFakeDialer()
			l.mu.Lock()
			l.dials[src] = d
			l.mu.Unlock()
			return d
		},
	}
	if tune != nil {
		tune(&cfg)
	}
	var err error
	if l.g, err = NewGateway(cfg, func(format string, args ...any) {
		l.mu.Lock()
		l.logs = append(l.logs, fmt.Sprintf(format, args...))
		l.mu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	// The gateway owns the bridges' echo sockets: they are closed with them.
	// Cleanups run last-registered first: this one sees the closed gateway.
	t.Cleanup(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, echo := range l.echos {
			select {
			case <-echo.closed:
			default:
				t.Errorf("an echo socket was left open with its bridge")
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); l.g.Close() })
	if err := l.g.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *lab) pair() error { return l.g.SetPairs([]SubnetPair{{A: netA, B: netB}}) }

// dialer is what dialed from the address; nil when nothing did.
func (l *lab) dialer(src netip.Addr) *fakeDialer {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dials[src]
}

// dialedFrom is what was dialed from the address, and nothing when no dialer was made for it.
func (l *lab) dialedFrom(src netip.Addr) []string {
	if d := l.dialer(src); d != nil {
		return d.dialed()
	}
	return nil
}

func (l *lab) echoes() []*fakeEcho {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*fakeEcho(nil), l.echos...)
}

// echoSockets are the bridges' echo sockets, as they were opened.
func (l *lab) echoSockets() []*fakeEcho {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*fakeEcho(nil), l.echos...)
}

func (l *lab) view() GatewayView { return l.g.View() }

// pairView is what was decided of traffic from one network to the other.
func (l *lab) pairView(from, to netip.Prefix) PairView {
	l.t.Helper()
	for _, view := range l.view().Pairs {
		if view.From == from.String() && view.To == to.String() {
			return view
		}
	}
	l.t.Fatalf("no pair %s -> %s in %+v", from, to, l.view().Pairs)
	return PairView{}
}

func (l *lab) bridgeOf(name string) *bridge {
	l.t.Helper()
	l.g.mu.Lock()
	defer l.g.mu.Unlock()
	for _, br := range l.g.bridges {
		if br.link.Name == name {
			return br
		}
	}
	l.t.Fatalf("no bridge %s", name)
	return nil
}

// fromContainer queues what a container of the bridge's network sent to the
// bridge.
func (l *lab) fromContainer(w *fakeWire, src net.HardwareAddr, pkt []byte) {
	w.reads <- wireRead{frame: eth(l.bridgeOfWire(w).link.MAC, src, pkt)}
}

// toContainer queues a frame as coming in from a port of the bridge, on its
// way to a container of it: what the kernel forwarded.
func (l *lab) toContainer(w *fakeWire, dst, src net.HardwareAddr, pkt []byte) {
	w.reads <- wireRead{frame: eth(dst, src, pkt)}
}

// theKernel queues a frame the host sent on the bridge, from the bridge's
// own MAC.
func (l *lab) theKernel(w *fakeWire, dst net.HardwareAddr, pkt []byte) {
	w.reads <- wireRead{frame: eth(dst, l.bridgeOfWire(w).link.MAC, pkt), outgoing: true}
}

func (l *lab) bridgeOfWire(w *fakeWire) *bridge {
	if w == l.wires["kiri0"] {
		return l.bridgeOf("kiri0")
	}
	return l.bridgeOf("kiri1")
}

// written waits for a frame the gateway sent on the wire that match takes.
func (l *lab) written(w *fakeWire, what string, match func([]byte) bool) []byte {
	l.t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame := <-w.sent:
			if match(frame) {
				return frame
			}
		case <-deadline:
			l.t.Fatalf("no %s written within 2 s", what)
		}
	}
}

// nothingWritten fails on any frame the gateway writes on the wire within d.
func (l *lab) nothingWritten(w *fakeWire, d time.Duration) {
	l.t.Helper()
	select {
	case frame := <-w.sent:
		l.t.Fatalf("a frame was written: % x", frame)
	case <-time.After(d):
	}
}

// synAckTo is a SYN-ACK of b's to the source port.
func synAckTo(sport uint16) func([]byte) bool {
	return func(frame []byte) bool {
		pkt := ipOf(frame)
		return pkt[9] == 6 && pkt[33]&(flagSYN|flagACK) == flagSYN|flagACK && binary.BigEndian.Uint16(pkt[22:24]) == sport
	}
}

func firstTCPFrom(src netip.Addr) func([]byte) bool {
	return func(frame []byte) bool {
		pkt := ipOf(frame)
		return pkt[9] == 6 && netip.AddrFrom4([4]byte(pkt[12:16])) == src
	}
}

func isUDPFrom(src netip.Addr) func([]byte) bool {
	return func(frame []byte) bool {
		pkt := ipOf(frame)
		return pkt[9] == 17 && netip.AddrFrom4([4]byte(pkt[12:16])) == src
	}
}

func isICMPFrom(src netip.Addr) func([]byte) bool {
	return func(frame []byte) bool {
		pkt := ipOf(frame)
		return pkt[9] == 1 && netip.AddrFrom4([4]byte(pkt[12:16])) == src
	}
}

// connect sends a SYN of a's and waits for its SYN-ACK, with the connection the
// gateway dialed left to the test.
func (l *lab) connect(w *fakeWire, sport uint16) {
	l.t.Helper()
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, sport, 80, 100, 0, flagSYN, nil))
	l.written(w, "SYN-ACK", synAckTo(sport))
}

func TestTheGatewayAnswersASynOfAPairOnceTheKernelIsSeenToDropIt(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	if view := l.view(); len(view.Bridges) != 2 || view.Bridges[0].Name != "kiri0" || view.Bridges[1].Address != gwB.String()+"/16" || view.Bridges[0].Destinations[0] != netB.String() {
		t.Fatalf("bridges = %+v", view.Bridges)
	}
	w := l.wires["kiri0"]
	dial := l.dialer(gwA) // dials go from the bridge's own address

	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil))
	var container net.Conn
	select {
	case container = <-dial.tcp:
	case <-time.After(2 * time.Second):
		t.Fatal("nothing was dialed for the SYN")
	}
	if calls := dial.dialed(); len(calls) != 1 || calls[0] != "tcp4 172.19.0.5:80" {
		t.Fatalf("dialed %q, want tcp4 172.19.0.5:80", calls)
	}
	synAck := parseTCP(t, ipOf(l.written(w, "SYN-ACK", synAckTo(40000))))
	container.Close()
	if synAck.src != bAddr || synAck.sport != 80 || synAck.dst != aAddr || synAck.dport != 40000 || synAck.ack != 101 {
		t.Errorf("SYN-ACK = %+v", synAck)
	}
	if view := l.pairView(netA, netB); view.State != "dropped" || view.Since == "" || view.Testing || !strings.Contains(view.Evidence, "held SYN") {
		t.Errorf("pair = %+v, want dropped on the held SYN's evidence", view)
	}
	if stats := l.view().Stats; stats.Held != 1 || stats.ToStack != 1 || stats.Frames != 1 {
		t.Errorf("stats = %+v, want one frame, one SYN held and one packet to the stack", stats)
	}
	if view := l.pairView(netB, netA); view.State != "untested" {
		t.Errorf("the other way = %+v, want untested", view)
	}

	// What is known to be dropped is passed on at once: no second test.
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40001, 80, 200, 0, flagSYN, nil))
	if container = <-dial.tcp; container == nil {
		t.Fatal("nothing was dialed")
	}
	container.Close()
	l.written(w, "SYN-ACK", synAckTo(40001))
	if stats := l.view().Stats; stats.Held != 1 {
		t.Errorf("the second SYN was held too: %+v", stats)
	}
}

func TestAFrameIsAnsweredToTheMACTheContainerWroteFrom(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	l.connect(w, 40000)
	// The first frame is the SYN-ACK; take a second one to look at: an ACK of
	// the connection's is passed on and answered.
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40001, 80, 101, 0, flagACK, nil))
	frame := l.written(w, "an answer", func(frame []byte) bool { return ipOf(frame)[9] == 6 })
	if got := frame[0:6]; string(got) != string(macOfA) {
		t.Errorf("the frame goes to % x, want the container's % x", got, macOfA)
	}
	if got := frame[6:12]; string(got) != string(macA) {
		t.Errorf("the frame comes from % x, want the bridge's % x", got, macA)
	}
	validChecksums(t, ipOf(frame))
	if stats := l.view().Stats; stats.NoMAC != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestTheGatewayStaysOutWhereTheContainerWentOnWithTheHeldConnection(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil))
	// Only the kernel's own forwarding could have let a's connection go on.
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40000, 80, 101, 500, flagACK, nil))
	l.nothingWritten(w, 150*time.Millisecond)
	if view := l.pairView(netA, netB); view.State != "forwarded" || !strings.Contains(view.Evidence, "held connection") || view.Testing {
		t.Errorf("pair = %+v, want forwarded on the container's ACK", view)
	}
	if stats := l.view().Stats; stats.ToStack != 0 {
		t.Errorf("stats = %+v: the held SYN went to the stack", stats)
	}
	// Nothing of the pair is answered while that stands.
	l.fromContainer(w, macOfA, udpPacket(aAddr, bAddr, 40000, 53, []byte("query")))
	l.nothingWritten(w, 100*time.Millisecond)
	l.fromContainer(w, macOfA, echoRequestPacket(aAddr, bAddr, 7, 1, "hello", 0x40))
	l.nothingWritten(w, 100*time.Millisecond)
	if calls := l.dialedFrom(gwA); len(calls) != 0 {
		t.Fatalf("dialed %q for traffic the kernel forwards", calls)
	}
	for _, echo := range l.echoSockets() {
		if len(echo.requests()) != 0 {
			t.Fatalf("%d pings were relayed for traffic the kernel forwards", len(echo.requests()))
		}
	}
}

func TestASYNsRetransmissionDuringATestIsDropped(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	for i := 0; i < 3; i++ {
		l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil))
	}
	l.written(w, "the SYN-ACK", synAckTo(40000))
	(<-l.dialer(gwA).tcp).Close()
	time.Sleep(30 * time.Millisecond)
	if stats := l.view().Stats; stats.Held != 1 {
		t.Errorf("stats = %+v, want the one test", stats)
	}
	if calls := l.dialer(gwA).dialed(); len(calls) != 1 {
		t.Errorf("dialed %q, want once", calls)
	}
}

func TestARequestTheKernelForwardedSaysThePairIsForwarded(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	// What came in from a port of kiri1 from a's address reached b through the kernel.
	l.toContainer(l.wires["kiri1"], macOfB, macA, tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil))
	waitFor(t, "the pair to be decided", func() bool { return l.pairView(netA, netB).State == "forwarded" })
	if view := l.pairView(netA, netB); !strings.Contains(view.Evidence, "172.17.0.3") {
		t.Errorf("evidence = %q", view.Evidence)
	}
	// What the host sent a container is not the kernel's forwarding of a request.
	l.theKernel(l.wires["kiri1"], macOfB, tcpPacket(aAddr, bAddr, 40000, 80, 500, 0, flagACK, nil))
	l.fromContainer(l.wires["kiri1"], macOfB, tcpPacket(bAddr, aAddr, 80, 40000, 500, 0, flagSYN|flagACK, nil))
	time.Sleep(50 * time.Millisecond)
	if view := l.pairView(netB, netA); view.State != "untested" {
		t.Errorf("pair = %+v, want untested", view)
	}
}

// A pair's networks are wider than the bridge's: what is seen on a bridge is
// of the pair only when the frame reached that pair's network.
func TestAFrameOnABridgeOutsideTheDestinationsNetworkIsNoEvidence(t *testing.T) {
	// kiri1 is 172.19.0.0/24 here, inside the pair's 172.19.0.0/16.
	l := newLab(t, func(cfg *GatewayConfig) {
		cfg.Interfaces = func() ([]Interface, error) {
			return []Interface{iface("kiri0", 1, netip.PrefixFrom(gwA, 16), macA), iface("kiri1", 2, netip.PrefixFrom(gwB, 24), macB)}, nil
		}
	})
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	// Seen on kiri1: from 172.19.5.5, a network it does not serve, to a.
	outside := netip.MustParseAddr("172.19.5.5")
	l.toContainer(l.wires["kiri1"], macOfA, macOfB, tcpPacket(outside, aAddr, 40000, 80, 100, 0, flagSYN, nil))
	// What reaches b on kiri1 from a is evidence, as ever.
	l.toContainer(l.wires["kiri1"], macOfB, macA, tcpPacket(aAddr, bAddr, 40000, 80, 101, 0, flagACK, nil))
	waitFor(t, "a -> b to be forwarded", func() bool { return l.pairView(netA, netB).State == "forwarded" })
	time.Sleep(50 * time.Millisecond)
	if view := l.pairView(netB, netA); view.State != "untested" {
		t.Errorf("pair = %+v, want untested: the frame was seen where the pair's traffic does not land", view)
	}
}

func TestAnICMPErrorTheKernelSentAContainerSaysThePairIsRejected(t *testing.T) {
	// A long hold: the error is read within it however slow the run is.
	l := newLab(t, func(cfg *GatewayConfig) { cfg.Hold = 200 * time.Millisecond })
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil))
	refused := tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil)[:20] // the SYN's header
	l.theKernel(w, macOfA, testICMP(gwA, aAddr, icmpMessage(3, 13, 0, 0, refused)))
	waitFor(t, "the pair to be rejected", func() bool { return l.pairView(netA, netB).State == "rejected" })
	l.nothingWritten(w, 250*time.Millisecond)
	view := l.pairView(netA, netB)
	if view.State != "rejected" || !strings.Contains(view.Evidence, "172.19.0.5") || view.Testing {
		t.Errorf("pair = %+v, want rejected for 172.19.0.5", view)
	}
	// An error of the kernel's about an address inside this network is not of a pair.
	l.theKernel(w, macOfA, testICMP(gwA, aAddr, icmpMessage(3, 13, 0, 0, tcpPacket(aAddr, aAddr, 1, 2, 100, 0, flagSYN, nil)[:20])))
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40001, 80, 200, 0, flagACK, nil))
	l.nothingWritten(w, 100*time.Millisecond)
	if stats := l.view().Stats; stats.ToStack != 0 {
		t.Errorf("stats = %+v: a rejected pair was answered", stats)
	}
}

func TestAPairIsTestedAgainOnceTheReprobeIsOver(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	l.connect(w, 40000)
	// The kernel begins to forward: a request of a's shows on the other bridge.
	l.toContainer(l.wires["kiri1"], macOfB, macA, tcpPacket(aAddr, bAddr, 40000, 80, 101, 0, flagACK, nil))
	waitFor(t, "the pair to be forwarded", func() bool { return l.pairView(netA, netB).State == "forwarded" })

	// Past the reprobe, a SYN tests the kernel again; nothing came of it now.
	time.Sleep(350 * time.Millisecond)
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40001, 80, 200, 0, flagSYN, nil))
	(<-l.dialer(gwA).tcp).Close()
	l.written(w, "SYN-ACK", synAckTo(40001))
	if stats := l.view().Stats; stats.Held != 2 {
		t.Errorf("stats = %+v, want two SYNs held", stats)
	}
	if view := l.pairView(netA, netB); view.State != "dropped" {
		t.Errorf("pair = %+v, want dropped after the test", view)
	}
}

func TestRetestAsksForATestOnTheNextSyn(t *testing.T) {
	l := newLab(t, func(cfg *GatewayConfig) { cfg.Reprobe = time.Hour })
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	l.connect(w, 40000)
	if view, ok := l.g.Retest(netA, netB); !ok || view.State != "dropped" || view.From != netA.String() {
		t.Fatalf("retest = %+v, %v", view, ok)
	}
	if _, ok := l.g.Retest(netA, netip.MustParsePrefix("10.0.0.0/8")); ok {
		t.Error("retest took a pair that is not in the policy")
	}
	l.fromContainer(w, macOfA, tcpPacket(aAddr, bAddr, 40001, 80, 200, 0, flagSYN, nil))
	(<-l.dialer(gwA).tcp).Close()
	l.written(w, "SYN-ACK", synAckTo(40001))
	if stats := l.view().Stats; stats.Held != 2 {
		t.Errorf("stats = %+v, want the SYN after the retest held", stats)
	}
}

func TestDatagramsAndPingsGoThroughAPairTheKernelDrops(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]
	dial := l.dialer(gwA)

	// A datagram of an untested pair goes through: the test needs a SYN.
	l.fromContainer(w, macOfA, udpPacket(aAddr, bAddr, 40000, 53, []byte("query")))
	var udp *fakeUDPConn
	select {
	case udp = <-dial.udp:
	case <-time.After(2 * time.Second):
		t.Fatal("no UDP connection was dialed")
	}
	if calls := dial.dialed(); len(calls) != 1 || calls[0] != "udp4 172.19.0.5:53" {
		t.Errorf("dialed %q", calls)
	}
	if _, err := udp.Write([]byte("answer")); err != nil {
		t.Fatal(err)
	}
	udpFrame := l.written(w, "UDP reply", isUDPFrom(bAddr))
	src, sport, payload := udpPayload(ipOf(udpFrame))
	if src != bAddr || sport != 53 || string(payload) != "answer" || string(udpFrame[0:6]) != string(macOfA) {
		t.Errorf("reply = %v:%d %q to % x", src, sport, payload, udpFrame[0:6])
	}
	if view := l.pairView(netA, netB); view.State != "untested" {
		t.Errorf("pair = %+v, want untested: no SYN has told", view)
	}

	// A ping: relayed through the system's socket, and answered as the
	// destination answered.
	l.fromContainer(w, macOfA, echoRequestPacket(aAddr, bAddr, 7, 1, "hello", 0x40))
	var echo *fakeEcho
	waitFor(t, "the ping to be relayed", func() bool {
		for _, e := range l.echoSockets() {
			if len(e.requests()) > 0 {
				echo = e
				return true
			}
		}
		return false
	})
	sent := echo.requests()[0]
	if sent.dst != bAddr || sent.msg[0] != icmpEchoRequest {
		t.Fatalf("the ping went as % x to %v", sent.msg, sent.dst)
	}
	id, seq := binary.BigEndian.Uint16(sent.msg[4:6]), binary.BigEndian.Uint16(sent.msg[6:8])
	echo.recvFrom <- fakeEchoRecv{msg: icmpMessage(icmpEchoReply, 0, id, seq, []byte("hello")), from: bAddr}
	reply := l.written(w, "echo reply", isICMPFrom(bAddr))
	if hl := int(ipOf(reply)[0]&0x0f) * 4; ipOf(reply)[hl] != icmpEchoReply || binary.BigEndian.Uint16(ipOf(reply)[hl+6:hl+8]) != 1 || string(ipOf(reply)[hl+8:]) != "hello" {
		t.Errorf("reply = % x", ipOf(reply))
	}
	validChecksums(t, ipOf(reply))
	if string(reply[0:6]) != string(macOfA) || string(reply[6:12]) != string(macA) {
		t.Errorf("the reply goes % x <- % x, want the container's <- the bridge's", reply[0:6], reply[6:12])
	}
}

func TestWhatTheGatewayLeavesAlone(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]
	syn := func(src, dst netip.Addr) []byte { return tcpPacket(src, dst, 40000, 80, 100, 0, flagSYN, nil) }
	query := func(src, dst netip.Addr) []byte { return udpPacket(src, dst, 40000, 53, []byte("dns?")) }

	for _, c := range []struct {
		what string
		send func()
	}{
		{"to the host's own address on another bridge", func() { l.fromContainer(w, macOfA, query(aAddr, gwB)) }},
		{"to the host's own address on this bridge", func() { l.fromContainer(w, macOfA, query(aAddr, gwA)) }},
		{"to the host's own address on another interface", func() { l.fromContainer(w, macOfA, query(aAddr, hostNet.Addr())) }},
		{"from another network to a paired one", func() { l.fromContainer(w, macOfA, syn(otherAddr, bAddr)) }},
		{"from another network of the pair to this one's own container", func() { l.fromContainer(w, macOfA, syn(bAddr, aAddr)) }},
		{"to this network's own container", func() { l.fromContainer(w, macOfA, syn(aAddr, aAddr)) }},
		{"to a network not paired", func() { l.fromContainer(w, macOfA, syn(aAddr, otherAddr)) }},
		{"a fragment", func() { l.fromContainer(w, macOfA, testIPv4(aAddr, bAddr, 6, 0x00, 1, syn(aAddr, bAddr)[20:])) }},
		{"what the host itself sent to the bridge", func() { l.theKernel(w, macA, syn(aAddr, bAddr)) }},
		{"a frame that is not IPv4", func() {
			frame := eth(macA, macOfA, make([]byte, 40))
			binary.BigEndian.PutUint16(frame[12:14], 0x86dd)
			w.reads <- wireRead{frame, false}
		}},
		{"a frame too short to be read", func() {
			w.reads <- wireRead{frame: eth(macA, macOfA, syn(aAddr, bAddr)[:24])}
		}},
		{"an ICMP message that is not an echo request", func() { l.fromContainer(w, macOfA, testICMP(aAddr, bAddr, icmpMessage(3, 3, 0, 0, make([]byte, 8)))) }},
	} {
		l.nothingWritten(w, 20*time.Millisecond)
		c.send()
		l.nothingWritten(w, 60*time.Millisecond)
	}
	if calls := l.dialedFrom(gwA); len(calls) != 0 {
		t.Errorf("dialed %q", calls)
	}
	if stats := l.view().Stats; stats.ToStack != 0 || stats.Held != 0 || stats.Frames != 12 {
		t.Errorf("stats = %+v", stats)
	}
	for _, view := range l.view().Pairs {
		if view.State != "untested" {
			t.Errorf("pair %+v was decided", view)
		}
	}
}

func TestAnAnswerForAnAddressWhoseMACIsNotKnownIsDroppedNotGuessed(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	w := l.wires["kiri0"]

	l.fromContainer(w, macOfA, udpPacket(aAddr, bAddr, 40000, 53, []byte("query")))
	udp := <-l.dialer(gwA).udp
	br := l.bridgeOf("kiri0")
	br.mu.Lock()
	br.macs = map[netip.Addr]net.HardwareAddr{} // the container's MAC is forgotten
	br.mu.Unlock()
	if _, err := udp.Write([]byte("late answer")); err != nil {
		t.Fatal(err)
	}
	l.nothingWritten(w, 100*time.Millisecond)
	if stats := l.view().Stats; stats.NoMAC != 1 {
		t.Errorf("stats = %+v, want one reply without a MAC", stats)
	}
}

func TestTheMACsABridgeLearnsAreCapped(t *testing.T) {
	br := &bridge{macs: map[netip.Addr]net.HardwareAddr{}}
	for i := 1; i <= macCacheLimit; i++ {
		br.learn(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), macOfA)
	}
	if len(br.macs) != macCacheLimit {
		t.Fatalf("%d MACs", len(br.macs))
	}
	br.learn(aAddr, macOfA) // one more: learned anew, and it is what is kept
	if len(br.macs) != 1 {
		t.Fatalf("%d MACs after the limit", len(br.macs))
	}
	if _, ok := br.macOf(aAddr); !ok {
		t.Error("the last address learned is not kept")
	}
}

func TestPairsDecideWhatIsServedAndWhatEachBridgeReaches(t *testing.T) {
	l := newLab(t, nil)
	if view := l.view(); len(view.Bridges) != 0 || view.Running == false {
		t.Fatalf("bridges served with no pair: %+v", view)
	}
	pair, err := NewSubnetPair("172.19.0.0/16", "172.17.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.g.SetPairs([]SubnetPair{pair}); err != nil {
		t.Fatal(err)
	}
	view := l.view()
	if len(view.Bridges) != 2 || len(view.Pairs) != 2 || view.Reprobe != "300ms" {
		t.Fatalf("view = %+v", view)
	}
	for _, view := range view.Bridges {
		want, ok := map[string]string{gwA.String() + "/16": netB.String(), gwB.String() + "/16": netA.String()}[view.Address]
		if !ok {
			t.Fatalf("bridge %s is not one of the two", view.Address)
		}
		if strings.Join(view.Destinations, ",") != want || view.MTU != 1500 {
			t.Errorf("%s reaches %q (mtu %d), want %q", view.Name, view.Destinations, view.MTU, want)
		}
	}
	// A network that has a pair but no interface of this host is said so.
	far := netip.MustParsePrefix("10.20.0.0/16")
	if err := l.g.SetPairs([]SubnetPair{pair, {A: netA, B: far}}); err != nil {
		t.Fatal(err)
	}
	if view := l.view(); len(view.Bridges) != 2 || view.Errors[far.String()] == "" {
		t.Errorf("view = %+v", view)
	}
	if l.dialer(gwA) == nil || l.dialer(gwB) == nil {
		t.Fatal("each bridge dials from its own address")
	}
	// No pair: nothing is served, and what was decided is forgotten.
	l.connect(l.wires["kiri0"], 40000)
	if err := l.g.SetPairs(nil); err != nil {
		t.Fatal(err)
	}
	view = l.view()
	if len(view.Bridges) != 0 || len(view.Pairs) != 0 || len(view.Errors) != 0 {
		t.Errorf("view = %+v", view)
	}
	for name, w := range l.wires {
		waitFor(t, name+"'s wire to be closed", func() bool { return w.closes.Load() == 1 })
	}
}

func TestABridgeIsServedWhileItsInterfaceIsThere(t *testing.T) {
	var mu sync.Mutex
	hidden := true
	l := newLab(t, func(cfg *GatewayConfig) {
		cfg.Discover = 10 * time.Millisecond
		cfg.Interfaces = func() ([]Interface, error) {
			ifaces := []Interface{iface("kiri1", 2, netip.PrefixFrom(gwB, 16), macB)}
			mu.Lock()
			defer mu.Unlock()
			if !hidden {
				ifaces = append(ifaces, iface("kiri0", 1, netip.PrefixFrom(gwA, 16), macA))
			}
			return ifaces, nil
		}
	})
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	if len(l.view().Bridges) != 1 {
		t.Fatalf("bridges = %+v", l.view().Bridges)
	}
	mu.Lock()
	hidden = false
	mu.Unlock()
	waitFor(t, "kiri0 to be served", func() bool { return len(l.view().Bridges) == 2 })
	if view := l.view(); view.Errors != nil {
		t.Errorf("errors = %v", view.Errors)
	}
	l.connect(l.wires["kiri0"], 40000)
	if closes := l.wires["kiri0"].closes.Load(); closes != 0 {
		t.Errorf("kiri0's wire was closed %d times while served", closes)
	}
}

func TestABridgeThatCannotBeOpenedIsSaidAndTriedAgain(t *testing.T) {
	var mu sync.Mutex
	tries := 0
	l := newLab(t, func(cfg *GatewayConfig) {
		cfg.Discover = 10 * time.Millisecond
		cfg.Wire = func(Interface) (wire, error) {
			mu.Lock()
			defer mu.Unlock()
			tries++
			if tries <= 4 {
				return nil, errors.New("operation not permitted")
			}
			return newFakeWire(), nil
		}
	})
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	view := l.view()
	if len(view.Bridges) != 0 || !strings.Contains(view.Errors[netA.String()], "operation not permitted") || !strings.Contains(view.Errors[netB.String()], "operation not permitted") {
		t.Errorf("view = %+v", view)
	}
	waitFor(t, "the bridges to be opened", func() bool { return len(l.view().Bridges) == 2 })
	if view := l.view(); view.Errors != nil {
		t.Errorf("errors = %v after the bridges opened", view.Errors)
	}
}

func TestTheGatewayClosesWithItsBridges(t *testing.T) {
	l := newLab(t, nil)
	if err := l.pair(); err != nil {
		t.Fatal(err)
	}
	if !l.view().Running {
		t.Fatal("not running")
	}
	l.g.Close()
	if view := l.view(); view.Running || len(view.Bridges) != 0 {
		t.Errorf("view = %+v after Close", view)
	}
	for name, w := range l.wires {
		if w.closes.Load() != 1 {
			t.Errorf("%s's wire was closed %d times, want once", name, w.closes.Load())
		}
	}
	if err := l.g.Start(context.Background()); err != nil {
		t.Fatalf("it did not start again: %v", err)
	}
	if err := l.g.Start(context.Background()); err == nil {
		t.Error("started twice")
	}
}

func TestHostInterfacesReadIPv4AddressesAsIPv4Prefixes(t *testing.T) {
	ifaces, err := hostInterfaces()
	if err != nil {
		t.Skip("the interfaces cannot be listed here:", err)
	}
	for _, iface := range ifaces {
		if !iface.Address.Addr().Is4() || !iface.Address.IsValid() {
			t.Errorf("%s: %v is not an IPv4 prefix", iface.Name, iface.Address)
		}
	}
	// net.ParseCIDR's form of a prefix, as an interface address may give it.
	_, ipnet, _ := net.ParseCIDR("172.17.0.1/16")
	if prefix, ok := ipv4PrefixOf(ipnet); !ok || prefix.String() != "172.17.0.0/16" {
		t.Errorf("prefix = %v, %v", prefix, ok)
	}
	if _, ok := ipv4PrefixOf(&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}); ok {
		t.Error("an IPv6 address is not one of the gateway's")
	}
	// As an interface gives its gateway: the address with its host bits, not
	// the network's. It is what the stack and the dialer take as their own.
	if prefix, ok := ipv4PrefixOf(&net.IPNet{IP: net.IPv4(172, 17, 0, 1).To16(), Mask: net.CIDRMask(16, 32)}); !ok || prefix.String() != "172.17.0.1/16" {
		t.Errorf("gateway = %v, %v; want 172.17.0.1/16", prefix, ok)
	}
}

// A UDP connection's socket gets as large a receive buffer as the system
// grants: never the less than it had.
func TestASourcedDialerBuffersTheRepliesOfAUDPConnection(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Skip("no UDP socket here:", err)
	}
	defer conn.Close()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Skip(err)
	}
	buffer := func() int {
		t.Helper()
		var size int
		var sockErr error
		raw.Control(func(fd uintptr) {
			size, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
		})
		if sockErr != nil {
			t.Fatal(sockErr)
		}
		return size
	}
	before := buffer()
	control := newSourcedDialer(gwA).(sourcedDialer).forNetwork("udp4").Control
	if control == nil {
		t.Fatal("a UDP connection's receive buffer is left to the system's default")
	}
	if err := control("udp4", "127.0.0.1:53", raw); err != nil {
		t.Fatal(err)
	}
	if after := buffer(); after < before {
		t.Errorf("receive buffer %d, was %d", after, before)
	}
	t.Logf("UDP receive buffer: %d -> %d bytes", before, buffer())
}

func TestASourcedDialerBindsToTheAddressGivenForEachNetwork(t *testing.T) {
	d := newSourcedDialer(gwA).(sourcedDialer)
	for _, c := range []struct{ network, want string }{{"tcp4", "172.17.0.1:0"}, {"udp4", "172.17.0.1:0"}, {"tcp6", ""}} {
		dialer := d.forNetwork(c.network)
		if dialer.Timeout != defaultDialTimeout || dialer.LocalAddr != nil && dialer.LocalAddr.String() != c.want || dialer.LocalAddr == nil && c.want != "" {
			t.Errorf("%s: dialer = %+v", c.network, dialer)
		}
	}
}
