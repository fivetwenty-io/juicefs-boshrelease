package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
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

// errShuttingDown refuses a request that arrives after SIGTERM, because the
// shutdown that follows stops every client, including one a new reference
// would use.
var errShuttingDown = errors.New("driver shutting down")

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
// reference and never stops a mount that a newer container uses. Counting is
// not fully safe. The executor sends an Unmount for every volume a container
// binds, even one whose Mount it never sent because an earlier Mount failed,
// and that Unmount takes another container's count. Only a rep restart, after
// which volman reads the current spec, ends that risk.
//
// Starting and stopping a client can take many seconds, so neither holds d.mu.
// busy is set while either is in progress and is closed when it ends. Other
// requests for the same volume wait for it, while requests for other volumes
// go ahead. A busy volume never has a client in proc.
//
// Volman sends a Create before every Mount and never sends a Remove, so an
// Unmount is the only signal that a volume is finished. The driver forgets a
// volume, along with its state and mount files, once it is idle. A volume is
// idle when it has no reference, no client, no start or stop in progress, and
// no Create still waiting for its Mount. creating and legacyCreating track
// those Creates in memory, with the time each arrived, so that a Mount that
// follows its Create by a few milliseconds still finds the volume even when
// another container's Unmount ran in between. A Create whose Mount never
// arrives, because the rep crashed between the two, expires after createLife,
// and a Mount that arrives later still succeeds, because it creates the volume
// itself.
type volume struct {
	Subdir         string
	Mountpoint     string
	containers     map[string]struct{}
	legacyRefs     int
	creating       map[string]time.Time
	legacyCreating []time.Time
	proc           *mountProcess
	busy           chan struct{}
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
	survivors       process.Survivors
	dirs            process.Directories
	shutdownTimeout time.Duration
	bootID          func() string
	clock           func() time.Time
	cacheRetention  time.Duration
	reapLogInterval time.Duration
	// unsaved is set while the state on disk lags the state in memory,
	// because the last save failed.
	unsaved bool
}

const (
	// createLife bounds how long a Create keeps a volume that its Mount has
	// not reached. Volman sends the Mount a few milliseconds after the
	// Create, and a Mount that waits for a client to start or stop holds no
	// lock, so the bound only needs to outlast those waits.
	createLife = 10 * time.Minute
	// maintenanceInterval is how often the driver expires Creates, forgets
	// the volumes they kept, and removes caches that have gone unused.
	maintenanceInterval = 10 * time.Minute
	// defaultCacheRetention is how long the cache of a forgotten volume stays
	// on the cell when the job does not set a retention.
	defaultCacheRetention = 168 * time.Hour
	// maxCacheRetentionHours keeps the retention well inside a time.Duration.
	maxCacheRetentionHours = 87600
	// cacheRemovalPrefix names a cache directory that is being removed.
	cacheRemovalPrefix = ".removing-"
)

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
	if d.cacheRetention, err = cacheRetentionFromEnv(); err != nil {
		log.Fatal(err)
	}
	if d.shutdownTimeout, err = stopTimeoutFromEnv(); err != nil {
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
	go d.maintainUntilStopped(maintenanceInterval)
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

// load restores the volumes from the state file. A file that cannot be parsed
// is kept aside for diagnosis, and the driver starts with no volumes, because
// a driver that cannot start fails every mount on the cell. Startup detaches
// every mount under the mount root, so no client of a forgotten volume stays
// in use, and the next Create or Mount of each volume records it again.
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
		log.Printf("volume driver: ignoring unreadable volume state in %s, kept as %s.corrupt: %v", d.statePath, d.statePath, err)
		if err := os.Rename(d.statePath, d.statePath+".corrupt"); err != nil {
			log.Printf("volume driver: keep unreadable volume state: %v", err)
		}
		persisted = nil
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
// every container, so counts saved under another boot id are dropped. A file
// that cannot be parsed is kept aside for diagnosis and ignored, because a
// driver that cannot start fails every mount on the cell, while lost counts
// matter only until the cell's containers that mounted under plain names are
// gone.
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
		log.Printf("volume driver: ignoring unreadable volume references in %s, kept as %s.corrupt: %v", d.referencesPath(), d.referencesPath(), err)
		if err := os.Rename(d.referencesPath(), d.referencesPath()+".corrupt"); err != nil {
			log.Printf("volume driver: keep unreadable volume references: %v", err)
		}
		return nil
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

func (d *driver) now() time.Time {
	if d.clock != nil {
		return d.clock()
	}
	return time.Now()
}

// maintain expires the Creates whose Mounts never arrived, forgets the
// volumes that nothing needs any more, retries a save that failed, and
// removes the caches of volumes that have gone unused for the retention
// period. The removal itself runs after d.mu is released, because a large
// cache takes a while to delete.
func (d *driver) maintain() {
	d.mu.Lock()
	cutoff := d.now().Add(-createLife)
	for id, v := range d.volumes {
		v.expireCreates(cutoff)
		d.forgetIfIdle(id, v)
	}
	if d.unsaved {
		if err := d.save(); err != nil {
			log.Printf("volume driver: save state: %v", err)
		}
	}
	doomed := d.retireUnusedCaches()
	d.mu.Unlock()
	for _, dir := range doomed {
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("volume driver: remove cache %s: %v", dir, err)
		}
	}
}

