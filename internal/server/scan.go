package server

import (
	"regexp"
	"slices"
	"time"

	"devtools/internal/pane"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// The process scan (3.2.1): what runs in the foreground of each pane. It is
// read when something says that it may have changed, and never on a clock:
//
//   - the pane's foreground process group is another one (Pane.Info; the
//     pane looks at it after output and after Recheck). A pane is busy while
//     that group is not its shell's.
//   - a program in the foreground wrote something (pane.Output): a script
//     may have started an agent, or an agent its editor, in the same group,
//     and both draw.
//   - a process of the group ended, which the kernel says
//     (platform.WatchExit). The group's leader is watched, and in a pane
//     that is an agent or an editor, or that the observer watches, every
//     process of the group, and so it is in a group that has no leader any
//     more.
//
// What says nothing at all is a shell that starts a program which writes
// nothing after having waited in silence itself: the pane says so when
// something else happens in it, and paneClose looks for itself.
//
// So a pane whose program does nothing costs nothing. A scan reads the
// processes of one pane's group (platform.ProcGroup) on a goroutine of its
// own, at once for a new foreground group and otherwise at most once per
// ProcInterval, the last one after the last event. It sets the pane's
// program (the group leader's name) and editor (some process of the group is
// vim, neovim or fzf), and hands the group to the observer, at most once per
// ProcInterval; a scan that comes too early for that, or an observer that
// asks for the group again, has one more scan follow, and so has one that
// failed or whose processes the kernel does not all watch.

// maxExitWatches bounds the processes of one pane whose end is watched.
const maxExitWatches = 64

// paneScan is the scan of one pane object. It belongs to the loop.
type paneScan struct {
	fg       int       // the foreground group last read
	at       time.Time // when the last scan started
	observed time.Time // when the scan started whose group the observer last got
	due      time.Time // when the next scan is to start; zero: none is
	running  bool
	again    bool           // one more after the one that runs
	failed   bool           // the last one could not read the processes
	exits    map[int]func() // the watches of the ends of processes, by pid
}

// watchExit is platform.WatchExit; the tests of the core replace it before
// they start a server.
var watchExit = platform.WatchExit

// editorName is the expression herdr-navigate uses without its tmux
// alternative (3.2.1): view, vim, nvim, lvim, vimx, vimdiff, nvimdiff, fzf, a
// leading g included.
var editorName = regexp.MustCompile(`^g?(view|l?n?vim?x?|fzf)(diff)?$`)

// isEditor reports whether a process of the group runs an editor.
func isEditor(group []platform.Proc) bool {
	for _, p := range group {
		if editorName.MatchString(p.Name) {
			return true
		}
	}
	return false
}

// leaderOf returns the name of the leader of the process group pgid, ""
// when it is not in group.
func leaderOf(group []platform.Proc, pgid int) string {
	for _, p := range group {
		if p.Pid == pgid {
			return p.Name
		}
	}
	return ""
}

// startScan begins the scans of a new pane object: its foreground group is
// read soon, on the loop, and once more after its first output, when a
// shell that is started through a wrapper runs under its own name.
func (c *core) startScan(id string, ref paneRef) {
	c.forgetScan(id)
	st := &paneScan{exits: map[int]func(){}}
	c.scans[id] = st
	ref.p.NotifyOutput()
	c.s.postSoon(func(c *core) {
		if c.scans[id] == st {
			c.foreground(id, ref, ref.p.Info())
		}
	})
}

// forgetScan ends the scans of a pane.
func (c *core) forgetScan(id string) {
	st := c.scans[id]
	if st == nil {
		return
	}
	for _, stop := range st.exits {
		stop()
	}
	delete(c.scans, id)
}

// endScans ends the scans of every pane, as the loop ends: a program that
// another server took over runs on, and would keep its watches.
func (c *core) endScans() {
	for id := range c.scans {
		c.forgetScan(id)
	}
}

// foreground takes a pane's foreground group from info: a change sets busy
// at once (a structural change, 4.2.2) and starts a scan at once.
func (c *core) foreground(id string, ref paneRef, info pane.Info) {
	st := c.scans[id]
	if st == nil || info.State != proto.PaneRunning || info.Fg <= 0 || st.fg == info.Fg {
		return
	}
	st.fg = info.Fg
	busy := info.Fg != info.Shell
	c.apply(c.model.SetPane(id, func(p *proto.Pane) {
		p.Busy = busy
		if !busy {
			p.Editor = false
		}
	}), true)
	c.scanAt(id, st, time.Now())
}

// scanSoon scans a pane in which something happened: at once, or once
// ProcInterval has passed since the last scan.
func (c *core) scanSoon(id string) {
	if st := c.scans[id]; st != nil {
		c.scanAt(id, st, st.at.Add(c.s.o.ProcInterval))
	}
}

// scanAt has a scan of a pane start at the time at, unless one starts
// before.
func (c *core) scanAt(id string, st *paneScan, at time.Time) {
	if !st.due.IsZero() && !at.Before(st.due) {
		return
	}
	st.due = at
	wait := time.Until(at)
	if wait <= 0 {
		c.scan(id, st)
		return
	}
	c.after(wait, func(c *core) {
		if c.scans[id] == st && st.due.Equal(at) {
			c.scan(id, st)
		}
	})
}

// scan reads the foreground group of a pane, or notes that it is to be read
// once more after the scan that runs.
func (c *core) scan(id string, st *paneScan) {
	st.due = time.Time{}
	if st.running {
		st.again = true
		return
	}
	ref, ok := c.panes[id]
	if !ok {
		return
	}
	info := ref.p.Info()
	if info.State != proto.PaneRunning || info.Fg <= 0 {
		return
	}
	st.running, st.at = true, time.Now()
	// Before the read, so what is written after it is told. A shell too: one
	// without job control runs its programs in its own group.
	ref.p.NotifyOutput()
	read, s := c.procs, c.s
	go func() {
		group, err := read(info.Pid, info.Fg)
		s.postSoon(func(c *core) {
			if c.scans[id] == st {
				c.scanned(id, ref, st, info.Fg, group, err)
			}
		})
	}()
}

// scanned applies a scan to its pane: program, editor and busy from the
// group pgid, which was the foreground group as the scan started, and the
// group to the observer.
func (c *core) scanned(id string, ref paneRef, st *paneScan, pgid int, group []platform.Proc, err error) {
	st.running = false
	if st.again {
		st.again = false
		c.scanAt(id, st, time.Now())
	}
	info := ref.p.Info()
	if info.State != proto.PaneRunning || info.Fg <= 0 {
		return
	}
	if info.Fg != pgid {
		c.foreground(id, ref, info) // the pane runs something else by now
		return
	}
	next := st.at.Add(c.s.o.ProcInterval)
	if err != nil {
		if !st.failed {
			c.s.log.Warn("reading the processes of a pane failed", "pane", id, "err", err)
		}
		st.failed = true
		c.scanAt(id, st, next) // what asked for this scan does not ask again
		return
	}
	st.failed = false
	st.fg = pgid
	c.fellBack(id, info, group)
	leader, busy, editor := leaderOf(group, pgid), pgid != info.Shell, isEditor(group)
	c.apply(c.model.SetPane(id, func(p *proto.Pane) {
		if leader != "" {
			p.Program = leader
		}
		p.Busy, p.Editor = busy, editor
	}), false)
	// An empty group is handed over only for an agent or a pane the
	// observer watches: its scans without the agent, or Neovim, end it,
	// also when its group can no longer be read.
	if c.observer != nil && (len(group) > 0 || c.observed(id)) {
		if early := st.observed.Add(c.s.o.ProcInterval); st.at.Before(early) {
			c.scanAt(id, st, early)
		} else {
			st.observed = st.at
			if c.observer.Foreground(c, id, group) {
				c.scanAt(id, st, next)
			}
		}
	}
	observed := c.observed(id)
	if !busy && !observed && !editor {
		group = nil // the pane itself waits for its shell
	}
	if !c.watchExits(id, ref, st, group, editor || observed) {
		c.scanAt(id, st, next) // the kernel does not tell of every end here
	}
}

// observed reports whether a pane is an agent, or the observer watches it.
func (c *core) observed(id string) bool {
	_, agent := c.known.Agents[id]
	return agent || c.observer != nil && c.observer.Watching(c, id)
}

// watchExits watches the ends of the processes of group, in place of those
// watched before: all of them, or only the leader's when there is one. It
// reports whether each is watched: maxExitWatches or the kernel can leave
// some out.
func (c *core) watchExits(id string, ref paneRef, st *paneScan, group []platform.Proc, all bool) bool {
	all = all || !slices.ContainsFunc(group, func(p platform.Proc) bool { return p.Pid == p.Pgid })
	want, ok := map[int]bool{}, true
	for _, p := range group {
		switch {
		case !all && p.Pid != p.Pgid:
		case len(want) == maxExitWatches:
			ok = false
		default:
			want[p.Pid] = true
		}
	}
	for pid, stop := range st.exits {
		if !want[pid] {
			stop()
			delete(st.exits, pid)
		}
	}
	for pid := range want {
		if st.exits[pid] != nil {
			continue
		}
		s := c.s
		stop, err := watchExit(pid, func() {
			s.postSoon(func(c *core) {
				if c.scans[id] != st {
					return
				}
				delete(st.exits, pid)
				// The shell takes the terminal back, or gives it to
				// the next job, a moment after the end.
				ref.p.Recheck()
				c.scanSoon(id)
			})
		})
		if err != nil {
			ok = false
			continue
		}
		st.exits[pid] = stop
	}
	return ok
}
