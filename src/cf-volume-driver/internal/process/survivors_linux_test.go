package process_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The stand-in clients are /bin/sh started through a link named juicefs, with
// the arguments a JuiceFS mount ends with, so that their command lines look
// like a client's to the scan.
var _ = Describe("Stopping the JuiceFS clients that a previous driver left", func() {
	var root, bin string
	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		root = filepath.Join(dir, "mounts")
		bin = filepath.Join(dir, "bin")
		Expect(os.MkdirAll(bin, 0755)).To(Succeed())
		Expect(os.Symlink("/bin/sh", filepath.Join(bin, "juicefs"))).To(Succeed())
		Expect(os.Symlink("/bin/sh", filepath.Join(bin, "other"))).To(Succeed())
	})
	// start runs the script as a client of the mountpoint, in a process group
	// of its own as the driver starts clients.
	start := func(name, script, mountpoint string) *exec.Cmd {
		cmd := exec.Command(filepath.Join(bin, name), "-c", script, "mount", mountpoint)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd
	}
	exited := func(cmd *exec.Cmd) <-chan struct{} {
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		return done
	}
	// flusher handles TERM the way JuiceFS does, with a wait and a flush
	// before it exits, and creates its marker's ".ready" file once it does.
	flusher := func(marker string) string {
		return "trap 'sleep 0.3; echo flushed > " + marker + "; exit 0' TERM; : > " + marker + ".ready; while :; do sleep 0.05; done"
	}
	It("sends TERM through the supervisor and waits for the FUSE server to flush", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		mountpoint := filepath.Join(root, "volume-a")
		child := filepath.Join(bin, "juicefs") + " -c \"" + flusher(marker) + "\" mount " + mountpoint
		supervisor := start("juicefs", child+" & server=$!; trap 'kill -TERM $server; wait $server; exit 0' TERM; wait $server", mountpoint)
		Eventually(marker + ".ready").Should(BeAnExistingFile())
		done := exited(supervisor)
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(ConsistOf(mountpoint))
		Expect(marker).To(BeAnExistingFile())
		Eventually(done).Should(BeClosed())
	})
	It("sends TERM to a FUSE server whose supervisor died", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		pidFile := filepath.Join(GinkgoT().TempDir(), "server.pid")
		mountpoint := filepath.Join(root, "volume-b")
		child := filepath.Join(bin, "juicefs") + " -c \"" + flusher(marker) + "\" mount " + mountpoint
		supervisor := start("juicefs", child+" & echo $! > "+pidFile+"; while [ ! -e "+marker+".ready ]; do sleep 0.01; done; kill -KILL $$", mountpoint)
		orphanPid(pidFile)
		Eventually(exited(supervisor)).Should(BeClosed())
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(ConsistOf(mountpoint))
		Expect(marker).To(BeAnExistingFile())
	})
	It("kills a client that has not exited when the grace period ends", func() {
		ready := filepath.Join(GinkgoT().TempDir(), "ready")
		mountpoint := filepath.Join(root, "volume-c")
		client := start("juicefs", "trap '' TERM; : > "+ready+"; while :; do sleep 0.05; done", mountpoint)
		Eventually(ready).Should(BeAnExistingFile())
		done := exited(client)
		began := time.Now()
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 300*time.Millisecond)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(ConsistOf(mountpoint))
		Expect(time.Since(began)).To(BeNumerically(">=", 300*time.Millisecond))
		Eventually(done).Should(BeClosed())
		Expect(client.ProcessState.Sys().(syscall.WaitStatus).Signal()).To(Equal(syscall.SIGKILL))
	})
	It("leaves alone a client of another mount root and a process with another name", func() {
		elsewhere := start("juicefs", "while :; do sleep 0.05; done", filepath.Join(GinkgoT().TempDir(), "volume-d"))
		nested := start("juicefs", "while :; do sleep 0.05; done", filepath.Join(root, "volume-d", "nested"))
		renamed := start("other", "while :; do sleep 0.05; done", filepath.Join(root, "volume-d"))
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(BeEmpty())
		for _, cmd := range []*exec.Cmd{elsewhere, nested, renamed} {
			Expect(cmd.Process.Signal(syscall.Signal(0))).To(Succeed())
		}
	})
})
