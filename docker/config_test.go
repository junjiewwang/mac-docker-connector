package main

import (
	"desktop-connector/internal/dataplane"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestParseConfigDefaultsKeepTheConnectorAsItWas(t *testing.T) {
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.host != "host.docker.internal" || cfg.port != 2511 || cfg.addr != "192.168.251.1/24" || cfg.mtu != 1400 ||
		cfg.heartbeatMs != 5000 || cfg.mode != "container" || cfg.httpPort != 2522 ||
		cfg.dataplaneName != dataplane.NameTun || cfg.allow != nil || cfg.debug ||
		cfg.dockerSocket != "" || cfg.gatewayReprobe != dataplane.DefaultGatewayReprobe || dataplane.DefaultGatewayReprobe != time.Minute {
		t.Errorf("default config = %+v", cfg)
	}
}

func TestParseConfigReadsEveryFlag(t *testing.T) {
	cfg, err := parseConfig([]string{
		"-debug", "-mtu", "1300", "-host", "10.0.0.1", "-port", "2521", "-addr", "192.168.252.1/24",
		"-heartbeat", "3000", "-mode", "service", "-http-port", "8080",
		"-dataplane", "netstack", "-allow", "172.19.0.0/16, 10.244.0.0/16",
		"-docker-socket", "/var/run/docker.sock", "-gateway-reprobe", "15s",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.debug || cfg.mtu != 1300 || cfg.host != "10.0.0.1" || cfg.port != 2521 || cfg.addr != "192.168.252.1/24" ||
		cfg.heartbeatMs != 3000 || cfg.mode != tunnelMode || cfg.httpPort != 8080 || cfg.dataplaneName != dataplane.NameNetstack {
		t.Errorf("config = %+v", cfg)
	}
	if len(cfg.allow) != 2 || cfg.allow[0] != "172.19.0.0/16" || cfg.allow[1] != "10.244.0.0/16" {
		t.Errorf("allow = %q", cfg.allow)
	}
	if cfg.dockerSocket != "/var/run/docker.sock" || cfg.gatewayReprobe != 15*time.Second {
		t.Errorf("config = %+v", cfg)
	}
}

func TestParseConfigRefusesWhatItCannotRunWith(t *testing.T) {
	for name, args := range map[string][]string{
		"an unknown data plane":            {"-dataplane", "magic"},
		"an unknown mode":                  {"-mode", "server"},
		"no MTU":                           {"-mtu", "0"},
		"no heartbeat":                     {"-heartbeat", "0"},
		"no reprobe":                       {"-gateway-reprobe", "0"},
		"a reprobe that is not a duration": {"-gateway-reprobe", "often"},
		"a port out of range":              {"-port", "70000"},
		"an API port out of range":         {"-http-port", "0"},
		"an argument":                      {"extra"},
		"an unknown flag":                  {"-nope"},
	} {
		if cfg, err := parseConfig(args); err == nil {
			t.Errorf("%s: parseConfig = %+v, nil error", name, cfg)
		}
	}
}

func TestTunnelAddressesReadsTheAddressAndItsNetwork(t *testing.T) {
	for cidr, want := range map[string]struct{ prefix, peer string }{
		"192.168.252.1/24":   {"192.168.252.0/24", "192.168.252.2"},
		"10.244.3.9/16":      {"10.244.0.0/16", "10.244.3.10"},
		"192.168.252.1/30":   {"192.168.252.0/30", "192.168.252.2"},
		"172.19.5.200/24":    {"172.19.5.0/24", "172.19.5.201"},
		"192.168.252.254/24": {"192.168.252.0/24", "192.168.252.255"},
	} {
		host := strings.Split(cidr, "/")[0]
		a, err := tunnelAddresses(cidr)
		if err != nil {
			t.Errorf("tunnelAddresses(%q) = %v", cidr, err)
			continue
		}
		// net.ParseCIDR gives an IPv4-mapped address: a prefix built from it
		// with IPv4 bits is ::/N, and leaves the host's address out.
		if !a.local.Is4() || a.local.String() != host || a.prefix.String() != want.prefix || !a.prefix.Contains(netip.MustParseAddr(want.peer)) {
			t.Errorf("tunnelAddresses(%q): %v in %v; want %s, an IPv4 address in %s, covering the peer", cidr, a.local, a.prefix, host, want.prefix)
		}
		if len(a.localIP) != 4 || a.localIP.String() != host || a.subnet.String() != want.prefix || a.peer.String() != want.peer {
			t.Errorf("tunnelAddresses(%q): device %v %v, peer %v; want %s %s %s", cidr, a.localIP, a.subnet, a.peer, host, want.prefix, want.peer)
		}
	}
}

func TestTunnelAddressesRefusesWhatIsNotAnIPv4CIDR(t *testing.T) {
	for _, cidr := range []string{"", "192.168.252.1", "fd00::1/64", "192.168.252.1/33", "nope"} {
		if a, err := tunnelAddresses(cidr); err == nil {
			t.Errorf("tunnelAddresses(%q) = %+v, nil error", cidr, a)
		}
	}
}
