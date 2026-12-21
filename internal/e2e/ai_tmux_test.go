package e2e

// A conversation of devtools ai inside tmux spawning another (section 2 of
// docs/ai-plan.md, "Launchers"): the parent runs in a pane of a private
// real tmux server (tmux.go), started detached, with no client and no
// window of the desktop, and the test reads and types into its pane
// through tmux. The fakes and scenarios are those of ai_spawn_test.go: the
// parent's fake Claude calls conversation_spawn for a child on Codex and
// conversation_wait for its turn, and writes its answer only once the wait
// returned the child's final message. The child runs headless, a subagent
// of the parent, as it does outside tmux: no window or pane opens for it.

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

// The session of the parent's pane and its size.
const (
	parentSession      = "parent"
	tmuxCols, tmuxRows = 120, 36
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

// startTmuxParent makes a machine whose tmux is the private server's and
// starts `devtools ai <spawnPrompt>` in the one pane of that server's
// session parentSession, with the fakes of spawnFakes. Its cleanups end
// the parent first, then every other host of the machine and every program
// of a pane, before the tmux server is killed, whose hangup would
// otherwise leave them running headless (reapTmuxHosts).
func startTmuxParent(t *testing.T) tmuxParent {
	t.Helper()
	m := newMachine(t, "desktop")
	tm := newTmuxServer(t, m)
	home := realDir(t, m.Home)
	log := spawnFakes(t, m, home)
	reapTmuxHosts(t, m, tm)
	tm.InstallTmux()
	p := tmuxParent{m: m, tm: tm, home: home, log: log}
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

// panes returns the ids of the panes of every session of the server.
func (p tmuxParent) panes(t *testing.T) []string {
	t.Helper()
	return strings.Fields(p.tm.Must("list-panes", "-a", "-F", "#{pane_id}"))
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
// the test ends: devtools ai in a pane of tm, or a host that went headless
// when its window closed, neither of which reapHeadlessHosts finds by its
// argv. Registered after tm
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
// has written its run file yet, and every process that a run file of m names with its own start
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

// aiListed is what the test reads of `devtools ai list --json`.
type aiListed struct {
	Conversations []struct {
		Ref    string `json:"ref"`
		Live   bool   `json:"live"`
		Status string `json:"status"`
	} `json:"conversations"`
}

func TestAiInsideTmuxSpawnsItsChildHeadlessAndOpensNoWindow(t *testing.T) {
	p := startTmuxParent(t)
	p.waitAnswered(t)
	parent, child := spawnedPair(t, p.m)
	checkChildRecord(t, parent, child)
	p.waitSidebarChild(t)

	// The child runs as devtools ai host <id>, and the parent's pane is the
	// only one of the tmux server.
	host := hostOf(t, child.ID)
	if host == 0 {
		t.Fatalf("no process runs devtools ai host %s", child.ID)
	}
	rf := runFile(t, p.m, host)
	if panes := p.panes(t); !slices.Equal(panes, []string{p.pane}) {
		t.Fatalf("the tmux server has the panes %q, want only the parent's %s", panes, p.pane)
	}
	for _, c := range p.m.TmuxLog() {
		for _, opening := range []string{"new-window", "split-window", "new-session"} {
			if slices.Contains(c, opening) {
				t.Fatalf("the spawn ran tmux with %q", c)
			}
		}
	}
	if _, err := os.Stat(p.m.Socket()); err == nil {
		t.Fatal("a devtools server runs: the spawn started one")
	}

	// devtools ai list --live lists the child, though no terminal shows it.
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

	endChild(t, host, rf.HarnessPid)
	p.quit(t)
	noFakeFailure(t, p.log)
}

// paneHost is the helper that stands for a host in a tmux pane in the
// tests of endTmuxHosts. It ignores SIGHUP, as a host whose window closes
// goes on headless, so that only a signal of the reaper ends it, and it
// ends on SIGTERM, before which it runs its arguments as a command, if
// any, within tmuxLimit: a program that opens a window as it ends.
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
