package server

import (
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
)

// group is a foreground process group of the fake table: the leader first,
// its pid the group's id.
func group(pgid int, names ...string) []platform.Proc {
	var out []platform.Proc
	for k, n := range names {
		out = append(out, platform.Proc{Pid: pgid + k, PPid: pgid + k - 1, Pgid: pgid, Name: n})
	}
	return out
}

func TestEditorIsTrueForAnyMatchingProcessOfTheForegroundGroup(t *testing.T) {
	for _, name := range []string{"nvim", "vim", "vimdiff", "view", "fzf", "lvim", "nvimdiff", "gvim", "vi"} {
		if !isEditor(group(10, name)) {
			t.Errorf("%s is not an editor", name)
		}
	}
	for _, name := range []string{"zsh", "claude", "nvimpager", "less", "git", "nvim-qt", ""} {
		if isEditor(group(10, name)) {
			t.Errorf("%s is an editor", name)
		}
	}
	if !isEditor(group(10, "git", "nvim")) {
		t.Error("git commit with nvim as its child is not an editor")
	}

	// Through the server: the pane's foreground group is git with nvim.
	ts := newTestServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	f := ts.pane(p)
	g := fakePidBase + 5000
	setProcs(t, append(group(g, "git", "nvim"), group(f.Info().Shell, "zsh")...)...)
	f.setFg(g)
	st := a.WaitState("the pane runs an editor", func(st proto.State) bool { return st.Panes[p].Editor })
	if x := st.Panes[p]; !x.Busy || x.Program != "git" {
		t.Fatalf("pane %+v; want busy, program git", x)
	}
	f.setFg(f.Info().Shell)
	st = a.WaitState("the shell is back", func(st proto.State) bool { return st.Panes[p].Program == "zsh" })
	if x := st.Panes[p]; x.Busy || x.Program != "zsh" {
		t.Fatalf("pane %+v; want not busy, program zsh", x)
	}
}

func TestEditorIsCurrentAtOnceAfterAForegroundGroupChange(t *testing.T) {
	ts := newTestServer(t) // ProcInterval 1 s
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	f := ts.pane(p)
	g := fakePidBase + 6000
	setProcs(t, group(g, "nvim")...)
	time.Sleep(250 * time.Millisecond) // the first reading of the new pane is done
	start := time.Now()
	f.setFg(g)
	a.WaitState("the pane runs an editor", func(st proto.State) bool { return st.Panes[p].Editor })
	// A scan and a delta; it does not wait for ProcInterval.
	if d := time.Since(start); d > 600*time.Millisecond {
		t.Fatalf("editor became true %v after the foreground group changed", d)
	}
}

func TestBusyIsTrueWhileAProgramOtherThanTheShellIsInTheForeground(t *testing.T) {
	ts := newTestServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	f := ts.pane(p)
	if st := ts.stateGet(c); st.Panes[0].Busy {
		t.Fatal("a pane whose shell is in the foreground is busy")
	}
	g := fakePidBase + 7000
	setProcs(t, group(g, "make")...)
	f.setFg(g)
	a.WaitState("busy", func(st proto.State) bool { return st.Panes[p].Busy })
	f.setFg(f.Info().Shell)
	a.WaitState("not busy", func(st proto.State) bool { return !st.Panes[p].Busy })

	// A pane nobody looks at is no different.
	other, _, q := ts.openDir(c, mkdir(t, ts.dir+"/other"))
	ts.display(other)
	h := ts.pane(q)
	h.setFg(g + 1)
	a.WaitState("the hidden pane is busy", func(st proto.State) bool { return st.Panes[q].Busy })
}

// quietScan is the ProcInterval of a server of these tests: short, so
// that a scan on a clock would show within a test.
const quietScan = 40 * time.Millisecond

func scanServer(t *testing.T) (ts *testServer, a *prototest.Client, p string, f *fakePane) {
	ts = newTestServer(t, func(o *Options) { o.ProcInterval = quietScan })
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a = ts.interactive()
	ts.view(a, s, 80, 24)
	return ts, a, p, ts.pane(p)
}

// noScans fails the test when a pane is scanned while nothing happens.
func noScans(t *testing.T, what string) {
	t.Helper()
	time.Sleep(4 * quietScan) // the last scan after the last event
	n := tableReads()
	time.Sleep(10 * quietScan)
	if n = tableReads() - n; n != 0 {
		t.Fatalf("%d scans while %s", n, what)
	}
}

func TestAPaneIsScannedOnlyWhenSomethingHappensInIt(t *testing.T) {
	_, a, p, f := scanServer(t)
	noScans(t, "only the shell ran")
	f.write(0, "$")
	noScans(t, "the shell had printed its prompt")

	g := fakePidBase + 8000
	setProcs(t, append(group(g, "cargo"), group(f.Info().Shell, "zsh")...)...)
	f.setFg(g)
	a.WaitState("busy", func(st proto.State) bool { return st.Panes[p].Program == "cargo" })
	noScans(t, "a program ran and wrote nothing")

	// Output that never stops is a scan per ProcInterval.
	from, start := tableReads(), time.Now()
	for time.Since(start) < 10*quietScan {
		f.write(0, time.Now().String())
		time.Sleep(time.Millisecond)
	}
	if n, most := tableReads()-from, int(time.Since(start)/quietScan)+1; n < 3 || n > most {
		t.Fatalf("%d scans while the program wrote for %v, want 3 to %d", n, time.Since(start), most)
	}
	noScans(t, "the program was quiet again")

	f.setFg(f.Info().Shell)
	a.WaitState("not busy", func(st proto.State) bool { return !st.Panes[p].Busy })
	noScans(t, "the program had ended")
	if pids := watchedPids(); len(pids) != 0 {
		t.Fatalf("the processes %v are still watched", pids)
	}
}

