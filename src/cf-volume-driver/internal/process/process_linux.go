package process

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// waitExited blocks until the process has exited, and leaves it to be reaped.
// It reports that it waited.
func waitExited(pid int) bool {
	const pPID, wNoWait = 1, 0x1000000
	// siginfo_t is 128 bytes on every Linux architecture.
	var info [128]byte
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|wNoWait, 0, 0)
		if errno != syscall.EINTR {
			return true
		}
	}
}

// groupAlive reports whether a process of the group still runs. A zombie has
// already released its files, including a FUSE connection, so it does not
// count, and neither does the group's unreaped leader.
func groupAlive(pgid int) bool { return len(groupMembers(pgid)) > 0 }

// groupMembers lists the PIDs of the processes of the group that still run,
// under the same rules as groupAlive.
func groupMembers(pgid int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var members []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// The command name in the second field can hold spaces and parentheses,
		// so the fields that follow are counted from the last parenthesis.
		end := strings.LastIndexByte(string(stat), ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(stat[end+1:]))
		if len(fields) < 3 || fields[0] == "Z" || fields[0] == "X" {
			continue
		}
		if fields[2] == strconv.Itoa(pgid) {
			members = append(members, pid)
		}
	}
	return members
}
