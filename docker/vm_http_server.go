package main

import (
	"context"
	"desktop-connector/internal/dataplane"
	"desktop-connector/internal/dockerapi"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// DataPlaneSource reports what the data plane does: for /api/dataplane/status.
type DataPlaneSource interface {
	Stats() dataplane.StatsView
}

// GatewaySource is the bridge gateway, for the data plane's status and its
// retest of a network pair.
type GatewaySource interface {
	View() dataplane.GatewayView
	Retest(from, to netip.Prefix) (dataplane.PairView, bool)
}

// ContainerLister gives the running containers, as the host resolves names by.
type ContainerLister interface {
	Containers(ctx context.Context) ([]dockerapi.Container, error)
}

// VMHTTPServer VM 端内嵌 HTTP 服务
// 绑定 local IP:2522，仅通过 TUN 隧道内网可达
type VMHTTPServer struct {
	linkMgr    *LinkManager
	reconciler *AutoReconciler
	localIP    string
	port       int
	server     *http.Server
	// dataPlane is the data plane's name and, when it has one, its counters.
	dataPlane string
	stats     DataPlaneSource
	// containers lists the running containers, when the daemon's socket is
	// mounted into the connector; nil, and names cannot be resolved.
	containers ContainerLister
	// gateway is the netstack data plane's bridge gateway, where there is one.
	gateway GatewaySource

	// SSE 客户端管理
	sseMu    sync.Mutex
	sseChans []chan []byte
}

// NewVMHTTPServer 创建 VM HTTP 服务
// dataPlane names the data plane; stats, containers and gateway may be nil.
func NewVMHTTPServer(linkMgr *LinkManager, reconciler *AutoReconciler, localIP string, port int, dataPlane string, stats DataPlaneSource, containers ContainerLister, gateway GatewaySource) *VMHTTPServer {
	// A nil gateway may come as a typed nil pointer, which in an interface is
	// not nil: it is taken as the nil it means.
	if g, ok := gateway.(*dataplane.Gateway); ok && g == nil {
		gateway = nil
	}
	return &VMHTTPServer{
		linkMgr:    linkMgr,
		reconciler: reconciler,
		localIP:    localIP,
		port:       port,
		dataPlane:  dataPlane,
		stats:      stats,
		containers: containers,
		gateway:    gateway,
	}
}

// Start 启动 HTTP 服务（非阻塞，在 goroutine 中运行）
func (s *VMHTTPServer) Start() error {
	mux := http.NewServeMux()

	// API 路由注册
	mux.HandleFunc("/api/links", s.handleLinks)
	mux.HandleFunc("/api/links/stream", s.handleLinksStream)
	mux.HandleFunc("/api/apply", s.handleApply)
	mux.HandleFunc("/api/revert", s.handleRevert)
	mux.HandleFunc("/api/network/info", s.handleNetworkInfo)
	mux.HandleFunc("/api/docker/subnets", s.handleDockerSubnets)
	mux.HandleFunc("/api/docker/containers", s.handleDockerContainers)
	mux.HandleFunc("/api/desired-state", s.handleDesiredState)
	mux.HandleFunc("/api/reconcile/status", s.handleReconcileStatus)
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/dataplane/status", s.handleDataplaneStatus)
	mux.HandleFunc("/api/dataplane/gateway/reprobe", s.handleGatewayReprobe)

	listenAddr := fmt.Sprintf("%s:%d", s.localIP, s.port)
	s.server = &http.Server{
		Addr:         listenAddr,
		Handler:      s.corsMiddleware(mux),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 0, // SSE 需要长连接，不设写超时
		IdleTimeout:  120 * time.Second,
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("无法监听 %s: %v", listenAddr, err)
	}

	go func() {
		fmt.Printf("[VM-HTTP] ✅ HTTP API 已启动: http://%s\n", listenAddr)
		if err := s.server.Serve(ln); err != nil && err != http.ErrServerClosed {
			fmt.Printf("[VM-HTTP] ❌ HTTP 服务异常: %v\n", err)
		}
	}()

	// 启动 SSE 广播循环
	go s.sseBroadcastLoop()

	return nil
}

// corsMiddleware 跨域中间件（Dashboard 反向代理可能需要）
func (s *VMHTTPServer) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ==================== API 处理函数 ====================

// handleHealth 健康检查端点
func (s *VMHTTPServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":    "ok",
		"version":   "2.3",
		"mode":      "service",
		"dataplane": s.dataPlane,
		"time":      time.Now().Format(time.RFC3339),
	})
}

