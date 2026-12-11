package e2e

// A conversation of devtools ai inside tmux spawning another (P6a-2 of
// docs/ai-plan.md; section 2, "Launchers", item 2): the parent runs in a
// pane of a private real tmux server (tmux.go), started detached, with no
// client and no window of the desktop, and the test reads and types into
// its pane through tmux. The fakes and scenarios are those of
// ai_spawn_test.go: the parent's fake Claude calls conversation_spawn for
// a child on Codex and conversation_wait for its turn, and writes its
// answer only once the wait returned the child's final message. Here the
// spawn's expect also holds the spawn's result to the launcher that opened
// the child and its pane, so a parent's answer on screen with an empty
// fake log says that result too.
//
// Inside tmux 3.8 the child opens as a new window of the parent's session,
// running `<devtools> ai resume <id>`, and the window, not the headless
// launcher, is its host's terminal: closing it leaves the host running
// headless, and devtools ai resume attaches to it. A tmux older than 3.2
// cannot launch, and the spawn goes headless before it writes anything.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/testkit"
	"devtools/internal/ui"
)

// spawnExpect is the expect of the spawn's directive in
// claude-spawn-parent.ndjson, which startTmuxParent extends with the launcher
// and the pane the spawn must report.
const spawnExpect = `"expect":{"ref":{"source":"devtools"},"harness":"codex","depth":1}`

// The session of the parent's pane and its size, and the pane the child's
// window gets: the parent's pane is the first of its server, %0, and tmux
// numbers the panes of a server in the order they open.
const (
	parentSession        = "parent"
	tmuxCols, tmuxRows   = 120, 36
	tmuxChildFirstPaneID = "%1"
)

// tmuxParent is a parent conversation running in a pane of a private tmux
// server.
type tmuxParent struct {
	m    *Machine
	tm   *tmuxServer
	home string // the directory both conversations run in, symlinks resolved
	log  string // the fakes' log
	pane string // the parent's pane
}

// startTmuxParent makes a machine whose tmux is the private server's,
// reporting version when it is not empty, and starts `devtools ai
// <spawnPrompt>` in the one pane of that server's session parentSession,
// with the fake Claude of claude-spawn-parent.ndjson and the fake Codex of
// codex-spawn-child.ndjson. With launched the spawn must report the
// launcher tmux and the pane tmuxChildFirstPaneID, and the child's host
// runs as the file of the running image, which the tmux backend starts;
// without, the launcher headless and no pane, and the child runs as the
// link of the bin directory the parent was started as. Its cleanups end
// the parent first, then every other host of the machine and every program
// of a pane, before the tmux server is killed, whose hangup would
// otherwise leave them running headless (reapTmuxHosts).
func startTmuxParent(t *testing.T, version string, launched bool) tmuxParent {
	t.Helper()
	m := newMachine(t, "desktop")
	tm := newTmuxServer(t, m)
	home := realDir(t, m.Home)
	child, launcher, pane := m.Bin(devtools), "headless", ""
	if launched {
		child, launcher, pane = realDir(t, m.Bin(devtools)), "tmux", tmuxChildFirstPaneID
	}
	scenario := aiFake(t, m, harness.Claude, "claude-spawn-parent.ndjson", home)
	writeScenario(t, scenario, "claude-spawn-parent.ndjson", home, m.Bin(devtools), spawnExpect,
		strings.TrimSuffix(spawnExpect, "}")+fmt.Sprintf(`,"launcher":%q,"pane":%q}`, launcher, pane))
	aiFakeRunBy(t, m, harness.Codex, "codex-spawn-child.ndjson", home, child)
	reapHeadlessHosts(t, m)
	reapTmuxHosts(t, m, tm)
	tm.InstallTmux(version)
	p := tmuxParent{m: m, tm: tm, home: home, log: m.fakeDir("ai-fakes.log")}
	p.pane = tm.Start(parentSession, home, tmuxCols, tmuxRows, m.Bin(devtools), "ai", spawnPrompt)
	return p
}

