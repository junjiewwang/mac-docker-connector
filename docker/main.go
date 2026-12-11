package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"desktop-connector/internal/dataplane"
	"desktop-connector/internal/dockerapi"
	"desktop-connector/internal/infra"
	"desktop-connector/internal/tunnel"
)

// debug turns on the other files' verbose logs; it is set from -debug before
// anything runs.
var debug bool

// tunnelMode serves the HTTP API the Mac side's control plane talks to; the
// connector is in it with -mode service.
const tunnelMode = "service"

// inventoryTTL is how long a listing of the containers stands: the host asks
// for it every few seconds, the containers change far more slowly.
const inventoryTTL = 2 * time.Second

// config is what the flags say.
type config struct {
	host          string // the server on the Mac, docker-connector
	port          int
	addr          string // this end's tunnel address, as a CIDR
	mtu           int
	heartbeatMs   int    // without traffic this long, a heartbeat is sent
	mode          string // container, or service: with the HTTP API
	httpPort      int    // of the HTTP API, on this end's tunnel address
	dataplaneName string
	allow         []string // destinations the host may reach
	dockerSocket  string   // the daemon's socket, for container names; empty: none mounted
	debug         bool
	// gatewayReprobe is how long what was decided of a network pair stands
	// before the next connection tests the kernel again (netstack, service mode).
	gatewayReprobe time.Duration
}

func parseConfig(args []string) (*config, error) {
	cfg := &config{}
	fs := flag.NewFlagSet("desktop-connector", flag.ContinueOnError)
	fs.BoolVar(&cfg.debug, "debug", false, "Provide debug info")
	fs.IntVar(&cfg.mtu, "mtu", dataplane.MTU, "network MTU")
	fs.StringVar(&cfg.host, "host", "host.docker.internal", "host to connect")
	fs.IntVar(&cfg.port, "port", 2511, "port to connect")
	fs.StringVar(&cfg.addr, "addr", "192.168.251.1/24", "virtual network address")
	fs.IntVar(&cfg.heartbeatMs, "heartbeat", 5000, "milliseconds without traffic before a heartbeat is sent")
	fs.StringVar(&cfg.mode, "mode", "container", "run mode: container or service")
	fs.IntVar(&cfg.httpPort, "http-port", 2522, "VM HTTP API port (service mode only)")
	fs.StringVar(&cfg.dataplaneName, "dataplane", dataplane.NameTun, "data plane: tun (a kernel TUN device) or netstack (forwarded in user space: no NET_ADMIN, no /dev/net/tun)")
	var allow string
	fs.StringVar(&allow, "allow", "", "comma-separated IPv4 CIDRs the host may reach (netstack; with -mode service the desired state replaces them)")
	fs.StringVar(&cfg.dockerSocket, "docker-socket", "", "the Docker socket, mounted into this container, to give the host container names (service mode)")
	fs.DurationVar(&cfg.gatewayReprobe, "gateway-reprobe", dataplane.DefaultGatewayReprobe, "how long the kernel's handling of a network pair stands before the next connection tests it again (netstack, service mode)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if cfg.dataplaneName != dataplane.NameTun && cfg.dataplaneName != dataplane.NameNetstack {
		return nil, fmt.Errorf("-dataplane: %q is not %q or %q", cfg.dataplaneName, dataplane.NameTun, dataplane.NameNetstack)
	}
	if cfg.mode != "container" && cfg.mode != tunnelMode {
		return nil, fmt.Errorf("-mode: %q is not \"container\" or \"service\"", cfg.mode)
	}
	if cfg.mtu <= 0 || cfg.heartbeatMs <= 0 || cfg.gatewayReprobe <= 0 {
		return nil, fmt.Errorf("-mtu, -heartbeat and -gateway-reprobe must be positive")
	}
	if cfg.port < 1 || cfg.port > 65535 || cfg.httpPort < 1 || cfg.httpPort > 65535 {
		return nil, fmt.Errorf("-port and -http-port must be between 1 and 65535")
	}
	for _, cidr := range strings.Split(allow, ",") {
		if cidr = strings.TrimSpace(cidr); cidr != "" {
			cfg.allow = append(cfg.allow, cidr)
		}
	}
	return cfg, nil
}

func main() {
	cfg, err := parseConfig(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "desktop-connector:", err)
		os.Exit(2)
	}
	debug, infra.Debug = cfg.debug, cfg.debug
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "desktop-connector:", err)
		stop()
		os.Exit(1)
	}
}