// retireUnusedCaches renames each cache that no longer belongs to a volume
// and has gone unused for the retention period, and returns the renamed
// directories, along with any that an earlier removal left behind. The
// caller holds d.mu, so no Mount can start a client on a cache while it is
// renamed, and a later client for the same volume makes a fresh one. The
// time a cache was last used is the modification time of its directory,
// which the driver sets when a client starts and when it forgets the volume.
func (d *driver) retireUnusedCaches() []string {
	entries, err := os.ReadDir(d.cacheRoot)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("volume driver: read cache root: %v", err)
		}
		return nil
	}
	cutoff := d.now().Add(-d.cacheLife())
	var doomed []string
	for _, entry := range entries {
		name, dir := entry.Name(), filepath.Join(d.cacheRoot, entry.Name())
		if strings.HasPrefix(name, cacheRemovalPrefix) {
			doomed = append(doomed, dir)
			continue
		}
		if !entry.IsDir() || !validID(name) || d.volumes[name] != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if hasStagedWrites(dir) {
			log.Printf("volume driver: keeping the cache of volume %s, unused since %s, because it holds writes staged for the object store", name, info.ModTime().UTC().Format(time.RFC3339))
			continue
		}
		retired := filepath.Join(d.cacheRoot, fmt.Sprintf("%s%s-%d", cacheRemovalPrefix, name, d.now().UnixNano()))
		if err := os.Rename(dir, retired); err != nil {
			log.Printf("volume driver: retire the cache of volume %s: %v", name, err)
			continue
		}
		log.Printf("volume driver: removing the cache of volume %s, unused since %s", name, info.ModTime().UTC().Format(time.RFC3339))
		doomed = append(doomed, retired)
	}
	return doomed
}

// hasStagedWrites reports whether the cache holds a block that a JuiceFS
// client with writeback has not yet uploaded. JuiceFS keeps them under
// rawstaging in the directory it names after the filesystem's UUID. A cache
// that cannot be read counts as holding them, so it is kept.
func hasStagedWrites(cache string) bool {
	filesystems, err := os.ReadDir(cache)
	if err != nil {
		return true
	}
	for _, filesystem := range filesystems {
		staged := false
		err := filepath.WalkDir(filepath.Join(cache, filesystem.Name(), "rawstaging"), func(_ string, entry fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if !entry.IsDir() {
				staged = true
				return fs.SkipAll
			}
			return nil
		})
		if staged || err != nil {
			return true
		}
	}
	return false
}

// touchCache records that the volume's cache was just used.
func (d *driver) touchCache(id string) {
	now := d.now()
	if err := os.Chtimes(filepath.Join(d.cacheRoot, id), now, now); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("volume driver: mark the cache of volume %s as used: %v", id, err)
	}
}

func (d *driver) cacheLife() time.Duration {
	if d.cacheRetention > 0 {
		return d.cacheRetention
	}
	return defaultCacheRetention
}

// cacheRetentionFromEnv reads the cache retention in whole hours, which the
// job's ctl script sets from juicefs.driver.cache_retention_hours.
func cacheRetentionFromEnv() (time.Duration, error) {
	value := os.Getenv("JUICEFS_DRIVER_CACHE_RETENTION_HOURS")
	if value == "" {
		return defaultCacheRetention, nil
	}
	hours, err := strconv.Atoi(value)
	if err != nil || hours < 1 || hours > maxCacheRetentionHours {
		return 0, fmt.Errorf("JUICEFS_DRIVER_CACHE_RETENTION_HOURS must be a whole number of hours from 1 to %d, not %q", maxCacheRetentionHours, value)
	}
	return time.Duration(hours) * time.Hour, nil
}

