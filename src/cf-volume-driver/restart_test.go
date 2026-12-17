package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/fakes"
	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	containerA = "a2e6a385-6c1f-4f3b-8d7e-0c9d5b8e4f10"
	containerB = "b7c1d2e3-4f5a-4b6c-9d8e-1f2a3b4c5d6e"
)

// callHandler sends one JSON request to a driver handler and decodes the
// JSON response.
func callHandler(handler http.HandlerFunc, body any) map[string]any {
	encoded, err := json.Marshal(body)
	Expect(err).NotTo(HaveOccurred())
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(encoded)))
	var response map[string]any
	Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
	return response
}

// uniqueName is the volume name volman sends for a container when the driver
// advertises UniqueVolumeIds.
func uniqueName(volumeID, container string) string { return volumeID + "_" + container }

// mountClients hands out a fresh fake JuiceFS client for every mount. Each
// client exits when it is killed, and when it receives SIGTERM unless
// ignoreTerm is set, in which case it waits for release.
type mountClients struct {
	mu         sync.Mutex
	started    []*fakes.FakeProcess
	exits      []chan error
	ignoreTerm bool
}

func (c *mountClients) New(string, ...string) process.Process {
	child, exit := &fakes.FakeProcess{}, make(chan error, 1)
	child.WaitStub = func() error { return <-exit }
	c.mu.Lock()
	ignoreTerm := c.ignoreTerm
	c.mu.Unlock()
	child.SignalStub = func(os.Signal) error {
		if ignoreTerm {
			return nil
		}
		select {
		case exit <- nil:
		default:
		}
		return nil
	}
	child.KillStub = func() error {
		select {
		case exit <- errors.New("killed"):
		default:
		}
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started = append(c.started, child)
	c.exits = append(c.exits, exit)
	return child
}

// release makes client i exit as if it had finished unmounting.
func (c *mountClients) release(i int) {
	c.mu.Lock()
	exit := c.exits[i]
	c.mu.Unlock()
	select {
	case exit <- nil:
	default:
	}
}

func (c *mountClients) client(i int) *fakes.FakeProcess {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started[i]
}

func (c *mountClients) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.started)
}

