package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/fakes"
	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// mountTable models the host mount table and the driver's directories the way
// a real kernel treats a FUSE mount. A live mount behaves like a directory. A
// dead mount, which a JuiceFS client leaves when it crashes, fails stat with
// ENOTCONN, so os.MkdirAll falls through to mkdir and fails with EEXIST, and
// os.Remove fails with EBUSY, until the mount is detached.
type mountTable struct {
	mu         sync.Mutex
	live       map[string]bool
	dead       map[string]bool
	unmountErr error
	detached   []string
}

func newMountTable() *mountTable {
	return &mountTable{live: map[string]bool{}, dead: map[string]bool{}}
}

func (t *mountTable) Mounted(path string) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.live[path] || t.dead[path], nil
}

func (t *mountTable) Unmount(path string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unmountErr != nil {
		return t.unmountErr
	}
	if !t.live[path] && !t.dead[path] {
		return &os.PathError{Op: "umount", Path: path, Err: syscall.EINVAL}
	}
	delete(t.live, path)
	delete(t.dead, path)
	t.detached = append(t.detached, path)
	return nil
}

func (t *mountTable) MountedUnder(root string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var paths []string
	for _, set := range []map[string]bool{t.live, t.dead} {
		for path := range set {
			if strings.HasPrefix(path, root+"/") {
				paths = append(paths, path)
			}
		}
	}
	return paths, nil
}

func (t *mountTable) stat(path string) error {
	t.mu.Lock()
	dead := t.dead[path]
	t.mu.Unlock()
	if dead {
		return &os.PathError{Op: "stat", Path: path, Err: syscall.ENOTCONN}
	}
	_, err := os.Stat(path)
	return err
}

func (t *mountTable) MkdirAll(path string, perm os.FileMode) error {
	err := t.stat(path)
	if errors.Is(err, syscall.ENOTCONN) {
		return &os.PathError{Op: "mkdir", Path: path, Err: syscall.EEXIST}
	}
	return os.MkdirAll(path, perm)
}

func (t *mountTable) Remove(path string) error {
	if mounted, _ := t.Mounted(path); mounted {
		return &os.PathError{Op: "remove", Path: path, Err: syscall.EBUSY}
	}
	return os.Remove(path)
}

func (t *mountTable) mount(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live[path] = true
}

// crash turns a live mount into the dead mount a crashed client leaves.
func (t *mountTable) crash(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.live, path)
	t.dead[path] = true
}

func (t *mountTable) failUnmounts(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unmountErr = err
}

func (t *mountTable) wasDetached(path string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Contains(t.detached, path)
}

// tableClients starts fake JuiceFS clients that mount the volume in the table
// when they start.
type tableClients struct {
	*mountClients
	table      *mountTable
	mountpoint string
}

func (c tableClients) New(path string, args ...string) process.Process {
	child := c.mountClients.New(path, args...).(*fakes.FakeProcess)
	child.StartStub = func() error { c.table.mount(c.mountpoint); return nil }
	return child
}

