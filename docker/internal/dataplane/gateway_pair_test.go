package dataplane

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type pairCase struct {
	t     *testing.T
	probe *pairProbe
	notes []string
}

func newPairCase(t *testing.T) *pairCase {
	t.Helper()
	c := &pairCase{t: t}
	c.probe = &pairProbe{key: pairKey{netA, netB}, note: func(format string, args ...any) {
		c.notes = append(c.notes, fmt.Sprintf(format, args...))
	}}
	return c
}

const (
	testReprobe = time.Second
	testHold    = 50 * time.Millisecond
)

var synOfA = flowKey{src: [4]byte{172, 17, 0, 3}, dst: [4]byte{172, 19, 0, 5}, sport: 40000, dport: 80}
var synOfC = flowKey{src: [4]byte{172, 17, 0, 9}, dst: [4]byte{172, 19, 0, 5}, sport: 40001, dport: 80}

func TestAPairIsUntestedUntilItsHeldSYNSaysTheKernelDrops(t *testing.T) {
	c := newPairCase(t)
	p := c.probe
	if !p.takes() { // a datagram of an untested pair goes through: the test needs a SYN
		t.Error("an untested pair is not taken")
	}
	if got := p.segment(synOfA, false, testReprobe, testHold); got != segmentDrop {
		t.Errorf("a segment of an untested pair = %v, want dropped", got)
	}
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentHold {
		t.Fatalf("the first SYN = %v, want held", got)
	}
	if view := p.view(); !view.Testing || view.State != "untested" || view.Since != "" {
		t.Errorf("under the test = %+v", view)
	}
	// A SYN while one is held is not another test: its retransmission, or another flow's.
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentDrop {
		t.Errorf("the retransmission = %v, want dropped", got)
	}
	if got := p.segment(synOfC, true, testReprobe, testHold); got != segmentDrop {
		t.Errorf("another flow's SYN during the test = %v, want dropped", got)
	}
	// An ACK of some other flow is no evidence.
	p.acknowledged(synOfC)
	if view := p.view(); !view.Testing {
		t.Errorf("another flow's ACK ended the test: %+v", view)
	}
	if !p.test(testHold) {
		t.Fatal("the gateway did not take the pair over")
	}
	view := p.view()
	if view.State != "dropped" || view.Testing || view.Since == "" || !strings.Contains(view.Evidence, "held SYN") {
		t.Errorf("after the test = %+v", view)
	}
	if notes := c.notes; len(notes) != 1 || !strings.Contains(notes[0], "172.17.0.0/16 -> 172.19.0.0/16: dropped") {
		t.Errorf("notes = %q", notes)
	}

	// Known to be dropped: everything goes through, and no SYN is held until the reprobe is over.
	if !p.takes() {
		t.Error("a dropped pair is not taken")
	}
	if got := p.segment(synOfA, false, testReprobe, testHold); got != segmentPass {
		t.Errorf("a segment of a dropped pair = %v, want passed", got)
	}
	if got := p.segment(synOfC, true, testReprobe, testHold); got != segmentPass {
		t.Errorf("a SYN before the reprobe = %v, want passed", got)
	}
	p.retest()
	if got := p.segment(synOfC, true, testReprobe, testHold); got != segmentHold {
		t.Errorf("a SYN after a retest = %v, want held", got)
	}
	if !p.test(testHold) {
		t.Error("the gateway did not take the pair over again")
	}
	if notes := c.notes; len(notes) != 1 {
		t.Errorf("the same state was noted again: %q", notes)
	}
}

func TestTheACKOfAHeldSYNSaysTheKernelForwardsAndEndsTheTest(t *testing.T) {
	c := newPairCase(t)
	p := c.probe
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentHold {
		t.Fatalf("the SYN = %v, want held", got)
	}
	p.acknowledged(synOfA)
	if p.test(testHold) {
		t.Fatal("the held SYN went on although the kernel forwards")
	}
	view := p.view()
	if view.State != "forwarded" || view.Testing || !strings.Contains(view.Evidence, "held connection") {
		t.Errorf("pair = %+v, want forwarded", view)
	}
	// Where the kernel forwards, the gateway stays out, until the reprobe.
	if p.takes() {
		t.Error("a forwarded pair is taken")
	}
	if got := p.segment(synOfA, false, testReprobe, testHold); got != segmentDrop {
		t.Errorf("a segment = %v, want dropped", got)
	}
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentDrop {
		t.Errorf("a SYN before the reprobe = %v, want dropped", got)
	}
	p.retest()
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentHold {
		t.Errorf("a SYN after the reprobe = %v, want held", got)
	}
	// This time nothing came of it.
	if !p.test(testHold) {
		t.Fatal("the gateway did not take the pair over")
	}
	if view := p.view(); view.State != "dropped" {
		t.Errorf("pair = %+v, want dropped", view)
	}
	if notes := c.notes; len(notes) != 2 {
		t.Errorf("notes = %q, want one per change", notes)
	}
}

func TestAReplyThatPassedAndAnICMPErrorDecideAPairWithoutATest(t *testing.T) {
	c := newPairCase(t)
	p := c.probe
	p.replyPassed("172.17.0.3")
	if view := p.view(); view.State != "forwarded" || !strings.Contains(view.Evidence, "172.17.0.3 reached a container") || view.Testing {
		t.Errorf("pair = %+v, want forwarded", view)
	}
	p.refused("172.19.0.5")
	if view := p.view(); view.State != "rejected" || !strings.Contains(view.Evidence, "ICMP error") {
		t.Errorf("pair = %+v, want rejected", view)
	}
	if p.takes() {
		t.Error("a rejected pair is taken")
	}
	// Evidence in the middle of a test ends it: the held SYN is the kernel's.
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentHold {
		t.Fatalf("the SYN after the reprobe = %v, want held", got)
	}
	p.refused("172.19.0.5")
	if p.test(testHold) {
		t.Error("the held SYN went on although the kernel refuses")
	}
	if view := p.view(); view.Testing || view.State != "rejected" {
		t.Errorf("pair = %+v", view)
	}
	if notes := c.notes; len(notes) != 2 { // forwarded, then rejected: the refused again is no change
		t.Errorf("notes = %q, want one per change", notes)
	}
}

func TestAPairStateIsNamedAsTheStatusShowsIt(t *testing.T) {
	for state, want := range map[pairState]string{pairUntested: "untested", pairDropped: "dropped", pairForwarded: "forwarded", pairRejected: "rejected"} {
		if got := state.String(); got != want {
			t.Errorf("%d = %q, want %q", state, got, want)
		}
	}
}

// The zero key is no connection, as no container's source address is all
// zeros: an ACK "of it" tells nothing.
func TestAnACKOfNoConnectionTellsNothing(t *testing.T) {
	p := &pairProbe{key: pairKey{netA, netB}}
	if got := p.segment(synOfA, true, testReprobe, testHold); got != segmentHold {
		t.Fatalf("the SYN = %v, want held", got)
	}
	p.acknowledged(noFlow)
	if !p.test(testHold) {
		t.Error("the test ended on an ACK of no connection")
	}
	if view := p.view(); view.State != "dropped" {
		t.Errorf("pair = %+v", view)
	}
}
