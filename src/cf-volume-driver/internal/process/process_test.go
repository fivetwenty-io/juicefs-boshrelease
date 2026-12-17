package process_test

import (
	"fmt"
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

// A JuiceFS FUSE server that gets TERM waits 30 seconds while a file is open,
// then flushes, and then exits. The stand-in runs that at one thirtieth of real
// time, with a flush that stands for 60 seconds against a slow object store.
var _ = Describe("Grace for a client's left-behind FUSE server", func() {
	It("lets it finish a long flush after its 30-second wait by default", func() {
		const scale = 30
		wait, flush := 30*time.Second/scale, 60*time.Second/scale
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		pidFile := filepath.Join(GinkgoT().TempDir(), "child.pid")
		child := fmt.Sprintf("trap 'sleep %.3f; sleep %.3f; echo flushed > %s; exit 0' TERM; : > %s.ready; while :; do sleep 0.05; done", wait.Seconds(), flush.Seconds(), marker, marker)
		// The supervisor dies once the child handles TERM, and leaves the
		// child in the group.
		script := "/bin/sh -c \"" + child + "\" & echo $! > " + pidFile + "; while [ ! -e " + marker + ".ready ]; do sleep 0.01; done; kill -KILL $$"
		client := (process.FactoryImpl{Grace: process.DefaultGrace / scale}).New("/bin/sh", "-c", script)
		Expect(client.Start()).To(Succeed())
		orphanPid(pidFile)
		_ = client.Wait()
		Expect(marker).To(BeAnExistingFile(), "Wait killed the FUSE server before its flush ended")
	})
	It("reports the client and the processes it left once Wait has reaped them", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		pidFile := filepath.Join(GinkgoT().TempDir(), "child.pid")
		child := "trap 'exit 0' TERM; : > " + marker + ".ready; while :; do sleep 0.05; done"
		script := "/bin/sh -c \"" + child + "\" & echo $! > " + pidFile + "; while [ ! -e " + marker + ".ready ]; do sleep 0.01; done; kill -KILL $$"
		client := (process.FactoryImpl{Grace: time.Minute}).New("/bin/sh", "-c", script)
		leader, others := client.Orphans()
		Expect(leader).To(BeZero())
		Expect(others).To(BeEmpty())
		Expect(client.Start()).To(Succeed())
		orphan := orphanPid(pidFile)
		_ = client.Wait()
		leader, others = client.Orphans()
		Expect(leader).To(BeNumerically(">", 0))
		Expect(others).To(ContainElement(orphan))
		Expect(others).NotTo(ContainElement(leader))
	})
	It("reports no left-behind process for a client that exits with its group", func() {
		client := (process.FactoryImpl{}).New("/bin/sh", "-c", "exit 0")
		Expect(client.Start()).To(Succeed())
		Expect(client.Wait()).To(Succeed())
		leader, others := client.Orphans()
		Expect(leader).To(BeNumerically(">", 0))
		Expect(others).To(BeEmpty())
	})
	It("reports that the client exited while Wait still waits for the processes it left", func() {
		marker := filepath.Join(GinkgoT().TempDir(), "flushed")
		pidFile := filepath.Join(GinkgoT().TempDir(), "child.pid")
		child := "trap 'sleep 0.5; echo flushed > " + marker + "; exit 0' TERM; : > " + marker + ".ready; while :; do sleep 0.05; done"
		script := "/bin/sh -c \"" + child + "\" & echo $! > " + pidFile + "; while [ ! -e " + marker + ".ready ]; do sleep 0.01; done; kill -KILL $$"
		client := (process.FactoryImpl{Grace: time.Minute}).New("/bin/sh", "-c", script)
		Expect(client.LeaderExited()).To(BeFalse())
		Expect(client.Start()).To(Succeed())
		orphanPid(pidFile)
		waited := make(chan struct{})
		go func() { _ = client.Wait(); close(waited) }()
		Eventually(client.LeaderExited).Should(BeTrue())
		Expect(waited).NotTo(BeClosed())
		Expect(marker).NotTo(BeAnExistingFile())
		Eventually(waited, 5*time.Second).Should(BeClosed())
		Expect(marker).To(BeAnExistingFile())
	})
})
