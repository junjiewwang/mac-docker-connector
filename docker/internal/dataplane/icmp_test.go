package dataplane

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

var (
	hostAddr  = netip.MustParseAddr("192.168.252.2")
	ctrAddr   = netip.MustParseAddr("172.19.0.5")
	otherAddr = netip.MustParseAddr("10.96.0.10")
)

// testIPv4 is an IPv4 packet, with its checksum computed. flags is the byte of
// the DF flag and the fragment offset's high bits; fragOff the rest of it.
func testIPv4(src, dst netip.Addr, proto byte, flags byte, fragOff byte, payload []byte) []byte {
	pkt := make([]byte, 20+len(payload))
	pkt[0], pkt[1] = 0x45, 0
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	binary.BigEndian.PutUint16(pkt[4:6], 0x1234)
	pkt[6], pkt[7], pkt[8], pkt[9] = flags, fragOff, 64, proto
	srcBytes, dstBytes := src.As4(), dst.As4()
	copy(pkt[12:16], srcBytes[:])
	copy(pkt[16:20], dstBytes[:])
	copy(pkt[20:], payload)
	putChecksum(pkt[10:12], checksum(pkt[:20]))
	return pkt
}

func icmpMessage(typ, code byte, id, seq uint16, payload []byte) []byte {
	m := make([]byte, 8+len(payload))
	m[0], m[1] = typ, code
	binary.BigEndian.PutUint16(m[4:6], id)
	binary.BigEndian.PutUint16(m[6:8], seq)
	copy(m[8:], payload)
	putChecksum(m[2:4], checksum(m))
	return m
}

// testICMP is an ICMP packet without DF, and not a fragment.
func testICMP(src, dst netip.Addr, message []byte) []byte {
	return testIPv4(src, dst, 1, 0, 0, message)
}

// validChecksums says an IPv4 packet's header checksum, and its ICMP
// message's, are right.
func validChecksums(t *testing.T, pkt []byte) {
	t.Helper()
	hl := int(pkt[0]&0x0f) * 4
	hdr := append([]byte(nil), pkt[:hl]...)
	hdr[10], hdr[11] = 0, 0
	if got, want := checksum(hdr), binary.BigEndian.Uint16(pkt[10:12]); got != want {
		t.Errorf("IPv4 checksum = %#04x, want %#04x", want, got)
	}
	if pkt[9] == 1 {
		if got := checksum(pkt[hl:]); got != 0 {
			t.Errorf("ICMP checksum is wrong: the message sums to %#04x", got)
		}
	}
}

func echoRequestPacket(src, dst netip.Addr, id, seq uint16, payload string, flags byte) []byte {
	return testIPv4(src, dst, 1, flags, 0, icmpMessage(icmpEchoRequest, 0, id, seq, []byte(payload)))
}

func TestParseEchoRequestReadsTheRequest(t *testing.T) {
	payload := "0123456789abcdef"
	pkt := echoRequestPacket(hostAddr, ctrAddr, 0xb504, 3, payload, 0x40)

	e, ok := parseEchoRequest(pkt)
	if !ok {
		t.Fatal("not parsed as an echo request")
	}
	if e.src != hostAddr || e.dst != ctrAddr || e.id != 0xb504 || e.seq != 3 || string(e.payload) != payload {
		t.Errorf("parsed %+v", e)
	}
}

func TestParseEchoRequestRefusesWhatItCannotRelay(t *testing.T) {
	for name, pkt := range map[string][]byte{
		"with more fragments following": echoRequestPacket(hostAddr, ctrAddr, 1, 0, "x", 0x20),
		"too short":                     echoRequestPacket(hostAddr, ctrAddr, 1, 0, "x", 0)[:26],
		"IPv6":                          append([]byte{0x60}, echoRequestPacket(hostAddr, ctrAddr, 1, 0, "x", 0)[1:]...),
		"not ICMP":                      testIPv4(hostAddr, ctrAddr, 6, 0, 0, icmpMessage(8, 0, 1, 0, nil)),
		"an echo reply":                 testICMP(hostAddr, ctrAddr, icmpMessage(icmpEchoReply, 0, 1, 0, []byte("x"))),
		"an unreachable":                testICMP(hostAddr, ctrAddr, icmpMessage(3, 3, 1, 0, []byte("x"))),
	} {
		if _, ok := parseEchoRequest(pkt); ok {
			t.Errorf("%s: parsed as an echo request", name)
		}
	}
}

// The reply used to go out with the IP checksum of the request left in it, and
// never reached the Mac: the request's header is only the start of the reply.
func TestEchoReplyHasValidChecksumsAndMirrorsTheRequestHeader(t *testing.T) {
	for _, flags := range []byte{0x00, 0x40} {
		request := echoRequestPacket(hostAddr, ctrAddr, 0xb504, 0, "host payload", flags)
		request[1] = 0x10 // ECN markings travel with the packet

		reply := echoReply(request, []byte("container echo"))

		validChecksums(t, reply)
		if got := binary.BigEndian.Uint16(reply[4:6]); got != 0x1234 {
			t.Errorf("IP id = %#04x, want the request's", got)
		}
		if reply[1] != 0x10 || reply[6] != flags {
			t.Errorf("TOS = %#x, flags = %#x: want the request's 0x10 and %#x", reply[1], reply[6], flags)
		}
		hl := int(reply[0]&0x0f) * 4
		if reply[hl] != icmpEchoReply || string(reply[hl+8:]) != "container echo" {
			t.Errorf("ICMP part = % x", reply[hl:])
		}
		if id, seq := binary.BigEndian.Uint16(reply[hl+4:]), binary.BigEndian.Uint16(reply[hl+6:]); id != 0xb504 || seq != 0 {
			t.Errorf("reply id, seq = %d, %d: want the host's 0xb504, 0", id, seq)
		}
	}
}

func TestEchoReplySwapsTheAddresses(t *testing.T) {
	request := echoRequestPacket(hostAddr, ctrAddr, 1, 1, "x", 0)

	reply := echoReply(request, []byte("x"))

	if src, dst := netip.AddrFrom4([4]byte(reply[12:16])), netip.AddrFrom4([4]byte(reply[16:20])); src != ctrAddr || dst != hostAddr {
		t.Errorf("reply is %s -> %s, want %s -> %s", src, dst, ctrAddr, hostAddr)
	}
}

// A raw socket does not compute it: a request sent with a zero checksum was
// dropped by the container, and the ping got no reply.
func TestEchoRequestCarriesAValidChecksum(t *testing.T) {
	req := echoRequest(echoRelayID, 7, []byte("payload"))

	if got := checksum(req); got != 0 {
		t.Errorf("the request sums to %#04x: its checksum is wrong", got)
	}
	if req[0] != icmpEchoRequest || binary.BigEndian.Uint16(req[4:6]) != echoRelayID || binary.BigEndian.Uint16(req[6:8]) != 7 || string(req[8:]) != "payload" {
		t.Errorf("request = % x", req)
	}
}
