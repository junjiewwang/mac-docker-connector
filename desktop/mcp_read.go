// Read-only tools: every one of them answers from what the daemon reports.
package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type statusOut struct {
	Dataplane             string    `json:"dataplane" jsonschema:"VM 报告的数据面名；unknown 表示取不到"`
	VMReachable           *bool     `json:"vm_reachable" jsonschema:"VM 的 HTTP API 是否可达；null 表示取不到"`
	TunnelLocalIP         string    `json:"tunnel_local_ip,omitempty" jsonschema:"Mac 在隧道里的地址"`
	PeerIP                string    `json:"peer_ip,omitempty" jsonschema:"隧道对端（VM）的地址"`
	TUNInterface          string    `json:"tun_interface,omitempty" jsonschema:"Mac 上的隧道接口"`
	ConfiguredRoutes      int       `json:"configured_routes" jsonschema:"配置里放行的网段数"`
	MacMissingRoutes      int       `json:"mac_missing_routes" jsonschema:"配置了但 Mac 内核路由还没就绪的条数"`
	MacExtraRoutes        int       `json:"mac_extra_routes" jsonschema:"Mac 内核里有、但配置里没有的路由条数；隧道自己的地址算在内，通常无害"`
	VMRoutePrefixes       int       `json:"vm_route_prefixes" jsonschema:"VM 里实际放行的前缀数"`
	ContainerDNSSuffix    string    `json:"container_dns_suffix" jsonschema:"容器名解析的后缀；空表示未启用"`
	ContainerDNSPort      int       `json:"container_dns_port" jsonschema:"容器名解析服务的端口"`
	ContainerDNSListening bool      `json:"container_dns_listening" jsonschema:"容器名解析服务是否在监听"`
	GatewayRunning        *bool     `json:"gateway_running" jsonschema:"子网互通网关是否在运行；null 表示没有网关"`
	SubnetPairs           []pairOut `json:"subnet_pairs" jsonschema:"VM 已登记的网段对及其两个方向的状态"`
}

type pairOut struct {
	From    string `json:"from" jsonschema:"源网段"`
	To      string `json:"to" jsonschema:"目的网段"`
	State   string `json:"state" jsonschema:"untested / dropped / forwarded / rejected"`
	Meaning string `json:"meaning" jsonschema:"状态的中文含义"`
	Testing bool   `json:"testing" jsonschema:"是否正在检验中"`
}

func (t *mcpTools) getStatus(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, statusOut, error) {
	out := statusOut{}
	// What is configured is counted from the config: the Mac's route list has
	// the tunnel's own address in it, which nobody put there.
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	out.ConfiguredRoutes = len(cfg.Routes)
	var st DashboardResponse
	if err := t.d.get(ctx, "/api/status", &st); err != nil {
		return nil, out, err
	}
	out.TunnelLocalIP, out.PeerIP = st.Connector.LocalIP, st.Connector.PeerIP
	out.TUNInterface = st.Routes.TUNInterface
	out.MacMissingRoutes = st.Routes.Summary.Missing
	out.MacExtraRoutes = st.Routes.Summary.Extra

	var dns containerDNSStatusResponse
	if err := t.d.get(ctx, "/api/container-dns/status", &dns); err != nil {
		return nil, out, err
	}
	out.ContainerDNSSuffix, out.ContainerDNSPort, out.ContainerDNSListening = dns.Suffix, dns.Port, dns.Listening

	dp, reachable := t.vmView(ctx)
	if !reachable {
		return nil, out, nil
	}
	out.VMReachable = boolPtr(true)
	out.Dataplane, out.VMRoutePrefixes = dp.Dataplane, len(dp.Destinations)
	if dp.Gateway != nil {
		out.GatewayRunning = boolPtr(dp.Gateway.Running)
		out.SubnetPairs = pairViews(dp.Gateway.Pairs)
	}
	return nil, out, nil
}

func pairViews(pairs []pairView) []pairOut {
	out := make([]pairOut, 0, len(pairs))
	for _, p := range pairs {
		meaning, known := pairMeaning[p.State]
		if !known {
			meaning = p.State
		}
		out = append(out, pairOut{From: p.From, To: p.To, State: p.State, Meaning: meaning, Testing: p.Testing})
	}
	return out
}

type routeOut struct {
	Network string `json:"network" jsonschema:"网段"`
	Expose  bool   `json:"expose" jsonschema:"是否对外发布端口"`
	Mac     string `json:"mac" jsonschema:"Mac 内核路由：ok / missing / conflict / wrong_gw / extra / unknown"`
	VM      string `json:"vm" jsonschema:"VM 是否放行：effective / pending / unknown"`
}

type routesOut struct {
	VMReachable bool       `json:"vm_reachable" jsonschema:"VM 是否可达；false 时 vm 一列都是 unknown"`
	Routes      []routeOut `json:"routes"`
	Summary     string     `json:"summary"`
}

