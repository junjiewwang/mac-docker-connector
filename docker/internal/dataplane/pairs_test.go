package dataplane

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

var (
	n172_17 = netip.MustParsePrefix("172.17.0.0/16")
	n172_19 = netip.MustParsePrefix("172.19.0.0/16")
	n10     = netip.MustParsePrefix("10.0.0.0/8")
)

func mustPair(t *testing.T, a, b string) SubnetPair {
	t.Helper()
	pair, err := NewSubnetPair(a, b)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func TestASubnetPairIsTwoIPv4NetworksInOrderOfAddress(t *testing.T) {
	pair, err := NewSubnetPair("172.19.5.9/16", "172.17.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	if pair.A != n172_17 || pair.B != n172_19 {
		t.Errorf("pair = %v + %v, want the networks in order, masked", pair.A, pair.B)
	}
	for _, c := range [][2]string{
		{"172.17.0.0/16", "172.17.0.0/16"},
		{"172.16.0.0/12", "172.17.0.0/16"},
		{"172.17.0.0/16", "2001:db8::/32"},
		{"172.17.0.0/33", "172.19.0.0/16"},
		{"", "172.19.0.0/16"},
	} {
		if _, err := NewSubnetPair(c[0], c[1]); err == nil {
			t.Errorf("pair %q + %q was taken", c[0], c[1])
		}
	}
}

func TestPairsSayWhichNetworksReachWhich(t *testing.T) {
	pairs, err := NewPairs([]SubnetPair{mustPair(t, "10.0.0.0/8", "172.19.0.0/16"), {n172_17, n172_19}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ from, to, wantFrom, wantTo string }{
		{"172.17.0.1", "172.19.0.5", "172.17.0.0/16", "172.19.0.0/16"},
		{"172.19.0.1", "172.17.0.3", "172.19.0.0/16", "172.17.0.0/16"},
		{"172.19.0.1", "10.96.0.10", "172.19.0.0/16", "10.0.0.0/8"},
		{"10.0.0.1", "172.19.0.5", "10.0.0.0/8", "172.19.0.0/16"},
		{"::ffff:172.19.0.5", "10.96.0.10", "172.19.0.0/16", "10.0.0.0/8"}, // an address in its mapped form is the address
		{"172.17.0.1", "10.0.0.1", "", ""},                                 // paired, but not with each other
		{"172.17.0.1", "172.17.0.3", "", ""},                               // one network
		{"192.168.252.2", "172.19.0.5", "", ""},
	} {
		from, to, ok := pairs.Between(netip.MustParseAddr(c.from), netip.MustParseAddr(c.to))
		if ok != (c.wantFrom != "") || ok && (from.String() != c.wantFrom || to.String() != c.wantTo) || !ok && (from.IsValid() || to.IsValid()) {
			t.Errorf("Between(%s, %s) = %v -> %v, %v; want %v -> %v", c.from, c.to, from, to, ok, c.wantFrom, c.wantTo)
		}
	}
	if got := pairs.Destinations(netip.MustParseAddr("172.19.0.1")); !reflect.DeepEqual(got, []netip.Prefix{n10, n172_17}) {
		t.Errorf("destinations of 172.19.0.1 = %v", got)
	}
	if got := pairs.Destinations(netip.MustParseAddr("192.168.252.1")); got != nil {
		t.Errorf("destinations of an address in no network = %v", got)
	}
	if got := pairs.Networks(); !reflect.DeepEqual(got, []netip.Prefix{n10, n172_17, n172_19}) {
		t.Errorf("networks = %v", got)
	}
	// Nothing is allowed until it is paired.
	pairs.Set(nil)
	if _, _, ok := pairs.Between(netip.MustParseAddr("172.17.0.1"), netip.MustParseAddr("172.19.0.5")); ok || len(pairs.Networks()) != 0 {
		t.Error("something is still paired")
	}
}

func TestAPairsPolicyRefusesNetworksThatOverlap(t *testing.T) {
	if _, err := NewPairs([]SubnetPair{{n172_17, n172_19}, {n172_17, n10}}); err != nil {
		t.Errorf("a network in two pairs on the same side: %v", err)
	}
	for _, bad := range [][]SubnetPair{
		{{n172_17, n172_19}, {netip.MustParsePrefix("172.16.0.0/12"), n10}},
		{{n172_17, n172_19}, {n10, netip.MustParsePrefix("172.19.5.0/24")}},
	} {
		if _, err := NewPairs(bad); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Errorf("pairs %v: err = %v, want an overlap refused", bad, err)
		}
	}
	// A pair of the same two networks, either way round, is one.
	pairs, err := NewPairs([]SubnetPair{{n172_17, n172_19}, {n172_19, n172_17}, {n10, n172_17}})
	if err != nil {
		t.Fatal(err)
	}
	if got := pairs.All(); len(got) != 2 || got[0] != (SubnetPair{n10, n172_17}) || got[1] != (SubnetPair{n172_17, n172_19}) {
		t.Errorf("pairs = %v, want each once in order of network", got)
	}
}
