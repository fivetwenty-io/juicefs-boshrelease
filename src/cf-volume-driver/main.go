package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
)

const (
	driverName  = "juicefs-volume-driver"
	launcherBin = "/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher"
)

// volume is one JuiceFS subdirectory that the cell mounts once and shares
// among every container bound to it.
//
// Volman sends a name of the form VOLUME_CONTAINER, because the driver
// advertises UniqueVolumeIds, so each reference is known by container. A
// repeated Mount or Unmount for one container changes nothing, and an Unmount
// for a container that holds no reference cannot stop the mount. Container
// references live in memory only, because a restarted driver detaches every
// mount it inherits (see recoverMounts) and those containers keep the old
// mount, not the one the new driver starts.
//
// A plain volume name comes from a volman that still caches a driver spec
// without UniqueVolumeIds. Those references cannot be told apart, so they are
// counted, and the count is persisted across driver restarts so an Unmount
// from a container that mounted before the restart is absorbed by its own
// reference and never stops a mount that a newer container uses.
type volume struct {
	Subdir     string
	Mountpoint string
	containers map[string]struct{}
	legacyRefs int
	proc       *mountProcess
}

// mountProcess is one foreground JuiceFS client. exited is closed once the
// client has been reaped, and err then holds its exit status.
type mountProcess struct {
	cmd    process.Process
	exited chan struct{}
	err    error
}

// volumeRef is a parsed request name: the volume, and the container the
// request is for when volman sends unique volume ids.
type volumeRef struct {
	id        string
	container string
}

type driver struct {
	mu              sync.Mutex
	volumes         map[string]*volume
	statePath       string
	configPath      string
	mountRoot       string
	cacheRoot       string
	baseConfig      map[string]any
	stop            chan struct{}
	processes       process.Factory
	mounts          process.Mounts
	shutdownTimeout time.Duration
	bootID          func() string
}

type createRequest struct {
	Name string         `json:"Name"`
	Opts map[string]any `json:"Opts"`
}

type nameRequest struct {
	Name string `json:"Name"`
}

type mountResponse struct {
	Err        string `json:"Err"`
	Mountpoint string `json:"Mountpoint,omitempty"`
}

type errorResponse struct {
	Err string `json:"Err"`
}

type activateResponse struct {
	Implements []string `json:"Implements"`
}

type volumeInfo struct {
	Name       string `json:"Name"`
	Mountpoint string `json:"Mountpoint,omitempty"`
	MountCount int    `json:"MountCount,omitempty"`
}

type listResponse struct {
	Err     string       `json:"Err"`
	Volumes []volumeInfo `json:"Volumes"`
}

type getResponse struct {
	Err    string     `json:"Err"`
	Volume volumeInfo `json:"Volume"`
}

func main() {
	baseConfigPath := os.Getenv("JUICEFS_DRIVER_CONFIG")
	if len(os.Args) == 5 && os.Args[1] == "--mount" {
		if err := mountWithOverrides(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) != 1 {
		log.Fatalf("usage: cf-volume-driver [--mount CONFIG.json MOUNTPOINT CACHEDIR]")
	}
	if baseConfigPath == "" {
		baseConfigPath = "/var/vcap/jobs/juicefs-volume-driver/config/config.json"
	}
	d, err := configuredDriver(baseConfigPath, "/var/vcap/data/juicefs-volume-driver/state.json")
	if err != nil {
		log.Fatal(err)
	}
	if err := d.load(); err != nil {
		log.Fatal("restore driver state:", err)
	}
	if err := d.register(); err != nil {
		log.Fatal("register driver:", err)
	}
	if err := d.recoverMounts(); err != nil {
		log.Fatal("recover mounts:", err)
	}
	mux := d.routes()

	server := &http.Server{Addr: driverAddr(), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ListenAndServe() }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err = <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case <-signals:
		close(d.stop)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = server.Shutdown(ctx)
		cancel()
	}
	d.unmountAll()
}

