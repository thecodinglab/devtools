package platform

// StartTime returns when the process pid started, in a unit of the
// system's own: microseconds since the epoch on macOS (kern.proc.pid),
// clock ticks since boot on Linux (/proc/<pid>/stat). It does not change
// while the process lives, and a process that gets the pid once the
// first has gone started later, so pid and start time together name one
// process, which pid alone does not once the system hands the pid out
// again. Compare only values read on the same machine.
//
// A zombie still has its start time; a process that is gone, or that this
// user may not see, is an error.
func StartTime(pid int) (int64, error) { return startTime(pid) }

// Running reports whether the process pid that started at start (StartTime)
// still runs: a zombie does not. The error says why the process could not be
// read; one that is gone is such an error too.
func Running(pid int, start int64) (bool, error) { return running(pid, start) }

// maxAncestors bounds the walk of Ancestors, so a process table that
// changes under it (a pid reused as its own ancestor) cannot loop.
const maxAncestors = 4096

// Ancestors returns the parent chain of pid: its parent first, then the
// parent's parent, and so on up to and including pid 1. It does not hold
// pid itself. The walk stops early, with what it has, when a process cannot
// be read (it ended) or has no parent; for pid 1 itself the chain is empty.
func Ancestors(pid int) []int {
	var chain []int
	seen := map[int]bool{pid: true}
	for cur := pid; cur > 1 && len(chain) < maxAncestors; {
		ppid, err := parentOf(cur)
		if err != nil || ppid <= 0 || seen[ppid] {
			break
		}
		chain = append(chain, ppid)
		seen[ppid] = true
		cur = ppid
	}
	return chain
}
