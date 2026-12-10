package dockerapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// daemon answers the listing call as the daemon would, through a unix socket;
// what it answers is the handler's.
func daemon(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	// A socket's path is limited to 104 bytes on macOS, which t.TempDir()'s
	// long path, with a test's whole name in it, runs past.
	dir, err := os.MkdirTemp("", "dcn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return path
}

// item is one container as the listing gives it. labels nil is a container
// outside Compose; networks maps a network's name to the address on it.
func item(name, state string, labels map[string]string, networks map[string]string) map[string]any {
	nets := map[string]any{}
	for n, ip := range networks {
		nets[n] = map[string]any{"IPAddress": ip}
	}
	return map[string]any{
		"Names":           []string{"/" + name},
		"State":           state,
		"Labels":          labels,
		"NetworkSettings": map[string]any{"Networks": nets},
	}
}

var composeLabels = map[string]string{"com.docker.compose.service": "api", "com.docker.compose.project": "shop", "other": "x"}

func TestContainersListsTheRunningWithTheirComposeNamesAndAddresses(t *testing.T) {
	var gotMethod, gotPath string
	path := daemon(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewEncoder(w).Encode([]map[string]any{
			item("web", "exited", nil, map[string]string{"bridge": "172.17.0.9"}), // not running
			item("shop-api-1", "running", composeLabels, map[string]string{"front": "172.19.0.2", "back": "172.20.0.5"}),
			item("db", "running", map[string]string{"com.docker.compose.oneoff": "False"}, map[string]string{"bridge": "172.17.0.3"}),
			item("on-host", "running", nil, map[string]string{"host": ""}), // the host network: no address of its own
		})
	})
	got, err := NewClient(path).Containers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotPath != "/"+apiVersion+"/containers/json" {
		t.Errorf("asked %s %s; want a read-only listing at /%s/containers/json", gotMethod, gotPath, apiVersion)
	}
	want := []Container{
		{Name: "db", Addresses: []string{"172.17.0.3"}}, // oneoff is no service label: a plain container
		{Name: "on-host"}, // nothing to resolve it to
		{Name: "shop-api-1", Service: "api", Project: "shop", Addresses: []string{"172.20.0.5", "172.19.0.2"}}, // by network name: back, front
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v; want %d containers, by name, the exited one left out", got, len(want))
	}
	for i := range want {
		if got[i].Name != want[i].Name || got[i].Service != want[i].Service || got[i].Project != want[i].Project {
			t.Errorf("got %+v; want name %q, service %q, project %q", got[i], want[i].Name, want[i].Service, want[i].Project)
		}
		if len(got[i].Addresses) != len(want[i].Addresses) {
			t.Errorf("%s: addresses %v; want %v", got[i].Name, got[i].Addresses, want[i].Addresses)
			continue
		}
		for j := range want[i].Addresses {
			if got[i].Addresses[j] != want[i].Addresses[j] {
				t.Errorf("%s: addresses %v; want %v", got[i].Name, got[i].Addresses, want[i].Addresses)
			}
		}
	}
}

func TestContainersFailsWhenTheDaemonDoesNotAnswer(t *testing.T) {
	if got, err := NewClient(filepath.Join(t.TempDir(), "none.sock")).Containers(context.Background()); err == nil || got != nil {
		t.Errorf("without a daemon: %+v, %v; want an error naming the socket", got, err)
	}
	path := daemon(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", http.StatusForbidden) })
	if _, err := NewClient(path).Containers(context.Background()); err == nil {
		t.Error("a refused call: nil error")
	}
}

func TestInventoryListsAgainOnlyWhenTheListingIsOld(t *testing.T) {
	calls := 0
	path := daemon(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode([]map[string]any{item("db", "running", nil, map[string]string{"bridge": "172.17.0.3"})})
	})
	inv := NewInventory(path, time.Hour)

	for i := 0; i < 3; i++ {
		if got, err := inv.Containers(context.Background()); err != nil || len(got) != 1 || got[0].Name != "db" {
			t.Fatalf("call %d: %+v, %v", i, got, err)
		}
	}
	if calls != 1 {
		t.Errorf("the daemon was asked %d times for one listing", calls)
	}
	inv.ttl = 0 // the listing is old now
	if _, err := inv.Containers(context.Background()); err != nil || calls != 2 {
		t.Errorf("after the TTL: calls = %d, err = %v; want a second listing", calls, err)
	}
}

func TestInventoryKeepsTheLastGoodListingWhenTheDaemonFails(t *testing.T) {
	failing := false
	path := daemon(t, func(w http.ResponseWriter, r *http.Request) {
		if failing {
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{item("db", "running", nil, map[string]string{"bridge": "172.17.0.3"})})
	})
	inv := NewInventory(path, 0) // never cached: every call reaches the daemon
	if _, err := inv.Containers(context.Background()); err != nil {
		t.Fatal(err)
	}
	failing = true
	got, err := inv.Containers(context.Background())
	if err == nil || len(got) != 1 || got[0].Name != "db" {
		t.Errorf("with the daemon failing: %+v, %v; want the error, and still the last good listing", got, err)
	}
}

func TestInventoryWithoutASocketHasNoNames(t *testing.T) {
	got, err := NewInventory("", time.Hour).Containers(context.Background())
	if got != nil || !errors.Is(err, errNoSocket) {
		t.Errorf("without a socket: %+v, %v; want no containers and errNoSocket", got, err)
	}
}
