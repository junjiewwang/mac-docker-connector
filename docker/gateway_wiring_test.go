package main

import (
	"desktop-connector/internal/dataplane"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// fakePairSink records the network pairs it is handed.
type fakePairSink struct {
	mu    sync.Mutex
	calls [][]dataplane.SubnetPair
	err   error
}

func (s *fakePairSink) SetPairs(pairs []dataplane.SubnetPair) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, pairs)
	return s.err
}

func (s *fakePairSink) given() [][]dataplane.SubnetPair {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]dataplane.SubnetPair(nil), s.calls...)
}

var pairAB = dataplane.SubnetPair{A: netip.MustParsePrefix("172.17.0.0/16"), B: netip.MustParsePrefix("172.19.0.0/16")}

func TestReconcilerHandsTheConnectedNetworkPairsToTheGateway(t *testing.T) {
	dest, err := dataplane.NewDestinations(nil)
	if err != nil {
		t.Fatal(err)
	}
	pairs := &fakePairSink{}
	r := NewAutoReconciler(NewLinkManager(), dest, pairs)

	if err := r.UpdateDesiredState(DesiredNetworkState{
		Routes: []DesiredRoute{{Network: "172.19.0.0/16"}},
		IptablesPairs: []DesiredIptablesPair{
			{SubnetA: "172.19.0.0/16", SubnetB: "172.17.0.0/16", Connect: true},
			{SubnetA: "10.0.0.0/8", SubnetB: "172.19.0.0/16", Connect: false}, // disconnected: not the gateway's
		},
	}); err != nil {
		t.Fatal(err)
	}
	calls := pairs.given()
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], []dataplane.SubnetPair{pairAB}) {
		t.Errorf("the gateway got %v; want the connected pair once, in order of network", calls)
	}
	// The routes still go to the stack, as before.
	if got := dest.Prefixes(); len(got) != 1 || got[0].String() != "172.19.0.0/16" {
		t.Errorf("destinations = %v", got)
	}
	if status := r.Status(); status.LastError != "" {
		t.Errorf("status = %+v", status)
	}

	// No pair connected: nothing is paired, and that is not an error.
	if err := r.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.19.0.0/16"}}}); err != nil {
		t.Fatal(err)
	}
	if calls := pairs.given(); len(calls) != 2 || len(calls[1]) != 0 {
		t.Errorf("the gateway got %v after the pairs were withdrawn", calls)
	}
}

// A user-space data plane's reconciler, with its bridge gateway: no command
// is run, and must not be, for the pairs alone.
func TestReconcilerReportsAPairItCannotTakeAndKeepsTheOthers(t *testing.T) {
	dest, err := dataplane.NewDestinations(nil)
	if err != nil {
		t.Fatal(err)
	}
	pairs := &fakePairSink{}
	commands := captureCommands(t)
	r := NewAutoReconciler(NewLinkManager(), dest, pairs)

	err = r.UpdateDesiredState(DesiredNetworkState{IptablesPairs: []DesiredIptablesPair{
		{SubnetA: "172.17.0.0/16", SubnetB: "172.17.0.0/16", Connect: true}, // the same network twice
		{SubnetA: "172.19.0.0/16", SubnetB: "172.17.0.0/16", Connect: true},
	}})
	if err == nil || !strings.Contains(err.Error(), "the same network") {
		t.Errorf("err = %v; want the pair refused reported", err)
	}
	if calls := pairs.given(); len(calls) != 1 || !reflect.DeepEqual(calls[0], []dataplane.SubnetPair{pairAB}) {
		t.Errorf("the gateway got %v; want the good pair without the bad one", calls)
	}
	if status := r.Status(); !strings.Contains(status.LastError, "the same network") {
		t.Errorf("status = %+v", status)
	}

	pairs.err = errors.New("networks overlap")
	if err := r.UpdateDesiredState(DesiredNetworkState{IptablesPairs: []DesiredIptablesPair{{SubnetA: "172.17.0.0/16", SubnetB: "172.19.0.0/16", Connect: true}}}); err == nil {
		t.Error("the gateway's refusal was not reported")
	}
	pairs.err = nil
	if err := r.UpdateDesiredState(DesiredNetworkState{IptablesPairs: []DesiredIptablesPair{{SubnetA: "172.17.0.0/16", SubnetB: "172.19.0.0/16", Connect: true}}}); err != nil {
		t.Errorf("err = %v after the gateway takes the pairs", err)
	}
	if len(*commands) != 0 {
		t.Errorf("ran %q; the pairs go to the gateway, not to iptables", *commands)
	}
}

