package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeDaemon stands in for the running connector's API. What a write changes
// goes to the config first and reaches the Mac's routes and the VM only after
// two more polls, as it does through the file watch and the sync to the VM.
type fakeDaemon struct {
	srv     *httptest.Server
	refusal string // answered as ok=false by every write, to test a refusal

	mu           sync.Mutex
	routes       map[string]bool // the config: cidr -> expose
	pairs        [][2]string     // the config, canonical and ordered
	serving      map[string]bool // what the Mac's routes and the VM have
	extraRoutes  []string        // in the Mac's routes but in nobody's config: the tunnel's own address
	served       [][2]string
	containers   []containerView
	dns          containerDNSStatusResponse
	vmReachable  bool
	writtenAt    time.Time // of the last write; the reload lands some time after it
	dirty        bool      // written since the Mac's routes and the VM were last synced
	reprobeCalls [][2]string
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{
		routes:      map[string]bool{},
		serving:     map[string]bool{},
		vmReachable: true,
		dns:         containerDNSStatusResponse{Port: defaultContainerDNSPort},
		containers: []containerView{
			{Name: "web", Service: "web", Project: "shop", Address: "172.18.0.5", Addresses: []string{"172.18.0.5", "172.19.0.7"},
				Names: []string{"web.docker", "web.shop.docker"}, Status: containerResolvable},
			{Name: "lonely-db", Service: "db", Project: "shop", Address: "172.20.0.9", Addresses: []string{"172.20.0.9"},
				Names: []string{"lonely-db.docker", "db.shop.docker"}, Status: containerOutsideOfRouting},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var cfg ConfigJSON
		for _, cidr := range sortedKeys(f.routes) {
			cfg.Routes = append(cfg.Routes, RouteConfig{Network: cidr, Expose: f.routes[cidr]})
		}
		for _, p := range f.pairs {
			cfg.Iptables = append(cfg.Iptables, IptablesConfig{SubnetA: p[0], SubnetB: p[1], Action: "connect"})
		}
		writeJSON(w, cfg)
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.settle()
		var st DashboardResponse
		for _, cidr := range sortedKeys(f.serving) {
			st.Routes.Routes = append(st.Routes.Routes, RouteEntry{Network: cidr, Status: RouteOK})
			st.Routes.Summary.OK++
		}
		for _, cidr := range f.extraRoutes {
			st.Routes.Routes = append(st.Routes.Routes, RouteEntry{Network: cidr, Status: RouteExtra})
			st.Routes.Summary.Extra++
		}
		writeJSON(w, st)
	})
	mux.HandleFunc("/api/vm/status", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, map[string]any{"vm_reachable": f.vmReachable})
	})
	mux.HandleFunc("/api/vm/dataplane/status", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.settle()
		if !f.vmReachable {
			w.WriteHeader(http.StatusBadGateway)
			writeJSON(w, map[string]string{"error": "true", "message": "VM 端不可达: connection refused"})
			return
		}
		dp := map[string]any{"dataplane": "netstack", "destinations": sortedKeys(f.serving), "gateway": map[string]any{"running": true, "pairs": pairViewsFor(f.served)}}
		writeJSON(w, dp)
	})
	mux.HandleFunc("/api/container-dns/status", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, f.dns)
	})
	mux.HandleFunc("/api/containers", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, containersResponse{OK: true, Source: "container-dns", UpdatedAt: "2026-12-11T00:00:00Z",
			StatusLabels: containerStatusLabels(), Containers: f.containers})
	})
	mux.HandleFunc("/api/subnets", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "options": []subnetOption{
			{CIDR: "172.17.0.0/16", Source: sourceBridgeOpen, Label: "br-a1b2", Priority: 0},
			{CIDR: "172.18.0.0/16", Source: sourceRule, Priority: 4},
		}, "vm_error": ""})
	})
	mux.HandleFunc("/api/config/route", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Network string
			Expose  bool
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.refusal != "" {
			writeJSON(w, map[string]any{"ok": false, "message": f.refusal})
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.routes, req.Network)
		} else if _, exists := f.routes[req.Network]; exists {
			writeJSON(w, map[string]any{"ok": false, "message": "路由 " + req.Network + " 已存在"})
			return
		} else {
			f.routes[req.Network] = req.Expose
		}
		f.written() // the reload lands some time after this
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/config/iptables", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SubnetA string `json:"subnet_a"`
			SubnetB string `json:"subnet_b"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.refusal != "" {
			writeJSON(w, map[string]any{"ok": false, "message": f.refusal})
			return
		}
		pair := [2]string{req.SubnetA, req.SubnetB}
		if r.Method == http.MethodDelete {
			f.pairs = slices.DeleteFunc(f.pairs, func(p [2]string) bool { return p == pair || p == [2]string{pair[1], pair[0]} })
		} else {
			f.pairs = append(f.pairs, pair)
		}
		f.written() // the reload lands some time after this
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/config/container-dns", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Suffix string
			Port   int
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.dns = containerDNSStatusResponse{Enabled: req.Suffix != "", Suffix: req.Suffix, Port: req.Port, Listening: req.Suffix != ""}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/vm/dataplane/gateway/reprobe", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			From, To string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reprobeCalls = append(f.reprobeCalls, [2]string{req.From, req.To})
		writeJSON(w, map[string]any{"ok": true})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDaemon) tools() *mcpTools {
	return &mcpTools{d: &daemon{base: f.srv.URL, http: f.srv.Client()}}
}

// written marks a write; settle is the file watch and the sync to the VM, which
// land a moment later whatever is being read meanwhile.
func (f *fakeDaemon) written() {
	f.dirty, f.writtenAt = true, time.Now()
}

func (f *fakeDaemon) settle() {
	if f.dirty && time.Since(f.writtenAt) >= 400*time.Millisecond {
		f.serving, f.served, f.dirty = copyRoutes(f.routes), slices.Clone(f.pairs), false
	}
}

func (f *fakeDaemon) setRoutes(expose bool, cidrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range cidrs {
		f.routes[c] = expose
	}
	f.serving, f.served = copyRoutes(f.routes), slices.Clone(f.pairs)
}

func (f *fakeDaemon) setPairs(pairs ...[2]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pairs = pairs
	f.served = slices.Clone(pairs)
}

func copyRoutes(m map[string]bool) map[string]bool {
	out := map[string]bool{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func pairViewsFor(pairs [][2]string) []pairView {
	out := make([]pairView, 0, len(pairs))
	for _, p := range pairs { // the gateway lists a pair both ways
		out = append(out, pairView{From: p[0], To: p[1], State: "untested"}, pairView{From: p[1], To: p[0], State: "untested"})
	}
	return out
}

func wantNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ==================== 守护进程一侧 ====================

func TestMergeSubnetsKeepsTheSurestSourceAndOrders(t *testing.T) {
	got := mergeSubnets([]subnetOption{
		{CIDR: "172.18.0.0/16", Source: sourceRule, Priority: 4},
		{CIDR: "172.17.0.0/16", Source: sourceBridgeOpen, Label: "br-a1b2", Priority: 0},
		{CIDR: "172.18.0.0/16", Source: sourceBridgeReach, Label: "br-a1b2", Priority: 1},
		{CIDR: "", Source: sourceEffective, Priority: 3},
		{CIDR: "10.0.0.0/8", Source: sourceEffective, Priority: 3},
	})
	want := []subnetOption{
		{CIDR: "172.17.0.0/16", Source: sourceBridgeOpen, Label: "br-a1b2", Priority: 0},
		{CIDR: "172.18.0.0/16", Source: sourceBridgeReach, Label: "br-a1b2", Priority: 1},
		{CIDR: "10.0.0.0/8", Source: sourceEffective, Priority: 3},
	}
	if !slices.Equal(got, want) {
		t.Errorf("mergeSubnets = %+v, want %+v", got, want)
	}
}

func TestValidateSubnetPair(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"172.18.0.0/16", "172.19.0.0/16", ""},
		{" 172.18.0.1/16 ", "172.19.0.0/16", ""}, // masked and trimmed, as the VM sees it
		{"172.18.0.0/16", "172.18.0.0/16", "两个子网相同或重叠"},
		{"172.16.0.0/12", "172.18.0.0/16", "两个子网相同或重叠"},
		{"172.18.0.1/16", "172.18.0.2/16", "两个子网相同或重叠"},
		{"172.18.0.0", "172.19.0.0/16", "无效的 CIDR"},
	} {
		err := validateSubnetPair(tc.a, tc.b)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("validateSubnetPair(%q, %q) = %v, want nil", tc.a, tc.b, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("validateSubnetPair(%q, %q) = %v, want it to say %q", tc.a, tc.b, err, tc.want)
		}
	}
}

func TestSubnetsHandlerAnswersTheMergedCandidates(t *testing.T) {
	noteDiscovered([]DockerSubnet{{Network: "172.20.0.0/16", Name: "backend", Driver: "bridge", Added: true}})
	t.Cleanup(forgetDiscovered)
	subnetsMu.Lock()
	subnetsFromVM = []subnetOption{{CIDR: "172.17.0.0/16", Source: sourceBridgeOpen, Label: "br0", Priority: 0}}
	subnetsAt = time.Now() // fresh: no VM is asked in a test
	subnetsErr = ""
	subnetsMu.Unlock()
	rec := httptest.NewRecorder()
	handleAPISubnets(rec, httptest.NewRequest(http.MethodGet, "/api/subnets", nil))
	var got struct {
		Options []subnetOption `json:"options"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []subnetOption{
		{CIDR: "172.17.0.0/16", Source: sourceBridgeOpen, Label: "br0", Priority: 0},
		{CIDR: "172.20.0.0/16", Source: sourceDiscovered, Label: "backend", Priority: 2},
	}
	if !slices.Equal(got.Options, want) {
		t.Errorf("options = %+v, want %+v", got.Options, want)
	}
}

