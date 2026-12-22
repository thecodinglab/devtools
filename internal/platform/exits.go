package platform

// WatchExit has the kernel say when the process pid ends: a pidfd on Linux
// (5.3 or newer), a kqueue filter (NOTE_EXIT) on macOS. fn is called once,
// on a goroutine of its own, when the process has ended, reaped or not; a
// process that is gone already has fn called at once. Nothing runs while the
// process lives. pid need not be a child of this process.
//
// fn is a reason to look, not a proof: on macOS, where an event names only the
// pid, a watch that starts as another one's process ends and its pid is taken
// again can be told of that end.
//
// stop ends the watch; fn may still run when the process ends at that very
// moment. The error says that this system cannot watch the process (no
// pidfd, no descriptor left), and fn is never called then.
func WatchExit(pid int, fn func()) (stop func(), err error) { return watchExit(pid, fn) }