func TestAnEditorStartedInTheSameGroupIsSeenWhenItDraws(t *testing.T) {
	_, a, p, f := scanServer(t)
	g := fakePidBase + 8100
	setProcs(t, group(g, "git")...)
	f.setFg(g)
	a.WaitState("git runs", func(st proto.State) bool { return st.Panes[p].Program == "git" })
	noScans(t, "git was quiet")
	setProcs(t, group(g, "git", "nvim")...)
	f.write(0, "~")
	a.WaitState("its editor runs", func(st proto.State) bool { return st.Panes[p].Editor })

	// The editor ends and git writes nothing: the kernel says so.
	noScans(t, "the editor was quiet")
	setProcs(t, group(g, "git")...)
	a.WaitState("the editor ended", func(st proto.State) bool { return !st.Panes[p].Editor })
}

func TestAnAgentThatEndsSilentlyIsGone(t *testing.T) {
	ts, a, p, f := scanServer(t)
	g := fakePidBase + 8200
	setProcs(t, append(group(g, "claude"), group(f.Info().Shell, "zsh")...)...)
	f.setFg(g)
	agentOf := func(st proto.State) bool { _, ok := st.Agents[p]; return ok }
	a.WaitState("the agent runs", agentOf)
	noScans(t, "the agent was idle")

	// It is killed, and the shell takes the terminal back without a word.
	f.mu.Lock()
	f.info.Fg = f.info.Shell
	f.mu.Unlock()
	setProcs(t, group(f.Info().Shell, "zsh")...)
	a.WaitState("the agent is gone", func(st proto.State) bool { return !agentOf(st) && !st.Panes[p].Busy })
	noScans(t, "the agent had ended")
	ts.do(func(c *core) {})
}

func TestAProcessTheKernelCannotWatchIsLookedAtAgain(t *testing.T) {
	saved := watchExit
	t.Cleanup(func() { watchExit = saved })
	watchExit = func(int, func()) (func(), error) { return nil, platform.ErrUnsupported }
	_, a, p, f := scanServer(t)
	g := fakePidBase + 8300
	setProcs(t, group(g, "git", "nvim")...)
	f.setFg(g)
	a.WaitState("the editor runs", func(st proto.State) bool { return st.Panes[p].Editor })
	setProcs(t, group(g, "git")...)
	a.WaitState("the editor ended", func(st proto.State) bool { return !st.Panes[p].Editor })
}

func TestTheObserverGetsForegroundAndSeen(t *testing.T) {
	const interval = 50 * time.Millisecond
	ts := newTestServer(t, func(o *Options) { o.ProcInterval = interval })
	rec := &recordingObserver{}
	ts.do(func(c *core) { c.observer = rec })
	c := ts.oneshot()
	s, _, p := ts.open(c)
	var tn proto.TabNewResult
	ok(t, c, proto.TabNew{Session: s}).Msg.Decode(&tn) // the current tab: tn.Pane
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	testkit.Eventually(t, 5*time.Second, "the displayed pane is seen", func() bool { return rec.has("seen " + tn.Pane) })
	if rec.has("seen " + p) {
		t.Fatal("a pane of a tab that is not shown was seen")
	}
	f := ts.pane(tn.Pane)
	f.setTitle("claude")
	testkit.Eventually(t, 5*time.Second, "seen again with the title", func() bool { return rec.count("seen "+tn.Pane) == 2 })

	// Without a focused window nothing is seen.
	a.Send(proto.Focus{Focused: false})
	ts.sync(a)
	f.setTitle("claude 2")
	testkit.Eventually(t, 5*time.Second, "the title", func() bool { return rec.has("title " + tn.Pane + " claude 2") })
	if n := rec.count("seen " + tn.Pane); n != 2 {
		t.Fatalf("seen %d times; a title without a focused viewer is no sight", n)
	}
	a.Send(proto.Focus{Focused: true})
	testkit.Eventually(t, 5*time.Second, "seen when the window has the focus again", func() bool { return rec.count("seen "+tn.Pane) == 3 })

	// The foreground group reaches the observer, at most once per interval.
	g := fakePidBase + 9000
	setProcs(t, group(g, "claude", "node")...)
	start := time.Now()
	f.setFg(g)
	testkit.Eventually(t, 5*time.Second, "Foreground", func() bool { return rec.has("foreground " + tn.Pane) })
	for time.Since(start) < 10*interval {
		f.write(0, time.Now().String())
		time.Sleep(time.Millisecond)
	}
	n := rec.count("foreground " + tn.Pane)
	if limit := int(time.Since(start)/interval) + 1; n > limit {
		t.Fatalf("Foreground %d times in %v, at most %d", n, time.Since(start), limit)
	}
	if n < 3 {
		t.Fatalf("Foreground only %d times while the program wrote", n)
	}
}

