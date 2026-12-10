// Package dataplane moves IP packets between the tunnel and the containers.
//
// Two data planes do it. With Tun, the packets are written to a kernel TUN
// device and the kernel forwards them, as iptables and the routing table
// allow: the engine's firewall decides. With Netstack, a user-space stack ends
// each session and the process itself connects to the destination, a local
// connection that no forwarding firewall sees.
package dataplane

import (
	"context"
	"sync/atomic"
)

// Names of the data planes, as the -dataplane flag takes them.
const (
	NameTun      = "tun"
	NameNetstack = "netstack"
)

// MTU is the tunnel's, desktop-connector's default.
const MTU = 1400

// Dataplane forwards until ctx is done. Packets the host sent arrive on in;
// packets for the host go to out. Whoever hands a packet over gives it up.
type Dataplane interface {
	Run(ctx context.Context, in <-chan []byte, out chan<- []byte) error
	Close()
}

// Reporter is a Dataplane that counts what it does.
type Reporter interface {
	Stats() StatsView
}

// Stats counts packets and sessions. The zero value is ready.
type Stats struct {
	In, Out     atomic.Uint64
	TCPSessions atomic.Uint64
	TCPClosed   atomic.Uint64
	UDPSessions atomic.Uint64
	UDPClosed   atomic.Uint64
	EchoRelayed atomic.Uint64
	Denied      atomic.Uint64
	Dropped     atomic.Uint64
	DialErrors  atomic.Uint64
}

// StatsView is a snapshot of Stats.
type StatsView struct {
	In          uint64 `json:"in"`
	Out         uint64 `json:"out"`
	TCPSessions uint64 `json:"tcp_sessions"`
	TCPClosed   uint64 `json:"tcp_closed"`
	UDPSessions uint64 `json:"udp_sessions"`
	UDPClosed   uint64 `json:"udp_closed"`
	EchoRelayed uint64 `json:"echo_relayed"`
	Denied      uint64 `json:"denied"`
	Dropped     uint64 `json:"dropped"`
	DialErrors  uint64 `json:"dial_errors"`
}

// View takes a snapshot.
func (s *Stats) View() StatsView {
	return StatsView{
		In: s.In.Load(), Out: s.Out.Load(),
		TCPSessions: s.TCPSessions.Load(), TCPClosed: s.TCPClosed.Load(),
		UDPSessions: s.UDPSessions.Load(), UDPClosed: s.UDPClosed.Load(),
		EchoRelayed: s.EchoRelayed.Load(), Denied: s.Denied.Load(),
		Dropped: s.Dropped.Load(), DialErrors: s.DialErrors.Load(),
	}
}
