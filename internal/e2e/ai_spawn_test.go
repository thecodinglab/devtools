package e2e

// A conversation of devtools ai spawning another on the other harness
// (section 10 of docs/ai-plan.md, P3 Accept; section 2, "What works
// where"), in each of the three settings of that table: inside a devtools
// pane, outside devtools with a server on the machine, and with no
// server. In each the parent is the fake Claude of
// claude-spawn-parent.ndjson, which calls conversation_spawn and then
// conversation_wait through the devtools MCP server its host injected (the
// mcp directive of internal/ai/aitest), and the child the fake Codex of
// codex-spawn-child.ndjson, which answers the spawn's prompt with one
// sentence. The parent's scenario holds the wait's result to the child's
// final message itself: a wait that returned anything else fails the fake
// and ends it before it writes its own answer, so the parent's answer on
// screen and an empty fake log together say that the wait returned the
// child's turn's final message. Each test then checks where the child
// runs, that the parent's sidebar lists it, and that the child's record
// names the parent, depth 1 and origin spawn.
//
// The tests on Linux need a VM and are not run here.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/testkit"
	"devtools/internal/ui"
)

// The texts of claude-spawn-parent.ndjson and codex-spawn-child.ndjson.
const (
	spawnPrompt = "Ask Codex which indentation PEP 8 recommends, wait for it, and tell me its answer."
	spawnAnswer = "Four spaces per indentation level, as PEP 8 says."
	spawnFinal  = "Codex answered: " + spawnAnswer
	spawnTitle  = "PEP 8 indentation"
)

// spawnFakes makes m's claude the parent's fake and its codex the
// child's, both with cwd as the directory the conversations run in, and
// returns the path of their shared log. The child's host runs as the
// devtools at child: the link m.Bin(devtools) the parent was started by
// when the parent starts it headless, the file of the server's running
// image when the server launches it in a pane (it never runs the link,
// which a profile switch may point at another build). It also registers
// reapHeadlessHosts, before anything is spawned.
func spawnFakes(t *testing.T, m *Machine, cwd, child string) string {
	t.Helper()
	aiFake(t, m, harness.Claude, "claude-spawn-parent.ndjson", cwd)
	aiFakeRunBy(t, m, harness.Codex, "codex-spawn-child.ndjson", cwd, child)
	reapHeadlessHosts(t, m)
	return m.fakeDir("ai-fakes.log")
}

// hostReapWait is how long the headless hosts a test left have, after
// their SIGTERM, to end with their harnesses before both get SIGKILL.
const hostReapWait = 10 * time.Second

// reapHeadlessHosts registers the end of the headless hosts of m's
// conversations that still run when the test ends. A headless host leads
// a session of its own, outside the terminal and the server the test
// cleans up, and has no override of its idle time of 30 minutes, so a test
// that fails before it ends the host itself would leave the host and its
// harness running that long. Registered before the parent's terminal is
// opened and after the machine is made, the cleanup runs after the parent
// is stopped, so that nothing spawns another host meanwhile, and before the
// machine's server is stopped. A test that ends its hosts itself leaves
// none: a host left by a test that has not failed otherwise fails it, since
// it is a child that went headless where a pane was due.
func reapHeadlessHosts(t *testing.T, m *Machine) {
	t.Helper()
	t.Cleanup(func() {
		failed := t.Failed()
		for _, h := range endHeadlessHosts(t, m, hostReapWait) {
			msg := fmt.Sprintf("the headless host %d of %s (harness %d) still ran at the end of the test; ended", h.Pid, h.ID, h.HarnessPid)
			if failed {
				t.Log(msg)
			} else {
				t.Error(msg)
			}
		}
	})
}

// headlessHost is a process that runs devtools ai host <ID>, and the
// harness its run file names, 0 without one.
type headlessHost struct {
	Pid, HarnessPid int
	ID              string
}

// isHost reports whether p runs devtools ai host, and of which id.
func isHost(p platform.Proc) (string, bool) {
	if len(p.Args) == 4 && filepath.Base(p.Args[0]) == devtools && p.Args[1] == "ai" && p.Args[2] == "host" {
		return p.Args[3], true
	}
	return "", false
}

