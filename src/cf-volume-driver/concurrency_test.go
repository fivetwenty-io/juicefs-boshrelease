package main

import (
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/fakes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Concurrent requests", func() {
	const otherVolumeID = "0f0f3e4b-1c5d-4e2a-9b7f-2d8c6a4e1b3c"
	var (
		d       *driver
		mounts  *fakes.FakeMounts
		clients *mountClients
		ready   atomic.Bool
	)
	BeforeEach(func() {
		root := GinkgoT().TempDir()
		mounts, clients = &fakes.FakeMounts{}, &mountClients{ignoreTerm: true}
		ready.Store(true)
		mounts.MountedStub = func(string) (bool, error) { return ready.Load(), nil }
		d = &driver{volumes: map[string]*volume{}, statePath: filepath.Join(root, "state.json"), mountRoot: filepath.Join(root, "mounts"), cacheRoot: filepath.Join(root, "cache"), baseConfig: map[string]any{"volume": map[string]any{"name": "volume"}}, mounts: mounts, processes: clients, stop: make(chan struct{}), shutdownTimeout: time.Hour, bootID: func() string { return "boot-1" }}
	})
	create := func(id, name string) {
		Expect(callHandler(d.handleCreate, createRequest{Name: name, Opts: map[string]any{"subdir": "/cf-volumes/" + id}})["Err"]).To(BeEmpty())
	}
	// inBackground runs a request on its own goroutine and returns a channel
	// that yields the response.
	inBackground := func(request func() map[string]any) <-chan map[string]any {
		responses := make(chan map[string]any, 1)
		go func() {
			defer GinkgoRecover()
			responses <- request()
		}()
		return responses
	}
	mountName := func(name string) func() map[string]any {
		return func() map[string]any { return callHandler(d.handleMount, nameRequest{Name: name}) }
	}
	unmountName := func(name string) func() map[string]any {
		return func() map[string]any { return callHandler(d.handleUnmount, nameRequest{Name: name}) }
	}

	Context("while a client is stopping", func() {
		var unmounted <-chan map[string]any
		BeforeEach(func() {
			create(testVolumeID, uniqueName(testVolumeID, containerA))
			Expect(callHandler(d.handleMount, nameRequest{Name: uniqueName(testVolumeID, containerA)})["Err"]).To(BeEmpty())
			unmounted = inBackground(unmountName(uniqueName(testVolumeID, containerA)))
			Eventually(func() int { return clients.client(0).SignalCallCount() }).Should(Equal(1))
			DeferCleanup(func() { clients.release(0) })
		})

		It("answers requests for every volume without waiting for the stop", func() {
			answered := inBackground(func() map[string]any {
				Expect(callHandler(d.handleGet, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
				Expect(callHandler(d.handleList, nameRequest{})["Err"]).To(BeEmpty())
				create(otherVolumeID, otherVolumeID)
				return callHandler(d.handleMount, nameRequest{Name: otherVolumeID})
			})
			Eventually(answered, 2*time.Second).Should(Receive(HaveKeyWithValue("Err", "")))
			Consistently(unmounted, 100*time.Millisecond).ShouldNot(Receive())

			clients.release(0)
			Eventually(unmounted).Should(Receive(HaveKeyWithValue("Err", "")))
		})

		It("starts the next client for the same volume only after the stopping one exits", func() {
			create(testVolumeID, uniqueName(testVolumeID, containerB))
			mounted := inBackground(mountName(uniqueName(testVolumeID, containerB)))
			Consistently(mounted, 200*time.Millisecond).ShouldNot(Receive())
			Expect(clients.count()).To(Equal(1))

			clients.release(0)
			Eventually(unmounted).Should(Receive(HaveKeyWithValue("Err", "")))
			Eventually(mounted).Should(Receive(HaveKeyWithValue("Mountpoint", filepath.Join(d.mountRoot, testVolumeID))))
			Expect(clients.count()).To(Equal(2))
			Expect(d.volumes[testVolumeID].references()).To(Equal(1))
		})

		It("keeps the volume entry while its client stops and drops it afterward", func() {
			hasVolume := func() bool {
				d.mu.Lock()
				defer d.mu.Unlock()
				return d.volumes[testVolumeID] != nil
			}
			Expect(callHandler(d.handleUnmount, nameRequest{Name: testVolumeID})["Err"]).To(BeEmpty())
			Expect(callHandler(d.handleUnmount, nameRequest{Name: uniqueName(testVolumeID, containerB)})["Err"]).To(BeEmpty())
			Expect(hasVolume()).To(BeTrue())

			clients.release(0)
			Eventually(unmounted).Should(Receive(HaveKeyWithValue("Err", "")))
			Expect(hasVolume()).To(BeFalse())
		})

		It("keeps the volume from being removed until the stop finishes", func() {
			removed := inBackground(func() map[string]any { return callHandler(d.handleRemove, nameRequest{Name: testVolumeID}) })
			Consistently(removed, 100*time.Millisecond).ShouldNot(Receive())
			clients.release(0)
			Eventually(removed).Should(Receive(HaveKeyWithValue("Err", "")))
			Expect(d.volumes).NotTo(HaveKey(testVolumeID))
		})
	})

	Context("while a client is starting", func() {
		var first <-chan map[string]any
		BeforeEach(func() {
			ready.Store(false)
			clients.ignoreTerm = false
			create(testVolumeID, uniqueName(testVolumeID, containerA))
			first = inBackground(mountName(uniqueName(testVolumeID, containerA)))
			Eventually(clients.count).Should(Equal(1))
		})

		It("shares the client with a second container once it is ready", func() {
			second := inBackground(mountName(uniqueName(testVolumeID, containerB)))
			answered := inBackground(func() map[string]any { return callHandler(d.handleGet, nameRequest{Name: testVolumeID}) })
			Eventually(answered, 2*time.Second).Should(Receive(HaveKeyWithValue("Err", "")))
			Consistently(second, 100*time.Millisecond).ShouldNot(Receive())

			ready.Store(true)
			Eventually(first).Should(Receive(HaveKeyWithValue("Err", "")))
			Eventually(second).Should(Receive(HaveKeyWithValue("Err", "")))
			Expect(clients.count()).To(Equal(1))
			Expect(d.volumes[testVolumeID].references()).To(Equal(2))
		})

		It("stops the starting client when the driver shuts down", func() {
			close(d.stop)
			Eventually(first).Should(Receive(HaveKeyWithValue("Err", "driver shutting down")))
			Expect(clients.client(0).SignalCallCount()).To(Equal(1))
			d.unmountAll()
			Expect(d.volumes).To(BeEmpty())
		})
	})
})
