//go:build linux

package dataplane

import (
	"net/netip"
	"syscall"
)

// NewSystemEchoSocket opens the ICMP socket of this network namespace: a raw
// one where the process may (NET_RAW), else an unprivileged ping one.
// name says which.
func NewSystemEchoSocket() (sock EchoSocket, name string, err error) {
	fd, errRaw := syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.IPPROTO_ICMP)
	if errRaw == nil {
		return &systemEchoSocket{fd: fd, raw: true}, "raw", nil
	}
	fd, errDgram := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, syscall.IPPROTO_ICMP)
	if errDgram == nil {
		return &systemEchoSocket{fd: fd}, "ping", nil
	}
	return nil, "", ErrNoEchoSocket
}

// systemEchoSocket is an ICMP socket. A raw one delivers whole IP packets, so
// the IP header is taken off; a ping socket delivers the message alone.
type systemEchoSocket struct {
	fd  int
	raw bool
}

func (s *systemEchoSocket) SendTo(b []byte, dst netip.Addr) error {
	addr := syscall.SockaddrInet4{}
	copy(addr.Addr[:], dst.AsSlice())
	return syscall.Sendto(s.fd, b, 0, &addr)
}

func (s *systemEchoSocket) RecvFrom(p []byte) (int, netip.Addr, error) {
	n, from, err := syscall.Recvfrom(s.fd, p, 0)
	if err != nil {
		return 0, netip.Addr{}, err
	}
	src, ok := from.(*syscall.SockaddrInet4)
	if !ok {
		return 0, netip.Addr{}, nil // not IPv4, or no sender
	}
	srcAddr := netip.AddrFrom4(src.Addr)
	if !s.raw || n < ipv4Header {
		return n, srcAddr, nil
	}
	hl := int(p[0]&0x0f) * 4
	if hl > n || p[9] != syscall.IPPROTO_ICMP {
		return 0, srcAddr, nil // not ICMP: some other message the raw socket sees
	}
	return copy(p, p[hl:n]), srcAddr, nil
}

func (s *systemEchoSocket) Close() error {
	return syscall.Close(s.fd)
}