// ==================== 读取工具 ====================

func TestGetStatusReportsBothSides(t *testing.T) {
	f := newFakeDaemon(t)
	f.setRoutes(false, "172.18.0.0/16")
	f.setPairs([2]string{"172.18.0.0/16", "172.19.0.0/16"})
	f.dns = containerDNSStatusResponse{Enabled: true, Suffix: "docker", Port: 53534, Listening: true}
	f.extraRoutes = []string{"192.168.252.2"} // the tunnel's own address, as the Mac's routes list it

	res, out, err := f.tools().getStatus(context.Background(), nil, struct{}{})
	wantNoError(t, err)
	if res != nil || out.Dataplane != "netstack" || out.VMReachable == nil || !*out.VMReachable {
		t.Errorf("VM side = %+v, res = %+v", out, res)
	}
	// The tunnel's address is in the Mac's routes; it is not a configured route.
	if out.ConfiguredRoutes != 1 || out.VMRoutePrefixes != 1 || out.MacMissingRoutes != 0 || out.MacExtraRoutes != 1 {
		t.Errorf("route counts = %+v", out)
	}
	if out.ContainerDNSSuffix != "docker" || !out.ContainerDNSListening {
		t.Errorf("dns = %+v", out)
	}
	if out.GatewayRunning == nil || !*out.GatewayRunning || len(out.SubnetPairs) != 2 || out.SubnetPairs[1].To != out.SubnetPairs[0].From || out.SubnetPairs[0].State != "untested" {
		t.Errorf("pairs = %+v, running = %v", out.SubnetPairs, out.GatewayRunning)
	}
}

