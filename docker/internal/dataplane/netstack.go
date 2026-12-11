package dataplane

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// Dialer opens the local connections a forwarded session needs.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// NetstackConfig configures the user-space data plane.
type NetstackConfig struct {
	// Local is this end's tunnel address, as the host sees it.
	Local netip.Addr
	// Prefix is the tunnel network; the host's address is reached through it.
	Prefix netip.Prefix
	// MTU of the tunnel, which the stack's segment sizes follow.
	MTU int
	// LocalPorts are the ports of the tunnel address this process serves:
	// each is listened on there and connected to on 127.0.0.1. Without a TUN
	// device there is no interface to serve them on.
	LocalPorts []uint16
	// Allowed are the CIDR prefixes the host may reach, all IPv4.
	Allowed []string
	// LinkOffloadsChecksums says the link's packets may carry a checksum as
	// the sender's checksum offload left it, the pseudo-header sum, as frames
	// tapped from a bridge may: the stack then takes checksums as right
	// instead of checking them.
	LinkOffloadsChecksums bool

	UDPTimeout   time.Duration // a UDP flow closes when idle this long
	EchoTimeout  time.Duration // an echo gets this long to come back
	DialTimeout  time.Duration // a local connection gets this long to open
	TCPKeepAlive time.Duration // an idle TCP session is probed after this

	// Dialer opens the local connections; the default is net.Dialer.
	Dialer Dialer
	// Echo relays pings; the default is this process's ICMP socket. Echo is
	// off where none can be had, and then pings to containers go unanswered.
	Echo EchoSocket
}

// Netstack is the user-space data plane: a gVisor network stack whose link is
// the tunnel. It ends TCP and UDP sessions and connects to each destination
// itself, relays echo requests, and serves this end's own tunnel address.
type Netstack struct {
	cfg        NetstackConfig
	stack      *stack.Stack
	endpoint   *channel.Endpoint
	listeners  []net.Listener
	dest       *Destinations
	dialer     Dialer
	echo       *EchoRelay
	echoOff    string // why echo is off, when it is
	echoSocket string // the system's kind of ICMP socket, when the relay uses one
	ctx        context.Context
	closed     sync.Once // Close: the listeners, then the stack, once

	stats Stats
}

const (
	defaultUDPTimeout   = 90 * time.Second
	defaultEchoTimeout  = 2 * time.Second
	defaultDialTimeout  = 10 * time.Second
	defaultTCPKeepAlive = 60 * time.Second

	// backlog is how many connections may be opening at once.
	backlog = 256
	// tcpKeepaliveInterval and tcpKeepaliveCount are how keepalive probes
	// follow the idle time, and how many may go unanswered.
	tcpKeepaliveInterval = 15 * time.Second
	tcpKeepaliveCount    = 4
	// udpBuffer is the largest datagram a UDP session is read in.
	udpBuffer = 65535
	// udpReceiveBuffer is a UDP flow's receive buffer, as large as the stack
	// allows: a burst of datagrams has room to queue while the flow's
	// connection is dialed and its pumps start. The stack's default, 32 KiB,
	// held some twenty datagrams and dropped the rest of a burst.
	udpReceiveBuffer = int64(udp.MaxBufferSize)

	// loopback is where this end's own ports are served.
	loopback = "127.0.0.1"
)

