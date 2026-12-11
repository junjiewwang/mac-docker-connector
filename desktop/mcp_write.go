// Write tools. Each one reads its effect back before answering, so a caller
// is told whether the network really changed rather than that a file was.
package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type routeIn struct {
	CIDR   string `json:"cidr" jsonschema:"网段，如 172.18.0.0/16"`
	Expose bool   `json:"expose,omitempty" jsonschema:"是否同时对外发布端口；默认 false"`
	waitIn
}

func (in routeIn) canonical() (string, error) {
	cidr := normalizeCIDRString(in.CIDR)
	if cidr == "" {
		return "", fmt.Errorf("无效的 CIDR：%q", in.CIDR)
	}
	return cidr, nil
}

type removeRouteIn struct {
	CIDR string `json:"cidr" jsonschema:"要取消放行的网段"`
	confirmIn
	waitIn
}

func (t *mcpTools) allowRoute(ctx context.Context, _ *mcp.CallToolRequest, in routeIn) (*mcp.CallToolResult, effectOut, error) {
	out := effectOut{}
	cidr, err := in.canonical()
	if err != nil {
		return nil, out, err
	}
	out.Target = cidr
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	if existing := findRoute(cfg, cidr); existing != nil {
		if existing.Expose != in.Expose {
			return nil, out, fmt.Errorf("路由 %s 已存在（expose=%v）；要改 expose 请先 remove_route 再 allow_route", existing.Network, existing.Expose)
		}
		effective, detail, waited := t.awaitRoute(ctx, in.wait(), cidr)
		return nil, effectOut{Target: cidr, Changed: false, Effective: effective,
			Detail: "路由原本就在配置里，未做修改。" + detail, WaitedMs: waited}, nil
	}
	if err := t.d.call(ctx, "POST", "/api/config/route", map[string]any{"network": cidr, "expose": in.Expose}, nil); err != nil {
		return nil, out, err
	}
	effective, detail, waited := t.awaitRoute(ctx, in.wait(), cidr)
	out.Changed, out.Effective, out.Detail, out.WaitedMs = true, effective, detail, waited
	return nil, out, nil
}

func (t *mcpTools) removeRoute(ctx context.Context, _ *mcp.CallToolRequest, in removeRouteIn) (*mcp.CallToolResult, effectOut, error) {
	out := effectOut{}
	cidr := normalizeCIDRString(in.CIDR)
	if cidr == "" {
		return nil, out, fmt.Errorf("无效的 CIDR：%q", in.CIDR)
	}
	if !in.Confirm {
		return nil, out, errors.New("未确认：删除类操作必须显式传 confirm=true")
	}
	out.Target = cidr
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	if existing := findRoute(cfg, cidr); existing != nil {
		// The daemon matches the line as written, so the configured spelling goes back.
		if err := t.d.call(ctx, "DELETE", "/api/config/route", map[string]string{"network": existing.Network}, nil); err != nil {
			return nil, out, err
		}
		out.Changed = true
	}
	effective, detail, waited := t.awaitRouteGone(ctx, in.wait(), cidr)
	out.Effective, out.Detail, out.WaitedMs = effective, detail, waited
	return nil, out, nil
}

func findRoute(cfg ConfigJSON, cidr string) *RouteConfig {
	for i := range cfg.Routes {
		if normalizeCIDRString(cfg.Routes[i].Network) == cidr {
			return &cfg.Routes[i]
		}
	}
	return nil
}

// routeState reads both sides of one route: what the Mac's kernel has, and
// whether the VM lets the network through.
func (t *mcpTools) routeState(ctx context.Context, cidr string) (mac string, onVM bool, reachable bool, err error) {
	var st DashboardResponse
	if err = t.d.get(ctx, "/api/status", &st); err != nil {
		return "", false, false, err
	}
	for _, e := range st.Routes.Routes {
		if normalizeCIDRString(e.Network) == cidr {
			mac = string(e.Status)
		}
	}
	var dp *dataplaneView
	if dp, reachable = t.vmView(ctx); reachable {
		onVM = dp.hasPrefix(cidr)
	}
	return mac, onVM, reachable, nil
}