func TestGetStatusWithVMDownReportsNothingFabricated(t *testing.T) {
	f := newFakeDaemon(t)
	f.vmReachable = false
	f.setRoutes(false, "172.18.0.0/16")

	_, out, err := f.tools().getStatus(context.Background(), nil, struct{}{})
	wantNoError(t, err)
	if out.VMReachable != nil || out.Dataplane != "" || out.GatewayRunning != nil || out.SubnetPairs != nil {
		t.Errorf("VM fields should stay empty, got %+v", out)
	}
	if out.ConfiguredRoutes != 1 {
		t.Errorf("the Mac's own count does not depend on the VM: %+v", out)
	}
}

func TestListRoutesGivesEachRouteItsStateOnBothSides(t *testing.T) {
	f := newFakeDaemon(t)
	f.setRoutes(false, "172.18.0.0/16")
	f.routes["172.20.0.0/16"] = false // configured, not loaded yet

	_, out, err := f.tools().listRoutes(context.Background(), nil, struct{}{})
	wantNoError(t, err)
	want := []routeOut{
		{Network: "172.18.0.0/16", Mac: "ok", VM: "effective"},
		{Network: "172.20.0.0/16", Mac: "unknown", VM: "pending"},
	}
	if !slices.Equal(out.Routes, want) {
		t.Errorf("routes = %+v, want %+v", out.Routes, want)
	}
	if strings.Contains(out.Summary, "就绪 2 条") || !strings.Contains(out.Summary, "就绪 1 条") {
		t.Errorf("summary = %q", out.Summary)
	}
}

