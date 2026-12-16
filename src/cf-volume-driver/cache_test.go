package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/fakes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Cache pruning", func() {
	const otherVolumeID = "0f0f3e4b-1c5d-4e2a-9b7f-2d8c6a4e1b3c"
	var (
		root    string
		now     time.Time
		d       *driver
		clients *mountClients
		logs    *bytes.Buffer
	)
	cacheDir := func(id string) string { return filepath.Join(root, "cache", id) }
	nameA := uniqueName(testVolumeID, containerA)
	BeforeEach(func() {
		root, now, clients, logs = GinkgoT().TempDir(), time.Now(), &mountClients{}, &bytes.Buffer{}
		log.SetOutput(logs)
		DeferCleanup(func() { log.SetOutput(os.Stderr) })
		mounts := &fakes.FakeMounts{}
		mounts.MountedReturns(true, nil)
		d = &driver{volumes: map[string]*volume{}, statePath: filepath.Join(root, "state.json"), mountRoot: filepath.Join(root, "mounts"), cacheRoot: filepath.Join(root, "cache"), baseConfig: map[string]any{"volume": map[string]any{"name": "volume"}}, mounts: mounts, processes: clients, stop: make(chan struct{}), bootID: func() string { return "boot-1" }, clock: func() time.Time { return now }, cacheRetention: 24 * time.Hour}
		Expect(d.load()).To(Succeed())
		Expect(d.recoverMounts()).To(Succeed())
	})
	mount := func(name string) {
		Expect(callHandler(d.handleCreate, createRequest{Name: name, Opts: map[string]any{"subdir": testSubdir}})["Err"]).To(BeEmpty())
		Expect(callHandler(d.handleMount, nameRequest{Name: name})["Err"]).To(BeEmpty())
	}
	// leftCache makes a cache directory that an earlier driver left, last
	// used at the given time.
	leftCache := func(name string, used time.Time) string {
		dir := filepath.Join(root, "cache", name)
		Expect(os.MkdirAll(filepath.Join(dir, "fs-uuid", "raw", "chunks"), 0700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "fs-uuid", "raw", "chunks", "1_0_4"), []byte("data"), 0600)).To(Succeed())
		Expect(os.Chtimes(dir, used, used)).To(Succeed())
		return dir
	}

	It("removes the cache of a forgotten volume once it has gone unused for the retention period", func() {
		mount(nameA)
		Expect(cacheDir(testVolumeID)).To(BeADirectory())
		Expect(callHandler(d.handleUnmount, nameRequest{Name: nameA})["Err"]).To(BeEmpty())
		Expect(d.volumes).To(BeEmpty())
		Expect(cacheDir(testVolumeID)).To(BeADirectory())

		now = now.Add(24*time.Hour - time.Minute)
		d.maintain()
		Expect(cacheDir(testVolumeID)).To(BeADirectory())

		now = now.Add(2 * time.Minute)
		d.maintain()
		Expect(cacheDir(testVolumeID)).NotTo(BeADirectory())
		Expect(os.ReadDir(filepath.Join(root, "cache"))).To(BeEmpty())
		Expect(logs.String()).To(ContainSubstring("removing the cache of volume " + testVolumeID))
	})

	It("keeps the cache of a volume in the state file however old it is", func() {
		leftCache(testVolumeID, now.Add(-365*24*time.Hour))
		mount(nameA)
		now = now.Add(48 * time.Hour)
		d.maintain()
		Expect(cacheDir(testVolumeID)).To(BeADirectory())
	})

	It("counts a mount as a use of the cache, so a volume mounted again keeps it", func() {
		leftCache(testVolumeID, now.Add(-365*24*time.Hour))
		mount(nameA)
		Expect(callHandler(d.handleUnmount, nameRequest{Name: nameA})["Err"]).To(BeEmpty())
		now = now.Add(time.Hour)
		d.maintain()
		Expect(filepath.Join(cacheDir(testVolumeID), "fs-uuid", "raw", "chunks", "1_0_4")).To(BeAnExistingFile())
	})

	It("removes old caches that an earlier driver left and leaves recent ones and other directories", func() {
		old := leftCache(otherVolumeID, now.Add(-25*time.Hour))
		recent := leftCache(testVolumeID, now.Add(-time.Hour))
		other := leftCache("lost+found", now.Add(-365*24*time.Hour))
		d.maintain()
		Expect(old).NotTo(BeADirectory())
		Expect(recent).To(BeADirectory())
		Expect(other).To(BeADirectory())
	})

	It("keeps a cache that still holds writes staged for the object store", func() {
		dir := leftCache(otherVolumeID, now.Add(-25*time.Hour))
		staged := filepath.Join(dir, "fs-uuid", "rawstaging", "chunks", "0", "0")
		Expect(os.MkdirAll(staged, 0700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(staged, "123_0_4"), []byte("data"), 0600)).To(Succeed())
		d.maintain()
		Expect(dir).To(BeADirectory())
		Expect(logs.String()).To(ContainSubstring("keeping the cache of volume " + otherVolumeID))

		Expect(os.Remove(filepath.Join(staged, "123_0_4"))).To(Succeed())
		d.maintain()
		Expect(dir).NotTo(BeADirectory())
	})

	It("finishes removing a cache whose removal an earlier driver left half done", func() {
		leftover := leftCache(cacheRemovalPrefix+otherVolumeID+"-1", now)
		d.maintain()
		Expect(leftover).NotTo(BeADirectory())
	})

	It("reads the retention from the environment", func() {
		for value, want := range map[string]time.Duration{"": 168 * time.Hour, "1": time.Hour, "720": 720 * time.Hour} {
			GinkgoT().Setenv("JUICEFS_DRIVER_CACHE_RETENTION_HOURS", value)
			Expect(cacheRetentionFromEnv()).To(Equal(want), value)
		}
		for _, value := range []string{"0", "-1", "1.5", "week", "99999999999999999999"} {
			GinkgoT().Setenv("JUICEFS_DRIVER_CACHE_RETENTION_HOURS", value)
			_, err := cacheRetentionFromEnv()
			Expect(err).To(HaveOccurred(), value)
		}
	})
})
