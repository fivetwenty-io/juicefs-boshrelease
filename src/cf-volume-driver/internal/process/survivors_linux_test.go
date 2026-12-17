package process_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The stand-in clients are this test binary, run through a link named juicefs
// with the arguments the launcher gives JuiceFS (see standin_linux_test.go).
// They rewrite their titles as JuiceFS 1.4.2 does, so the mount point is no
// longer in their command lines, and a client with a record writes it at the
// mount point's record path the way the launcher does.
var _ = Describe("Stopping the JuiceFS clients that a previous driver left", func() {
	var root, bin string
	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		root = filepath.Join(dir, "mounts")
		bin = filepath.Join(dir, "bin")
		Expect(os.MkdirAll(root, 0755)).To(Succeed())
		Expect(os.MkdirAll(bin, 0755)).To(Succeed())
		self, err := os.Executable()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Symlink(self, filepath.Join(bin, "juicefs"))).To(Succeed())
	})
	recordPath := func(mountpoint string) string { return mountpoint + ".pid" }
	// start runs a stand-in client of the mountpoint in a process group of its
	// own, as the driver starts clients.
	start := func(role, mountpoint string, recorded bool, env ...string) *exec.Cmd {
		args := []string{
			"--no-agent", "mount", "--foreground",
			"--cache-dir", "/var/vcap/data/juicefs-volume-driver/cache/6a8cc1ed-a799-43c8-8ea2-38c4cf14fb19",
			"--cache-size", "1024", "--backup-meta", "0", "--no-usage-report",
			"postgres://juicefs@metadata.juicefs.service.internal:5432/juicefs?sslmode=verify-full&sslrootcert=/var/vcap/jobs/juicefs-volume-driver/config/metadata-ca.crt",
			mountpoint,
		}
		cmd := exec.Command(filepath.Join(bin, "juicefs"), args...)
		cmd.Env = append(os.Environ(), append(env, "JUICEFS_STANDIN="+role)...)
		if recorded {
			cmd.Env = append(cmd.Env, "JUICEFS_STANDIN_RECORD="+recordPath(mountpoint))
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		})
		return cmd
	}
	exited := func(cmd *exec.Cmd) <-chan struct{} {
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		return done
	}
	// titleHides checks that the stand-in rewrote its title the way JuiceFS
	// does, so that no argument, and not the mount point, can be read back.
	titleHides := func(pid int, mountpoint string) {
		cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		Expect(err).NotTo(HaveOccurred())
		title := strings.TrimRight(string(cmdline), "\x00")
		Expect(title).To(HavePrefix(filepath.Join(bin, "juicefs") + " --no-agent mount"))
		Expect(title).NotTo(ContainSubstring("\x00"))
		Expect(len(title)).To(BeNumerically("<=", 255))
		Expect(title).NotTo(ContainSubstring(mountpoint))
	}
	record := func(pid int, start, boot string) []byte {
		return []byte(fmt.Sprintf("%d %s %s\n", pid, start, boot))
	}
	bootID := func() string {
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(string(boot))
	}

	It("sends TERM through a supervisor whose title hides its mount point, and waits for its FUSE server to flush", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		mountpoint := filepath.Join(root, "volume-a")
		supervisor := start("supervisor", mountpoint, true, "JUICEFS_STANDIN_MARKER="+marker)
		Eventually(marker + ".ready").Should(BeAnExistingFile())
		titleHides(supervisor.Process.Pid, mountpoint)
		done := exited(supervisor)
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(ConsistOf(mountpoint))
		Expect(marker).To(BeAnExistingFile())
		Eventually(done).Should(BeClosed())
		Expect(supervisor.ProcessState.ExitCode()).To(Equal(0))
		Expect(recordPath(mountpoint)).NotTo(BeAnExistingFile())
	})
	It("sends TERM to a FUSE server whose supervisor died", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		pidFile := filepath.Join(GinkgoT().TempDir(), "server.pid")
		mountpoint := filepath.Join(root, "volume-b")
		supervisor := start("orphaner", mountpoint, true, "JUICEFS_STANDIN_MARKER="+marker, "JUICEFS_STANDIN_PIDS="+pidFile)
		server := orphanPid(pidFile)
		Eventually(exited(supervisor)).Should(BeClosed())
		titleHides(server, mountpoint)
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(ConsistOf(mountpoint))
		Expect(marker).To(BeAnExistingFile())
	})
	It("kills a client that has not exited when the grace period ends", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "ignored")
		mountpoint := filepath.Join(root, "volume-c")
		client := start("ignorer", mountpoint, true, "JUICEFS_STANDIN_MARKER="+marker)
		Eventually(marker + ".ready").Should(BeAnExistingFile())
		done := exited(client)
		began := time.Now()
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 300*time.Millisecond)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(ConsistOf(mountpoint))
		Expect(time.Since(began)).To(BeNumerically(">=", 300*time.Millisecond))
		Eventually(done).Should(BeClosed())
		Expect(client.ProcessState.Sys().(syscall.WaitStatus).Signal()).To(Equal(syscall.SIGKILL))
	})
	It("leaves alone a client with no record, a record from another boot, and a PID that another process now holds", func() {
		unrecorded := start("idle", filepath.Join(root, "volume-d"), false)
		otherBoot := start("idle", filepath.Join(root, "volume-e"), false)
		started, err := startTime(otherBoot.Process.Pid)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(recordPath(filepath.Join(root, "volume-e")), record(otherBoot.Process.Pid, started, "00000000-0000-0000-0000-000000000000"), 0644)).To(Succeed())
		// The record names the PID with an earlier start time, so the client
		// it named is gone and the PID, and with it the group id, now belongs
		// to another process, whose own FUSE server must not be touched.
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		reused := start("supervisor", filepath.Join(root, "volume-f"), false, "JUICEFS_STANDIN_MARKER="+marker)
		Eventually(marker + ".ready").Should(BeAnExistingFile())
		started, err = startTime(reused.Process.Pid)
		Expect(err).NotTo(HaveOccurred())
		earlier, err := strconv.ParseUint(started, 10, 64)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(recordPath(filepath.Join(root, "volume-f")), record(reused.Process.Pid, fmt.Sprint(earlier-1), bootID()), 0644)).To(Succeed())
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(BeEmpty())
		for _, cmd := range []*exec.Cmd{unrecorded, otherBoot, reused} {
			Expect(cmd.Process.Signal(syscall.Signal(0))).To(Succeed())
		}
		Expect(marker).NotTo(BeAnExistingFile())
	})
	It("removes the record of a client that has already exited", func() {
		mountpoint := filepath.Join(root, "volume-g")
		gone := exec.Command("/bin/true")
		Expect(gone.Run()).To(Succeed())
		Expect(os.WriteFile(recordPath(mountpoint), record(gone.Process.Pid, "1", bootID()), 0644)).To(Succeed())
		stopped, err := (process.SurvivorsImpl{}).Stop(root, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(BeEmpty())
		Expect(recordPath(mountpoint)).NotTo(BeAnExistingFile())
	})
	It("finds nothing when the mount root does not exist yet", func() {
		stopped, err := (process.SurvivorsImpl{}).Stop(filepath.Join(root, "missing"), 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped).To(BeEmpty())
	})
})