func TestListRoutesWithVMDownSaysUnknown(t *testing.T) {
	f := newFakeDaemon(t)
	f.vmReachable = false
	f.setRoutes(false, "172.18.0.0/16")

	_, out, err := f.tools().listRoutes(context.Background(), nil, struct{}{})
	wantNoError(t, err)
	if out.Routes[0].VM != "unknown" || out.VMReachable {
		t.Errorf("routes = %+v", out.Routes)
	}
}

func TestListSubnetsMarksWhatIsAlreadyRouted(t *testing.T) {
	f := newFakeDaemon(t)
	f.setRoutes(true, "172.18.0.0/16")

	_, out, err := f.tools().listSubnets(context.Background(), nil, subnetsIn{})
	wantNoError(t, err)
	want := []subnetOut{
		{CIDR: "172.17.0.0/16", Source: sourceBridgeOpen, Label: "br-a1b2", Routed: false},
		{CIDR: "172.18.0.0/16", Source: sourceRule, Routed: true},
	}
	if !slices.Equal(out.Subnets, want) {
		t.Errorf("subnets = %+v, want %+v", out.Subnets, want)
	}
}

func TestListContainersFiltersAndExplains(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()

	_, all, err := tools.listContainers(context.Background(), nil, containersIn{})
	wantNoError(t, err)
	if all.Total != 2 || all.Shown != 2 || all.Source != "container-dns" {
		t.Errorf("all = %+v", all)
	}
	web := all.Containers[0]
	if web.Address != "172.18.0.5" || !slices.Equal(web.Domains, []string{"web.docker", "web.shop.docker"}) ||
		web.StatusLabel != "可解析" || web.Advice != "" {
		t.Errorf("web = %+v", web)
	}
	lonely := all.Containers[1]
	if lonely.Status != containerOutsideOfRouting || lonely.StatusLabel != "未在路由网段内" || !strings.Contains(lonely.Advice, "allow_route") {
		t.Errorf("lonely = %+v", lonely)
	}

	// A domain finds its container; a limit bounds what comes back.
	_, byDomain, err := tools.listContainers(context.Background(), nil, containersIn{Query: "DB.SHOP.docker"})
	wantNoError(t, err)
	if byDomain.Total != 1 || byDomain.Containers[0].Name != "lonely-db" {
		t.Errorf("by domain = %+v", byDomain)
	}
	_, limited, err := tools.listContainers(context.Background(), nil, containersIn{Limit: 1})
	wantNoError(t, err)
	if limited.Total != 2 || limited.Shown != 1 || len(limited.Containers) != 1 {
		t.Errorf("limited = total %d shown %d len %d", limited.Total, limited.Shown, len(limited.Containers))
	}
}

// ==================== 写入工具 ====================

func TestAllowRouteWaitsForTheReloadAndIsIdempotent(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()
	ctx := context.Background()

	_, added, err := tools.allowRoute(ctx, nil, routeIn{CIDR: " 172.18.0.1/16 "}) // masked, as it is written
	wantNoError(t, err)
	if !added.Changed || !added.Effective || added.Target != "172.18.0.0/16" {
		t.Errorf("added = %+v", added)
	}
	if !strings.Contains(added.Detail, "Mac 内核路由已就绪") || !strings.Contains(added.Detail, "VM 已放行") || added.WaitedMs == 0 {
		t.Errorf("detail = %q, waited %d", added.Detail, added.WaitedMs)
	}

	_, again, err := tools.allowRoute(ctx, nil, routeIn{CIDR: "172.18.0.0/16"})
	wantNoError(t, err)
	if again.Changed || !again.Effective {
		t.Errorf("repeating the add must not change anything: %+v", again)
	}

	if _, _, err := tools.allowRoute(ctx, nil, routeIn{CIDR: "172.18.0.0/16", Expose: true}); err == nil ||
		!strings.Contains(err.Error(), "已存在") {
		t.Errorf("changing expose must be refused with a way out, got %v", err)
	}
	if _, _, err := tools.allowRoute(ctx, nil, routeIn{CIDR: "not-a-cidr"}); err == nil {
		t.Error("an invalid CIDR must be refused before anything is written")
	}
}

