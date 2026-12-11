package main

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A write reaches the network through a file watch (two seconds) and a sync to
// the VM, so its effect is read back rather than assumed.
const (
	defaultEffectWaitSeconds = 15
	defaultEffectWait        = defaultEffectWaitSeconds * time.Second
	maxEffectWait            = 60 * time.Second
	effectPollEvery          = 500 * time.Millisecond
)

// effectIn is the part every write takes: how long to wait for its effect.
type waitIn struct {
	// A pointer: left out means the default wait, where 0 means no waiting.
	WaitSec *int `json:"wait_sec,omitempty" jsonschema:"最多等多少秒确认生效（0 到 60；不传默认 15；传 0 表示写完只查一次不等待）"`
}

func (in waitIn) wait() time.Duration {
	secs := defaultEffectWaitSeconds
	if in.WaitSec != nil {
		secs = *in.WaitSec
	}
	if secs < 0 {
		secs = 0
	}
	if secs > int(maxEffectWait/time.Second) {
		secs = int(maxEffectWait / time.Second)
	}
	return time.Duration(secs) * time.Second
}

// effectOut says what a write did and whether it took. changed=false means the
// network was already in that state, so the call is safe to repeat.
type effectOut struct {
	Target    string `json:"target"`
	Changed   bool   `json:"changed" jsonschema:"这次调用是否真的改了配置；false 表示原本就是这样（幂等）"`
	Effective bool   `json:"effective" jsonschema:"是否已在 Mac 和 VM 两侧生效"`
	Detail    string `json:"detail" jsonschema:"两侧各自的生效情况与下一步建议"`
	WaitedMs  int64  `json:"waited_ms" jsonschema:"为确认生效等了多少毫秒"`
}

type confirmIn struct {
	Confirm bool `json:"confirm" jsonschema:"必须显式传 true 才会执行删除"`
}

// pairMeaning and routeMeaning say what a reported state means, in the words
// the dashboard uses for the same values.
var (
	pairMeaning = map[string]string{
		"untested":  "未检验：还没有真实连接来检验它，不等于不通",
		"dropped":   "内核丢弃该方向的连接 · 网关已应答，经网关互通",
		"forwarded": "内核自己转发 · 网关不介入",
		"rejected":  "内核拒绝 · 网关无效",
	}
	routeMeaning = map[string]string{
		"ok":       "Mac 内核路由已就绪",
		"missing":  "Mac 内核里还没有这条路由",
		"conflict": "Mac 内核里该网段路由到了别的接口",
		"wrong_gw": "Mac 内核里该网段路由的网关不对",
		"extra":    "Mac 内核里有这条路由，但配置里没有",
	}
)

type mcpTools struct{ d *daemon }

func addTools(server *mcp.Server, d *daemon) {
	t := &mcpTools{d: d}
	read := func() *mcp.ToolAnnotations { return &mcp.ToolAnnotations{ReadOnlyHint: true} }
	// Adds may be repeated: a network already in the wanted state is left alone.
	adds := func() *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: boolPtr(false)}
	}
	removes := func() *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: boolPtr(true)}
	}
	mcp.AddTool(server, &mcp.Tool{Name: "get_status", Description: "本机 docker-connector 的总览：数据面、VM 是否可达、隧道地址、已配置路由数、容器名解析后缀、子网互通网关与各网段对状态。排查前先调它。", Annotations: read()}, t.getStatus)
	mcp.AddTool(server, &mcp.Tool{Name: "list_routes", Description: "列出已放行的网段，以及每条在 Mac 内核路由和 VM 放行前缀里是否真的生效。", Annotations: read()}, t.listRoutes)
	mcp.AddTool(server, &mcp.Tool{Name: "list_subnets", Description: "列出可选的候选网段及来源（网关已打开 / 网关可达 / VM Docker 网桥 / 已生效放行网段 / 当前规则），并标注是否已放行。选 allow_route 的参数前先调它。", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.listSubnets)
	mcp.AddTool(server, &mcp.Tool{Name: "list_containers", Description: "列出运行中的容器：地址和可解析域名（<容器名>.<后缀>、<service>.<project>.<后缀>），以及从 Mac 能否访问。用 query 过滤，不要无过滤地全量读取。", Annotations: read()}, t.listContainers)
	mcp.AddTool(server, &mcp.Tool{Name: "allow_route", Description: "放行一个网段，让 Mac 能访问该网段里的容器。已放行则不做修改。返回前会等热加载并报告是否生效。", Annotations: adds()}, t.allowRoute)
	mcp.AddTool(server, &mcp.Tool{Name: "remove_route", Description: "取消放行一个网段（必须传 confirm=true）。", Annotations: removes()}, t.removeRoute)
	mcp.AddTool(server, &mcp.Tool{Name: "connect_subnets", Description: "让两个子网里的容器双向互通。已配置则不做修改。返回前会等 VM 登记并报告两侧状态。", Annotations: adds()}, t.connectSubnets)
	mcp.AddTool(server, &mcp.Tool{Name: "remove_subnet_pair", Description: "删除两个子网的互通规则（必须传 confirm=true）。", Annotations: removes()}, t.removeSubnetPair)
	mcp.AddTool(server, &mcp.Tool{Name: "reprobe_subnet_pair", Description: "让网关对一个子网对的两个方向重新检验内核的处理，下一条连接生效。", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.reprobeSubnetPair)
	mcp.AddTool(server, &mcp.Tool{Name: "set_container_dns", Description: "开启或关闭容器名解析。后缀传空字符串表示关闭。返回前会等解析服务监听并报告。", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}}, t.setContainerDNS)
	mcp.AddTool(server, &mcp.Tool{Name: "check_connectivity", Description: "从 Mac 连一个容器的指定 TCP 端口，验证是否真的通；不通时指出断在哪一步（域名 / 路由放行 / 连接）并给出下一步。", Annotations: read()}, t.checkConnectivity)
}

