package command_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-launcher/internal/command"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCommand(t *testing.T) {
	// The exec spec starts this test binary again with execHelper set, and the
	// copy replaces itself with a shell that reports its PID and group.
	switch os.Getenv(execHelper) {
	case "group":
		err := (command.ExecRunner{Exec: true}).Run("/bin/sh", []string{"-c", `echo "$$ $(cut -d" " -f5 /proc/$$/stat)"`}, os.Environ(), nil)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	case "late-stop":
		// TERM arrives after the runner's check for a waiting stop signal and
		// before the exec.
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		command.SetBeforeExec(func() {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			time.Sleep(200 * time.Millisecond)
		})
		err := (command.ExecRunner{Exec: true}).Run("/bin/sh", []string{"-c", "echo started"}, os.Environ(), signals)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	case "environment":
		// env prints its environment exactly as exec passed it, with every
		// copy of a repeated variable.
		err := (command.ExecRunner{Exec: true}).Run("/usr/bin/env", nil, []string{"VALUE=first", "OTHER=kept", "VALUE=last"}, nil)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	RegisterFailHandler(Fail)
	RunSpecs(t, "Command Adapter Suite")
}

const execHelper = "JUICEFS_LAUNCHER_EXEC_HELPER"

var _ = Describe("Exec runner", func() {
	It("returns start and nonzero exit errors", func() {
		runner := command.ExecRunner{}
		Expect(runner.Run("/nonexistent", nil, nil, nil)).To(HaveOccurred())
		Expect(runner.Run("/bin/sh", []string{"-c", "exit 7"}, os.Environ(), nil)).To(HaveOccurred())
		Expect(runner.Run("/bin/sh", []string{"-c", "test \"$VALUE\" = expected"}, []string{"VALUE=expected"}, nil)).To(Succeed())
	})
	It("returns the output of a command and passes its errors", func() {
		runner := command.ExecRunner{}
		output, err := runner.Output("/bin/sh", []string{"-c", `echo "$VALUE"; echo noise >&2`}, []string{"VALUE=expected"}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(output)).To(Equal("expected\n"))
		_, err = runner.Output("/nonexistent", nil, nil, nil)
		Expect(err).To(HaveOccurred())
		_, err = runner.Output("/bin/sh", []string{"-c", "echo partial; exit 3"}, os.Environ(), nil)
		Expect(err).To(HaveOccurred())
	})
	It("writes to the configured streams instead of the standard ones", func() {
		var stdout, stderr bytes.Buffer
		runner := command.ExecRunner{Stdout: &stdout, Stderr: &stderr}
		Expect(runner.Run("/bin/sh", []string{"-c", "echo out; echo err >&2"}, os.Environ(), nil)).To(Succeed())
		Expect(stdout.String()).To(Equal("out\n"))
		Expect(stderr.String()).To(Equal("err\n"))
		stderr.Reset()
		output, err := runner.Output("/bin/sh", []string{"-c", "echo out; echo err >&2"}, os.Environ(), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(output)).To(Equal("out\n"))
		Expect(stderr.String()).To(Equal("err\n"))
	})
	It("forwards TERM to a command that returns output", func() {
		ready := filepath.Join(GinkgoT().TempDir(), "ready")
		signals := make(chan os.Signal, 1)
		done := make(chan []byte, 1)
		go func() {
			output, _ := (command.ExecRunner{}).Output("/bin/sh", []string{"-c", `trap 'echo stopped; exit 0' TERM; touch "$1"; while :; do sleep 0.05; done`, "sh", ready}, os.Environ(), signals)
			done <- output
		}()
		Eventually(func() bool { _, err := os.Stat(ready); return err == nil }, time.Second*5).Should(BeTrue())
		signals <- syscall.SIGTERM
		Eventually(done, time.Second*5).Should(Receive(Equal([]byte("stopped\n"))))
	})
	It("forwards TERM to the child and waits for its handler", func() {
		ready := filepath.Join(GinkgoT().TempDir(), "ready")
		signals := make(chan os.Signal, 1)
		done := make(chan error, 1)
		go func() {
			done <- (command.ExecRunner{}).Run("/bin/sh", []string{"-c", `trap 'exit 0' TERM; touch "$1"; while :; do sleep 0.05; done`, "sh", ready}, os.Environ(), signals)
		}()
		Eventually(func() bool { _, err := os.Stat(ready); return err == nil }, time.Second*5).Should(BeTrue())
		signals <- syscall.SIGTERM
		Eventually(done, time.Second*5).Should(Receive(BeNil()))
	})
	It("replaces this process with the command, in a process group of its own", func() {
		helper := exec.Command(os.Args[0], "-test.run=^TestCommand$")
		helper.Env = append(os.Environ(), execHelper+"=group")
		// The helper starts in the test's group, so a new group shows that
		// the exec made one.
		output, err := helper.Output()
		Expect(err).NotTo(HaveOccurred())
		fields := strings.Fields(string(output))
		Expect(fields).To(HaveLen(2))
		Expect(fields[0]).To(Equal(fmt.Sprint(helper.Process.Pid)), "the command keeps the launcher's PID")
		Expect(fields[1]).To(Equal(fields[0]), "the command leads its own process group")
	})
	It("passes the last copy of a repeated variable and no other, as a child started by os/exec gets it", func() {
		helper := exec.Command(os.Args[0], "-test.run=^TestCommand$")
		helper.Env = append(os.Environ(), execHelper+"=environment")
		output, err := helper.Output()
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(string(output))).To(ConsistOf("OTHER=kept", "VALUE=last"))
	})
	It("does not start the command when a stop signal arrives just before the exec", func() {
		helper := exec.Command(os.Args[0], "-test.run=^TestCommand$")
		helper.Env = append(os.Environ(), execHelper+"=late-stop")
		output, _ := helper.Output()
		Expect(string(output)).NotTo(ContainSubstring("started"))
	})
	It("does not replace this process when a stop signal is already waiting", func() {
		signals := make(chan os.Signal, 1)
		signals <- syscall.SIGTERM
		err := (command.ExecRunner{Exec: true}).Run("/bin/sh", []string{"-c", "exit 0"}, os.Environ(), signals)
		Expect(err).To(MatchError(ContainSubstring("stopped by terminated")))
	})
})
