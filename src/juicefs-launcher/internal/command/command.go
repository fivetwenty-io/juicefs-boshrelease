package command

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
)

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6 -generate
//counterfeiter:generate -o ../../fakes/runner.go . Runner
type Runner interface {
	// Run starts the command with the standard streams of this process.
	Run(string, []string, []string, <-chan os.Signal) error
	// Output starts the command and returns what it writes to standard output.
	// Its standard error goes to the standard error of this process.
	Output(string, []string, []string, <-chan os.Signal) ([]byte, error)
}

// ExecRunner runs commands with exec. Stdout and Stderr, when set, replace
// the standard streams of this process for the commands it starts. Exec, when
// set, makes Run replace this process with the command instead of starting a
// child, and Run then returns only when it cannot do that.
type ExecRunner struct {
	Stdout, Stderr io.Writer
	Exec           bool
}

func (r ExecRunner) Run(path string, args, env []string, signals <-chan os.Signal) error {
	if r.Exec {
		return replace(path, args, env, signals)
	}
	cmd := exec.Command(path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, r.stdout(), r.stderr()
	return wait(cmd, signals)
}

func (r ExecRunner) Output(path string, args, env []string, signals <-chan os.Signal) ([]byte, error) {
	cmd := exec.Command(path, args...)
	var stdout bytes.Buffer
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &stdout, r.stderr()
	err := wait(cmd, signals)
	return stdout.Bytes(), err
}

func (r ExecRunner) stdout() io.Writer {
	if r.Stdout != nil {
		return r.Stdout
	}
	return os.Stdout
}

func (r ExecRunner) stderr() io.Writer {
	if r.Stderr != nil {
		return r.Stderr
	}
	return os.Stderr
}

// wait runs the command, forwards the first signal to it, and returns once it exits.
func wait(cmd *exec.Cmd, signals <-chan os.Signal) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		_ = cmd.Process.Signal(sig)
		return <-done
	}
}

// beforeExec lets the specs act between the check and the exec.
var beforeExec = func() {}

// replace runs the command in place of this process, so that a signal sent to
// this PID reaches the command itself. The command keeps this process's
// streams and leads a process group whose id is this PID, so that a stop can
// reach any process it starts, even one that outlives it. A stop signal that
// is already waiting means that the command must not start at all. After that
// check, TERM and INT go back to their default action, which ends this
// process, so a stop signal that arrives before the exec cannot be caught and
// then lost with the exec. A signal that the runtime caught just before the
// reset can still reach the channel, so the channel is checked once more. A
// caller that never catches the signals, as the launcher does for a mount,
// has no such gap at all.
func replace(path string, args, env []string, signals <-chan os.Signal) error {
	select {
	case sig := <-signals:
		return fmt.Errorf("stopped by %s before %s started", sig, path)
	default:
	}
	beforeExec()
	signal.Reset(syscall.SIGTERM, syscall.SIGINT)
	select {
	case sig := <-signals:
		return fmt.Errorf("stopped by %s before %s started", sig, path)
	default:
	}
	// A session leader, such as a program that Monit starts, cannot change its
	// group, and it already leads one.
	if err := syscall.Setpgid(0, 0); err != nil && syscall.Getpgrp() != os.Getpid() {
		return fmt.Errorf("start a process group for %s: %w", path, err)
	}
	return syscall.Exec(path, append([]string{path}, args...), lastCopies(env))
}

// lastCopies keeps only the last copy of each variable, which is the copy that
// os/exec passes to a child. A Go program, such as JuiceFS, reads the first
// copy, so passing every copy to exec would let an earlier value win.
func lastCopies(env []string) []string {
	seen := make(map[string]bool, len(env))
	kept := make([]string, 0, len(env))
	for i := len(env) - 1; i >= 0; i-- {
		key, _, _ := strings.Cut(env[i], "=")
		if !seen[key] {
			seen[key] = true
			kept = append(kept, env[i])
		}
	}
	slices.Reverse(kept)
	return kept
}