// maintainUntilStopped runs maintain once at startup and then on a slow timer
// until shutdown begins.
func (d *driver) maintainUntilStopped(interval time.Duration) {
	d.maintain()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
			d.maintain()
		}
	}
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
// or the client survived. A surviving client is stopped, and a lazy detach
// then frees the mountpoint for a fresh client. No container reference is carried over, so an Unmount
// from one of those containers finds no reference and cannot stop the fresh
// client. Plain-name counts are kept, because they absorb the Unmounts of the
// containers that mounted before the restart.
//
// A mount under the mount root that no volume in the state file names is
// detached too, along with its directory, so that a dead mount survives
// neither a lost state entry nor a driver restart.
//
// A client that survived the previous driver process is stopped first, with
// the same TERM and stop timeout as any other client, so that it flushes what
// it buffers. Detaching its mount alone would leave it running unseen beside
// the fresh client, on the same cache directory. JuiceFS rewrites its process
// title, so the driver finds such a client through the record that the
// launcher wrote for it, and never through its command line.
func (d *driver) recoverMounts() error {
	survivors, err := d.survivorStopper().Stop(d.mountRoot, d.processShutdownTimeout())
	if err != nil {
		return fmt.Errorf("stop JuiceFS clients that a previous driver process left: %w", err)
	}
	for _, mountpoint := range survivors {
		log.Printf("volume driver: stopped the JuiceFS client that a previous driver process left at %s", mountpoint)
	}
	stale, err := d.mountSystem().MountedUnder(d.mountRoot)
	if err != nil {
		return err
	}
	// Deeper mounts go first, and a path listed twice has two mounts stacked
	// on it, so each listing detaches one of them.
	sort.Slice(stale, func(i, j int) bool { return len(stale[i]) > len(stale[j]) })
	for _, path := range stale {
		if err := d.mountSystem().Unmount(path); err != nil {
			return fmt.Errorf("recover stale JuiceFS mount %s: %w", path, err)
		}
		if id := filepath.Base(path); filepath.Dir(path) == d.mountRoot && validID(id) && d.volumes[id] == nil {
			log.Printf("volume driver: detached the mount of %s, which the state file does not list", id)
			d.removeMountFiles(id)
		}
	}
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
		v.proc, v.Mountpoint, v.containers, v.creating, v.legacyCreating = nil, "", nil, nil, nil
	}
	d.forgetIdleVolumes()
	// The mounts are already recovered, so a state file that cannot be
	// written does not stop the driver. The state stays marked unsaved, and
	// the maintenance pass and the next change both try the save again.
	if err := d.save(); err != nil {
		log.Printf("volume driver: save state after recovering mounts: %v", err)
	}
	return nil
}

// forgetIdleVolumes drops every volume that nothing references. Right after a
// start no request has run yet, so such a volume is one that an earlier driver
// kept after its last container left. Volman creates a volume again before it
// mounts it.
func (d *driver) forgetIdleVolumes() {
	for id, v := range d.volumes {
		if v.idle() && d.mountpointFree(id) {
			delete(d.volumes, id)
			d.removeMountFiles(id)
		}
	}
}

// mountpointFree detaches a mount left at an idle volume's mountpoint and
// reports whether the mountpoint is free. An idle volume has no client, so any
// mount there is stale. A volume whose mountpoint stays mounted is kept in the
// state file, so that a later request or the next driver start detaches it.
func (d *driver) mountpointFree(id string) bool {
	if err := d.detachStale(filepath.Join(d.mountRoot, id)); err != nil {
		log.Printf("volume driver: keep volume %s while its mountpoint is mounted: %v", id, err)
		return false
	}
	return true
}

// forget drops an idle volume from memory and from the state file, and then
// deletes its mount files. The caller holds d.mu and has checked that the
// volume is idle. Memory and the state file stay in step when the save
// fails, and a volume whose mountpoint is still mounted stays in both.
func (d *driver) forget(id string, v *volume) error {
	if err := d.detachStale(filepath.Join(d.mountRoot, id)); err != nil {
		return fmt.Errorf("keep volume %s while its mountpoint is mounted: %w", id, err)
	}
	delete(d.volumes, id)
	if err := d.save(); err != nil {
		d.volumes[id] = v
		return fmt.Errorf("forget volume %s: %w", id, err)
	}
	d.removeMountFiles(id)
	return nil
}

