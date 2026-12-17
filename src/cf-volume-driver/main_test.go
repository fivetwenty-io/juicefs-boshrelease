package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/fakes"
	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The specs wait on goroutines that the race detector slows down, so an
// Eventually gets five seconds on a loaded machine. A Consistently keeps
// its own short window, because it asserts that nothing happens.
func TestDriver(t *testing.T) {
	RegisterFailHandler(Fail)
	SetDefaultEventuallyTimeout(5 * time.Second)
	RunSpecs(t, "Volume Driver Suite")
}

const testVolumeID = "6a8cc1ed-a799-43c8-8ea2-38c4cf14fb19"
const testSubdir = "/cf-volumes/" + testVolumeID

var _ = Describe("Volume lifecycle", func() {
	var d *driver
	var mounts *fakes.FakeMounts
	var factory *fakes.FakeFactory
	var child *fakes.FakeProcess
	var exited chan error
	call := func(handler http.HandlerFunc, body any) map[string]any {
		encoded, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(encoded)))
		var response map[string]any
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		return response
	}
	BeforeEach(func() {
		root := GinkgoT().TempDir()
		mounts, factory, child = &fakes.FakeMounts{}, &fakes.FakeFactory{}, &fakes.FakeProcess{}
		exited = make(chan error, 1)
		exitChannel := exited
		child.WaitStub = func() error { return <-exitChannel }
		child.SignalStub = func(os.Signal) error { exitChannel <- nil; return nil }
		factory.NewReturns(child)
		d = &driver{volumes: map[string]*volume{}, statePath: filepath.Join(root, "state.json"), mountRoot: filepath.Join(root, "mounts"), cacheRoot: filepath.Join(root, "cache"), baseConfig: map[string]any{"metadata": map[string]any{"host": "metadata"}, "volume": map[string]any{"name": "volume"}}, mounts: mounts, processes: factory, stop: make(chan struct{})}
	})
	create := func() {
		Expect(call(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
	}
	It("rejects malformed identifiers and subdirectories outside the instance", func() {
		for _, subdir := range []string{"/", "/cf-volumes/other", "/cf-volumes/../secret", testSubdir + "/nested"} {
			Expect(call(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": subdir}})["Err"]).NotTo(BeEmpty())
		}
		Expect(call(d.handleCreate, createRequest{Name: "invalid"})["Err"]).NotTo(BeEmpty())
	})
	It("persists only validated instance subdirectories and sets aside corrupt state", func() {
		create()
		d.volumes = map[string]*volume{}
		Expect(d.load()).To(Succeed())
		Expect(d.volumes[testVolumeID].Subdir).To(Equal(testSubdir))
		Expect(os.WriteFile(d.statePath, []byte(`{"invalid":"/"}`), 0600)).To(Succeed())
		d.volumes = map[string]*volume{}
		Expect(d.load()).To(Succeed())
		Expect(d.volumes).To(BeEmpty())
		Expect(os.WriteFile(d.statePath, []byte(`broken`), 0600)).To(Succeed())
		Expect(d.load()).To(Succeed())
		Expect(d.volumes).To(BeEmpty())
		Expect(d.statePath).NotTo(BeAnExistingFile())
		Expect(d.statePath + ".corrupt").To(BeAnExistingFile())
	})
	It("mounts once, shares references, and terminates only the final reference", func() {
		create()
		mounts.MountedReturns(true, nil)
		response := call(d.handleMount, nameRequest{Name: testVolumeID})
		Expect(response["Err"]).To(BeEmpty())
		Expect(response["Mountpoint"]).To(Equal(filepath.Join(d.mountRoot, testVolumeID)))
		path, args := factory.NewArgsForCall(0)
		Expect(path).To(Equal(launcherBin))
		Expect(args[0]).To(Equal("mount"))
		contents, err := os.ReadFile(args[1])
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(ContainSubstring(testSubdir))
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(factory.NewCallCount()).To(Equal(1))
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		Expect(call(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(child.SignalCallCount()).To(BeZero())
		Expect(call(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(child.SignalArgsForCall(0)).To(Equal(syscall.SIGTERM))
		Expect(d.volumes).To(BeEmpty())
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(d.volumes).To(BeEmpty())
	})
	It("removes the client record once a stopped client is reaped, and never while the client runs", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		// The launcher writes the record before it execs JuiceFS.
		record := process.ClientRecordPath(filepath.Join(d.mountRoot, testVolumeID))
		Expect(os.WriteFile(record, []byte("1234 5678 boot\n"), 0600)).To(Succeed())
		var seenWhileRunning bool
		child.SignalStub = func(os.Signal) error {
			_, err := os.Stat(record)
			seenWhileRunning = err == nil
			exited <- nil
			return nil
		}
		// A shutdown stops the client and keeps the volume and its references.
		d.unmountAll()
		Expect(d.volumes).To(HaveKey(testVolumeID))
		Expect(seenWhileRunning).To(BeTrue())
		Expect(record).NotTo(BeAnExistingFile())
	})
	It("logs the volume, the mountpoint, and the PIDs when it reaps a client whose supervisor died", func() {
		logs := &bytes.Buffer{}
		var logsMu sync.Mutex
		log.SetOutput(lockedWriter{w: logs, mu: &logsMu})
		DeferCleanup(func() { log.SetOutput(os.Stderr) })
		logged := func() string { logsMu.Lock(); defer logsMu.Unlock(); return logs.String() }
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		child.OrphansReturns(4321, []int{4322, 4323})
		d.unmountAll()
		mountpoint := filepath.Join(d.mountRoot, testVolumeID)
		Expect(logged()).To(MatchRegexp(`volume driver: JuiceFS client for ` + testVolumeID + ` at ` + mountpoint + ` lost its supervisor \(pid 4321\), and its FUSE server \(pids 4322, 4323\) was stopped and reaped`))
	})
	It("logs nothing about a supervisor when the client left no process behind", func() {
		logs := &bytes.Buffer{}
		var logsMu sync.Mutex
		log.SetOutput(lockedWriter{w: logs, mu: &logsMu})
		DeferCleanup(func() { log.SetOutput(os.Stderr) })
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		child.OrphansReturns(4321, nil)
		d.unmountAll()
		logsMu.Lock()
		defer logsMu.Unlock()
		Expect(logs.String()).NotTo(ContainSubstring("lost its supervisor"))
	})
	It("hands the user mapping and the background job setting to the launcher with each mount", func() {
		d.baseConfig["volume"].(map[string]any)["allSquash"] = "2000:2000"
		d.baseConfig["volume"].(map[string]any)["noBGJob"] = true
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		_, args := factory.NewArgsForCall(0)
		contents, err := os.ReadFile(args[1])
		Expect(err).NotTo(HaveOccurred())
		var mountConfig struct {
			Volume map[string]any `json:"volume"`
		}
		Expect(json.Unmarshal(contents, &mountConfig)).To(Succeed())
		Expect(mountConfig.Volume).To(HaveKeyWithValue("allSquash", "2000:2000"))
		Expect(mountConfig.Volume).To(HaveKeyWithValue("noBGJob", true))
		Expect(mountConfig.Volume).To(HaveKeyWithValue("subdir", testSubdir))
	})
	// JuiceFS rewrites its process title, so after a driver crash the record
	// is the only way to find the client of a mountpoint.
	It("has the launcher record each client beside its mountpoint", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		_, args := factory.NewArgsForCall(0)
		contents, err := os.ReadFile(args[1])
		Expect(err).NotTo(HaveOccurred())
		var mountConfig struct {
			Volume map[string]any `json:"volume"`
		}
		Expect(json.Unmarshal(contents, &mountConfig)).To(Succeed())
		Expect(mountConfig.Volume).To(HaveKeyWithValue("pidFile", filepath.Join(d.mountRoot, testVolumeID)+".pid"))
	})
	It("reports start failures without persisting a live mount", func() {
		create()
		child.StartReturns(errors.New("exec failed"))
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(ContainSubstring("exec failed"))
		Expect(d.volumes).To(BeEmpty())
	})
	It("terminates a process when mount inspection fails", func() {
		create()
		mounts.MountedReturns(false, errors.New("mountinfo unavailable"))
		mounts.MountedReturnsOnCall(0, false, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(ContainSubstring("mountinfo unavailable"))
		Expect(child.SignalCallCount()).To(Equal(1))
		// The driver cannot tell whether the mountpoint is still mounted, so
		// it keeps the volume rather than forget a mount it cannot see.
		Expect(d.volumes).To(HaveKey(testVolumeID))
		Eventually(func() bool { return len(exited) == 0 }).Should(BeTrue())
	})
	It("creates the volume for a Mount whose Create was lost, with the only subdirectory its id allows", func() {
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(d.volumes[testVolumeID].Subdir).To(Equal(testSubdir))
		_, args := factory.NewArgsForCall(0)
		contents, err := os.ReadFile(args[1])
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(ContainSubstring(testSubdir))
		d.volumes = map[string]*volume{}
		Expect(d.load()).To(Succeed())
		Expect(d.volumes).To(HaveKey(testVolumeID))
	})
	It("starts a client for references restored without one", func() {
		create()
		mounts.MountedReturns(true, nil)
		d.volumes[testVolumeID].legacyRefs = 1
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(factory.NewCallCount()).To(Equal(1))
		Expect(d.volumes[testVolumeID].references()).To(Equal(2))
	})
	It("replaces a client that exited instead of handing out its dead mount", func() {
		create()
		mounts.MountedReturns(true, nil)
		crashed := &mountProcess{cmd: &fakes.FakeProcess{}, exited: make(chan struct{}), err: errors.New("crashed")}
		close(crashed.exited)
		v := d.volumes[testVolumeID]
		v.legacyRefs, v.proc, v.Mountpoint = 1, crashed, filepath.Join(d.mountRoot, testVolumeID)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Mountpoint"]).To(Equal(filepath.Join(d.mountRoot, testVolumeID)))
		Expect(mounts.UnmountArgsForCall(0)).To(Equal(filepath.Join(d.mountRoot, testVolumeID)))
		Expect(factory.NewCallCount()).To(Equal(1))
		Expect(v.proc).NotTo(BeIdenticalTo(crashed))
		Expect(v.references()).To(Equal(2))
	})
	It("waits for the FUSE server that a dead supervisor left to exit, and then starts a fresh client", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		// The supervisor died, and Wait is still giving its FUSE server time to
		// flush. That server detached the mount when it got TERM, so the
		// mountpoint is a plain directory.
		child.LeaderExitedReturns(true)
		mounts.MountedReturns(false, nil)
		next := &fakes.FakeProcess{}
		nextExited := make(chan error, 1)
		next.WaitStub = func() error { return <-nextExited }
		next.LeaderExitedReturns(false)
		factory.NewReturns(next)
		response := make(chan map[string]any, 1)
		go func() { response <- call(d.handleMount, nameRequest{Name: testVolumeID}) }()
		Consistently(response, 200*time.Millisecond).ShouldNot(Receive())
		Expect(factory.NewCallCount()).To(Equal(1))
		mounts.MountedReturns(true, nil)
		exited <- nil
		var got map[string]any
		Eventually(response, 5*time.Second).Should(Receive(&got))
		Expect(got["Err"]).To(BeEmpty())
		Expect(got["Mountpoint"]).To(Equal(filepath.Join(d.mountRoot, testVolumeID)))
		Expect(factory.NewCallCount()).To(Equal(2))
		d.mu.Lock()
		defer d.mu.Unlock()
		Expect(d.volumes[testVolumeID].proc.cmd).To(BeIdenticalTo(next))
		Expect(d.volumes[testVolumeID].references()).To(Equal(2))
	})
	It("fails a Mount when the running client no longer serves its mountpoint", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		mounts.MountedReturns(false, nil)
		response := call(d.handleMount, nameRequest{Name: uniqueName(testVolumeID, containerA)})
		Expect(response["Err"]).To(ContainSubstring("not mounted"))
		Expect(response["Mountpoint"]).To(Or(BeNil(), BeEquivalentTo("")))
		mounts.MountedReturns(false, errors.New("mountinfo unavailable"))
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(ContainSubstring("mountinfo unavailable"))
		Expect(factory.NewCallCount()).To(Equal(1))
		Expect(d.volumes[testVolumeID].references()).To(Equal(1))
	})
	It("stops the clients a previous driver left before it detaches their mounts", func() {
		create()
		d.volumes[testVolumeID].legacyRefs = 1
		survivors := &fakes.FakeSurvivors{}
		d.survivors = survivors
		d.shutdownTimeout = 90 * time.Second
		survivors.StopStub = func(string, time.Duration) ([]string, error) {
			Expect(mounts.MountedUnderCallCount()).To(BeZero())
			Expect(mounts.UnmountCallCount()).To(BeZero())
			return []string{filepath.Join(d.mountRoot, testVolumeID)}, nil
		}
		Expect(d.recoverMounts()).To(Succeed())
		Expect(survivors.StopCallCount()).To(Equal(1))
		root, grace := survivors.StopArgsForCall(0)
		Expect(root).To(Equal(d.mountRoot))
		Expect(grace).To(Equal(90 * time.Second))
		survivors.StopReturns(nil, errors.New("proc unavailable"))
		survivors.StopStub = nil
		Expect(d.recoverMounts()).To(MatchError(ContainSubstring("proc unavailable")))
	})
	It("keeps running when recovery cannot save its state, and saves it in a later maintenance pass", func() {
		create()
		d.volumes[testVolumeID].legacyRefs = 2
		blocker := d.referencesPath() + ".tmp"
		Expect(os.MkdirAll(blocker, 0700)).To(Succeed())
		logs := &bytes.Buffer{}
		log.SetOutput(logs)
		DeferCleanup(func() { log.SetOutput(os.Stderr) })
		Expect(d.recoverMounts()).To(Succeed())
		Expect(d.unsaved).To(BeTrue())
		Expect(logs.String()).To(ContainSubstring("save state"))
		Expect(os.Remove(blocker)).To(Succeed())
		d.maintain()
		Expect(d.unsaved).To(BeFalse())
		contents, err := os.ReadFile(d.referencesPath())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(ContainSubstring(`"` + testVolumeID + `":2`))
	})
	It("recovers stale mounts without inventing references", func() {
		create()
		mounts.MountedReturns(true, nil)
		d.volumes[testVolumeID].legacyRefs = 1
		d.volumes[testVolumeID].containers = map[string]struct{}{containerA: {}}
		Expect(d.recoverMounts()).To(Succeed())
		Expect(mounts.UnmountArgsForCall(0)).To(Equal(filepath.Join(d.mountRoot, testVolumeID)))
		Expect(d.volumes[testVolumeID].references()).To(Equal(1))
		mounts.UnmountReturns(errors.New("busy"))
		Expect(d.recoverMounts()).To(MatchError(ContainSubstring("busy")))
		mounts.MountedReturns(false, errors.New("inspection failed"))
		Expect(d.recoverMounts()).To(MatchError("inspection failed"))
	})
	It("handles process exits, timeout and shutdown while waiting for mount readiness", func() {
		exitedWith := func(err error) *mountProcess {
			proc := &mountProcess{exited: make(chan struct{}), err: err}
			close(proc.exited)
			return proc
		}
		running := &mountProcess{exited: make(chan struct{})}
		Expect(d.waitMounted("/mnt", exitedWith(errors.New("failed")), time.Hour)).To(MatchError(ContainSubstring("failed")))
		Expect(d.waitMounted("/mnt", exitedWith(nil), time.Hour)).To(MatchError(ContainSubstring("exited before")))
		Expect(d.waitMounted("/mnt", running, 0)).To(MatchError(ContainSubstring("timed out")))
		close(d.stop)
		Expect(d.waitMounted("/mnt", running, time.Hour)).To(MatchError("driver shutting down"))
	})
	It("refuses Creates and Mounts once shutdown has begun, even for a volume whose client is running", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		close(d.stop)
		Expect(call(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(Equal("driver shutting down"))
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(Equal("driver shutting down"))
		Expect(d.volumes[testVolumeID].references()).To(Equal(1))
		Expect(factory.NewCallCount()).To(Equal(1))
	})
	It("shuts down every active child", func() {
		create()
		mounts.MountedReturns(true, nil)
		call(d.handleMount, nameRequest{Name: testVolumeID})
		d.unmountAll()
		Expect(child.SignalCallCount()).To(Equal(1))
	})
	Describe("shutdown logging", func() {
		var logs *bytes.Buffer
		BeforeEach(func() {
			logs = &bytes.Buffer{}
			log.SetOutput(logs)
			DeferCleanup(func() { log.SetOutput(os.Stderr) })
			create()
			mounts.MountedReturns(true, nil)
			Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		})
		It("logs the start, each stopped mount with its duration, and the end", func() {
			d.unmountAll()
			Expect(logs.String()).To(MatchRegexp(`(?s)stopping 1 mount.*stopped mount ` + testVolumeID + ` in \S+.*finished stopping mounts: 1 stopped, 0 failed in \S+`))
		})
		It("logs a mount that had to be killed", func() {
			d.shutdownTimeout = time.Nanosecond
			child.SignalStub = nil
			child.KillStub = func() error { exited <- errors.New("killed"); return nil }
			d.unmountAll()
			Expect(logs.String()).To(MatchRegexp(`killed mount ` + testVolumeID + ` after \S+ because it did not exit on TERM`))
			Expect(logs.String()).To(ContainSubstring("1 stopped, 0 failed"))
		})
		It("logs a mount that could not be stopped", func() {
			d.shutdownTimeout = time.Nanosecond
			child.SignalStub = func(os.Signal) error { return errors.New("no such process") }
			child.KillStub = func() error { exited <- errors.New("killed"); return errors.New("permission denied") }
			d.unmountAll()
			Expect(logs.String()).To(MatchRegexp(`failed to stop mount ` + testVolumeID + ` after \S+: .*permission denied`))
			Expect(logs.String()).To(ContainSubstring("0 stopped, 1 failed"))
		})
		It("logs the start and end when no mount is active", func() {
			d.volumes = map[string]*volume{}
			d.unmountAll()
			Expect(logs.String()).To(ContainSubstring("stopping 0 mounts"))
			Expect(logs.String()).To(ContainSubstring("0 stopped, 0 failed"))
		})
	})
	It("signals every active child before waiting for any of them on shutdown", func() {
		// Each child exits only after both have been signaled, so a shutdown
		// that waits for one child before signaling the next never finishes.
		var signaled sync.WaitGroup
		signaled.Add(2)
		children := map[string]*fakes.FakeProcess{}
		for _, id := range []string{testVolumeID, "0f0f3e4b-1c5d-4e2a-9b7f-2d8c6a4e1b3c"} {
			proc, exit := &fakes.FakeProcess{}, make(chan error, 1)
			proc.WaitStub = func() error { return <-exit }
			proc.SignalStub = func(os.Signal) error {
				signaled.Done()
				go func() { signaled.Wait(); exit <- nil }()
				return nil
			}
			children[id] = proc
			client := &mountProcess{cmd: proc, exited: make(chan struct{})}
			go func() { client.err = proc.Wait(); close(client.exited) }()
			d.volumes[id] = &volume{Subdir: "/cf-volumes/" + id, Mountpoint: filepath.Join(d.mountRoot, id), legacyRefs: 1, proc: client}
		}
		d.shutdownTimeout = time.Hour
		stopped := make(chan struct{})
		go func() { d.unmountAll(); close(stopped) }()
		Eventually(stopped, 5*time.Second).Should(BeClosed())
		for id, proc := range children {
			Expect(proc.SignalArgsForCall(0)).To(Equal(syscall.SIGTERM))
			Expect(proc.KillCallCount()).To(BeZero())
			Expect(d.volumes[id].proc).To(BeNil())
			Expect(d.volumes[id].references()).To(Equal(1))
		}
	})
	It("kills and reaps a child that ignores graceful shutdown", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		d.shutdownTimeout = time.Nanosecond
		child.SignalStub = nil
		exitChannel := exited
		child.KillStub = func() error { exitChannel <- errors.New("killed"); return nil }
		Expect(call(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(child.KillCallCount()).To(Equal(1))
		Expect(d.volumes).To(BeEmpty())
	})
	It("counts a client that exits on its own just as the stop timeout ends as stopped", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		d.mu.Lock()
		proc, mountpoint := d.volumes[testVolumeID].proc, d.volumes[testVolumeID].Mountpoint
		d.mu.Unlock()
		d.shutdownTimeout = time.Nanosecond
		child.SignalStub = nil
		exitChannel := exited
		// Wait reaps the client after the timeout fires and before Kill runs,
		// so Kill finds nothing left to kill.
		child.KillStub = func() error {
			exitChannel <- nil
			Eventually(proc.exited).Should(BeClosed())
			return os.ErrProcessDone
		}
		mounts.MountedReturns(false, nil)
		killed, err := d.stopProcess(proc, mountpoint)
		Expect(err).NotTo(HaveOccurred())
		Expect(killed).To(BeFalse())
	})
	It("logs while it waits for a killed client to exit, and starts no new client until it does", func() {
		logs := &bytes.Buffer{}
		var logsMu sync.Mutex
		log.SetOutput(lockedWriter{w: logs, mu: &logsMu})
		DeferCleanup(func() { log.SetOutput(os.Stderr) })
		logged := func() string { logsMu.Lock(); defer logsMu.Unlock(); return logs.String() }
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		d.mu.Lock()
		d.shutdownTimeout, d.reapLogInterval = time.Nanosecond, 10*time.Millisecond
		d.mu.Unlock()
		child.SignalStub = nil
		unmounted := make(chan map[string]any, 1)
		go func() { defer GinkgoRecover(); unmounted <- call(d.handleUnmount, nameRequest{Name: testVolumeID}) }()
		Eventually(logged).Should(MatchRegexp(`JuiceFS client at \S+ has not exited \S+ after it was killed`))
		create()
		mounted := make(chan map[string]any, 1)
		go func() { defer GinkgoRecover(); mounted <- call(d.handleMount, nameRequest{Name: testVolumeID}) }()
		Consistently(mounted, 50*time.Millisecond).ShouldNot(Receive())
		Expect(factory.NewCallCount()).To(Equal(1))

		exited <- errors.New("killed")
		Eventually(unmounted).Should(Receive(HaveKeyWithValue("Err", "")))
		Eventually(mounted).Should(Receive(HaveKeyWithValue("Err", "")))
	})
	It("returns paths and lists and makes absent unmount/remove idempotent", func() {
		create()
		Expect(call(d.handleGet, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(call(d.handlePath, nameRequest{Name: testVolumeID})["Err"]).To(Equal("volume is not mounted"))
		Expect(call(d.handleList, nameRequest{})["Volumes"]).To(HaveLen(1))
		Expect(call(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		// The plain-name Create still waits for its Mount until it expires.
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(ContainSubstring("about to be mounted"))
		d.clock = func() time.Time { return time.Now().Add(createLife + time.Minute) }
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(ContainSubstring("about to be mounted"))
		d.maintain()
		Expect(d.volumes).To(BeEmpty())
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(call(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
	})
	It("creates private mount overrides and cleans them up", func() {
		path := filepath.Join(GinkgoT().TempDir(), "base.json")
		Expect(os.WriteFile(path, []byte(`{"encryption":{"passphrase":"rsa-passphrase"},"volume":{"subdir":"`+testSubdir+`"}}`), 0600)).To(Succeed())
		override, cleanup, err := writeMountOverride(path, "/mount", "/cache")
		Expect(err).NotTo(HaveOccurred())
		info, err := os.Stat(override)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))
		contents, err := os.ReadFile(override)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(ContainSubstring(testSubdir))
		var config struct {
			Encryption struct{ Passphrase string } `json:"encryption"`
		}
		Expect(json.Unmarshal(contents, &config)).To(Succeed())
		Expect(config.Encryption.Passphrase).To(Equal("rsa-passphrase"))
		cleanup()
		Expect(override).NotTo(BeAnExistingFile())
		Expect(os.WriteFile(path, []byte(`{}`), 0600)).To(Succeed())
		_, _, err = writeMountOverride(path, "/mount", "/cache")
		Expect(err).To(HaveOccurred())
	})
	It("publishes driver discovery files and reports filesystem errors", func() {
		GinkgoT().Setenv("JUICEFS_DRIVER_ADDR", "")
		dir := GinkgoT().TempDir()
		Expect(registerDriver(dir)).To(Succeed())
		data, err := os.ReadFile(filepath.Join(dir, driverName+".json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("http://127.0.0.1:7591"))
		Expect(registerDriver(filepath.Join(dir, driverName+".spec", "nested"))).NotTo(Succeed())
	})
	It("listens on and publishes the configured address", func() {
		GinkgoT().Setenv("JUICEFS_DRIVER_ADDR", "")
		Expect(driverAddr()).To(Equal("127.0.0.1:7591"))
		GinkgoT().Setenv("JUICEFS_DRIVER_ADDR", "127.0.0.1:7600")
		Expect(driverAddr()).To(Equal("127.0.0.1:7600"))
		dir := GinkgoT().TempDir()
		Expect(registerDriver(dir)).To(Succeed())
		spec, err := os.ReadFile(filepath.Join(dir, driverName+".spec"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(spec)).To(Equal("http://127.0.0.1:7600"))
		data, err := os.ReadFile(filepath.Join(dir, driverName+".json"))
		Expect(err).NotTo(HaveOccurred())
		var discovery map[string]any
		Expect(json.Unmarshal(data, &discovery)).To(Succeed())
		Expect(discovery).To(HaveKeyWithValue("Addr", "http://127.0.0.1:7600"))
	})
	It("rejects malformed requests to every volume endpoint", func() {
		for _, handler := range []http.HandlerFunc{d.handleCreate, d.handleMount, d.handleUnmount, d.handleRemove, d.handleGet, d.handlePath} {
			Expect(call(handler, nameRequest{Name: "invalid"})["Err"]).NotTo(BeEmpty())
		}
		Expect(call(d.handleGet, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		Expect(call(d.handlePath, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		Expect(validID("6a8cc1ed_a799-43c8-8ea2-38c4cf14fb19")).To(BeFalse())
		Expect(validID("za8cc1ed-a799-43c8-8ea2-38c4cf14fb19")).To(BeFalse())
	})
	It("does not report persistence failures as successful create or remove", func() {
		create()
		original := d.statePath
		d.statePath = filepath.Join(d.statePath, "invalid")
		Expect(call(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": testSubdir}})["Err"]).NotTo(BeEmpty())
		Expect(call(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		Expect(d.volumes).To(HaveKey(testVolumeID))
		d.statePath = original
		Expect(d.load()).To(Succeed())
	})
	It("returns the mounted path and gracefully stops a real subprocess", func() {
		create()
		mounts.MountedReturns(true, nil)
		Expect(call(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
		Expect(call(d.handlePath, nameRequest{Name: testVolumeID})["Mountpoint"]).To(Equal(filepath.Join(d.mountRoot, testVolumeID)))
		d.unmountAll()
		Expect(runCommandUntilSignal(exec.Command("/bin/sh", "-c", "exit 0"))).To(Succeed())
		Expect(runCommandUntilSignal(exec.Command("/nonexistent"))).To(HaveOccurred())
	})
	It("reads escaped and stacked mount points from the mount table", func() {
		mountinfo := "22 1 0:21 / / rw - ext4 /dev/root rw\n" +
			"40 22 0:40 / /var/vcap/data/mounts/a\\040b rw - fuse.juicefs JuiceFS:volume rw\n" +
			"41 40 0:41 / /var/vcap/data/mounts/a\\040b rw - fuse.juicefs JuiceFS:volume rw\n" +
			"42 22 0:42 / /var/vcap/data/back\\134slash\\ rw - tmpfs tmpfs rw\n"
		Expect(parseMountPoints(mountinfo)).To(Equal([]string{"/", "/var/vcap/data/mounts/a b", "/var/vcap/data/mounts/a b", "/var/vcap/data/back\\slash\\"}))
	})
	It("inspects the host mount table without requiring a FUSE mount", func() {
		mounted, err := isMounted("/")
		Expect(err).NotTo(HaveOccurred())
		Expect(mounted).To(BeTrue())
		_, err = (hostMounts{}).Mounted("/nonexistent")
		Expect(err).NotTo(HaveOccurred())
		under, err := (hostMounts{}).MountedUnder("/")
		Expect(err).NotTo(HaveOccurred())
		Expect(under).NotTo(BeEmpty())
		Expect(under).NotTo(ContainElement("/"))
		Expect((hostMounts{}).MountedUnder("/nonexistent")).To(BeEmpty())
		Expect(mountWithOverrides("/nonexistent", "/mount", "/cache")).To(HaveOccurred())
	})
})

// lockedWriter serializes writes from the goroutines that log during a spec.
type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
