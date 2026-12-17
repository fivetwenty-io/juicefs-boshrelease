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

// SurvivorsImpl finds clients through the records that their launchers write
// beside their mountpoints (see ClientRecordPath). JuiceFS rewrites its own
// process title, which leaves its arguments, and with them the mountpoint, out
// of /proc/<pid>/cmdline, so a client cannot be told by its command line.
//
// A record holds the client's PID, its start time, and the boot id. The
// launcher writes it before it replaces itself with JuiceFS, and exec keeps
// both the PID and the start time, so a client never runs without a record.
// No two processes of one boot share a PID and a start time, so a live
// process that matches the record is the client. The client leads a process
// group whose id is its PID, and the kernel never gives a PID to a new process
// while a group still has that id. So when the client is gone, any process
// still in its group is one it started, such as a FUSE server whose supervisor
// died. When the PID is alive but the start time differs, the PID was reused
// after the group emptied, and nothing in that group is a client. A group
// member counts only when it is named juicefs and started after the client.
//
// Each signal goes through a pidfd, and the start time is read again after
// the pidfd is open, so a pid that a new process took after the scan is never
// signaled.
type SurvivorsImpl struct {
	// LogInterval is how often Stop logs while it waits after a kill. It is a
	// minute when it is not positive.
	LogInterval time.Duration
}

type survivor struct {
	pid, pgid  int
	start      uint64
	mountpoint string
}

// clientRecord is what a record names. mountpoint comes from the record's
// path.
type clientRecord struct {
	path, mountpoint string
	pid              int
	start            uint64
	boot             string
}

// procStat is what the scan needs from /proc/<pid>/stat.
type procStat struct {
	pid, pgid int
	start     uint64
	comm      string
	live      bool
}

func (s SurvivorsImpl) Stop(root string, grace time.Duration) ([]string, error) {
	root = filepath.Clean(root)
	records, err := readRecords(root)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	found, err := scanSurvivors(records)
	if err != nil {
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
			signalSurvivor(p, syscall.SIGTERM)
		}
	}
	interval := s.LogInterval
	if interval <= 0 {
		interval = time.Minute
	}
	began := time.Now()
	deadline, nextLog := began.Add(grace), began.Add(grace).Add(interval)
	for len(found) > 0 {
		time.Sleep(pollInterval)
		if found, err = scanSurvivors(records); err != nil {
			return mountpoints, err
		}
		if len(found) == 0 {
			break
		}
		now := time.Now()
		if now.Before(deadline) {
			continue
		}
		// The kill repeats on every scan, so that it reaches a FUSE server
		// that a supervisor started just before its own kill.
		for _, p := range found {
			signalSurvivor(p, syscall.SIGKILL)
		}
		if now.After(nextLog) {
			log.Printf("volume driver: %d JuiceFS clients that a previous driver process left have not exited %s after they were killed, and the driver starts only once they do", len(found), now.Sub(began).Round(time.Second))
			nextLog = now.Add(interval)
		}
	}
	// Every client the records name has exited, so the records are spent.
	for _, r := range records {
		if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("volume driver: remove client record %s: %v", r.path, err)
		}
	}
	return mountpoints, nil
}

// readRecords reads every client record directly under the root. A record
// that cannot be parsed names no client and is ignored, and so is one from
// another boot, whose clients ended with that boot.
func readRecords(root string) ([]clientRecord, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list client records: %w", err)
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("read boot id: %w", err)
	}
	currentBoot := strings.TrimSpace(string(boot))
	var records []clientRecord
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), recordSuffix)
		if !ok || name == "" || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		contents, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		r, ok := parseRecord(string(contents))
		if !ok {
			log.Printf("volume driver: ignoring client record %s, which cannot be parsed", path)
		}
		r.path, r.mountpoint = path, filepath.Join(root, name)
		if ok && r.boot != currentBoot {
			ok = false
		}
		if !ok {
			// The record stays in the list so that Stop removes it.
			r.pid = 0
		}
		records = append(records, r)
	}
	return records, nil
}

func parseRecord(contents string) (clientRecord, bool) {
	fields := strings.Fields(contents)
	if len(fields) != 3 {
		return clientRecord{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return clientRecord{}, false
	}
	start, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return clientRecord{}, false
	}
	return clientRecord{pid: pid, start: start, boot: fields[2]}, true
}

// scanSurvivors lists the live processes of the clients that the records
// name, other than this process.
func scanSurvivors(records []clientRecord) ([]survivor, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	self := os.Getpid()
	procs := map[int]procStat{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		if stat, ok := readStat(pid); ok {
			procs[pid] = stat
		}
	}
	var found []survivor
	seen := map[int]bool{}
	for _, r := range records {
		if r.pid == 0 {
			continue
		}
		leader, present := procs[r.pid]
		if present && leader.start != r.start {
			// The PID was reused once the client's group had emptied.
			continue
		}
		if present && leader.live && !seen[leader.pid] {
			seen[leader.pid] = true
			found = append(found, survivor{pid: leader.pid, pgid: leader.pgid, start: leader.start, mountpoint: r.mountpoint})
		}
		for _, p := range procs {
			if p.pgid != r.pid || p.pid == r.pid || !p.live || p.comm != "juicefs" || p.start < r.start || seen[p.pid] {
				continue
			}
			seen[p.pid] = true
			found = append(found, survivor{pid: p.pid, pgid: p.pgid, start: p.start, mountpoint: r.mountpoint})
		}
	}
	return found, nil
}

// readStat reads the process's group, start time, and command name. A zombie
// is not live, because it has already released its files, including a FUSE
// connection.
func readStat(pid int) (procStat, bool) {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, false
	}
	// The command name can hold spaces and parentheses, so the fields that
	// follow it are counted from the last parenthesis.
	open, end := bytes.IndexByte(stat, '('), bytes.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return procStat{}, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 {
		return procStat{}, false
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return procStat{}, false
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStat{}, false
	}
	live := fields[0] != "Z" && fields[0] != "X"
	return procStat{pid: pid, pgid: pgid, start: start, comm: string(stat[open+1 : end]), live: live}, true
}

// signalSurvivor signals the process only when it is still the process that
// the scan found once a pidfd pins it.
func signalSurvivor(p survivor, sig syscall.Signal) {
	same := func() bool {
		stat, ok := readStat(p.pid)
		return ok && stat.live && stat.start == p.start
	}
	fd, err := unix.PidfdOpen(p.pid, 0)
	if errors.Is(err, unix.ENOSYS) {
		// A kernel older than 5.3 has no pidfd, so the check and the signal
		// are as close together as they can be.
		if same() {
			_ = syscall.Kill(p.pid, sig)
		}
		return
	}
	if err != nil {
		return
	}
	defer unix.Close(fd)
	if same() {
		_ = unix.PidfdSendSignal(fd, sig, nil, 0)
	}
}
