package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// containerDNS is the suffix the containers' names are resolved under, from
// the config's "container-dns" line; "" and they are not resolved at all.
var containerDNS = ""

// defaultContainerDNSPort is the port the names are served on: one that needs
// no privilege. 53 is taken on macOS, on every address at once, by the
// system's own resolver listening on all of them.
const defaultContainerDNSPort = 53534

// containerDNSPort is that port, as the config's "container-dns-port" line
// may set it.
var containerDNSPort = defaultContainerDNSPort

const (
	// containerDNSTTL is how long a resolver may keep a name's address: names
	// change when containers do, and the listing is renewed every few seconds.
	containerDNSTTL = 10 * time.Second
	// containerDNSSync is how often the containers are listed again.
	containerDNSSync = 10 * time.Second
	// resolverMarker is in the resolver file this writes, and tells a file that
	// is not this one's from one that is.
	resolverMarker = "docker-connector:container-dns"
)

// resolverDir is where macOS keeps its per-domain resolvers. It is a
// variable for the tests, which have no business in /etc.
var resolverDir = "/etc/resolver"

// containerRecord is a container of the VM's listing, as /api/docker/containers
// gives it: the names it answers to, and address, the one to resolve them to.
type containerRecord struct {
	Name      string   `json:"name"`
	Service   string   `json:"service"`
	Project   string   `json:"project"`
	Addresses []string `json:"addresses"`
	Address   string   `json:"address"`
}

type containerListing struct {
	OK         bool              `json:"ok"`
	Containers []containerRecord `json:"containers"`
	Error      string            `json:"error"`
}

// names is what each name under the suffix resolves to, as of the last
// listing.
type names struct {
	suffix string // the domain's labels, "docker"
	mu     sync.RWMutex
	byName map[string][][4]byte // every address of a name, for a service of several containers
}

func newNames(suffix string) *names {
	return &names{suffix: suffix, byName: map[string][][4]byte{}}
}

func (n *names) key(labels ...string) string {
	return strings.ToLower(strings.Join(append(labels, n.suffix), "."))
}

// replace takes the listing as what the names resolve to now.
func (n *names) replace(listing []containerRecord) {
	m := make(map[string][][4]byte)
	for _, c := range listing {
		address := c.Address // the VM picked it in a routed network
		if address == "" && len(c.Addresses) > 0 {
			address = c.Addresses[0] // a VM that picks none: the first
		}
		ip := net.ParseIP(address).To4()
		if ip == nil {
			continue // on the host network, or gone between the listing and now
		}
		var four [4]byte
		copy(four[:], ip)
		m[n.key(c.Name)] = [][4]byte{four}
		if c.Service != "" && c.Project != "" {
			key := n.key(c.Service, c.Project)
			m[key] = append(m[key], four) // a service of several containers keeps every address
		}
	}
	n.mu.Lock()
	n.byName = m
	n.mu.Unlock()
}

// resolve gives the addresses of a name, without its trailing dot and in any
// case, or says it is nobody's.
func (n *names) resolve(name string) ([][4]byte, bool) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	addresses, ok := n.byName[strings.ToLower(name)]
	return addresses, ok
}

// dnsDomain reads the config's suffix, "docker" or ".docker", as the labels
// of a domain. It refuses what cannot name a domain, and .local, which is
// mDNS's on macOS.
func dnsDomain(suffix string) (string, error) {
	suffix = strings.ToLower(strings.Trim(strings.TrimSpace(suffix), "."))
	if suffix == "" {
		return "", fmt.Errorf("container-dns: no suffix")
	}
	if suffix == "local" || strings.HasSuffix(suffix, ".local") {
		return "", fmt.Errorf("container-dns: %q is mDNS's domain on macOS", suffix)
	}
	if len(suffix) > 200 {
		return "", fmt.Errorf("container-dns: %q is too long", suffix)
	}
	for _, label := range strings.Split(suffix, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("container-dns: %q is not a domain", suffix)
		}
		for i := 0; i < len(label); i++ {
			if c := label[i]; !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
				return "", fmt.Errorf("container-dns: %q is not a domain", suffix)
			}
		}
	}
	return suffix, nil
}

// dnsPort reads the config's port for the names.
func dnsPort(val string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(val))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("container-dns-port: %q is not a port", val)
	}
	return port, nil
}