// run connects to the server on the Mac and forwards until ctx is done.
func run(ctx context.Context, cfg *config) error {
	addresses, err := tunnelAddresses(cfg.addr)
	if err != nil {
		return fmt.Errorf("-addr: %w", err)
	}

	// The service mode's API is on this end's tunnel address, which a TUN
	// device serves; without one, the stack serves it on 127.0.0.1.
	apiHost := addresses.localIP.String()
	var dest *dataplane.Destinations
	var gateway *dataplane.Gateway // the netstack data plane's bridge gateway, in service mode
	var dp dataplane.Dataplane
	var reporter dataplane.Reporter
	switch cfg.dataplaneName {
	case dataplane.NameTun:
		tun, err := dataplane.NewTun(dataplane.TunConfig{Local: addresses.localIP, Peer: addresses.peer, Subnet: addresses.subnet, MTU: cfg.mtu})
		if err != nil {
			return err
		}
		fmt.Printf("interface => %v\n", tun.Name())
		dp, reporter = tun, tun
	case dataplane.NameNetstack:
		var localPorts []uint16
		if cfg.mode == tunnelMode {
			localPorts = []uint16{uint16(cfg.httpPort)}
		}
		stack, err := dataplane.NewNetstack(dataplane.NetstackConfig{
			Local: addresses.local, Prefix: addresses.prefix, MTU: cfg.mtu,
			LocalPorts: localPorts, Allowed: cfg.allow,
		})
		if err != nil {
			return err
		}
		if why := stack.EchoOff(); why != "" {
			fmt.Printf("[DATAPLANE] netstack: pings are not relayed (%s)\n", why)
		}
		fmt.Println("[DATAPLANE] netstack: sessions end here and are connected to their destinations locally")
		dp, reporter, dest = stack, stack, stack.Destinations()
		apiHost = "127.0.0.1"
		if cfg.mode == tunnelMode {
			// The pairs come with the desired state, which the service mode serves.
			var err error
			if gateway, err = dataplane.NewGateway(dataplane.GatewayConfig{Reprobe: cfg.gatewayReprobe}, nil); err != nil {
				return err
			}
			if err := gateway.Start(ctx); err != nil {
				return err
			}
			defer gateway.Close()
			fmt.Printf("[DATAPLANE] netstack: containers of paired networks reach each other through the bridges' gateway\n")
		}
	}
	defer dp.Close()

	udp, err := tunnel.Dial(net.JoinHostPort(cfg.host, fmt.Sprint(cfg.port)))
	if err != nil {
		return fmt.Errorf("failed to dial %s:%d: %w", cfg.host, cfg.port, err)
	}
	defer udp.Close()
	fmt.Printf("local => %s\n", udp.LocalAddr())
	fmt.Printf("remote => %s:%d\n", cfg.host, cfg.port)
	if err := udp.SendHello(); err != nil {
		return fmt.Errorf("handshake with %s:%d: %w", cfg.host, cfg.port, err)
	}
	heartbeat := time.Duration(cfg.heartbeatMs) * time.Millisecond
	go udp.KeepAlive(ctx, heartbeat, heartbeat)

	in, out := make(chan []byte, 64), make(chan []byte, 512)
	go dp.Run(ctx, in, out)
	go send(ctx, udp, out)

	controls := newLegacyControls(addresses.localIP)
	if cfg.mode == tunnelMode {
		linkMgr := NewLinkManager()
		reconciler := NewAutoReconciler(linkMgr, dest, gateway)
		reconciler.Start()
		server := NewVMHTTPServer(linkMgr, reconciler, apiHost, cfg.httpPort, cfg.dataplaneName, reporter, dockerapi.NewInventory(cfg.dockerSocket, inventoryTTL), gateway)
		if err := server.Start(); err != nil {
			fmt.Printf("HTTP API 启动失败: %v（继续运行隧道）\n", err)
		} else {
			fmt.Printf("[MODE] service 模式已启动: HTTP API http://%s:%d\n", apiHost, cfg.httpPort)
		}
		// SIGHUP: minikube is up (systemctl reload): look again, now.
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			for range hup {
				fmt.Println("[SIGNAL] 收到 SIGHUP，重置 kubectl 检查并触发 reconcile")
				ResetKubectlCheck()
				_ = reconciler.Reconcile("sighup-reload")
			}
		}()
	} else {
		fmt.Println("[MODE] container 模式（向后兼容，无 HTTP API）")
	}

recv:
	for {
		d, err := udp.Recv()
		if err != nil {
			if ctx.Err() != nil {
				break recv
			}
			fmt.Printf("failed read udp msg, error: %v\n", err)
			time.Sleep(100 * time.Millisecond) // the socket fails: do not spin
			continue
		}
		switch d.Kind {
		case tunnel.Packet:
			// The buffer is the tunnel's to reuse: the data plane keeps a copy.
			select {
			case <-ctx.Done():
				break recv
			case in <- append([]byte(nil), d.Packet...):
			}
		case tunnel.Control:
			controls.apply(d.Commands())
		}
	}
	<-ctx.Done()
	return nil
}

// send writes what the data plane gives to the tunnel until ctx is done.
func send(ctx context.Context, udp *tunnel.Conn, out <-chan []byte) {
	for {
		select {
		case <-ctx.Done():
			return
		case pkt := <-out:
			if err := udp.SendPacket(pkt); err != nil && ctx.Err() == nil {
				fmt.Printf("udp write error: %v\n", err)
			}
		}
	}
}

// tunnelAddresses reads -addr: this end's tunnel address and its network,
// the host's address at the other end of the point-to-point link, and the
// device's forms of the same for the kernel data plane.
func tunnelAddresses(cidr string) (a tunnelAddress, err error) {
	localIP, subnet, err := net.ParseCIDR(cidr)
	if err != nil || localIP.To4() == nil {
		return tunnelAddress{}, fmt.Errorf("%q: %w (an IPv4 CIDR is wanted)", cidr, err)
	}
	localIP = localIP.To4()
	local, _ := netip.AddrFromSlice(localIP)
	local = local.Unmap() // AddrFromSlice gives an IPv4-mapped IPv6 address
	ones, _ := subnet.Mask.Size()
	// The host's address: the other end of the link.
	peer := net.IP(append([]byte(nil), localIP...))
	peer[3]++
	return tunnelAddress{
		local:   local,
		prefix:  netip.PrefixFrom(local, ones).Masked(),
		localIP: localIP,
		subnet:  subnet,
		peer:    peer,
	}, nil
}

// tunnelAddress is what -addr says, for both data planes.
type tunnelAddress struct {
	local   netip.Addr // as the stack takes it
	prefix  netip.Prefix
	localIP net.IP // as the TUN device takes it
	subnet  *net.IPNet
	peer    net.IP
}