// A gateway that is not there may come as a nil *Gateway, which in an
// interface is not nil: that must not take the reconciler anywhere.
func TestReconcilerWithANilGatewayStaysWithTheKernelDataPlane(t *testing.T) {
	var none *dataplane.Gateway
	var noDest *dataplane.Destinations
	commands := captureCommands(t) // the kernel data plane runs commands: none may be real
	r := NewAutoReconciler(NewLinkManager(), noDest, none)
	if err := r.UpdateDesiredState(DesiredNetworkState{Routes: []DesiredRoute{{Network: "172.19.0.2/16"}}}); err != nil {
		t.Fatal(err)
	}
	sawIptables := false
	for _, cmd := range *commands {
		sawIptables = sawIptables || strings.Contains(cmd, "iptables ")
	}
	if !sawIptables {
		t.Errorf("ran %q; want the kernel data plane's rules", *commands)
	}
}

// mustDestinations is an empty policy for a fake data plane.
func mustDestinations(t *testing.T) *dataplane.Destinations {
	t.Helper()
	dest, err := dataplane.NewDestinations(nil)
	if err != nil {
		t.Fatal(err)
	}
	return dest
}

type fakeGateway struct {
	view   dataplane.GatewayView
	retest [][2]netip.Prefix
}

func (g *fakeGateway) View() dataplane.GatewayView { return g.view }

func (g *fakeGateway) Retest(from, to netip.Prefix) (dataplane.PairView, bool) {
	for _, pair := range g.view.Pairs {
		if pair.From == from.String() && pair.To == to.String() {
			g.retest = append(g.retest, [2]netip.Prefix{from, to})
			return pair, true
		}
	}
	return dataplane.PairView{}, false
}

var theGateway = &fakeGateway{view: dataplane.GatewayView{
	Running: true, Reprobe: "1m0s",
	Pairs: []dataplane.PairView{
		{From: "172.17.0.0/16", To: "172.19.0.0/16", State: "dropped", Since: "2026-12-10T10:27:22Z", Evidence: "no answer from the kernel to the held SYN"},
		{From: "172.19.0.0/16", To: "172.17.0.0/16", State: "untested"},
	},
	Bridges: []dataplane.BridgeView{{Name: "kiri0", Address: "172.17.0.1/16", Destinations: []string{"172.19.0.0/16"}}},
}}