func describeRoute(mac string, onVM, reachable bool) string {
	macSide, vmSide := "Mac 内核里还没有这条路由", "VM 尚未生效"
	if meaning, ok := routeMeaning[mac]; ok {
		macSide = meaning
	}
	if !reachable {
		vmSide = "VM 不可达，VM 一侧未确认"
	} else if onVM {
		vmSide = "VM 已放行"
	}
	return macSide + "；" + vmSide
}

func (t *mcpTools) awaitRoute(ctx context.Context, wait time.Duration, cidr string) (bool, string, int64) {
	return awaitEffect(ctx, wait, func(ctx context.Context) (bool, string, error) {
		mac, onVM, reachable, err := t.routeState(ctx, cidr)
		if err != nil {
			return false, err.Error(), err
		}
		return mac == "ok" && onVM, describeRoute(mac, onVM, reachable), nil
	})
}

func (t *mcpTools) awaitRouteGone(ctx context.Context, wait time.Duration, cidr string) (bool, string, int64) {
	return awaitEffect(ctx, wait, func(ctx context.Context) (bool, string, error) {
		var cfg ConfigJSON
		if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
			return false, err.Error(), err
		}
		mac, onVM, reachable, err := t.routeState(ctx, cidr)
		if err != nil {
			return false, err.Error(), err
		}
		stillConfigured := findRoute(cfg, cidr) != nil
		vmSide := "VM 一侧已移除"
		if !reachable {
			vmSide = "VM 不可达，VM 一侧未确认"
		} else if onVM {
			vmSide = "VM 仍在放行"
		}
		detail := "配置里" + map[bool]string{true: "仍有", false: "已没有"}[stillConfigured] + "这条路由；" + vmSide
		return !stillConfigured && mac == "" && !onVM, detail, nil
	})
}

type pairIn struct {
	A string `json:"a" jsonschema:"第一个子网，如 172.18.0.0/16"`
	B string `json:"b" jsonschema:"第二个子网，如 172.19.0.0/16"`
	waitIn
}

// canonical is the pair in one spelling: masked, and in address order, so the
// same two networks are always written, and looked for, the same way.
func (in pairIn) canonical() (string, string, error) {
	a, b := normalizeCIDRString(in.A), normalizeCIDRString(in.B)
	if a == "" || b == "" {
		return "", "", fmt.Errorf("无效的 CIDR：%q 与 %q", in.A, in.B)
	}
	if a > b {
		a, b = b, a
	}
	return a, b, nil
}

type removePairIn struct {
	A string `json:"a" jsonschema:"第一个子网"`
	B string `json:"b" jsonschema:"第二个子网"`
	confirmIn
	waitIn
}

func (t *mcpTools) connectSubnets(ctx context.Context, _ *mcp.CallToolRequest, in pairIn) (*mcp.CallToolResult, effectOut, error) {
	out := effectOut{}
	a, b, err := in.canonical()
	if err != nil {
		return nil, out, err
	}
	out.Target = a + " ↔ " + b
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	if existing := findPair(cfg, a, b); existing != nil {
		if existing.Action != "connect" {
			return nil, out, fmt.Errorf("这两个子网当前配置的是断开（−）规则；本工具不改变它，请在配置文件里改")
		}
		effective, detail, waited := t.awaitPair(ctx, in.wait(), a, b)
		return nil, effectOut{Target: out.Target, Changed: false, Effective: effective,
			Detail: "互通规则原本就在配置里，未做修改。" + detail, WaitedMs: waited}, nil
	}
	if err := t.d.call(ctx, "POST", "/api/config/iptables", map[string]string{"subnet_a": a, "subnet_b": b}, nil); err != nil {
		return nil, out, err
	}
	effective, detail, waited := t.awaitPair(ctx, in.wait(), a, b)
	out.Changed, out.Effective, out.Detail, out.WaitedMs = true, effective, detail, waited
	return nil, out, nil
}

