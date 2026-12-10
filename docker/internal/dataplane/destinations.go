package dataplane

import (
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
)

// Destinations says which addresses the host may reach through the user-space
// data plane. Nothing is allowed unless a listed prefix covers it (default deny).
type Destinations struct {
	prefixes atomic.Value // []netip.Prefix
}

// NewDestinations allows the CIDR prefixes given, all IPv4; a bad one is an
// error and allows nothing.
func NewDestinations(cidrs []string) (*Destinations, error) {
	prefixes, err := parsePrefixes(cidrs)
	if err != nil {
		return nil, err
	}
	d := &Destinations{}
	d.prefixes.Store(prefixes)
	return d, nil
}

// Reachable says whether an allowed prefix covers the address.
func (d *Destinations) Reachable(dst netip.Addr) bool {
	dst = dst.Unmap()
	return slices.ContainsFunc(d.prefixes.Load().([]netip.Prefix), func(p netip.Prefix) bool { return p.Contains(dst) })
}

// Prefixes are the ones allowed now.
func (d *Destinations) Prefixes() []netip.Prefix {
	return slices.Clone(d.prefixes.Load().([]netip.Prefix))
}

// SetDestinations replaces the allowed prefixes with the CIDR prefixes given,
// all IPv4. A bad one is an error and changes nothing.
func (d *Destinations) SetDestinations(cidrs []string) error {
	prefixes, err := parsePrefixes(cidrs)
	if err != nil {
		return err
	}
	d.prefixes.Store(prefixes)
	return nil
}

func parsePrefixes(cidrs []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, cidr := range cidrs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, fmt.Errorf("destination %q: %w", cidr, err)
		}
		if !p.Addr().Is4() {
			return nil, fmt.Errorf("destination %q: only IPv4 is forwarded", cidr)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