var _ = Describe("Driver restart", func() {
	var (
		root    string
		boot    string
		mounts  *fakes.FakeMounts
		clients *mountClients
	)
	BeforeEach(func() {
		root, boot = GinkgoT().TempDir(), "boot-1"
		mounts, clients = &fakes.FakeMounts{}, &mountClients{}
		mounts.MountedReturns(true, nil)
	})
	// start builds a driver over the shared state and mount directories and
	// runs the same startup steps as main.
	start := func() *driver {
		d := &driver{volumes: map[string]*volume{}, statePath: filepath.Join(root, "state.json"), mountRoot: filepath.Join(root, "mounts"), cacheRoot: filepath.Join(root, "cache"), baseConfig: map[string]any{"volume": map[string]any{"name": "volume"}}, mounts: mounts, processes: clients, stop: make(chan struct{}), bootID: func() string { return boot }}
		Expect(d.load()).To(Succeed())
		Expect(d.recoverMounts()).To(Succeed())
		return d
	}
	mount := func(d *driver, name string) {
		Expect(callHandler(d.handleCreate, createRequest{Name: name, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
		response := callHandler(d.handleMount, nameRequest{Name: name})
		Expect(response["Err"]).To(BeEmpty())
		Expect(response["Mountpoint"]).To(Equal(filepath.Join(root, "mounts", testVolumeID)))
	}
	unmount := func(d *driver, name string) {
		Expect(callHandler(d.handleUnmount, nameRequest{Name: name})["Err"]).To(BeEmpty())
	}

	DescribeTable("an Unmount from a container mounted before the restart leaves a newer container's mount in place",
		func(nameA, nameB string, clientsSurvive bool) {
			before := start()
			mount(before, nameA)
			if !clientsSurvive {
				before.unmountAll()
				Expect(clients.client(0).SignalCallCount()).To(Equal(1))
			}

			after := start()
			mount(after, nameB)
			Expect(clients.count()).To(Equal(2))
			newer := clients.client(1)

			unmount(after, nameA)
			Expect(newer.SignalCallCount()).To(BeZero())
			Expect(callHandler(after.handlePath, nameRequest{Name: nameB})["Mountpoint"]).To(Equal(filepath.Join(root, "mounts", testVolumeID)))

			unmount(after, nameB)
			Expect(newer.SignalCallCount()).To(Equal(1))
			if clientsSurvive {
				Expect(clients.client(0).SignalCallCount()).To(BeZero())
			}
		},
		Entry("with per-container names after the clients stopped", uniqueName(testVolumeID, containerA), uniqueName(testVolumeID, containerB), false),
		Entry("with per-container names after the clients survived", uniqueName(testVolumeID, containerA), uniqueName(testVolumeID, containerB), true),
		Entry("with plain names after the clients stopped", testVolumeID, testVolumeID, false),
		Entry("with plain names after the clients survived", testVolumeID, testVolumeID, true),
	)

	It("forgets plain-name references saved before a reboot", func() {
		before := start()
		mount(before, testVolumeID)
		mount(before, testVolumeID)
		before.unmountAll()

		Expect(start().volumes[testVolumeID].references()).To(Equal(2))
		boot = "boot-2"
		after := start()
		Expect(after.volumes).To(BeEmpty())
		mount(after, testVolumeID)
		unmount(after, testVolumeID)
		Expect(clients.client(1).SignalCallCount()).To(Equal(1))
	})

	It("mounts a volume that was created before a driver restart", func() {
		before := start()
		Expect(callHandler(before.handleCreate, createRequest{Name: uniqueName(testVolumeID, containerA), Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
		before.unmountAll()

		after := start()
		response := callHandler(after.handleMount, nameRequest{Name: uniqueName(testVolumeID, containerA)})
		Expect(response["Err"]).To(BeEmpty())
		Expect(response["Mountpoint"]).To(Equal(filepath.Join(root, "mounts", testVolumeID)))
		Expect(after.volumes[testVolumeID].references()).To(Equal(1))
	})

	It("keeps the state file readable by a driver that predates the references file", func() {
		d := start()
		mount(d, testVolumeID)
		contents, err := os.ReadFile(filepath.Join(root, "state.json"))
		Expect(err).NotTo(HaveOccurred())
		var state map[string]string
		Expect(json.Unmarshal(contents, &state)).To(Succeed())
		Expect(state).To(Equal(map[string]string{testVolumeID: testSubdir}))
	})

	DescribeTable("starts with a warning when the references file is torn",
		func(contents string) {
			logs := &bytes.Buffer{}
			log.SetOutput(logs)
			DeferCleanup(func() { log.SetOutput(os.Stderr) })
			before := start()
			mount(before, testVolumeID)
			before.unmountAll()
			Expect(os.WriteFile(filepath.Join(root, "references.json"), []byte(contents), 0600)).To(Succeed())

			after := start()
			Expect(logs.String()).To(ContainSubstring("ignoring unreadable volume references"))
			Expect(filepath.Join(root, "references.json.corrupt")).To(BeAnExistingFile())
			Expect(after.volumes).To(BeEmpty())
			mount(after, testVolumeID)
			unmount(after, testVolumeID)
			Expect(clients.client(1).SignalCallCount()).To(Equal(1))
		},
		Entry("with broken JSON", "broken"),
		Entry("with an empty file", ""),
	)

	DescribeTable("starts empty with a warning when the state file is torn",
		func(contents string) {
			logs := &bytes.Buffer{}
			log.SetOutput(logs)
			DeferCleanup(func() { log.SetOutput(os.Stderr) })
			before := start()
			mount(before, testVolumeID)
			before.unmountAll()
			Expect(os.WriteFile(filepath.Join(root, "state.json"), []byte(contents), 0600)).To(Succeed())

			after := start()
			Expect(logs.String()).To(ContainSubstring("ignoring unreadable volume state"))
			kept, err := os.ReadFile(filepath.Join(root, "state.json.corrupt"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(kept)).To(Equal(contents))
			Expect(after.volumes).To(BeEmpty())
			mount(after, testVolumeID)
			unmount(after, testVolumeID)
			Expect(clients.client(1).SignalCallCount()).To(Equal(1))
		},
		Entry("with broken JSON", "broken"),
		Entry("with an empty file", ""),
	)

	It("writes the plain-name counts before the volume list, so a failed save leaves the counts high", func() {
		d := start()
		mount(d, testVolumeID)
		Expect(os.Mkdir(filepath.Join(root, "state.json.tmp"), 0700)).To(Succeed())
		Expect(callHandler(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": testSubdir}})["Err"]).NotTo(BeEmpty())
		Expect(callHandler(d.handleMount, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		contents, err := os.ReadFile(filepath.Join(root, "references.json"))
		Expect(err).NotTo(HaveOccurred())
		var references persistedReferences
		Expect(json.Unmarshal(contents, &references)).To(Succeed())
		Expect(references.Legacy).To(HaveKeyWithValue(testVolumeID, 2))
		Expect(d.volumes[testVolumeID].references()).To(Equal(1))
	})

	It("releases a plain-name reference whose save fails and writes the true count on a later save", func() {
		savedCount := func() int {
			contents, err := os.ReadFile(filepath.Join(root, "references.json"))
			Expect(err).NotTo(HaveOccurred())
			var references persistedReferences
			Expect(json.Unmarshal(contents, &references)).To(Succeed())
			return references.Legacy[testVolumeID]
		}
		d := start()
		mount(d, testVolumeID)
		mount(d, testVolumeID)
		Expect(savedCount()).To(Equal(2))

		blocked := filepath.Join(root, "references.json.tmp")
		Expect(os.Mkdir(blocked, 0700)).To(Succeed())
		Expect(callHandler(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		Expect(d.volumes[testVolumeID].references()).To(Equal(1))
		Expect(clients.client(0).SignalCallCount()).To(BeZero())
		Expect(savedCount()).To(Equal(2))

		Expect(os.Remove(blocked)).To(Succeed())
		d.maintain()
		Expect(savedCount()).To(Equal(1))

		unmount(d, testVolumeID)
		Expect(clients.client(0).SignalCallCount()).To(Equal(1))
		Expect(d.volumes).To(BeEmpty())
	})

	It("stops the client when the last plain-name reference is released even though its save fails", func() {
		d := start()
		mount(d, testVolumeID)
		blocked := filepath.Join(root, "references.json.tmp")
		Expect(os.Mkdir(blocked, 0700)).To(Succeed())
		Expect(callHandler(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).NotTo(BeEmpty())
		Expect(clients.client(0).SignalCallCount()).To(Equal(1))
		Expect(d.volumes).To(HaveKey(testVolumeID))

		Expect(os.Remove(blocked)).To(Succeed())
		d.maintain()
		Expect(d.volumes).To(BeEmpty())
		Expect(start().volumes).To(BeEmpty())
	})

	It("leaves no temporary files beside the state", func() {
		d := start()
		mount(d, testVolumeID)
		entries, err := os.ReadDir(root)
		Expect(err).NotTo(HaveOccurred())
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		Expect(names).To(ConsistOf("state.json", "references.json", "mounts", "cache"))
		for _, name := range []string{"state.json", "references.json"} {
			info, err := os.Stat(filepath.Join(root, name))
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))
		}
	})

	It("counts each container once and ignores Unmounts from containers without a reference", func() {
		d := start()
		mount(d, uniqueName(testVolumeID, containerA))
		mount(d, uniqueName(testVolumeID, containerA))
		mount(d, uniqueName(testVolumeID, containerB))
		Expect(clients.count()).To(Equal(1))
		Expect(d.volumes[testVolumeID].references()).To(Equal(2))

		unmount(d, uniqueName(testVolumeID, "c0ffee00-0000-4000-8000-000000000000"))
		unmount(d, uniqueName(testVolumeID, containerA))
		unmount(d, uniqueName(testVolumeID, containerA))
		Expect(clients.client(0).SignalCallCount()).To(BeZero())
		Expect(callHandler(d.handleGet, nameRequest{Name: uniqueName(testVolumeID, containerA)})["Volume"]).NotTo(HaveKey("Mountpoint"))
		Expect(callHandler(d.handlePath, nameRequest{Name: uniqueName(testVolumeID, containerA)})["Err"]).To(Equal("volume is not mounted"))
		Expect(callHandler(d.handleGet, nameRequest{Name: uniqueName(testVolumeID, containerB)})["Volume"]).To(HaveKeyWithValue("MountCount", BeNumerically("==", 1)))
		Expect(callHandler(d.handleRemove, nameRequest{Name: uniqueName(testVolumeID, containerB)})["Err"]).To(Equal("cannot remove a mounted volume"))
		Expect(callHandler(d.handleRemove, nameRequest{Name: uniqueName(testVolumeID, containerA)})["Err"]).To(BeEmpty())
		Expect(callHandler(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(Equal("cannot remove a mounted volume"))

		unmount(d, uniqueName(testVolumeID, containerB))
		Expect(clients.client(0).SignalCallCount()).To(Equal(1))
		Expect(callHandler(d.handleRemove, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
	})

	It("lists every reference so the rep's startup purge releases the mount", func() {
		d := start()
		mount(d, testVolumeID)
		mount(d, testVolumeID)
		mount(d, uniqueName(testVolumeID, containerA))
		mount(d, uniqueName(testVolumeID, containerB))
		var names []string
		for _, entry := range callHandler(d.handleList, nameRequest{})["Volumes"].([]any) {
			names = append(names, entry.(map[string]any)["Name"].(string))
		}
		Expect(names).To(ConsistOf(testVolumeID, testVolumeID, uniqueName(testVolumeID, containerA), uniqueName(testVolumeID, containerB)))
		for _, name := range names {
			Expect(clients.client(0).SignalCallCount()).To(BeZero())
			unmount(d, name)
		}
		Expect(clients.client(0).SignalCallCount()).To(Equal(1))
		Expect(d.volumes).To(BeEmpty())
	})

	It("accepts only volume ids and container guids in per-container names", func() {
		d := start()
		create := func(name string) any {
			return callHandler(d.handleCreate, createRequest{Name: name, Opts: map[string]any{"subdir": testSubdir}})["Err"]
		}
		Expect(create(uniqueName(testVolumeID, containerA))).To(BeEmpty())
		Expect(create(uniqueName(testVolumeID, "task=guid.1"))).To(BeEmpty())
		for _, name := range []string{testVolumeID + "_", testVolumeID + "_a_b", testVolumeID + "_../x", "other_" + containerA, uniqueName(testVolumeID, string(make([]byte, 256)))} {
			Expect(create(name)).To(Equal("invalid volume id"), name)
		}
		other := "0f0f3e4b-1c5d-4e2a-9b7f-2d8c6a4e1b3c"
		Expect(create(uniqueName(other, containerA))).To(ContainSubstring("subdir matching the volume id"))
	})

	It("advertises unique volume ids so volman names each container's references", func() {
		GinkgoT().Setenv("JUICEFS_DRIVER_ADDR", "")
		dir := GinkgoT().TempDir()
		Expect(registerDriver(dir)).To(Succeed())
		data, err := os.ReadFile(filepath.Join(dir, driverName+".json"))
		Expect(err).NotTo(HaveOccurred())
		var discovery map[string]any
		Expect(json.Unmarshal(data, &discovery)).To(Succeed())
		Expect(discovery).To(HaveKeyWithValue("UniqueVolumeIds", true))
	})

	Describe("volumes without a reference", func() {
		mountsDir := func() string { return filepath.Join(root, "mounts") }
		persisted := func() map[string]string {
			contents, err := os.ReadFile(filepath.Join(root, "state.json"))
			Expect(err).NotTo(HaveOccurred())
			var state map[string]string
			Expect(json.Unmarshal(contents, &state)).To(Succeed())
			return state
		}
		listed := func(d *driver) []any { return callHandler(d.handleList, nameRequest{})["Volumes"].([]any) }
		nameA := uniqueName(testVolumeID, containerA)
		nameB := uniqueName(testVolumeID, containerB)

		It("forgets a volume, its state, and its mount files once the last container unmounts, and mounts it again later", func() {
			d := start()
			mount(d, nameA)
			Expect(persisted()).To(HaveKey(testVolumeID))
			Expect(filepath.Join(mountsDir(), testVolumeID)).To(BeADirectory())
			Expect(filepath.Join(mountsDir(), testVolumeID+".json")).To(BeAnExistingFile())

			unmount(d, nameA)
			Expect(d.volumes).To(BeEmpty())
			Expect(persisted()).To(BeEmpty())
			Expect(filepath.Join(mountsDir(), testVolumeID)).NotTo(BeADirectory())
			Expect(filepath.Join(mountsDir(), testVolumeID+".json")).NotTo(BeAnExistingFile())
			Expect(listed(d)).To(BeEmpty())

			mount(d, nameB)
			Expect(clients.count()).To(Equal(2))
			Expect(persisted()).To(HaveKey(testVolumeID))
		})

		It("keeps the volume while another container still holds a reference", func() {
			d := start()
			mount(d, nameA)
			mount(d, nameB)
			unmount(d, nameA)
			Expect(d.volumes).To(HaveKey(testVolumeID))
			Expect(clients.client(0).SignalCallCount()).To(BeZero())
			unmount(d, nameB)
			Expect(d.volumes).To(BeEmpty())
		})

		It("keeps a volume that a container created and has not yet mounted", func() {
			d := start()
			mount(d, nameA)
			Expect(callHandler(d.handleCreate, createRequest{Name: nameB, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
			unmount(d, nameA)
			Expect(d.volumes).To(HaveKey(testVolumeID))
			Expect(callHandler(d.handleMount, nameRequest{Name: nameB})["Err"]).To(BeEmpty())
			Expect(d.volumes[testVolumeID].references()).To(Equal(1))
		})

		It("forgets a volume whose container created it and then unmounted without mounting", func() {
			d := start()
			Expect(callHandler(d.handleCreate, createRequest{Name: nameA, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
			Expect(d.volumes).To(HaveKey(testVolumeID))
			unmount(d, nameA)
			Expect(d.volumes).To(BeEmpty())
		})

		DescribeTable("forgets a volume whose Create was never followed by its Mount once the Create expires",
			func(name string) {
				now := time.Now()
				d := start()
				d.clock = func() time.Time { return now }
				Expect(callHandler(d.handleCreate, createRequest{Name: name, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())

				now = now.Add(createLife - time.Second)
				d.maintain()
				Expect(d.volumes).To(HaveKey(testVolumeID))

				now = now.Add(2 * time.Second)
				d.maintain()
				Expect(d.volumes).To(BeEmpty())
				Expect(persisted()).To(BeEmpty())

				mount(d, name)
				Expect(d.volumes[testVolumeID].references()).To(Equal(1))
			},
			Entry("with a per-container name", nameA),
			Entry("with a plain name", testVolumeID),
		)

		It("expires Creates on a timer until shutdown begins", func() {
			d := start()
			Expect(callHandler(d.handleCreate, createRequest{Name: nameA, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
			d.mu.Lock()
			d.clock = func() time.Time { return time.Now().Add(createLife + time.Minute) }
			d.mu.Unlock()
			stopped := make(chan struct{})
			go func() { d.maintainUntilStopped(time.Millisecond); close(stopped) }()
			Eventually(func() int {
				d.mu.Lock()
				defer d.mu.Unlock()
				return len(d.volumes)
			}).Should(BeZero())
			close(d.stop)
			Eventually(stopped).Should(BeClosed())
		})

		It("settles the oldest plain-name Create when its Mount arrives", func() {
			now := time.Now()
			d := start()
			d.clock = func() time.Time { return now }
			Expect(callHandler(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
			now = now.Add(createLife / 2)
			mount(d, testVolumeID)
			unmount(d, testVolumeID)
			Expect(d.volumes).To(HaveKey(testVolumeID))
			now = now.Add(createLife/2 + time.Second)
			d.maintain()
			Expect(d.volumes).To(HaveKey(testVolumeID))
			now = now.Add(createLife / 2)
			d.maintain()
			Expect(d.volumes).To(BeEmpty())
		})

		Describe("Remove", func() {
			remove := func(d *driver, name string) any {
				return callHandler(d.handleRemove, nameRequest{Name: name})["Err"]
			}
			idleVolume := func() *driver {
				d := start()
				d.volumes[testVolumeID] = &volume{Subdir: testSubdir}
				Expect(d.save()).To(Succeed())
				Expect(os.MkdirAll(filepath.Join(mountsDir(), testVolumeID), 0755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(mountsDir(), testVolumeID+".json"), []byte("{}"), 0600)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(mountsDir(), testVolumeID+".pid"), []byte("1 1 boot\n"), 0644)).To(Succeed())
				return d
			}

			It("removes an idle volume along with its state and mount files", func() {
				d := idleVolume()
				Expect(remove(d, testVolumeID)).To(BeEmpty())
				Expect(d.volumes).To(BeEmpty())
				Expect(persisted()).To(BeEmpty())
				Expect(filepath.Join(mountsDir(), testVolumeID)).NotTo(BeADirectory())
				Expect(filepath.Join(mountsDir(), testVolumeID+".json")).NotTo(BeAnExistingFile())
				Expect(filepath.Join(mountsDir(), testVolumeID+".pid")).NotTo(BeAnExistingFile())
			})

			It("keeps a volume whose Create is still waiting for its Mount", func() {
				d := start()
				Expect(callHandler(d.handleCreate, createRequest{Name: testVolumeID, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
				Expect(remove(d, testVolumeID)).To(ContainSubstring("about to be mounted"))
				Expect(d.volumes).To(HaveKey(testVolumeID))
				Expect(persisted()).To(HaveKey(testVolumeID))
			})

			It("keeps a volume whose stale mount cannot be detached", func() {
				d := idleVolume()
				mounts.UnmountReturns(errors.New("device or resource busy"))
				Expect(remove(d, testVolumeID)).To(ContainSubstring("device or resource busy"))
				Expect(d.volumes).To(HaveKey(testVolumeID))
				Expect(persisted()).To(HaveKey(testVolumeID))
			})

			It("keeps the volume in memory and on disk in step when the save fails", func() {
				d := idleVolume()
				Expect(os.Mkdir(filepath.Join(root, "references.json.tmp"), 0700)).To(Succeed())
				Expect(remove(d, testVolumeID)).NotTo(BeEmpty())
				Expect(d.volumes).To(HaveKey(testVolumeID))
				Expect(persisted()).To(HaveKey(testVolumeID))
				Expect(filepath.Join(mountsDir(), testVolumeID)).To(BeADirectory())
			})

			It("settles a container's own Create and forgets the volume when nothing else needs it", func() {
				d := start()
				Expect(callHandler(d.handleCreate, createRequest{Name: nameA, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
				Expect(callHandler(d.handleCreate, createRequest{Name: nameB, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
				Expect(remove(d, nameA)).To(BeEmpty())
				Expect(d.volumes).To(HaveKey(testVolumeID))
				Expect(remove(d, nameB)).To(BeEmpty())
				Expect(d.volumes).To(BeEmpty())
				Expect(persisted()).To(BeEmpty())
			})
		})

		It("forgets an idle volume when the rep's purge unmounts it", func() {
			d := start()
			d.volumes[testVolumeID] = &volume{Subdir: testSubdir}
			Expect(d.save()).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(mountsDir(), testVolumeID), 0755)).To(Succeed())
			Expect(listed(d)).To(HaveLen(1))
			unmount(d, testVolumeID)
			Expect(d.volumes).To(BeEmpty())
			Expect(persisted()).To(BeEmpty())
			Expect(filepath.Join(mountsDir(), testVolumeID)).NotTo(BeADirectory())
		})

		It("drops stale volumes and their mount files at startup but keeps volumes with plain-name references", func() {
			other := "0f0f3e4b-1c5d-4e2a-9b7f-2d8c6a4e1b3c"
			before := start()
			mount(before, nameA)
			Expect(callHandler(before.handleCreate, createRequest{Name: other, Opts: map[string]any{"subdir": "/cf-volumes/" + other}})["Err"]).To(BeEmpty())
			Expect(callHandler(before.handleMount, nameRequest{Name: other})["Err"]).To(BeEmpty())
			before.unmountAll()
			Expect(persisted()).To(HaveLen(2))

			after := start()
			Expect(after.volumes).To(HaveLen(1))
			Expect(after.volumes).To(HaveKey(other))
			Expect(persisted()).To(HaveLen(1))
			Expect(filepath.Join(mountsDir(), testVolumeID)).NotTo(BeADirectory())
			Expect(filepath.Join(mountsDir(), testVolumeID+".json")).NotTo(BeAnExistingFile())
			Expect(filepath.Join(mountsDir(), other)).To(BeADirectory())
		})
	})
})
