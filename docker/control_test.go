package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"desktop-connector/internal/dataplane"
	"desktop-connector/internal/dockerapi"
)

type fakeSink struct {
	calls [][]string
	err   error
}

func (s *fakeSink) SetDestinations(cidrs []string) error {
	s.calls = append(s.calls, cidrs)
	return s.err
}

func TestReconcilerWithADestinationSinkHandsOverTheDesiredRoutesAndRunsNoCommand(t *testing.T) {
	commands := captureCommands(t)
	sink := &fakeSink{}
	r := NewAutoReconciler(NewLinkManager(), sink, nil)

	if err := r.UpdateDesiredState(DesiredNetworkState{
		Routes:  []DesiredRoute{{Network: "172.19.1.2/16"}, {Network: "10.244.0.0/16"}},
		VMLinks: []string{"host-docker"},
	}); err != nil {
		t.Fatal(err)
	}

	if len(sink.calls) != 1 || strings.Join(sink.calls[0], " ") != "10.244.0.0/16 172.19.0.0/16" {
		t.Errorf("the sink got %q; want the desired routes, normalized", sink.calls)
	}
	// No bridge was looked up and nothing was written to iptables: the stack connects to the destinations themselves.
	if len(*commands) != 0 {
		t.Errorf("ran %q", *commands)
	}
	if status := r.Status(); status.LastError != "" || len(status.Unresolved) != 0 {
		t.Errorf("status = %+v", status)
	}

	// The link names are still annotated for the dashboard.
	annotated := []LinkStatus{{Name: "host-docker"}, {Name: "internet"}}
	r.AnnotateDesired(annotated)
	if !annotated[0].Desired || annotated[1].Desired {
		t.Errorf("AnnotateDesired = %+v", annotated)
	}
}

func TestReconcilerReportsADestinationItWasGivenAndKeepsTheLastOnes(t *testing.T) {
	dest, err := dataplane.NewDestinations([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := NewAutoReconciler(NewLinkManager(), dest, nil)

	err = r.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.19.0.2/16"}, {Network: "fd00::/8"}}})
	if err == nil || r.Status().LastError == "" {
		t.Errorf("an IPv6 route: err = %v, LastError = %q; want the rejected destination reported", err, r.Status().LastError)
	}
	if got := dest.Prefixes(); len(got) != 1 || got[0].String() != "10.0.0.0/8" {
		t.Errorf("destinations = %v; a rejected set changes nothing", got)
	}

	if err = r.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.19.0.2/16"}}}); err != nil {
		t.Fatal(err)
	}
	if got := dest.Prefixes(); len(got) != 1 || got[0].String() != "172.19.0.0/16" {
		t.Errorf("destinations = %v, want the masked desired route", got)
	}
	if r.Status().LastError != "" {
		t.Errorf("LastError = %q after a good set", r.Status().LastError)
	}
}

func TestReconcilerWithAFailingSinkReportsIt(t *testing.T) {
	sink := &fakeSink{err: errors.New("boom")}
	r := NewAutoReconciler(NewLinkManager(), sink, nil)

	if err := r.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.19.0.2/16"}}}); err == nil {
		t.Error("UpdateDesiredState = nil error; the sink failed")
	}
	if status := r.Status(); !strings.Contains(status.LastError, "boom") {
		t.Errorf("LastError = %q", status.LastError)
	}
}

// The kernel data plane keeps its rules: the reconciler still talks to docker
// and iptables when there is no destination sink. It comes as a nil
// *Destinations, which is not a nil interface: that crashed the default
// data plane on the real VM.
func TestReconcilerWithoutASinkStillRunsCommands(t *testing.T) {
	var none *dataplane.Destinations
	for name, sink := range map[string]DestinationSink{"no sink": nil, "a nil *Destinations": none} {
		commands := captureCommands(t)
		r := NewAutoReconciler(NewLinkManager(), sink, nil)

		if err := r.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.19.0.2/16"}}}); err != nil {
			t.Errorf("%s: UpdateDesiredState = %v", name, err)
			continue
		}

		sawDocker, sawIptables := false, false
		for _, cmd := range *commands {
			sawDocker = sawDocker || strings.HasPrefix(cmd, "docker ")
			sawIptables = sawIptables || strings.Contains(cmd, "iptables ")
		}
		if !sawDocker || !sawIptables {
			t.Errorf("%s: ran %q; want docker (the bridges) and iptables (the rules)", name, *commands)
		}
	}
}

