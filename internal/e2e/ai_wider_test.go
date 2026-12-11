package e2e

// The wider tools of devtools ai end to end (section 7 of docs/ai-plan.md,
// "Wider tools"; section 10, P5), with no devtools server, so that every
// spawned conversation runs as a headless host. The parents are fake
// Claudes whose scenarios call the tools through the devtools MCP server
// their host injected (the mcp directive of internal/ai/aitest), and hold
// each result to what the scenario expects: a result that differs, a call
// that fails where it should not, or one that succeeds where it must be
// refused, fails the fake into its log, which the tests read. The children
// are fake Codexes.
//
// The first test covers a child in a new worktree: conversation_spawn with
// worktree and notify, conversation_send with steer, conversation_wait on
// the turn the send returned, worktrees_list, worktree_diff against
// uncommitted and last_turn, and the note of a child's turn that ends
// while its parent is idle. The child's first turn ends while the parent
// waits for it, in a turn of its own, so the note of that turn finds the
// parent busy and is dropped. The note goes from a goroutine of the
// child's host that nothing waits for, so the parent's turn stays open
// (the await directive of its scenario) until the child's log says the
// parent refused it as busy: a note held up past the end of that turn
// would find the parent idle and be queued, and the parent's scenario
// would fail on it as a line it does not expect. The second turn is sent
// from a view of the child once the parent is idle, so that its note
// comes at a moment the test knows rather than after a pause.
//
// The second test covers conversation_interrupt of a child's running
// turn, and the refusal of conversation_send and conversation_interrupt
// for a conversation that another parent spawned.
//
// Inside a devtools pane and outside one with a server, a spawn into a
// worktree opens the child as a tab of that worktree's session; that
// placement is covered by the launcher test of internal/ai/tools
// (TestASpawnIntoANewWorktreeCreatesItAndRunsTheChildThere) and is not run
// here. The tests on Linux need a VM and are not run here either.

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
	"devtools/internal/proto"
	"devtools/internal/ui"
)

// The texts of claude-wider-parent.ndjson and codex-wider-child.ndjson.
const (
	widerPrompt      = "Have Codex add the indentation rule to the README of beta on a new branch, then show me what it changed."
	widerFinal       = "Codex changed README.md on indent-rule: indent with four spaces, never with tabs."
	widerChildFinal  = "README.md now says to indent with four spaces, never with tabs."
	widerAsk         = "Is the change committed?"
	widerChildAnswer = "No, README.md is changed but not committed."
	widerNoteAnswer  = "Codex has finished: README.md is changed but not committed."
	widerTitle       = "README indentation"
	widerProject     = "beta"
	widerBranch      = "indent-rule"
	widerReadme      = "# beta\n"
	widerReadmeAfter = "# beta\n\nIndent with four spaces, never with tabs.\n"
	widerSpawnTurn   = "00000000-0000-4000-8000-000000000002"
	widerGoOn        = ".child-note-refused" // the file the parent's turn awaits, in its directory
)

// The texts of claude-wider-interrupt.ndjson, and the placeholder of the
// other parent's child that the test writes the child's id over.
const (
	interruptPrompt       = "Start Codex counting slowly, stop it, then try to stop the other conversation as well."
	interruptFinal        = "Stopped the count; the other conversation is not mine to reach."
	otherChildPlaceholder = "the-other-parents-child"
)

// gitIdentity is the identity of the commits the tests make: the machine's
// HOME has no git config.
var gitIdentity = []string{"-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid"}

// gitIn runs git of m in dir and fails the test when it fails.
func gitIn(t *testing.T, m *Machine, dir string, args ...string) {
	t.Helper()
	if r := m.RunBin("git", RunOptions{Dir: dir}, append(gitIdentity, args...)...); r.Exit != 0 {
		t.Fatalf("git %s in %s: %s", strings.Join(args, " "), dir, r.Stderr)
	}
}

// bareProject makes ~/dev/<name> of m a project of the bare layout, as
// devtools clone makes one: <name>/.bare, a bare clone of a repository of
// one commit on main that holds README.md (widerReadme), and the worktree
// <name>/main. ~/dev is the root the tools scan when the config names
// none. It returns the project's directory.
func bareProject(t *testing.T, m *Machine, name string) string {
	t.Helper()
	m.LinkTool("git")
	src := filepath.Join(m.Root(), "src-"+name)
	proj := filepath.Join(m.Home, "dev", name)
	for _, d := range []string{src, proj} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, m, src, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte(widerReadme), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, m, src, "add", "README.md")
	gitIn(t, m, src, "commit", "-q", "-m", "README")
	gitIn(t, m, proj, "clone", "-q", "--bare", src, ".bare")
	gitIn(t, m, proj, "--git-dir", ".bare", "worktree", "add", "-q", filepath.Join(proj, "main"), "main")
	return proj
}

