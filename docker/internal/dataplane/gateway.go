package dataplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// The gateway answers, as the gateway of each network's bridge, what containers
// send to another network they are paired with. The host's kernel drops that
// traffic (the engine isolates its networks), and with the gateway answering
// it through the host's own connections, containers of two networks reach
// each other without NET_ADMIN and without a rule written.
//
// The gateway takes a pair over only where the kernel is seen to drop the
// traffic: see pairProbe for how a held SYN tells.

// Interface is one of the host's interfaces, as the gateway takes a bridge to
// be: what a raw socket is bound with.
type Interface struct {
	Name    string
	Index   int
	MTU     int
	MAC     net.HardwareAddr
	Address netip.Prefix // its IPv4 address and network
}

// GatewayConfig configures the gateway.
type GatewayConfig struct {
	// Reprobe is how long what was decided of a network pair stands before
	// the next SYN tests the kernel again.
	Reprobe time.Duration
	// Hold is how long the SYN of a test is held back for the kernel's own
	// handling of it to show.
	Hold time.Duration
	// Discover is how often the bridges are looked for again: networks come
	// and go while the connector runs.
	Discover time.Duration

	UDPTimeout   time.Duration // a bridge's UDP flow closes when idle this long
	EchoTimeout  time.Duration // an echo gets this long to come back
	DialTimeout  time.Duration // a local connection gets this long to open
	TCPKeepAlive time.Duration // an idle TCP session is probed after this

	// Interfaces lists the host's interfaces that have an IPv4 address; nil
	// is the system's.
	Interfaces func() ([]Interface, error)
	// Wire opens an interface's link: frames of it in, frames to it out. Nil
	// is a raw socket on it, which needs NET_RAW.
	Wire func(Interface) (wire, error)
	// EchoSocket opens the socket a bridge's pings go through; nil is the
	// system's, and pings go unanswered where none can be had.
	EchoSocket func() (EchoSocket, error)
	// Dialer gives the dialer a bridge connects to destinations with, from
	// the bridge's own address: src. Nil is the system's, from src.
	Dialer func(src netip.Addr) Dialer
}

// GatewayStats counts what the gateway does with the frames it reads, each
// step apart, so that a frame that stopped going anywhere can be located.
type GatewayStats struct {
	Frames, ToStack, Held, NoMAC, SendErrors atomic.Uint64
	FromHost                                 atomic.Uint64 // frames the host sent, as the kernel does to a container
	KernelErrors                             atomic.Uint64 // among them, ICMP errors from a network's gateway address
}

// GatewayStatsView is a snapshot of GatewayStats.
type GatewayStatsView struct {
	Frames       uint64 `json:"frames"`
	ToStack      uint64 `json:"to_stack"`
	Held         uint64 `json:"held"`
	NoMAC        uint64 `json:"no_mac"`
	SendErrors   uint64 `json:"send_errors"`
	FromHost     uint64 `json:"from_host"`
	KernelErrors uint64 `json:"kernel_errors"`
}

func (s *GatewayStats) View() GatewayStatsView {
	return GatewayStatsView{
		Frames:     s.Frames.Load(),
		ToStack:    s.ToStack.Load(),
		Held:       s.Held.Load(),
		NoMAC:      s.NoMAC.Load(),
		SendErrors: s.SendErrors.Load(),
		FromHost:   s.FromHost.Load(), KernelErrors: s.KernelErrors.Load(),
	}
}

// BridgeView is one of the gateways, as the status reports it.
type BridgeView struct {
	Name         string    `json:"name"`
	Address      string    `json:"address"`
	MAC          string    `json:"mac"`
	MTU          int       `json:"mtu"`
	Destinations []string  `json:"destinations"`
	EchoOff      string    `json:"echo_relay_off,omitempty"`
	Stats        StatsView `json:"stats"`
}

// GatewayView is the gateway as the status reports it.
type GatewayView struct {
	Running bool              `json:"running"`
	Reprobe string            `json:"reprobe"`
	Pairs   []PairView        `json:"pairs"`
	Bridges []BridgeView      `json:"bridges"`
	Errors  map[string]string `json:"errors,omitempty"`
	Stats   GatewayStatsView  `json:"stats"`
}

