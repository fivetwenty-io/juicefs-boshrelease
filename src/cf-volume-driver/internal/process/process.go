// Package process supplies the operating-system boundaries used by the driver.
package process

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6 -generate
//counterfeiter:generate -o ../../fakes/process.go . Process
//counterfeiter:generate -o ../../fakes/factory.go . Factory
//counterfeiter:generate -o ../../fakes/mounts.go . Mounts
//counterfeiter:generate -o ../../fakes/survivors.go . Survivors

type Process interface {
	Start() error
	Wait() error
	Signal(os.Signal) error
	Kill() error
	// LeaderExited reports whether the client itself has exited. Wait can
	// still be stopping the processes that the client left behind.
	LeaderExited() bool
	// Orphans reports the client's PID and the PIDs of the processes of its
	// group that were still running when the client exited, which Wait then
	// stopped and reaped. It returns a zero PID before Start, and no other
	// PID unless the client died before the rest of its group.
	Orphans() (leader int, others []int)
}

type Factory interface {
	New(string, ...string) Process
}

type Mounts interface {
	Mounted(string) (bool, error)
	Unmount(string) error
	// MountedUnder lists every mount point below the directory, once for
	// each mount stacked on it.
	MountedUnder(string) ([]string, error)
}

// Survivors stops the JuiceFS clients that a previous driver process left
// serving mountpoints directly under the root. It finds them through the
// records at ClientRecordPath. Stop sends each one TERM, kills any that is
// still running when the grace period ends, and returns once all of them have
// exited. It then removes the records and returns the clients' mountpoints.
type Survivors interface {
	Stop(root string, grace time.Duration) ([]string, error)
}

const recordSuffix = ".pid"

// ClientRecordPath is where the launcher records the client of a mountpoint
// before it becomes JuiceFS. The record is one line that holds the client's
// PID, its start time in clock ticks since boot (the 22nd field of
// /proc/<pid>/stat), and the boot id, separated by spaces.
func ClientRecordPath(mountpoint string) string { return mountpoint + recordSuffix }

// Directories creates and removes the driver's mount directories. A dead FUSE
// mount fails stat with ENOTCONN, so both fail at its mountpoint until the
// mount is detached.
type Directories interface {
	MkdirAll(string, os.FileMode) error
	Remove(string) error
}

// DefaultGrace is how long Wait gives the processes that a client left behind
// to exit on TERM before it kills them. A JuiceFS FUSE server that gets TERM
// while a file is still open waits 30 seconds, then flushes the data it still
// buffers, and only then exits, so the grace period leaves that flush 90
// seconds after the wait.
const DefaultGrace = 120 * time.Second

// FactoryImpl starts each client in a process group of its own, so that the
// driver can reach every process the client starts. A foreground JuiceFS
// mount runs a supervisor and a child that serves FUSE, and the child would
// otherwise survive a kill of the supervisor and keep the mount live. Grace
// replaces DefaultGrace when it is positive.
type FactoryImpl struct{ Grace time.Duration }

func (f FactoryImpl) New(path string, args ...string) Process {
	cmd := exec.Command(path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = os.Environ(), os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	grace := f.Grace
	if grace <= 0 {
		grace = DefaultGrace
	}
	return &command{cmd: cmd, grace: grace}
}

// pollInterval is how often Wait checks whether the client's group is empty.
const pollInterval = 50 * time.Millisecond

type command struct {
	cmd   *exec.Cmd
	grace time.Duration
	// mu orders a signal to the group against the reaping of the client. The
	// group id is the client's PID, and the kernel can give that PID to a new
	// process once the client is reaped and its group is empty.
	mu     sync.Mutex
	reaped bool
	// leaderExited is set once the client itself has exited.
	leaderExited atomic.Bool
	// orphans holds the PIDs of the group's other processes that were alive
	// when the client exited. Wait sets it before it signals them.
	orphans atomic.Pointer[[]int]
}

func (c *command) Orphans() (int, []int) {
	if c.cmd.Process == nil {
		return 0, nil
	}
	var others []int
	if found := c.orphans.Load(); found != nil {
		others = slices.Clone(*found)
	}
	return c.cmd.Process.Pid, others
}

func (c *command) LeaderExited() bool { return c.leaderExited.Load() }

func (c *command) Start() error { return c.cmd.Start() }

// Signal reaches the client alone. A JuiceFS supervisor passes TERM on to the
// child that serves FUSE and waits while that child flushes, and a second
// TERM sent straight to the child would start its unmount a second time.
func (c *command) Signal(s os.Signal) error { return c.cmd.Process.Signal(s) }

// Kill kills every process in the client's group.
func (c *command) Kill() error { return c.signalGroup(syscall.SIGKILL) }

func (c *command) signalGroup(sig syscall.Signal) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reaped {
		return os.ErrProcessDone
	}
	if err := syscall.Kill(-c.cmd.Process.Pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}

// Wait returns once the client has exited and no other process of its group
// is alive. It leaves the client unreaped until then, so that its PID, which
// is the group id, cannot pass to another process. A process that the client
// left behind gets TERM, so that a JuiceFS child can flush, and it gets KILL
// once the grace period ends. Wait has no limit after that, because a client
// stuck in the kernel can take a long time to die, and a new client must
// never share the cache with one that is still alive.
func (c *command) Wait() error {
	pid := c.cmd.Process.Pid
	if waitExited(pid) {
		c.leaderExited.Store(true)
	}
	if members := groupMembers(pid); len(members) > 0 {
		c.orphans.Store(&members)
		_ = c.signalGroup(syscall.SIGTERM)
		deadline := time.Now().Add(c.grace)
		for groupAlive(pid) {
			if time.Now().After(deadline) {
				_ = c.signalGroup(syscall.SIGKILL)
			}
			time.Sleep(pollInterval)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.cmd.Wait()
	c.reaped = true
	c.leaderExited.Store(true)
	return err
}