func TestAllowRouteWithNoWaitReportsWhatIsNotThereYet(t *testing.T) {
	f := newFakeDaemon(t)
	_, out, err := f.tools().allowRoute(context.Background(), nil, routeIn{CIDR: "172.18.0.0/16", waitIn: waitIn{WaitSec: intPtr(-1)}})
	wantNoError(t, err)
	if !out.Changed || out.Effective || !strings.Contains(out.Detail, "还没有这条路由") {
		t.Errorf("one read right after the write sees the reload still pending: %+v", out)
	}
}

func TestRemoveRouteNeedsAConfirmation(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()
	f.setRoutes(false, "172.18.0.0/16")

	if _, _, err := tools.removeRoute(context.Background(), nil, removeRouteIn{CIDR: "172.18.0.0/16"}); err == nil ||
		!strings.Contains(err.Error(), "confirm=true") {
		t.Errorf("without a confirmation nothing is removed, got %v", err)
	}
	if _, exists := f.routes["172.18.0.0/16"]; !exists {
		t.Error("the route was removed without a confirmation")
	}

	_, removed, err := tools.removeRoute(context.Background(), nil, removeRouteIn{CIDR: "172.18.0.1/16", confirmIn: confirmIn{Confirm: true}})
	wantNoError(t, err)
	if !removed.Changed || !removed.Effective || !strings.Contains(removed.Detail, "已没有这条路由") {
		t.Errorf("removed = %+v", removed)
	}

	_, absent, err := tools.removeRoute(context.Background(), nil, removeRouteIn{CIDR: "172.18.0.0/16", confirmIn: confirmIn{Confirm: true}})
	wantNoError(t, err)
	if absent.Changed || !absent.Effective {
		t.Errorf("removing what is not there changes nothing: %+v", absent)
	}
}

func TestWritePassesTheDaemonsRefusalThrough(t *testing.T) {
	f := newFakeDaemon(t)
	f.refusal = "两个子网相同或重叠：172.16.0.0/12 与 172.18.0.0/16"

	_, _, err := f.tools().connectSubnets(context.Background(), nil, pairIn{A: "172.16.0.0/12", B: "172.18.0.0/16"})
	if err == nil || !strings.Contains(err.Error(), "相同或重叠") {
		t.Errorf("the daemon's own reason must reach the caller, got %v", err)
	}
	if len(f.pairs) != 0 {
		t.Errorf("a refused pair was written: %v", f.pairs)
	}
}

func TestConnectSubnetsWaitsForTheVMAndIsIdempotent(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()
	ctx := context.Background()

	_, out, err := tools.connectSubnets(ctx, nil, pairIn{A: "172.19.0.0/16", B: "172.18.0.0/16"})
	wantNoError(t, err)
	if !out.Changed || !out.Effective || out.Target != "172.18.0.0/16 ↔ 172.19.0.0/16" {
		t.Errorf("connected = %+v", out)
	}
	if !strings.Contains(out.Detail, "未检验") {
		t.Errorf("a fresh pair is untested, and must be said to be: %q", out.Detail)
	}
	if !slices.Equal(f.pairs, [][2]string{{"172.18.0.0/16", "172.19.0.0/16"}}) {
		t.Errorf("the pair is written canonical and ordered: %v", f.pairs)
	}

	_, again, err := tools.connectSubnets(ctx, nil, pairIn{A: "172.18.0.0/16", B: "172.19.0.0/16"})
	wantNoError(t, err)
	if again.Changed || !again.Effective || !strings.Contains(again.Detail, "未做修改") {
		t.Errorf("repeating must change nothing: %+v", again)
	}
	if _, _, err := tools.connectSubnets(ctx, nil, pairIn{A: "10.0.0.0/8", B: "nope"}); err == nil {
		t.Error("an invalid CIDR must be refused before anything is written")
	}
}