// Gateway is the bridges' gateway.
type Gateway struct {
	cfg   GatewayConfig
	log   func(format string, args ...any)
	pairs *Pairs
	stats GatewayStats
	own   atomic.Value // []netip.Addr: the host's; a packet to one is not the gateway's to take

	refreshMu sync.Mutex // one look for bridges at a time
	mu        sync.Mutex // guards the rest
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	bridges   []*bridge
	probes    map[pairKey]*pairProbe
	errors    map[string]string // network -> why its bridge is not served
}

// DefaultGatewayReprobe is the gateway's default for how long what was
// decided of a network pair stands.
const DefaultGatewayReprobe = 60 * time.Second

const (
	defaultGatewayReprobe  = DefaultGatewayReprobe
	defaultGatewayHold     = 60 * time.Millisecond
	defaultGatewayDiscover = 3 * time.Second

	ethIPv4 = 0x0800

	tcpFlagRST = 0x04
	tcpFlagSYN = 0x02
	tcpFlagACK = 0x10

	// icmpDestUnreachable, with the refused packet's header inside, is how
	// the kernel refuses a destination.
	icmpDestUnreachable = 3

	// macCacheLimit caps the addresses a bridge keeps a MAC for.
	macCacheLimit = 4096

	// bridgeIn and bridgeOut are how many packets wait between a bridge's
	// link and its stack.
	bridgeIn, bridgeOut = 64, 512

	// wireIdle is how long a wire's receive waits: its reader wakes this
	// often to see whether it is done.
	wireIdle = time.Second

	// rawRecvBuffer is the receive buffer asked of a bridge's raw socket, and
	// of the datagram sockets a bridge's flows are connected with: as far as
	// the system grants (net.core.rmem_max on Linux).
	rawRecvBuffer = 1 << 22
)

// errWireIdle says the wire's receive timed out, as it does now and then for
// its reader to see whether it is done: nothing was read.
var errWireIdle = errors.New("wire: nothing to read")

// NewGateway builds one with an empty policy: it serves nothing until pairs
// are set. log is told of what it decides; nil is "[GATEWAY] " lines on
// standard output.
func NewGateway(cfg GatewayConfig, log func(format string, args ...any)) (*Gateway, error) {
	if cfg.Reprobe <= 0 {
		cfg.Reprobe = defaultGatewayReprobe
	}
	if cfg.Hold <= 0 {
		cfg.Hold = defaultGatewayHold
	}
	if cfg.Discover <= 0 {
		cfg.Discover = defaultGatewayDiscover
	}
	if cfg.Interfaces == nil {
		cfg.Interfaces = hostInterfaces
	}
	if cfg.Wire == nil {
		cfg.Wire = newRawWire
	}
	if cfg.EchoSocket == nil {
		cfg.EchoSocket = newSystemEchoSocket
	}
	if cfg.Dialer == nil {
		cfg.Dialer = newSourcedDialer
	}
	if log == nil {
		log = func(format string, args ...any) { fmt.Printf("[GATEWAY] "+format+"\n", args...) }
	}
	pairs, _ := NewPairs(nil) // nothing allowed: nothing to fail on
	g := &Gateway{cfg: cfg, log: log, pairs: pairs, probes: map[pairKey]*pairProbe{}}
	g.own.Store([]netip.Addr(nil)) // as empty until the first look: the type is set once
	return g, nil
}

// SetPairs gives the gateway the network pairs whose containers reach each
// other. A bad set is an error and changes nothing; nil allows nothing, and
// the bridges are let go of.
func (g *Gateway) SetPairs(pairs []SubnetPair) error {
	set, err := NewPairs(pairs)
	if err != nil {
		return fmt.Errorf("network pairs: %w", err)
	}
	g.pairs.Set(set.All())
	if g.context() != nil {
		g.refresh()
	}
	return nil
}