func (t *mcpTools) listRoutes(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, routesOut, error) {
	out := routesOut{}
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	var st DashboardResponse
	if err := t.d.get(ctx, "/api/status", &st); err != nil {
		return nil, out, err
	}
	dp, reachable := t.vmView(ctx)
	out.VMReachable = reachable
	mac := map[string]string{}
	for _, e := range st.Routes.Routes {
		mac[normalizeCIDRString(e.Network)] = string(e.Status)
	}
	out.Routes = make([]routeOut, 0, len(cfg.Routes))
	ready, effective := 0, 0
	for _, r := range cfg.Routes {
		cidr := normalizeCIDRString(r.Network)
		macState, onMac := mac[cidr]
		if !onMac {
			macState = "unknown"
		}
		vmState := "unknown"
		if reachable && dp.hasPrefix(cidr) {
			vmState = "effective"
			effective++
		} else if reachable {
			vmState = "pending"
		}
		if macState == "ok" {
			ready++
		}
		out.Routes = append(out.Routes, routeOut{Network: cidr, Expose: r.Expose, Mac: macState, VM: vmState})
	}
	out.Summary = fmt.Sprintf("配置 %d 条 · Mac 内核路由就绪 %d 条 · VM 已放行 %d 条", len(out.Routes), ready, effective)
	return nil, out, nil
}

type subnetsIn struct {
	Refresh bool `json:"refresh,omitempty" jsonschema:"先让 VM 重新发现 Docker 网络，再返回候选"`
}

type subnetOut struct {
	CIDR   string `json:"cidr" jsonschema:"网段"`
	Source string `json:"source" jsonschema:"守护进程是从哪知道这个网段的"`
	Label  string `json:"label,omitempty" jsonschema:"来源的名字，如网桥名或 Docker 网络名"`
	Routed bool   `json:"routed" jsonschema:"是否已放行（已配置 route）；false 的才需要 allow_route"`
}

type subnetsOut struct {
	Subnets []subnetOut `json:"subnets"`
	VMError string      `json:"vm_error,omitempty" jsonschema:"VM 暂时取不到时沿用上一份候选的原因"`
}

func (t *mcpTools) listSubnets(ctx context.Context, _ *mcp.CallToolRequest, in subnetsIn) (*mcp.CallToolResult, subnetsOut, error) {
	out := subnetsOut{}
	if in.Refresh {
		var found struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		}
		if err := t.d.get(ctx, "/api/config/discover", &found); err != nil {
			return nil, out, err
		}
		if !found.OK {
			return nil, out, fmt.Errorf("发现 Docker 子网失败：%s", found.Message)
		}
	}
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	var listed struct {
		Options []subnetOption `json:"options"`
		VMError string         `json:"vm_error"`
	}
	if err := t.d.get(ctx, "/api/subnets?fresh=1", &listed); err != nil {
		return nil, out, err
	}
	routed := map[string]bool{}
	for _, r := range cfg.Routes {
		routed[normalizeCIDRString(r.Network)] = true
	}
	for _, o := range listed.Options {
		out.Subnets = append(out.Subnets, subnetOut{CIDR: o.CIDR, Source: o.Source, Label: o.Label, Routed: routed[o.CIDR]})
	}
	out.VMError = listed.VMError
	return nil, out, nil
}

type containersIn struct {
	Query string `json:"query,omitempty" jsonschema:"按容器名、service、project、地址或域名过滤，不区分大小写"`
	Limit int    `json:"limit,omitempty" jsonschema:"最多返回多少条（1 到 200，默认 50）"`
}

type containerOut struct {
	Name        string   `json:"name"`
	Service     string   `json:"service,omitempty" jsonschema:"Compose 服务名"`
	Project     string   `json:"project,omitempty" jsonschema:"Compose 项目名"`
	Address     string   `json:"address" jsonschema:"Mac 解析其域名时用的地址"`
	Addresses   []string `json:"addresses,omitempty" jsonschema:"它在各网络里的全部地址"`
	Domains     []string `json:"domains" jsonschema:"Mac 上可解析的域名"`
	Status      string   `json:"status" jsonschema:"resolvable / host-network-no-address / not-in-routed-network"`
	StatusLabel string   `json:"status_label" jsonschema:"状态的中文含义"`
	Advice      string   `json:"advice,omitempty" jsonschema:"Mac 访问不到时的下一步"`
}

type containersOut struct {
	Source     string         `json:"source" jsonschema:"清单来源；none 表示容器名解析没在运行，拿不到清单"`
	UpdatedAt  string         `json:"updated_at,omitempty"`
	Stale      bool           `json:"stale" jsonschema:"清单是否已过期（超过 20 秒没更新）"`
	Error      string         `json:"error,omitempty" jsonschema:"清单本身的问题"`
	Total      int            `json:"total" jsonschema:"过滤后匹配的容器数"`
	Shown      int            `json:"shown" jsonschema:"本次返回的条数"`
	Containers []containerOut `json:"containers"`
}

func (t *mcpTools) listContainers(ctx context.Context, _ *mcp.CallToolRequest, in containersIn) (*mcp.CallToolResult, containersOut, error) {
	out := containersOut{}
	var listed containersResponse
	if err := t.d.get(ctx, "/api/containers", &listed); err != nil {
		return nil, out, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	needle := strings.ToLower(strings.TrimSpace(in.Query))
	out.Source, out.UpdatedAt, out.Stale, out.Error = listed.Source, listed.UpdatedAt, listed.Stale, listed.Error
	for _, c := range listed.Containers {
		if needle != "" && !containerMatches(c, needle) {
			continue
		}
		out.Total++
		if out.Shown >= limit {
			continue
		}
		item := containerOut{
			Name: c.Name, Service: c.Service, Project: c.Project,
			Address: c.Address, Addresses: c.Addresses, Domains: c.Names,
			Status: c.Status, StatusLabel: listed.StatusLabels[c.Status],
		}
		if item.StatusLabel == "" {
			item.StatusLabel = c.Status
		}
		if c.Status != containerResolvable {
			item.Advice = adviceFor(c.Status)
		}
		out.Containers = append(out.Containers, item)
		out.Shown++
	}
	return nil, out, nil
}
