package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContainerStateReplaceBuildsViewsAndNamesTogether(t *testing.T) {
	s := newContainerState("docker")
	s.replace([]containerRecord{
		{Name: "db", Address: "172.19.0.9"},
		{Name: "web-1", Service: "web", Project: "shop", Address: "172.20.0.5"},
		{Name: "on-host"},
		{Name: "outside", Addresses: []string{"172.30.0.5"}},
	}, "")
	v := s.view()
	if len(v.Views) != 4 || v.Names != 4 {
		t.Fatalf("views=%d names=%d; want 4 views and 4 names", len(v.Views), v.Names)
	}
	if got := v.Views[0].Names; len(got) != 1 || got[0] != "db.docker" {
		t.Errorf("db names = %v", got)
	}
	if got := v.Views[1].Names; len(got) != 2 || got[1] != "web.shop.docker" {
		t.Errorf("compose names = %v", got)
	}
	if v.Views[2].Status != containerHostNetwork || v.Views[3].Status != containerOutsideOfRouting {
		t.Errorf("statuses = %q, %q", v.Views[2].Status, v.Views[3].Status)
	}
	if got, found := s.resolve("web.shop.docker"); !found || len(got) != 1 {
		t.Errorf("web.shop.docker resolves to %v (found %t)", got, found)
	}
	// The snapshot belongs to the caller: changing it cannot change the index.
	v.Views[0].Names[0] = "changed.docker"
	if _, found := s.resolve("changed.docker"); found {
		t.Error("the snapshot aliases the state")
	}
}

func TestContainerStateKeepsTheLastListingOnFailure(t *testing.T) {
	s := newContainerState("docker")
	s.replace([]containerRecord{{Name: "db", Address: "172.19.0.9"}}, "")
	s.noteFailure(errors.New("VM unreachable"))
	v := s.view()
	if len(v.Views) != 1 || v.LastErr != "VM unreachable" || !v.Synced {
		t.Fatalf("after a failure: %+v", v)
	}
	s.replace([]containerRecord{{Name: "db", Address: "172.19.0.9"}}, "连接器没有配置 -docker-socket")
	if got := s.view().LastErr; !strings.Contains(got, "socket") {
		t.Errorf("warning from the VM = %q", got)
	}
}

func TestContainersEndpointsExplainTheEmptyState(t *testing.T) {
	oldDir, oldState := resolverDir, currentContainerState.Load()
	resolverDir = t.TempDir()
	defer func() {
		resolverDir = oldDir
		currentContainerState.Store(oldState)
		containerDNSRuntime.noteConfig("", defaultContainerDNSPort)
		containerDNSRuntime.noteState(false, "")
		containerDNSRuntime.noteTunnel(false)
	}()

	// Not enabled: the empty state says how to enable it, with no containers.
	containerDNSRuntime.noteConfig("", defaultContainerDNSPort)
	containerDNSRuntime.noteState(false, "")
	containerDNSRuntime.noteTunnel(true)
	currentContainerState.Store(nil)
	w := httptest.NewRecorder()
	handleAPIContainers(w, httptest.NewRequest(http.MethodGet, "/api/containers", nil))
	var got containersResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Source != "none" || !strings.Contains(got.Error, "container-dns docker") || len(got.Containers) != 0 {
		t.Fatalf("disabled: %+v", got)
	}

	// Enabled, with a listing and a resolver file: the names are usable.
	state := newContainerState("docker")
	state.replace([]containerRecord{{Name: "db", Address: "172.19.0.9"}}, "")
	currentContainerState.Store(state)
	containerDNSRuntime.noteConfig("docker", 53534)
	containerDNSRuntime.noteState(true, "")
	if err := os.WriteFile(filepath.Join(resolverDir, "docker"), []byte("nameserver 192.168.252.2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	handleAPIContainerDNSStatus(w, httptest.NewRequest(http.MethodGet, "/api/container-dns/status", nil))
	var status containerDNSStatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Enabled || !status.Listening || !status.ResolverExists || status.Suffix != "docker" ||
		status.Port != 53534 || status.NamesCount != 1 || status.LastSync == "" {
		t.Errorf("status = %+v", status)
	}
	w = httptest.NewRecorder()
	handleAPIContainers(w, httptest.NewRequest(http.MethodGet, "/api/containers", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK || got.Source != "container-dns" || len(got.Containers) != 1 || got.Containers[0].Status != containerResolvable {
		t.Errorf("enabled: %+v", got)
	}
}

func TestStatusEndpointDoesNotWaitForTheReconcileLock(t *testing.T) {
	containerDNSMu.Lock()
	defer containerDNSMu.Unlock()
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		handleAPIContainerDNSStatus(w, httptest.NewRequest(http.MethodGet, "/api/container-dns/status", nil))
		done <- w.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("status = %d", code)
		}
	case <-time.After(time.Second):
		t.Error("the status endpoint waited for containerDNSMu")
	}
}

func TestConfigContainerDNSSavesBothLines(t *testing.T) {
	dir := t.TempDir()
	old := configFile
	configFile = filepath.Join(dir, "connector.conf")
	defer func() { configFile = old }()
	if err := os.WriteFile(configFile, []byte("addr 192.168.252.1/24\ncontainer-dns docker\n"), 0644); err != nil {
		t.Fatal(err)
	}
	put := func(body string) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPut, "/api/config/container-dns", strings.NewReader(body))
		handleAPIConfigContainerDNS(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
			t.Fatalf("PUT %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	put(`{"suffix":"local.dev","port":15353}`)
	content, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "container-dns local.dev") || !strings.Contains(string(content), "container-dns-port 15353") {
		t.Errorf("config = %q", content)
	}
	put(`{"suffix":""}`)
	content, _ = os.ReadFile(configFile)
	if strings.Contains(string(content), "container-dns") {
		t.Errorf("after disabling: %q", content)
	}
}
