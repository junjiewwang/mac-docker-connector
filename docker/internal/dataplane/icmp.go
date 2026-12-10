package dataplane

import (
	"encoding/binary"
	"net/netip"
)

const (
	icmpEchoRequest = 8
	icmpEchoReply   = 0

	// ipv4Header is the length of an IPv4 header without options.
	ipv4Header = 20
	// icmpHeader is the length of an ICMP header: type, code, checksum and,
	// for echo, the id and the sequence number.
	icmpHeader = 8
)

// echo is one echo request: where it goes and comes from, and what it says.
type echo struct {
	src, dst netip.Addr
	id, seq  uint16
	payload  []byte
}

// parseEchoRequest reads the host's echo request packet. It refuses what is
// not an unfragmented IPv4 packet carrying an echo request.
func parseEchoRequest(pkt []byte) (echo, bool) {
	if len(pkt) < ipv4Header+icmpHeader || pkt[0]>>4 != 4 || pkt[9] != 1 {
		return echo{}, false
	}
	hl := int(pkt[0]&0x0f) * 4
	if hl < ipv4Header || len(pkt) < hl+icmpHeader || pkt[6]&0x1f != 0 || pkt[7] != 0 || pkt[6]&0x20 != 0 {
		return echo{}, false
	}
	total := int(pkt[2])<<8 | int(pkt[3])
	if total > len(pkt) || total < hl+icmpHeader {
		total = len(pkt)
	}
	if total < hl+icmpHeader || pkt[hl] != icmpEchoRequest || pkt[hl+1] != 0 {
		return echo{}, false
	}
	return echo{
		src:     netip.AddrFrom4([4]byte(pkt[12:16])),
		dst:     netip.AddrFrom4([4]byte(pkt[16:20])),
		id:      binary.BigEndian.Uint16(pkt[hl+4:]),
		seq:     binary.BigEndian.Uint16(pkt[hl+6:]),
		payload: pkt[hl+icmpHeader : total],
	}, true
}

// echoReply is the host's echo request answered: the same header, with the
// addresses swapped, and what the destination echoed back as the payload.
func echoReply(request, payload []byte) []byte {
	hl := int(request[0]&0x0f) * 4
	reply := make([]byte, 0, hl+icmpHeader+len(payload))
	reply = append(reply, request[:hl]...)
	reply = append(reply, icmpEchoReply, 0, 0, 0)
	reply = append(reply, request[hl+4:hl+8]...)
	reply = append(reply, payload...)
	copy(reply[12:16], request[16:20]) // source: where the request went
	copy(reply[16:20], request[12:16]) // destination: where it came from
	reply[8] = 64
	reply[10], reply[11] = 0, 0
	putChecksum(reply[10:12], checksum(reply[:20]))
	putChecksum(reply[hl+2:hl+4], checksum(reply[hl:]))
	return reply
}

// echoRequest is what the relayer asks the destination: its id and sequence
// number, and the host's payload, as the destination echoes it back.
func echoRequest(id, seq uint16, payload []byte) []byte {
	req := make([]byte, icmpHeader+len(payload))
	req[0] = icmpEchoRequest
	binary.BigEndian.PutUint16(req[4:6], id)
	binary.BigEndian.PutUint16(req[6:8], seq)
	copy(req[8:], payload)
	putChecksum(req[2:4], checksum(req))
	return req
}

func putChecksum(b []byte, sum uint16) {
	binary.BigEndian.PutUint16(b, sum)
}

// checksum is the ones' complement sum IPv4 and ICMP headers end with; the
// field it is written to is zero while it is computed.
func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 != 0 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
