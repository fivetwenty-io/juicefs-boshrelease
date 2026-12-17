package process_test

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// The survivor specs run this test binary, through a link named juicefs, as a
// stand-in JuiceFS client. JUICEFS_STANDIN names its role. Like JuiceFS 1.4.2,
// the stand-in rewrites its process title through the memory that held its
// arguments, so /proc/<pid>/cmdline then holds one space-joined string cut
// off at 255 bytes, and the first environment variable is cleared. Like the
// launcher, it writes its client record to JUICEFS_STANDIN_RECORD first.
func TestMain(m *testing.M) {
	if role := os.Getenv("JUICEFS_STANDIN"); role != "" {
		os.Exit(standIn(role))
	}
	os.Exit(m.Run())
}

const (
	standInRole   = "JUICEFS_STANDIN"
	standInRecord = "JUICEFS_STANDIN_RECORD"
	standInMarker = "JUICEFS_STANDIN_MARKER"
	standInPIDs   = "JUICEFS_STANDIN_PIDS"
)

func standIn(role string) int {
	self := strings.Clone(os.Args[0])
	if path := os.Getenv(standInRecord); path != "" {
		if err := writeOwnRecord(path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	rewriteTitle()
	marker := os.Getenv(standInMarker)
	terms := make(chan os.Signal, 1)
	switch role {
	case "flusher":
		// JuiceFS waits and then flushes after TERM before it exits.
		signal.Notify(terms, syscall.SIGTERM)
		touch(marker + ".ready")
		<-terms
		time.Sleep(300 * time.Millisecond)
		_ = os.WriteFile(marker, []byte("flushed\n"), 0644)
		return 0
	case "ignorer":
		signal.Ignore(syscall.SIGTERM)
		touch(marker + ".ready")
		select {}
	case "idle":
		select {}
	case "supervisor", "orphaner":
		// The supervisor starts a FUSE server in its own process group and
		// passes TERM on to it. The orphaner dies once its server is ready.
		signal.Notify(terms, syscall.SIGTERM)
		child := exec.Command(self, "--no-agent", "mount", "--foreground", "server")
		child.Env = append(withoutRecord(os.Environ()), standInRole+"=flusher")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if role == "orphaner" {
			_ = os.WriteFile(os.Getenv(standInPIDs), []byte(fmt.Sprintln(child.Process.Pid)), 0644)
			for !exists(marker + ".ready") {
				time.Sleep(10 * time.Millisecond)
			}
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		<-terms
		_ = child.Process.Signal(syscall.SIGTERM)
		_ = child.Wait()
		return 0
	}
	return 2
}

func withoutRecord(env []string) []string {
	var kept []string
	for _, entry := range env {
		if !strings.HasPrefix(entry, standInRecord+"=") && !strings.HasPrefix(entry, standInRole+"=") {
			kept = append(kept, entry)
		}
	}
	return kept
}

func touch(path string) { _ = os.WriteFile(path, nil, 0644) }

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// writeOwnRecord writes this process's PID, start time, and boot id, the way
// the launcher records a client before it becomes JuiceFS.
func writeOwnRecord(path string) error {
	start, err := startTime(os.Getpid())
	if err != nil {
		return err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(fmt.Sprintf("%d %s %s\n", os.Getpid(), start, strings.TrimSpace(string(boot)))), 0644)
}

// startTime reads the start time, in clock ticks since boot, from the 22nd
// field of /proc/<pid>/stat.
func startTime(pid int) (string, error) {
	stat, err := os.ReadFile(filepath.Join("/proc", fmt.Sprint(pid), "stat"))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	if len(fields) < 20 {
		return "", fmt.Errorf("short stat for %d", pid)
	}
	return fields[19], nil
}

// rewriteTitle does what gspt does inside JuiceFS. It copies the arguments
// and the environment to the heap, clears the memory from the first argument
// through the first environment variable, and writes the arguments there,
// joined by spaces and cut off at 255 bytes.
func rewriteTitle() {
	args := make([]string, len(os.Args))
	for i, arg := range os.Args {
		args[i] = strings.Clone(arg)
	}
	// The Go runtime leaves os.Args pointing at the original argument
	// strings, and the environment strings follow the last of them.
	env := os.Environ()
	base := unsafe.StringData(os.Args[0])
	last := os.Args[len(os.Args)-1]
	size := int(uintptr(unsafe.Pointer(unsafe.StringData(last)))-uintptr(unsafe.Pointer(base))) + len(last) + 1
	if len(env) > 0 {
		next := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(base), size)), len(env[0])+1)
		if string(next[:len(env[0])]) == env[0] && next[len(env[0])] == 0 {
			size += len(env[0]) + 1
		}
	}
	for _, entry := range env {
		key, value, _ := strings.Cut(strings.Clone(entry), "=")
		_ = os.Setenv(key, value)
	}
	os.Args = args
	region := unsafe.Slice(base, size)
	clear(region)
	title := strings.Join(args, " ")
	if limit := min(255, len(region)-1); len(title) > limit {
		title = title[:limit]
	}
	copy(region, title)
}