// handleDataplaneStatus 数据面的计数
// GET /api/dataplane/status
func (s *VMHTTPServer) handleDataplaneStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 GET 方法")
		return
	}
	if s.stats == nil {
		s.writeError(w, http.StatusNotFound, "该数据面没有计数")
		return
	}
	payload := map[string]interface{}{
		"dataplane": s.dataPlane,
		"stats":     s.stats.Stats(),
		"time":      time.Now().Format(time.RFC3339),
	}
	if stack, ok := s.stats.(interface {
		Destinations() *dataplane.Destinations
		EchoOff() string
		EchoSocket() string
	}); ok {
		payload["destinations"] = stack.Destinations().Prefixes()
		if why := stack.EchoOff(); why != "" {
			payload["echo_relay_off"] = why
		}
		if kind := stack.EchoSocket(); kind != "" {
			payload["echo_socket"] = kind
		}
	}
	if s.gateway != nil {
		payload["gateway"] = s.gateway.View()
	}
	s.writeJSON(w, http.StatusOK, payload)
}

// handleGatewayReprobe 让某个网段对（不给则全部）的下一条连接重新检验内核的处理
// POST /api/dataplane/gateway/reprobe {"from":"172.17.0.0/16","to":"172.19.0.0/16"}
func (s *VMHTTPServer) handleGatewayReprobe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 POST 方法")
		return
	}
	if s.gateway == nil {
		s.writeError(w, http.StatusNotFound, "该数据面没有网桥网关")
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			s.writeError(w, http.StatusBadRequest, "请求体不是合法的 JSON")
			return
		}
	}
	var pairs []dataplane.PairView
	if req.From == "" && req.To == "" {
		for _, pair := range s.gateway.View().Pairs {
			if view, ok := s.gateway.Retest(netip.MustParsePrefix(pair.From), netip.MustParsePrefix(pair.To)); ok {
				pairs = append(pairs, view)
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pairs": pairs})
		return
	}
	from, fromErr := netip.ParsePrefix(req.From)
	to, toErr := netip.ParsePrefix(req.To)
	if fromErr != nil || toErr != nil || !from.Addr().Is4() || !to.Addr().Is4() {
		s.writeError(w, http.StatusBadRequest, "from 和 to 都要是 IPv4 网段")
		return
	}
	view, ok := s.gateway.Retest(from, to)
	if !ok {
		s.writeError(w, http.StatusNotFound, "这一对网段不在策略里")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pairs": []dataplane.PairView{view}})
}

// containerView is a container of the listing, with the one address the host
// resolves its names to.
type containerView struct {
	dockerapi.Container
	Address string `json:"address"`
}

// handleDockerContainers 运行中的容器：名字、Compose 服务名和项目名、各网络的地址，
// 以及 address：宿主机把它的名字解析到的那个地址。
// GET /api/docker/containers
// 清单取不到时 ok 为 false 并带 error，containers 是最后一次成功的清单。
func (s *VMHTTPServer) handleDockerContainers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 GET 方法")
		return
	}
	containers := []containerView{}
	payload := map[string]interface{}{
		"time": time.Now().Format(time.RFC3339),
	}
	if s.containers == nil {
		payload["ok"] = false
		payload["error"] = "连接器没有配置 -docker-socket，容器名无从得知"
	} else {
		list, err := s.containers.Containers(r.Context())
		routed := s.routedNetworks()
		for _, c := range list {
			containers = append(containers, containerView{Container: c, Address: addressFor(c.Addresses, routed)})
		}
		payload["ok"] = err == nil
		if err != nil {
			payload["error"] = err.Error()
		}
	}
	payload["containers"] = containers
	s.writeJSON(w, http.StatusOK, payload)
}

