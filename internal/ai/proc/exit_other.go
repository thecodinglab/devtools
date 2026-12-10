//go:build !darwin && !linux

package proc

// waitExited cannot watch for an exit without reaping on this system; the
// reaper then reaps first and stops signalling right after.
func waitExited(pid int) bool { return false }