func TestConnectSubnetsWithNoWaitSaysTheVMHasNotRegisteredIt(t *testing.T) {
	f := newFakeDaemon(t)
	_, out, err := f.tools().connectSubnets(context.Background(), nil, pairIn{A: "172.18.0.0/16", B: "172.19.0.0/16", waitIn: waitIn{WaitSec: intPtr(0)}})
	wantNoError(t, err)
	if !out.Changed || out.Effective || !strings.Contains(out.Detail, "未登记") {
		t.Errorf("right after the write the VM has not registered the pair: %+v", out)
	}
}

func TestRemoveSubnetPairNeedsAConfirmationAndWaits(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()
	f.setPairs([2]string{"172.18.0.0/16", "172.19.0.0/16"})

	if _, _, err := tools.removeSubnetPair(context.Background(), nil, removePairIn{A: "172.18.0.0/16", B: "172.19.0.0/16"}); err == nil ||
		len(f.pairs) != 1 {
		t.Errorf("without a confirmation nothing is removed, got %v, pairs %v", err, f.pairs)
	}
	_, out, err := tools.removeSubnetPair(context.Background(), nil, removePairIn{A: "172.19.0.0/16", B: "172.18.0.0/16", confirmIn: confirmIn{Confirm: true}})
	wantNoError(t, err)
	if !out.Changed || !out.Effective || !strings.Contains(out.Detail, "已没有这条规则") {
		t.Errorf("removed = %+v", out)
	}
}

func TestReprobeSubnetPairRetestsBothDirections(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()
	ctx := context.Background()

	if _, _, err := tools.reprobeSubnetPair(ctx, nil, pairIn{A: "172.18.0.0/16", B: "172.19.0.0/16"}); err == nil || !strings.Contains(err.Error(), "connect_subnets") {
		t.Errorf("a pair the VM does not have cannot be retested, got %v", err)
	}
	f.setPairs([2]string{"172.18.0.0/16", "172.19.0.0/16"})
	_, out, err := tools.reprobeSubnetPair(ctx, nil, pairIn{A: "172.19.0.0/16", B: "172.18.0.0/16"})
	wantNoError(t, err)
	if !slices.Equal(f.reprobeCalls, [][2]string{{"172.18.0.0/16", "172.19.0.0/16"}, {"172.19.0.0/16", "172.18.0.0/16"}}) {
		t.Errorf("each direction is retested on its own: %v", f.reprobeCalls)
	}
	if len(out.Pairs) != 2 || !strings.Contains(out.Detail, "真实流量") {
		t.Errorf("out = %+v", out)
	}
}

func TestReprobeWithVMDownIsRefused(t *testing.T) {
	f := newFakeDaemon(t)
	f.vmReachable = false
	f.setPairs([2]string{"172.18.0.0/16", "172.19.0.0/16"})
	if _, _, err := f.tools().reprobeSubnetPair(context.Background(), nil, pairIn{A: "172.18.0.0/16", B: "172.19.0.0/16"}); err == nil ||
		!strings.Contains(err.Error(), "VM 不可达") {
		t.Errorf("got %v", err)
	}
}

func TestSetContainerDNSEnablesDisablesAndIsIdempotent(t *testing.T) {
	f := newFakeDaemon(t)
	tools := f.tools()
	ctx := context.Background()

	_, on, err := tools.setContainerDNS(ctx, nil, dnsIn{Suffix: " Docker. "})
	wantNoError(t, err)
	if !on.Changed || !on.Effective || on.Suffix != "docker" || on.Port != defaultContainerDNSPort || !on.Listening {
		t.Errorf("enabled = %+v", on)
	}
	_, same, err := tools.setContainerDNS(ctx, nil, dnsIn{Suffix: "docker"})
	wantNoError(t, err)
	if same.Changed || !same.Effective || !strings.Contains(same.Detail, "未做修改") {
		t.Errorf("repeating must change nothing: %+v", same)
	}
	_, off, err := tools.setContainerDNS(ctx, nil, dnsIn{Suffix: "", waitIn: waitIn{WaitSec: intPtr(0)}})
	wantNoError(t, err)
	if !off.Changed || !off.Effective || off.Enabled || off.Listening {
		t.Errorf("disabled = %+v", off)
	}
}

