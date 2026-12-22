package platform

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// procRoot is the proc file system.
const procRoot = "/proc"

// Procs returns the process table from /proc. A process that ends while
// the table is read is left out; an error is returned only when /proc
// itself cannot be read.
func Procs() ([]Proc, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	procs := make([]Proc, 0, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		p, err := readProc(pid)
		if err != nil {
			continue
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// maxTree bounds the processes ProcGroup looks at.
const maxTree = 4096

// maxAbove bounds the processes above the session leader it looks at.
const maxAbove = 64

// ProcGroup returns the processes of the group pgid of the terminal whose
// session leader is root, without the ones that have ended (zombies). It
// follows /proc/<pid>/task/<tid>/children (groupBelow), a few files, where
// the table of the whole machine is thousands. The table is read only when
// that finds none or cannot be complete, or on a kernel without these files
// (CONFIG_PROC_CHILDREN).
func ProcGroup(root, pgid int) ([]Proc, error) {
	if childFiles() {
		group, complete, err := groupBelow(root, pgid)
		if err != nil || complete && len(group) > 0 {
			return group, err
		}
	}
	var group []Proc
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		st, err := readStat(pid)
		switch {
		case starved(err):
			return nil, err
		case err == nil && st.Pgid == pgid && !st.ended:
			group = append(group, withArgs(st.Proc))
		}
	}
	return group, nil
}

// starved reports whether err is of this process and not of the one it
// reads: no descriptor or memory was left. Any other failed read is of a
// process that ended.
func starved(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

// childFiles reports whether the kernel lists the children of a process.
var childFiles = sync.OnceValue(func() bool {
	_, err := os.Stat(fmt.Sprintf("%s/%d/task/%d/children", procRoot, os.Getpid(), os.Getpid()))
	return err == nil
})

// groupBelow returns the processes of the group pgid of root's session: those
// among root and its descendants, and those whose parent has ended. Such an
// orphan hangs below a process above root (init, or the nearest one that
// takes orphans in), so the children of each of those that are of root's
// session are followed down too. They are read last, so a process that is
// orphaned meanwhile is found there. complete is false when the walk was cut
// short; an error says that this process could not read (starved).
func groupBelow(root, pgid int) (group []Proc, complete bool, err error) {
	top, err := readStat(root)
	if err != nil {
		if starved(err) {
			return nil, false, err
		}
		return nil, false, nil
	}
	children := func(pid int) []int {
		pids, e := childrenOf(pid)
		if starved(e) {
			err = e
		}
		return pids
	}
	stat := func(pid int) (procStat, bool) {
		st, e := readStat(pid)
		if starved(e) {
			err = e
		}
		return st, e == nil
	}
	seen := map[int]bool{root: true}
	down := func(todo []procStat) bool {
		for len(todo) > 0 {
			p := todo[0]
			todo = todo[1:]
			if p.Pgid == pgid && !p.ended {
				group = append(group, withArgs(p.Proc))
			}
			for _, pid := range children(p.Pid) {
				if seen[pid] {
					continue
				}
				if len(seen) >= maxTree {
					return false
				}
				seen[pid] = true
				if st, ok := stat(pid); ok {
					todo = append(todo, st)
				}
			}
		}
		return true
	}
	if !down([]procStat{top}) {
		return group, false, err
	}
	for above, n := top.PPid, 0; above > 0; n++ {
		if n == maxAbove {
			return group, false, err
		}
		var orphans []procStat
		for _, pid := range children(above) {
			if seen[pid] || sessions.other(pid, top.session) {
				continue
			}
			st, ok := stat(pid)
			if !ok {
				continue
			}
			sessions.put(pid, st.session)
			if st.session == top.session {
				seen[pid] = true
				orphans = append(orphans, st)
			}
		}
		if !down(orphans) {
			return group, false, err
		}
		p, ok := stat(above)
		if !ok {
			return group, false, err
		}
		above = p.PPid
	}
	return group, true, err
}

// sessions are the sessions of the children of the processes above the
// terminals: services and other windows, which every read of a group meets
// again. A process can leave its session but never enter another one, so one
// that was in another session needs no second look. The pids are forgotten
// every sessionsFor, since they are handed out anew.
var sessions sessionCache

const sessionsFor = time.Minute

type sessionCache struct {
	mu    sync.Mutex
	since time.Time
	of    map[int]int // by pid
}

// other reports whether pid is known to be in another session than sid.
func (c *sessionCache) other(pid, sid int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.since) > sessionsFor {
		c.since, c.of = time.Now(), map[int]int{}
	}
	was, ok := c.of[pid]
	return ok && was != sid
}

func (c *sessionCache) put(pid, sid int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.of != nil {
		c.of[pid] = sid
	}
}

// childrenOf returns the children of pid: those each of its threads
// started. A thread that ended has none; the error is of any other failed
// read.
func childrenOf(pid int) (pids []int, err error) {
	dir := fmt.Sprintf("%s/%d/task", procRoot, pid)
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	tids, err := d.Readdirnames(-1)
	for _, tid := range tids {
		b, e := os.ReadFile(dir + "/" + tid + "/children")
		if e != nil {
			if starved(e) {
				err = e
			}
			continue // else the thread ended
		}
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
	}
	return pids, err
}

// readProc reads one process: its stat line for the name, the parent and
// the group, its cmdline for the arguments.
func readProc(pid int) (Proc, error) {
	st, err := readStat(pid)
	if err != nil {
		return Proc{}, err
	}
	return withArgs(st.Proc), nil
}

// withArgs returns p with the arguments of its cmdline.
func withArgs(p Proc) Proc {
	cmdline, err := os.ReadFile(fmt.Sprintf("%s/%d/cmdline", procRoot, p.Pid))
	if err == nil {
		p.Args = splitCmdline(cmdline)
	}
	return p
}

// procStat is what a stat line says of a process.
type procStat struct {
	Proc
	session int
	ended   bool // a zombie: it runs no more and waits for its parent
}

// readStat parses /proc/<pid>/stat: "pid (comm) state ppid pgrp ...". The
// name may hold spaces and parentheses, so it ends at the last ')'.
func readStat(pid int) (procStat, error) {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", procRoot, pid))
	if err != nil {
		return procStat{}, err
	}
	return parseStat(pid, string(b))
}

func parseStat(pid int, s string) (procStat, error) {
	open := strings.IndexByte(s, '(')
	end := strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return procStat{}, errors.New("platform: malformed stat of " + strconv.Itoa(pid))
	}
	fields := strings.Fields(s[end+1:])
	// fields[0] is the state, [1] the parent, [2] the process group, [3]
	// the session.
	if len(fields) < 4 {
		return procStat{}, errors.New("platform: short stat of " + strconv.Itoa(pid))
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgid, err2 := strconv.Atoi(fields[2])
	session, err3 := strconv.Atoi(fields[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return procStat{}, errors.New("platform: malformed stat of " + strconv.Itoa(pid))
	}
	return procStat{
		Proc:    Proc{Pid: pid, PPid: ppid, Pgid: pgid, Name: s[open+1 : end]},
		session: session,
		ended:   fields[0] == "Z" || fields[0] == "X",
	}, nil
}

// parseStartTime returns the start time of the stat line s of pid: field
// 22, starttime, in clock ticks since boot, the 20th after the name.
func parseStartTime(pid int, s string) (int64, error) {
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return 0, errors.New("platform: malformed stat of " + strconv.Itoa(pid))
	}
	fields := strings.Fields(s[end+1:])
	if len(fields) < 20 {
		return 0, errors.New("platform: short stat of " + strconv.Itoa(pid))
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, errors.New("platform: malformed stat of " + strconv.Itoa(pid))
	}
	return start, nil
}

func startTime(pid int) (int64, error) {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", procRoot, pid))
	if err != nil {
		return 0, err
	}
	return parseStartTime(pid, string(b))
}

// splitCmdline splits the NUL-separated arguments of /proc/<pid>/cmdline.
// A kernel thread has none.
func splitCmdline(b []byte) []string {
	b = bytes.TrimSuffix(b, []byte{0})
	if len(b) == 0 {
		return nil
	}
	parts := bytes.Split(b, []byte{0})
	args := make([]string, len(parts))
	for i, p := range parts {
		args[i] = string(p)
	}
	return args
}

// Cwd returns the working directory of a process, from /proc/<pid>/cwd.
func Cwd(pid int) (string, error) {
	return os.Readlink(fmt.Sprintf("%s/%d/cwd", procRoot, pid))
}

func running(pid int, start int64) (bool, error) {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", procRoot, pid))
	if err != nil {
		return false, err
	}
	at, err := parseStartTime(pid, string(b))
	if err != nil {
		return false, err
	}
	st, err := parseStat(pid, string(b))
	return err == nil && at == start && !st.ended, err
}

func parentOf(pid int) (int, error) {
	p, err := readStat(pid)
	if err != nil {
		return 0, err
	}
	return p.PPid, nil
}
