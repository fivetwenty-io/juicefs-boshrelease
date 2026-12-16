package command

import (
	"bytes"
	"io"
	"os"
	"os/exec"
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
// the standard streams of this process for the commands it starts.
type ExecRunner struct {
	Stdout, Stderr io.Writer
}

func (r ExecRunner) Run(path string, args, env []string, signals <-chan os.Signal) error {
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
