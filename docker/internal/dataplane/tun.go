package dataplane

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"desktop-connector/internal/infra"

	"github.com/songgao/water"
)

// TunConfig configures the kernel data plane.
type TunConfig struct {
	// Local is this end's tunnel address and Peer the host's: the two ends
	// of the link on the device.
	Local, Peer net.IP
	// Subnet is the tunnel network, routed through the device.
	Subnet *net.IPNet
	// MTU of the device.
	MTU int
}

// Tun is the data plane the connector always had: a kernel TUN device the
// packets are written to and read from, for the kernel to route as its
// routing table and firewall allow. It needs NET_ADMIN and /dev/net/tun.
type Tun struct {
	iface *water.Interface

	stats Stats
}

// NewTun creates and configures the device.
func NewTun(cfg TunConfig) (*Tun, error) {
	if cfg.MTU <= 0 {
		cfg.MTU = MTU
	}
	if err := ensureTunDevice(); err != nil {
		return nil, fmt.Errorf("tun: %w", err)
	}
	iface, err := water.New(water.Config{DeviceType: water.TUN})
	if err != nil {
		return nil, fmt.Errorf("tun device: %w", err)
	}
	name := iface.Name()
	for _, step := range []struct {
		what string
		args []string
	}{
		{"set the device up", []string{"ip", "link", "set", "dev", name, "up", "mtu", fmt.Sprint(cfg.MTU), "qlen", "100"}},
		{"give it its address", []string{"ip", "addr", "add", "dev", name, "local", cfg.Local.String(), "peer", cfg.Peer.String()}},
		{"route the tunnel network", []string{"ip", "route", "add", cfg.Subnet.String(), "via", cfg.Peer.String(), "dev", name}},
	} {
		if err := infra.Silent(step.args...); err != nil {
			_ = iface.Close()
			return nil, fmt.Errorf("tun: %s: %w", step.what, err)
		}
	}
	return &Tun{iface: iface}, nil
}

// Name is the device's, in the host's network namespace.
func (t *Tun) Name() string { return t.iface.Name() }

// Stats counts the packets that crossed the device.
func (t *Tun) Stats() StatsView { return t.stats.View() }

// Close closes the device, which also ends its reads.
func (t *Tun) Close() { _ = t.iface.Close() }

// Run forwards until ctx is done. Packets the host sent arrive on in; what the
// kernel routed into the device goes out on out.
func (t *Tun) Run(ctx context.Context, in <-chan []byte, out chan<- []byte) error {
	go t.read(ctx, out)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case pkt := <-in:
			t.stats.In.Add(1)
			if _, err := t.iface.Write(pkt); err != nil {
				t.stats.Dropped.Add(1)
			}
		}
	}
}

func (t *Tun) read(ctx context.Context, out chan<- []byte) {
	buf := make([]byte, 65535)
	for {
		n, err := t.iface.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(50 * time.Millisecond) // the device fails: do not spin
			continue
		}
		pkt := append([]byte(nil), buf[:n]...)
		select {
		case <-ctx.Done():
			return
		case out <- pkt:
			t.stats.Out.Add(1)
		}
	}
}

// ensureTunDevice makes /dev/net/tun exist where the container lacks it.
func ensureTunDevice() error {
	if _, err := os.Stat("/dev/net"); err != nil {
		if err := os.Mkdir("/dev/net", os.ModePerm); err != nil {
			return err
		}
	}
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		return infra.Silent("mknod", "/dev/net/tun", "c", "10", "200")
	}
	return nil
}