type fakeDataPlane struct {
	dest   *dataplane.Destinations
	off    string
	socket string
}

func (f *fakeDataPlane) Stats() dataplane.StatsView {
	return dataplane.StatsView{In: 12, Out: 10, TCPSessions: 2, EchoRelayed: 1}
}
func (f *fakeDataPlane) Destinations() *dataplane.Destinations { return f.dest }
func (f *fakeDataPlane) EchoOff() string                       { return f.off }
func (f *fakeDataPlane) EchoSocket() string                    { return f.socket }

func getJSON(t *testing.T, h http.HandlerFunc, method, path string) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, path, nil))
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s: %q is not JSON: %v", method, path, rec.Body.String(), err)
	}
	return rec.Code, body
}

func TestDataplaneStatusReportsCountersAndDestinations(t *testing.T) {
	dest, err := dataplane.NewDestinations([]string{"172.19.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, &fakeDataPlane{dest: dest, off: "no ICMP socket"}, nil, nil)

	code, body := getJSON(t, s.handleDataplaneStatus, http.MethodGet, "/api/dataplane/status")

	if code != http.StatusOK || body["dataplane"] != "netstack" {
		t.Fatalf("status %d, body %v", code, body)
	}
	stats, _ := body["stats"].(map[string]interface{})
	if stats["in"] != float64(12) || stats["tcp_sessions"] != float64(2) || stats["echo_relayed"] != float64(1) {
		t.Errorf("stats = %v", stats)
	}
	if dests, _ := body["destinations"].([]interface{}); len(dests) != 1 || dests[0] != "172.19.0.0/16" {
		t.Errorf("destinations = %v", body["destinations"])
	}
	if body["echo_relay_off"] != "no ICMP socket" {
		t.Errorf("echo_relay_off = %v", body["echo_relay_off"])
	}
	if code, body := getJSON(t, s.handleDataplaneStatus, http.MethodPost, "/api/dataplane/status"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d %v", code, body)
	}
}

// On the VM pings were answered, and the status said echo was off: the
// socket's kind had been taken for why it is off.
func TestDataplaneStatusNamesTheEchoSocketWhenPingsAreRelayed(t *testing.T) {
	dest, err := dataplane.NewDestinations(nil)
	if err != nil {
		t.Fatal(err)
	}
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, &fakeDataPlane{dest: dest, socket: "ping"}, nil, nil)

	_, body := getJSON(t, s.handleDataplaneStatus, http.MethodGet, "/api/dataplane/status")
	if body["echo_socket"] != "ping" {
		t.Errorf("echo_socket = %v, want ping", body["echo_socket"])
	}
	if _, off := body["echo_relay_off"]; off {
		t.Errorf("echo_relay_off = %v with pings relayed", body["echo_relay_off"])
	}
}

func TestDataplaneStatusWithoutCountersIsNotFound(t *testing.T) {
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameTun, nil, nil, nil)

	if code, _ := getJSON(t, s.handleDataplaneStatus, http.MethodGet, "/api/dataplane/status"); code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", code, http.StatusNotFound)
	}
}

func TestHealthNamesTheDataPlane(t *testing.T) {
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil, nil, nil)

	_, body := getJSON(t, s.handleHealth, http.MethodGet, "/api/health")
	if body["status"] != "ok" || body["dataplane"] != "netstack" || body["mode"] != "service" {
		t.Errorf("health = %v", body)
	}
}

type fakeLister struct {
	list []dockerapi.Container
	err  error
}

func (f *fakeLister) Containers(context.Context) ([]dockerapi.Container, error) { return f.list, f.err }