// machineHosts returns the headless hosts of m: the processes that run
// devtools ai host of an id that is m's, the name of a record in m's state
// directory or the id of a run file there. The ids are drawn at random for
// each conversation, so a host of another test or of the user never
// matches. Each run file is read to at most maxRunFile bytes.
func machineHosts(t *testing.T, m *Machine) []headlessHost {
	t.Helper()
	ids := map[string]bool{}
	if names, err := os.ReadDir(filepath.Join(m.StateDir, "ai", "conversations")); err == nil {
		for _, n := range names {
			if id, ok := strings.CutSuffix(n.Name(), ".json"); ok && id != "" {
				ids[id] = true
			}
		}
	}
	runs := map[int]aiRun{}
	runDir := filepath.Join(m.StateDir, "ai", "run")
	if names, err := os.ReadDir(runDir); err == nil {
		for _, n := range names {
			base, ok := strings.CutSuffix(n.Name(), ".json")
			pid, err := strconv.Atoi(base)
			if !ok || err != nil {
				continue
			}
			f, err := os.Open(filepath.Join(runDir, n.Name()))
			if err != nil {
				continue
			}
			b, err := io.ReadAll(io.LimitReader(f, maxRunFile))
			f.Close()
			var rf aiRun
			if err == nil && json.Unmarshal(b, &rf) == nil && rf.ID != "" {
				runs[pid] = rf
				ids[rf.ID] = true
			}
		}
	}
	procs, err := platform.Procs()
	if err != nil {
		t.Errorf("listing the processes for the headless hosts of %s: %v", m.Name, err)
		return nil
	}
	var out []headlessHost
	for _, p := range procs {
		if id, ok := isHost(p); ok && ids[id] {
			h := headlessHost{Pid: p.Pid, ID: id}
			if rf, ok := runs[p.Pid]; ok && rf.ID == id {
				h.HarnessPid = rf.HarnessPid
			}
			out = append(out, h)
		}
	}
	return out
}

