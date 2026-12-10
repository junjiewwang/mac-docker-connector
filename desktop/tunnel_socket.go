package main

import (
	"fmt"
	"net"
	"strconv"
	"sync"
)

// tunnelPacket is one datagram from the VM side. Replies go out through the
// socket of the same address family (see tunnelSocket.write).
type tunnelPacket struct {
	from *net.UDPAddr
	data []byte
	n    int
}

// tunnelSocket listens on the IPv4 and IPv6 loopback at the same port. The
// engine's UDP relay may dial 127.0.0.1 or fall back to ::1; either path must
// reach the same packet processing loop.
type tunnelSocket struct {
	v4, v6 *net.UDPConn
}

func listenTunnel(host string, port int) (*tunnelSocket, error) {
	s := &tunnelSocket{}
	if !isLoopbackHost(host) {
		addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		network := "udp6"
		if addr.IP.To4() != nil {
			network = "udp4"
		}
		c, err := net.ListenUDP(network, addr)
		if err != nil {
			return nil, err
		}
		if network == "udp6" {
			s.v6 = c
		} else {
			s.v4 = c
		}
		return s, nil
	}

	v4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		return nil, fmt.Errorf("ipv4 loopback: %w", err)
	}
	s.v4 = v4
	v6, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: port})
	if err != nil {
		logger.Warningf("[UDP LISTENER] IPv6 回环监听失败，降级为 IPv4: %v", err)
	} else {
		s.v6 = v6
	}
	return s, nil
}

func isLoopbackHost(host string) bool {
	switch host {
	case "", "127.0.0.1", "localhost", "::1", "[::1]":
		return true
	default:
		return false
	}
}

// packets feeds one channel so the caller keeps the existing single-threaded
// processing of cli, sessions and config. Readers exit when the sockets close,
// and the channel closes with them.
func (s *tunnelSocket) packets() <-chan tunnelPacket {
	out := make(chan tunnelPacket, 64)
	var wg sync.WaitGroup
	for _, c := range []*net.UDPConn{s.v4, s.v6} {
		if c == nil {
			continue
		}
		wg.Add(1)
		go func(c *net.UDPConn) {
			defer wg.Done()
			buf := make([]byte, 65535)
			for {
				n, from, err := c.ReadFromUDP(buf)
				if err != nil {
					return
				}
				data := make([]byte, n)
				copy(data, buf[:n])
				out <- tunnelPacket{from: from, data: data, n: n}
			}
		}(c)
	}
	go func() { wg.Wait(); close(out) }()
	return out
}

// write picks the socket whose address family matches the client, so a reply
// to [::1]:port comes from [::1]:ourPort and not from the IPv4 socket.
func (s *tunnelSocket) write(data []byte, to *net.UDPAddr) error {
	first, second := s.v4, s.v6
	if to != nil && to.IP.To4() == nil {
		first, second = s.v6, s.v4
	}
	c := first
	if c == nil {
		c = second // a single-socket deployment has no family to choose from
	}
	if c == nil {
		return fmt.Errorf("no UDP socket for client %v", to)
	}
	_, err := c.WriteToUDP(data, to)
	return err
}

func (s *tunnelSocket) addrs() []string {
	var out []string
	if s.v4 != nil {
		out = append(out, s.v4.LocalAddr().String())
	}
	if s.v6 != nil {
		out = append(out, s.v6.LocalAddr().String())
	}
	return out
}

func (s *tunnelSocket) close() {
	if s.v4 != nil {
		s.v4.Close()
	}
	if s.v6 != nil {
		s.v6.Close()
	}
}