// waitAnswered is waitParentAnswered for the parent's pane.
func (p tmuxParent) waitAnswered(t *testing.T) {
	t.Helper()
	p.tm.WaitPane(p.pane, 60*time.Second, "the parent's answer", func(rows []string) bool {
		noFakeFailure(t, p.log)
		return strings.Contains(strings.Join(rows, "\n"), spawnFinal)
	})
	p.tm.WaitPane(p.pane, 15*time.Second, "the parent is idle", func(rows []string) bool {
		return strings.Contains(strings.Join(rows, "\n"), viewStatus(proto.StatusIdle))
	})
}

// waitSidebarChild is waitSidebarChild for the parent's pane.
func (p tmuxParent) waitSidebarChild(t *testing.T) {
	t.Helper()
	p.tm.WaitPane(p.pane, 15*time.Second, "the parent's sidebar lists the child", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("children-title")) && strings.Contains(all, spawnTitle) &&
			strings.Contains(all, ui.AI("harness", string(harness.Codex)))
	})
}

// quit ends the parent with ctrl+d and fails the test unless it exits 0.
func (p tmuxParent) quit(t *testing.T) {
	t.Helper()
	p.tm.Keys(p.pane, "C-d")
	if code := p.tm.PaneExit(p.pane, 15*time.Second); code != 0 {
		t.Fatalf("devtools ai exited %d in its tmux pane:\n%s", code, strings.Join(p.tm.Capture(p.pane), "\n"))
	}
}

// tmuxPane is one pane of the server as list-panes describes it.
type tmuxPane struct {
	ID           string
	Pid          int
	Window       string
	WindowActive bool
}

// panes returns the panes of the session parentSession.
func (p tmuxParent) panes(t *testing.T) []tmuxPane {
	t.Helper()
	out := p.tm.Must("list-panes", "-s", "-t", "="+parentSession, "-F", "#{pane_id} #{pane_pid} #{window_id} #{window_active}")
	var panes []tmuxPane
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) != 4 {
			t.Fatalf("list-panes printed %q", l)
		}
		pid, err := strconv.Atoi(f[1])
		if err != nil {
			t.Fatalf("list-panes printed %q", l)
		}
		panes = append(panes, tmuxPane{ID: f[0], Pid: pid, Window: f[2], WindowActive: f[3] == "1"})
	}
	return panes
}

// childPane waits for the session to have the parent's pane and the child's,
// each the one pane of a window of its own, the parent's window still the
// active one, and returns the child's.
func (p tmuxParent) childPane(t *testing.T) tmuxPane {
	t.Helper()
	var panes []tmuxPane
	eventually(t, 15*time.Second, "the session has the parent's window and the child's", func() bool {
		panes = p.panes(t)
		return len(panes) == 2
	})
	parent, child := panes[0], panes[1]
	if child.ID == p.pane {
		parent, child = child, parent
	}
	if parent.ID != p.pane || child.ID != tmuxChildFirstPaneID || parent.Window == child.Window {
		t.Fatalf("the panes of the session %s are %+v, want the parent's %s and the child's %s in windows of their own",
			parentSession, panes, p.pane, tmuxChildFirstPaneID)
	}
	if !parent.WindowActive || child.WindowActive {
		t.Fatalf("the panes %+v: the child's window took the focus from the parent's", panes)
	}
	return child
}

// argsOf returns the argument list of the process pid, nil when there is
// none.
func argsOf(t *testing.T, pid int) []string {
	t.Helper()
	procs, err := platform.Procs()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.Pid == pid {
			return p.Args
		}
	}
	return nil
}

// ownedProc names one process: a pid and its start time
// (platform.StartTime), which the pid alone does not once the system hands
// it out again. The cleanups of the tmux tests signal a process only
// through it, so a host or a harness that ended, its pid since taken by
// another program, gets no signal; between the check of the start time and
// the signal passes only the time of one system call. The zero value names
// no process.
type ownedProc struct {
	Pid   int
	Start int64
}

