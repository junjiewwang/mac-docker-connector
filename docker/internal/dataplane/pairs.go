package dataplane

import (
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
)

// SubnetPair is two networks whose containers reach each other through the
// bridge gateway. Either may be A or B: the pair is not directed.
type SubnetPair struct {
	A, B netip.Prefix
}

// NewSubnetPair parses the networks, both IPv4, in order of address. The same
// network twice, or two that overlap, is an error: an address would then be on
// both sides of the pair.
func NewSubnetPair(a, b string) (SubnetPair, error) {
	var pair SubnetPair
	var err error
	if pair.A, err = parseNetwork(a); err != nil {
		return SubnetPair{}, err
	}
	if pair.B, err = parseNetwork(b); err != nil {
		return SubnetPair{}, err
	}
	if pair.B.Addr().Compare(pair.A.Addr()) < 0 {
		pair.A, pair.B = pair.B, pair.A
	}
	if pair.A == pair.B {
		return SubnetPair{}, fmt.Errorf("network pair %q + %q: the same network", a, b)
	}
	if pair.A.Contains(pair.B.Addr()) || pair.B.Contains(pair.A.Addr()) {
		return SubnetPair{}, fmt.Errorf("network pair %q + %q: the networks overlap", a, b)
	}
	return pair, nil
}

func parseNetwork(cidr string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("network %q: %w", cidr, err)
	}
	if !p.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("network %q: only IPv4", cidr)
	}
	return p.Masked(), nil
}

// Pairs is the gateway's policy: the network pairs whose containers reach
// each other. Nothing crosses unless a pair says so (default deny).
type Pairs struct {
	pairs atomic.Value // []SubnetPair, canonical
}

// NewPairs allows the network pairs given, each as NewSubnetPair gives them.
// Networks of different pairs must be the same or disjoint: an address in
// both of two would have two networks it could be said to be in. A bad set is
// an error and allows nothing.
func NewPairs(pairs []SubnetPair) (*Pairs, error) {
	for i, pair := range pairs {
		for _, other := range pairs[i+1:] {
			for _, n := range []netip.Prefix{pair.A, pair.B} {
				for _, m := range []netip.Prefix{other.A, other.B} {
					if n != m && (n.Contains(m.Addr()) || m.Contains(n.Addr())) {
						return nil, fmt.Errorf("network %v overlaps %v of another pair", n, m)
					}
				}
			}
		}
	}
	p := &Pairs{}
	p.Set(pairs)
	return p, nil
}

// Set replaces the pairs. They are taken to be valid, as they come from
// NewSubnetPair; each is taken once, in order of its networks. nil allows
// nothing.
func (p *Pairs) Set(pairs []SubnetPair) {
	p.pairs.Store(canonicalPairs(pairs))
}

// canonical is the pair with its networks in order of address.
func canonical(pair SubnetPair) SubnetPair {
	if pair.B.Addr().Compare(pair.A.Addr()) < 0 {
		pair.A, pair.B = pair.B, pair.A
	}
	return pair
}

// All are the pairs now.
func (p *Pairs) All() []SubnetPair {
	return slices.Clone(p.pairs.Load().([]SubnetPair))
}

// Between gives the networks a packet from a to b crosses: the side a is in
// and the side b is in, when a pair has one in each of its networks.
func (p *Pairs) Between(a, b netip.Addr) (from, to netip.Prefix, ok bool) {
	a, b = a.Unmap(), b.Unmap()
	for _, pair := range p.pairs.Load().([]SubnetPair) {
		if pair.A.Contains(a) && pair.B.Contains(b) {
			return pair.A, pair.B, true
		}
		if pair.B.Contains(a) && pair.A.Contains(b) {
			return pair.B, pair.A, true
		}
	}
	return netip.Prefix{}, netip.Prefix{}, false
}

// Destinations are the networks paired with the one a is in, each once and
// in order of address.
func (p *Pairs) Destinations(a netip.Addr) []netip.Prefix {
	var out []netip.Prefix
	for _, pair := range p.pairs.Load().([]SubnetPair) {
		if pair.A.Contains(a) {
			out = appendUniquePrefix(out, pair.B)
		}
		if pair.B.Contains(a) {
			out = appendUniquePrefix(out, pair.A)
		}
	}
	return sortedPrefixes(out)
}

// Networks are all the sides of the pairs, each once and in order of address.
func (p *Pairs) Networks() []netip.Prefix {
	var out []netip.Prefix
	for _, pair := range p.pairs.Load().([]SubnetPair) {
		out = appendUniquePrefix(out, pair.A, pair.B)
	}
	return sortedPrefixes(out)
}

func sortedPrefixes(prefixes []netip.Prefix) []netip.Prefix {
	slices.SortFunc(prefixes, func(x, y netip.Prefix) int { return x.Addr().Compare(y.Addr()) })
	return prefixes
}

func appendUniquePrefix(out []netip.Prefix, prefixes ...netip.Prefix) []netip.Prefix {
	for _, prefix := range prefixes {
		if !slices.Contains(out, prefix) {
			out = append(out, prefix)
		}
	}
	return out
}

func canonicalPairs(pairs []SubnetPair) []SubnetPair {
	out := make([]SubnetPair, 0, len(pairs))
	for _, pair := range pairs {
		if pair = canonical(pair); pair.A.IsValid() && pair.B.IsValid() && !slices.Contains(out, pair) {
			out = append(out, pair)
		}
	}
	slices.SortFunc(out, func(x, y SubnetPair) int {
		if c := x.A.Addr().Compare(y.A.Addr()); c != 0 {
			return c
		}
		if c := x.B.Addr().Compare(y.B.Addr()); c != 0 {
			return c
		}
		return x.A.Bits() - y.A.Bits()
	})
	return out
}

// PairSink receives the network pairs the host wants connected, as the data
// plane that forwards in user space needs them: nothing is then written to
// iptables. The kernel data plane has none: it comes as nil.
type PairSink interface {
	SetPairs(pairs []SubnetPair) error
}