func boolPtr(v bool) *bool { return &v }

func containerMatches(c containerView, needle string) bool {
	fields := append([]string{c.Name, c.Service, c.Project, c.Address}, c.Addresses...)
	fields = append(fields, c.Names...)
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), needle) {
			return true
		}
	}
	return false
}

func adviceFor(status string) string {
	switch status {
	case containerOutsideOfRouting:
		return "Mac 访问不到：用 allow_route 放行它所在的网段，再用 check_connectivity 验证"
	case containerHostNetwork:
		return "它用 host 网络且没有地址，Mac 无法按地址访问"
	}
	return ""
}

// containerHas says whether the needle is one of the container's own names or
// addresses, exactly.
func containerHas(c containerView, needle string) bool {
	return slices.ContainsFunc(append([]string{c.Name, c.Service + "." + c.Project, c.Address}, c.Addresses...),
		func(f string) bool { return strings.ToLower(f) == needle }) ||
		slices.ContainsFunc(c.Names, func(f string) bool { return strings.TrimSuffix(strings.ToLower(f), ".") == needle })
}

func findContainer(views []containerView, keep func(containerView) bool) *containerView {
	for i := range views {
		if keep(views[i]) {
			return &views[i]
		}
	}
	return nil
}

// findContainers names the containers that match, most five of them.
func findContainers(views []containerView, keep func(containerView) bool) []string {
	var names []string
	for _, v := range views {
		if keep(v) && len(names) < 5 {
			names = append(names, v.Name)
		}
	}
	return names
}

// vmView is the VM's dataplane report, or reachable=false when the VM cannot
// be asked; a report is never fabricated in its place.
func (t *mcpTools) vmView(ctx context.Context) (*dataplaneView, bool) {
	var vm struct {
		Reachable bool `json:"vm_reachable"`
	}
	if err := t.d.get(ctx, "/api/vm/status", &vm); err != nil || !vm.Reachable {
		return nil, false
	}
	var dp dataplaneView
	if err := t.d.get(ctx, "/api/vm/dataplane/status", &dp); err != nil {
		return nil, false
	}
	return &dp, true
}

func (dp *dataplaneView) hasPrefix(cidr string) bool {
	for _, d := range dp.Destinations {
		if normalizeCIDRString(d) == cidr {
			return true
		}
	}
	return false
}

// awaitEffect polls check until it reports effective or the wait is over.
func awaitEffect(ctx context.Context, wait time.Duration, check func(context.Context) (bool, string, error)) (bool, string, int64) {
	start := time.Now()
	for {
		effective, detail, _ := check(ctx)
		if effective || !time.Now().Before(start.Add(wait)) || ctx.Err() != nil {
			return effective, detail, time.Since(start).Milliseconds()
		}
		select {
		case <-ctx.Done():
		case <-time.After(effectPollEvery):
		}
	}
}