// ownProc returns the process pid as it is now; ok is false when no
// process has the pid.
func ownProc(pid int) (ownedProc, bool) {
	if pid <= 0 {
		return ownedProc{}, false
	}
	start, err := platform.StartTime(pid)
	return ownedProc{Pid: pid, Start: start}, err == nil
}

// alive reports whether the process still runs as the same process; a
// zombie counts until its parent waits for it.
func (p ownedProc) alive() bool {
	if p.Pid <= 0 {
		return false
	}
	start, err := platform.StartTime(p.Pid)
	return err == nil && start == p.Start
}

// signal sends sig to the process while it is still the same one.
func (p ownedProc) signal(sig syscall.Signal) {
	if p.alive() {
		syscall.Kill(p.Pid, sig)
	}
}

// tmuxHost is a host that the cleanup of a tmux test ended: Host, the
// program of a live pane of the private server or a process whose run file
// names it with its start time, and ID and Harness, what that run file
// says, "" and the zero ownedProc without one or before the harness ran.
type tmuxHost struct {
	Host    ownedProc
	ID      string
	Harness ownedProc
}

// reapTmuxHosts registers the end of the hosts of m that still run when
// the test ends: devtools ai in a pane of tm, devtools ai resume in a
// launched window, or a host that went headless when its window closed,
// none of which reapHeadlessHosts finds by its argv. Registered after tm
// is made, it runs before tm is killed, whose hangup would leave the hosts
// in its panes running headless. A test that has not failed otherwise
// fails when it left one: it ends its hosts itself.
func reapTmuxHosts(t *testing.T, m *Machine, tm *tmuxServer) {
	t.Helper()
	t.Cleanup(func() {
		for _, h := range endTmuxHosts(t, m, tm, hostReapWait) {
			msg := fmt.Sprintf("the host %d of %q (harness %d) still ran at the end of the test; ended", h.Host.Pid, h.ID, h.Harness.Pid)
			if t.Failed() {
				t.Log(msg)
			} else {
				t.Error(msg)
			}
		}
	})
}

// endTmuxHosts ends the hosts of m and of tm's panes as a user's SIGTERM
// does, which ends their harnesses with them, and returns them. The
// program of the pane tm.Start opened, the conversation that spawns, ends
// first, within wait, so that no window opens after the panes are listed.
// Then every program of a live pane of tm gets SIGTERM, whether or not it
// has written its run file yet (a child still taking its spawn's spec has
// not), and every process that a run file of m names with its own start
// time, a host whose window closed already. What still runs after wait,
// the hosts and the harnesses that their run files name with a start time,
// read again then for a host that wrote its file late, gets SIGKILL. A run
// file left by a killed host, whose pid another process has now, names
// another start time, and that process is not signalled.
func endTmuxHosts(t *testing.T, m *Machine, tm *tmuxServer, wait time.Duration) []tmuxHost {
	t.Helper()
	var hosts []tmuxHost
	taken := map[int]bool{}
	take := func(p ownedProc) {
		if !taken[p.Pid] {
			taken[p.Pid] = true
			hosts = append(hosts, tmuxHost{Host: p})
			p.signal(syscall.SIGTERM)
		}
	}
	if p, ok := ownProc(tm.FirstPanePid()); ok {
		take(p)
		learnHarnesses(m, hosts)
		awaitHostsEnded(hosts, wait)
	}
	for _, pid := range tm.LivePanePids() {
		if p, ok := ownProc(pid); ok {
			take(p)
		}
	}
	for _, pid := range hostPids(t, m) {
		rf, err := readRunFile(m, pid)
		if p, ok := ownProc(pid); ok && err == nil && rf.HostStart != 0 && rf.HostStart == p.Start {
			take(p)
		}
	}
	learnHarnesses(m, hosts)
	awaitHostsEnded(hosts, wait)
	learnHarnesses(m, hosts)
	for _, h := range hosts {
		h.Host.signal(syscall.SIGKILL)
		h.Harness.signal(syscall.SIGKILL)
	}
	return hosts
}