func configuredDriver(configPath, statePath string) (*driver, error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read driver config: %w", err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(contents, &cfg); err != nil {
		return nil, fmt.Errorf("parse driver config: %w", err)
	}
	volumeConfig, ok := cfg["volume"].(map[string]any)
	if !ok {
		return nil, errors.New("driver config has no volume object")
	}
	mountRoot, _ := volumeConfig["mountPoint"].(string)
	cacheRoot, _ := volumeConfig["cacheDir"].(string)
	if mountRoot == "" || cacheRoot == "" {
		return nil, errors.New("driver mount and cache paths are required")
	}
	return &driver{volumes: map[string]*volume{}, statePath: statePath, configPath: configPath, mountRoot: mountRoot, cacheRoot: cacheRoot, baseConfig: cfg, stop: make(chan struct{})}, nil
}

func (d *driver) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		write(w, activateResponse{Implements: []string{"VolumeDriver"}})
	})
	mux.HandleFunc("POST /VolumeDriver.Create", d.handleCreate)
	mux.HandleFunc("POST /VolumeDriver.Remove", d.handleRemove)
	mux.HandleFunc("POST /VolumeDriver.Mount", d.handleMount)
	mux.HandleFunc("POST /VolumeDriver.Unmount", d.handleUnmount)
	mux.HandleFunc("POST /VolumeDriver.Get", d.handleGet)
	mux.HandleFunc("POST /VolumeDriver.Path", d.handlePath)
	mux.HandleFunc("POST /VolumeDriver.List", d.handleList)
	mux.HandleFunc("POST /VolumeDriver.Capabilities", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"Capabilities": map[string]string{"Scope": "local"}})
	})

	return mux
}

func mountWithOverrides(configPath, mountpoint, cacheDir string) error {
	path, cleanup, err := writeMountOverride(configPath, mountpoint, cacheDir)
	if err != nil {
		return err
	}
	defer cleanup()
	return runJuiceFSMount(path)
}

func writeMountOverride(configPath, mountpoint, cacheDir string) (string, func(), error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return "", nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(contents, &config); err != nil {
		return "", nil, err
	}
	volumeConfig, ok := config["volume"].(map[string]any)
	if !ok {
		return "", nil, errors.New("mount config has no volume object")
	}
	volumeConfig["mountPoint"], volumeConfig["cacheDir"] = mountpoint, cacheDir
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp("", "juicefs-mount-*.json")
	if err != nil {
		return "", nil, err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	return tmp.Name(), func() { _ = os.Remove(tmp.Name()) }, nil
}

func runJuiceFSMount(configPath string) error {
	cmd := exec.Command(launcherBin, "mount", configPath)
	cmd.Env = os.Environ()
	return runCommandUntilSignal(cmd)
}

func runCommandUntilSignal(cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		_ = cmd.Process.Signal(sig)
		return <-done
	}
}

// driverAddr returns the address the driver listens on. The same address is
// published to Diego so that both always agree.
func driverAddr() string {
	if addr := os.Getenv("JUICEFS_DRIVER_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:7591"
}

func (d *driver) register() error {
	return registerDriver("/var/vcap/data/voldrivers")
}

func registerDriver(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	addr := "http://" + driverAddr()
	spec, err := json.Marshal(map[string]any{"Name": driverName, "Addr": addr, "UniqueVolumeIds": true})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, driverName+".json"), spec, 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, driverName+".spec"), []byte(addr), 0644)
}

func (d *driver) load() error {
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0750); err != nil {
		return err
	}
	contents, err := os.ReadFile(d.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var persisted map[string]string
	if err := json.Unmarshal(contents, &persisted); err != nil {
		return err
	}
	for id, subdir := range persisted {
		if !validID(id) || !validSubdir(subdir, id) {
			continue
		}
		d.volumes[id] = &volume{Subdir: subdir}
	}
	return d.loadReferences()
}

// persistedReferences is the content of the references file. It sits beside
// the state file, which keeps its original shape so that an older driver can
// still read it.
type persistedReferences struct {
	BootID string         `json:"boot_id"`
	Legacy map[string]int `json:"legacy"`
}

func (d *driver) referencesPath() string {
	return filepath.Join(filepath.Dir(d.statePath), "references.json")
}

// loadReferences restores the plain-name reference counts. A reboot destroys
// every container, so counts saved under another boot id are dropped.
func (d *driver) loadReferences() error {
	contents, err := os.ReadFile(d.referencesPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var persisted persistedReferences
	if err := json.Unmarshal(contents, &persisted); err != nil {
		return fmt.Errorf("parse volume references: %w", err)
	}
	if current := d.currentBootID(); persisted.BootID != "" && current != "" && persisted.BootID != current {
		log.Printf("volume driver: dropping volume references saved before the last reboot")
		return nil
	}
	for id, count := range persisted.Legacy {
		if v := d.volumes[id]; v != nil && count > 0 {
			v.legacyRefs = count
		}
	}
	return nil
}

func (d *driver) currentBootID() string {
	if d.bootID != nil {
		return d.bootID()
	}
	contents, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(contents))
}

