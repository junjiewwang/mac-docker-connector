package dataplane

import (
	"fmt"
	"net/netip"
	"sync"
	"time"
)

// flowKey is one TCP connection as its endpoints name it: the four parts of
// every segment of it.
type flowKey struct {
	src, dst     [4]byte
	sport, dport uint16
}

// noFlow is the zero key: no real connection has it, as no source address is
// all zeros.
var noFlow flowKey

// pairState is what the kernel does with traffic from one network to another.
type pairState int32

const (
	pairUntested  pairState = iota // no SYN has told yet
	pairDropped                    // the kernel drops it: the gateway answers
	pairForwarded                  // the kernel forwards it: the gateway stays out
	pairRejected                   // the kernel answers with an ICMP error: nothing works
)

func (s pairState) String() string {
	switch s {
	case pairDropped:
		return "dropped"
	case pairForwarded:
		return "forwarded"
	case pairRejected:
		return "rejected"
	}
	return "untested"
}

// pairKey is traffic from one network to another.
type pairKey struct {
	from, to netip.Prefix
}

// pairProbe is one direction of a network pair: what the kernel does with it,
// as the last SYN held back for a test told.
//
// The gateway is only safe to answer where the kernel drops: where the kernel
// forwards, the destination would answer too and the container would get both
// answers; where the kernel answers with an ICMP error, the container has
// given up already.
type pairProbe struct {
	key pairKey
	// note says, once per change, what the pair was decided to be and why.
	note func(format string, args ...any)

	mu       sync.Mutex
	state    pairState
	since    time.Time     // when the state was set
	evidence string        // what set it
	probed   time.Time     // when the last test began
	testing  flowKey       // the flow whose SYN is held for a test, noFlow when none
	seen     chan struct{} // closed when evidence comes in during a test
}

// A segment's way, as pairProbe.segment tells it.
type segmentWay int

const (
	segmentPass segmentWay = iota // on to the stack
	segmentDrop                   // the gateway stays out
	segmentHold                   // held back for a test: test decides
)

// takes says whether the gateway answers traffic of the pair now. A datagram
// or a ping has no handshake to hold back, so one of an untested pair goes
// through, and what the kernel did with its own copy tells.
func (p *pairProbe) takes() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state == pairUntested || p.state == pairDropped
}

// segment says what happens to a TCP segment from a container. A SYN is
// passed on where the kernel is known to drop; elsewhere it is held back for
// a test, the first of a pair and again once every reprobe. Any other segment
// is passed on only where the gateway answers.
func (p *pairProbe) segment(flow flowKey, syn bool, reprobe, hold time.Duration) segmentWay {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !syn {
		if p.state == pairDropped {
			return segmentPass
		}
		return segmentDrop
	}
	switch p.state {
	case pairDropped, pairForwarded, pairRejected:
		due := now.Sub(p.probed) >= reprobe
		if !due {
			if p.state == pairDropped {
				return segmentPass
			}
			return segmentDrop
		}
	default: // untested, and a SYN may already be held
		if p.testing != noFlow && now.Sub(p.probed) < 2*hold {
			return segmentDrop // its retransmission, or another flow during the test
		}
	}
	p.probed, p.testing = now, flow
	p.seen = make(chan struct{})
	return segmentHold
}

// test is what becomes of the SYN held back: true once the hold is over
// without evidence, when the gateway takes the pair and answers the SYN; false
// on evidence that the kernel handles the traffic itself.
func (p *pairProbe) test(hold time.Duration) bool {
	timer := time.NewTimer(hold)
	defer timer.Stop()
	p.mu.Lock()
	seen := p.seen
	p.mu.Unlock()
	select {
	case <-seen:
		return false
	case <-timer.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-seen:
		return false // the evidence was in as the hold ran out
	default:
	}
	p.testing = noFlow
	p.decide(pairDropped, "no answer from the kernel to the held SYN")
	return true
}

// The held SYN went on: the kernel forwarded it and something answered.
func (p *pairProbe) acknowledged(flow flowKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.testing == flow { // only the flow under test matches itself
		p.decide(pairForwarded, "the container went on with the held connection: the kernel forwarded the SYN and the destination answered")
		p.settle()
	}
}

// A reply reached a container of the from network from the to network by the
// kernel's own forwarding.
func (p *pairProbe) replyPassed(what string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decide(pairForwarded, fmt.Sprintf("%s reached a container of %s by the kernel's own forwarding", what, p.key.from))
	p.settle()
}

// The kernel refused traffic of the pair with an ICMP error.
func (p *pairProbe) refused(what string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decide(pairRejected, fmt.Sprintf("the kernel answered %s with an ICMP error", what))
	p.settle()
}

// retest asks for a test on the next SYN, whatever the state is.
func (p *pairProbe) retest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probed = time.Time{}
}

// settle ends a test in flight: the evidence decides, and the held SYN is
// left to the kernel.
func (p *pairProbe) settle() {
	if p.testing != noFlow {
		close(p.seen)
		p.testing = noFlow
	}
}

// decide sets the state to what the evidence says, and notes it when that is
// news.
func (p *pairProbe) decide(state pairState, evidence string) {
	p.evidence = evidence
	if p.state == state {
		return
	}
	p.state, p.since = state, time.Now()
	if p.note != nil {
		p.note("%s -> %s: %s (%s)", p.key.from, p.key.to, state, evidence)
	}
}

// PairView is a pair as the status reports it.
type PairView struct {
	From     string `json:"from"`
	To       string `json:"to"`
	State    string `json:"state"`
	Since    string `json:"since,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Testing  bool   `json:"testing"`
}

func (p *pairProbe) view() PairView {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := PairView{From: p.key.from.String(), To: p.key.to.String(), State: p.state.String(), Evidence: p.evidence, Testing: p.testing != noFlow}
	if !p.since.IsZero() {
		v.Since = p.since.Format(time.RFC3339)
	}
	return v
}