// learnHarnesses fills in the conversation and the harness of each host
// that has none yet from its run file, when the file is still there and
// names the host with its start time. A harness counts only with the start
// time the file gives it.
func learnHarnesses(m *Machine, hosts []tmuxHost) {
	for i := range hosts {
		h := &hosts[i]
		if h.ID != "" && h.Harness.Pid != 0 {
			continue
		}
		rf, err := readRunFile(m, h.Host.Pid)
		if err != nil || rf.HostStart == 0 || rf.HostStart != h.Host.Start {
			continue
		}
		h.ID = rf.ID
		if rf.HarnessPid > 0 && rf.HarnessStart != 0 {
			h.Harness = ownedProc{Pid: rf.HarnessPid, Start: rf.HarnessStart}
		}
	}
}

// awaitHostsEnded waits up to wait until no host and no harness of hosts
// runs any more.
func awaitHostsEnded(hosts []tmuxHost, wait time.Duration) {
	ended := func() bool {
		for _, h := range hosts {
			if h.Host.alive() || h.Harness.alive() {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(wait); !ended() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
}

// readRunFile reads the run file of the host pid once, to at most
// maxRunFile bytes.
func readRunFile(m *Machine, pid int) (aiRun, error) {
	f, err := os.Open(filepath.Join(m.StateDir, "ai", "run", strconv.Itoa(pid)+".json"))
	if err != nil {
		return aiRun{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRunFile))
	if err != nil {
		return aiRun{}, err
	}
	var rf aiRun
	return rf, json.Unmarshal(b, &rf)
}

// endChild ends the child's host with SIGTERM, as a user would, and waits
// for it and its harness to be gone.
func endChild(t *testing.T, host, harnessPid int) {
	t.Helper()
	if err := syscall.Kill(host, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the child's host and its harness have ended", func() bool {
		return gone(host) && gone(harnessPid)
	})
}

// spawnedIntoTmux runs the parent to its answer and checks the child that
// it spawned into a new window of its session: the records, the window
// running `<devtools> ai resume <id>` of the file of the running image, the child's answer in that window and its row in the parent's
// sidebar, and no headless host. It returns the child's record, its pane,
// whose program is its host, and its run file.
func spawnedIntoTmux(t *testing.T, p tmuxParent) (aiRecordJSON, tmuxPane, aiRun) {
	t.Helper()
	exe := realDir(t, p.m.Bin(devtools))
	p.waitAnswered(t)
	parent, child := spawnedPair(t, p.m)
	checkChildRecord(t, parent, child)
	pane := p.childPane(t)
	if args := argsOf(t, pane.Pid); !slices.Equal(args, []string{exe, "ai", "resume", child.ID}) {
		t.Fatalf("the child's tmux pane runs %q, want %q", args, []string{exe, "ai", "resume", child.ID})
	}
	rf := runFile(t, p.m, pane.Pid)
	if rf.ID != child.ID {
		t.Fatalf("the run file of the child's host %d names %s, want %s", pane.Pid, rf.ID, child.ID)
	}
	p.tm.WaitPane(pane.ID, 15*time.Second, "the child's answer in its window", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, spawnAnswer) && strings.Contains(all, viewStatus(proto.StatusIdle))
	})
	p.waitSidebarChild(t)
	if h := hostOf(t, child.ID); h != 0 {
		t.Fatalf("the child also runs as the headless host %d", h)
	}
	return child, pane, rf
}

