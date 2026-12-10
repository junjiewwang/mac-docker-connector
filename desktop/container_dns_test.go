package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// replaceListing is the no-warning form a listing normally has; the dashboard's
// warning comes from the VM's own error field.
func (s *containerState) replaceListing(listing []containerRecord) { s.replace(listing, "") }

func ips(addresses [][4]byte) string {
	out := []string{}
	for _, a := range addresses {
		out = append(out, net.IP(a[:]).String())
	}
	return strings.Join(out, " ")
}

func listingOf(containers ...containerRecord) []byte {
	b, _ := json.Marshal(containerListing{OK: true, Containers: containers})
	return b
}

func TestNamesResolveTheContainerAndItsComposeService(t *testing.T) {
	n := newContainerState("docker")
	n.replaceListing([]containerRecord{
		{Name: "DB", Address: "172.19.0.9"}, // uppercase, as someone named it
		{Name: "shop-api-1", Service: "api", Project: "shop", Address: "172.20.0.5"},
		{Name: "shop-api-2", Service: "api", Project: "shop", Address: "172.20.0.6"},
	})
	for name, want := range map[string]string{
		"db.docker":         "172.19.0.9",
		"db.Docker":         "172.19.0.9", // a resolver may spell the name in any case
		"shop-api-1.docker": "172.20.0.5",
		"api.shop.docker":   "172.20.0.5 172.20.0.6", // a service of two containers: every address
		"shop.docker":       "",                      // the project is no name of its own
		"db":                "",                      // outside the suffix
		"db.docker.other":   "",
		"nothing.docker":    "",
		"api.shop.docker.x": "",
	} {
		got, found := n.resolve(name)
		if want == "" {
			if found {
				t.Errorf("%s resolves to %v; want nobody", name, ips(got))
			}
		} else if !found || ips(got) != want {
			t.Errorf("%s: %q, found %t; want %q", name, ips(got), found, want)
		}
	}
}

func TestNamesLeaveOutWhatCannotBeResolved(t *testing.T) {
	n := newContainerState("docker")
	n.replaceListing([]containerRecord{
		{Name: "on-host"}, // the host network: no address
		{Name: "bad", Address: "nope", Addresses: []string{"nope"}},                // nothing to parse
		{Name: "v6only", Address: "fd00::5"},                                       // IPv6 is not forwarded
		{Name: "old-vm", Addresses: []string{"172.17.0.3"}},                        // a VM that picks none: the first stands
		{Name: "routed", Addresses: []string{"172.19.0.2"}, Address: "172.20.0.5"}, // the VM's pick, not the first
	})
	for name, want := range map[string]string{"on-host.docker": "", "bad.docker": "", "v6only.docker": "", "old-vm.docker": "172.17.0.3", "routed.docker": "172.20.0.5"} {
		got, found := n.resolve(name)
		if want == "" && found || want != "" && (!found || ips(got) != want) {
			t.Errorf("%s: %q, found %t; want %q", name, ips(got), found, want)
		}
	}
	n.replaceListing(nil) // a listing without the container ends its name
	if got, found := n.resolve("old-vm.docker"); found {
		t.Errorf("after a listing without it: %v; want nobody", ips(got))
	}
}

