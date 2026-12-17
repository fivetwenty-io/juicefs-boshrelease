package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The stand-in client runs a JuiceFS stop at one thirtieth of real time. On
// TERM, a JuiceFS supervisor passes the signal on to the child that serves
// FUSE. While a container keeps a file open, that child waits 30 seconds,
// then flushes the data it still buffers, and only then exits. The stand-in
// flushes for the equivalent of 60 seconds, which a slow object store can
// take, and records that the flush finished.
const (
	timeScale          = 30
	juicefsForcedExit  = 30 * time.Second
	standInFlushLength = 60 * time.Second
)

func scaled(d time.Duration) time.Duration { return d / timeScale }

// standInChild waits and flushes on TERM. Its $0 is the path of the marker
// that it writes once the flush is complete, and it creates the marker's
// ".ready" file once it handles TERM.
func standInChild() string {
	return "trap 'sleep " + seconds(scaled(juicefsForcedExit)) + "; sleep " + seconds(scaled(standInFlushLength)) + "; echo flushed > \"$0\"; exit 0' TERM; : > \"$0.ready\"; while :; do sleep 0.05; done"
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.3f", d.Seconds()) }

// standInSupervisor starts the child in the background and passes TERM on to
// it. With dies set, the supervisor is killed once the child runs, and leaves
// the child behind in the client's process group.
func standInSupervisor(marker string, dies bool) []string {
	script := `/bin/sh -c "$1" "$2" & child=$!
trap 'kill -TERM $child; wait $child; exit 0' TERM
`
	if dies {
		script += "while [ ! -e \"$2.ready\" ]; do sleep 0.01; done; kill -KILL $$\n"
	}
	script += "while :; do wait $child; done\n"
	return []string{"-c", script, "juicefs", standInChild(), marker}
}

var _ = Describe("Stop timing against a JuiceFS client that flushes after its forced-exit wait", func() {
	var d *driver
	var marker string
	BeforeEach(func() {
		marker = filepath.Join(GinkgoT().TempDir(), "flushed")
		d = &driver{volumes: map[string]*volume{}, stop: make(chan struct{}), shutdownTimeout: scaled(defaultStopTimeout)}
	})
	start := func(dies bool) *mountProcess {
		proc, err := startMountProcess(d.clientFactory().New("/bin/sh", standInSupervisor(marker, dies)...), func() {})
		Expect(err).NotTo(HaveOccurred())
		return proc
	}

	It("leaves room by default for the flush that follows JuiceFS's own 30-second wait", func() {
		proc := start(false)
		Eventually(marker + ".ready").Should(BeAnExistingFile())
		began := time.Now()
		killed, err := d.stopProcess(proc, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(killed).To(BeFalse(), "the driver killed the client before its flush ended")
		Expect(marker).To(BeAnExistingFile())
		Expect(time.Since(began)).To(BeNumerically(">=", scaled(juicefsForcedExit+standInFlushLength)))
		Expect(defaultStopTimeout).To(BeNumerically(">=", juicefsForcedExit+standInFlushLength))
	})

	It("gives a FUSE server whose supervisor died the same time to flush", func() {
		proc := start(true)
		Eventually(proc.exited, 10*time.Second).Should(BeClosed())
		Expect(marker).To(BeAnExistingFile(), "the FUSE server was killed before its flush ended")
		Expect(d.clientFactory()).To(Equal(process.FactoryImpl{Grace: d.processShutdownTimeout()}))
	})
})

var _ = Describe("Stop timeout", func() {
	It("defaults to 120 seconds and accepts whole seconds from 60 to 240", func() {
		GinkgoT().Setenv("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS", "")
		Expect(stopTimeoutFromEnv()).To(Equal(120 * time.Second))
		for value, want := range map[string]time.Duration{"60": time.Minute, "240": 4 * time.Minute, "150": 150 * time.Second} {
			GinkgoT().Setenv("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS", value)
			Expect(stopTimeoutFromEnv()).To(Equal(want))
		}
		for _, value := range []string{"59", "241", "0", "-1", "90s", "1.5", "abc"} {
			GinkgoT().Setenv("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS", value)
			_, err := stopTimeoutFromEnv()
			Expect(err).To(MatchError(ContainSubstring("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS")), value)
		}
		Expect(os.Unsetenv("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS")).To(Succeed())
		Expect(stopTimeoutFromEnv()).To(Equal(120 * time.Second))
	})
})