func TestAiInsideTmuxSpawnsAChildIntoANewTmuxWindowAndWaitsForItsAnswer(t *testing.T) {
	p := startTmuxParent(t, "", true)
	_, pane, rf := spawnedIntoTmux(t, p)
	if _, err := os.Stat(p.m.Socket()); err == nil {
		t.Fatal("a devtools server runs: the spawn started one")
	}

	// The test ends the child, whose host has no override of its idle
	// time; its window closes with it. Then the parent quits.
	endChild(t, pane.Pid, rf.HarnessPid)
	eventually(t, 10*time.Second, "the child's window has closed", func() bool { return len(p.panes(t)) == 1 })
	p.quit(t)
	noFakeFailure(t, p.log)
}

// aiListed is what the test reads of `devtools ai list --json`.
type aiListed struct {
	Conversations []struct {
		Ref    string `json:"ref"`
		Live   bool   `json:"live"`
		Status string `json:"status"`
	} `json:"conversations"`
}

func TestAClosedTmuxWindowLeavesItsChildHeadlessAndResumeAttaches(t *testing.T) {
	p := startTmuxParent(t, "", true)
	child, pane, rf := spawnedIntoTmux(t, p)

	// Closing the child's window hangs up its host, which runs in no
	// devtools pane and so goes on headless, logging, with its harness:
	// the run file stays and names the same harness.
	p.tm.Must("kill-window", "-t", pane.ID)
	eventually(t, 10*time.Second, "the child's window has closed", func() bool { return len(p.panes(t)) == 1 })
	childLog := filepath.Join(p.m.StateDir, "ai", "log", child.ID+".log")
	eventually(t, 10*time.Second, "the log of the child's headless host", func() bool {
		_, err := os.Stat(childLog)
		return err == nil
	})
	if gone(pane.Pid) || gone(rf.HarnessPid) {
		t.Fatal("closing the child's window ended its host or its harness")
	}
	if got := runFile(t, p.m, pane.Pid); got.ID != child.ID || got.HarnessPid != rf.HarnessPid {
		t.Fatalf("after the window closed the run file says %+v, before %+v", got, rf)
	}

	// devtools ai list --live lists it as live.
	r := p.m.RunWith(RunOptions{Dir: p.home}, "ai", "list", "--live", "--json", "--scope", "all")
	var doc aiListed
	if err := json.Unmarshal([]byte(r.Stdout), &doc); r.Exit != 0 || err != nil {
		t.Fatalf("devtools ai list --live --json exited %d (%v):\n%s\n%s", r.Exit, err, r.Stdout, r.Stderr)
	}
	listed := false
	for _, c := range doc.Conversations {
		if c.Ref == "devtools:"+child.ID {
			listed = c.Live
		}
	}
	if !listed {
		t.Fatalf("devtools ai list --live --json does not list the child %s as live:\n%s", child.ID, r.Stdout)
	}

	// devtools ai resume attaches to the headless host: it shows the
	// child's finished turn, and no second host or harness starts.
	y := Attach(t, p.m, plain(p.m, 100, 30), "ai", "resume", child.ID)
	waitUntil(t, y, 15*time.Second, "the child's finished turn", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, spawnAnswer) && strings.Contains(all, viewStatus(proto.StatusIdle))
	})
	if got := runFile(t, p.m, pane.Pid); got.HarnessPid != rf.HarnessPid {
		t.Fatalf("the child's harness is %d now, was %d", got.HarnessPid, rf.HarnessPid)
	}
	if pids := hostPids(t, p.m); len(pids) != 2 || !slices.Contains(pids, pane.Pid) || !slices.Contains(pids, p.tm.PanePid(p.pane)) {
		t.Fatalf("the hosts with a run file are %v, want the parent's and the child's %d", pids, pane.Pid)
	}
	y.Key("ctrl+d")
	if code, out := y.Exit(); code != 0 || !strings.Contains(lines(out), ui.AI("goes-on", child.ID)) {
		t.Fatalf("devtools ai resume exited %d:\n%s", code, out)
	}
	if gone(pane.Pid) || gone(rf.HarnessPid) {
		t.Fatal("leaving the attached view ended the child's host or its harness")
	}

	endChild(t, pane.Pid, rf.HarnessPid)
	p.quit(t)
	noFakeFailure(t, p.log)
}