// NewNetstack builds the data plane. Echo is off, not an error, where no ICMP
// socket can be had: TCP and UDP do not need one.
func NewNetstack(cfg NetstackConfig) (*Netstack, error) {
	cfg.Local, cfg.Prefix = cfg.Local.Unmap(), unmapPrefix(cfg.Prefix)
	if !cfg.Local.Is4() || cfg.Local.BitLen() != 32 || !cfg.Prefix.IsValid() || !cfg.Prefix.Contains(cfg.Local) {
		return nil, fmt.Errorf("netstack: %v must be an IPv4 address in %v", cfg.Local, cfg.Prefix)
	}
	if cfg.MTU <= 0 {
		cfg.MTU = MTU
	}
	if cfg.UDPTimeout <= 0 {
		cfg.UDPTimeout = defaultUDPTimeout
	}
	if cfg.EchoTimeout <= 0 {
		cfg.EchoTimeout = defaultEchoTimeout
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.TCPKeepAlive <= 0 {
		cfg.TCPKeepAlive = defaultTCPKeepAlive
	}
	if cfg.Dialer == nil {
		cfg.Dialer = &net.Dialer{}
	}
	dest, err := NewDestinations(cfg.Allowed)
	if err != nil {
		return nil, fmt.Errorf("netstack: %w", err)
	}

	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4},
	})
	// The endpoint carries raw IPv4 packets: no Ethernet, no ARP.
	endpoint := channel.New(512, uint32(cfg.MTU), "")
	var link stack.LinkEndpoint = endpoint
	if cfg.LinkOffloadsChecksums {
		link = offloadingLink{endpoint}
	}
	for _, step := range []struct {
		what string
		do   func() tcpip.Error
	}{
		{"create the link", func() tcpip.Error { return s.CreateNIC(1, link) }},
		{"own address", func() tcpip.Error {
			return s.AddProtocolAddress(1, tcpip.ProtocolAddress{
				Protocol:          ipv4.ProtocolNumber,
				AddressWithPrefix: tcpip.AddrFrom4(cfg.Local.As4()).WithPrefix(),
			}, stack.AddressProperties{})
		}},
		// Take packets for any destination: a destination not allowed is
		// dropped before the stack sees it, and gets none of its answers.
		{"spoofing", func() tcpip.Error { return s.SetSpoofing(1, true) }},
		{"promiscuous mode", func() tcpip.Error { return s.SetPromiscuousMode(1, true) }},
	} {
		if err := step.do(); err != nil {
			return nil, fmt.Errorf("netstack: %s: %s", step.what, err.String())
		}
	}
	s.SetRouteTable([]tcpip.Route{{Destination: subnetOf(cfg.Prefix), NIC: 1}})

	n := &Netstack{cfg: cfg, stack: s, endpoint: endpoint, dest: dest, dialer: cfg.Dialer}
	for _, port := range cfg.LocalPorts {
		// A SYN to the stack's own address is answered by the stack, and
		// only an endpoint of its own keeps it from being reset: hence a
		// listener for each port this process serves.
		ln, err := gonet.ListenTCP(s, tcpip.FullAddress{Addr: tcpip.AddrFrom4(cfg.Local.As4()), Port: port}, ipv4.ProtocolNumber)
		if err != nil {
			n.Close()
			return nil, fmt.Errorf("netstack: port %d on %v: %w", port, cfg.Local, err)
		}
		n.listeners = append(n.listeners, ln)
	}

	// A system ICMP socket that opens says which kind it is; one that does
	// not says why, and pings then go unanswered, never falsely answered.
	var echoErr error
	echoSocket := cfg.Echo
	if echoSocket == nil {
		echoSocket, n.echoSocket, echoErr = NewSystemEchoSocket()
	}
	if echoErr != nil {
		echoSocket, n.echoOff = nil, echoErr.Error()
	}
	if echoSocket != nil {
		n.echo = NewEchoRelay(echoSocket, cfg.EchoTimeout)
	}

	tcpForwarder := tcp.NewForwarder(s, 0, backlog, n.acceptTCP)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpForwarder.HandlePacket)
	udpForwarder := udp.NewForwarder(s, n.acceptUDP)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpForwarder.HandlePacket)
	return n, nil
}

// unmapPrefix takes a prefix of an IPv4-mapped address, whose bits count from
// the IPv6 start, as what its caller meant: an IPv4 prefix. net.ParseCIDR
// gives addresses in that form, and a prefix built from one with IPv4 bits
// covers the whole ::/N, and not this network.
func unmapPrefix(p netip.Prefix) netip.Prefix {
	addr := p.Addr().Unmap()
	bits := p.Bits()
	if p.Addr().Is4In6() && bits >= 96 {
		bits -= 96 // a prefix of the mapped range, counted properly
	}
	return netip.PrefixFrom(addr, bits).Masked()
}

// offloadingLink is the stack's link where the sender's checksum offload may
// have left a checksum unfinished: the stack is told it need not check them.
type offloadingLink struct{ *channel.Endpoint }

func (offloadingLink) Capabilities() stack.LinkEndpointCapabilities {
	return stack.CapabilityRXChecksumOffload
}