var _ = Describe("Dead mounts", func() {
	var (
		root    string
		table   *mountTable
		clients *mountClients
	)
	mountpoint := func() string { return filepath.Join(root, "mounts", testVolumeID) }
	nameA := uniqueName(testVolumeID, containerA)
	nameB := uniqueName(testVolumeID, containerB)
	BeforeEach(func() {
		root, table, clients = GinkgoT().TempDir(), newMountTable(), &mountClients{}
	})
	start := func() *driver {
		d := &driver{volumes: map[string]*volume{}, statePath: filepath.Join(root, "state.json"), mountRoot: filepath.Join(root, "mounts"), cacheRoot: filepath.Join(root, "cache"), baseConfig: map[string]any{"volume": map[string]any{"name": "volume"}}, mounts: table, dirs: table, processes: tableClients{mountClients: clients, table: table, mountpoint: mountpoint()}, stop: make(chan struct{}), bootID: func() string { return "boot-1" }}
		Expect(d.load()).To(Succeed())
		Expect(d.recoverMounts()).To(Succeed())
		return d
	}
	create := func(d *driver, name string) {
		Expect(callHandler(d.handleCreate, createRequest{Name: name, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
	}
	mountResponse := func(d *driver, name string) map[string]any {
		create(d, name)
		return callHandler(d.handleMount, nameRequest{Name: name})
	}
	// crash kills client i and leaves its mount dead, as an out-of-memory kill
	// of the JuiceFS client does.
	crash := func(d *driver, i int) {
		table.crash(mountpoint())
		clients.mu.Lock()
		exit := clients.exits[i]
		clients.mu.Unlock()
		exit <- errors.New("signal: killed")
		Eventually(func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.volumes[testVolumeID].proc.hasExited()
		}).Should(BeTrue())
	}

	It("models a dead mount the way the kernel reports it", func() {
		Expect(os.MkdirAll(mountpoint(), 0755)).To(Succeed())
		table.mount(mountpoint())
		table.crash(mountpoint())
		Expect(table.stat(mountpoint())).To(MatchError(syscall.ENOTCONN))
		Expect(table.MkdirAll(mountpoint(), 0755)).To(MatchError(syscall.EEXIST))
		Expect(table.Remove(mountpoint())).To(MatchError(syscall.EBUSY))
		Expect(table.Unmount(mountpoint())).To(Succeed())
		Expect(table.MkdirAll(mountpoint(), 0755)).To(Succeed())
	})

	It("detaches a crashed client's dead mount and starts a new client for the next container", func() {
		d := start()
		Expect(mountResponse(d, nameA)["Err"]).To(BeEmpty())
		crash(d, 0)

		response := mountResponse(d, nameB)
		Expect(response["Err"]).To(BeEmpty())
		Expect(response["Mountpoint"]).To(Equal(mountpoint()))
		Expect(table.wasDetached(mountpoint())).To(BeTrue())
		Expect(clients.count()).To(Equal(2))
		Expect(table.Mounted(mountpoint())).To(BeTrue())
	})

	It("keeps a crashed client until its dead mount is detached, so the last Unmount detaches it", func() {
		d := start()
		Expect(mountResponse(d, nameA)["Err"]).To(BeEmpty())
		crash(d, 0)

		table.failUnmounts(errors.New("device or resource busy"))
		Expect(mountResponse(d, nameB)["Err"]).To(ContainSubstring("device or resource busy"))
		Expect(clients.count()).To(Equal(1))

		table.failUnmounts(nil)
		Expect(callHandler(d.handleUnmount, nameRequest{Name: nameA})["Err"]).To(BeEmpty())
		Expect(table.Mounted(mountpoint())).To(BeFalse())
		Expect(d.volumes).To(BeEmpty())
		Expect(mountpoint()).NotTo(BeADirectory())
	})

	It("keeps a volume in state while its dead mount cannot be detached, and detaches it after a restart", func() {
		d := start()
		Expect(mountResponse(d, nameA)["Err"]).To(BeEmpty())
		crash(d, 0)
		table.failUnmounts(errors.New("device or resource busy"))
		Expect(mountResponse(d, nameB)["Err"]).NotTo(BeEmpty())
		Expect(callHandler(d.handleUnmount, nameRequest{Name: nameA})["Err"]).To(BeEmpty())
		Expect(callHandler(d.handleUnmount, nameRequest{Name: nameB})["Err"]).To(BeEmpty())

		Expect(table.Mounted(mountpoint())).To(BeTrue())
		Expect(d.volumes).To(HaveKey(testVolumeID))
		contents, err := os.ReadFile(filepath.Join(root, "state.json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(ContainSubstring(testVolumeID))

		table.failUnmounts(nil)
		after := start()
		Expect(table.Mounted(mountpoint())).To(BeFalse())
		Expect(after.volumes).To(BeEmpty())
		Expect(mountResponse(after, nameB)["Err"]).To(BeEmpty())
		Expect(clients.count()).To(Equal(2))
	})

	It("detaches mounts under the mount root that the state file does not know about at startup", func() {
		forgotten := filepath.Join(root, "mounts", "0f0f3e4b-1c5d-4e2a-9b7f-2d8c6a4e1b3c")
		for _, path := range []string{mountpoint(), forgotten} {
			Expect(os.MkdirAll(path, 0755)).To(Succeed())
			table.mount(path)
		}
		table.crash(mountpoint())
		outside := filepath.Join(root, "elsewhere")
		table.mount(outside)

		d := start()
		Expect(d.volumes).To(BeEmpty())
		Expect(table.Mounted(mountpoint())).To(BeFalse())
		Expect(table.Mounted(forgotten)).To(BeFalse())
		Expect(table.Mounted(outside)).To(BeTrue())
		Expect(mountpoint()).NotTo(BeADirectory())
		Expect(forgotten).NotTo(BeADirectory())
		Expect(mountResponse(d, nameA)["Err"]).To(BeEmpty())
	})

	It("fails startup when a mount under the mount root cannot be detached", func() {
		Expect(os.MkdirAll(mountpoint(), 0755)).To(Succeed())
		table.mount(mountpoint())
		table.crash(mountpoint())
		table.failUnmounts(errors.New("device or resource busy"))
		d := &driver{volumes: map[string]*volume{}, statePath: filepath.Join(root, "state.json"), mountRoot: filepath.Join(root, "mounts"), mounts: table, dirs: table}
		Expect(d.recoverMounts()).To(MatchError(ContainSubstring("device or resource busy")))
	})
})