func TestAiInsideAnOldTmuxSpawnsItsChildHeadless(t *testing.T) {
	p := startTmuxParent(t, "2.9", false)
	p.waitAnswered(t)
	parent, child := spawnedPair(t, p.m)
	checkChildRecord(t, parent, child)
	p.waitSidebarChild(t)

	// The child runs headless: devtools ai host <id>, the leader of a
	// session of its own, and the parent's window is the session's only
	// one.
	host := hostOf(t, child.ID)
	if host == 0 {
		t.Fatalf("no process runs devtools ai host %s", child.ID)
	}
	rf := runFile(t, p.m, host)
	if panes := p.panes(t); len(panes) != 1 || panes[0].ID != p.pane {
		t.Fatalf("the session %s has the panes %+v, want only the parent's %s", parentSession, panes, p.pane)
	}

	// The spawn asked the old tmux its version, refused it, and ran no
	// tmux command that opens a window, a pane or a session.
	calls := p.m.TmuxLog()
	if !slices.ContainsFunc(calls, func(c []string) bool { return slices.Equal(c, []string{"-V"}) }) {
		t.Fatalf("the spawn did not ask tmux its version; tmux ran with %q", calls)
	}
	for _, c := range calls {
		for _, opening := range []string{"new-window", "split-window", "new-session"} {
			if slices.Contains(c, opening) {
				t.Fatalf("an old tmux ran %q", c)
			}
		}
	}

	endChild(t, host, rf.HarnessPid)
	p.quit(t)
	noFakeFailure(t, p.log)
}

// paneHost is the helper that stands for a host in a tmux pane in the
// tests of endTmuxHosts. It ignores SIGHUP, as a host whose window closes
// goes on headless, so that only a signal of the reaper ends it, and it
// ends on SIGTERM, before which it runs its arguments as a command, if
// any, within tmuxLimit: a parent that opens a child's window as it ends.
// It runs for at most two minutes, so that one the test fails to end goes
// by itself.
const paneHost = "e2e-pane-host"

func init() {
	testkit.RegisterHelper(paneHost, func(args []string) int {
		signal.Ignore(syscall.SIGHUP)
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		select {
		case <-term:
			if len(args) > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), tmuxLimit)
				defer cancel()
				if err := exec.CommandContext(ctx, args[0], args[1:]...).Run(); err != nil {
					fmt.Fprintf(os.Stderr, "%s: %v\n", paneHost, err)
					return 1
				}
			}
		case <-time.After(2 * time.Minute):
		}
		return 0
	})
}

func TestTheTmuxReaperEndsThePanesProgramsWithoutRunFilesAndTheWindowTheFirstOpensAsItEnds(t *testing.T) {
	m := newMachine(t, "desktop")
	tm := newTmuxServer(t, m)
	argv, env := testkit.HelperCommand(paneHost)
	host := append([]string{"/usr/bin/env", env[0]}, argv...)
	opens := append(append(append([]string{tm.real}, tm.args()...), "new-window", "-d", "-t", "="+parentSession, "--"), host...)
	tm.Start(parentSession, m.Home, tmuxCols, tmuxRows, append(slices.Clone(host), opens...)...)
	tm.Must(append([]string{"new-window", "-d", "-t", "=" + parentSession, "--"}, host...)...)
	var before []int
	eventually(t, 10*time.Second, "both panes run their helper", func() bool {
		before = tm.LivePanePids()
		return len(before) == 2
	})
	first := tm.FirstPanePid()

	ended := endTmuxHosts(t, m, tm, 5*time.Second)
	if len(ended) != 3 || ended[0].Host.Pid != first {
		t.Fatalf("the reaper ended %+v, want the first pane's program %d first, then the panes %v and the window it opened", ended, first, before)
	}
	for _, h := range ended {
		if h.Host.alive() {
			t.Fatalf("the pane's program %d still runs", h.Host.Pid)
		}
	}
	if live := tm.LivePanePids(); len(live) != 0 {
		t.Fatalf("programs still run in the panes %v", live)
	}
}