// Start looks for the bridges of the pairs and serves them, and looks again
// until ctx is done. Nothing is served for networks with no pair.
func (g *Gateway) Start(ctx context.Context) error {
	g.mu.Lock()
	if g.cancel != nil {
		g.mu.Unlock()
		return errors.New("gateway: already started")
	}
	g.ctx, g.cancel = context.WithCancel(ctx)
	g.done = make(chan struct{})
	g.mu.Unlock()

	g.refresh()
	go func() {
		defer close(g.done)
		ticker := time.NewTicker(g.cfg.Discover)
		defer ticker.Stop()
		for g.ctx.Err() == nil {
			select {
			case <-g.ctx.Done():
			case <-ticker.C:
				g.refresh()
			}
		}
		g.stop()
	}()
	return nil
}

// Close stops serving: the bridges' links and stacks are closed with their
// sessions. It returns once all are.
func (g *Gateway) Close() {
	g.mu.Lock()
	cancel, done := g.cancel, g.done
	g.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (g *Gateway) context() context.Context {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ctx
}

// stop lets go of the bridges and returns once each is closed down; it is
// called once the context is done.
func (g *Gateway) stop() {
	g.refreshMu.Lock()
	defer g.refreshMu.Unlock()
	g.mu.Lock()
	bridges := g.bridges
	for _, br := range bridges {
		br.cancel()
	}
	g.bridges, g.errors = nil, nil
	g.ctx, g.cancel, g.done = nil, nil, nil
	g.mu.Unlock()
	for _, br := range bridges {
		<-br.done // not under the lock: the reader takes it for what it reads
	}
}

// refresh looks for the bridges the pairs name, serves those found, lets go
// of the others, and gives each served bridge what it may reach.
func (g *Gateway) refresh() {
	g.refreshMu.Lock()
	defer g.refreshMu.Unlock()
	ctx := g.context()
	if ctx == nil {
		return // not started
	}
	ifaces, err := g.cfg.Interfaces()
	if err != nil {
		g.setErrors(map[string]string{"interfaces": err.Error()})
		return
	}
	own := make([]netip.Addr, 0, len(ifaces))
	for _, iface := range ifaces {
		own = append(own, iface.Address.Addr())
	}
	wanted := map[netip.Prefix]Interface{}
	for _, network := range g.pairs.Networks() {
		for _, iface := range ifaces {
			if network.Contains(iface.Address.Addr()) {
				wanted[network] = iface // the first interface of the network, as listed
				break
			}
		}
	}

	g.mu.Lock()
	errs := map[string]string{}
	kept := make([]*bridge, 0, len(wanted))
	for _, br := range g.bridges {
		if w, ok := wanted[br.network]; ok && sameInterface(w, br.link) {
			kept = append(kept, br)
		} else {
			br.cancel()
			g.log("bridge %s: %s is no longer served", br.link.Name, br.network)
		}
	}
	for network, iface := range wanted {
		if slices.ContainsFunc(kept, func(br *bridge) bool { return br.network == network }) {
			continue
		}
		br, err := g.openBridge(ctx, network, iface)
		if err != nil {
			errs[network.String()] = err.Error()
			continue
		}
		kept = append(kept, br)
		g.log("bridge %s: %s, gateway %s", iface.Name, network, iface.Address.Addr())
	}
	for _, network := range g.pairs.Networks() {
		if _, ok := wanted[network]; !ok {
			errs[network.String()] = "no interface of this host has an address in the network"
		}
	}
	slices.SortFunc(kept, func(a, b *bridge) int { return a.network.Addr().Compare(b.network.Addr()) })
	if len(errs) == 0 {
		errs = nil // nothing to say
	}
	g.bridges, g.errors = kept, errs
	g.own.Store(own)
	g.pruneProbesLocked()
	g.mu.Unlock()

	for _, br := range kept {
		_ = br.net.Destinations().SetDestinations(g.prefixCIDRs(g.pairs.Destinations(br.gateway())))
	}
}

func (g *Gateway) setErrors(errs map[string]string) {
	g.mu.Lock()
	g.errors = errs
	g.mu.Unlock()
}

func sameInterface(a, b Interface) bool {
	return a.Name == b.Name && a.Index == b.Index && a.Address == b.Address
}

// pruneProbesLocked forgets what was decided of pairs that are no more.
func (g *Gateway) pruneProbesLocked() {
	for key := range g.probes {
		if _, _, ok := g.pairs.Between(key.from.Addr(), key.to.Addr()); !ok {
			delete(g.probes, key)
		}
	}
}

func (g *Gateway) prefixCIDRs(prefixes []netip.Prefix) []string {
	out := make([]string, len(prefixes))
	for i, prefix := range prefixes {
		out[i] = prefix.String()
	}
	return out
}

// View is the gateway's status: each pair with what was decided of it, and
// each bridge served.
func (g *Gateway) View() GatewayView {
	g.mu.Lock()
	view := GatewayView{Running: g.cancel != nil, Reprobe: g.cfg.Reprobe.String(), Errors: g.errors, Stats: g.stats.View()}
	pairs := make([]PairView, 0, 2*len(g.pairs.All()))
	for _, pair := range g.pairs.All() {
		for _, key := range []pairKey{{pair.A, pair.B}, {pair.B, pair.A}} {
			pairs = append(pairs, g.probeLocked(key).view())
		}
	}
	bridges := make([]BridgeView, 0, len(g.bridges))
	for _, br := range g.bridges {
		bridges = append(bridges, BridgeView{
			Name: br.link.Name, Address: netip.PrefixFrom(br.gateway(), br.link.Address.Bits()).String(), MAC: br.link.MAC.String(), MTU: br.link.MTU,
			Destinations: g.prefixCIDRs(br.net.Destinations().Prefixes()),
			EchoOff:      br.net.EchoOff(), Stats: br.net.Stats(),
		})
	}
	g.mu.Unlock()
	view.Pairs, view.Bridges = pairs, bridges
	return view
}

// Retest asks that the next SYN of the pair tests the kernel again, whatever
// was decided of it. It says false for a pair that is not in the policy.
func (g *Gateway) Retest(from, to netip.Prefix) (PairView, bool) {
	if _, _, ok := g.pairs.Between(from.Addr(), to.Addr()); !ok {
		return PairView{}, false
	}
	g.mu.Lock()
	p := g.probeLocked(pairKey{from, to})
	p.retest()
	view := p.view()
	g.mu.Unlock()
	return view, true
}

func (g *Gateway) probeLocked(key pairKey) *pairProbe {
	if p, ok := g.probes[key]; ok {
		return p
	}
	p := &pairProbe{key: key, note: g.log}
	g.probes[key] = p
	return p
}

// probeFor is what was decided of the pair; a pair not seen before is untested.
func (g *Gateway) probeFor(from, to netip.Prefix) *pairProbe {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.probeLocked(pairKey{from, to})
}

// bridge is one network's gateway: its link, its stack, and what it learned
// of the containers on it.
type bridge struct {
	network netip.Prefix // the side of a pair this bridge is
	link    Interface
	wire    wire
	net     *Netstack
	echo    EchoSocket // opened here, and closed with the bridge: the stack does not own it

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed once the reader left, with the link and the echo socket closed
	in     chan []byte   // packets of it to the stack
	out    chan []byte   // packets the stack sends

	mu   sync.Mutex
	macs map[netip.Addr]net.HardwareAddr // containers' addresses, learned from their frames
}

func (g *Gateway) openBridge(ctx context.Context, network netip.Prefix, iface Interface) (*bridge, error) {
	w, err := g.cfg.Wire(iface)
	if err != nil {
		return nil, fmt.Errorf("bridge %s: %w", iface.Name, err)
	}
	echo, _ := g.cfg.EchoSocket() // nil where none can be had: pings then go unanswered
	mtu := iface.MTU
	if mtu <= 0 || mtu > 65535 {
		mtu = MTU
	}
	n, err := NewNetstack(NetstackConfig{
		Local: iface.Address.Addr(), Prefix: iface.Address, MTU: mtu,
		LinkOffloadsChecksums: true,
		UDPTimeout:            g.cfg.UDPTimeout, EchoTimeout: g.cfg.EchoTimeout,
		DialTimeout: g.cfg.DialTimeout, TCPKeepAlive: g.cfg.TCPKeepAlive,
		Dialer: g.cfg.Dialer(iface.Address.Addr()), Echo: echo,
	})
	if err != nil {
		_ = w.close()
		return nil, fmt.Errorf("bridge %s: %w", iface.Name, err)
	}
	if why := n.EchoOff(); why != "" {
		g.log("bridge %s: pings are not relayed (%s)", iface.Name, why)
	}
	br := &bridge{network: network, link: iface, wire: w, net: n, echo: echo, macs: map[netip.Addr]net.HardwareAddr{},
		done: make(chan struct{}), in: make(chan []byte, bridgeIn), out: make(chan []byte, bridgeOut)}
	br.ctx, br.cancel = context.WithCancel(ctx)
	go n.Run(br.ctx, br.in, br.out)
	go g.readFrames(br)
	go g.writeFrames(br)
	return br, nil
}

func (br *bridge) gateway() netip.Addr { return br.link.Address.Addr() }

// readFrames reads the bridge until it is no longer served: what its
// containers send to the gateway, and what the kernel sends them.
func (g *Gateway) readFrames(br *bridge) {
	buf := make([]byte, 65536)
	for br.ctx.Err() == nil {
		n, outgoing, err := br.wire.receive(buf)
		if err != nil {
			if err != errWireIdle {
				time.Sleep(50 * time.Millisecond) // the wire fails: do not spin
			}
			continue
		}
		g.handleFrame(br, buf[:n], outgoing)
	}
	_ = br.wire.close()
	if br.echo != nil {
		_ = br.echo.Close()
	}
	close(br.done)
}

// writeFrames sends what a bridge's stack writes, framed for the container it
// goes to.
func (g *Gateway) writeFrames(br *bridge) {
	for {
		select {
		case <-br.ctx.Done():
			return
		case pkt := <-br.out:
			g.send(br, pkt)
		}
	}
}

func (g *Gateway) send(br *bridge, pkt []byte) {
	mac, ok := br.macOf(netip.AddrFrom4([4]byte(pkt[16:20])))
	if !ok {
		g.stats.NoMAC.Add(1) // never guess where a container is
		return
	}
	frame := make([]byte, 14+len(pkt))
	copy(frame, mac)
	copy(frame[6:], br.link.MAC)
	binary.BigEndian.PutUint16(frame[12:14], ethIPv4)
	copy(frame[14:], pkt)
	if err := br.wire.send(frame); err != nil && br.ctx.Err() == nil {
		g.stats.SendErrors.Add(1)
	}
}

// frame is an Ethernet frame carrying IPv4, as read.
type frame struct {
	raw         []byte // the whole frame, in the reader's buffer
	ip          []byte // the IPv4 packet in it
	src, dst    netip.Addr
	proto       byte
	hl          int  // the IPv4 header's length
	fragment    bool // a fragment, or one with options the stack does not take
	toBridge    bool // destined to the bridge's own MAC
	transportOK bool // 8 bytes of transport header follow the IP header
}

// handleFrame takes a frame read on a bridge. outgoing says the host sent it;
// otherwise it came in from a port, which is where the containers are.
func (g *Gateway) handleFrame(br *bridge, raw []byte, outgoing bool) {
	g.stats.Frames.Add(1)
	f, ok := parseFrame(raw, br.link.MAC)
	if !ok {
		return
	}
	if outgoing {
		g.stats.FromHost.Add(1)
	}
	if f.toBridge {
		g.toGateway(br, f, outgoing)
	} else {
		g.byTheKernel(br, f, outgoing)
	}
}

func parseFrame(raw []byte, bridgeMAC net.HardwareAddr) (frame, bool) {
	if len(raw) < 14+ipv4Header || binary.BigEndian.Uint16(raw[12:14]) != ethIPv4 || raw[14]>>4 != 4 {
		return frame{}, false
	}
	ip := raw[14:]
	hl := int(ip[0]&0x0f) * 4
	if hl < ipv4Header || len(ip) < hl {
		return frame{}, false
	}
	return frame{
		raw: raw, ip: ip, hl: hl, proto: ip[9],
		src: netip.AddrFrom4([4]byte(ip[12:16])), dst: netip.AddrFrom4([4]byte(ip[16:20])),
		fragment:    ip[6]&0x1f != 0 || ip[7] != 0 || ip[6]&0x20 != 0,
		toBridge:    bytes.Equal(raw[0:6], bridgeMAC),
		transportOK: len(ip) >= hl+8,
	}, true
}

// toGateway takes what came to the bridge's own address from a container of
// its network, bound for another network.
func (g *Gateway) toGateway(br *bridge, f frame, outgoing bool) {
	if outgoing || !f.transportOK {
		return // the host's own is not a container's; too short to say what it is
	}
	if slices.Contains(g.own.Load().([]netip.Addr), f.dst) {
		return // to the host itself, on any of its addresses: the kernel answers
	}
	if !br.link.Address.Contains(f.src) {
		return // not from a container of this network
	}
	from, to, ok := g.pairs.Between(br.gateway(), f.dst)
	if !ok {
		return // not a network paired with this one: its own included, as a pair's two networks are disjoint
	}
	br.learn(f.src, f.raw[6:12]) // where its answers go
	if f.fragment {
		return // the stack cannot reassemble
	}
	probe := g.probeFor(from, to)
	switch {
	case f.proto == syscall.IPPROTO_TCP:
		g.segment(br, probe, f)
	case f.proto == syscall.IPPROTO_ICMP && f.ip[f.hl] == icmpEchoRequest && f.ip[f.hl+1] == 0:
		if probe.takes() {
			g.push(br, f.ip) // the stack relays it, so a reply means the destination answered
		}
	case f.proto == syscall.IPPROTO_UDP:
		if probe.takes() {
			g.push(br, f.ip)
		}
	}
}

// segment takes a TCP segment of the pair: on to the stack, dropped, or held
// back for a test. A test waits in its own goroutine: the bridge is still read
// meanwhile, as the evidence of a test comes in on it.
func (g *Gateway) segment(br *bridge, probe *pairProbe, f frame) {
	seg := f.ip[f.hl:]
	key := flowKey{src: f.src.As4(), dst: f.dst.As4(), sport: binary.BigEndian.Uint16(seg[0:2]), dport: binary.BigEndian.Uint16(seg[2:4])}
	flags := seg[13]
	if flags&(tcpFlagACK|tcpFlagRST) != 0 {
		probe.acknowledged(key)
	}
	syn := flags&tcpFlagSYN != 0 && flags&tcpFlagACK == 0
	switch probe.segment(key, syn, g.cfg.Reprobe, g.cfg.Hold) {
	case segmentPass:
		g.push(br, f.ip)
	case segmentHold:
		g.stats.Held.Add(1)
		held := append([]byte(nil), f.ip...)
		go func() {
			if probe.test(g.cfg.Hold) {
				g.push(br, held)
			}
		}()
	}
}

// byTheKernel takes a frame that is not to the bridge's own address and says
// what it tells of the kernel: what the kernel sent a container is a refusal,
// and what came in from a port of another network's address reached the
// container by the kernel's own forwarding.
func (g *Gateway) byTheKernel(br *bridge, f frame, outgoing bool) {
	if !f.transportOK || f.fragment {
		return
	}
	if outgoing {
		if f.proto != syscall.IPPROTO_ICMP || f.ip[f.hl] != icmpDestUnreachable || f.src != br.gateway() {
			return
		}
		g.stats.KernelErrors.Add(1)
		inner := f.ip[f.hl+icmpHeader:]
		if len(inner) < ipv4Header || inner[0]>>4 != 4 {
			return
		}
		refused := netip.AddrFrom4([4]byte(inner[16:20]))
		if br.link.Address.Contains(refused) {
			return // inside this network: not traffic of a pair
		}
		if from, to, ok := g.pairs.Between(br.gateway(), refused); ok {
			g.probeFor(from, to).refused(refused.String())
		}
		return
	}
	if br.link.Address.Contains(f.src) {
		return // from a container of this network: the bridge itself forwards it
	}
	from, to, ok := g.pairs.Between(f.src, f.dst)
	if !ok || !to.Contains(br.gateway()) {
		return
	}
	g.probeFor(from, to).replyPassed(f.src.String())
}

// push hands a packet of a container to the bridge's stack, as a copy: the
// reader's buffer is reused.
func (g *Gateway) push(br *bridge, pkt []byte) {
	select {
	case <-br.ctx.Done():
	case br.in <- append([]byte(nil), pkt...):
		g.stats.ToStack.Add(1)
	}
}

// learn keeps where a container's answers go, from the frame it sent.
func (br *bridge) learn(addr netip.Addr, mac []byte) {
	br.mu.Lock()
	defer br.mu.Unlock()
	if _, known := br.macs[addr]; !known && len(br.macs) >= macCacheLimit {
		br.macs = map[netip.Addr]net.HardwareAddr{} // full: learn anew
	}
	br.macs[addr] = net.HardwareAddr(append([]byte(nil), mac...))
}

func (br *bridge) macOf(addr netip.Addr) (net.HardwareAddr, bool) {
	br.mu.Lock()
	defer br.mu.Unlock()
	mac, ok := br.macs[addr]
	return mac, ok
}

// hostInterfaces lists the host's interfaces that are up, have a MAC and an
// IPv4 address: one entry per address.
func hostInterfaces() ([]Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []Interface
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || len(iface.HardwareAddr) == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if prefix, ok := ipv4PrefixOf(addr); ok {
				out = append(out, Interface{Name: iface.Name, Index: iface.Index, MTU: iface.MTU, MAC: iface.HardwareAddr, Address: prefix})
			}
		}
	}
	return out, nil
}