// ==================== 连通性 ====================

func TestCheckConnectivityNamesTheStepItStoppedAt(t *testing.T) {
	f := newFakeDaemon(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("no loopback listener here:", err)
	}
	defer listener.Close()
	shutListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("no second loopback listener here:", err)
	}
	closed := shutListener.Addr().String()
	_ = shutListener.Close()
	f.setRoutes(false, "127.0.0.0/8", "172.18.0.0/16")
	f.containers[0].Address, f.containers[0].Addresses = "127.0.0.1", []string{"127.0.0.1"}
	tools := f.tools()

	// A domain is one of the container's own names, and so is picked over a longer name holding it.
	_, open, err := tools.checkConnectivity(context.Background(), nil, probeIn{Target: "WEB.Docker.", Port: listener.Addr().(*net.TCPAddr).Port})
	wantNoError(t, err)
	if !open.Reachable || open.Stage != "connect" || open.Container != "web" {
		t.Errorf("open = %+v", open)
	}

	_, shut, err := tools.checkConnectivity(context.Background(), nil, probeIn{Target: "web", Port: mustPort(closed)})
	wantNoError(t, err)
	if shut.Reachable || !strings.Contains(shut.Reason, "TCP 连不上") || shut.Next == "" {
		t.Errorf("shut = %+v", shut)
	}

	_, unrouted, err := tools.checkConnectivity(context.Background(), nil, probeIn{Target: "db.shop.docker", Port: 80})
	wantNoError(t, err)
	if unrouted.Reachable || unrouted.Stage != "resolve" || !strings.Contains(unrouted.Next, "allow_route") {
		t.Errorf("unrouted = %+v", unrouted)
	}

	// Routed by the VM's listing, but no route on the Mac carries the address.
	f.containers[1].Status = containerResolvable
	_, noRoute, err := tools.checkConnectivity(context.Background(), nil, probeIn{Target: "lonely-db", Port: 80})
	wantNoError(t, err)
	if noRoute.Reachable || noRoute.Stage != "route" || !strings.Contains(noRoute.Reason, "已放行的网段") {
		t.Errorf("noRoute = %+v", noRoute)
	}

	if _, _, err := tools.checkConnectivity(context.Background(), nil, probeIn{Target: "we", Port: 80}); err == nil ||
		!strings.Contains(err.Error(), "web") {
		t.Errorf("a partial name must be reported as not found, with what is near, got %v", err)
	}
	if _, _, err := tools.checkConnectivity(context.Background(), nil, probeIn{Target: "web", Port: 0}); err == nil {
		t.Error("port 0 must be refused")
	}
}

func intPtr(v int) *int { return &v }

func mustPort(addr string) int {
	var port int
	_, _ = fmt.Sscanf(addr, "127.0.0.1:%d", &port)
	return port
}

// ==================== 守护进程不可达与协议层 ====================

func TestToolsSayWhenTheDaemonIsNotRunning(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	tools := &mcpTools{d: &daemon{base: url, http: &http.Client{Timeout: time.Second}}}

	for name, call := range map[string]func() error{
		"get_status": func() error { _, _, err := tools.getStatus(context.Background(), nil, struct{}{}); return err },
		"allow_route": func() error {
			_, _, err := tools.allowRoute(context.Background(), nil, routeIn{CIDR: "172.18.0.0/16"})
			return err
		},
	} {
		err := call()
		if err == nil || !strings.Contains(err.Error(), "连不上 docker-connector") {
			t.Errorf("%s must explain that the daemon is not running, got %v", name, err)
		}
	}
}

