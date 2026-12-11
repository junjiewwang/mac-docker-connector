//go:build linux

package dataplane

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// rawWire is a bridge's link through a raw socket bound to the bridge: what
// the bridge carries, it reads; what it writes goes on the bridge. It needs
// NET_RAW.
type rawWire struct {
	fd, index int
}

const (
	// packetOutgoing is sockaddr_ll's packet type of a frame the host sent
	// on the interface; PACKET_HOST (0) is one that came in.
	packetOutgoing = 4

	// sockaddrLllen is sockaddr_ll's length: family, protocol, interface
	// index, hardware type, packet type, address length and the address.
	sockaddrLllen = 20
	pktTypeAt     = 10 // where in sockaddr_ll the packet type is

)

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// newRawWire opens the raw socket of the interface. The socket receives again
// at least every wireIdle, whether or not anything came: its reader wakes to
// see whether it is done.
func newRawWire(iface Interface) (wire, error) {
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, int(htons(ethIPv4)))
	if err != nil {
		return nil, fmt.Errorf("raw socket on %s: %w (it needs NET_RAW)", iface.Name, err)
	}
	for _, step := range []struct {
		what string
		do   func() error
	}{
		{"bind", func() error {
			return syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: htons(ethIPv4), Ifindex: iface.Index})
		}},
		{"receive buffer", func() error { return syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, rawRecvBuffer) }},
		{"receive timeout", func() error {
			return syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: int64(wireIdle / time.Second)})
		}},
	} {
		if err := step.do(); err != nil {
			_ = syscall.Close(fd)
			return nil, fmt.Errorf("raw socket on %s: %s: %w", iface.Name, step.what, err)
		}
	}
	return &rawWire{fd: fd, index: iface.Index}, nil
}

// receive reads a frame and says which way it went: recvmsg's sockaddr_ll
// tells, and recvfrom's sockaddr, which the system call unwraps, does not.
func (w *rawWire) receive(p []byte) (int, bool, error) {
	var iov syscall.Iovec
	iov.Base = &p[0]
	iov.SetLen(len(p))
	var addr [sockaddrLllen]byte
	msg := syscall.Msghdr{Iov: &iov, Iovlen: 1, Name: &addr[0], Namelen: sockaddrLllen}
	for {
		n, _, errno := syscall.Syscall6(syscall.SYS_RECVMSG, uintptr(w.fd), uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 0)
		switch errno {
		case 0:
			return int(n), addr[pktTypeAt] == packetOutgoing, nil
		case syscall.EINTR:
			continue
		case syscall.EAGAIN:
			return 0, false, errWireIdle
		}
		return 0, false, errno
	}
}

func (w *rawWire) send(frame []byte) error {
	to := &syscall.SockaddrLinklayer{Protocol: htons(ethIPv4), Ifindex: w.index, Halen: 6}
	copy(to.Addr[:], frame[0:6])
	return syscall.Sendto(w.fd, frame, 0, to)
}

func (w *rawWire) close() error { return syscall.Close(w.fd) }
