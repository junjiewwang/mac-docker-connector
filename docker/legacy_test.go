package main

import (
	"net"
	"strings"
	"testing"

	"desktop-connector/internal/infra"
)

type fakeDNS struct {
	records []string
	clears  []string // StartClear and EndClear, in order
	starts  []net.IP
}

func (d *fakeDNS) Add(record string) { d.records = append(d.records, record) }
func (d *fakeDNS) StartClear()       { d.clears = append(d.clears, "start") }
func (d *fakeDNS) EndClear()         { d.clears = append(d.clears, "end") }
func (d *fakeDNS) Start(ip net.IP) error {
	d.starts = append(d.starts, ip)
	return nil
}

func captureCommands(t *testing.T) *[]string {
	t.Helper()
	var commands []string
	previous := infra.SwapRunner(fakeCommandRunner{func(name string, args ...string) ([]byte, []byte, error) {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		return nil, nil, nil
	}})
	t.Cleanup(func() { infra.SwapRunner(previous) })
	return &commands
}

type fakeCommandRunner struct {
	run func(name string, args ...string) ([]byte, []byte, error)
}

func (r fakeCommandRunner) Run(name string, args ...string) ([]byte, []byte, error) {
	return r.run(name, args...)
}

func TestHexDomainLabelsEachPartWithItsLength(t *testing.T) {
	for in, want := range map[string]string{
		"www.example.com": "www|07|example|03|com|",
		"example.com":     "example|03|com|",
		"a.b.c":           "a|01|b|01|c|",
		"localhost":       "localhost",
	} {
		if got := hexDomain(in); got != want {
			t.Errorf("hexDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLegacyControlsSendDNSRedirectsAndHostEntries(t *testing.T) {
	commands := captureCommands(t)
	dns := &fakeDNS{}
	local := net.IPv4(192, 168, 252, 1)
	c := newLegacyControls(local)
	c.newDNS = func() dnsHosts { return dns }

	c.apply([]string{"dns example.com 10.0.0.1", "dns -old.example 10.0.0.9", "host db.local 172.17.0.2", "connect something"})

	// One rule per domain: the address in the command is no domain to match.
	want := []string{
		`iptables -t nat -D PREROUTING -p udp --dport 53 -m string --algo bm --hex-string example|03|com| -j DNAT --to-destination 192.168.252.1`,
		`iptables -t nat -I PREROUTING -p udp --dport 53 -m string --algo bm --hex-string example|03|com| -j DNAT --to-destination 192.168.252.1`,
		`iptables -t nat -D PREROUTING -p udp --dport 53 -m string --algo bm --hex-string old|07|example| -j DNAT --to-destination 192.168.252.1`,
	}
	if strings.Join(*commands, "\n") != strings.Join(want, "\n") {
		t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(*commands, "\n"), strings.Join(want, "\n"))
	}
	if len(dns.records) != 1 || dns.records[0] != "db.local 172.17.0.2" {
		t.Errorf("host entries = %q", dns.records)
	}
	// No DNS server yet when the message began: nothing to clear; restarted around the entries once it exists.
	if len(dns.clears) != 1 || dns.clears[0] != "end" || len(dns.starts) != 1 || !dns.starts[0].Equal(local) {
		t.Errorf("clears = %v, starts = %v", dns.clears, dns.starts)
	}

	c.apply([]string{"host other.local 172.17.0.3"})
	if strings.Join(dns.clears, ",") != "end,start,end" || len(dns.records) != 2 {
		t.Errorf("with a DNS server up: clears = %v, records = %q", dns.clears, dns.records)
	}
}

func TestLegacyControlsIgnoreAMalformedDNSCommand(t *testing.T) {
	commands := captureCommands(t)

	newLegacyControls(net.IPv4(10, 0, 0, 1)).apply([]string{"dns", "dns  ", "host onlyaname"})

	if len(*commands) != 0 {
		t.Errorf("ran %q; nothing should be", *commands)
	}
}
