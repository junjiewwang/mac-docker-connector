package main

import (
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// currentContainerState is published by the running DNS service and read by
// the dashboard without taking containerDNSMu (which reconcileDNS holds while
// stopping a service).
var currentContainerState atomic.Pointer[containerState]

func containerSnapshot() stateView {
	if s := currentContainerState.Load(); s != nil {
		return s.view()
	}
	return stateView{}
}

// containerView is one container as the dashboard shows it: the listing the VM
// gave, plus the names it answers to and whether those names can be used.
type containerView struct {
	Name      string   `json:"name"`
	Service   string   `json:"service"`
	Project   string   `json:"project"`
	Addresses []string `json:"addresses"`
	Address   string   `json:"address"`
	Names     []string `json:"names"`
	Status    string   `json:"status"`
	// StatusLabel says what the status means for reaching the container from the
	// Mac, in the daemon's words: the page and the MCP tools show the same one.
	StatusLabel string `json:"status_label"`
}

const (
	containerResolvable       = "resolvable"
	containerHostNetwork      = "host-network-no-address"
	containerOutsideOfRouting = "not-in-routed-network"
)

// containerStatusLabel names a status as the people using it would.
func containerStatusLabel(status string) string {
	switch status {
	case containerResolvable:
		return "可解析"
	case containerHostNetwork:
		return "host 网络无地址"
	case containerOutsideOfRouting:
		return "未在路由网段内"
	}
	return status
}

// stateView is a copy of the state, for an HTTP handler to read without a lock.
type stateView struct {
	Views    []containerView
	LastSync time.Time
	LastErr  string
	Synced   bool
	Names    int
}

// containerState owns the process's single view of the VM's containers. The
// DNS server resolves from byName and the dashboard reads views; both come from
// the same replace call, so names shown and names answered can never disagree.
type containerState struct {
	suffix string
	mu     sync.RWMutex
	byName map[string][][4]byte
	views  []containerView

	lastSync time.Time
	lastErr  string
	synced   bool
}

func newContainerState(suffix string) *containerState {
	return &containerState{suffix: suffix, byName: map[string][][4]byte{}}
}

func (s *containerState) key(labels ...string) string {
	return strings.ToLower(strings.Join(append(labels, s.suffix), "."))
}

// replace takes a listing as what the containers and their names are now.
// warning is the VM's own complaint (it may have served its last good listing);
// an unreachable or broken listing leaves the records as they were.
func (s *containerState) replace(listing []containerRecord, warning string) {
	byName := make(map[string][][4]byte)
	views := make([]containerView, 0, len(listing))
	for _, c := range listing {
		// The VM picks an address in a routed network; a listing without one is
		// flagged, even though DNS keeps its old fallback to the first address.
		status := containerResolvable
		if c.Address == "" {
			status = containerOutsideOfRouting
			if len(c.Addresses) == 0 {
				status = containerHostNetwork
			}
		}
		address := c.Address
		if address == "" && len(c.Addresses) > 0 {
			address = c.Addresses[0]
		}
		ip := net.ParseIP(address).To4()
		var four [4]byte
		if ip != nil {
			copy(four[:], ip)
			byName[s.key(c.Name)] = [][4]byte{four}
			if c.Service != "" && c.Project != "" {
				key := s.key(c.Service, c.Project)
				byName[key] = append(byName[key], four)
			}
		}
		names := []string{s.key(c.Name)}
		if c.Service != "" && c.Project != "" {
			names = append(names, s.key(c.Service, c.Project))
		}
		if ip == nil {
			status = containerOutsideOfRouting
			if len(c.Addresses) == 0 {
				status = containerHostNetwork
			}
		}
		views = append(views, containerView{
			Name:        c.Name,
			Service:     c.Service,
			Project:     c.Project,
			Addresses:   append([]string(nil), c.Addresses...),
			Address:     address,
			Names:       names,
			Status:      status,
			StatusLabel: containerStatusLabel(status),
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byName = byName
	s.views = views
	s.lastSync = time.Now()
	s.lastErr = warning
	s.synced = true
}

// noteFailure records a listing that could not be had; the last good listing
// stays, as the containers did not vanish because the VM was a moment away.
func (s *containerState) noteFailure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastErr = err.Error()
}

func (s *containerState) resolve(name string) ([][4]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	addresses, ok := s.byName[strings.ToLower(name)]
	return addresses, ok
}

func (s *containerState) view() stateView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := stateView{
		Views:    make([]containerView, len(s.views)),
		LastSync: s.lastSync,
		LastErr:  s.lastErr,
		Synced:   s.synced,
		Names:    len(s.byName),
	}
	for i, c := range s.views {
		c.Addresses = append([]string(nil), c.Addresses...)
		c.Names = append([]string(nil), c.Names...)
		v.Views[i] = c
	}
	return v
}

// dnsRuntime keeps the resolver's status apart from containerDNSMu: reconcileDNS
// holds that lock while stopping a service (wg.Wait), and a status request must
// not wait for it. Every field is written under its own short critical section.
type dnsRuntime struct {
	mu              sync.RWMutex
	configured      string
	port            int
	running         bool
	startErr        string
	tunnelConnected bool
}

type dnsRuntimeView struct {
	Configured      string
	Port            int
	Running         bool
	StartErr        string
	TunnelConnected bool
	ResolverPath    string
	ResolverExists  bool
}

var containerDNSRuntime = &dnsRuntime{port: defaultContainerDNSPort}

func (r *dnsRuntime) noteConfig(suffix string, port int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configured, r.port = suffix, port
}

func (r *dnsRuntime) noteState(running bool, startErr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running, r.startErr = running, startErr
}

func (r *dnsRuntime) noteTunnel(connected bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tunnelConnected = connected
}

func (r *dnsRuntime) view() dnsRuntimeView {
	r.mu.RLock()
	v := dnsRuntimeView{
		Configured:      r.configured,
		Port:            r.port,
		Running:         r.running,
		StartErr:        r.startErr,
		TunnelConnected: r.tunnelConnected,
	}
	r.mu.RUnlock()
	if v.Configured != "" {
		if domain, err := dnsDomain(v.Configured); err == nil {
			v.ResolverPath = resolverFile{domain: domain}.path()
			_, err := os.Stat(v.ResolverPath)
			v.ResolverExists = err == nil
		}
	}
	return v
}