// fetchContainers asks the VM for its containers.
func fetchContainers(url string) (containerListing, error) {
	var listing containerListing
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return listing, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return listing, fmt.Errorf("VM 端返回错误状态: %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&listing); err != nil {
		return listing, fmt.Errorf("解析 VM 响应失败: %v", err)
	}
	return listing, nil
}

// syncContainers renews the names from the VM's listing, now and every
// interval, until ctx is done. A listing that cannot be had leaves the names
// as they were: the containers did not vanish because the VM was a moment
// unreachable.
func syncContainers(ctx context.Context, names *names, url string, every time.Duration) {
	list := func() {
		listing, err := fetchContainers(url)
		if err != nil {
			logger.Debugf("[CONTAINER-DNS] 容器清单取不到，沿用上一份: %v", err)
			return
		}
		if !listing.OK {
			logger.Warningf("[CONTAINER-DNS] VM 端列不出容器，沿用最后一次成功的清单: %s", listing.Error)
		}
		names.replace(listing.Containers)
	}
	list()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			list()
		}
	}
}

// DNS wire format, as little as these names need: one question is answered,
// and answers point at the name in the question. Nothing is forwarded.

const (
	rcodeNoError    = 0
	rcodeNameError  = 3 // the name is nobody's
	typeA           = 1
	typeAAAA        = 28
	answerPointer   = 12 // answers name the question's name by a pointer to it
	dnsHeaderLength = 12
)

var (
	errNotAQuery = fmt.Errorf("not a query this answers")
	errShort     = fmt.Errorf("a DNS message cut short")
)

type dnsQuery struct {
	id    uint16
	flags uint16 // the opcode bits, where the response carries them
	name  string // lowercase, without the trailing dot
	qtype uint16
	wire  []byte // the header and the question, to answer with
}

// parseQuery reads the one question of a query. The question's name is read
// in full: a compressed name is not, which no question sent on the wire has.
func parseQuery(pkt []byte) (dnsQuery, error) {
	if len(pkt) < dnsHeaderLength {
		return dnsQuery{}, errShort
	}
	if binary.BigEndian.Uint16(pkt[4:6]) != 1 {
		return dnsQuery{}, fmt.Errorf("%w: questions = %d", errNotAQuery, binary.BigEndian.Uint16(pkt[4:6]))
	}
	end, name, err := parseName(pkt, dnsHeaderLength)
	if err != nil {
		return dnsQuery{}, err
	}
	if len(pkt) < end+4 {
		return dnsQuery{}, errShort
	}
	return dnsQuery{
		id:    binary.BigEndian.Uint16(pkt[0:2]),
		flags: binary.BigEndian.Uint16(pkt[2:4]) & 0x7800,
		name:  name,
		qtype: binary.BigEndian.Uint16(pkt[end:]),
		wire:  append([]byte(nil), pkt[:end+4]...),
	}, nil
}

// parseName reads the name at offset, lowercase and without its trailing
// dot, and tells where it ends. A pointer ends the reading with an error.
func parseName(pkt []byte, offset int) (end int, name string, err error) {
	var labels []string
	length := 1
	for {
		if offset >= len(pkt) {
			return 0, "", errShort
		}
		size := int(pkt[offset])
		if size == 0 {
			return offset + 1, strings.Join(labels, "."), nil
		}
		if size&0xc0 != 0 {
			return 0, "", fmt.Errorf("%w: a compressed name in the question", errNotAQuery)
		}
		offset++
		if offset+size > len(pkt) {
			return 0, "", errShort
		}
		length += size + 1
		if length > 255 {
			return 0, "", fmt.Errorf("%w: a name over 255 octets", errNotAQuery)
		}
		labels = append(labels, strings.ToLower(string(pkt[offset:offset+size])))
		offset += size
	}
}

// respond builds the answer: the question as asked, and the answers, and
// nothing else of the query (not its EDNS record, whose count must not be
// carried along: dig reads a reply whose counts promise what is not there as
// a malformed packet).
func respond(q dnsQuery, rcode uint16, answers ...[]byte) []byte {
	header := append([]byte(nil), q.wire[:dnsHeaderLength]...)
	binary.BigEndian.PutUint16(header[2:4], 0x8000|q.flags|0x0400|rcode&0xf) // a response, authoritative, with the opcode
	binary.BigEndian.PutUint16(header[6:8], uint16(len(answers)))
	binary.BigEndian.PutUint16(header[8:10], 0)
	binary.BigEndian.PutUint16(header[10:12], 0)
	out := append(header, q.wire[dnsHeaderLength:]...)
	for _, answer := range answers {
		out = append(out, answer...)
	}
	return out
}

