package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// The dashboard reads a snapshot of the listing the DNS service already keeps;
// it never asks the VM for a second copy.
type containersResponse struct {
	OK        bool            `json:"ok"`
	Source    string          `json:"source"`
	UpdatedAt string          `json:"updated_at,omitempty"`
	Stale     bool            `json:"stale"`
	Error     string          `json:"error,omitempty"`
	// StatusLabels names each status the daemon may report, so a reader does
	// not have to keep its own copy of what they mean.
	StatusLabels map[string]string `json:"status_labels"`
	Containers   []containerView  `json:"containers"`
}

func containerStatusLabels() map[string]string {
	return map[string]string{
		containerResolvable:       containerStatusLabel(containerResolvable),
		containerHostNetwork:      containerStatusLabel(containerHostNetwork),
		containerOutsideOfRouting: containerStatusLabel(containerOutsideOfRouting),
	}
}

func handleAPIContainers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rt := containerDNSRuntime.view()
	state := containerSnapshot()
	resp := containersResponse{
		Source:       "none",
		StatusLabels: containerStatusLabels(),
		Containers:   state.Views,
	}
	if resp.Containers == nil {
		resp.Containers = []containerView{}
	}
	if rt.Running {
		resp.Source = "container-dns"
	}
	if !state.LastSync.IsZero() {
		resp.UpdatedAt = state.LastSync.Format(time.RFC3339)
		resp.Stale = time.Since(state.LastSync) > 2*containerDNSSync
	}
	// The most specific reason comes first, so the empty state can explain it.
	switch {
	case rt.Configured == "":
		resp.Error = "容器名解析未启用：在配置中加入 container-dns docker"
	case rt.StartErr != "":
		resp.Error = "解析服务启动失败：" + rt.StartErr
	case !rt.TunnelConnected:
		resp.Error = "隧道未连接，容器清单暂时无法更新"
	case state.LastErr != "":
		resp.Error = state.LastErr
	case !state.Synced:
		resp.Error = "尚未取得容器清单"
	}
	resp.OK = rt.Running && state.Synced && resp.Error == ""
	writeJSON(w, resp)
}

type containerDNSStatusResponse struct {
	Enabled         bool   `json:"enabled"`
	Suffix          string `json:"suffix"`
	Port            int    `json:"port"`
	Listening       bool   `json:"listening"`
	ResolverPath    string `json:"resolver_path"`
	ResolverExists  bool   `json:"resolver_exists"`
	LastSync        string `json:"last_sync,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	StartError      string `json:"start_error,omitempty"`
	TunnelConnected bool   `json:"tunnel_connected"`
	NamesCount      int    `json:"names_count"`
}

func handleAPIContainerDNSStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rt := containerDNSRuntime.view()
	state := containerSnapshot()
	resp := containerDNSStatusResponse{
		Enabled:         rt.Configured != "",
		Suffix:          rt.Configured,
		Port:            rt.Port,
		Listening:       rt.Running,
		ResolverPath:    rt.ResolverPath,
		ResolverExists:  rt.ResolverExists,
		LastError:       state.LastErr,
		StartError:      rt.StartErr,
		TunnelConnected: rt.TunnelConnected,
		NamesCount:      state.Names,
	}
	if !state.LastSync.IsZero() {
		resp.LastSync = state.LastSync.Format(time.RFC3339)
	}
	writeJSON(w, resp)
}

// handleAPIConfigContainerDNS saves the two container-dns lines as one setting.
// The config watcher reloads them, which starts or stops the resolver.
func handleAPIConfigContainerDNS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Suffix string `json:"suffix"`
		Port   *int   `json:"port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "message": "无效的请求体"})
		return
	}
	suffix := req.Suffix
	if suffix != "" {
		domain, err := dnsDomain(suffix)
		if err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "message": err.Error()})
			return
		}
		suffix = domain
	}
	port := defaultContainerDNSPort
	if req.Port != nil && *req.Port != 0 {
		port = *req.Port
	}
	if _, err := dnsPort(strconv.Itoa(port)); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}

	_ = removeConfigLine(func(key, _ string) bool { return key == "container-dns" })
	_ = removeConfigLine(func(key, _ string) bool { return key == "container-dns-port" })
	if suffix == "" {
		writeJSON(w, map[string]interface{}{"ok": true, "message": "容器名解析已关闭，热加载将在 2 秒内生效"})
		return
	}
	if err := addConfigLine(fmt.Sprintf("container-dns %s\ncontainer-dns-port %d", suffix, port)); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "message": fmt.Sprintf("容器名解析 .%s 已保存，热加载将在 2 秒内生效", suffix)})
}