func subnetOf(p netip.Prefix) tcpip.Subnet {
	mask := net.CIDRMask(p.Bits(), 32)
	sn, err := tcpip.NewSubnet(tcpip.AddrFrom4(p.Addr().As4()), tcpip.MaskFromBytes(mask))
	if err != nil {
		panic(err) // a valid IPv4 prefix is a valid subnet
	}
	return sn
}

// Destinations is the policy, for the control plane to keep up to date.
func (n *Netstack) Destinations() *Destinations {
	return n.dest
}

// EchoOff says why pings are not relayed, or "" when they are.
func (n *Netstack) EchoOff() string {
	return n.echoOff
}

// EchoSocket names the system's ICMP socket pings go through, "raw" or the
// unprivileged "ping", or "" when the relay's socket is not the system's.
func (n *Netstack) EchoSocket() string {
	return n.echoSocket
}

// Stats counts packets and sessions since NewNetstack.
func (n *Netstack) Stats() StatsView {
	return n.stats.View()
}

// Close stops the listeners and tears the stack down, ending its sessions.
func (n *Netstack) Close() {
	n.closed.Do(func() {
		for _, ln := range n.listeners {
			_ = ln.Close()
		}
		n.listeners = nil
		n.stack.Destroy()
	})
}

// Run forwards until ctx is done. Packets the host sent come in on in; what
// goes to the host goes out on out. Whoever hands a packet over gives it up.
func (n *Netstack) Run(ctx context.Context, in <-chan []byte, out chan<- []byte) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		n.Close()
		cancel()
	}()
	n.ctx = ctx
	go n.drain(ctx, out)
	if n.echo != nil {
		go n.echo.Start(ctx)
	}
	for i, ln := range n.listeners {
		go n.serve(ctx, ln, n.cfg.LocalPorts[i])
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case pkt := <-in:
			n.stats.In.Add(1)
			n.handle(ctx, pkt, out)
		}
	}
}

func (n *Netstack) handle(ctx context.Context, pkt []byte, out chan<- []byte) {
	if len(pkt) < ipv4Header || pkt[0]>>4 != 4 || !header.IPv4(pkt).IsValid(len(pkt)) {
		n.stats.Dropped.Add(1) // IPv6, or malformed: not forwarded
		return
	}
	if pkt[6]&0x1f != 0 || pkt[7] != 0 || pkt[6]&0x20 != 0 {
		n.stats.Dropped.Add(1) // a fragment: the stack cannot reassemble
		return
	}
	hl := int(pkt[0]&0x0f) * 4
	if hl < ipv4Header || len(pkt) < hl+8 {
		n.stats.Dropped.Add(1)
		return
	}
	dst := netip.AddrFrom4([4]byte(pkt[16:20]))
	if dst != n.cfg.Local && !n.dest.Reachable(dst) {
		n.stats.Denied.Add(1)
		return
	}
	if pkt[9] == syscall.IPPROTO_ICMP && dst != n.cfg.Local {
		// The stack would answer a ping to any spoofed address itself: relay
		// it instead, so a reply means the destination answered.
		n.relayEcho(ctx, pkt, out)
		return
	}
	pktBuf := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(pkt)})
	n.endpoint.InjectInbound(ipv4.ProtocolNumber, pktBuf)
	pktBuf.DecRef()
}

func (n *Netstack) relayEcho(ctx context.Context, request []byte, out chan<- []byte) {
	if n.echo == nil {
		n.stats.Dropped.Add(1) // echo is off: unanswered, never falsely answered
		return
	}
	go func() {
		reply, ok := n.echo.Relay(ctx, append([]byte(nil), request...))
		if !ok {
			n.stats.Dropped.Add(1) // sent, but not answered: never falsely answered
			return
		}
		if out <- reply; ok {
			n.stats.EchoRelayed.Add(1)
		}
	}()
}

// drain sends what the stack writes to its link, which is the host, out.
func (n *Netstack) drain(ctx context.Context, out chan<- []byte) {
	for {
		pkt := n.endpoint.ReadContext(ctx)
		if pkt == nil {
			return
		}
		b := pkt.ToView().AsSlice()
		pkt.DecRef()
		select {
		case <-ctx.Done():
			return
		case out <- b:
			n.stats.Out.Add(1)
		}
	}
}

