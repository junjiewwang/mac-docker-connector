package dataplane

import (
	"bytes"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"
)

// loInterface is the loopback interface as the system lists it, with an
// address of its own; ok is false where there is none.
func loInterface() (Interface, bool) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return Interface{}, false
	}
	for _, iface := range ifaces {
		if iface.Name == "lo" {
			return Interface{Name: iface.Name, Index: iface.Index, MTU: iface.MTU, MAC: make(net.HardwareAddr, 6),
				Address: netip.PrefixFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 8)}, true
		}
	}
	return Interface{}, false
}

// The raw socket is of Linux, and takes NET_RAW: this is where it is read. It
// sends on the loopback interface and reads the same frame back, whole, and
// its receive wakes on its own now and then, to let its reader see whether it
// is done. Nothing is here without NET_RAW.
func TestARawWireSendsAndReadsBackWholeAndWakesWhenIdle(t *testing.T) {
	loop, ok := loInterface()
	if !ok {
		t.Skip("no loopback interface here")
	}
	w, err := newRawWire(loop)
	if err != nil {
		t.Skip("no raw socket here:", err)
	}
	defer w.close()

	frame := eth(macOfA, macA, tcpPacket(aAddr, bAddr, 40000, 80, 100, 0, flagSYN, nil))
	if err := w.send(frame); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65536)
	deadline := time.Now().Add(2 * time.Second)
	for {
		n, _, err := w.receive(buf)
		if err != nil {
			if err == errWireIdle && time.Now().Before(deadline) {
				continue
			}
			t.Fatalf("receive: %v", err)
		}
		if bytes.Equal(buf[:n], frame) {
			break // lo carries the host's other traffic too: ours was still to come
		}
	}
	if time.Now().After(deadline) {
		t.Fatal("the frame sent was not read back within 2 s")
	}

	start, err := time.Now(), error(nil)
	for err == nil {
		if time.Since(start) > 3*wireIdle {
			t.Fatal("the receive did not wake on its own")
		}
		_, _, err = w.receive(buf)
	}
	if err != errWireIdle {
		t.Fatalf("a receive that nothing ended = %v, want %v", err, errWireIdle)
	}
	if waited := time.Since(start); waited < wireIdle/2 {
		t.Errorf("the receive gave up after %v, want about %v", waited, wireIdle)
	}
}

// TestARawWireOnABridge runs only where DCN_TEST_BRIDGE names an interface of
// this host, with NET_RAW: it writes one frame on it and tells what it read
// back of that frame. The gateway tells the host's frames by their packet
// type, and a frame this process wrote must never read as one that came in
// from a port, or it would be taken for the kernel's own forwarding. The
// loopback is no place to see that: a frame on it is delivered as received.
//
// The frame is a broadcast nobody answers: a discard request from 0.0.0.0.
func TestARawWireOnABridgeNeverReadsItsOwnFrameAsIncoming(t *testing.T) {
	name := os.Getenv("DCN_TEST_BRIDGE")
	if name == "" {
		t.Skip("DCN_TEST_BRIDGE does not name an interface to write on")
	}
	ifaces, err := hostInterfaces()
	if err != nil {
		t.Fatal(err)
	}
	var bridge Interface
	for _, iface := range ifaces {
		if iface.Name == name {
			bridge = iface
			break
		}
	}
	if bridge.Name == "" {
		t.Skipf("no interface %q among the host's", name)
	}
	w, err := newRawWire(bridge)
	if err != nil {
		t.Skip("no raw socket here:", err)
	}
	defer w.close()

	broadcast, _ := net.ParseMAC("ff:ff:ff:ff:ff:ff")
	frame := eth(broadcast, bridge.MAC, udpPacket(netip.AddrFrom4([4]byte{}), netip.MustParseAddr("255.255.255.255"), 40000, 9, []byte("discard")))
	if err := w.send(frame); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65536)
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); {
		n, outgoing, err := w.receive(buf)
		if err != nil {
			if err == errWireIdle {
				continue
			}
			t.Fatalf("receive: %v", err)
		}
		if !bytes.Equal(buf[:n], frame) {
			continue // the bridge's other traffic
		}
		if !outgoing {
			t.Fatalf("%s: the frame this process wrote was read back as incoming", name)
		}
		t.Logf("%s: the frame this process wrote was read back as outgoing", name)
		return
	}
	t.Logf("%s: the frame this process wrote was not read back at all", name)
}