// ipv4PrefixOf reads an interface address as an IPv4 network; anything else
// is not one. The address is taken as four bytes: that is what a prefix of it
// must hold, and net.ParseCIDR's mapped form is a prefix of another network.
func ipv4PrefixOf(addr net.Addr) (netip.Prefix, bool) {
	ipnet, ok := addr.(*net.IPNet)
	if !ok {
		return netip.Prefix{}, false
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 || ipnet.IP.To4() == nil {
		return netip.Prefix{}, false
	}
	// The address is kept, not masked: it is the network's gateway, and the
	// stack's and the dialer's own.
	return netip.PrefixFrom(netip.AddrFrom4([4]byte(ipnet.IP.To4())), ones), true
}

// newSystemEchoSocket is the system's ICMP socket, as the gateway opens one
// per bridge.
func newSystemEchoSocket() (EchoSocket, error) {
	socket, _, err := NewSystemEchoSocket()
	return socket, err
}

// sourcedDialer opens the connections to destinations from one of the host's
// addresses: the bridge's own, so that the destination sees which network the
// request came from, and not the one of its own.
type sourcedDialer struct {
	src     netip.Addr
	timeout time.Duration
}

func newSourcedDialer(src netip.Addr) Dialer {
	return sourcedDialer{src: src, timeout: defaultDialTimeout}
}

func (d sourcedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.forNetwork(network).DialContext(ctx, network, addr)
}

// forNetwork is the system's dialer for the network, bound to the address if
// it is one the stack dials in.
func (d sourcedDialer) forNetwork(network string) *net.Dialer {
	src := d.src.As4()
	dialer := &net.Dialer{Timeout: d.timeout}
	switch network {
	case "tcp4":
		dialer.LocalAddr = &net.TCPAddr{IP: net.IP(src[:])}
	case "udp4":
		dialer.LocalAddr = &net.UDPAddr{IP: net.IP(src[:])}
		// A burst of replies has room to wait: the stack takes them one at a
		// time, and the system's default buffer, about 200 KiB, dropped the
		// rest of a thousand of them (UdpRcvbufErrors on the VM).
		dialer.Control = bufferReceives(rawRecvBuffer)
	}
	return dialer
}

// bufferReceives is a dialer's Control that sets the socket's receive buffer
// to size, as far as the system allows: a larger one is the system's to grant.
func bufferReceives(size int) func(network, address string, c syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var err error
		c.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, size) })
		return err
	}
}