// aRecord is an A record of the question's name.
func aRecord(address [4]byte) []byte {
	record := make([]byte, 16)
	record[0], record[1] = 0xc0, answerPointer
	binary.BigEndian.PutUint16(record[2:4], typeA)
	binary.BigEndian.PutUint16(record[4:6], 1) // class IN
	binary.BigEndian.PutUint32(record[6:10], uint32(containerDNSTTL/time.Second))
	binary.BigEndian.PutUint16(record[10:12], 4)
	copy(record[12:], address[:])
	return record
}

// answer answers one query, or says nothing should be sent: a malformed one, or
// one that is not a question, gets no answer at all rather than a wrong one.
func (n *names) answer(pkt []byte) []byte {
	q, err := parseQuery(pkt)
	if err != nil || q.flags&0x7800 == 0x0800 {
		return nil
	}
	addresses, found := n.resolve(q.name)
	if !found {
		return respond(q, rcodeNameError)
	}
	if q.qtype != typeA {
		return respond(q, rcodeNoError) // AAAA, or any other type: nothing but IPv4 addresses to give
	}
	answers := make([][]byte, 0, len(addresses))
	for _, address := range addresses {
		answers = append(answers, aRecord(address))
	}
	return respond(q, rcodeNoError, answers...)
}

// dnsServer answers the queries of the names, over UDP and TCP, at an
// address. The names are not owned: a listing may replace them any time.
type dnsServer struct {
	names  *names
	udp    *net.UDPConn
	tcp    net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func startDNSServer(address string, names *names) (*dnsServer, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return nil, err
	}
	udp, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	tcpAddr, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		udp.Close()
		return nil, err
	}
	tcp, err := net.ListenTCP("tcp", tcpAddr)
	if err != nil {
		udp.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &dnsServer{names: names, udp: udp, tcp: tcp, cancel: cancel}
	s.wg.Add(2)
	go s.serveUDP(ctx)
	go s.serveTCP(ctx)
	return s, nil
}

func (s *dnsServer) serveUDP(ctx context.Context) {
	defer s.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, from, err := s.udp.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if reply := s.names.answer(buf[:n]); reply != nil {
			_, _ = s.udp.WriteToUDP(reply, from)
		}
	}
}

func (s *dnsServer) serveTCP(ctx context.Context) {
	defer s.wg.Done()
	for {
		conn, err := s.tcp.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(conn)
		}()
	}
}

// serveConn answers the queries of one TCP connection, each behind its
// length, until it is closed.
func (s *dnsServer) serveConn(conn net.Conn) {
	defer conn.Close()
	for {
		var length [2]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return
		}
		pkt := make([]byte, binary.BigEndian.Uint16(length[:]))
		if _, err := io.ReadFull(conn, pkt); err != nil {
			return
		}
		reply := s.names.answer(pkt)
		if reply == nil {
			continue
		}
		binary.BigEndian.PutUint16(length[:], uint16(len(reply)))
		if _, err := conn.Write(append(length[:], reply...)); err != nil {
			return
		}
	}
}

// Close stops answering.
func (s *dnsServer) Close() {
	s.cancel()
	s.udp.Close()
	s.tcp.Close()
	s.wg.Wait()
}

// resolverFile is macOS's resolver of a domain: it sends the domain's
// queries to this process, on the tunnel.
type resolverFile struct {
	domain string
}

func (f resolverFile) path() string {
	return filepath.Join(resolverDir, f.domain)
}

// content is the resolver file: the nameserver the server is at, with its
// port when it is not the default one.
func (f resolverFile) content(nameserver string) string {
	server, port := nameserver, "53"
	if host, p, err := net.SplitHostPort(nameserver); err == nil {
		server, port = host, p
	}
	line := fmt.Sprintf("nameserver %s\n", server)
	if port != "53" {
		line += fmt.Sprintf("port %s\n", port)
	}
	return fmt.Sprintf("# %s (the containers' names under .%s; docker-connector removes this on stop)\n%s",
		resolverMarker, f.domain, line)
}

