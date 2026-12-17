//go:build !linux

package process

// The driver runs on Linux, where Wait also waits for the processes that a
// client left behind. Elsewhere it waits for the client alone, and the client
// counts as exited only once it is reaped.
func waitExited(int) bool { return false }

func groupAlive(int) bool { return false }