// recoverMounts runs once at startup, before the driver serves requests. A
// mount still present at a volume's mountpoint belongs to the previous driver
// process. Either its client died with that process and the mount is stale,
// or the client survived and still serves the containers that bind-mounted
// it. A lazy detach frees the mountpoint for a fresh client and leaves those
// containers' own mounts, and a surviving client, in place until the
// containers go away. No container reference is carried over, so an Unmount
// from one of those containers finds no reference and cannot stop the fresh
// client. Plain-name counts are kept, because they absorb the Unmounts of the
// containers that mounted before the restart.
func (d *driver) recoverMounts() error {
	for id, v := range d.volumes {
		mounted, err := d.mountSystem().Mounted(filepath.Join(d.mountRoot, id))
		if err != nil {
			return err
		}
		if mounted {
			if err := d.mountSystem().Unmount(filepath.Join(d.mountRoot, id)); err != nil {
				return fmt.Errorf("recover stale JuiceFS mount %s: %w", id, err)
			}
		}
		v.proc, v.Mountpoint, v.containers = nil, "", nil
	}
	return d.save()
}

func (d *driver) save() error {
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0750); err != nil {
		return err
	}
	persisted := make(map[string]string, len(d.volumes))
	references := persistedReferences{BootID: d.currentBootID(), Legacy: map[string]int{}}
	for id, v := range d.volumes {
		persisted[id] = v.Subdir
		if v.legacyRefs > 0 {
			references.Legacy[id] = v.legacyRefs
		}
	}
	contents, err := json.Marshal(persisted)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(d.statePath, contents, 0600); err != nil {
		return err
	}
	if contents, err = json.Marshal(references); err != nil {
		return err
	}
	return writeFileAtomic(d.referencesPath(), contents, 0600)
}

