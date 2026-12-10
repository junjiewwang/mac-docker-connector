package infra

import (
	"errors"
	"strings"
	"testing"
)

// fakeRunner records every command and answers with the next scripted reply.
type fakeRunner struct {
	calls   []string
	replies []reply
}

type reply struct {
	stdout, stderr string
	err            error
}

func (f *fakeRunner) Run(name string, args ...string) ([]byte, []byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	if len(f.replies) == 0 {
		return nil, nil, errors.New("no scripted reply")
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return []byte(r.stdout), []byte(r.stderr), r.err
}

func withFakeRunner(t *testing.T, replies ...reply) *fakeRunner {
	t.Helper()
	f := &fakeRunner{replies: replies}
	previous := SwapRunner(f)
	t.Cleanup(func() { SwapRunner(previous) })
	return f
}

func TestCombinedReturnsWhatAFailedCommandPrinted(t *testing.T) {
	f := withFakeRunner(t, reply{stdout: "", stderr: "iptables: No chain/target/match by that name.\n", err: errors.New("exit status 1")})

	out, err := Combined("iptables", "-S", "FORWARD")

	if err == nil || out != "iptables: No chain/target/match by that name." {
		t.Fatalf("Combined = %q, %v; want the stderr and the error", out, err)
	}
	if want := "iptables -S FORWARD"; f.calls[0] != want {
		t.Fatalf("ran %q, want %q", f.calls[0], want)
	}
}

func TestOutputAndSilentReportOnlyTheirPart(t *testing.T) {
	f := withFakeRunner(t, reply{stdout: "out\n", stderr: "err\n"}, reply{stdout: "out\n", stderr: "err\n"})

	stdout, stderr, err := Output("ip", "route")
	if err != nil || stdout != "out" || stderr != "err" {
		t.Fatalf("Output = %q, %q, %v", stdout, stderr, err)
	}
	if err := Silent("ip", "link", "show", "tun0"); err != nil {
		t.Fatalf("Silent = %v", err)
	}
	if f.calls[1] != "ip link show tun0" {
		t.Fatalf("ran %q", f.calls[1])
	}
}

func TestAsRootGoesThroughSudoOnlyWhenNotRoot(t *testing.T) {
	f := withFakeRunner(t, reply{}, reply{})

	_, _ = CombinedAsRoot("iptables", "-t", "nat", "-S")
	_ = SilentAsRoot("ip", "route", "add", "10.0.0.0/8", "via", "10.0.0.1")

	wantPrefix := ""
	if !Root() {
		wantPrefix = "sudo "
	}
	for i, want := range []string{wantPrefix + "iptables -t nat -S", wantPrefix + "ip route add 10.0.0.0/8 via 10.0.0.1"} {
		if f.calls[i] != want {
			t.Fatalf("call %d = %q, want %q", i, f.calls[i], want)
		}
	}
}

func TestNoCommandIsAnErrorAndRunsNothing(t *testing.T) {
	f := withFakeRunner(t)

	if _, err := Combined(); err == nil {
		t.Fatal("Combined() = nil error")
	}
	if err := SilentAsRoot(); err == nil {
		t.Fatal("SilentAsRoot() = nil error")
	}
	if len(f.calls) != 0 {
		t.Fatalf("ran %v", f.calls)
	}
}
