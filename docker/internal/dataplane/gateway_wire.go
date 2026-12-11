package dataplane

// wire is a bridge's link: frames of the bridge in, frames to it out. A
// bridge's own is the raw socket bound to it; a test's is an in-memory one.
type wire interface {
	// receive reads one frame into p and says whether the host sent it (as
	// the kernel does to a container, or as this link's own writer may have
	// looped it back): otherwise it came in from a port, which is where the
	// containers are. A read that timed out, to let its reader see whether it
	// is done, is errWireIdle.
	receive(p []byte) (n int, outgoing bool, err error)
	// send writes a frame on the bridge.
	send(frame []byte) error
	close() error
}