// routedNetworks are the networks the host had routed: an address in one of
// them is the one to resolve a name to, of the several a container may have.
func (s *VMHTTPServer) routedNetworks() []*net.IPNet {
	if s.reconciler == nil {
		return nil
	}
	var routed []*net.IPNet
	for _, route := range s.reconciler.DesiredState().Routes {
		if _, network, err := net.ParseCIDR(route.Network); err == nil && network.IP.To4() != nil {
			routed = append(routed, network)
		}
	}
	return routed
}

// addressFor picks the first address in a routed network, or, outside them
// all, the first one; "" for a container that has none.
func addressFor(addresses []string, routed []*net.IPNet) string {
	if len(addresses) == 0 {
		return ""
	}
	for _, addr := range addresses {
		ip := net.ParseIP(addr)
		for _, network := range routed {
			if network.Contains(ip) {
				return addr
			}
		}
	}
	return addresses[0]
}

// handleLinks 获取所有链路状态
// GET /api/links
func (s *VMHTTPServer) handleLinks(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 GET 方法")
		return
	}

	statuses := s.linkMgr.StatusAll()
	if s.reconciler != nil {
		s.reconciler.AnnotateDesired(statuses)
	}
	s.writeJSON(w, http.StatusOK, map[string]interface{}{
		"links": statuses,
		"names": s.linkMgr.AllLinkNames(),
		"time":  time.Now().Format(time.RFC3339),
	})
}

// linkActionRequest apply/revert 请求体
type linkActionRequest struct {
	Link string `json:"link"` // 链路名称，如 "internet" 或 "host-k8s.service"
}

// handleApply 在单控制面模式下不再直接写 VM 规则
// POST /api/apply {"link":"internet"}
func (s *VMHTTPServer) handleApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 POST 方法")
		return
	}
	s.writeJSON(w, http.StatusConflict, map[string]interface{}{
		"ok":      false,
		"message": "单控制面模式已启用，请通过 Desktop 配置或 /api/desired-state 更新链路期望状态",
	})
}

// handleRevert 在单控制面模式下不再直接删除 VM 规则
// POST /api/revert {"link":"internet"}
func (s *VMHTTPServer) handleRevert(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 POST 方法")
		return
	}
	s.writeJSON(w, http.StatusConflict, map[string]interface{}{
		"ok":      false,
		"message": "单控制面模式已启用，请通过 Desktop 配置或 /api/desired-state 移除链路期望状态",
	})
}

// handleNetworkInfo 获取网络信息
// GET /api/network/info
func (s *VMHTTPServer) handleNetworkInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 GET 方法")
		return
	}

	bridges := s.linkMgr.Bridges()
	mkInfo := s.linkMgr.MinikubeInfo()
	physIf := s.linkMgr.PhysicalInterface()
	tun0Exists := s.linkMgr.network.InterfaceExists("tun0")

	s.writeJSON(w, http.StatusOK, map[string]interface{}{
		"physical_interface": physIf,
		"tun0_exists":        tun0Exists,
		"bridges":            bridges,
		"minikube":           mkInfo,
		"time":               time.Now().Format(time.RFC3339),
	})
}

// handleDockerSubnets 返回所有 Docker bridge 网络的子网列表
// GET /api/docker/subnets
// 供 Desktop 端自动发现 Docker 子网使用
func (s *VMHTTPServer) handleDockerSubnets(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		s.writeError(w, http.StatusMethodNotAllowed, "仅支持 GET 方法")
		return
	}

	bridges := s.linkMgr.Bridges()

	// 转换为 Desktop 端兼容的格式
	type SubnetInfo struct {
		Network string `json:"network"` // 子网 CIDR
		Name    string `json:"name"`    // Docker 网络名称/网桥名称
		Driver  string `json:"driver"`  // 驱动类型
	}

	var subnets []SubnetInfo
	for _, b := range bridges {
		// 验证子网 CIDR 合法性，过滤异常数据
		_, ipNet, err := net.ParseCIDR(b.Subnet)
		if err != nil {
			if debug {
				fmt.Printf("[VM-HTTP] 跳过非法 CIDR: %s (%s)\n", b.Subnet, b.Name)
			}
			continue
		}
		subnets = append(subnets, SubnetInfo{
			Network: ipNet.String(), // 使用标准化后的 CIDR 格式
			Name:    b.Name,
			Driver:  "bridge",
		})
	}

	s.writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":      true,
		"subnets": subnets,
	})
}