func TestDockerContainersGivesTheListerSListing(t *testing.T) {
	lister := &fakeLister{list: []dockerapi.Container{
		{Name: "db", Addresses: []string{"172.17.0.3"}},
		{Name: "shop-api-1", Service: "api", Project: "shop", Addresses: []string{"172.19.0.2", "172.20.0.5"}},
		{Name: "on-host"},
	}}
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil, lister, nil)

	code, body := getJSON(t, s.handleDockerContainers, http.MethodGet, "/api/docker/containers")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("status %d, body %v", code, body)
	}
	got, _ := body["containers"].([]interface{})
	if len(got) != 3 {
		t.Fatalf("containers = %v; want three", body["containers"])
	}
	first, _ := got[0].(map[string]interface{})
	second, _ := got[1].(map[string]interface{})
	last, _ := got[2].(map[string]interface{})
	if first["name"] != "db" || len(first["addresses"].([]interface{})) != 1 || first["address"] != "172.17.0.3" {
		t.Errorf("first = %v", first)
	}
	if second["name"] != "shop-api-1" || second["service"] != "api" || second["project"] != "shop" || len(second["addresses"].([]interface{})) != 2 {
		t.Errorf("second = %v", second)
	}
	if last["name"] != "on-host" || last["addresses"] != nil {
		t.Errorf("a container on the host network: %v; want the addresses left out", last)
	}
}

// Of the addresses a container has on several networks, the one in a network
// the host routed is the one its name goes to.
func TestDockerContainersResolvesToTheAddressInTheRoutedNetwork(t *testing.T) {
	lister := &fakeLister{list: []dockerapi.Container{
		{Name: "shop-api-1", Addresses: []string{"172.19.0.2", "172.20.0.5"}},
		{Name: "stray", Addresses: []string{"192.168.99.5", "10.9.8.7"}},
		{Name: "on-host"},
	}}
	// No reconciler: nothing is routed, and the first address stands.
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil, lister, nil)
	if got := addressesOf(t, s); got["shop-api-1"] != "172.19.0.2" || got["stray"] != "192.168.99.5" || got["on-host"] != "" {
		t.Errorf("without routed networks: %v", got)
	}

	reconciler := NewAutoReconciler(NewLinkManager(), &fakeSink{}, nil)
	if err := reconciler.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.20.0.0/16"}, {Network: "10.9.0.0/16"}, {Network: "fd00::/8"}}}); err != nil {
		t.Fatal(err)
	}
	s = NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil, nil, nil)
	s.reconciler, s.containers = reconciler, lister
	if got := addressesOf(t, s); got["shop-api-1"] != "172.20.0.5" || got["stray"] != "10.9.8.7" || got["on-host"] != "" {
		t.Errorf("with routed networks: %v; want the address in one of them, else the first", got)
	}
}

func addressesOf(t *testing.T, s *VMHTTPServer) map[string]string {
	t.Helper()
	_, body := getJSON(t, s.handleDockerContainers, http.MethodGet, "/api/docker/containers")
	got := map[string]string{}
	for _, item := range body["containers"].([]interface{}) {
		c := item.(map[string]interface{})
		address, _ := c["address"].(string)
		got[c["name"].(string)] = address
	}
	return got
}

func TestDockerContainersSaysWhyWhenTheDaemonFails(t *testing.T) {
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil,
		&fakeLister{list: []dockerapi.Container{{Name: "db", Addresses: []string{"172.17.0.3"}}}, err: errors.New("docker socket /var/run/docker.sock: refused")}, nil)

	_, body := getJSON(t, s.handleDockerContainers, http.MethodGet, "/api/docker/containers")
	if err, _ := body["error"].(string); body["ok"] != false || !strings.Contains(err, "refused") || len(body["containers"].([]interface{})) != 1 {
		t.Errorf("body = %v; want ok false, the error, and still the last good listing", body)
	}
	if code, _ := getJSON(t, s.handleDockerContainers, http.MethodPost, "/api/docker/containers"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want %d", code, http.StatusMethodNotAllowed)
	}
}

func TestDockerContainersWithoutAListerSaysSo(t *testing.T) {
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil, nil, nil)

	_, body := getJSON(t, s.handleDockerContainers, http.MethodGet, "/api/docker/containers")
	if body["ok"] != false || body["error"] == nil || body["containers"] == nil {
		t.Errorf("body = %v; want ok false, an error, and an empty listing", body)
	}
}