// removeMountFiles deletes the volume's mountpoint directory, its client
// configuration, and its client record. The directory goes with os.Remove, which refuses a directory
// that is not empty or is still a mountpoint, so a live or stale mount is
// never traversed. The cache directory stays, because a later client for the
// same volume reuses it, and it is marked as used now, so that maintain
// removes it only once the retention period has passed.
func (d *driver) removeMountFiles(id string) {
	d.touchCache(id)
	mountpoint := filepath.Join(d.mountRoot, id)
	for _, path := range []string{mountpoint, mountpoint + ".json", process.ClientRecordPath(mountpoint)} {
		if err := d.directories().Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("volume driver: remove %s: %v", path, err)
		}
	}
}

// forgetIfIdle forgets the volume when it is idle. The caller holds d.mu. A
// volume whose client is starting or stopping is busy and stays, and the
// request that ends the start or stop calls forgetIfIdle again.
func (d *driver) forgetIfIdle(id string, v *volume) {
	if d.volumes[id] != v || !v.idle() {
		return
	}
	if err := d.forget(id, v); err != nil {
		log.Printf("volume driver: %v", err)
	}
}

// save writes the volumes and the plain-name counts. The caller holds d.mu.
// A failed save is retried by maintain.
func (d *driver) save() error {
	err := d.writeState()
	d.unsaved = err != nil
	return err
}

func (d *driver) writeState() error {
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
	// The counts go first. A crash between the two writes then leaves a count
	// that is the true one or one too high, which only keeps a client running
	// longer, and never one too low, which could let an earlier container's
	// Unmount stop a client that a newer container uses.
	contents, err := json.Marshal(references)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(d.referencesPath(), contents, 0600); err != nil {
		return err
	}
	if contents, err = json.Marshal(persisted); err != nil {
		return err
	}
	return writeFileAtomic(d.statePath, contents, 0600)
}

