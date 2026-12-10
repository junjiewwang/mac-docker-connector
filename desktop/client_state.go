package main

import (
	"sync/atomic"
	"time"
)

// A VM-side heartbeat only goes out while the tunnel is idle, so any inbound
// datagram (heartbeat, control or IP packet) is the evidence of a live client.
// clientIdle is three heartbeats, the same threshold the health check used.
const clientIdle = 15 * time.Second

var lastActivity atomic.Int64

func noteClientActivity() { lastActivity.Store(time.Now().UnixNano()) }

func clearClient() {
	cli = nil
	lastActivity.Store(0)
}

func clientConnected() bool {
	last := lastActivity.Load()
	return cli != nil && last > 0 && time.Since(time.Unix(0, last)) <= clientIdle
}

// clientSession keeps client_addr as the last known address (useful when the
// peer went stale), while client_connected says whether that session is live.
func clientSession() (connected bool, addr, lastSeen string) {
	connected = clientConnected()
	if cli != nil {
		addr = cli.String()
	}
	if last := lastActivity.Load(); last > 0 {
		lastSeen = time.Unix(0, last).Format(time.RFC3339)
	}
	return connected, addr, lastSeen
}