// acceptTCP is called by the forwarder for a SYN the stack took.
func (n *Netstack) acceptTCP(r *tcp.ForwarderRequest) {
	id := r.ID()
	dst := addrOf(id.LocalAddress)
	if !n.dest.Reachable(dst) {
		n.stats.Denied.Add(1)
		r.Complete(true) // reset: refused
		return
	}
	container, err := n.dialLocal("tcp4", dst, id.LocalPort)
	if err != nil {
		n.stats.DialErrors.Add(1)
		r.Complete(true)
		return
	}
	var wq waiter.Queue
	ep, tcpErr := r.CreateEndpoint(&wq)
	r.Complete(false)
	if tcpErr != nil {
		container.Close()
		return
	}
	// A session whose host went away is probed and closed, not kept for the
	// stack's default (two idle hours).
	ep.SocketOptions().SetKeepAlive(true)
	idle, interval := tcpip.KeepaliveIdleOption(n.cfg.TCPKeepAlive), tcpip.KeepaliveIntervalOption(tcpKeepaliveInterval)
	ep.SetSockOpt(&idle)
	ep.SetSockOpt(&interval)
	ep.SetSockOptInt(tcpip.KeepaliveCountOption, tcpKeepaliveCount)
	n.stats.TCPSessions.Add(1)
	go n.splice(gonet.NewTCPConn(&wq, ep), container)
}

// acceptUDP is called by the forwarder for the first datagram of a flow, and
// must have the flow's endpoint in place before it returns.
func (n *Netstack) acceptUDP(r *udp.ForwarderRequest) {
	id := r.ID()
	dst := addrOf(id.LocalAddress)
	if !n.dest.Reachable(dst) {
		n.stats.Denied.Add(1)
		return // no endpoint: nothing answers the host
	}
	var wq waiter.Queue
	ep, udpErr := r.CreateEndpoint(&wq)
	if udpErr != nil {
		return
	}
	ep.SocketOptions().SetReceiveBufferSize(udpReceiveBuffer, false) // the endpoint clamps it to what it may take
	container, err := n.dialLocal("udp4", dst, id.LocalPort)
	if err != nil {
		n.stats.DialErrors.Add(1)
		ep.Close()
		return
	}
	n.stats.UDPSessions.Add(1)
	go n.proxyUDP(gonet.NewUDPConn(&wq, ep), container)
}

// serve takes what the host sends to this end's own address on one of its
// local ports and connects it to the same port on 127.0.0.1.
func (n *Netstack) serve(ctx context.Context, ln net.Listener, port uint16) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // the listener was closed
		}
		local, err := n.dialLocal("tcp4", netip.MustParseAddr(loopback), port)
		if err != nil {
			n.stats.DialErrors.Add(1)
			conn.Close()
			continue
		}
		n.stats.TCPSessions.Add(1)
		go n.splice(conn, local)
	}
}

// dialLocal opens the local connection to where a destination is reached.
func (n *Netstack) dialLocal(network string, target netip.Addr, port uint16) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(n.ctx, n.cfg.DialTimeout)
	defer cancel()
	return n.dialer.DialContext(ctx, network, net.JoinHostPort(target.String(), strconv.Itoa(int(port))))
}

// proxyUDP copies datagrams both ways until either side closes or the flow is
// idle for UDPTimeout.
func (n *Netstack) proxyUDP(host, container net.Conn) {
	done := make(chan struct{}, 2)
	pump := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, udpBuffer)
		for {
			if src.SetReadDeadline(time.Now().Add(n.cfg.UDPTimeout)) != nil {
				return
			}
			n, err := src.Read(buf)
			if err != nil {
				return // closed, or idle: the other direction ends with it
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go pump(container, host)
	go pump(host, container)
	<-done
	host.Close()
	container.Close()
	<-done
	n.stats.UDPClosed.Add(1)
}

// splice copies a TCP session both ways, each direction until its side is
// done, then closes both.
func (n *Netstack) splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	relay := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()
		_, _ = io.Copy(dst, src)
		if half, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
	}
	go relay(a, b)
	go relay(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
	n.stats.TCPClosed.Add(1)
}

func addrOf(a tcpip.Address) netip.Addr {
	return netip.AddrFrom4(a.As4())
}