// endHeadlessHosts ends the headless hosts of m as a user's SIGTERM does,
// which ends their harnesses with them, and returns them. What still runs
// after wait gets SIGKILL: a host, and a harness that is still a process
// of the name claude or codex, the pid not having passed to another
// process meanwhile.
func endHeadlessHosts(t *testing.T, m *Machine, wait time.Duration) []headlessHost {
	t.Helper()
	hosts := machineHosts(t, m)
	if len(hosts) == 0 {
		return nil
	}
	for _, h := range hosts {
		syscall.Kill(h.Pid, syscall.SIGTERM)
	}
	ended := func() bool {
		for _, h := range hosts {
			if !gone(h.Pid) || (h.HarnessPid > 0 && !gone(h.HarnessPid)) {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(wait); !ended() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	if ended() {
		return hosts
	}
	harnesses := map[int]bool{}
	if procs, err := platform.Procs(); err == nil {
		for _, p := range procs {
			if len(p.Args) > 0 && slices.Contains([]string{string(harness.Claude), string(harness.Codex)}, filepath.Base(p.Args[0])) {
				harnesses[p.Pid] = true
			}
		}
	}
	for _, h := range hosts {
		syscall.Kill(h.Pid, syscall.SIGKILL)
		if h.HarnessPid > 0 && harnesses[h.HarnessPid] {
			syscall.Kill(h.HarnessPid, syscall.SIGKILL)
		}
	}
	return hosts
}

// idleHost is the helper that stands for a headless host in the test of
// endHeadlessHosts: started as <dir>/devtools ai host <id> (the fake of the
// name devtools hands it over to the helper), it sleeps, as
// a host waits out its idle time, until a signal ends it, and for at most
// two minutes, so that one the test fails to end goes by itself.
const idleHost = "e2e-idle-host"

func init() {
	testkit.RegisterHelper(idleHost, func([]string) int {
		time.Sleep(2 * time.Minute)
		return 0
	})
}

func TestTheReaperEndsTheHeadlessHostsOfTheMachineAndNoOthers(t *testing.T) {
	m := newMachine(t, "desktop")
	tag := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	ours, foreign := "c-reap-ours-"+tag, "c-reap-foreign-"+tag
	records := filepath.Join(m.StateDir, "ai", "conversations")
	if err := os.MkdirAll(records, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(records, ours+".json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	_, env := testkit.HelperCommand(idleHost)
	start := func(id string) (int, chan struct{}) {
		p, err := os.StartProcess(self(), []string{filepath.Join(t.TempDir(), devtools), "ai", "host", id}, &os.ProcAttr{
			Env: append(os.Environ(), env...), Files: []*os.File{null, null, null},
			Sys: &syscall.SysProcAttr{Setsid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Waited for at once, so that an ended host is gone, not a
		// zombie of the test.
		done := make(chan struct{})
		go func() { p.Wait(); close(done) }()
		t.Cleanup(func() {
			p.Kill()
			<-done
		})
		return p.Pid, done
	}
	ourPid, ourDone := start(ours)
	foreignPid, _ := start(foreign)
	eventually(t, 10*time.Second, "both hosts run under their names", func() bool {
		return hostOf(t, ours) == ourPid && hostOf(t, foreign) == foreignPid
	})

	ended := endHeadlessHosts(t, m, 5*time.Second)
	if len(ended) != 1 || ended[0].Pid != ourPid || ended[0].ID != ours {
		t.Fatalf("the reaper ended %+v, want only the host %d of %s", ended, ourPid, ours)
	}
	select {
	case <-ourDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the machine's host still runs")
	}
	if gone(foreignPid) {
		t.Fatal("the reaper ended the host of a conversation that is not the machine's")
	}
}

// aiRecordJSON is what the tests read of the record of a conversation:
// <state>/ai/conversations/<id>.json.
type aiRecordJSON struct {
	ID         string `json:"id"`
	Cwd        string `json:"cwd"`
	Parent     string `json:"parent"`
	Depth      int    `json:"depth"`
	Title      string `json:"title"`
	Origin     string `json:"origin"`
	StatusLast string `json:"status_last"`
	Segments   []struct {
		Harness string `json:"harness"`
	} `json:"segments"`
}

// maxRecord bounds the read of a record, as the store's own reader does.
const maxRecord = 1 << 20

// aiRecords returns the records of m's conversations that can be read
// whole.
func aiRecords(t *testing.T, m *Machine) []aiRecordJSON {
	t.Helper()
	dir := filepath.Join(m.StateDir, "ai", "conversations")
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []aiRecordJSON
	for _, n := range names {
		if !strings.HasSuffix(n.Name(), ".json") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, n.Name()))
		if err != nil {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(f, maxRecord))
		f.Close()
		var r aiRecordJSON
		if err == nil && json.Unmarshal(b, &r) == nil && r.ID != "" {
			out = append(out, r)
		}
	}
	return out
}

// spawnedPair waits until m has the records of a parent and of the child
// it spawned, and returns both.
func spawnedPair(t *testing.T, m *Machine) (parent, child aiRecordJSON) {
	t.Helper()
	eventually(t, 15*time.Second, "the records of the parent and its child", func() bool {
		rs := aiRecords(t, m)
		parent, child = aiRecordJSON{}, aiRecordJSON{}
		for _, r := range rs {
			if r.Origin == "spawn" {
				child = r
			} else {
				parent = r
			}
		}
		return len(rs) == 2 && parent.ID != "" && child.ID != ""
	})
	return parent, child
}

// checkChildRecord checks that the child's record names the parent, depth
// 1, origin spawn, the harness codex, the spawn's title and the parent's
// directory.
func checkChildRecord(t *testing.T, parent, child aiRecordJSON) {
	t.Helper()
	if child.Parent != parent.ID || child.Depth != 1 || child.Origin != "spawn" || child.Title != spawnTitle ||
		len(child.Segments) != 1 || child.Segments[0].Harness != string(harness.Codex) || child.Cwd != parent.Cwd {
		t.Fatalf("the child's record %+v, want the parent %s, depth 1, origin spawn, codex, the title %q, the directory %s",
			child, parent.ID, spawnTitle, parent.Cwd)
	}
	if parent.Parent != "" || parent.Depth != 0 {
		t.Fatalf("the parent's record %+v has a parent", parent)
	}
}

// waitParentAnswered waits until the parent's view shows its answer, which
// its fake writes only after the wait returned the child's final message,
// and the parent is idle again; a fake that fails meanwhile fails the test
// at once.
func waitParentAnswered(t *testing.T, x *Term, log string) {
	t.Helper()
	waitUntil(t, x, 60*time.Second, "the parent's answer", func(rows []string) bool {
		noFakeFailure(t, log)
		return strings.Contains(strings.Join(rows, "\n"), spawnFinal)
	})
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))
}

// waitSidebarChild waits until the parent's sidebar lists the child: its
// title and its harness under the sidebar's title.
func waitSidebarChild(t *testing.T, x *Term) {
	t.Helper()
	waitUntil(t, x, 15*time.Second, "the parent's sidebar lists the child", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("children-title")) && strings.Contains(all, spawnTitle) &&
			strings.Contains(all, ui.AI("harness", string(harness.Codex)))
	})
}

// noFakeFailure fails the test at once on anything in the fakes' log.
func noFakeFailure(t *testing.T, log string) {
	t.Helper()
	if l := aitest.FakeLog(t, log); l != "" {
		t.Fatalf("a fake failed:\n%s", l)
	}
}

// aiAgents returns the agents of the kind ai in m's state.
func aiAgents(t *testing.T, m *Machine) []proto.Agent {
	t.Helper()
	var out []proto.Agent
	for _, a := range snapshot(t, m).Agents {
		if a.Kind == proto.AgentAI {
			out = append(out, a)
		}
	}
	return out
}

func TestAiSpawnsAChildOnTheOtherHarnessInADevtoolsPaneAndWaitsForItsAnswer(t *testing.T) {
	m := newMachine(t, "desktop")
	dir := project(t, m, "alpha")
	log := spawnFakes(t, m, realDir(t, dir), realDir(t, m.Bin(devtools)))
	m.Start()
	x := openSession(t, m, plain(m, 120, 36), "alpha")
	x.Type("devtools ai '" + spawnPrompt + "'\r")

	waitParentAnswered(t, x, log)
	parent, child := spawnedPair(t, m)
	checkChildRecord(t, parent, child)
	waitSidebarChild(t, x)

	// The child opened as a new tab of the worktree's session, and the
	// server sees its pane as an agent of the kind ai, idle once its
	// turn has ended, beside the parent's pane in the first tab.
	var agents []proto.Agent
	eventually(t, 15*time.Second, "the server sees both conversations as agents of the kind ai", func() bool {
		agents = aiAgents(t, m)
		return len(agents) == 2
	})
	s := snapshot(t, m)
	ss, ok := sessionOf(s, "alpha")
	if !ok || len(ss.Tabs) != 2 {
		t.Fatalf("the session of alpha has the tabs %v, want the parent's and the child's", ss.Tabs)
	}
	for _, a := range agents {
		if a.Session != ss.ID {
			t.Fatalf("the agent %+v is not in the session of alpha %s", a, ss.ID)
		}
	}
	if agents[0].Tab == agents[1].Tab || !slices.Contains(ss.Tabs, agents[0].Tab) || !slices.Contains(ss.Tabs, agents[1].Tab) {
		t.Fatalf("the agents %+v are not one in each tab of %v", agents, ss.Tabs)
	}
	eventually(t, 15*time.Second, "the child's agent is idle", func() bool {
		for _, a := range aiAgents(t, m) {
			if a.Tab == ss.Tabs[1] {
				return a.Status == proto.StatusIdle || a.Status == proto.StatusDone
			}
		}
		return false
	})
	noFakeFailure(t, log)
}

func TestAiSpawnsAChildOutsideDevtoolsWithAServerIntoADetachedSession(t *testing.T) {
	m := newMachine(t, "desktop")
	home := realDir(t, m.Home)
	log := spawnFakes(t, m, home, realDir(t, m.Bin(devtools)))
	m.Start()
	x := Attach(t, m, plain(m, 120, 36), "ai", spawnPrompt)

	waitParentAnswered(t, x, log)
	parent, child := spawnedPair(t, m)
	checkChildRecord(t, parent, child)
	waitSidebarChild(t, x)

	// The one-shot ai.launch opened a session of its own for the
	// directory, which no window shows, and the child's pane in it is the
	// server's only agent: the parent runs outside devtools.
	var agents []proto.Agent
	eventually(t, 15*time.Second, "the server sees the child as an agent of the kind ai", func() bool {
		agents = aiAgents(t, m)
		return len(agents) == 1
	})
	s := snapshot(t, m)
	var sess proto.Session
	for _, ss := range s.Sessions {
		if ss.ID == agents[0].Session {
			sess = ss
		}
	}
	if sess.ID == "" || len(sess.Tabs) != 1 || sess.Shown != 0 {
		t.Fatalf("the child's session %+v, want one tab that no window has shown", sess)
	}
	if d := realDir(t, sess.Dir); d != home {
		t.Fatalf("the child's session is of %s, want the parent's directory %s", d, home)
	}

	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
	noFakeFailure(t, log)
}

// hostOf returns the pid of the process of m that runs devtools ai host
// id, 0 when none does.
func hostOf(t *testing.T, id string) int {
	t.Helper()
	procs, err := platform.Procs()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if hid, ok := isHost(p); ok && hid == id {
			return p.Pid
		}
	}
	return 0
}

func TestAiSpawnsAChildWithoutAServerAsAHeadlessHost(t *testing.T) {
	m := newMachine(t, "desktop")
	home := realDir(t, m.Home)
	log := spawnFakes(t, m, home, m.Bin(devtools))
	x := Attach(t, m, plain(m, 120, 36), "ai", spawnPrompt)

	waitParentAnswered(t, x, log)
	parent, child := spawnedPair(t, m)
	checkChildRecord(t, parent, child)
	waitSidebarChild(t, x)
	if _, err := os.Stat(m.Socket()); err == nil {
		t.Fatal("a server runs: the spawn started one")
	}

	// The child runs as devtools ai host <id>, the leader of a session
	// of its own, its output on its log.
	host := hostOf(t, child.ID)
	if host == 0 {
		t.Fatalf("no process runs devtools ai host %s", child.ID)
	}
	if sid, err := unix.Getsid(host); err != nil || sid != host {
		t.Fatalf("the child's host %d is in the session %d (%v), want a session of its own", host, sid, err)
	}
	rf := runFile(t, m, host)
	if rf.ID != child.ID {
		t.Fatalf("the run file of the host %d names %s, want %s", host, rf.ID, child.ID)
	}
	childLog := filepath.Join(m.StateDir, "ai", "log", child.ID+".log")
	eventually(t, 10*time.Second, "the child host's log says it runs with no view", func() bool {
		f, err := os.Open(childLog)
		if err != nil {
			return false
		}
		defer f.Close()
		b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
		return strings.Contains(string(b), ui.AI("no-view", child.ID))
	})

	// devtools ai resume of the headless child attaches to its host: it
	// shows the child's turn, and no second host or harness starts.
	y := Attach(t, m, plain(m, 100, 30), "ai", "resume", child.ID)
	waitUntil(t, y, 15*time.Second, "the child's finished turn", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, spawnAnswer) && strings.Contains(all, viewStatus(proto.StatusIdle))
	})
	if got := runFile(t, m, host); got.HarnessPid != rf.HarnessPid {
		t.Fatalf("the child's harness is %d now, was %d", got.HarnessPid, rf.HarnessPid)
	}
	y.Key("ctrl+d")
	if code, out := y.Exit(); code != 0 || !strings.Contains(lines(out), ui.AI("goes-on", child.ID)) {
		t.Fatalf("devtools ai resume exited %d:\n%s", code, out)
	}
	if gone(host) || gone(rf.HarnessPid) {
		t.Fatal("leaving the attached view ended the child's host or its harness")
	}

	// The host has no environment override of its idle time of 30
	// minutes, so the test ends it: a SIGTERM ends the host, and its
	// harness with it.
	if err := syscall.Kill(host, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the child's host and its harness have ended", func() bool {
		return gone(host) && gone(rf.HarnessPid)
	})

	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
	noFakeFailure(t, log)
}

