package dataplane

import (
	"net/netip"
	"testing"
)

var own = netip.MustParseAddr("192.168.252.1")

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestReachableCoversTheListedPrefixes(t *testing.T) {
	d, err := NewDestinations([]string{"172.19.1.2/16", "10.244.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	for dst, want := range map[string]bool{
		"172.19.0.5":        true,
		"10.244.3.2":        true,
		"172.18.9.9":        false,
		"10.96.0.1":         false,
		"192.168.1.1":       false,
		"127.0.0.1":         false,
		"fd00::1":           false,
		"::ffff:10.244.3.3": true, // an IPv4-mapped address is its IPv4 address
	} {
		if got := d.Reachable(mustAddr(t, dst)); got != want {
			t.Errorf("Reachable(%s) = %v, want %v", dst, got, want)
		}
	}
}

func TestNothingIsReachableUnlessListed(t *testing.T) {
	d, err := NewDestinations(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{"172.19.0.5", "127.0.0.1", "10.96.0.1", own.String()} {
		if d.Reachable(mustAddr(t, dst)) {
			t.Errorf("Reachable(%s) = true; want false", dst)
		}
	}
	if got := d.Prefixes(); len(got) != 0 {
		t.Errorf("Prefixes = %v, want none", got)
	}
}

func TestSetDestinationsReplacesThePrefixesOrNothing(t *testing.T) {
	d, err := NewDestinations([]string{"172.19.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}

	if err := d.SetDestinations([]string{"172.18.1.2/16", "10.244.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if d.Reachable(mustAddr(t, "172.19.0.5")) || !d.Reachable(mustAddr(t, "172.18.9.9")) {
		t.Errorf("after SetDestinations: 172.19.0.5 reachable, 172.18.9.9 not; want the other way round")
	}
	if got := d.Prefixes(); len(got) != 2 || got[0] != netip.MustParsePrefix("172.18.0.0/16") || got[1] != netip.MustParsePrefix("10.244.0.0/16") {
		t.Errorf("Prefixes = %v; want the masked 172.18.0.0/16 and 10.244.0.0/16", got)
	}

	for _, bad := range [][]string{{"172.19.0.0/16", "nope"}, {"172.19.0.0/16", "fd00::/8"}} {
		if err := d.SetDestinations(bad); err == nil {
			t.Errorf("SetDestinations(%q) = nil error; want one", bad)
		}
	}
	if !d.Reachable(mustAddr(t, "172.18.9.9")) || d.Reachable(mustAddr(t, "172.19.0.5")) {
		t.Error("a rejected SetDestinations changed the prefixes")
	}
	if err := d.SetDestinations(nil); err != nil || d.Reachable(mustAddr(t, "172.18.9.9")) {
		t.Errorf("SetDestinations(nil) = %v; want everything dropped", err)
	}
}

func TestNewDestinationsRejectsABadPrefix(t *testing.T) {
	if _, err := NewDestinations([]string{"172.19.0.0/16", "192.168.1"}); err == nil {
		t.Error("NewDestinations with a bad prefix = nil error")
	}
}