func TestDNSDomain(t *testing.T) {
	for in, want := range map[string]string{"docker": "docker", ".docker": "docker", " Docker ": "docker", "a.b.": "a.b", "local.dev": "local.dev", "dev.internal": "dev.internal", "a-b.c9": "a-b.c9"} {
		if got, err := dnsDomain(in); err != nil || got != want {
			t.Errorf("dnsDomain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"", "   ", "local", "a.local", // mDNS's domain
		"-a.b", "a-.b", "a..b", "a.b c", "a/b", "a_b", "é.b",
		strings.Repeat("a", 64), strings.Repeat("ab.", 100) + "c",
	} {
		if got, err := dnsDomain(bad); err == nil {
			t.Errorf("dnsDomain(%q) = %q, nil error; want an error", bad, got)
		}
	}
}

// edns is the OPT record a stub resolver adds to a query, to say what size of
// a UDP answer it takes: macOS's dig, and mDNSResponder, send one.
var edns = []byte{0x00, 0x00, 0x29, 0x04, 0xd0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00} // name, type OPT, payload 1232, the rest zero

// query builds a resolver's query for one name, with its EDNS record, as a
// stub resolver sends it.
func query(name string, qtype uint16) []byte {
	pkt := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 1} // one question, one additional record
	for _, label := range strings.Split(name, ".") {
		pkt = append(append(pkt, byte(len(label))), label...)
	}
	pkt = append(pkt, 0, byte(qtype>>8), byte(qtype), 0, 1)
	return append(pkt, edns...)
}

// readReply reads an answer to a query: its RCODE and the addresses of its
// A records, each of which names the question's name.
func readReply(t *testing.T, q, reply []byte) (rcode uint16, addresses []string) {
	t.Helper()
	q = q[:len(q)-len(edns)] // the question alone: the query's OPT record is not echoed
	if len(reply) < len(q) || binary.BigEndian.Uint16(reply[0:2]) != binary.BigEndian.Uint16(q[0:2]) || string(reply[12:len(q)]) != string(q[12:]) {
		t.Fatalf("reply % x does not answer the query % x", reply, q)
	}
	flags := binary.BigEndian.Uint16(reply[2:4])
	if flags&0x8000 == 0 || flags&0x0400 == 0 || flags&0x7800 != binary.BigEndian.Uint16(q[2:4])&0x7800 {
		t.Errorf("flags = %04x; want a response (QR), authoritative (AA), with the query's opcode", flags)
	}
	for rest := reply[len(q):]; len(rest) > 0; rest = rest[16:] {
		if len(rest) < 16 || rest[0] != 0xc0 || rest[1] != answerPointer || binary.BigEndian.Uint16(rest[2:4]) != typeA ||
			binary.BigEndian.Uint16(rest[4:6]) != 1 || binary.BigEndian.Uint16(rest[10:12]) != 4 {
			t.Fatalf("the answer % x does not name the question's name, or is not a class-IN A record", rest)
		}
		if binary.BigEndian.Uint32(rest[6:10]) != uint32(containerDNSTTL/time.Second) {
			t.Errorf("TTL = %d; want %d", binary.BigEndian.Uint32(rest[6:10]), uint32(containerDNSTTL/time.Second))
		}
		addresses = append(addresses, net.IP(rest[12:16]).String())
	}
	// Every count must promise what the packet has: dig reads a reply whose
	// counts do not as a malformed packet.
	if int(binary.BigEndian.Uint16(reply[6:8])) != len(addresses) || binary.BigEndian.Uint16(reply[8:10]) != 0 || binary.BigEndian.Uint16(reply[10:12]) != 0 {
		t.Errorf("counts say %d answers, %d authority and %d additional records; read %d answers",
			binary.BigEndian.Uint16(reply[6:8]), binary.BigEndian.Uint16(reply[8:10]), binary.BigEndian.Uint16(reply[10:12]), len(addresses))
	}
	return flags & 0xf, addresses
}

func TestAnswersGiveTheAddressesOfAKnownNameAndNothingOfAnUnknownOne(t *testing.T) {
	n := newContainerState("docker")
	n.replaceListing([]containerRecord{
		{Name: "db", Address: "172.17.0.3"},
		{Name: "web-1", Service: "web", Project: "shop", Address: "172.19.0.5"},
		{Name: "web-2", Service: "web", Project: "shop", Address: "172.19.0.6"},
	})
	for _, tc := range []struct {
		name, addresses string
		qtype           uint16
		rcode           uint16
	}{
		{"db.docker", "172.17.0.3", typeA, rcodeNoError},
		{"DB.Docker", "172.17.0.3", typeA, rcodeNoError}, // any case resolves
		{"web.shop.docker", "172.19.0.5 172.19.0.6", typeA, rcodeNoError},
		{"db.docker", "", typeAAAA, rcodeNoError}, // no error, and no AAAA: only IPv4 is forwarded
		{"db.docker", "", 65, rcodeNoError},       // HTTPS, or whatever else is asked for
		{"db.docker", "", 16, rcodeNoError},       // TXT
		{"nothing.docker", "", typeA, rcodeNameError},
		{"nothing.docker", "", typeAAAA, rcodeNameError},
	} {
		q := query(tc.name, tc.qtype)
		rcode, got := readReply(t, q, n.answer(q))
		if rcode != tc.rcode || strings.Join(got, " ") != tc.addresses {
			t.Errorf("%s type %d: rcode %d, addresses %v; want rcode %d, %q", tc.name, tc.qtype, rcode, got, tc.rcode, tc.addresses)
		}
	}
}

// What is not one well-formed question gets no answer: a wrong one is worse.
func TestWhatIsNotOneQuestionGetsNoAnswer(t *testing.T) {
	n := newContainerState("docker")
	n.replaceListing([]containerRecord{{Name: "db", Address: "172.17.0.3"}})
	known := query("db.docker", typeA)
	twoQuestions := append([]byte(nil), known...)
	binary.BigEndian.PutUint16(twoQuestions[4:6], 2) // with only one in the message
	// "db", then a pointer where a label's length would be.
	compressed := append(append([]byte(nil), known[:14]...), 0xc0, 0x0c, 0, 1, 0, 1)
	long := query(strings.Repeat("ab.", 100)+"docker", typeA) // 307 octets of name: over the 255 a name may have
	for name, q := range map[string][]byte{
		"nothing":           nil,
		"cut before flags":  known[:3],
		"a header only":     known[:12],
		"a cut question":    known[:15],
		"two questions":     twoQuestions,
		"a compressed name": compressed,
		"a long name":       long,
	} {
		if reply := n.answer(q); reply != nil {
			t.Errorf("%s: answered % x; want silence", name, reply)
		}
	}
}

func TestDNSServerAnswersOverUDPAndTCP(t *testing.T) {
	n := newContainerState("docker")
	n.replaceListing([]containerRecord{{Name: "db", Address: "172.17.0.3"}})
	s, err := startDNSServer("127.0.0.1:0", n)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := query("db.docker", typeA)

	udp, err := net.DialUDP("udp", nil, s.udp.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	if _, err := udp.Write(q); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	udp.SetReadDeadline(time.Now().Add(2 * time.Second))
	nRead, err := udp.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if rcode, got := readReply(t, q, buf[:nRead]); rcode != rcodeNoError || strings.Join(got, " ") != "172.17.0.3" {
		t.Errorf("over UDP: rcode %d, %v", rcode, got)
	}

	tcp, err := net.DialTCP("tcp", nil, s.tcp.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(q)))
	if _, err := tcp.Write(append(length[:], q...)); err != nil {
		t.Fatal(err)
	}
	tcp.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(tcp, length[:]); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, binary.BigEndian.Uint16(length[:]))
	if _, err := io.ReadFull(tcp, reply); err != nil {
		t.Fatal(err)
	}
	if rcode, got := readReply(t, q, reply); rcode != rcodeNoError || strings.Join(got, " ") != "172.17.0.3" {
		t.Errorf("over TCP: rcode %d, %v", rcode, got)
	}
}