func TestDataplaneStatusReportsTheGatewayAndEachPair(t *testing.T) {
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, &fakeDataPlane{dest: mustDestinations(t)}, nil, theGateway)
	_, body := getJSON(t, s.handleDataplaneStatus, http.MethodGet, "/api/dataplane/status")

	gateway, _ := body["gateway"].(map[string]interface{})
	if gateway["running"] != true || gateway["reprobe"] != "1m0s" {
		t.Errorf("gateway = %v", gateway)
	}
	pairs, _ := gateway["pairs"].([]interface{})
	if len(pairs) != 2 {
		t.Fatalf("pairs = %v", pairs)
	}
	pair, _ := pairs[0].(map[string]interface{})
	if pair["from"] != "172.17.0.0/16" || pair["to"] != "172.19.0.0/16" || pair["state"] != "dropped" || pair["evidence"] == "" || pair["since"] == "" || pair["testing"] != false {
		t.Errorf("pair = %v", pair)
	}
	bridges, _ := gateway["bridges"].([]interface{})
	if len(bridges) != 1 {
		t.Fatalf("bridges = %v", bridges)
	}
	if bridge, _ := bridges[0].(map[string]interface{}); bridge["name"] != "kiri0" || bridge["address"] != "172.17.0.1/16" {
		t.Errorf("bridge = %v", bridge)
	}

	// Without a gateway there is nothing to say of it.
	s = NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, &fakeDataPlane{dest: mustDestinations(t)}, nil, nil)
	_, body = getJSON(t, s.handleDataplaneStatus, http.MethodGet, "/api/dataplane/status")
	if _, there := body["gateway"]; there {
		t.Errorf("body = %v; a data plane without a gateway tells of one", body)
	}
	var none *dataplane.Gateway
	s = NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, &fakeDataPlane{dest: mustDestinations(t)}, nil, none)
	if _, body = getJSON(t, s.handleDataplaneStatus, http.MethodGet, "/api/dataplane/status"); body["gateway"] != nil {
		t.Errorf("body = %v; a nil *Gateway is no gateway", body)
	}
}

// postJSON sends body to the handler and reads its JSON answer.
func postJSON(t *testing.T, h http.HandlerFunc, path, body string) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	var reply map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("POST %s: %q is not JSON: %v", path, rec.Body.String(), err)
	}
	return rec.Code, reply
}

func TestGatewayReprobeRetestsAPairOrAllOfThem(t *testing.T) {
	code, body := postJSON(t, theGateway.handler(), "/api/dataplane/gateway/reprobe", `{"from":"172.17.0.0/16","to":"172.19.0.0/16"}`)
	if code != http.StatusOK || body["ok"] != true || len(theGateway.retest) != 1 {
		t.Errorf("code = %d, body = %v, retested %v", code, body, theGateway.retest)
	}

	theGateway.retest = nil
	code, body = postJSON(t, theGateway.handler(), "/api/dataplane/gateway/reprobe", "")
	if pairs, _ := body["pairs"].([]interface{}); code != http.StatusOK || len(pairs) != 2 || len(theGateway.retest) != 2 {
		t.Errorf("code = %d, body = %v, retested %v; want every pair", code, body, theGateway.retest)
	}
}

func (g *fakeGateway) handler() http.HandlerFunc {
	return NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameNetstack, nil, nil, g).handleGatewayReprobe
}

func TestGatewayReprobeRefusesWhatItCannotRetest(t *testing.T) {
	for _, c := range []struct {
		what, body string
		code       int
	}{
		{"a pair that is not in the policy", `{"from":"10.0.0.0/8","to":"172.19.0.0/16"}`, http.StatusNotFound},
		{"a network that is not one", `{"from":"nope","to":"172.19.0.0/16"}`, http.StatusBadRequest},
		{"one network only", `{"from":"172.17.0.0/16"}`, http.StatusBadRequest},
		{"a body that is not JSON", `{`, http.StatusBadRequest},
	} {
		if code, body := postJSON(t, theGateway.handler(), "/api/dataplane/gateway/reprobe", c.body); code != c.code {
			t.Errorf("%s: code = %d, body = %v; want %d", c.what, code, body, c.code)
		}
	}
	if code, _ := getJSON(t, theGateway.handler(), http.MethodGet, "/api/dataplane/gateway/reprobe"); code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want %d", code, http.StatusMethodNotAllowed)
	}
	s := NewVMHTTPServer(nil, nil, "127.0.0.1", 0, dataplane.NameTun, nil, nil, nil)
	if code, _ := postJSON(t, s.handleGatewayReprobe, "/api/dataplane/gateway/reprobe", ""); code != http.StatusNotFound {
		t.Errorf("code = %d without a gateway, want %d", code, http.StatusNotFound)
	}
}