// writeFileAtomic replaces the file so that a crash or power loss leaves
// either the old contents or the new ones. The data reaches the disk before
// the rename, and the rename reaches it before writeFileAtomic returns.
func writeFileAtomic(path string, contents []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err = file.Write(contents); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	err = dir.Sync()
	if closeErr := dir.Close(); err == nil {
		err = closeErr
	}
	return err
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
	if d.shuttingDown() {
		write(w, errorResponse{Err: errShuttingDown.Error()})
		return
	}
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
	d.volumes[ref.id].expectMount(ref, d.now())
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
	v, err := d.settledVolume(ref.id)
	if err == nil && d.shuttingDown() {
		err = errShuttingDown
	}
	if err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if v == nil {
		// Volman sends a Create with the same options just before every
		// Mount, and a volume id allows only one subdirectory, so a Mount
		// whose Create was lost, for example to a driver restart between the
		// two, creates the volume itself.
		v = &volume{Subdir: instanceSubdir(ref.id)}
		d.volumes[ref.id] = v
		if err := d.save(); err != nil {
			delete(d.volumes, ref.id)
			write(w, mountResponse{Err: err.Error()})
			return
		}
		log.Printf("volume driver: volume %s had no Create before its Mount, so the Mount created it", ref.id)
	}
	v.mountArrived(ref)
	if v.proc != nil && !v.proc.hasExited() && v.proc.cmd.LeaderExited() {
		// The client's supervisor exited, and Wait is giving the FUSE server
		// it left time to flush. That server detaches its mount as soon as it
		// gets TERM, so the mountpoint can be a plain directory for the whole
		// grace period, and a container that got it would write to local disk.
		// The Mount waits for the server to exit and then starts a fresh
		// client, which detaches anything left at the mountpoint first.
		log.Printf("volume driver: JuiceFS client for %s lost its supervisor, so the Mount waits for its FUSE server to exit and then starts a new client", ref.id)
		proc, mountpoint := v.proc, v.Mountpoint
		v.proc, v.Mountpoint = nil, ""
		done := markBusy(v)
		d.mu.Unlock()
		d.waitReaped(proc, mountpoint, "its supervisor exited")
		d.mu.Lock()
		done()
		if d.shuttingDown() {
			d.forgetIfIdle(ref.id, v)
			write(w, mountResponse{Err: errShuttingDown.Error()})
			return
		}
	}
	if v.proc != nil && v.proc.hasExited() {
		// The client exited on its own and its mount is dead. A fresh client
		// replaces it instead of handing the dead mount to another container.
		log.Printf("volume driver: JuiceFS client for %s exited (%v), starting a new one", ref.id, v.proc.err)
		// The dead mount is detached before the client is dropped. When the
		// detach fails, the client stays, so the stop that follows the last
		// Unmount tries the detach again. A lazy detach does not block, so it
		// runs under d.mu.
		if err := d.detachStale(v.Mountpoint); err != nil {
			write(w, mountResponse{Err: err.Error()})
			return
		}
		v.proc, v.Mountpoint = nil, ""
	}
	if v.proc == nil {
		if err := d.startClient(ref.id, v); err != nil {
			d.forgetIfIdle(ref.id, v)
			write(w, mountResponse{Err: err.Error()})
			return
		}
	} else if err := d.servesMount(v); err != nil {
		// The client is running but its mount is gone, for example while
		// JuiceFS restarts a FUSE server that crashed. The directory under the
		// mountpoint is never handed to a container, so the Mount fails and
		// the container can be placed again.
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if err := d.addReference(v, ref); err != nil {
		d.releaseIfUnused(ref.id, v)
		d.forgetIfIdle(ref.id, v)
		write(w, mountResponse{Err: err.Error()})
		return
	}
	write(w, mountResponse{Mountpoint: v.Mountpoint})
}

// settledVolume returns the named volume once no client is starting or
// stopping for it. The caller holds d.mu, which is released while waiting.
func (d *driver) settledVolume(id string) (*volume, error) {
	for {
		v := d.volumes[id]
		if v == nil || v.busy == nil {
			return v, nil
		}
		busy := v.busy
		d.mu.Unlock()
		select {
		case <-busy:
			d.mu.Lock()
		case <-d.stop:
			d.mu.Lock()
			return nil, errShuttingDown
		}
	}
}

// markBusy marks the volume as starting or stopping its client, and returns
// the function that clears the mark. The caller holds d.mu for both.
func markBusy(v *volume) func() {
	busy := make(chan struct{})
	v.busy = busy
	return func() {
		v.busy = nil
		close(busy)
	}
}

func (d *driver) shuttingDown() bool {
	select {
	case <-d.stop:
		return true
	default:
		return false
	}
}

// startClient starts the volume's client without holding d.mu, and installs
// it once its mount is ready. The caller holds d.mu, has settled the volume,
// and found no client.
func (d *driver) startClient(id string, v *volume) error {
	done := markBusy(v)
	subdir := v.Subdir
	d.mu.Unlock()
	proc, mountpoint, err := d.launch(id, subdir)
	if err == nil && d.shuttingDown() {
		err = errShuttingDown
	}
	if err != nil && proc != nil {
		if _, stopErr := d.stopProcess(proc, mountpoint); stopErr != nil {
			log.Printf("volume driver: stop JuiceFS client for %s: %v", id, stopErr)
		}
	}
	d.mu.Lock()
	if err == nil {
		v.proc, v.Mountpoint = proc, mountpoint
	}
	done()
	return err
}

// launch starts a JuiceFS client for the volume and waits until its mount is
// ready. When the client started but the mount did not become ready, launch
// returns the client with the error so the caller can stop it.
func (d *driver) launch(id, subdir string) (*mountProcess, string, error) {
	mountpoint := filepath.Join(d.mountRoot, id)
	cache := filepath.Join(d.cacheRoot, id)
	dirs := d.directories()
	if err := dirs.MkdirAll(d.mountRoot, 0755); err != nil {
		return nil, "", err
	}
	// A dead mount that a crashed client left fails every stat, so its
	// directory can be made only once the mount is detached.
	if err := d.detachStale(mountpoint); err != nil {
		return nil, "", err
	}
	if err := dirs.MkdirAll(mountpoint, 0755); err != nil {
		return nil, "", err
	}
	if err := dirs.MkdirAll(cache, 0700); err != nil {
		return nil, "", err
	}
	d.touchCache(id)
	if err := d.writeMountConfig(id, subdir, mountpoint, cache); err != nil {
		return nil, "", err
	}
	configPath, cleanupConfig, err := writeMountOverride(filepath.Join(d.mountRoot, id+".json"), mountpoint, cache)
	if err != nil {
		return nil, "", err
	}
	// The cleanup runs once the client is reaped, and Wait returns only after
	// the client and every process of its group have exited, so the record
	// then names nothing that lives. It is gone before the next client for the
	// volume can start, because that client waits for the reap.
	client := d.clientFactory().New(launcherBin, "mount", configPath)
	cleanup := func() {
		cleanupConfig()
		if leader, others := client.Orphans(); len(others) > 0 {
			log.Printf("volume driver: JuiceFS client for %s at %s lost its supervisor (pid %d), and its FUSE server (pids %s) was stopped and reaped", id, mountpoint, leader, joinPIDs(others))
		}
		if err := dirs.Remove(process.ClientRecordPath(mountpoint)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("volume driver: remove the client record of %s: %v", id, err)
		}
	}
	proc, err := startMountProcess(client, cleanup)
	if err != nil {
		return nil, "", err
	}
	if err := d.waitMounted(mountpoint, proc, 15*time.Second); err != nil {
		return proc, mountpoint, err
	}
	return proc, mountpoint, nil
}

// startMountProcess starts the client and reaps it in the background. The
// cleanup runs once the client is reaped, or at once when it cannot start.
func startMountProcess(cmd process.Process, cleanup func()) (*mountProcess, error) {
	proc := &mountProcess{cmd: cmd, exited: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, err
	}
	go func() {
		proc.err = cmd.Wait()
		cleanup()
		close(proc.exited)
	}()
	return proc, nil
}

// clientFactory starts clients that get the stop timeout as their grace
// period, so that a FUSE server whose supervisor died has as long to flush as
// a client that the driver stops.
func (d *driver) clientFactory() process.Factory {
	if d.processes != nil {
		return d.processes
	}
	return process.FactoryImpl{Grace: d.processShutdownTimeout()}
}

// servesMount reports an error unless the volume's mountpoint is mounted. A
// client mounts only at its own volume's mountpoint, and the driver detaches
// whatever a previous client left there before it starts a new one, so a mount
// there is the running client's. A mount check does not block, so it runs
// under d.mu.
func (d *driver) servesMount(v *volume) error {
	mounted, err := d.mountSystem().Mounted(v.Mountpoint)
	if err != nil {
		return fmt.Errorf("check JuiceFS mount %s: %w", v.Mountpoint, err)
	}
	if !mounted {
		return fmt.Errorf("JuiceFS client is running but %s is not mounted", v.Mountpoint)
	}
	return nil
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
// one was held, so that a repeated or stale Unmount changes nothing. Volman
// never retries an Unmount, so a plain-name count stays released in memory
// even when its save fails, and the error only reports that the file lags.
// The next save writes the true count.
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
		return true, fmt.Errorf("save volume references: %w", err)
	}
	return true, nil
}