// The resolver file: written with the marker, left alone when it is someone
// else's, and taken away only when it is this one's.
func TestResolverFileIsWrittenOnlyWhereItIsThisOneS(t *testing.T) {
	resolverDir = t.TempDir()
	file := resolverFile{domain: "docker"}
	if err := file.install("192.168.252.2"); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(file.path())
	if err != nil || !strings.Contains(string(content), resolverMarker) || !strings.Contains(string(content), "nameserver 192.168.252.2") {
		t.Fatalf("the resolver file = %q, %v; want the marker and the nameserver", content, err)
	}
	if err := file.install("192.168.252.2"); err != nil {
		t.Errorf("installed again: %v", err)
	}
	if err := file.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file.path()); !os.IsNotExist(err) {
		t.Errorf("after remove: %v; want the file gone", err)
	}

	foreign := "nameserver 10.0.0.1\n"
	if err := os.WriteFile(file.path(), []byte(foreign), 0644); err != nil {
		t.Fatal(err)
	}
	if err := file.install("192.168.252.2"); err == nil {
		t.Error("a resolver file that is someone else's: installed over it")
	}
	if got, _ := os.ReadFile(file.path()); string(got) != foreign {
		t.Errorf("the foreign file = %q; want it untouched", got)
	}
	if err := file.remove(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(file.path()); string(got) != foreign {
		t.Errorf("remove took away a foreign file: %q", got)
	}
}

