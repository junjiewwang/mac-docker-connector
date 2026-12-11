// check_connectivity: one TCP connection from the Mac to a container, with the
// step it stopped at.
package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type probeIn struct {
	Target    string `json:"target" jsonschema:"容器名、service.project、域名（如 web.docker）或 IP 地址"`
	Port      int    `json:"port" jsonschema:"要测的 TCP 端口"`
	TimeoutMs int    `json:"timeout_ms,omitempty" jsonschema:"连接超时的毫秒数（100 到 10000，默认 2000）"`
}

type probeOut struct {
	Container string   `json:"container"`
	Address   string   `json:"address"`
	Domains   []string `json:"domains,omitempty" jsonschema:"该容器可解析的域名"`
	Port      int      `json:"port"`
	Reachable bool     `json:"reachable" jsonschema:"从 Mac 能否连上这个端口"`
	LatencyMs int64    `json:"latency_ms,omitempty" jsonschema:"连接耗时"`
	Stage     string   `json:"stage" jsonschema:"结论来自哪一步：resolve / route / connect"`
	Reason    string   `json:"reason"`
	Next      string   `json:"next,omitempty" jsonschema:"不通时的下一步"`
}

func (t *mcpTools) checkConnectivity(ctx context.Context, _ *mcp.CallToolRequest, in probeIn) (*mcp.CallToolResult, probeOut, error) {
	out := probeOut{Port: in.Port}
	if in.Port < 1 || in.Port > 65535 {
		return nil, out, fmt.Errorf("端口须在 1 到 65535 之间：%d", in.Port)
	}
	timeout := 2 * time.Second
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	if timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	var listed containersResponse
	if err := t.d.get(ctx, "/api/containers", &listed); err != nil {
		return nil, out, err
	}
	needle := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(in.Target), "."))
	views := listed.Containers
	// A name that is exactly one of the container's is the container; anything
	// less is only a hint, so partial matches come second and never pick one.
	c := findContainer(views, func(v containerView) bool { return containerHas(v, needle) })
	if c == nil {
		near := findContainers(views, func(v containerView) bool { return containerMatches(v, needle) })
		if len(near) > 0 {
			return nil, out, fmt.Errorf("没有名为 %q 的容器；相近的有：%s", in.Target, strings.Join(near, " "))
		}
		hint := "先用 list_containers 查看有哪些容器"
		if listed.Error != "" {
			hint += "（" + listed.Error + "）"
		}
		return nil, out, fmt.Errorf("没有名为 %q 的容器：%s", in.Target, hint)
	}
	out.Container, out.Address, out.Domains = c.Name, c.Address, c.Names
	out.Stage = "resolve"
	if c.Status != containerResolvable {
		out.Reason = listed.StatusLabels[c.Status]
		out.Next = adviceFor(c.Status)
		return nil, out, nil
	}
	out.Stage = "route"
	state, covers, err := t.macRouteFor(ctx, c.Address)
	if err != nil {
		return nil, out, err
	}
	switch {
	case !covers:
		out.Reason = "地址 " + c.Address + " 不在已放行的网段内，Mac 没有到它的路由"
		out.Next = "先 list_subnets 找到它所在的网段，allow_route 放行后再测"
		return nil, out, nil
	case state != "ok":
		out.Reason = "放行它的网段在 Mac 内核里的路由还没就绪（" + state + "）"
		out.Next = "等几秒让热加载完成；一直是 missing 就看 get_status 里 VM 是否可达"
		return nil, out, nil
	}
	out.Stage = "connect"
	target := net.JoinHostPort(c.Address, strconv.Itoa(in.Port))
	start := time.Now()
	conn, err := net.DialTimeout("tcp", target, timeout)
	out.LatencyMs = time.Since(start).Milliseconds()
	if err == nil {
		_ = conn.Close()
		out.Reachable = true
		out.Reason = "TCP 连接成功"
		return nil, out, nil
	}
	out.Reachable = false
	out.Reason = "TCP 连不上 " + target + "：" + err.Error()
	out.Next = "路由是通的：确认服务监听的是 0.0.0.0 而不是 127.0.0.1，且端口没被容器自己的防火墙拦"
	return nil, out, nil
}

// macRouteFor is the Mac's kernel route that carries an address: its state, and
// whether any configured route covers the address at all.
func (t *mcpTools) macRouteFor(ctx context.Context, address string) (state string, covers bool, err error) {
	var st DashboardResponse
	if err = t.d.get(ctx, "/api/status", &st); err != nil {
		return "", false, err
	}
	ip := net.ParseIP(address)
	if ip == nil {
		return "", false, fmt.Errorf("容器地址无法解析：%q", address)
	}
	state = "missing"
	for _, e := range st.Routes.Routes {
		_, network, perr := net.ParseCIDR(e.Network)
		if perr == nil && network.Contains(ip) {
			covers = true
			if e.Status == RouteOK {
				state = string(RouteOK)
			}
		}
	}
	return state, covers, nil
}