// releaseIfUnused stops the volume's client once no reference is left. The
// caller holds d.mu, which is released while the client stops, so the stop
// delays only requests for this volume.
func (d *driver) releaseIfUnused(id string, v *volume) {
	if v.references() > 0 || v.proc == nil {
		return
	}
	proc, mountpoint := v.proc, v.Mountpoint
	v.proc, v.Mountpoint = nil, ""
	done := markBusy(v)
	d.mu.Unlock()
	_, err := d.stopProcess(proc, mountpoint)
	d.mu.Lock()
	done()
	if err != nil {
		log.Printf("volume driver: stop JuiceFS client for %s: %v", id, err)
	}
}

// handleUnmount does not wait for a busy volume. A busy volume has no client
// to stop, and removing a reference needs none: a client that is starting is
// kept by the Mount that starts it, and one that is stopping had no reference
// left.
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
	held, saveErr := d.dropReference(v, ref)
	v.mountAbandoned(ref)
	if held {
		d.releaseIfUnused(ref.id, v)
	}
	d.forgetIfIdle(ref.id, v)
	if saveErr != nil {
		log.Printf("volume driver: unmount %s: %v", ref.id, saveErr)
		write(w, errorResponse{Err: saveErr.Error()})
		return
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
	v, err := d.settledVolume(ref.id)
	if err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	if v == nil {
		write(w, errorResponse{})
		return
	}
	if ref.container != "" {
		// A container's name stands for its reference only. Removing it
		// settles that container's Create, and the volume itself goes only
		// when no other container needs it.
		if v.holds(ref.container) {
			write(w, errorResponse{Err: "cannot remove a mounted volume"})
			return
		}
		v.mountAbandoned(ref)
		d.forgetIfIdle(ref.id, v)
		write(w, errorResponse{})
		return
	}
	if v.references() > 0 || v.proc != nil {
		write(w, errorResponse{Err: "cannot remove a mounted volume"})
		return
	}
	if !v.idle() {
		write(w, errorResponse{Err: "cannot remove a volume that is about to be mounted"})
		return
	}
	if err := d.forget(ref.id, v); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

// unmountAll stops every mount at once, so a driver shutdown takes at most one
// process shutdown timeout however many volumes the cell has mounted. It logs
// the start, each mount with how long it took to stop, and the end. It first
// waits for clients that are starting or stopping, and it holds d.mu only
// while it reads and updates the volumes. References stay, because the
// containers that hold them still exist and will send their Unmounts to the
// next driver process.
func (d *driver) unmountAll() {
	d.mu.Lock()
	for busy := d.anyBusy(); busy != nil; busy = d.anyBusy() {
		d.mu.Unlock()
		<-busy
		d.mu.Lock()
	}
	began := time.Now()
	type activeMount struct {
		id         string
		proc       *mountProcess
		mountpoint string
		done       func()
	}
	var active []activeMount
	for id, v := range d.volumes {
		if v.proc != nil {
			active = append(active, activeMount{id: id, proc: v.proc, mountpoint: v.Mountpoint, done: markBusy(v)})
			v.proc, v.Mountpoint = nil, ""
		}
	}
	d.mu.Unlock()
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
	d.mu.Lock()
	for _, m := range active {
		m.done()
	}
	err := d.save()
	d.mu.Unlock()
	if err != nil {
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
			// Wait can reap the client between the timeout and the kill, and
			// the client then exited on its own.
			switch killErr := p.cmd.Kill(); {
			case errors.Is(killErr, os.ErrProcessDone):
				err = termErr
			case killErr != nil:
				killed, err = true, fmt.Errorf("kill after TERM did not stop it: %w", killErr)
			default:
				killed = true
			}
			d.waitReaped(p, mountpoint, "it was killed")
		}
	}
	if mountpoint != "" {
		if detachErr := d.detachStale(mountpoint); detachErr != nil && err == nil {
			err = detachErr
		}
	}
	return killed, err
}

