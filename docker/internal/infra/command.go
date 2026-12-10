// Package infra runs the system commands the connector depends on: iptables,
// ip, docker, kubectl, systemctl.
package infra

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Debug logs every failed command with its arguments, as the old helpers did.
var Debug bool

// Runner runs one command and returns its two output streams. Tests replace it
// with one that records the commands instead of running them (SwapRunner).
type Runner interface {
	Run(name string, args ...string) (stdout, stderr []byte, err error)
}

type systemRunner struct{}

func (systemRunner) Run(name string, args ...string) ([]byte, []byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

var (
	runnerMu sync.Mutex
	runner   Runner = systemRunner{}
)

// SwapRunner replaces the runner and returns the previous one.
func SwapRunner(r Runner) (previous Runner) {
	runnerMu.Lock()
	defer runnerMu.Unlock()
	previous, runner = runner, r
	return previous
}

// CommandExists says whether a program is installed.
func CommandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// Root says whether this process runs as root, in which case no sudo is needed.
func Root() bool {
	return os.Getuid() == 0
}

// Combined runs a command and returns its two streams concatenated and trimmed,
// and the command's error. A command that fails still returns what it printed.
func Combined(args ...string) (string, error) {
	_, _, out, err := execute(false, args)
	return out, err
}

// CombinedAsRoot is Combined through sudo unless this process is already root.
func CombinedAsRoot(args ...string) (string, error) {
	_, _, out, err := execute(true, args)
	return out, err
}

// Output runs a command and returns its standard output and error, trimmed.
func Output(args ...string) (stdout, stderr string, err error) {
	stdout, stderr, _, err = execute(false, args)
	return stdout, stderr, err
}

// Silent runs a command and reports only whether it succeeded.
func Silent(args ...string) error {
	_, _, _, err := execute(false, args)
	return err
}

// SilentAsRoot is Silent through sudo unless this process is already root.
func SilentAsRoot(args ...string) error {
	_, _, _, err := execute(true, args)
	return err
}

func execute(asRoot bool, args []string) (stdout, stderr, combined string, err error) {
	if len(args) == 0 {
		return "", "", "", fmt.Errorf("infra: no command given")
	}
	name, argv := args[0], args[1:]
	if asRoot && !Root() {
		argv = append([]string{name}, argv...)
		name = "sudo"
	}
	runnerMu.Lock()
	current := runner
	runnerMu.Unlock()
	out, errOut, err := current.Run(name, argv...)
	if err != nil && Debug {
		fmt.Printf("[CMD] command failed: %s => %v\n", strings.Join(append([]string{name}, argv...), " "), err)
	}
	combined = strings.TrimSpace(string(out) + string(errOut))
	stdout = strings.TrimSpace(string(out))
	stderr = strings.TrimSpace(string(errOut))
	return stdout, stderr, combined, err
}