func TestFetchContainersReadsTheVMListing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/docker/containers" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(listingOf(containerRecord{Name: "db", Addresses: []string{"172.17.0.3"}, Address: "172.17.0.3"}))
	}))
	defer srv.Close()
	listing, err := fetchContainers(srv.URL + "/api/docker/containers")
	if err != nil || !listing.OK || len(listing.Containers) != 1 || listing.Containers[0].Address != "172.17.0.3" {
		t.Fatalf("listing = %+v, %v", listing, err)
	}
	if _, err := fetchContainers(srv.URL + "/nope"); err == nil {
		t.Error("a 404: nil error")
	}
	if _, err := fetchContainers("http://127.0.0.1:1/containers"); err == nil {
		t.Error("a VM that is not there: nil error")
	}
}

// The whole of it, as it runs: the server on an address, macOS's resolver of
// the domain pointing at it, the names following the VM's listing, and all
// of it gone on stop.
func TestDNSPort(t *testing.T) {
	for in, want := range map[string]int{"53534": 53534, " 53 ": 53, "1": 1, "65535": 65535} {
		if got, err := dnsPort(in); err != nil || got != want {
			t.Errorf("dnsPort(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "0", "65536", "-1", "abc", "53/tcp"} {
		if got, err := dnsPort(bad); err == nil {
			t.Errorf("dnsPort(%q) = %d, nil error; want an error", bad, got)
		}
	}
	// 53 is no default: it is the system's own on macOS, on every address at
	// once, and a bind to it on the tunnel's address fails with it in use.
	if defaultContainerDNSPort < 1024 {
		t.Errorf("defaultContainerDNSPort = %d; want one that needs no privilege", defaultContainerDNSPort)
	}
}

// The resolver file points at the port the server is on, which is not 53:
// macOS takes a port line for that, as it does for Kiri's own resolver.
func TestResolverFileNamesThePort(t *testing.T) {
	resolverDir = t.TempDir()
	file := resolverFile{domain: "docker"}
	if err := file.install("192.168.252.2:53534"); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(file.path())
	if !strings.HasPrefix(string(content), "# "+resolverMarker) || !strings.Contains(string(content), "nameserver 192.168.252.2\nport 53534\n") {
		t.Errorf("the resolver file = %q; want the nameserver and its port", content)
	}
	if err := file.install("192.168.252.2:53"); err != nil { // the default port: no port line
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(file.path()); strings.Contains(string(content), "port ") {
		t.Errorf("with port 53 the resolver file = %q; want no port line", content)
	}
}

// reconcileDNS runs what the config asks for, no more than once, and takes
// it away when the config stops asking.
func TestReconcileDNSRunsWhatIsAskedAndNoMore(t *testing.T) {
	resolverDir = t.TempDir()
	defer stopContainerDNS()
	url := "http://127.0.0.1:1/api/docker/containers" // nobody lists there: the names stay empty, the server still serves

	// A server that cannot listen leaves nothing behind: no resolver pointing at it.
	taken, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	takenAddr := taken.LocalAddr().String()
	reconcileDNS("docker", takenAddr, url)
	if containerDNSServiceRunning != nil {
		t.Errorf("started with the address taken by %v", takenAddr)
		containerDNSServiceRunning.stop()
		containerDNSServiceRunning = nil
	}
	if _, err := os.Stat(filepath.Join(resolverDir, "docker")); !os.IsNotExist(err) {
		t.Errorf("a resolver file was left pointing at a server that is not: %v", err)
	}
	taken.Close()

	reconcileDNS("docker", "127.0.0.1:0", url)
	first := containerDNSServiceRunning
	if first == nil {
		t.Fatal("not started")
	}
	reconcileDNS("docker", "127.0.0.1:0", url)
	if containerDNSServiceRunning != first {
		t.Error("reconciled with nothing changed: restarted")
	}

	// The suffix changed: the old resolver goes, the new one comes.
	reconcileDNS("containers", "127.0.0.1:0", url)
	if second := containerDNSServiceRunning; second == nil || second == first || second.domain != "containers" {
		t.Errorf("after a new suffix: %+v", second)
	}
	if _, err := os.Stat(filepath.Join(resolverDir, "docker")); !os.IsNotExist(err) {
		t.Errorf("the old suffix's resolver is still there: %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(resolverDir, "containers")); err != nil || !strings.Contains(string(content), resolverMarker) {
		t.Errorf("the new suffix's resolver = %q, %v", content, err)
	}

	// A suffix that cannot be a domain turns the names off, as "" does.
	reconcileDNS(".local", "", "")
	if containerDNSServiceRunning != nil {
		t.Error("still running with a suffix that is not a domain")
		containerDNSServiceRunning.stop()
		containerDNSServiceRunning = nil
	}
	for _, suffix := range []string{"docker", "containers"} {
		if _, err := os.Stat(filepath.Join(resolverDir, suffix)); !os.IsNotExist(err) {
			t.Errorf("after stopping: %s's resolver is still there: %v", suffix, err)
		}
	}
	reconcileDNS("", "", "")
	reconcileDNS("", "", "") // nothing to stop: no harm
}

func TestContainerDNSServiceServesRenewsAndCleansUp(t *testing.T) {
	resolverDir = t.TempDir()
	var mu sync.Mutex
	status, body := http.StatusOK, listingOf(containerRecord{Name: "db", Address: "172.17.0.3"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/docker/containers" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		code, listing := status, body
		mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write(listing)
	}))
	defer srv.Close()

	service, err := startContainerDNS("docker", "127.0.0.1:0", srv.URL+"/api/docker/containers", 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer service.stop()
	if content, err := os.ReadFile(filepath.Join(resolverDir, "docker")); err != nil || !strings.Contains(string(content), "nameserver 127.0.0.1") {
		t.Errorf("the resolver file = %q, %v; want it pointing at the server", content, err)
	}

	udp, err := net.DialUDP("udp", nil, service.server.udp.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	ask := func(name string) (rcode uint16, got []string) {
		t.Helper()
		q := query(name, typeA)
		if _, err := udp.Write(q); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1500)
		udp.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := udp.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return readReply(t, q, buf[:n])
	}
	waitFor(t, "the first listing to be resolved", func() bool { rcode, _ := ask("db.docker"); return rcode == rcodeNoError })
	if rcode, got := ask("nothing.docker"); rcode != rcodeNameError || len(got) != 0 {
		t.Errorf("nothing.docker: rcode %d, %v; want NXDOMAIN, no record", rcode, got)
	}

	// The VM failing to list: the names stay as they last were.
	mu.Lock()
	status = http.StatusInternalServerError
	mu.Unlock()
	time.Sleep(100 * time.Millisecond) // several listings, all failed
	if rcode, _ := ask("db.docker"); rcode != rcodeNoError {
		t.Errorf("with the VM failing to list: rcode %d; want the name still resolved", rcode)
	}

	// The container gone from the listing: gone from the names, before long.
	mu.Lock()
	status, body = http.StatusOK, listingOf()
	mu.Unlock()
	waitFor(t, "the container to be gone from the names", func() bool { rcode, _ := ask("db.docker"); return rcode == rcodeNameError })

	service.stop()
	service.stop() // stopping twice is nothing more
	if _, err := os.Stat(filepath.Join(resolverDir, "docker")); !os.IsNotExist(err) {
		t.Errorf("after stop: the resolver file is %v; want it gone", err)
	}
	udp.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := udp.Write(query("db.docker", typeA)); err != nil {
		t.Fatal(err)
	}
	if _, err := udp.Read(make([]byte, 1500)); err == nil {
		t.Error("a stopped server answered")
	}
}

// waitFor fails unless seen becomes true within two seconds.
func waitFor(t *testing.T, what string, seen func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !seen() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 2 s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