// A program that starts without a word, after its shell waited without one,
// tells nobody. The window's request to close the pane finds it.
func TestAPaneThatIsBusyUnnoticedIsNotClosedBeforeTheWindowAsked(t *testing.T) {
	ts, a, p, f := scanServer(t)
	c := ts.oneshot()
	noScans(t, "only the shell ran")
	g := fakePidBase + 8400
	setProcs(t, group(g, "sleep")...)
	f.mu.Lock()
	f.info.Fg = g
	f.mu.Unlock()
	refusedWith(t, c, proto.PaneClose{Pane: p, Idle: true}, proto.CodeBusy)
	a.WaitState("the pane is busy", func(st proto.State) bool { return st.Panes[p].Busy })
	// Another window that did not know it either has not asked its user.
	refusedWith(t, ts.oneshot(), proto.PaneClose{Pane: p, Idle: true}, proto.CodeBusy)
	ok(t, c, proto.PaneClose{Pane: p})
}

func TestAnAgentThatAShellWithoutJobControlStartsIsSeen(t *testing.T) {
	_, a, p, f := scanServer(t)
	sh := f.Info().Shell
	setProcs(t, group(sh, "zsh")...)
	f.write(0, "$")
	noScans(t, "the shell waited at its prompt")
	setProcs(t, group(sh, "zsh", "claude")...)
	f.write(0, "Claude Code")
	a.WaitState("the agent runs", func(st proto.State) bool { _, ok := st.Agents[p]; return ok })
}

// The editor runs in the shell's own group, so the pane is not busy.
func TestAnEditorOfAShellWithoutJobControlEnds(t *testing.T) {
	_, a, p, f := scanServer(t)
	sh := f.Info().Shell
	setProcs(t, group(sh, "sh", "vim")...)
	f.write(0, "~")
	a.WaitState("the editor runs", func(st proto.State) bool { return st.Panes[p].Editor })
	noScans(t, "the editor was quiet")
	setProcs(t, group(sh, "sh")...)
	a.WaitState("the editor ended", func(st proto.State) bool { return !st.Panes[p].Editor })
}

func TestAScanThatFailsIsMadeAgain(t *testing.T) {
	ts, a, p, f := scanServer(t)
	g := fakePidBase + 8500
	setProcs(t, append(group(g, "claude"), group(f.Info().Shell, "zsh")...)...)
	f.setFg(g)
	agentOf := func(st proto.State) bool { _, ok := st.Agents[p]; return ok }
	a.WaitState("the agent runs", agentOf)
	noScans(t, "the agent was idle")

	var broken atomic.Bool
	var failed atomic.Int32
	broken.Store(true)
	ts.do(func(c *core) {
		read := c.procs
		c.procs = func(root, pgid int) ([]platform.Proc, error) {
			if broken.Load() {
				failed.Add(1)
				return nil, syscall.EMFILE
			}
			return read(root, pgid)
		}
	})
	f.mu.Lock()
	f.info.Fg = f.info.Shell
	f.mu.Unlock()
	setProcs(t, group(f.Info().Shell, "zsh")...)
	testkit.Eventually(t, 5*time.Second, "a scan that failed", func() bool { return failed.Load() > 0 })
	broken.Store(false)
	a.WaitState("the agent is gone", func(st proto.State) bool { return !agentOf(st) })
	noScans(t, "the agent had ended")
}

func TestAGroupThatIsNotWatchedWholeIsLookedAtAgain(t *testing.T) {
	_, a, p, f := scanServer(t)
	g := fakePidBase + 8600
	names := make([]string, maxExitWatches+1)
	for i := range names {
		names[i] = "node"
	}
	names[maxExitWatches] = "nvim" // the one no watch is left for
	setProcs(t, group(g, names...)...)
	f.setFg(g)
	a.WaitState("the editor runs", func(st proto.State) bool { return st.Panes[p].Editor })
	setProcs(t, group(g, names[:maxExitWatches]...)...)
	a.WaitState("the editor ended", func(st proto.State) bool { return !st.Panes[p].Editor })
}

func TestTheWatchesOfAPaneEndWithTheLoop(t *testing.T) {
	ts, a, p, f := scanServer(t)
	g := fakePidBase + 8700
	setProcs(t, group(g, "make", "cc")[1:]...) // its leader has ended
	f.setFg(g)
	a.WaitState("busy", func(st proto.State) bool { return st.Panes[p].Busy })
	testkit.Eventually(t, 5*time.Second, "a group without its leader is watched", func() bool {
		return slices.Equal(watchedPids(), []int{g + 1})
	})
	ts.s.abandon() // another server took the pane over; the program runs on
	ts.s.ln.Close()
	testkit.Eventually(t, 5*time.Second, "no process is watched", func() bool { return len(watchedPids()) == 0 })
}
