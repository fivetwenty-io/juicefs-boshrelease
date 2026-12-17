package process_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestProcess(t *testing.T) { RegisterFailHandler(Fail); RunSpecs(t, "Process Adapter Suite") }

var _ = Describe("Process factory", func() {
	It("starts and reaps a successful child", func() {
		child := (process.FactoryImpl{}).New("/bin/sh", "-c", "exit 0")
		Expect(child.Start()).To(Succeed())
		Expect(child.Wait()).To(Succeed())
	})
	It("reports start errors", func() { child := (process.FactoryImpl{}).New("/nonexistent"); Expect(child.Start()).NotTo(Succeed()) })
	It("signals and reaps a child", func() {
		path, err := exec.LookPath("sleep")
		Expect(err).NotTo(HaveOccurred())
		child := (process.FactoryImpl{}).New(path, "30")
		Expect(child.Start()).To(Succeed())
		Expect(child.Signal(syscall.SIGTERM)).To(Succeed())
		Expect(child.Wait()).To(HaveOccurred())
	})
	It("kills and reaps a child", func() {
		path, err := exec.LookPath("sleep")
		Expect(err).NotTo(HaveOccurred())
		child := (process.FactoryImpl{}).New(path, "30")
		Expect(child.Start()).To(Succeed())
		Expect(child.Kill()).To(Succeed())
		Expect(child.Wait()).To(HaveOccurred())
	})
})

// alive reports whether the process runs. A zombie has exited and released
// its files, including a FUSE connection, so it does not count.
func alive(pid int) bool {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return fields[0] != "Z" && fields[0] != "X"
}

// orphanPid reads the pid that the client's script wrote for the child it
// left running, and kills that child by its pid when the spec ends.
func orphanPid(file string) int {
	var pid int
	Eventually(func() error {
		contents, err := os.ReadFile(file)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(contents)))
		}
		return err
	}).Should(Succeed())
	DeferCleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// A JuiceFS foreground mount runs a supervisor and a child that serves FUSE.
// Killing the supervisor alone orphans the child, which keeps the mount live.
var _ = Describe("Process groups", func() {
	var pidFile string
	BeforeEach(func() { pidFile = filepath.Join(GinkgoT().TempDir(), "child.pid") })

	It("kills every process of the client's group, so a child cannot outlive a kill", func() {
		child := (process.FactoryImpl{}).New("/bin/sh", "-c", "sleep 600 & echo $! > "+pidFile+"; wait")
		Expect(child.Start()).To(Succeed())
		orphan := orphanPid(pidFile)
		Expect(child.Kill()).To(Succeed())
		Expect(child.Wait()).To(HaveOccurred())
		Expect(alive(orphan)).To(BeFalse())
	})

	It("returns from Wait only once a child that the client left behind has exited", func() {
		child := (process.FactoryImpl{}).New("/bin/sh", "-c", "sleep 600 & echo $! > "+pidFile)
		Expect(child.Start()).To(Succeed())
		orphan := orphanPid(pidFile)
		Expect(child.Wait()).To(Succeed())
		Expect(alive(orphan)).To(BeFalse())
	})

	It("kills a left-behind child that ignores TERM once the grace period ends", func() {
		child := (process.FactoryImpl{Grace: 200 * time.Millisecond}).New("/bin/sh", "-c", "(trap '' TERM; exec sleep 600) & echo $! > "+pidFile)
		Expect(child.Start()).To(Succeed())
		orphan := orphanPid(pidFile)
		began := time.Now()
		Expect(child.Wait()).To(Succeed())
		Expect(time.Since(began)).To(BeNumerically(">=", 200*time.Millisecond))
		Expect(alive(orphan)).To(BeFalse())
	})

	It("lets a left-behind child exit on TERM within the grace period", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "child.term")
		script := "(trap 'echo child > " + marker + "; exit 0' TERM; sleep 600 & wait) & echo $! > " + pidFile + "; trap 'exit 0' TERM; sleep 600 & wait"
		child := (process.FactoryImpl{Grace: 5 * time.Second}).New("/bin/sh", "-c", script)
		Expect(child.Start()).To(Succeed())
		orphan := orphanPid(pidFile)
		Expect(child.Signal(syscall.SIGTERM)).To(Succeed())
		Expect(child.Wait()).To(Succeed())
		Expect(alive(orphan)).To(BeFalse())
		Expect(marker).To(BeAnExistingFile())
	})

	It("does not signal the group once Wait has reaped the client", func() {
		child := (process.FactoryImpl{}).New("/bin/sh", "-c", "exit 0")
		Expect(child.Start()).To(Succeed())
		Expect(child.Wait()).To(Succeed())
		Expect(child.Kill()).To(MatchError(os.ErrProcessDone))
	})
})