func TestServerListsEveryToolWithItsAnnotations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	addTools(server, newDaemon("127.0.0.1", 1))
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	byName := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		byName[tool.Name] = tool
	}
	want := []string{"get_status", "list_routes", "list_subnets", "list_containers", "allow_route", "remove_route",
		"connect_subnets", "remove_subnet_pair", "reprobe_subnet_pair", "set_container_dns", "check_connectivity"}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
	for _, readOnly := range []string{"get_status", "list_routes", "list_containers", "check_connectivity"} {
		if a := byName[readOnly].Annotations; a == nil || !a.ReadOnlyHint {
			t.Errorf("%s must be annotated read-only, got %+v", readOnly, a)
		}
	}
	for _, destructive := range []string{"remove_route", "remove_subnet_pair"} {
		a := byName[destructive].Annotations
		if a == nil || a.DestructiveHint == nil || !*a.DestructiveHint || !a.IdempotentHint {
			t.Errorf("%s must be annotated destructive and idempotent, got %+v", destructive, a)
		}
	}
	if a := byName["allow_route"].Annotations; a == nil || a.ReadOnlyHint || !a.IdempotentHint ||
		a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("allow_route is an idempotent add, got %+v", a)
	}
	// Confirming is a required argument, so a removal cannot be asked for by accident.
	schema, _ := json.Marshal(byName["remove_route"].InputSchema)
	if !strings.Contains(string(schema), `"confirm"`) || !strings.Contains(string(schema), "required") {
		t.Errorf("remove_route's schema must make confirm required: %s", schema)
	}
}

func TestCallThroughTheProtocolCarriesStructuredOutputAndRefusals(t *testing.T) {
	f := newFakeDaemon(t)
	f.setRoutes(false, "172.18.0.0/16")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	addTools(server, &daemon{base: f.srv.URL, http: f.srv.Client()})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_routes"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("list_routes failed: %+v", res.Content)
	}
	var routes routesOut
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &routes); err != nil || len(routes.Routes) != 1 || routes.Routes[0].VM != "effective" {
		t.Errorf("structured output = %s (err %v)", raw, err)
	}

	// The schema stops a removal that was not confirmed, before any request is made.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "remove_route", Arguments: map[string]any{"cidr": "172.18.0.0/16"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("a removal without confirm must be an error result: %+v", res)
	}
	f.mu.Lock()
	kept := len(f.routes)
	f.mu.Unlock()
	if kept != 1 {
		t.Errorf("the route was removed without a confirmation")
	}

	// A daemon that refuses a write is reported as a failed tool call, not a crash.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "remove_route", Arguments: map[string]any{"cidr": "10.9.9.9/32", "confirm": true}})
	if err != nil || res.IsError {
		t.Errorf("removing an absent route is a successful no-op: res %+v err %v", res, err)
	}
}

// The stdio transport is the one thing an in-memory session cannot show: that
// stdout carries JSON-RPC and nothing else. The test binary starts itself as
// the server, the way a client would.
func TestStdioServerSpeaksOnlyJSONRPCOnStdout(t *testing.T) {
	if os.Getenv("DCN_MCP_STDIO_HELPER") == "1" {
		os.Exit(runMCP([]string{"-port", os.Getenv("DCN_MCP_STDIO_PORT")}))
	}
	f := newFakeDaemon(t)
	f.setRoutes(false, "172.18.0.0/16")
	// The daemon's port, as the child is told it.
	_, daemonPort, _ := strings.Cut(strings.TrimPrefix(f.srv.URL, "http://"), ":")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.Command(os.Args[0], "-test.run=^TestStdioServerSpeaksOnlyJSONRPCOnStdout$", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), "DCN_MCP_STDIO_HELPER=1", "DCN_MCP_STDIO_PORT="+daemonPort)
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("the client could not connect over stdio; something else on stdout? %v", err)
	}
	defer session.Close()

	listed, err := session.ListTools(ctx, nil)
	if err != nil || len(listed.Tools) != 11 {
		t.Fatalf("tools over stdio: %d, err %v", len(listed.Tools), err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_containers", Arguments: map[string]any{"query": "web"}})
	if err != nil || res.IsError {
		t.Fatalf("call over stdio: %+v %v", res, err)
	}
	var out containersOut
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil || out.Total != 1 || out.Containers[0].Name != "web" {
		t.Errorf("over stdio = %s (err %v)", raw, err)
	}
}
