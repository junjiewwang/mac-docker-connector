package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	desiredStateSyncMu       sync.Mutex
	lastDesiredStateSyncTime time.Time
)

const desiredStateSyncInterval = 30 * time.Second

type DesiredRoute struct {
	Network string `json:"network"`
	Expose  bool   `json:"expose,omitempty"`
}

type DesiredIptablesPair struct {
	SubnetA string `json:"subnet_a"`
	SubnetB string `json:"subnet_b"`
	Connect bool   `json:"connect"`
}

type DesiredNetworkState struct {
	Routes        []DesiredRoute        `json:"routes"`
	IptablesPairs []DesiredIptablesPair `json:"iptables_pairs"`
	GeneratedAt   string                `json:"generated_at"`
	Source        string                `json:"source,omitempty"`
}

func normalizeCIDRString(raw string) string {
	_, ipNet, err := net.ParseCIDR(strings.TrimSpace(raw))
	if err != nil || ipNet == nil {
		return ""
	}
	return ipNet.String()
}

func canonicalPair(subnetA, subnetB string) (string, string) {
	a := normalizeCIDRString(subnetA)
	b := normalizeCIDRString(subnetB)
	if a == "" || b == "" {
		return "", ""
	}
	if a <= b {
		return a, b
	}
	return b, a
}

// validateSubnetPair rejects, at the write, what the VM's NewSubnetPair would
// reject at the reconcile: both must be CIDRs, and one may be neither the same
// nor inside the other.
func validateSubnetPair(subnetA, subnetB string) error {
	a, b := normalizeCIDRString(subnetA), normalizeCIDRString(subnetB)
	if a == "" || b == "" {
		return fmt.Errorf("无效的 CIDR：%s + %s", subnetA, subnetB)
	}
	_, an, _ := net.ParseCIDR(a)
	_, bn, _ := net.ParseCIDR(b)
	if an.Contains(bn.IP) || bn.Contains(an.IP) {
		return fmt.Errorf("两个子网相同或重叠：%s 与 %s", a, b)
	}
	return nil
}

func buildDesiredNetworkState() (*DesiredNetworkState, error) {
	cfg, err := parseConfigToJSON()
	if err != nil {
		return nil, err
	}

	state := &DesiredNetworkState{
		GeneratedAt: time.Now().Format(time.RFC3339),
		Source:      "desktop-config",
	}

	routeMap := make(map[string]bool)
	for _, route := range cfg.Routes {
		network := normalizeCIDRString(route.Network)
		if network == "" {
			continue
		}
		if _, ok := routeMap[network]; ok {
			continue
		}
		routeMap[network] = route.Expose
		state.Routes = append(state.Routes, DesiredRoute{Network: network, Expose: route.Expose})
	}
	sort.Slice(state.Routes, func(i, j int) bool {
		return state.Routes[i].Network < state.Routes[j].Network
	})

	pairMap := make(map[string]bool)
	for _, pair := range cfg.Iptables {
		a, b := canonicalPair(pair.SubnetA, pair.SubnetB)
		if a == "" || b == "" {
			continue
		}
		key := a + "|" + b
		pairMap[key] = pair.Action != "disconnect"
	}
	for key, connect := range pairMap {
		parts := strings.SplitN(key, "|", 2)
		state.IptablesPairs = append(state.IptablesPairs, DesiredIptablesPair{
			SubnetA: parts[0],
			SubnetB: parts[1],
			Connect: connect,
		})
	}
	sort.Slice(state.IptablesPairs, func(i, j int) bool {
		if state.IptablesPairs[i].SubnetA != state.IptablesPairs[j].SubnetA {
			return state.IptablesPairs[i].SubnetA < state.IptablesPairs[j].SubnetA
		}
		if state.IptablesPairs[i].SubnetB != state.IptablesPairs[j].SubnetB {
			return state.IptablesPairs[i].SubnetB < state.IptablesPairs[j].SubnetB
		}
		return !state.IptablesPairs[i].Connect && state.IptablesPairs[j].Connect
	})

	return state, nil
}

func syncDesiredState(reason string) error {
	desiredStateSyncMu.Lock()
	defer desiredStateSyncMu.Unlock()

	if peer == nil {
		return fmt.Errorf("peer IP 未初始化")
	}

	state, err := buildDesiredNetworkState()
	if err != nil {
		return fmt.Errorf("构建期望网络状态失败: %v", err)
	}

	body, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("序列化期望网络状态失败: %v", err)
	}

	vmURL := fmt.Sprintf("http://%s:%d/api/desired-state", peer.String(), vmHTTPPort)
	req, err := http.NewRequest(http.MethodPut, vmURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("创建同步请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Desired-State-Reason", reason)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("同步到 VM 失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("VM 返回非 200 状态: %d", resp.StatusCode)
	}

	var vmResp struct {
		OK      *bool  `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&vmResp); err != nil {
		return fmt.Errorf("解析 VM 同步响应失败: %v", err)
	}
	if vmResp.OK != nil && !*vmResp.OK {
		if vmResp.Message == "" {
			vmResp.Message = "VM 收敛失败"
		}
		return fmt.Errorf("%s", vmResp.Message)
	}

	lastDesiredStateSyncTime = time.Now()
	logger.Infof("[DESIRED-STATE] 已同步到 VM: reason=%s routes=%d pairs=%d", reason, len(state.Routes), len(state.IptablesPairs))
	return nil
}

func syncDesiredStateAsync(reason string) {
	go func() {
		if err := syncDesiredState(reason); err != nil {
			logger.Warningf("[DESIRED-STATE] 同步失败: reason=%s err=%v", reason, err)
		}
	}()
}

func syncDesiredStateIfStale(reason string) {
	desiredStateSyncMu.Lock()
	stale := time.Since(lastDesiredStateSyncTime) >= desiredStateSyncInterval
	desiredStateSyncMu.Unlock()
	if stale {
		syncDesiredStateAsync(reason)
	}
}