// widerRecord is what the tests of this file read of a record, beyond
// aiRecordJSON: whether it notes its turns to its parent, its last turn
// and the base of that turn's worktree.
type widerRecord struct {
	ID           string `json:"id"`
	Cwd          string `json:"cwd"`
	Parent       string `json:"parent"`
	NotifyParent bool   `json:"notify_parent"`
	LastTurn     *struct {
		Ref    string `json:"ref"`
		Status string `json:"status"`
		Final  string `json:"final"`
	} `json:"last_turn"`
	TurnBase *struct {
		Ref  string `json:"ref"`
		Tree string `json:"tree"`
		Dir  string `json:"dir"`
		Top  string `json:"top"`
	} `json:"turn_base"`
}

// readWiderRecord reads the record of the conversation id of m, bounded as
// the store's own reader is.
func readWiderRecord(t *testing.T, m *Machine, id string) widerRecord {
	t.Helper()
	f, err := os.Open(filepath.Join(m.StateDir, "ai", "conversations", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRecord))
	if err != nil {
		t.Fatal(err)
	}
	var r widerRecord
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("the record of %s: %v", id, err)
	}
	return r
}

// endHost ends a headless host with SIGTERM, as a user would, and waits
// until it and its harness have gone.
func endHost(t *testing.T, host, harnessPid int) {
	t.Helper()
	if err := syscall.Kill(host, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the host and its harness have ended", func() bool {
		return gone(host) && gone(harnessPid)
	})
}

func TestAParentSendsToItsChildInANewWorktreeWaitsForThatTurnAndIsNotified(t *testing.T) {
	m := newMachine(t, "desktop")
	home := realDir(t, m.Home)
	// The child's directory is the worktree as the tools name it, under
	// the root of the config, which is HOME's, its links not resolved.
	worktree := filepath.Join(bareProject(t, m, widerProject), widerBranch)
	aiFake(t, m, harness.Claude, "claude-wider-parent.ndjson", home)
	aiFakeRunBy(t, m, harness.Codex, "codex-wider-child.ndjson", worktree, m.Bin(devtools))
	reapHeadlessHosts(t, m)
	log := m.fakeDir("ai-fakes.log")
	x := Attach(t, m, plain(m, 120, 36), "ai", widerPrompt)

	// The note of the child's first turn, which ended while the parent
	// waited for it, finds the parent busy: its turn goes on until the
	// test lets it, once the child's log says so.
	parent, child := spawnedPair(t, m)
	childLog := filepath.Join(m.StateDir, "ai", "log", child.ID+".log")
	refused := `did not queue the note of the turn "` + widerSpawnTurn + `": ` + wire.NotifyBusy
	eventually(t, 60*time.Second, "the child's log says the busy parent refused its first note", func() bool {
		noFakeFailure(t, log)
		f, err := os.Open(childLog)
		if err != nil {
			return false
		}
		defer f.Close()
		b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
		return strings.Contains(string(b), refused)
	})
	if err := os.WriteFile(filepath.Join(parent.Cwd, widerGoOn), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// The parent's answer comes only after every result its scenario
	// expects: the spawn into the new worktree, the steer's turn, the wait
	// that returned that turn's final message, the worktrees and both
	// diffs with the child's change.
	waitUntil(t, x, 60*time.Second, "the parent's answer", func(rows []string) bool {
		noFakeFailure(t, log)
		return strings.Contains(strings.Join(rows, "\n"), widerFinal)
	})
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))
	if _, err := os.Stat(m.Socket()); err == nil {
		t.Fatal("a server runs: the spawn started one")
	}

	// The child runs in the new worktree, on its new branch, where it
	// changed README.md; its record notes its turns to the parent and
	// holds the base of its turn.
	rec := readWiderRecord(t, m, child.ID)
	if rec.Parent != parent.ID || !rec.NotifyParent || realDir(t, rec.Cwd) != realDir(t, worktree) || child.Title != widerTitle {
		t.Fatalf("the child's record %+v (%q), want the parent %s, notify, the directory %s and the title %q",
			rec, child.Title, parent.ID, worktree, widerTitle)
	}
	if rec.TurnBase == nil || rec.TurnBase.Tree == "" || rec.TurnBase.Top == "" ||
		realDir(t, rec.TurnBase.Top) != realDir(t, worktree) || rec.LastTurn == nil || rec.LastTurn.Final != widerChildFinal {
		t.Fatalf("the child's record has the turn base %+v and the last turn %+v", rec.TurnBase, rec.LastTurn)
	}
	if r := m.RunBin("git", RunOptions{Dir: worktree}, "branch", "--show-current"); r.Exit != 0 || strings.TrimSpace(r.Stdout) != widerBranch {
		t.Fatalf("the child's worktree is on %q (%s), want %s", r.Stdout, r.Stderr, widerBranch)
	}
	if b, err := os.ReadFile(filepath.Join(worktree, "README.md")); err != nil || string(b) != widerReadmeAfter {
		t.Fatalf("the child's README.md holds %q (%v)", b, err)
	}
	host := hostOf(t, child.ID)
	if host == 0 {
		t.Fatalf("no process runs devtools ai host %s", child.ID)
	}
	rf := runFile(t, m, host)

	// With the parent idle, the child finishes a second turn: a message
	// sent from a view of the child, attached to its headless host.
	y := Attach(t, m, plain(m, 100, 30), "ai", "resume", child.ID)
	waitText(t, y, 15*time.Second, viewStatus(proto.StatusIdle))
	send(t, y, widerAsk)
	waitUntil(t, y, 30*time.Second, "the child's second answer", func(rows []string) bool {
		noFakeFailure(t, log)
		all := strings.Join(rows, "\n")
		return strings.Contains(all, widerChildAnswer) && strings.Contains(all, viewStatus(proto.StatusIdle))
	})
	y.Key("ctrl+d")
	if code, out := y.Exit(); code != 0 {
		t.Fatalf("devtools ai resume exited %d:\n%s", code, out)
	}

	// The idle parent got the note of that turn, word for word as its
	// scenario expects it, shown under the label of a note, and answered
	// it.
	waitUntil(t, x, 30*time.Second, "the note in the parent and its answer", func(rows []string) bool {
		noFakeFailure(t, log)
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("note-from-devtools")) && strings.Contains(all, widerNoteAnswer)
	})
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))

	endHost(t, host, rf.HarnessPid)
	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
	noFakeFailure(t, log)
}

