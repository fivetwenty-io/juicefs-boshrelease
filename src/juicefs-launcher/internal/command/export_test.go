package command

// SetBeforeExec runs the function between the check for a waiting stop signal
// and the exec, where a stop signal used to be lost.
func SetBeforeExec(f func()) { beforeExec = f }