// install writes the resolver, if it is not there already, or is not this
// one's to write: a file someone else put there is left alone.
func (f resolverFile) install(nameserver string) error {
	content := f.content(nameserver)
	if old, err := os.ReadFile(f.path()); err == nil && string(old) != content {
		if !strings.Contains(string(old), resolverMarker) {
			return fmt.Errorf("%s 已存在且不是 docker-connector 写的，未改动", f.path())
		}
	}
	if err := os.MkdirAll(resolverDir, 0755); err != nil {
		return err
	}
	return os.WriteFile(f.path(), []byte(content), 0644)
}

// remove takes the resolver away, unless it is someone else's.
func (f resolverFile) remove() error {
	old, err := os.ReadFile(f.path())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.Contains(string(old), resolverMarker) {
		return nil
	}
	return os.Remove(f.path())
}

// containerDNSService is the names as they are resolved now: the server on
// the tunnel, macOS's resolver of the domain, and the listing, renewed every
// `every`, that keeps them current.
type containerDNSService struct {
	domain   string
	address  string // where the server listens: the tunnel's own address
	server   *dnsServer
	resolver resolverFile
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func startContainerDNS(domain, address, url string, every time.Duration) (*containerDNSService, error) {
	names := newNames(domain)
	server, err := startDNSServer(address, names)
	if err != nil {
		return nil, err
	}
	service := &containerDNSService{domain: domain, address: address, server: server, resolver: resolverFile{domain: domain}}
	if err := service.resolver.install(address); err != nil {
		server.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	service.cancel = cancel
	service.wg.Add(1)
	go func() {
		defer service.wg.Done()
		syncContainers(ctx, names, url, every)
	}()
	return service, nil
}

func (s *containerDNSService) stop() {
	s.cancel()
	s.server.Close()
	if err := s.resolver.remove(); err != nil {
		logger.Warningf("[CONTAINER-DNS] 移除 %s 失败: %v", s.resolver.path(), err)
	}
	s.wg.Wait()
}

var (
	containerDNSServiceRunning *containerDNSService
	containerDNSMu             sync.Mutex
)

// reconcileContainerDNS brings what runs for the names in line with the
// config and the tunnel: it is given the suffix, the tunnel's own address and
// where the VM lists its containers, or none of them when the tunnel is down.
func reconcileContainerDNS() {
	suffix, address, url := "", "", ""
	if conn != nil && !localIP.Equal(net.IPv4zero) {
		suffix = containerDNS
		address = net.JoinHostPort(localIP.String(), strconv.Itoa(containerDNSPort))
		url = fmt.Sprintf("http://%s:%d/api/docker/containers", peer, vmHTTPPort)
	}
	reconcileDNS(suffix, address, url)
}

// reconcileDNS runs the names under suffix, served on address and listed from
// url, or runs nothing when suffix is "". What runs already is left as it is
// while nothing changed, and restarted when the suffix or the address did.
func reconcileDNS(suffix, address, url string) {
	containerDNSMu.Lock()
	defer containerDNSMu.Unlock()
	running := containerDNSServiceRunning
	stop := func() {
		if running != nil {
			running.stop()
			logger.Infof("[CONTAINER-DNS] 停止解析 .%s，移除 %s", running.domain, running.resolver.path())
			containerDNSServiceRunning = nil
		}
	}
	domain, err := dnsDomain(suffix)
	if err != nil {
		if suffix != "" {
			logger.Warningf("[CONTAINER-DNS] 配置的 container-dns %q 不用: %v", suffix, err)
		}
		stop()
		return
	}
	if running != nil && running.domain == domain && running.address == address {
		return
	}
	stop()
	service, err := startContainerDNS(domain, address, url, containerDNSSync)
	if err != nil {
		logger.Warningf("[CONTAINER-DNS] 启动失败，.%s 的名字暂不解析（稍后再试）: %v", domain, err)
		return
	}
	containerDNSServiceRunning = service
	logger.Infof("[CONTAINER-DNS] 解析 .%s 下的容器名: %s 上的 DNS，%s 指向它", domain, address, service.resolver.path())
}

// stopContainerDNS stops what runs for the names, if anything: the resolver
// goes with it, or macOS would be left asking a stopped server.
func stopContainerDNS() {
	reconcileDNS("", "", "")
}