func TestAParentInterruptsItsChildAndCannotReachAnotherParentsChild(t *testing.T) {
	m := newMachine(t, "desktop")
	home := realDir(t, m.Home)
	claudeScenario := aiFake(t, m, harness.Claude, "claude-spawn-parent.ndjson", home)
	codexScenario := aiFakeRunBy(t, m, harness.Codex, "codex-spawn-child.ndjson", home, m.Bin(devtools))
	reapHeadlessHosts(t, m)
	log := m.fakeDir("ai-fakes.log")

	// The other parent spawns its child, which answers and stays, idle.
	other := Attach(t, m, plain(m, 120, 36), "ai", spawnPrompt)
	waitParentAnswered(t, other, log)
	otherParent, otherChild := spawnedPair(t, m)
	otherHost := hostOf(t, otherChild.ID)
	if otherHost == 0 {
		t.Fatalf("no process runs devtools ai host %s", otherChild.ID)
	}
	otherRun := runFile(t, m, otherHost)

	// The parent spawns its own child, whose turn runs until the parent
	// interrupts it, and then tries to reach the other parent's child: its
	// scenario holds the interrupted turn to the wait's result and both
	// calls to the other child to a refusal.
	writeScenario(t, claudeScenario, "claude-wider-interrupt.ndjson", home, m.Bin(devtools), otherChildPlaceholder, otherChild.ID)
	writeScenario(t, codexScenario, "codex-wider-long.ndjson", home, m.Bin(devtools))
	x := Attach(t, m, plain(m, 120, 36), "ai", interruptPrompt)
	waitUntil(t, x, 60*time.Second, "the parent's answer", func(rows []string) bool {
		noFakeFailure(t, log)
		return strings.Contains(strings.Join(rows, "\n"), interruptFinal)
	})
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))

	// The parent's child ended its turn interrupted, and goes on idle.
	var child aiRecordJSON
	for _, r := range aiRecords(t, m) {
		if r.Origin == "spawn" && r.ID != otherChild.ID {
			child = r
		}
	}
	if child.ID == "" || child.Parent == "" || child.Parent == otherParent.ID {
		t.Fatalf("the parent's child %+v, want a child of a parent other than %s", child, otherParent.ID)
	}
	if rec := readWiderRecord(t, m, child.ID); rec.LastTurn == nil || rec.LastTurn.Status != string(harness.TurnInterrupted) {
		t.Fatalf("the child's last turn %+v, want it interrupted", rec.LastTurn)
	}
	host := hostOf(t, child.ID)
	if host == 0 {
		t.Fatalf("no process runs devtools ai host %s", child.ID)
	}
	rf := runFile(t, m, host)

	// The other parent's child got nothing: its turn is the one it
	// answered, and its harness the one it started with. Its fake fails
	// on any line it does not expect, a message or an interrupt alike.
	if rec := readWiderRecord(t, m, otherChild.ID); rec.LastTurn == nil || rec.LastTurn.Status != string(harness.TurnOK) || rec.LastTurn.Final != spawnAnswer {
		t.Fatalf("the other parent's child's last turn %+v, want its own answer", rec.LastTurn)
	}
	if got := runFile(t, m, otherHost); got.HarnessPid != otherRun.HarnessPid || gone(otherRun.HarnessPid) {
		t.Fatalf("the other parent's child's harness is %d now, was %d", got.HarnessPid, otherRun.HarnessPid)
	}

	endHost(t, host, rf.HarnessPid)
	endHost(t, otherHost, otherRun.HarnessPid)
	for _, v := range []*Term{x, other} {
		v.Key("ctrl+d")
		if code, out := v.Exit(); code != 0 {
			t.Fatalf("devtools ai exited %d:\n%s", code, out)
		}
	}
	noFakeFailure(t, log)
}
