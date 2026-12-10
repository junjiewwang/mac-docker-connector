package main

import (
	"bytes"
	"fmt"
	"net"
	"strings"

	"desktop-connector/internal/infra"
)

// dnsHosts is the DNSServer's part the legacy controls use.
type dnsHosts interface {
	Add(record string)
	StartClear()
	EndClear()
	Start(ip net.IP) error
}

// legacyControls applies the control messages the server sends a client:
// its DNS entries ("dns example.com 10.0.0.1", or "-dns example.com" to
// remove one) and host entries ("host db.local 172.17.0.2") for its DNS server.
type legacyControls struct {
	localIP net.IP
	// dns answers the host entries; nil until the first one arrives.
	dns    dnsHosts
	newDNS func() dnsHosts
}

func newLegacyControls(localIP net.IP) *legacyControls {
	return &legacyControls{localIP: localIP, newDNS: func() dnsHosts { return NewDnsServer() }}
}

// apply sends the controls, as one message; the DNS server is cleared and
// restarted around them.
func (c *legacyControls) apply(cmds []string) {
	if c.dns != nil {
		c.dns.StartClear()
	}
	for _, val := range cmds {
		vals := strings.Split(val, " ")
		fmt.Printf("legacy control => %s\n", val)
		switch vals[0] {
		case "connect", "disconnect":
			fmt.Printf("[LEGACY] ignore network rule control '%s' in single-control-plane mode\n", vals[0])
		case "dns":
			// "dns example.com": one domain, without the address it had on
			// the Mac, which is this end's own; it is no domain to match.
			if len(vals) > 1 {
				redirectDNS([]string{vals[1]}, c.localIP)
			}
		case "host":
			if c.dns == nil {
				c.dns = c.newDNS()
			}
			c.dns.Add(strings.Join(vals[1:], " "))
		}
	}
	if c.dns != nil {
		c.dns.EndClear()
		if err := c.dns.Start(c.localIP); err != nil {
			fmt.Printf("dns server: %v\n", err)
		}
	}
}

// hexDomain is a domain as iptables' string match spells it: each label
// follows its length in hex, "www.example.com" being "www|07|example|03|com|".
func hexDomain(s string) string {
	vals := strings.Split(s, ".")
	if len(vals) == 1 {
		return s
	}
	var buf bytes.Buffer
	if len(vals[0]) > 0 {
		buf.WriteString(vals[0])
	}
	buf.WriteString("|")
	for i := 1; i < len(vals); i++ {
		buf.WriteString(fmt.Sprintf("%02x", len(vals[i])))
		buf.WriteString("|")
		buf.WriteString(vals[i])
		buf.WriteString("|")
	}
	return buf.String()
}

// redirectDNS answers the DNS queries for each domain from the given address,
// with a DNAT rule; a domain starting with '-' loses its rule.
func redirectDNS(domains []string, ip net.IP) {
	for _, domain := range domains {
		if domain == "" {
			continue
		}
		act := "-I"
		if domain[0] == '-' {
			domain, act = domain[1:], "-D"
		}
		rule := []string{"-t", "nat", act, "PREROUTING", "-p", "udp", "--dport", "53",
			"-m", "string", "--algo", "bm", "--hex-string", hexDomain(domain), "-j", "DNAT", "--to-destination", ip.String()}
		if act == "-I" {
			// One rule per domain: clear the one that was there first.
			cleared := append([]string(nil), rule...)
			cleared[2] = "-D"
			fmt.Printf("clear dns => %v %v\n", strings.Join(append([]string{"iptables"}, cleared...), " "), runIptables(cleared))
		}
		fmt.Printf("dns command => %s %v\n", strings.Join(append([]string{"iptables"}, rule...), " "), runIptables(rule))
	}
}

func runIptables(args []string) error {
	return infra.Silent(append([]string{"iptables"}, args...)...)
}
