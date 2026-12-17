//go:build !linux

package process

// The driver runs on Linux, where Wait also waits for the processes that a
// client left behind. Elsewhere it waits for the client alone.
func waitExited(int) {}

func groupAlive(int) bool { return false }