func (t *mcpTools) removeSubnetPair(ctx context.Context, _ *mcp.CallToolRequest, in removePairIn) (*mcp.CallToolResult, effectOut, error) {
	out := effectOut{}
	a, b, err := pairIn{A: in.A, B: in.B}.canonical()
	if err != nil {
		return nil, out, err
	}
	if !in.Confirm {
		return nil, out, errors.New("未确认：删除类操作必须显式传 confirm=true")
	}
	out.Target = a + " ↔ " + b
	var cfg ConfigJSON
	if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
		return nil, out, err
	}
	if existing := findPair(cfg, a, b); existing != nil {
		// The daemon matches the line as written, so the configured spelling goes back.
		if err := t.d.call(ctx, "DELETE", "/api/config/iptables", map[string]string{"subnet_a": existing.SubnetA, "subnet_b": existing.SubnetB}, nil); err != nil {
			return nil, out, err
		}
		out.Changed = true
	}
	effective, detail, waited := t.awaitPairGone(ctx, in.wait(), a, b)
	out.Effective, out.Detail, out.WaitedMs = effective, detail, waited
	return nil, out, nil
}

func findPair(cfg ConfigJSON, a, b string) *IptablesConfig {
	for i := range cfg.Iptables {
		p := cfg.Iptables[i]
		x, y := normalizeCIDRString(p.SubnetA), normalizeCIDRString(p.SubnetB)
		if (x == a && y == b) || (x == b && y == a) {
			return &p
		}
	}
	return nil
}

// pairState reads how the VM's gateway lists both directions of a subnet pair.
func (t *mcpTools) pairState(ctx context.Context, a, b string) (forward, backward *pairView, reachable bool, err error) {
	var dp *dataplaneView
	if dp, reachable = t.vmView(ctx); !reachable {
		return nil, nil, false, nil
	}
	if dp.Gateway == nil {
		return nil, nil, true, nil
	}
	for i := range dp.Gateway.Pairs {
		p := dp.Gateway.Pairs[i]
		switch {
		case normalizeCIDRString(p.From) == a && normalizeCIDRString(p.To) == b:
			forward = &dp.Gateway.Pairs[i]
		case normalizeCIDRString(p.From) == b && normalizeCIDRString(p.To) == a:
			backward = &dp.Gateway.Pairs[i]
		}
	}
	return forward, backward, true, nil
}

func pairDetail(forward, backward *pairView, reachable bool) string {
	if !reachable {
		return "VM 不可达，网关是否登记未确认"
	}
	side := func(p *pairView) string {
		if p == nil {
			return "未登记"
		}
		meaning, ok := pairMeaning[p.State]
		if !ok {
			meaning = p.State
		}
		return meaning
	}
	return "VM 网关两个方向：" + side(forward) + "；" + side(backward)
}

func (t *mcpTools) awaitPair(ctx context.Context, wait time.Duration, a, b string) (bool, string, int64) {
	return awaitEffect(ctx, wait, func(ctx context.Context) (bool, string, error) {
		forward, backward, reachable, err := t.pairState(ctx, a, b)
		if err != nil {
			return false, err.Error(), err
		}
		return forward != nil && backward != nil, pairDetail(forward, backward, reachable), nil
	})
}

func (t *mcpTools) awaitPairGone(ctx context.Context, wait time.Duration, a, b string) (bool, string, int64) {
	return awaitEffect(ctx, wait, func(ctx context.Context) (bool, string, error) {
		var cfg ConfigJSON
		if err := t.d.get(ctx, "/api/config", &cfg); err != nil {
			return false, err.Error(), err
		}
		forward, backward, reachable, err := t.pairState(ctx, a, b)
		if err != nil {
			return false, err.Error(), err
		}
		stillConfigured := findPair(cfg, a, b) != nil
		vmSide := "VM 网关一侧已移除"
		if !reachable {
			vmSide = "VM 不可达，VM 一侧未确认"
		} else if forward != nil || backward != nil {
			vmSide = "VM 网关仍在放行"
		}
		detail := "配置里" + map[bool]string{true: "仍有", false: "已没有"}[stillConfigured] + "这条规则；" + vmSide
		return !stillConfigured && forward == nil && backward == nil, detail, nil
	})
}

type reprobeOut struct {
	Pairs  []pairOut `json:"pairs" jsonschema:"复测后两个方向的当前状态"`
	Detail string    `json:"detail"`
}