// waitReaped waits, without a limit, for a killed client or a client whose
// supervisor exited to be reaped, so that a new client for the volume never
// starts while the old one may still be alive. A client stuck in the kernel
// can take a long time, so the wait is logged at an interval to show which
// mount every request for the volume, and a shutdown, is waiting on.
func (d *driver) waitReaped(p *mountProcess, mountpoint, after string) {
	interval := d.reapLogInterval
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	began := time.Now()
	for {
		select {
		case <-p.exited:
			return
		case <-ticker.C:
			log.Printf("volume driver: JuiceFS client at %s has not exited %s after %s, and requests for its volume wait until it does", mountpoint, time.Since(began).Round(time.Second), after)
		}
	}
}

// anyBusy returns the busy channel of a volume whose client is starting or
// stopping, or nil when there is none. The caller holds d.mu.
func (d *driver) anyBusy() chan struct{} {
	for _, v := range d.volumes {
		if v.busy != nil {
			return v.busy
		}
	}
	return nil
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

// idle reports whether nothing needs the volume. The caller holds d.mu.
func (v *volume) idle() bool {
	return v.busy == nil && v.proc == nil && v.references() == 0 && len(v.creating) == 0 && len(v.legacyCreating) == 0
}

// expectMount records a Create whose Mount has not arrived yet.
func (v *volume) expectMount(ref volumeRef, now time.Time) {
	if ref.container == "" {
		v.legacyCreating = append(v.legacyCreating, now)
		return
	}
	if v.creating == nil {
		v.creating = map[string]time.Time{}
	}
	v.creating[ref.container] = now
}

// mountArrived settles the Create that the request's Mount follows. Plain
// names cannot be told apart, so a Mount settles the oldest plain Create.
func (v *volume) mountArrived(ref volumeRef) {
	if ref.container == "" {
		if len(v.legacyCreating) > 0 {
			v.legacyCreating = v.legacyCreating[1:]
		}
		return
	}
	delete(v.creating, ref.container)
}

// expireCreates drops the Creates that arrived before the cutoff.
func (v *volume) expireCreates(cutoff time.Time) {
	for container, created := range v.creating {
		if created.Before(cutoff) {
			delete(v.creating, container)
		}
	}
	v.legacyCreating = slices.DeleteFunc(v.legacyCreating, func(created time.Time) bool { return created.Before(cutoff) })
}

// mountAbandoned settles a Create that a container will not follow with a
// Mount, because it sent an Unmount instead. Plain names cannot be told apart,
// so their Creates settle only when a Mount arrives, when they expire, or when
// the driver restarts.
func (v *volume) mountAbandoned(ref volumeRef) {
	if ref.container != "" {
		delete(v.creating, ref.container)
	}
}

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
	// The launcher records the client there before it becomes JuiceFS, so
	// that a later driver process can find the client if this one dies.
	volumeConfig["pidFile"] = process.ClientRecordPath(mountpoint)
	path := filepath.Join(d.mountRoot, id+".json")
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(path, encoded, 0600)
}

