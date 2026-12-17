package process

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// SurvivorsImpl finds clients by their command lines in /proc. A client is a
// process whose program is named juicefs, whose arguments include mount, and
// whose last argument, the mountpoint, sits directly under the root. That
// holds for the supervisor and for the FUSE server it starts, because the
// supervisor starts the server with its own arguments. A process with the
// right name for another mountpoint, or with another name, is never touched.
//
// Each signal goes through a pidfd, and the command line is read again after
// the pidfd is open, so a pid that a new process took after the scan is never
// signaled.
type SurvivorsImpl struct {
	// LogInterval is how often Stop logs while it waits after a kill. It is a
	// minute when it is not positive.
	LogInterval time.Duration
}

type survivor struct {
	pid, pgid  int
	mountpoint string
}

func (s SurvivorsImpl) Stop(root string, grace time.Duration) ([]string, error) {
	root = filepath.Clean(root)
	found, err := scanSurvivors(root)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	var mountpoints []string
	for _, p := range found {
		if !slices.Contains(mountpoints, p.mountpoint) {
			mountpoints = append(mountpoints, p.mountpoint)
		}
		log.Printf("volume driver: stopping JuiceFS client %d for %s, which a previous driver process left running", p.pid, p.mountpoint)
	}
	// A supervisor passes TERM on to its FUSE server, so a group whose
	// supervisor still runs gets TERM through it alone. A server whose
	// supervisor is gone gets TERM itself.
	for _, p := range found {
		if p.pid == p.pgid || !slices.ContainsFunc(found, func(q survivor) bool { return q.pid == p.pgid }) {
			signalSurvivor(root, p.pid, syscall.SIGTERM)
		}
	}
	interval := s.LogInterval
	if interval <= 0 {
		interval = time.Minute
	}
	began := time.Now()
	deadline, nextLog := began.Add(grace), began.Add(grace).Add(interval)
	for {
		time.Sleep(pollInterval)
		if found, err = scanSurvivors(root); err != nil {
			return mountpoints, err
		}
		if len(found) == 0 {
			return mountpoints, nil
		}
		now := time.Now()
		if now.Before(deadline) {
			continue
		}
		// The kill repeats on every scan, so that it reaches a FUSE server
		// that a supervisor started just before its own kill.
		for _, p := range found {
			signalSurvivor(root, p.pid, syscall.SIGKILL)
		}
		if now.After(nextLog) {
			log.Printf("volume driver: %d JuiceFS clients that a previous driver process left have not exited %s after they were killed, and the driver starts only once they do", len(found), now.Sub(began).Round(time.Second))
			nextLog = now.Add(interval)
		}
	}
}

// scanSurvivors lists the live clients of mountpoints under the root, other
// than this process.
func scanSurvivors(root string) ([]survivor, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	self := os.Getpid()
	var found []survivor
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		mountpoint, ok := clientMountpoint(pid, root)
		if !ok {
			continue
		}
		pgid, ok := liveGroup(pid)
		if !ok {
			continue
		}
		found = append(found, survivor{pid: pid, pgid: pgid, mountpoint: mountpoint})
	}
	return found, nil
}

// clientMountpoint returns the mountpoint of the process when it is a client
// of a mountpoint directly under the root.
func clientMountpoint(pid int, root string) (string, bool) {
	cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", false
	}
	args := strings.Split(string(bytes.TrimSuffix(cmdline, []byte{0})), "\x00")
	if len(args) < 3 || filepath.Base(args[0]) != "juicefs" || !slices.Contains(args[1:len(args)-1], "mount") {
		return "", false
	}
	mountpoint := args[len(args)-1]
	if !filepath.IsAbs(mountpoint) || filepath.Clean(mountpoint) != mountpoint || filepath.Dir(mountpoint) != root {
		return "", false
	}
	return mountpoint, true
}

// liveGroup returns the process group of a process that has not exited. A
// zombie has already released its files, including a FUSE connection.
func liveGroup(pid int) (int, bool) {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 3 || fields[0] == "Z" || fields[0] == "X" {
		return 0, false
	}
	pgid, err := strconv.Atoi(fields[2])
	return pgid, err == nil
}

// signalSurvivor signals the process only when it is still a client of a
// mountpoint under the root once a pidfd pins it.
func signalSurvivor(root string, pid int, sig syscall.Signal) {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ENOSYS) {
		// A kernel older than 5.3 has no pidfd, so the check and the signal
		// are as close together as they can be.
		if _, ok := clientMountpoint(pid, root); ok {
			_ = syscall.Kill(pid, sig)
		}
		return
	}
	if err != nil {
		return
	}
	defer unix.Close(fd)
	if _, ok := clientMountpoint(pid, root); !ok {
		return
	}
	_ = unix.PidfdSendSignal(fd, sig, nil, 0)
}