func TestTheTmuxReaperEndsTheHostsItOwnsAndNoProcessThatAStaleRunFileNames(t *testing.T) {
	m := newMachine(t, "desktop")
	tm := newTmuxServer(t, m)
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	_, env := testkit.HelperCommand(idleHost)
	start := func(id string) (ownedProc, chan struct{}) {
		p, err := os.StartProcess(self(), []string{filepath.Join(t.TempDir(), devtools), "ai", "resume", id}, &os.ProcAttr{
			Env: append(os.Environ(), env...), Files: []*os.File{null, null, null},
			Sys: &syscall.SysProcAttr{Setsid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Waited for at once, so that an ended process is gone, not a
		// zombie of the test.
		done := make(chan struct{})
		go func() { p.Wait(); close(done) }()
		t.Cleanup(func() {
			p.Kill()
			<-done
		})
		o, ok := ownProc(p.Pid)
		if !ok {
			t.Fatalf("the helper %d has no start time", p.Pid)
		}
		return o, done
	}
	runDir := filepath.Join(m.StateDir, "ai", "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeRun := func(pid int, rf aiRun) {
		b, err := json.Marshal(rf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, strconv.Itoa(pid)+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A host and its harness, both as their run file names them.
	owned, ownedDone := start("c-owned")
	harnessOf, harnessDone := start("c-owned-harness")
	writeRun(owned.Pid, aiRun{ID: "c-owned", HostStart: owned.Start, HarnessPid: harnessOf.Pid, HarnessStart: harnessOf.Start})
	// A host whose run file gives its harness another start time: the
	// harness's pid passed to another process.
	second, secondDone := start("c-second")
	reused, _ := start("c-reused")
	writeRun(second.Pid, aiRun{ID: "c-second", HostStart: second.Start, HarnessPid: reused.Pid, HarnessStart: reused.Start - 1})
	// A run file a killed host left, whose pid went to another devtools ai.
	stale, _ := start("c-stale")
	staleHarness, _ := start("c-stale-harness")
	writeRun(stale.Pid, aiRun{ID: "c-stale", HostStart: stale.Start - 1, HarnessPid: staleHarness.Pid, HarnessStart: staleHarness.Start})

	ended := endTmuxHosts(t, m, tm, time.Second)
	want := []tmuxHost{{Host: owned, ID: "c-owned", Harness: harnessOf}, {Host: second, ID: "c-second", Harness: ownedProc{Pid: reused.Pid, Start: reused.Start - 1}}}
	slices.SortFunc(ended, func(a, b tmuxHost) int { return strings.Compare(a.ID, b.ID) })
	if !slices.Equal(ended, want) {
		t.Fatalf("the reaper ended %+v, want %+v", ended, want)
	}
	for what, done := range map[string]chan struct{}{"the host": ownedDone, "its harness": harnessDone, "the second host": secondDone} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still runs", what)
		}
	}
	for what, p := range map[string]ownedProc{
		"the process with the pid of the second host's harness": reused,
		"the process with the pid of a stale run file":          stale,
		"the harness of a stale run file":                       staleHarness,
	} {
		if !p.alive() {
			t.Fatalf("the reaper ended %s", what)
		}
	}
}

func TestAPrivateTmuxServerSkipsItsTestWhenPTYsAreSwitchedOff(t *testing.T) {
	m := newMachine(t, "desktop")
	reached := false
	t.Run("no PTY", func(t *testing.T) {
		t.Setenv(testkit.NoPTY, "1")
		newTmuxServer(t, m)
		reached = true
	})
	if reached {
		t.Fatalf("newTmuxServer went on with %s=1, where a test may start no tmux", testkit.NoPTY)
	}
}
