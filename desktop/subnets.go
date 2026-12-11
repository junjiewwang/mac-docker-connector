package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

// subnetOption is one candidate network for a route or a subnet pair, with
// where the daemon learned it, so a non-Docker prefix is never passed off as a
// bridge. When two sources name the same network, the lower priority wins.
type subnetOption struct {
	CIDR     string `json:"cidr"`
	Source   string `json:"source"`
	Label    string `json:"label,omitempty"`
	Priority int    `json:"priority"`
}

const (
	sourceBridgeOpen  = "网关已打开"        // priority 0: the gateway's own bridge address
	sourceBridgeReach = "网关可达"         // priority 1: a network the gateway answers for
	sourceDiscovered  = "VM Docker 网桥" // priority 2: found by a discovery
	sourceEffective   = "已生效放行网段"      // priority 3: the VM's netstack prefixes
	sourceRule        = "当前规则"         // priority 4: one side of a configured subnet pair
)

// How long the VM's part of the candidates is trusted. It is read on every
// poll of the dashboard, and it changes only when the VM's network does.
const subnetsFreshFor = 10 * time.Second

var (
	subnetsMu     sync.Mutex
	subnetsFromVM []subnetOption // the last answer the VM gave, reused while it is unreachable
	subnetsAt     time.Time      // when that part was last asked for, rightly or wrongly
	subnetsErr    string
	discovered    []DockerSubnet // the last discovery, kept until the config changes
)

// dataplaneView and bridgeView are what /api/subnets reads of the VM's
// /api/dataplane/status; the rest of that report is not looked at here.
type dataplaneView struct {
	Dataplane    string       `json:"dataplane"`
	Destinations []string     `json:"destinations"`
	Gateway      *gatewayView `json:"gateway"`
}

type bridgeView struct {
	Name         string   `json:"name"`
	Address      string   `json:"address"`
	Destinations []string `json:"destinations"`
}

type gatewayView struct {
	Running bool              `json:"running"`
	Pairs   []pairView        `json:"pairs"`
	Bridges []bridgeView      `json:"bridges"`
	Errors  map[string]string `json:"errors"`
}

type pairView struct {
	From     string `json:"from"`
	To       string `json:"to"`
	State    string `json:"state"`
	Evidence string `json:"evidence"`
	Since    string `json:"since"`
	Testing  bool   `json:"testing"`
}

// mergeSubnets keeps the lowest-priority source of each canonical network and
// returns them ordered by priority, then address.
func mergeSubnets(options []subnetOption) []subnetOption {
	byCIDR := map[string]subnetOption{}
	for _, o := range options {
		if o.CIDR == "" {
			continue
		}
		if old, seen := byCIDR[o.CIDR]; !seen || o.Priority < old.Priority {
			byCIDR[o.CIDR] = o
		}
	}
	out := make([]subnetOption, 0, len(byCIDR))
	for _, o := range byCIDR {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].CIDR < out[j].CIDR
	})
	return out
}

func canonical(raw string) (string, bool) {
	cidr := normalizeCIDRString(raw)
	return cidr, cidr != ""
}

// vmSubnets is the part of the candidates the VM knows. A VM that cannot be
// asked leaves the last answer in place: its networks did not vanish because it
// was a moment unreachable.
func vmSubnets(ctx context.Context, fresh bool) ([]subnetOption, string) {
	subnetsMu.Lock()
	cached, at, lastErr := subnetsFromVM, subnetsAt, subnetsErr
	subnetsMu.Unlock()
	if !fresh && !at.IsZero() && time.Since(at) < subnetsFreshFor {
		return cached, lastErr
	}
	if peer == nil {
		return cached, "VM 未连接：peer IP 尚未初始化"
	}
	got, err := fetchVMSubnets(ctx)
	subnetsMu.Lock()
	subnetsAt = time.Now()
	if err == nil {
		subnetsFromVM, subnetsErr, cached, lastErr = got, "", got, ""
	} else {
		subnetsErr, lastErr = err.Error(), err.Error()
	}
	subnetsMu.Unlock()
	return cached, lastErr
}

func fetchVMSubnets(ctx context.Context) ([]subnetOption, error) {
	url := fmt.Sprintf("http://%s:%d/api/dataplane/status", peer.String(), vmHTTPPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %v", err)
	}
	res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 VM 端失败: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("VM 端返回错误状态: %d", res.StatusCode)
	}
	var dp dataplaneView
	if err := json.NewDecoder(res.Body).Decode(&dp); err != nil {
		return nil, fmt.Errorf("解析 VM 响应失败: %v", err)
	}
	options := make([]subnetOption, 0, len(dp.Destinations))
	if dp.Gateway != nil {
		for _, b := range dp.Gateway.Bridges {
			options = append(options, subnetOption{CIDR: b.Address, Source: sourceBridgeOpen, Label: b.Name, Priority: 0})
			for _, d := range b.Destinations {
				options = append(options, subnetOption{CIDR: d, Source: sourceBridgeReach, Label: b.Name, Priority: 1})
			}
		}
	}
	for _, d := range dp.Destinations {
		options = append(options, subnetOption{CIDR: d, Source: sourceEffective, Priority: 3})
	}
	for i := range options {
		options[i].CIDR, _ = canonical(options[i].CIDR)
	}
	return mergeSubnets(options), nil
}

// subnetOptions is the one list of candidate networks, whoever asks for it: the
// dashboard page or an MCP tool. It joins what the VM is serving, what the last
// discovery found, and the sides of the configured subnet pairs.
func subnetOptions(ctx context.Context, fresh bool) ([]subnetOption, string) {
	fromVM, vmErr := vmSubnets(ctx, fresh)
	subnetsMu.Lock()
	found := append([]DockerSubnet(nil), discovered...)
	subnetsMu.Unlock()
	options := append([]subnetOption(nil), fromVM...)
	for _, n := range found {
		if cidr, ok := canonical(n.Network); ok {
			options = append(options, subnetOption{CIDR: cidr, Source: sourceDiscovered, Label: n.Name, Priority: 2})
		}
	}
	if cfg, err := parseConfigToJSON(); err == nil {
		for _, p := range cfg.Iptables {
			for _, raw := range []string{p.SubnetA, p.SubnetB} {
				if cidr, ok := canonical(raw); ok {
					options = append(options, subnetOption{CIDR: cidr, Source: sourceRule, Priority: 4})
				}
			}
		}
	}
	return mergeSubnets(options), vmErr
}

// noteDiscovered keeps a discovery for the candidates. It is kept until the
// config is loaded again, as a config change is what makes it out of date.
func noteDiscovered(list []DockerSubnet) {
	kept := make([]DockerSubnet, 0, len(list))
	for _, n := range list {
		kept = append(kept, DockerSubnet{Network: n.Network, Name: n.Name, Driver: n.Driver})
	}
	subnetsMu.Lock()
	discovered = kept
	subnetsMu.Unlock()
}

func forgetDiscovered() {
	subnetsMu.Lock()
	discovered = nil
	subnetsMu.Unlock()
}

// GET /api/subnets — the candidate networks, ordered by how sure their source
// is. fresh=1 asks the VM again rather than reuse what it said moments ago.
func handleAPISubnets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	options, vmErr := subnetOptions(r.Context(), r.URL.Query().Get("fresh") == "1")
	resp := map[string]interface{}{"ok": true, "options": options}
	if vmErr != "" {
		resp["vm_error"] = vmErr
	}
	writeJSON(w, resp)
}