func (t *mcpTools) reprobeSubnetPair(ctx context.Context, _ *mcp.CallToolRequest, in pairIn) (*mcp.CallToolResult, reprobeOut, error) {
	out := reprobeOut{}
	a, b, err := in.canonical()
	if err != nil {
		return nil, out, err
	}
	forward, backward, reachable, _ := t.pairState(ctx, a, b)
	if !reachable {
		return nil, out, errors.New("VM 不可达：确认 VM 端的 docker-connector 在运行后再复测")
	}
	if forward == nil || backward == nil {
		return nil, out, fmt.Errorf("VM 网关还没有登记 %s 与 %s：先用 connect_subnets 配置并等它生效", a, b)
	}
	// Each direction is retested on its own.
	for _, d := range [][2]string{{a, b}, {b, a}} {
		if err := t.d.call(ctx, "POST", "/api/vm/dataplane/gateway/reprobe", map[string]string{"from": d[0], "to": d[1]}, nil); err != nil {
			return nil, out, err
		}
	}
	forward, backward, reachable, _ = t.pairState(ctx, a, b)
	if forward != nil {
		out.Pairs = append(out.Pairs, pairViews([]pairView{*forward})...)
	}
	if backward != nil {
		out.Pairs = append(out.Pairs, pairViews([]pairView{*backward})...)
	}
	out.Detail = "已让两个方向的下一条件连接重新检验；状态要等真实流量来过才变，" + pairDetail(forward, backward, reachable)
	return nil, out, nil
}

type dnsIn struct {
	Suffix string `json:"suffix" jsonschema:"域名后缀，如 docker；传空字符串表示关闭容器名解析"`
	Port   int    `json:"port,omitempty" jsonschema:"解析服务端口（默认 53534）；关闭时忽略"`
	waitIn
}

type dnsOut struct {
	Suffix         string `json:"suffix"`
	Port           int    `json:"port"`
	Enabled        bool   `json:"enabled"`
	Listening      bool   `json:"listening" jsonschema:"解析服务是否已在监听"`
	ResolverPath   string `json:"resolver_path,omitempty" jsonschema:"macOS 解析器文件的路径"`
	ResolverExists bool   `json:"resolver_exists" jsonschema:"解析器文件是否已写入"`
	StartError     string `json:"start_error,omitempty"`
	Changed        bool   `json:"changed"`
	Effective      bool   `json:"effective" jsonschema:"服务状态是否已是想要的"`
	Detail         string `json:"detail"`
	WaitedMs       int64  `json:"waited_ms"`
}

func (t *mcpTools) setContainerDNS(ctx context.Context, _ *mcp.CallToolRequest, in dnsIn) (*mcp.CallToolResult, dnsOut, error) {
	out := dnsOut{}
	suffix := strings.ToLower(strings.Trim(strings.TrimSpace(in.Suffix), "."))
	want := suffix != ""
	port := in.Port
	if !want || port == 0 {
		port = defaultContainerDNSPort
	}
	var before containerDNSStatusResponse
	if err := t.d.get(ctx, "/api/container-dns/status", &before); err != nil {
		return nil, out, err
	}
	out.Changed = !(before.Enabled == want && before.Suffix == suffix)
	if out.Changed {
		body := map[string]any{"suffix": suffix}
		if want {
			body["port"] = port
		}
		if err := t.d.call(ctx, "PUT", "/api/config/container-dns", body, nil); err != nil {
			return nil, out, err
		}
	}
	effective, detail, waited := awaitEffect(ctx, in.wait(), func(ctx context.Context) (bool, string, error) {
		var now containerDNSStatusResponse
		if err := t.d.get(ctx, "/api/container-dns/status", &now); err != nil {
			return false, err.Error(), err
		}
		out.Suffix, out.Port, out.Enabled, out.Listening = now.Suffix, now.Port, now.Enabled, now.Listening
		out.ResolverPath, out.ResolverExists, out.StartError = now.ResolverPath, now.ResolverExists, now.StartError
		if want {
			if now.Enabled && now.Suffix == suffix && now.Listening {
				return true, "容器名解析已在监听，域名形如 <容器名>." + suffix, nil
			}
			why := "解析服务还没在监听"
			if now.StartError != "" {
				why = "解析服务启动失败：" + now.StartError
			}
			return false, why, nil
		}
		if !now.Enabled && !now.Listening {
			return true, "容器名解析已关闭", nil
		}
		return false, "解析服务还没停下", nil
	})
	out.Effective, out.Detail, out.WaitedMs = effective, detail, waited
	if !out.Changed {
		out.Detail = "配置原本就是这样，未做修改。" + detail
	}
	return nil, out, nil
}