type hostMounts struct{}

// A JuiceFS client that gets TERM while a container keeps a file open waits
// 30 seconds, then flushes the data it still buffers, and only then exits. The
// stop timeout is how long the driver waits after TERM before it kills the
// client's process group, so it covers that wait and leaves the flush at
// least 30 seconds. The default leaves the flush 90 seconds. The job's monit
// stop timeout and the five minutes that the BOSH agent waits for a job to
// stop bound the largest value.
const (
	defaultStopTimeout    = 120 * time.Second
	minStopTimeoutSeconds = 60
	maxStopTimeoutSeconds = 240
)

func (d *driver) processShutdownTimeout() time.Duration {
	if d.shutdownTimeout > 0 {
		return d.shutdownTimeout
	}
	return defaultStopTimeout
}

// stopTimeoutFromEnv reads the stop timeout in whole seconds, which the job's
// ctl script sets from juicefs.driver.stop_timeout.
func stopTimeoutFromEnv() (time.Duration, error) {
	value := os.Getenv("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS")
	if value == "" {
		return defaultStopTimeout, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds < minStopTimeoutSeconds || seconds > maxStopTimeoutSeconds {
		return 0, fmt.Errorf("JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS must be a whole number of seconds from %d to %d, not %q", minStopTimeoutSeconds, maxStopTimeoutSeconds, value)
	}
	return time.Duration(seconds) * time.Second, nil
}

func (hostMounts) Mounted(path string) (bool, error) { return isMounted(path) }
func (hostMounts) Unmount(path string) error         { return syscall.Unmount(path, syscall.MNT_DETACH) }
func (hostMounts) MountedUnder(root string) ([]string, error) {
	points, err := mountPoints()
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(root, "/") + "/"
	var under []string
	for _, point := range points {
		if point != prefix && strings.HasPrefix(point, prefix) {
			under = append(under, point)
		}
	}
	return under, nil
}

type hostDirectories struct{}

func (hostDirectories) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }
func (hostDirectories) Remove(path string) error                     { return os.Remove(path) }

func (d *driver) directories() process.Directories {
	if d.dirs != nil {
		return d.dirs
	}
	return hostDirectories{}
}

func (d *driver) survivorStopper() process.Survivors {
	if d.survivors != nil {
		return d.survivors
	}
	return process.SurvivorsImpl{}
}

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
			return errShuttingDown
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
	points, err := mountPoints()
	if err != nil {
		return false, err
	}
	return slices.Contains(points, mountpoint), nil
}

// mountPoints lists the mount point of every line of the mount table, once
// for each mount.
func mountPoints() ([]string, error) {
	contents, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMountPoints(string(contents)), nil
}

// parseMountPoints reads the fifth field of each mountinfo line, where the
// kernel writes a space, tab, newline, or backslash as a three-digit octal
// escape.
func parseMountPoints(mountinfo string) []string {
	var points []string
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 {
			points = append(points, unescapeMountPath(fields[4]))
		}
	}
	return points
}

func unescapeMountPath(field string) string {
	var path strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if code, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				path.WriteByte(byte(code))
				i += 3
				continue
			}
		}
		path.WriteByte(field[i])
	}
	return path.String()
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

// instanceSubdir is the JuiceFS directory of the service instance whose id
// is the volume id, and the only subdirectory that volume may mount.
func instanceSubdir(id string) string { return "/cf-volumes/" + id }

func validSubdir(subdir, id string) bool {
	return subdir == instanceSubdir(id)
}

func write(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// joinPIDs formats PIDs for a log line, separated by a comma and a space.
func joinPIDs(pids []int) string {
	parts := make([]string, len(pids))
	for i, pid := range pids {
		parts[i] = strconv.Itoa(pid)
	}
	return strings.Join(parts, ", ")
}
