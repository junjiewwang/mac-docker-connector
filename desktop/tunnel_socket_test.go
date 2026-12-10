package main

import (
	"net"
	"testing"
	"time"
)

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	c.Close()
	return port
}

func TestListenTunnelBindsBothLoopbackFamilies(t *testing.T) {
	s, err := listenTunnel("127.0.0.1", freeLoopbackPort(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if s.v4 == nil || s.v6 == nil {
		t.Fatalf("v4=%v v6=%v; want both loopback sockets", s.v4, s.v6)
	}
	if got := s.addrs(); len(got) != 2 {
		t.Errorf("addrs = %v", got)
	}
	if s.v4.LocalAddr().(*net.UDPAddr).Port != s.v6.LocalAddr().(*net.UDPAddr).Port {
		t.Error("the two sockets must share one port")
	}
}

func TestListenTunnelNonLoopbackUsesOneSocket(t *testing.T) {
	s, err := listenTunnel("0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if s.v4 == nil || s.v6 != nil {
		t.Errorf("v4=%v v6=%v; want only one IPv4 socket", s.v4, s.v6)
	}
}

func TestTunnelWriteUsesTheClientsAddressFamily(t *testing.T) {
	makeConn := func(network string, ip net.IP) *net.UDPConn {
		c, err := net.ListenUDP(network, &net.UDPAddr{IP: ip})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	s := &tunnelSocket{
		v4: makeConn("udp4", net.IPv4(127, 0, 0, 1)),
		v6: makeConn("udp6", net.IPv6loopback),
	}
	defer s.close()
	peer4 := makeConn("udp4", net.IPv4(127, 0, 0, 1))
	defer peer4.Close()
	peer6 := makeConn("udp6", net.IPv6loopback)
	defer peer6.Close()

	for _, tc := range []struct {
		name string
		to   *net.UDPAddr
		peer *net.UDPConn
	}{
		{"ipv4", peer4.LocalAddr().(*net.UDPAddr), peer4},
		{"ipv6", peer6.LocalAddr().(*net.UDPAddr), peer6},
	} {
		if err := s.write([]byte(tc.name), tc.to); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		tc.peer.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 16)
		n, _, err := tc.peer.ReadFromUDP(buf)
		if err != nil || string(buf[:n]) != tc.name {
			t.Errorf("%s: got %q, %v; want %q", tc.name, buf[:n], err, tc.name)
		}
	}
}

func TestClientSessionDistinguishesFreshFromStale(t *testing.T) {
	oldCli, oldActivity := cli, lastActivity.Load()
	defer func() { cli = oldCli; lastActivity.Store(oldActivity) }()

	clearClient()
	if connected, addr, seen := clientSession(); connected || addr != "" || seen != "" {
		t.Errorf("no client: %t %q %q", connected, addr, seen)
	}

	cli = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 61669}
	noteClientActivity()
	if connected, addr, seen := clientSession(); !connected || addr != "127.0.0.1:61669" || seen == "" {
		t.Errorf("fresh: %t %q %q", connected, addr, seen)
	}
	lastActivity.Store(time.Now().Add(-clientIdle - time.Second).UnixNano())
	if connected, addr, seen := clientSession(); connected || addr != "127.0.0.1:61669" || seen == "" {
		t.Errorf("stale: %t %q %q; want disconnected with the last address kept", connected, addr, seen)
	}
}