// ==================== SSE 实时推送 ====================

// handleLinksStream SSE 实时推送链路状态
// GET /api/links/stream
func (s *VMHTTPServer) handleLinksStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeError(w, http.StatusInternalServerError, "Streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	// 注册 SSE 客户端通道
	ch := make(chan []byte, 8)
	s.sseMu.Lock()
	s.sseChans = append(s.sseChans, ch)
	s.sseMu.Unlock()

	// 客户端断开时清理
	defer func() {
		s.sseMu.Lock()
		for i, c := range s.sseChans {
			if c == ch {
				s.sseChans = append(s.sseChans[:i], s.sseChans[i+1:]...)
				break
			}
		}
		s.sseMu.Unlock()
		close(ch)
	}()

	// 立即发送一次当前状态
	s.sendSSEStatus(w, flusher)

	// 监听推送通道和客户端断开
	notify := r.Context().Done()
	for {
		select {
		case <-notify:
			fmt.Println("[VM-HTTP] SSE 客户端已断开")
			return
		case data, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// sendSSEStatus 发送一次完整的链路状态到 SSE 流
func (s *VMHTTPServer) sendSSEStatus(w http.ResponseWriter, flusher http.Flusher) {
	statuses := s.linkMgr.StatusAll()
	if s.reconciler != nil {
		s.reconciler.AnnotateDesired(statuses)
	}
	payload := map[string]interface{}{
		"links": statuses,
		"time":  time.Now().Format(time.RFC3339),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", data)
	flusher.Flush()
}

// sseBroadcastLoop 定时广播链路状态（每 10s）
func (s *VMHTTPServer) sseBroadcastLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		s.sseMu.Lock()
		clientCount := len(s.sseChans)
		s.sseMu.Unlock()

		if clientCount == 0 {
			continue // 无客户端，跳过
		}

		statuses := s.linkMgr.StatusAll()
		if s.reconciler != nil {
			s.reconciler.AnnotateDesired(statuses)
		}
		payload := map[string]interface{}{
			"links": statuses,
			"time":  time.Now().Format(time.RFC3339),
		}
		data, err := json.Marshal(payload)
		if err != nil {
			continue
		}

		s.broadcastSSE(data)
	}
}

// notifySSEClients 通知所有 SSE 客户端（apply/revert 后调用）
func (s *VMHTTPServer) notifySSEClients() {
	s.sseMu.Lock()
	clientCount := len(s.sseChans)
	s.sseMu.Unlock()

	if clientCount == 0 {
		return
	}

	statuses := s.linkMgr.StatusAll()
	if s.reconciler != nil {
		s.reconciler.AnnotateDesired(statuses)
	}
	payload := map[string]interface{}{
		"links": statuses,
		"time":  time.Now().Format(time.RFC3339),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}

	s.broadcastSSE(data)
}

// broadcastSSE 向所有 SSE 客户端广播数据
func (s *VMHTTPServer) broadcastSSE(data []byte) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()

	// 使用非阻塞写入，避免慢客户端阻塞广播
	var activeChs []chan []byte
	for _, ch := range s.sseChans {
		select {
		case ch <- data:
			activeChs = append(activeChs, ch)
		default:
			// 通道已满，客户端可能已断开，跳过
			if debug {
				fmt.Println("[VM-HTTP] SSE 客户端通道已满，跳过")
			}
			activeChs = append(activeChs, ch)
		}
	}
	s.sseChans = activeChs
}

// ==================== 工具方法 ====================

// writeJSON 写入 JSON 响应
func (s *VMHTTPServer) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(data)
}

// writeError 写入错误响应
func (s *VMHTTPServer) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]interface{}{
		"error":   true,
		"message": message,
	})
}