// The path of section 8 of the plan, "a spawn with no server that opens a
// headless child, viewed from the sidebar": the parent's fake Claude
// spawns a child on Codex and waits for its turn, and the child's fake,
// codex-spawn-child-asks.ndjson, runs as a headless host and asks a
// question before it answers. The question is answered from the parent's
// view: ctrl+t gives the sidebar the keys, enter opens the child in place
// over its endpoint, and the question card there takes the answer, which
// reaches the child's harness (its fake fails on any other). esc goes back
// to the parent, whose wait then returns the child's answer, and the
// child's host and harness go on.
func TestAiAnswersAHeadlessChildsQuestionFromTheParentsSidebar(t *testing.T) {
	m := newMachine(t, "desktop")
	home := realDir(t, m.Home)
	aiFake(t, m, harness.Claude, "claude-spawn-parent.ndjson", home)
	aiFakeRunBy(t, m, harness.Codex, "codex-spawn-child-asks.ndjson", home, m.Bin(devtools))
	reapHeadlessHosts(t, m)
	log := m.fakeDir("ai-fakes.log")
	x := Attach(t, m, plain(m, 120, 36), "ai", spawnPrompt)

	// The child waits on its question: the sidebar says it needs you.
	waitUntil(t, x, 30*time.Second, "the sidebar lists the child waiting on its question", func(rows []string) bool {
		noFakeFailure(t, log)
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("children-title")) && strings.Contains(all, spawnTitle) &&
			strings.Contains(all, ui.AgentWord("blocked"))
	})
	if _, err := os.Stat(m.Socket()); err == nil {
		t.Fatal("a server runs: the spawn started one")
	}
	parent, child := spawnedPair(t, m)
	checkChildRecord(t, parent, child)
	host := hostOf(t, child.ID)
	if host == 0 {
		t.Fatalf("no process runs devtools ai host %s", child.ID)
	}
	rf := runFile(t, m, host)

	// The sidebar opens the child in place, its question with it.
	x.Key("ctrl+t")
	waitText(t, x, 10*time.Second, ui.AI("hint-children-focused"))
	x.Key("enter")
	waitUntil(t, x, 15*time.Second, "the child shown in place with its question", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("hint-child")) && strings.Contains(all, "Tabs or spaces?")
	})
	if strings.Contains(strings.Join(x.Screen(), "\n"), spawnFinal) {
		t.Fatal("the parent answered before the child's question was")
	}
	x.Key("down")
	x.Key("enter")
	waitUntil(t, x, 15*time.Second, "the child's answer in its view", func(rows []string) bool {
		noFakeFailure(t, log)
		return strings.Contains(strings.Join(rows, "\n"), spawnAnswer)
	})

	// esc goes back to the parent, whose wait returns the child's answer.
	x.Key("escape")
	waitParentAnswered(t, x, log)
	if gone(host) || gone(rf.HarnessPid) {
		t.Fatal("going back to the parent ended the child's host or its harness")
	}
	if got := runFile(t, m, host); got.HarnessPid != rf.HarnessPid {
		t.Fatalf("the child's harness is %d now, was %d", got.HarnessPid, rf.HarnessPid)
	}

	// The host has no environment override of its idle time, so the test
	// ends it, and then the parent.
	if err := syscall.Kill(host, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the child's host and its harness have ended", func() bool {
		return gone(host) && gone(rf.HarnessPid)
	})
	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
	noFakeFailure(t, log)
}
