//go:build !linux

package process

import "time"

// The driver runs on Linux, where Wait also waits for the processes that a
// client left behind. Elsewhere it waits for the client alone, and the client
// counts as exited only once it is reaped.
func waitExited(int) bool { return false }

func groupAlive(int) bool { return false }

func groupMembers(int) []int { return nil }

// SurvivorsImpl does nothing where the driver does not run.
type SurvivorsImpl struct{ LogInterval time.Duration }

func (SurvivorsImpl) Stop(string, time.Duration) ([]string, error) { return nil, nil }