func writeFileAtomic(path string, contents []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, contents, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (d *driver) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	ref, ok := parseVolumeName(req.Name)
	if !ok {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	subdir, ok := req.Opts["subdir"].(string)
	if !ok || !validSubdir(subdir, ref.id) {
		write(w, errorResponse{Err: "mount_config must contain a subdir matching the volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing := d.volumes[ref.id]; existing != nil && existing.Subdir != subdir {
		write(w, errorResponse{Err: "volume id already has different configuration"})
		return
	}
	if d.volumes[ref.id] == nil {
		d.volumes[ref.id] = &volume{Subdir: subdir}
	}
	if err := d.save(); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

func (d *driver) handleMount(w http.ResponseWriter, r *http.Request) {
	_, ref, ok := decodeVolumeRef(r)
	if !ok {
		write(w, mountResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[ref.id]
	if v == nil {
		write(w, mountResponse{Err: "volume must be created before it is mounted"})
		return
	}
	if v.proc != nil && v.proc.hasExited() {
		// The client exited on its own and its mount is dead. A fresh client
		// replaces it instead of handing the dead mount to another container.
		log.Printf("volume driver: JuiceFS client for %s exited (%v), starting a new one", ref.id, v.proc.err)
		v.proc, v.Mountpoint = nil, ""
	}
	if v.proc == nil {
		proc, mountpoint, err := d.launch(ref.id, v.Subdir)
		if err != nil {
			if proc != nil {
				_, _ = d.stopProcess(proc, mountpoint)
			}
			write(w, mountResponse{Err: err.Error()})
			return
		}
		v.proc, v.Mountpoint = proc, mountpoint
	}
	if err := d.addReference(v, ref); err != nil {
		d.releaseIfUnused(ref.id, v)
		write(w, mountResponse{Err: err.Error()})
		return
	}
	write(w, mountResponse{Mountpoint: v.Mountpoint})
}

// launch starts a JuiceFS client for the volume and waits until its mount is
// ready. When the client started but the mount did not become ready, launch
// returns the client with the error so the caller can stop it.
func (d *driver) launch(id, subdir string) (*mountProcess, string, error) {
	mountpoint := filepath.Join(d.mountRoot, id)
	cache := filepath.Join(d.cacheRoot, id)
	if err := os.MkdirAll(mountpoint, 0755); err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return nil, "", err
	}
	if err := d.detachStale(mountpoint); err != nil {
		return nil, "", err
	}
	if err := d.writeMountConfig(id, subdir, mountpoint, cache); err != nil {
		return nil, "", err
	}
	configPath, cleanupConfig, err := writeMountOverride(filepath.Join(d.mountRoot, id+".json"), mountpoint, cache)
	if err != nil {
		return nil, "", err
	}
	factory := d.processes
	if factory == nil {
		factory = process.FactoryImpl{}
	}
	proc := &mountProcess{cmd: factory.New(launcherBin, "mount", configPath), exited: make(chan struct{})}
	if err := proc.cmd.Start(); err != nil {
		cleanupConfig()
		return nil, "", err
	}
	go func() {
		proc.err = proc.cmd.Wait()
		cleanupConfig()
		close(proc.exited)
	}()
	if err := d.waitMounted(mountpoint, proc, 15*time.Second); err != nil {
		return proc, mountpoint, err
	}
	return proc, mountpoint, nil
}

// detachStale lazily detaches a mount that a client which is gone left at the
// mountpoint, so that a new client never stacks on it and a dead mount never
// passes for a ready one.
func (d *driver) detachStale(mountpoint string) error {
	mounted, err := d.mountSystem().Mounted(mountpoint)
	if err != nil {
		return err
	}
	if !mounted {
		return nil
	}
	if err := d.mountSystem().Unmount(mountpoint); err != nil {
		return fmt.Errorf("detach stale JuiceFS mount %s: %w", mountpoint, err)
	}
	return nil
}

// addReference records the reference the request names. A container's
// reference is a set entry, so a repeated Mount adds nothing. A plain-name
// reference is counted, and the count is persisted.
func (d *driver) addReference(v *volume, ref volumeRef) error {
	if ref.container != "" {
		if v.containers == nil {
			v.containers = map[string]struct{}{}
		}
		v.containers[ref.container] = struct{}{}
		return nil
	}
	v.legacyRefs++
	if err := d.save(); err != nil {
		v.legacyRefs--
		return err
	}
	return nil
}

// dropReference removes the reference the request names and reports whether
// one was held, so that a repeated or stale Unmount changes nothing.
func (d *driver) dropReference(v *volume, ref volumeRef) (bool, error) {
	if ref.container != "" {
		if !v.holds(ref.container) {
			return false, nil
		}
		delete(v.containers, ref.container)
		return true, nil
	}
	if v.legacyRefs <= 0 {
		return false, nil
	}
	v.legacyRefs--
	if err := d.save(); err != nil {
		v.legacyRefs++
		return false, err
	}
	return true, nil
}

// releaseIfUnused stops the volume's client once no reference is left. The
// caller holds d.mu.
func (d *driver) releaseIfUnused(id string, v *volume) {
	if v.references() > 0 || v.proc == nil {
		return
	}
	proc, mountpoint := v.proc, v.Mountpoint
	v.proc, v.Mountpoint = nil, ""
	if _, err := d.stopProcess(proc, mountpoint); err != nil {
		log.Printf("volume driver: stop JuiceFS client for %s: %v", id, err)
	}
}

func (d *driver) handleUnmount(w http.ResponseWriter, r *http.Request) {
	_, ref, ok := decodeVolumeRef(r)
	if !ok {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[ref.id]
	if v == nil {
		write(w, errorResponse{})
		return
	}
	held, err := d.dropReference(v, ref)
	if err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	if held {
		d.releaseIfUnused(ref.id, v)
	}
	write(w, errorResponse{})
}

func (d *driver) handleRemove(w http.ResponseWriter, r *http.Request) {
	_, ref, ok := decodeVolumeRef(r)
	if !ok {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[ref.id]
	if v == nil {
		write(w, errorResponse{})
		return
	}
	if ref.container != "" {
		// A container's name stands for its reference only, and the volume
		// itself stays for the other containers.
		if v.holds(ref.container) {
			write(w, errorResponse{Err: "cannot remove a mounted volume"})
			return
		}
		write(w, errorResponse{})
		return
	}
	if v.references() > 0 || v.proc != nil {
		write(w, errorResponse{Err: "cannot remove a mounted volume"})
		return
	}
	delete(d.volumes, ref.id)
	if err := d.save(); err != nil {
		d.volumes[ref.id] = v
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

// unmountAll stops every mount at once, so a driver shutdown takes at most one
// process shutdown timeout however many volumes the cell has mounted. It logs
// the start, each mount with how long it took to stop, and the end. References
// stay, because the containers that hold them still exist and will send their
// Unmounts to the next driver process.
func (d *driver) unmountAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	began := time.Now()
	type activeMount struct {
		id         string
		proc       *mountProcess
		mountpoint string
	}
	var active []activeMount
	for id, v := range d.volumes {
		if v.proc != nil {
			active = append(active, activeMount{id: id, proc: v.proc, mountpoint: v.Mountpoint})
			v.proc, v.Mountpoint = nil, ""
		}
	}
	log.Printf("volume driver shutdown: stopping %d mounts", len(active))
	var stopping sync.WaitGroup
	var mu sync.Mutex
	var stopped, failed int
	for _, m := range active {
		stopping.Go(func() {
			started := time.Now()
			killed, err := d.stopProcess(m.proc, m.mountpoint)
			took := time.Since(started).Round(time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				failed++
				log.Printf("volume driver shutdown: failed to stop mount %s after %s: %v", m.id, took, err)
			case killed:
				stopped++
				log.Printf("volume driver shutdown: killed mount %s after %s because it did not exit on TERM", m.id, took)
			default:
				stopped++
				log.Printf("volume driver shutdown: stopped mount %s in %s", m.id, took)
			}
		})
	}
	stopping.Wait()
	if err := d.save(); err != nil {
		log.Printf("volume driver shutdown: save state: %v", err)
	}
	log.Printf("volume driver shutdown: finished stopping mounts: %d stopped, %d failed in %s", stopped, failed, time.Since(began).Round(time.Millisecond))
}

// stopProcess asks a mount client to exit, kills it after the process shutdown
// timeout, waits until it is reaped, and detaches any mount it left behind. It
// reports whether the kill was needed, and an error when the client could not
// be signaled or killed or its mount could not be detached.
func (d *driver) stopProcess(p *mountProcess, mountpoint string) (killed bool, err error) {
	if !p.hasExited() {
		termErr := p.cmd.Signal(syscall.SIGTERM)
		select {
		case <-p.exited:
			err = termErr
		case <-time.After(d.processShutdownTimeout()):
			killed = true
			if killErr := p.cmd.Kill(); killErr != nil {
				err = fmt.Errorf("kill after TERM did not stop it: %w", killErr)
			}
			<-p.exited
		}
	}
	if mountpoint != "" {
		if detachErr := d.detachStale(mountpoint); detachErr != nil && err == nil {
			err = detachErr
		}
	}
	return killed, err
}

func (p *mountProcess) hasExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func (v *volume) references() int { return len(v.containers) + v.legacyRefs }

func (v *volume) holds(container string) bool {
	_, ok := v.containers[container]
	return ok
}

// describe reports a volume under the name a request used. A container's name
// shows the shared mountpoint only while that container holds a reference.
func (v *volume) describe(name string, ref volumeRef) volumeInfo {
	if ref.container == "" {
		return volumeInfo{Name: name, Mountpoint: v.Mountpoint, MountCount: v.references()}
	}
	if !v.holds(ref.container) {
		return volumeInfo{Name: name}
	}
	return volumeInfo{Name: name, Mountpoint: v.Mountpoint, MountCount: 1}
}

func (d *driver) handleGet(w http.ResponseWriter, r *http.Request) {
	name, ref, ok := decodeVolumeRef(r)
	if !ok {
		write(w, getResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[ref.id]
	if v == nil {
		write(w, getResponse{Err: "volume not found"})
		return
	}
	write(w, getResponse{Volume: v.describe(name, ref)})
}

func (d *driver) handlePath(w http.ResponseWriter, r *http.Request) {
	name, ref, ok := decodeVolumeRef(r)
	if !ok {
		write(w, mountResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[ref.id]
	if v == nil || v.describe(name, ref).Mountpoint == "" {
		write(w, mountResponse{Err: "volume is not mounted"})
		return
	}
	write(w, mountResponse{Mountpoint: v.Mountpoint})
}

// handleList reports every volume and every reference. When the rep starts,
// it destroys all of its containers, and volman then sends one Unmount for
// each name that List returns. A volume is therefore listed once for each
// plain-name reference it holds (and once when it holds none), and once more
// under each container's name, so that the purge releases every reference.
func (d *driver) handleList(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	resp := listResponse{Volumes: []volumeInfo{}}
	for id, v := range d.volumes {
		for range max(1, v.legacyRefs) {
			resp.Volumes = append(resp.Volumes, v.describe(id, volumeRef{id: id}))
		}
		for container := range v.containers {
			ref := volumeRef{id: id, container: container}
			resp.Volumes = append(resp.Volumes, v.describe(uniqueVolumeName(ref), ref))
		}
	}
	write(w, resp)
}

func (d *driver) writeMountConfig(id, subdir, mountpoint, cache string) error {
	if err := os.MkdirAll(d.mountRoot, 0750); err != nil {
		return err
	}
	config := make(map[string]any, len(d.baseConfig))
	for key, value := range d.baseConfig {
		config[key] = value
	}
	baseVolumeConfig, ok := d.baseConfig["volume"].(map[string]any)
	if !ok {
		return errors.New("base JuiceFS config has no volume object")
	}
	volumeConfig := make(map[string]any, len(baseVolumeConfig))
	for key, value := range baseVolumeConfig {
		volumeConfig[key] = value
	}
	config["volume"] = volumeConfig
	volumeConfig["subdir"] = subdir
	volumeConfig["mountPoint"] = mountpoint
	volumeConfig["cacheDir"] = cache
	path := filepath.Join(d.mountRoot, id+".json")
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(path, encoded, 0600)
}

type hostMounts struct{}

func (d *driver) processShutdownTimeout() time.Duration {
	if d.shutdownTimeout > 0 {
		return d.shutdownTimeout
	}
	return 30 * time.Second
}

func (hostMounts) Mounted(path string) (bool, error) { return isMounted(path) }
func (hostMounts) Unmount(path string) error         { return syscall.Unmount(path, syscall.MNT_DETACH) }

func (d *driver) mountSystem() process.Mounts {
	if d.mounts != nil {
		return d.mounts
	}
	return hostMounts{}
}

func (d *driver) waitMounted(mountpoint string, proc *mountProcess, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		mounted, err := d.mountSystem().Mounted(mountpoint)
		if err != nil {
			return err
		}
		if mounted {
			return nil
		}
		select {
		case <-d.stop:
			return errors.New("driver shutting down")
		case <-proc.exited:
			if proc.err == nil {
				return errors.New("JuiceFS mount process exited before mounting")
			}
			return fmt.Errorf("JuiceFS mount failed: %w", proc.err)
		case <-deadline.C:
			return errors.New("timed out waiting for JuiceFS mount")
		case <-ticker.C:
		}
	}
}

func isMounted(mountpoint string) (bool, error) {
	contents, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && fields[4] == mountpoint {
			return true, nil
		}
	}
	return false, nil
}

func validID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// parseVolumeName reads a request name. A volume id on its own is a plain
// name. VOLUME_CONTAINER is the unique name volman builds when the driver
// advertises UniqueVolumeIds, and volman encodes any underscore in either part
// as an equals sign.
func parseVolumeName(name string) (volumeRef, bool) {
	if validID(name) {
		return volumeRef{id: name}, true
	}
	id, container, found := strings.Cut(name, "_")
	if !found || !validID(id) || !validContainer(container) {
		return volumeRef{}, false
	}
	return volumeRef{id: id, container: container}, true
}

func uniqueVolumeName(ref volumeRef) string { return ref.id + "_" + ref.container }

func decodeVolumeRef(r *http.Request) (string, volumeRef, bool) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return "", volumeRef{}, false
	}
	ref, ok := parseVolumeName(req.Name)
	return req.Name, ref, ok
}

// validContainer accepts a Diego container guid as volman encodes it.
func validContainer(container string) bool {
	if container == "" || len(container) > 255 {
		return false
	}
	for _, r := range container {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' || r == '.' || r == '=') {
			return false
		}
	}
	return true
}

func validSubdir(subdir, id string) bool {
	return subdir == "/cf-volumes/"+id
}

func write(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
