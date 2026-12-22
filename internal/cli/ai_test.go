package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	aiconv "devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
	"devtools/internal/ai/index"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
	"devtools/internal/ai/tui"
	"devtools/internal/ai/wire"
	"devtools/internal/backend"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/remote"
	"devtools/internal/session"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
)

// aiState points devtools ai at a state directory of the test's, short
// enough for the sockets of its run directory, and returns it.
func aiState(t *testing.T) store.Dir {
	t.Helper()
	d := store.At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(store.EnvState, d.Root())
	return d
}

// aiTerminalPTY makes a pty the terminal of the command.
func aiTerminalPTY(t *testing.T) {
	t.Helper()
	_, slave := testkit.OpenPTY(t, 80, 24)
	savedIn, savedOut := terminalIn, terminalOut
	terminalIn, terminalOut = slave, slave
	t.Cleanup(func() { terminalIn, terminalOut = savedIn, savedOut })
}

func TestAiResumeRefusesAnInvalidId(t *testing.T) {
	d := aiState(t)
	for _, id := range []string{"not-an-id", "../../etc/passwd", "0B1E5A8C-3F1D-4C2E-9A7B-1C2D3E4F5A6B"} {
		r := runCommand("ai", "resume", id)
		if r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("not-an-id", id) || r.stdout != "" {
			t.Errorf("ai resume %q = %d, stdout %q, stderr %q", id, r.code, r.stdout, r.stderr)
		}
	}
	// It refuses before it looks for a terminal or a conversation: nothing
	// was written to the state directory.
	if entries, _ := filepath.Glob(filepath.Join(d.Conversations(), "*")); len(entries) != 0 {
		t.Fatalf("the state directory holds %q", entries)
	}
}

func TestAiHostRefusesAnInvalidId(t *testing.T) {
	d := aiState(t)
	for _, id := range []string{"not-an-id", "../../etc/passwd", "0B1E5A8C-3F1D-4C2E-9A7B-1C2D3E4F5A6B"} {
		r := runCommand("ai", "host", id)
		if r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("not-an-id", id) || r.stdout != "" {
			t.Errorf("ai host %q = %d, stdout %q, stderr %q", id, r.code, r.stdout, r.stderr)
		}
	}
	if r := runCommand("ai", "host"); r.code == 0 || !strings.Contains(r.stderr, "usage: devtools ai host <id>") {
		t.Errorf("ai host without an id = %d, stderr %q", r.code, r.stderr)
	}
	// It refuses before it moves its descriptors or starts anything:
	// neither a log nor a conversation was written.
	if _, err := os.Stat(d.Logs()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the log directory is there: %v", err)
	}
	if entries, _ := filepath.Glob(filepath.Join(d.Conversations(), "*")); len(entries) != 0 {
		t.Fatalf("the state directory holds %q", entries)
	}
}

func TestAiHostResumesAConversationWithoutAView(t *testing.T) {
	w := newAIWorld(t)
	aitest.Link(t, w.bin)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	devtools := filepath.Join(w.bin, "devtools")
	if err := os.Symlink(exe, devtools); err != nil {
		t.Fatal(err)
	}
	// fake-claude answers initialize and exits: the harness ends by itself,
	// and the host with it.
	raw, err := os.ReadFile(aiFakeClaudeIdle(t, w.base))
	if err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(w.base, "claude-exits.ndjson")
	aiWrite(t, transcript, strings.Replace(string(raw), `# {"eof":true}`+"\n", "", 1))
	fakeLog := filepath.Join(w.base, "fake.log")
	t.Cleanup(func() {
		if got := aitest.FakeLog(t, fakeLog); got != "" {
			t.Errorf("fake-claude failed:\n%s", got)
		}
	})
	id := w.record(w.main, "without a view", store.Segment{Harness: harness.Claude, HarnessSession: store.NewID()})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, devtools, "ai", "host", id)
	cmd.Dir = w.plain
	cmd.Env = append(os.Environ(), aitest.TranscriptVar(harness.Claude)+"="+transcript, aitest.LogVar+"="+fakeLog,
		"DEVTOOLS_INHIBIT_SLEEP=0", "GORACE=atexit_sleep_ms=0")
	var stdout, stderr lockedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ai host %s: %v; stderr %q", id, err, stderr.String())
	}
	// Everything went to the log: the descriptors moved before anything
	// was written.
	if stdout.String() != "" || stderr.String() != "" {
		t.Fatalf("ai host wrote stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	log := w.state.LogPath(id)
	fi, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("the log has mode %v", fi.Mode().Perm())
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{id + " runs headless, logging to " + log, ui.AI("no-view", id), ui.AI("ended"), ui.AI("resume-hint", id)} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("the log lacks %q:\n%s", want, b)
		}
	}
	// The conversation was resumed, not made anew: its record ran one more
	// generation, in its own directory, and the host left nothing running.
	r, err := w.state.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if r.EndpointGen != 1 || r.Cwd != w.main || r.Title != "without a view" {
		t.Fatalf("the record after ai host is %+v", r)
	}
	if runs, err := w.state.RunFiles(id); err != nil || len(runs) != 0 {
		t.Fatalf("the host left run files %+v (%v)", runs, err)
	}
	lock, err := w.state.LockWait(id, 0)
	if err != nil {
		t.Fatalf("the host kept the lock: %v", err)
	}
	lock.Release()
}

func TestAiResumeReportsABusyConversationAfterTwoSeconds(t *testing.T) {
	d := aiState(t)
	aiTerminalPTY(t)
	id := store.NewID()
	lock, err := d.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	start := time.Now()
	r := runCommand("ai", "resume", id)
	took := time.Since(start)
	if r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("busy", id) {
		t.Fatalf("ai resume of a busy conversation = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if took < store.ResumeWait || took > store.ResumeWait+5*time.Second {
		t.Fatalf("ai resume said busy after %v, want after %v", took, store.ResumeWait)
	}
}

func TestAiResumeOfAConversationWithoutEndpointStillWaitsTwoSeconds(t *testing.T) {
	d := aiState(t)
	aiTerminalPTY(t)
	id := store.NewID()
	lock, err := d.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Skipf("no start time of this process: %v", err)
	}
	t.Cleanup(func() { d.RemoveRunFile(os.Getpid()) })
	resume := func(want string) {
		t.Helper()
		began := time.Now()
		r := runCommand("ai", "resume", id)
		took := time.Since(began)
		if r.code != 1 || strings.TrimSpace(r.stderr) != want {
			t.Fatalf("ai resume = %d, stdout %q, stderr %q, want %q", r.code, r.stdout, r.stderr, want)
		}
		if took < store.ResumeWait || took > store.ResumeWait+5*time.Second {
			t.Fatalf("ai resume said busy after %v, want after %v", took, store.ResumeWait)
		}
	}

	// A live host whose socket is gone (it removes it first when it
	// stops) has no endpoint: resume waits for its lock as for any other.
	sock := filepath.Join(d.Run(), store.SocketName(store.Key(id), 1))
	if err := d.WriteRunFile(os.Getpid(), store.RunFile{ID: id, Key: store.Key(id), Gen: 1, Socket: sock, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	resume(ui.AI("busy", id))

	// A live host that never had one (its socket path would be too long)
	// is waited for too, and then said not to be attachable.
	if err := d.WriteRunFile(os.Getpid(), store.RunFile{ID: id, Key: store.Key(id), Gen: 1, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	resume(ui.AI("busy-no-endpoint", id))
}

// scriptView makes devtools ai run its view on pipes at 80x24, with a
// terminal as far as the command can tell: once the view shows text, it
// calls then, which may type keys into the view and wait until it shows
// another text (shows, which reports false when it never did). It records
// the conversation the view was given.
func scriptView(t *testing.T, text string, then func(typing io.Writer, shows func(text string) bool)) *aiconv.Conversation {
	t.Helper()
	shown := new(aiconv.Conversation)
	savedTerminal, savedView := aiTerminal, aiView
	t.Cleanup(func() { aiTerminal, aiView = savedTerminal, savedView })
	aiTerminal = func() bool { return true }
	aiView = func(ctx context.Context, o tui.Options) (tui.Result, error) {
		*shown = o.Conv
		in, typing := io.Pipe()
		defer typing.Close()
		out := &pickerOutput{}
		o.In, o.Out, o.Width, o.Height = in, out, 80, 24
		shows := func(text string) bool {
			deadline := time.Now().Add(10 * time.Second)
			for !out.has(text) {
				if time.Now().After(deadline) {
					t.Errorf("the view never showed %q", text)
					typing.Close()
					return false
				}
				time.Sleep(5 * time.Millisecond)
			}
			return true
		}
		go func() {
			if shows(text) {
				then(typing, shows)
			}
		}()
		return tui.Run(ctx, o)
	}
	return shown
}

// quitView is a then of scriptView that quits the view with ctrl+d.
func quitView(typing io.Writer, _ func(string) bool) { io.WriteString(typing, "\x04") }

func TestAiResumeAttachesToALiveHostAndLeavesItRunning(t *testing.T) {
	w := newAIWorld(t)
	h, _ := aiHostOnFakeClaude(t, w, nil)
	shown := scriptView(t, ui.AI("placeholder"), quitView)

	r := runCommand("ai", "resume", h.ID())
	if r.code != 0 || r.stdout != ui.AI("resume-hint", h.ID())+"\n" || strings.TrimSpace(r.stderr) != ui.AI("goes-on", h.ID()) {
		t.Fatalf("ai resume of a running conversation = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if _, ok := (*shown).(*wire.Remote); !ok {
		t.Fatalf("the view showed %T, not the running host's conversation", *shown)
	}
	// The host goes on: it still answers, and nothing else started.
	select {
	case <-h.Done():
		t.Fatal("the host ended with the view")
	case <-time.After(100 * time.Millisecond):
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if _, err := cl.Hello(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := cl.State(ctx); err != nil || st.State.ID != h.ID() || st.State.Status != aiconv.Idle {
		t.Fatalf("after the view the host answers %+v, %v", st.State, err)
	}
	if runs, err := w.state.RunFiles(h.ID()); err != nil || len(runs) != 1 || runs[0].Pid != os.Getpid() {
		t.Fatalf("the run files of the conversation are %+v (%v)", runs, err)
	}
}

func TestAiResumeAttachesToAHostThatBeginsToTakeViewsDuringItsWaitForTheLock(t *testing.T) {
	w := newAIWorld(t)
	h, _ := aiHostOnFakeClaude(t, w, nil)
	shown := scriptView(t, ui.AI("placeholder"), quitView)

	// The host has not published its endpoint yet when resume looks for
	// it, and does so while resume waits for the lock.
	run := w.state.RunPath(os.Getpid())
	aside := run + ".aside"
	if err := os.Rename(run, aside); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Rename(aside, run) })
	go func() {
		time.Sleep(store.ResumeWait / 4)
		os.Rename(aside, run)
	}()

	r := runCommand("ai", "resume", h.ID())
	if r.code != 0 || r.stdout != ui.AI("resume-hint", h.ID())+"\n" || strings.TrimSpace(r.stderr) != ui.AI("goes-on", h.ID()) {
		t.Fatalf("ai resume of a conversation whose host began to take views = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if _, ok := (*shown).(*wire.Remote); !ok {
		t.Fatalf("the view showed %T, not the running host's conversation", *shown)
	}
	select {
	case <-h.Done():
		t.Fatal("the host ended with the view")
	default:
	}
}

func TestAiResumeOfAHostThatEndsWhileViewedSaysItEnded(t *testing.T) {
	w := newAIWorld(t)
	h, _ := aiHostOnFakeClaude(t, w, nil)
	// The host stops: the view stays, saying that the conversation ended
	// (the host said so), until ctrl+d.
	scriptView(t, ui.AI("placeholder"), func(typing io.Writer, shows func(string) bool) {
		h.Stop()
		if shows(ui.AI("ended-clean")) && shows(ui.AI("placeholder-ended")) {
			io.WriteString(typing, "\x04")
		}
	})

	r := runCommand("ai", "resume", h.ID())
	if r.code != 0 || r.stdout != ui.AI("resume-hint", h.ID())+"\n" || strings.TrimSpace(r.stderr) != ui.AI("ended") {
		t.Fatalf("ai resume of a conversation that ended while viewed = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

func TestAiRefusesAnUnknownHarnessAndANonTerminal(t *testing.T) {
	aiState(t)
	if r := runCommand("ai", "--harness", "gemini"); r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("no-harness", "gemini") {
		t.Errorf("ai --harness gemini = %d, stderr %q", r.code, r.stderr)
	}
	// TestMain makes the terminal /dev/null.
	if r := runCommand("ai", "hello"); r.code != 1 || strings.TrimSpace(r.stderr) != ui.Message("notty", "ai") {
		t.Errorf("ai without a terminal = %d, stderr %q", r.code, r.stderr)
	}
	if r := runCommand("ai", "resume", store.NewID()); r.code != 1 || strings.TrimSpace(r.stderr) != ui.Message("notty", "ai") {
		t.Errorf("ai resume without a terminal = %d, stderr %q", r.code, r.stderr)
	}
}

func TestTheHarnessPickerProbesBothHarnessesAndNamesEachFailure(t *testing.T) {
	// A PATH without claude and codex: both probes fail at once, and the
	// picker shows the harnesses without models.
	env := testkit.CleanEnv(t.TempDir(), "PATH="+t.TempDir())
	list := aiHarnesses(env, t.TempDir())
	start := time.Now()
	infos, err := list(context.Background())
	if len(infos) != 0 || err == nil {
		t.Fatalf("the probes without the harnesses = %v, %v", infos, err)
	}
	for _, name := range []string{"claude:", "codex:"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error %q does not name %s", err, name)
		}
	}
	if took := time.Since(start); took > aiProbeTimeout {
		t.Errorf("the probes took %v", took)
	}
}

// aiWorld is the machine the tests of devtools ai list, search and read
// run on: a home of the test's (HOME, so that the developer's ~/.claude
// and ~/.codex are never read) with Claude Code's projects under it, the
// state directory of devtools ai, a workspace root (DEVTOOLS_ROOT) with
// the bare-layout project proj and its worktrees main and feat, a plain
// directory outside it, and a PATH of only bin, where no codex is until
// codex links the fakes there. Every directory is canonical, so that the
// paths the index resolves read back as the test wrote them.
type aiWorld struct {
	t                                        *testing.T
	base, home, root, main, feat, plain, bin string
	state                                    store.Dir
	clock                                    time.Time
}

func newAIWorld(t *testing.T) *aiWorld {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &aiWorld{
		t: t, base: base,
		home:  filepath.Join(base, "home"),
		root:  filepath.Join(base, "ws"),
		plain: filepath.Join(base, "plain"),
		bin:   filepath.Join(base, "bin"),
		state: aiState(t),
		clock: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}
	w.main = filepath.Join(w.root, "proj", "main")
	w.feat = filepath.Join(w.root, "proj", "feat")
	for _, d := range []string{
		filepath.Join(w.root, "proj", ".bare", "objects"),
		filepath.Join(w.main, "sub"), w.feat, filepath.Join(w.plain, "sub"), w.home, w.bin,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	aiWrite(t, filepath.Join(w.root, "proj", ".bare", "HEAD"), "ref: refs/heads/main\n")
	for _, wt := range []string{w.main, w.feat} {
		aiWrite(t, filepath.Join(wt, ".git"), "gitdir: ../.bare/worktrees/"+filepath.Base(wt)+"\n")
	}
	t.Setenv("HOME", w.home)
	t.Setenv("DEVTOOLS_ROOT", w.root)
	t.Setenv("PATH", w.bin)
	return w
}

func aiWrite(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// tick returns the next time of the world's clock: every conversation
// made is newer than the one before.
func (w *aiWorld) tick() time.Time {
	w.clock = w.clock.Add(time.Minute)
	return w.clock
}

// record writes a devtools conversation in cwd with the segments (one of
// Claude Code without a session when none are given) and returns its id.
// here is conv, recorded on this machine rather than on recorded-box.
func (w *aiWorld) here(cwd, prompt, answer string) string {
	w.t.Helper()
	id := w.conv(cwd, prompt, answer)
	r, err := w.state.ReadRecord(id)
	if err != nil {
		w.t.Fatal(err)
	}
	if r.Machine, err = os.Hostname(); err != nil {
		w.t.Fatal(err)
	}
	if err := w.state.WriteRecord(r); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *aiWorld) record(cwd, title string, segs ...store.Segment) string {
	w.t.Helper()
	if len(segs) == 0 {
		segs = []store.Segment{{Harness: harness.Claude}}
	}
	id := store.NewID()
	now := w.tick()
	r := &store.Record{ID: id, Machine: "recorded-box", Cwd: cwd, Title: title, Origin: store.OriginTUI,
		Created: now, Updated: now, StatusLast: "idle", Segments: segs}
	if err := w.state.WriteRecord(r); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// conv writes a devtools conversation in cwd on Claude Code, titled by its
// prompt, whose one turn is the prompt, a command and the answer, and
// returns its id.
func (w *aiWorld) conv(cwd, prompt, answer string) string {
	w.t.Helper()
	id := w.record(cwd, prompt)
	w.items(id,
		harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: prompt},
		harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./..."},
		harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: answer, Phase: harness.PhaseFinal},
	)
	return id
}

// items appends the items to the item log of the conversation id, all of
// its first segment.
func (w *aiWorld) items(id string, items ...harness.Item) {
	w.t.Helper()
	l, err := w.state.OpenItemLog(id)
	if err != nil {
		w.t.Fatal(err)
	}
	defer l.Close()
	for _, it := range items {
		if err := l.Append(store.Entry{At: w.clock, Item: it}); err != nil {
			w.t.Fatal(err)
		}
	}
}

// claude writes a Claude Code session of the id in cwd, its prompt and
// answer, its mtime the next tick, and returns the id; "" is a new id.
func (w *aiWorld) claude(id, cwd, prompt, answer string) string {
	w.t.Helper()
	if id == "" {
		id = store.NewID()
	}
	dir := filepath.Join(w.home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-").Replace(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		w.t.Fatal(err)
	}
	line := func(v map[string]any) string {
		b, err := json.Marshal(v)
		if err != nil {
			w.t.Fatal(err)
		}
		return string(b) + "\n"
	}
	text := line(map[string]any{
		"type": "user", "message": map[string]any{"role": "user", "content": prompt},
		"timestamp": "2026-12-01T09:00:00.000Z", "cwd": cwd, "sessionId": id, "gitBranch": "main",
	}) + line(map[string]any{
		"type": "assistant", "message": map[string]any{"role": "assistant", "content": []map[string]any{
			{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}},
			{"type": "text", "text": answer},
		}},
		"timestamp": "2026-12-01T09:00:01.000Z", "cwd": cwd, "sessionId": id, "gitBranch": "main",
	})
	path := filepath.Join(dir, id+".jsonl")
	aiWrite(w.t, path, text)
	at := w.tick()
	if err := os.Chtimes(path, at, at); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// codex links fake-codex into bin and has it play the transcript of
// testdata (an absolute path is taken as it is) with the replacements,
// pairs of an old and a new text. The test fails at its end on anything
// the fake did not expect.
func (w *aiWorld) codex(transcript string, replace ...string) {
	w.t.Helper()
	path := transcript
	if !filepath.IsAbs(path) {
		path = filepath.Join("testdata", transcript)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	played := filepath.Join(w.base, "codex.ndjson")
	aiWrite(w.t, played, strings.NewReplacer(replace...).Replace(string(b)))
	aitest.Link(w.t, w.bin)
	log := filepath.Join(w.base, "fake.log")
	w.t.Setenv(aitest.TranscriptVar(harness.Codex), played)
	w.t.Setenv(aitest.LogVar, log)
	w.t.Cleanup(func() {
		if got := aitest.FakeLog(w.t, log); got != "" {
			w.t.Errorf("fake-codex failed:\n%s", got)
		}
	})
}

// in runs the command in the directory.
func (w *aiWorld) in(dir string, args ...string) result {
	w.t.Helper()
	changeCwd(w.t, dir)
	return runCommand(args...)
}

// noNotices checks that a listing said nothing on standard error: without
// a text no harness's own store is asked, so a codex missing from PATH
// goes unsaid.
func noNotices(t *testing.T, r result) {
	t.Helper()
	if r.stderr != "" {
		t.Errorf("the listing says %q, want nothing", r.stderr)
	}
}

// listed returns the refs in the last column of the table's rows, the
// heading left out.
func listed(t *testing.T, out string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], ui.AI("col-title")) || !strings.HasSuffix(lines[0], ui.AI("col-ref")) {
		t.Fatalf("the table has no heading: %q", out)
	}
	var refs []string
	for _, l := range lines[1:] {
		if strings.HasPrefix(l, "  ") {
			continue // a snippet
		}
		f := strings.Fields(l)
		refs = append(refs, f[len(f)-1])
	}
	return refs
}

func TestAiListShowsTheConversationsOfTheWorktreeByDefault(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	sub := w.conv(filepath.Join(w.main, "sub"), "Add a flag", "Added --verbose.")
	feat := w.record(w.feat, "Work on feat")
	plain := w.conv(w.plain, "Tidy the notes", "Tidied.")

	for _, dir := range []string{w.main, filepath.Join(w.main, "sub")} {
		r := w.in(dir, "ai", "list")
		want := []string{"devtools:" + sub, "devtools:" + own}
		if got := listed(t, r.stdout); r.code != 0 || !slices.Equal(got, want) {
			t.Fatalf("ai list in %s = %d, %v, want %v; stdout %q, stderr %q", dir, r.code, got, want, r.stdout, r.stderr)
		}
		noNotices(t, r)
		for _, text := range []string{"Fix the parser", "Add a flag", "proj/main", ui.AI("harness", "claude"), ui.AIUpdated(w.clock.Add(-3 * time.Minute))} {
			if !strings.Contains(r.stdout, text) {
				t.Errorf("ai list does not show %q:\n%s", text, r.stdout)
			}
		}
	}
	// The wider scopes, asked for.
	r := w.in(w.main, "ai", "list", "--scope", "project")
	if got, want := listed(t, r.stdout), []string{"devtools:" + feat, "devtools:" + sub, "devtools:" + own}; !slices.Equal(got, want) {
		t.Errorf("ai list --scope project = %v, want %v", got, want)
	}
	r = w.in(w.main, "ai", "list", "--scope", "all", "--limit", "2")
	if got, want := listed(t, r.stdout), []string{"devtools:" + plain, "devtools:" + feat}; !slices.Equal(got, want) {
		t.Errorf("ai list --scope all --limit 2 = %v, want %v", got, want)
	}
	if !strings.Contains(r.stderr, ui.AI("more-found", "2", "50")) {
		t.Errorf("a cut listing does not say so: %q", r.stderr)
	}
	r = w.in(w.main, "ai", "list", "--harness", "codex")
	if r.code != 0 || r.stdout != "" || r.stderr != ui.AI("none-found")+"\n" {
		t.Errorf("ai list --harness codex = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

func TestAiListOutsideAProjectDefaultsToTheDirectory(t *testing.T) {
	w := newAIWorld(t)
	here := w.record(w.plain, "Here")
	below := w.conv(filepath.Join(w.plain, "sub"), "Below", "Yes.")
	w.record(w.main, "In main")
	w.record(w.base, "Above")

	r := w.in(w.plain, "ai", "list")
	if got, want := listed(t, r.stdout), []string{"devtools:" + below, "devtools:" + here}; r.code != 0 || !slices.Equal(got, want) {
		t.Fatalf("ai list outside a project = %d, %v, want %v; stderr %q", r.code, got, want, r.stderr)
	}
	noNotices(t, r)
	// --dir names another directory, from a project too.
	r = w.in(w.main, "ai", "list", "--dir", w.plain)
	if got, want := listed(t, r.stdout), []string{"devtools:" + below, "devtools:" + here}; !slices.Equal(got, want) {
		t.Errorf("ai list --dir = %v, want %v", got, want)
	}
	// The place of a directory outside the projects is written from ~
	// (with HOME moved).
	t.Setenv("HOME", w.base)
	r = w.in(w.plain, "ai", "list")
	if !slices.ContainsFunc(strings.Split(r.stdout, "\n"), func(l string) bool {
		f := strings.Fields(l)
		return len(f) > 2 && f[len(f)-2] == "~/plain" && f[len(f)-1] == "devtools:"+here
	}) {
		t.Errorf("the place is not written from the home:\n%s", r.stdout)
	}
	// Outside a project the worktree and project scopes are refused.
	for _, scope := range []string{"worktree", "project"} {
		r := w.in(w.plain, "ai", "list", "--scope", scope)
		if r.code != 1 || r.stdout != "" || strings.TrimSpace(r.stderr) != ui.AI("no-project", w.plain) {
			t.Errorf("ai list --scope %s outside a project = %d, stdout %q, stderr %q", scope, r.code, r.stdout, r.stderr)
		}
	}
}

func TestAiListRefusesDirWithAnotherScope(t *testing.T) {
	w := newAIWorld(t)
	changeCwd(t, w.main)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"ai", "list", "--scope", "worktree", "--dir", w.plain}, ui.AI("dir-scope")},
		{[]string{"ai", "list", "--scope", "all", "--dir", w.plain}, ui.AI("dir-scope")},
		{[]string{"ai", "search", "parser", "--scope", "project", "--dir", w.plain}, ui.AI("dir-scope")},
		{[]string{"ai", "list", "--scope", "nowhere"}, ui.AI("no-scope", "nowhere")},
		{[]string{"ai", "list", "--harness", "gemini"}, ui.AI("no-harness", "gemini")},
		{[]string{"ai", "list", "--limit", "0"}, ui.AI("bad-limit", "50")},
		{[]string{"ai", "search", "x", "--limit", "51"}, ui.AI("bad-limit", "50")},
		{[]string{"ai", "search", "  "}, ui.AI("no-query")},
	} {
		r := runCommand(c.args...)
		if r.code != 1 || r.stdout != "" || strings.TrimSpace(r.stderr) != c.want {
			t.Errorf("%v = %d, stdout %q, stderr %q; want %q", c.args, r.code, r.stdout, r.stderr, c.want)
		}
	}
	// --dir alone is the directory scope.
	if r := runCommand("ai", "list", "--dir", w.plain); r.code != 0 {
		t.Errorf("ai list --dir = %d, stderr %q", r.code, r.stderr)
	}
}

func TestAiSearchFindsAConversationByTheTextOfItsClaudeSession(t *testing.T) {
	w := newAIWorld(t)
	session := w.claude("", w.main, "Why does the test fail?", "The quokka fixture is missing a field.")
	own := w.record(w.main, "Fix the tests", store.Segment{Harness: harness.Claude, HarnessSession: session})
	w.conv(w.main, "Rename the flag", "Renamed.")
	w.conv(w.feat, "Quokka in feat", "Not in this worktree.")
	// A session Claude Code keeps itself, of no conversation: never listed.
	w.claude("", w.main, "Quokka on its own", "The quokka fixture again.")

	r := w.in(w.main, "ai", "search", "QUOKKA", "fixture")
	if got, want := listed(t, r.stdout), []string{"devtools:" + own}; r.code != 0 || !slices.Equal(got, want) {
		t.Fatalf("ai search = %d, %v, want %v; stdout %q, stderr %q", r.code, got, want, r.stdout, r.stderr)
	}
	noNotices(t, r)
	if !strings.Contains(r.stdout, "\n  ") || !strings.Contains(r.stdout, "quokka fixture") {
		t.Errorf("the hit has no snippet:\n%s", r.stdout)
	}
	r = w.in(w.main, "ai", "search", "quokka", "--json")
	var doc aiListDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || len(doc.Conversations) != 1 {
		t.Fatalf("ai search --json = %v, %q", err, r.stdout)
	}
	if c := doc.Conversations[0]; c.Ref != "devtools:"+own || !strings.Contains(c.Snippet, "quokka") || c.Title != "Fix the tests" {
		t.Errorf("the hit is %+v", c)
	}
	if len(doc.Notices) != 0 {
		t.Errorf("the notices are %+v, want none: no conversation ran on codex", doc.Notices)
	}
}

// noCodexStarts links the fakes into the world's bin with no transcript
// for fake-codex: a codex started fails at once and writes so to the log
// it returns, which stays empty while no codex starts.
func (w *aiWorld) noCodexStarts() string {
	w.t.Helper()
	aitest.Link(w.t, w.bin)
	log := filepath.Join(w.base, "codex-starts.log")
	w.t.Setenv(aitest.TranscriptVar(harness.Codex), "")
	w.t.Setenv(aitest.LogVar, log)
	return log
}

// searchAnswer runs ai search-answer in dir with the query as its
// variable's text.
func (w *aiWorld) searchAnswer(dir, query string) result {
	w.t.Helper()
	w.t.Setenv(proto.AISearchEnv, query)
	return w.in(dir, "ai", "search-answer")
}

func TestAiSearchAnswerPrintsTheConversationsOfThisMachineAndRunsNoCodex(t *testing.T) {
	w := newAIWorld(t)
	starts := w.noCodexStarts()
	inMain := w.conv(w.main, "Why does the quokka test fail?", "The fixture.")
	// A conversation whose text is in its claude session alone.
	session := w.claude("", w.plain, "Quokka notes", "Tidied.")
	inPlain := w.record(w.plain, "Notes", store.Segment{Harness: harness.Claude, HarnessSession: session})
	// A conversation on codex whose own text does not hold the query: its
	// thread would be searched, but no codex runs for another machine.
	w.record(w.plain, "Other", store.Segment{Harness: harness.Codex, HarnessSession: store.NewID()})
	// A session Claude Code keeps itself, of no conversation: never listed.
	w.claude("", w.feat, "Quokka on its own", "Alone.")
	own := w.record(w.feat, "The quokka plan")

	r := w.searchAnswer(w.feat, `{"text":"quokka","limit":2}`)
	if r.code != 0 || r.stderr != "" || strings.Count(r.stdout, "\n") != 1 || !strings.HasSuffix(r.stdout, "\n") {
		t.Fatalf("ai search-answer = %d, stdout %q, stderr %q; want one line of JSON", r.code, r.stdout, r.stderr)
	}
	var res proto.AISearchResult
	dec := json.NewDecoder(strings.NewReader(r.stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		t.Fatalf("the answer %q: %v", r.stdout, err)
	}
	host, _ := os.Hostname()
	var got []string
	for _, c := range res.Conversations {
		got = append(got, c.Ref)
	}
	// Every directory, newest first, cut at the limit.
	if want := []string{"devtools:" + own, "devtools:" + inPlain}; res.Machine != host || !slices.Equal(got, want) || res.Next == "" {
		t.Fatalf("the answer is %s %v next %q, want %s %v and a next", res.Machine, got, res.Next, host, want)
	}
	if n := res.Notices; len(n) != 1 || n[0] != (proto.AINotice{Source: "codex", Kind: "skipped"}) {
		t.Errorf("the notices are %+v, want that codex was skipped", n)
	}
	if c := res.Conversations[1]; c.Title != "Notes" || c.Cwd != w.plain || !strings.Contains(c.Snippet, "Quokka") ||
		!slices.Equal(c.Harnesses, []string{"claude"}) || c.Live {
		t.Errorf("the conversation found by its session is %+v", c)
	}
	if _, err := time.Parse(time.RFC3339Nano, res.Conversations[1].Updated); err != nil {
		t.Errorf("the time of the conversation: %v", err)
	}

	// The next page, with the cursor sent back unchanged.
	q, _ := json.Marshal(proto.AISearch{Text: "quokka", Limit: 2, Cursor: res.Next})
	r = w.searchAnswer(w.plain, string(q))
	res = proto.AISearchResult{}
	if err := json.Unmarshal([]byte(r.stdout), &res); err != nil || r.code != 0 {
		t.Fatalf("the next page = %d, %v; stdout %q, stderr %q", r.code, err, r.stdout, r.stderr)
	}
	if len(res.Conversations) != 1 || res.Conversations[0].Ref != "devtools:"+inMain || res.Next != "" ||
		res.Conversations[0].Worktree != "proj/main" {
		t.Errorf("the next page is %+v", res)
	}
	if got := aitest.FakeLog(t, starts); got != "" {
		t.Fatalf("ai search-answer started codex:\n%s", got)
	}

	// The recorder records: devtools ai search starts the codex of PATH
	// for the thread of the conversation on codex.
	w.in(w.plain, "ai", "search", "quokka")
	if got := aitest.FakeLog(t, starts); got == "" {
		t.Fatal("ai search started no codex: the recorder records nothing")
	}
}

func TestAiSearchAnswerRefusesAQueryOverItsBounds(t *testing.T) {
	w := newAIWorld(t)
	starts := w.noCodexStarts()
	w.conv(w.main, "Quokka", "Yes.")
	for _, c := range []struct{ name, query string }{
		{"no query", ""},
		{"a query that is not JSON", "quokka"},
		{"a query of another shape", `["quokka"]`},
		{"a null query", `null`},
		{"a null query among spaces", " null\n"},
		{"a query longer than 8 KiB", `{"text":"quokka"}` + strings.Repeat(" ", proto.MaxAISearchEnv)},
		{"a text longer than 1 KiB", `{"text":"` + strings.Repeat("q", proto.MaxAISearchText+1) + `"}`},
		{"a limit of 51", `{"limit":51}`},
		{"a negative limit", `{"limit":-1}`},
		{"a cursor longer than 1 KiB", `{"cursor":"` + strings.Repeat("c", proto.MaxAISearchCursor+1) + `"}`},
		{"a cursor the index never gave", `{"cursor":"bm90IGEgY3Vyc29y"}`},
		{"a harness of another name", `{"harness":"gemini"}`},
		{"a text with a NUL", `{"text":"quo\u0000kka"}`},
	} {
		r := w.searchAnswer(w.main, c.query)
		if r.code != 2 || r.stdout != "" || !strings.HasPrefix(r.stderr, ui.AI("bad-search", "")) {
			t.Errorf("%s: ai search-answer = %d, stdout %q, stderr %q; want 2 and the refusal", c.name, r.code, r.stdout, r.stderr)
		}
	}
	// At the bounds the query is answered.
	at := `{"text":"` + strings.Repeat("q", proto.MaxAISearchText) + `","limit":50}`
	if r := w.searchAnswer(w.main, at+strings.Repeat(" ", proto.MaxAISearchEnv-len(at))); r.code != 0 {
		t.Errorf("a query at its bounds = %d, stderr %q", r.code, r.stderr)
	}
	if r := runCommand("ai", "search-answer", "extra"); r.code == 0 || r.stdout != "" {
		t.Errorf("ai search-answer with an argument = %d, stdout %q", r.code, r.stdout)
	}
	if got := aitest.FakeLog(t, starts); got != "" {
		t.Fatalf("ai search-answer started codex:\n%s", got)
	}
}

func TestAiListJSONMatchesItsGolden(t *testing.T) {
	w := newAIWorld(t)
	// A devtools conversation that began on Claude Code and moved to
	// Codex: listed once, with both harnesses.
	session := "0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"
	w.claude(session, w.main, "Fix the parser", "Fixed.")
	one := 1
	own := w.record(w.main, "Fix the parser",
		store.Segment{Harness: harness.Claude, HarnessSession: session, Model: "opus", ToTurn: &one},
		store.Segment{Harness: harness.Codex, HarnessSession: "00000000-0000-4000-8000-000000000002", FromTurn: 1})
	sub := w.conv(filepath.Join(w.main, "sub"), "Add a \x1b[31mflag\x1b[0m", "Added.")
	w.conv(w.feat, "Not here", "No.")
	// A session Claude Code keeps itself, of no conversation: never listed.
	w.claude("", w.main, "On its own", "Alone.")

	path, err := filepath.Abs("testdata/ai-list.json.golden")
	if err != nil {
		t.Fatal(err)
	}
	r := w.in(w.main, "ai", "list", "--json")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("ai list --json = %d, stderr %q", r.code, r.stderr)
	}
	host, _ := os.Hostname()
	got := strings.NewReplacer(w.base, "{{BASE}}", own, "{{OWN}}", sub, "{{SUB}}").Replace(r.stdout)
	got = strings.ReplaceAll(got, `"machine": "`+host+`"`, `"machine": "{{MACHINE}}"`)
	if golden.Updating() {
		aiWrite(t, path, got)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update to write it); got:\n%s", err, got)
	}
	if msg, ok := golden.Diff(string(want), got); !ok {
		t.Errorf("ai list --json: %s", msg)
	}
}

func TestAiReadPrintsTheTranscriptOfAConversation(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	w.items(own,
		harness.Item{ID: "u1", Type: harness.ItemUser, Text: "Why does the parser fail?"},
		harness.Item{ID: "c1", Type: harness.ItemCommand, Command: "go test ./parser"},
		harness.Item{ID: "a1", Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "A missing \x1b]0;evil\x07case.\nFixed it."},
	)

	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"ai", "read", own}, []string{"Fix the parser", "devtools:" + own + " · " + ui.AI("harness", "claude") + " · proj/main",
			ui.AI("read-you") + "\n  Why does the parser fail?\n", ui.AI("harness", "claude") + "\n  A missing \uFFFD]0;evil\uFFFDcase.\n  Fixed it.\n"}},
		{[]string{"ai", "read", "devtools:" + own, "--mode", "transcript"}, []string{"· command  go test ./parser"}},
	} {
		r := w.in(w.plain, c.args...)
		if r.code != 0 || r.stderr != "" {
			t.Fatalf("%v = %d, stdout %q, stderr %q", c.args, r.code, r.stdout, r.stderr)
		}
		for _, text := range c.want {
			if !strings.Contains(r.stdout, text) {
				t.Errorf("%v does not print %q:\n%s", c.args, text, r.stdout)
			}
		}
		if strings.ContainsRune(r.stdout, '\x1b') {
			t.Errorf("%v prints an escape sequence: %q", c.args, r.stdout)
		}
	}

	// --json is the shape of conversation_read; a cut read says so on
	// stderr, here of its only turn, which only a larger budget gives
	// whole.
	r := w.in(w.plain, "ai", "read", own, "--json", "--max-bytes", "10")
	var doc aiReadDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("ai read --json = %v, %q", err, r.stdout)
	}
	if doc.Ref != "devtools:"+own || !doc.Untrusted || !doc.Truncated || doc.NextTurn != 0 || len(doc.Turns) == 0 ||
		doc.Turns[0].Role != "user" || len(doc.Segments) != 1 || doc.Segments[0].Harness != "claude" {
		t.Errorf("ai read --json = %+v", doc)
	}
	if strings.TrimSpace(r.stderr) != ui.AI("read-turn-cut", strconv.Itoa(index.MaxReadBytes)) {
		t.Errorf("a cut read says %q", r.stderr)
	}
}

func TestAiReadPrintsEachToolBeforeTheTextThatFollowedIt(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	w.items(own,
		harness.Item{ID: "u1", Type: harness.ItemUser, Text: "Why does the parser fail?"},
		harness.Item{ID: "a1", Type: harness.ItemAgent, Phase: harness.PhaseCommentary, Text: "Let me run the tests."},
		harness.Item{ID: "c1", Type: harness.ItemCommand, Command: "go test ./parser"},
		harness.Item{ID: "a2", Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "The tests show a missing case."},
		harness.Item{ID: "c2", Type: harness.ItemCommand, Command: "git diff"},
	)
	r := w.in(w.plain, "ai", "read", own, "--mode", "transcript")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("ai read = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	// The events in the order they came: a tool the agent used between
	// two of its messages comes between them, and one after its last
	// message comes last.
	at := -1
	for _, want := range []string{"Let me run the tests.", "· command  go test ./parser", "The tests show a missing case.", "· command  git diff"} {
		i := strings.Index(r.stdout, want)
		if i <= at {
			t.Fatalf("the transcript does not have %q after what came before it:\n%s", want, r.stdout)
		}
		at = i
	}
}

func TestAiReadSaysTheCommandThatReadsTheNextPageTheSameWay(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	turn := func(n int) []harness.Item {
		id := func(s string) string { return s + strconv.Itoa(n) }
		return []harness.Item{
			{ID: id("u"), Type: harness.ItemUser, Text: "Question " + strconv.Itoa(n)},
			{ID: id("a"), Type: harness.ItemAgent, Phase: harness.PhaseCommentary, Text: "Looking " + strconv.Itoa(n)},
			{ID: id("c"), Type: harness.ItemCommand, Command: "go test ./step" + strconv.Itoa(n)},
			{ID: id("f"), Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "Answer " + strconv.Itoa(n)},
		}
	}
	w.items(own, append(turn(0), turn(1)...)...)

	// A transcript of turn 0 is 10 + 9 + 7 + 16 + 8 bytes: 60 hold it and
	// not turn 1 besides.
	r := w.in(w.plain, "ai", "read", own, "--mode", "transcript", "--max-bytes", "60")
	if r.code != 0 || !strings.Contains(r.stdout, "go test ./step0") || strings.Contains(r.stdout, "Question 1") {
		t.Fatalf("ai read --max-bytes 60 = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	want := ui.AI("read-more", "devtools:"+own, "1", "transcript", "60", "")
	if strings.TrimSpace(r.stderr) != want {
		t.Fatalf("a cut read says %q, want %q", r.stderr, want)
	}
	// The command it names reads turn 1 as the first read read turn 0:
	// in transcript mode, with its tools and its commentary.
	cmd, ok := strings.CutPrefix(want, "More follows: devtools ")
	if !ok {
		t.Fatalf("the words do not end in a command: %q", want)
	}
	r = w.in(w.plain, strings.Fields(cmd)...)
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("%s = %d, stdout %q, stderr %q", cmd, r.code, r.stdout, r.stderr)
	}
	for _, text := range []string{"Question 1", "Looking 1", "· command  go test ./step1", "Answer 1"} {
		if !strings.Contains(r.stdout, text) {
			t.Errorf("%s does not print %q:\n%s", cmd, text, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "Question 0") {
		t.Errorf("%s prints turn 0 again:\n%s", cmd, r.stdout)
	}
	// With --json, the command goes on with --json.
	r = w.in(w.plain, "ai", "read", own, "--max-bytes", "20", "--json")
	if want := ui.AI("read-more", "devtools:"+own, "1", "summary", "20", "json"); strings.TrimSpace(r.stderr) != want ||
		!strings.HasSuffix(want, " --json") {
		t.Errorf("a cut read --json says %q, want %q", r.stderr, want)
	}
}

func TestAiReadOfALastTurnTooLongSaysOnlyALargerBudgetGivesMore(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	w.items(own,
		harness.Item{ID: "u0", Type: harness.ItemUser, Text: "Question 0"},
		harness.Item{ID: "f0", Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "Answer 0"},
		harness.Item{ID: "u1", Type: harness.ItemUser, Text: "Question 1"},
		harness.Item{ID: "f1", Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "A long answer to question 1"},
	)
	r := w.in(w.plain, "ai", "read", own, "--from-turn", "1", "--max-bytes", "15")
	if r.code != 0 || !strings.Contains(r.stdout, "Question 1") || strings.Contains(r.stdout, "question 1") {
		t.Fatalf("ai read --from-turn 1 --max-bytes 15 = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if want := ui.AI("read-turn-cut", strconv.Itoa(index.MaxReadBytes)); strings.TrimSpace(r.stderr) != want {
		t.Errorf("a cut last turn says %q, want %q", r.stderr, want)
	}
	r = w.in(w.plain, "ai", "read", own, "--from-turn", "1", "--max-bytes", "15", "--json")
	var doc aiReadDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || !doc.Truncated || doc.NextTurn != 0 {
		t.Errorf("ai read --json of a cut last turn = %+v, %v", doc, err)
	}
}

func TestAiReadMaxBytesCountsTheTextBeforeItsControlCharactersAreReplaced(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Odd bytes")
	w.items(own, harness.Item{ID: "u1", Type: harness.ItemUser, Text: strings.Repeat("\x01", 10)})
	// Ten bytes of text fit --max-bytes 10 whole; each is printed as a
	// replacement character of three bytes, which the budget does not
	// count, as it counts no heading or indentation.
	r := w.in(w.plain, "ai", "read", own, "--max-bytes", "10")
	if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, "  "+strings.Repeat("\uFFFD", 10)+"\n") {
		t.Fatalf("ai read --max-bytes 10 = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

// aiChildOf waits up to 10 s for a child of the process pid to appear in
// the process table and returns its pid.
func aiChildOf(t *testing.T, pid int) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		procs, err := platform.Procs()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range procs {
			if p.PPid == pid {
				return p.Pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no child of %d appeared", pid)
	return 0
}

func TestAnInterruptedSearchEndsItsCodexAppServer(t *testing.T) {
	w := newAIWorld(t)
	w.codex("ai-codex-stall.ndjson")
	// A conversation on codex, whose thread a text search reads.
	w.record(w.plain, "On codex", store.Segment{Harness: harness.Codex, HarnessSession: store.NewID()})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	devtools := filepath.Join(w.bin, "devtools")
	if err := os.Symlink(exe, devtools); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		sig  syscall.Signal
	}{
		{[]string{"ai", "search", "parser", "--scope", "all"}, syscall.SIGINT},
		{[]string{"ai", "search", "parser", "--scope", "all"}, syscall.SIGTERM},
	} {
		// The app-server ignores the end of its stdin, as a stalled one
		// would: only the group's SIGKILL ends it.
		cmd := exec.Command(devtools, c.args...)
		cmd.Dir, cmd.Env = w.plain, append(os.Environ(), aitest.ModeVar+"="+aitest.ModeIgnoreEOF)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		codex := aiChildOf(t, cmd.Process.Pid)
		if err := cmd.Process.Signal(c.sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			t.Fatalf("%v went on for 10 s after %v", c.args, c.sig)
		}
		if got, want := cmd.ProcessState.ExitCode(), 128+int(c.sig); got != want || stdout.Len() != 0 {
			t.Errorf("%v after %v exited %d, want %d; stdout %q, stderr %q", c.args, c.sig, got, want, stdout.String(), stderr.String())
		}
		// The CLI waited for its app-server to be reaped before it went:
		// the pid is free, not an orphan's.
		if err := syscall.Kill(codex, 0); err == nil {
			syscall.Kill(codex, syscall.SIGKILL) // the orphan, found a moment ago
			t.Errorf("%v left its app-server %d running after %v", c.args, codex, c.sig)
		}
	}
}

func TestAiReadRefusesAnUnknownRef(t *testing.T) {
	w := newAIWorld(t)
	changeCwd(t, w.main)
	id := store.NewID()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"ai", "read", "not-a-ref"}, ui.AI("not-a-ref", "not-a-ref")},
		{[]string{"ai", "read", "gemini:abc"}, ui.AI("not-a-ref", "gemini:abc")},
		{[]string{"ai", "read", "claude:../../etc/passwd"}, ui.AI("not-a-ref", "claude:../../etc/passwd")},
		// A session of Claude Code or a thread of Codex is no conversation.
		{[]string{"ai", "read", "claude:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, ui.AI("not-a-ref", "claude:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b")},
		{[]string{"ai", "read", "codex:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, ui.AI("not-a-ref", "codex:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b")},
		{[]string{"ai", "read", id}, ui.AI("no-record", id)},
		{[]string{"ai", "read", id, "--mode", "full"}, ui.AI("no-mode", "full")},
		{[]string{"ai", "read", id, "--from-turn", "-1"}, ui.AI("bad-from-turn")},
		{[]string{"ai", "read", id, "--max-bytes", "0"}, ui.AI("bad-max-bytes", strconv.Itoa(index.MaxReadBytes))},
	} {
		r := runCommand(c.args...)
		if r.code != 1 || r.stdout != "" || strings.TrimSpace(r.stderr) != c.want {
			t.Errorf("%v = %d, stdout %q, stderr %q; want %q", c.args, r.code, r.stdout, r.stderr, c.want)
		}
	}
}

func TestAiResumeWithoutAnIdNeedsATerminal(t *testing.T) {
	d := aiState(t)
	// TestMain makes the terminal /dev/null.
	if r := runCommand("ai", "resume"); r.code != 1 || strings.TrimSpace(r.stderr) != ui.Message("notty", "ai") || r.stdout != "" {
		t.Fatalf("ai resume without a terminal = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if r := runCommand("ai", "resume", "a", "b"); r.code != 1 || !strings.Contains(r.stderr, "usage: devtools ai resume [id]") {
		t.Fatalf("ai resume with two ids = %d, stderr %q", r.code, r.stderr)
	}
	if entries, _ := filepath.Glob(filepath.Join(d.Conversations(), "*")); len(entries) != 0 {
		t.Fatalf("the state directory holds %q", entries)
	}
}

// pickerOutput is the output of a picker under test, read while it runs.
type pickerOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *pickerOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *pickerOutput) has(s string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Contains(o.buf.String(), s)
}

// scriptPicker makes devtools ai resume run its picker on pipes at 80x24,
// with a terminal as far as the command can tell: it records the scopes
// the command offers, checks that the command's own search lists want
// ("" checks nothing),
// then searches with a scripted Search that answers with results, and
// types keys once the picker shows the first result's title.
func scriptPicker(t *testing.T, want string, results []index.Result, keys string) (scopes *[]index.ScopeKind, def *index.ScopeKind) {
	t.Helper()
	scopes, def = new([]index.ScopeKind), new(index.ScopeKind)
	savedTerminal, savedPick := aiTerminal, aiPick
	t.Cleanup(func() { aiTerminal, aiPick = savedTerminal, savedPick })
	aiTerminal = func() bool { return true }
	aiPick = func(ctx context.Context, o tui.PickOptions) (tui.Result, error) {
		*scopes, *def = o.Scopes, o.Default
		own, err := o.Search(ctx, "", o.Default, "", false)
		if err != nil {
			t.Errorf("the command's search: %v", err)
		}
		if want != "" && !slices.ContainsFunc(own.Items, func(r index.Result) bool { return r.Ref.ID == want }) {
			t.Errorf("the command's search lists %+v, without %s", own.Items, want)
		}
		o.Search = func(ctx context.Context, query string, scope index.ScopeKind, cursor string, archived bool) (index.Results, error) {
			return index.Results{Items: results}, nil
		}
		in, typing := io.Pipe()
		defer typing.Close()
		out := &pickerOutput{}
		o.In, o.Out, o.Width, o.Height = in, out, 80, 24
		go func() {
			deadline := time.Now().Add(10 * time.Second)
			for !out.has(results[0].Title) {
				if time.Now().After(deadline) {
					t.Errorf("the picker never showed %q", results[0].Title)
					typing.Close()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			io.WriteString(typing, keys)
		}()
		return tui.Pick(ctx, o)
	}
	return scopes, def
}

func TestAiResumeWithoutAnIdOpensThePicker(t *testing.T) {
	w := newAIWorld(t)
	mine := w.record(w.main, "Fix the lexer")

	// enter on a devtools conversation resumes it: one that is gone is
	// said to be gone, as ai resume <id> says.
	gone := store.NewID()
	scopes, def := scriptPicker(t, mine, []index.Result{
		{Ref: index.Ref{Source: index.SourceDevtools, ID: gone}, Harnesses: []harness.Name{harness.Claude}, Title: "A conversation since removed", Cwd: w.main},
	}, "\r")
	r := w.in(w.main, "ai", "resume")
	if r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("no-record", gone) {
		t.Fatalf("ai resume picking %s = %d, stdout %q, stderr %q", gone, r.code, r.stdout, r.stderr)
	}
	if want := []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll}; !slices.Equal(*scopes, want) || *def != index.ScopeWorktree {
		t.Fatalf("inside a worktree the picker offers %q from %q", *scopes, *def)
	}

	// esc leaves the picker and starts nothing; outside a project the
	// scopes are directory and all.
	scopes, def = scriptPicker(t, "", []index.Result{{Ref: index.Ref{Source: index.SourceDevtools, ID: gone}, Title: "Anything"}}, "\x1b")
	r = w.in(w.plain, "ai", "resume")
	if r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Fatalf("ai resume left with esc = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if want := []index.ScopeKind{index.ScopeDirectory, index.ScopeAll}; !slices.Equal(*scopes, want) || *def != index.ScopeDirectory {
		t.Fatalf("outside a project the picker offers %q from %q", *scopes, *def)
	}
}

func TestAiResumeInsideAPlainCheckoutOffersItsWorktreeAndProject(t *testing.T) {
	// A plain repository of the root, as the hub lists it: a .git
	// directory with a HEAD. From a directory inside it, the worktree is
	// the whole checkout, so the default scope holds what ran in a
	// directory beside the caller's.
	w := newAIWorld(t)
	scratch := filepath.Join(w.root, "scratch")
	sub, beside := filepath.Join(scratch, "sub", "deep"), filepath.Join(scratch, "beside")
	for _, d := range []string{filepath.Join(scratch, ".git"), sub, beside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	aiWrite(t, filepath.Join(scratch, ".git", "HEAD"), "ref: refs/heads/main\n")
	there := w.record(beside, "Run the benchmarks")
	scopes, def := scriptPicker(t, there, []index.Result{{Ref: index.Ref{Source: index.SourceDevtools, ID: there}, Title: "Run the benchmarks"}}, "\x1b")
	if r := w.in(sub, "ai", "resume"); r.code != 0 || r.stderr != "" {
		t.Fatalf("ai resume left with esc = %d, stderr %q", r.code, r.stderr)
	}
	if want := []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll}; !slices.Equal(*scopes, want) || *def != index.ScopeWorktree {
		t.Fatalf("inside a plain checkout the picker offers %q from %q", *scopes, *def)
	}
}

// aiMCPProcess starts `devtools ai mcp` as this test binary linked into
// bin under the name devtools, in dir, with env, and returns a function
// that sends a request and returns the result of its answer, or its error
// when wantErr, the standard input to close, and the process.
func aiMCPProcess(t *testing.T, bin, dir string, env []string) (call func(method, params string, wantErr bool) json.RawMessage, stdin io.Closer, cmd *exec.Cmd, stderr *lockedBuffer) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	devtools := filepath.Join(bin, "devtools")
	if _, err := os.Lstat(devtools); err != nil {
		if err := os.Symlink(exe, devtools); err != nil {
			t.Fatal(err)
		}
	}
	cmd = exec.Command(devtools, "ai", "mcp")
	cmd.Dir, cmd.Env = dir, env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr = &lockedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	id := 0
	call = func(method, params string, wantErr bool) json.RawMessage {
		t.Helper()
		id++
		if _, err := fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, params); err != nil {
			t.Fatal(err)
		}
		select {
		case l, ok := <-lines:
			var r struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if !ok || json.Unmarshal([]byte(l), &r) != nil || r.ID != id || (r.Error != nil) != wantErr {
				t.Fatalf("%s was answered %q (output ended: %v); stderr:\n%s", method, l, !ok, stderr)
			}
			if wantErr {
				return r.Error
			}
			return r.Result
		case <-time.After(30 * time.Second):
			t.Fatalf("%s was not answered within 30 s; stderr:\n%s", method, stderr)
		}
		return nil
	}
	return call, in, cmd, stderr
}

// lockedBuffer is the process's stderr as the test reads it: os/exec
// copies the pipe into it on a goroutine of its own, which may still write
// after the test got the reply it waited for, so Write and String take the
// same lock.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// toolText is the text and the structured content of a tools/call result.
func toolText(t *testing.T, raw json.RawMessage) (string, map[string]any) {
	t.Helper()
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured map[string]any `json:"structuredContent"`
		IsError    bool           `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.IsError || len(res.Content) != 1 || res.Content[0].Type != "text" {
		t.Fatalf("a tool's result is %s", raw)
	}
	return res.Content[0].Text, res.Structured
}

func TestAiMcpServesTheToolsWithoutACredential(t *testing.T) {
	// A claude or codex the user configured starts devtools ai mcp in its
	// own directory, with the user's environment: here a temp HOME and
	// state, the workspace root of the world, and no credential.
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	w.items(own,
		harness.Item{ID: "u1", Type: harness.ItemUser, Text: "Why does the parser fail?"},
		harness.Item{ID: "a1", Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "A missing case. Fixed it."},
	)
	w.claude("", w.feat, "Work on feat", "Done.")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, aiCredVar+"=") {
			env = append(env, kv)
		}
	}
	call, stdin, cmd, stderr := aiMCPProcess(t, w.bin, w.main, env)

	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct{ Name, Version string }
		Instructions    string `json:"instructions"`
	}
	if err := json.Unmarshal(call("initialize", `{"protocolVersion":"2025-11-25"}`, false), &init); err != nil ||
		init.ProtocolVersion != "2025-11-25" || init.ServerInfo.Name != "devtools" || init.Instructions == "" {
		t.Fatalf("initialize = %+v, %v", init, err)
	}
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Annotations struct {
				ReadOnlyHint bool `json:"readOnlyHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(call("tools/list", `{}`, false), &list); err != nil || len(list.Tools) != 10 {
		t.Fatalf("tools/list = %+v, %v", list, err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		// Every tool only reads but the spawn, which starts a conversation,
		// and the send and the interrupt, which change what one does;
		// worktree_diff writes only unreachable git objects.
		writes := tool.Name == tools.NameSpawn || tool.Name == tools.NameSend || tool.Name == tools.NameInterrupt
		if tool.Annotations.ReadOnlyHint == writes {
			t.Errorf("the tool %s is marked read-only %v", tool.Name, tool.Annotations.ReadOnlyHint)
		}
	}
	if want := []string{
		tools.NameSearch, tools.NameRead, tools.NameHarnesses, tools.NameSpawn, tools.NameStatus, tools.NameWait,
		tools.NameWorktrees, tools.NameDiff, tools.NameSend, tools.NameInterrupt,
	}; !slices.Equal(names, want) {
		t.Errorf("tools/list lists %v, want %v", names, want)
	}

	// The default scope is the worktree the server runs in: only the
	// conversation of main, named with its machine; Codex is not on PATH,
	// and a notice says so.
	text, sc := toolText(t, call("tools/call", `{"name":"conversations_search","arguments":{}}`, false))
	convs, _ := sc["conversations"].([]any)
	if len(convs) != 1 || sc["scope"] != "worktree" || sc["untrusted"] != true || sc["machine"] == "" {
		t.Fatalf("the search in main = %v", sc)
	}
	first := convs[0].(map[string]any)
	ref := first["ref"].(map[string]any)
	if ref["source"] != "devtools" || ref["id"] != own || first["title"] != "Fix the parser" || first["machine"] != "recorded-box" {
		t.Errorf("the search found %v", first)
	}
	if !strings.Contains(text, "untrusted") || !strings.Contains(text, "```json\n") {
		t.Errorf("the search's text is not fenced as untrusted:\n%s", text)
	}

	// The ref reads back as the conversation.
	args, _ := json.Marshal(map[string]any{"ref": ref, "mode": "summary"})
	text, sc = toolText(t, call("tools/call", `{"name":"conversation_read","arguments":`+string(args)+`}`, false))
	turns, _ := sc["turns"].([]any)
	if len(turns) != 2 || sc["untrusted"] != true || !strings.Contains(text, "A missing case. Fixed it.") {
		t.Errorf("the read = %v\n%s", sc, text)
	}

	// Strict input: an unknown field is the caller's error, -32602.
	var bad struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(call("tools/call", `{"name":"conversations_search","arguments":{"sort":"old"}}`, true), &bad); err != nil ||
		bad.Code != -32602 || !strings.Contains(bad.Message, `"sort"`) {
		t.Errorf("an unknown field = %+v, %v", bad, err)
	}

	stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("devtools ai mcp at EOF: %v\n%s", err, stderr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("devtools ai mcp did not exit at EOF")
	}
}

// aiFakeClaudeIdle writes a transcript in which fake-claude answers
// initialize and then waits for its input to end, and returns its path:
// a harness that runs as long as its host and takes no turn.
func aiFakeClaudeIdle(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "ai", "harness", "claude", "testdata", "text-turn.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "> ") && strings.Contains(l, `"type":"user"`) {
			break
		}
		lines = append(lines, l)
	}
	path := filepath.Join(dir, "claude-idle.ndjson")
	aiWrite(t, path, strings.Join(append(lines, `# {"eof":true}`, `# {"exit":0}`), "\n")+"\n")
	return path
}

// blockingTools runs the host's tools, but harnesses_list waits for its
// cancellation and says when it started and when it was cancelled.
type blockingTools struct {
	tools              *tools.Tools
	started, cancelled chan struct{}
}

func (b *blockingTools) Run(ctx context.Context, c tools.Caller, name string, args json.RawMessage) (tools.Result, error) {
	if name != tools.NameHarnesses {
		return b.tools.Run(ctx, c, name, args)
	}
	close(b.started)
	<-ctx.Done()
	close(b.cancelled)
	return tools.Result{}, ctx.Err()
}

// aiHostOnFakeClaude starts a host of a new conversation in w.main on
// fake-claude, its MCP server this test binary as devtools in w.bin and
// its tools ts, and returns the host and the environment its harness
// gives the MCP server: this process's, with the env of the server's
// entry in claude's --mcp-config.
func aiHostOnFakeClaude(t *testing.T, w *aiWorld, ts host.ToolRunner) (*host.Host, []string) {
	t.Helper()
	aitest.Link(t, w.bin)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	devtools := filepath.Join(w.bin, "devtools")
	if err := os.Symlink(exe, devtools); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(w.base, "fake.log")
	t.Cleanup(func() {
		if got := aitest.FakeLog(t, log); got != "" {
			t.Errorf("fake-claude failed:\n%s", got)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := host.Start(ctx, host.Options{
		Dir: w.state, Harness: harness.Claude, Cwd: w.main, Machine: "test",
		Env:        append(os.Environ(), aitest.TranscriptVar(harness.Claude)+"="+aiFakeClaudeIdle(t, w.base), aitest.LogVar+"="+log),
		MCPCommand: devtools, Tools: ts, Signals: make(chan os.Signal, 1), Log: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Stop()
		<-h.Done()
	})
	rf, err := store.ReadRunFile(w.state.RunPath(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(rf.HarnessArgv, "--mcp-config")
	if i < 0 || i+1 >= len(rf.HarnessArgv) {
		t.Fatalf("claude runs without --mcp-config: %q", rf.HarnessArgv)
	}
	raw, err := os.ReadFile(rf.HarnessArgv[i+1])
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	srv := cfg.MCPServers["devtools"]
	if srv.Command != devtools || !slices.Equal(srv.Args, []string{"ai", "mcp"}) || srv.Env[aiCredVar] == "" || srv.Env[wire.EnvEndpoint] != h.Socket() {
		t.Fatalf("claude's --mcp-config holds %s", raw)
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "DEVTOOLS_AI_") {
			env = append(env, kv)
		}
	}
	for k, v := range srv.Env {
		env = append(env, k+"="+v)
	}
	return h, env
}

// withEnv returns env with the variable name set to value.
func withEnv(env []string, name, value string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
	return append(out, name+"="+value)
}

func TestAiMcpWithACredentialForwardsToTheHost(t *testing.T) {
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	other := w.record(w.feat, "Port the lexer")
	// The host's index names its machine, so that a result shows where
	// the tool ran: in the host, not in the MCP process.
	ix := &index.Index{Dir: w.state, Home: w.home, Roots: []string{w.root}, Machine: "the-host",
		Codex: index.CodexApp{Spawner: proc.Spawner{}, Env: os.Environ()}}
	ts := &blockingTools{tools: &tools.Tools{Index: ix}, started: make(chan struct{}), cancelled: make(chan struct{})}
	h, env := aiHostOnFakeClaude(t, w, ts)

	// The harness starts its server in a directory of its own: the scope
	// comes from the conversation's, the host's worktree, all the same.
	call, stdin, cmd, stderr := aiMCPProcess(t, w.bin, w.plain, env)
	if e := call("server/discover", `{}`, true); !strings.Contains(string(e), "-32601") {
		t.Fatalf("server/discover = %s", e)
	}
	call("initialize", `{"protocolVersion":"2025-06-18"}`, false)
	text, sc := toolText(t, call("tools/call", `{"name":"conversations_search","arguments":{},"_meta":{"threadId":"t1"}}`, false))
	if sc["scope"] != "worktree" || sc["machine"] != "the-host" || strings.HasPrefix(text, "Note:") {
		t.Fatalf("the search through the host = %v\n%s", sc, text)
	}
	found := map[string]bool{}
	for _, c := range sc["conversations"].([]any) {
		cv := c.(map[string]any)
		found[cv["ref"].(map[string]any)["id"].(string)] = true
		if cv["cwd"] != w.main || cv["worktree"] != "proj/main" {
			t.Errorf("the search in the host's worktree found %v", cv)
		}
	}
	if !found[own] || !found[h.ID()] || found[other] {
		t.Fatalf("the search found %v; want %s and the host's own %s, not %s", found, own, h.ID(), other)
	}

	// A call the harness cancels closes its connection, which cancels the
	// tool in the host.
	in := stdin.(io.Writer)
	fmt.Fprintf(in, `{"jsonrpc":"2.0","id":100,"method":"tools/call","params":{"name":"harnesses_list","arguments":{}}}`+"\n")
	select {
	case <-ts.started:
	case <-time.After(10 * time.Second):
		t.Fatalf("harnesses_list did not reach the host; stderr:\n%s", stderr)
	}
	fmt.Fprintf(in, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":100,"reason":"timed out"}}`+"\n")
	select {
	case <-ts.cancelled:
	case <-time.After(10 * time.Second):
		t.Fatalf("the cancelled call still runs in the host; stderr:\n%s", stderr)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("devtools ai mcp at EOF: %v\n%s", err, stderr)
	}

	// The credential of an earlier harness session is refused by the
	// host: the tools then run in the MCP process, and the result says so.
	call, _, _, _ = aiMCPProcess(t, w.bin, w.main, withEnv(env, aiCredVar, "c2VjcmV0"))
	call("initialize", `{"protocolVersion":"2025-06-18"}`, false)
	text, sc = toolText(t, call("tools/call", `{"name":"conversations_search","arguments":{}}`, false))
	if !strings.HasPrefix(text, "Note: devtools could not reach this conversation (") || sc["machine"] == "the-host" || sc["scope"] != "worktree" {
		t.Fatalf("the search with a refused credential = %v\n%s", sc, text)
	}
}

func TestAiMcpWithoutAnEndpointRunsTheToolsItself(t *testing.T) {
	// The conversation of the credential has no endpoint (its socket path
	// was too long): nothing to dial, so the read-only tools run here.
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	env := withEnv(withEnv(os.Environ(), aiCredVar, "c2VjcmV0"), wire.EnvEndpoint, "")
	call, _, _, stderr := aiMCPProcess(t, w.bin, w.main, env)
	call("initialize", `{"protocolVersion":"2025-11-25"}`, false)
	text, sc := toolText(t, call("tools/call", `{"name":"conversations_search","arguments":{}}`, false))
	note := ui.AI("mcp-local", ui.AI("mcp-no-endpoint"))
	convs, _ := sc["conversations"].([]any)
	if !strings.HasPrefix(text, note+"\n\n") || len(convs) != 1 || convs[0].(map[string]any)["ref"].(map[string]any)["id"] != own {
		t.Fatalf("the search without an endpoint = %v\n%s", sc, text)
	}
	if !strings.Contains(stderr.String(), "conversations_search runs in this process") {
		t.Errorf("the log does not say where the tool ran:\n%s", stderr)
	}
	// A spawn, a send and an interrupt are not: they could not be tied to
	// the conversation, its depth, its children and its descendants, and
	// nothing is written or sent for them.
	child := w.record(w.main, "A child")
	ref := `{"source":"devtools","id":"` + child + `"}`
	for _, c := range []struct{ name, args string }{
		{tools.NameSpawn, `{"harness":"claude","prompt":"hold"}`},
		{tools.NameSend, `{"ref":` + ref + `,"text":"more","delivery":"queue"}`},
		{tools.NameInterrupt, `{"ref":` + ref + `}`},
	} {
		raw := call("tools/call", `{"name":"`+c.name+`","arguments":`+c.args+`}`, false)
		var res struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		}
		if err := json.Unmarshal(raw, &res); err != nil || !res.IsError || len(res.Content) != 1 ||
			res.Content[0].Text != ui.AI("mcp-no-write", c.name, ui.AI("mcp-no-endpoint")) {
			t.Fatalf("%s without an endpoint = %s", c.name, raw)
		}
	}
	if list, err := w.state.SpawnSpecs(); err != nil || len(list) != 0 {
		t.Fatalf("the refused spawn wrote the specs %v (%v)", list, err)
	}
}

func TestAiMcpWithACredentialStartsAndForwardsWhateverItsOwnConfigSays(t *testing.T) {
	// Codex gives the server only the variables env_vars names, so its
	// config may be the default one, which here does not load: the host
	// has its own index, and the server answers initialize and forwards
	// every call all the same. Only a call that falls back to this process
	// needs the config, and it fails alone, saying why.
	w := newAIWorld(t)
	own := w.record(w.main, "Fix the parser")
	ix := &index.Index{Dir: w.state, Home: w.home, Roots: []string{w.root}, Machine: "the-host",
		Codex: index.CodexApp{Spawner: proc.Spawner{}, Env: os.Environ()}}
	_, env := aiHostOnFakeClaude(t, w, &tools.Tools{Index: ix})
	bad := filepath.Join(w.base, "bad-config")
	aiWrite(t, bad, "no-such-directive at all\n")
	env = withEnv(env, "DEVTOOLS_CONFIG", bad)

	call, stdin, cmd, stderr := aiMCPProcess(t, w.bin, w.plain, env)
	call("initialize", `{"protocolVersion":"2025-11-25"}`, false)
	_, sc := toolText(t, call("tools/call", `{"name":"conversations_search","arguments":{}}`, false))
	convs, _ := sc["conversations"].([]any)
	found := false
	for _, c := range convs {
		found = found || c.(map[string]any)["ref"].(map[string]any)["id"] == own
	}
	if sc["machine"] != "the-host" || !found {
		t.Fatalf("the search through the host = %v", sc)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("devtools ai mcp at EOF: %v\n%s", err, stderr)
	}

	// A refused credential falls back to this process, whose config does
	// not load: the call fails with both reasons, and the server goes on.
	call, _, _, stderr = aiMCPProcess(t, w.bin, w.main, withEnv(env, aiCredVar, "c2VjcmV0"))
	call("initialize", `{"protocolVersion":"2025-11-25"}`, false)
	var res struct {
		Content []struct{ Text string } `json:"content"`
		IsError bool                    `json:"isError"`
	}
	raw := call("tools/call", `{"name":"conversations_search","arguments":{}}`, false)
	if err := json.Unmarshal(raw, &res); err != nil || !res.IsError || len(res.Content) != 1 ||
		!strings.Contains(res.Content[0].Text, "could not reach this conversation") || !strings.Contains(res.Content[0].Text, "bad-config") {
		t.Fatalf("a fallback whose config does not load = %s", raw)
	}
	call("tools/list", `{}`, false)
	if !strings.Contains(stderr.String(), "conversations_search cannot run in this process") {
		t.Errorf("the log does not say the tool could not run:\n%s", stderr)
	}
}

// aiLiveEnvVars are the variables a Codex user names in env_vars of
// [mcp_servers.devtools], as the README says: Codex starts an MCP server
// with a fixed allowlist of its own environment (HOME, PATH and a few
// more, docs/ai-p0-results.md) and the names of env_vars, so without them
// devtools ai mcp would fall back to the default state and config.
var aiLiveEnvVars = []string{"DEVTOOLS_AI_STATE", "XDG_STATE_HOME", "DEVTOOLS_CONFIG", "XDG_CONFIG_HOME", "DEVTOOLS_ROOT"}

// aiLiveCall is one call of a devtools tool a live harness made: its
// name without the server's prefix, whether it ended without an error, and
// what it returned, every text of it and its JSON, with the white space
// taken out, for the checks to find their markers in however the harness
// shows the result.
type aiLiveCall struct {
	tool   string
	ok     bool
	result string
}

// aiLiveText is every string of v and v as JSON, without white space.
func aiLiveText(v any) string {
	var b strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			b.WriteString(v)
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	walk(v)
	raw, _ := json.Marshal(v)
	b.Write(raw)
	return strings.Join(strings.Fields(b.String()), "")
}

// aiLiveClaudeCalls are the devtools calls of claude -p's stream-json
// events: each tool_use of an assistant message matched by its id to the
// tool_result of a user message.
func aiLiveClaudeCalls(t *testing.T, out []byte) []aiLiveCall {
	t.Helper()
	names := map[string]string{}
	var calls []aiLiveCall
	for _, l := range strings.Split(string(out), "\n") {
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(l), &ev) != nil || (ev.Type != "assistant" && ev.Type != "user") {
			continue
		}
		var blocks []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			ToolUseID string `json:"tool_use_id"`
			IsError   bool   `json:"is_error"`
			Content   any    `json:"content"`
		}
		if json.Unmarshal(ev.Message.Content, &blocks) != nil {
			continue
		}
		for _, bl := range blocks {
			switch {
			case bl.Type == "tool_use" && strings.HasPrefix(bl.Name, "mcp__devtools__"):
				names[bl.ID] = strings.TrimPrefix(bl.Name, "mcp__devtools__")
			case bl.Type == "tool_result" && names[bl.ToolUseID] != "":
				calls = append(calls, aiLiveCall{tool: names[bl.ToolUseID], ok: !bl.IsError, result: aiLiveText(bl.Content)})
				delete(names, bl.ToolUseID)
			}
		}
	}
	for id, name := range names {
		t.Errorf("claude's call %s of %s has no result", id, name)
	}
	return calls
}

// aiLiveCodexCalls are the devtools calls of codex exec --json's events:
// each mcp_tool_call item as it completed, ok when its status is completed
// and it has no error.
func aiLiveCodexCalls(t *testing.T, out []byte) []aiLiveCall {
	t.Helper()
	started := map[string]string{}
	var calls []aiLiveCall
	for _, l := range strings.Split(string(out), "\n") {
		var ev struct {
			Type string `json:"type"`
			Item struct {
				ID     string `json:"id"`
				Type   string `json:"type"`
				Server string `json:"server"`
				Tool   string `json:"tool"`
				Status string `json:"status"`
				Result any    `json:"result"`
				Error  any    `json:"error"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(l), &ev) != nil || ev.Item.Type != "mcp_tool_call" || ev.Item.Server != "devtools" {
			continue
		}
		switch ev.Type {
		case "item.started":
			started[ev.Item.ID] = ev.Item.Tool
		case "item.completed":
			delete(started, ev.Item.ID)
			calls = append(calls, aiLiveCall{tool: ev.Item.Tool, ok: ev.Item.Status == "completed" && ev.Item.Error == nil && ev.Item.Result != nil,
				result: aiLiveText(ev.Item.Result)})
		}
	}
	for id, name := range started {
		t.Errorf("codex's call %s of %s never completed", id, name)
	}
	return calls
}

// TestAiMcpFromTheInstalledClaudeAndCodex runs the claude and the codex of
// the developer's PATH, logged in as the developer, against devtools ai
// mcp (this test binary as devtools), as a user who configured it would.
// It costs a turn of each and needs both logged in, so it runs only with
// DEVTOOLS_AI_LIVE=1. The configuration is given on the command line only
// (claude --mcp-config with --strict-mcp-config, codex -c
// mcp_servers.devtools.*), so the settings under ~/.claude and ~/.codex are
// read as they are and never written.
//
// The state directory and the config are not the default ones: both come
// from DEVTOOLS_AI_STATE and DEVTOOLS_CONFIG, which Codex passes only by
// env_vars. Each harness must search for a conversation recorded there,
// in the worktree it runs in, read it, and list the harnesses, and each
// call must end with a result that holds what the tool returns.
func TestAiMcpFromTheInstalledClaudeAndCodex(t *testing.T) {
	if os.Getenv("DEVTOOLS_AI_LIVE") != "1" {
		t.Skip("set DEVTOOLS_AI_LIVE=1 to run claude and codex against devtools ai mcp")
	}
	// TestMain keeps the developer's PATH after its own refusing tmux, so
	// claude and codex are found as the developer's shell finds them.
	for _, name := range []string{"claude", "codex"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Fatalf("%s is not on PATH: %v", name, err)
		}
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A workspace root named only by the config, with the bare-layout
	// project proj and its worktree main, the harnesses' directory; and a
	// conversation recorded in main in a state directory of its own.
	w := &aiWorld{t: t, base: base, root: filepath.Join(base, "ws"), bin: filepath.Join(base, "bin"),
		state: store.At(filepath.Join(testkit.ShortTempDir(t), "ai")), clock: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	w.main = filepath.Join(w.root, "proj", "main")
	for _, d := range []string{filepath.Join(w.root, "proj", ".bare", "objects"), w.main, w.bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.state.Make(); err != nil {
		t.Fatal(err)
	}
	aiWrite(t, filepath.Join(w.root, "proj", ".bare", "HEAD"), "ref: refs/heads/main\n")
	aiWrite(t, filepath.Join(w.main, ".git"), "gitdir: ../.bare/worktrees/main\n")
	config := filepath.Join(base, "config")
	aiWrite(t, config, "root "+w.root+"\n")
	const word = "quokkaparser"
	own := w.record(w.main, "Fix the "+word)
	w.items(own,
		harness.Item{ID: "u1", Type: harness.ItemUser, Text: "Why does the " + word + " fail?"},
		harness.Item{ID: "a1", Type: harness.ItemAgent, Phase: harness.PhaseFinal, Text: "A missing case in the lexer. Fixed it."},
	)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	devtools := filepath.Join(w.bin, "devtools")
	if err := os.Symlink(exe, devtools); err != nil {
		t.Fatal(err)
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "DEVTOOLS_AI_") || strings.HasPrefix(kv, "DEVTOOLS_ROOT=") || strings.HasPrefix(kv, "DEVTOOLS_CONFIG=")
	})
	env = append(env, "PATH="+w.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		store.EnvState+"="+w.state.Root(), "DEVTOOLS_CONFIG="+config)
	prompt := "Use the tools of the devtools MCP server, one call at a time, in this order. " +
		"First call conversations_search with the arguments {\"query\": \"" + word + "\"}. " +
		"Then call conversation_read with the mode summary and the ref of the conversation it found whose " +
		"source is devtools and whose title is \"Fix the " + word + "\" (the search also finds this session). " +
		"Then call harnesses_list with no arguments. Then answer with the word done."

	// check checks the calls of one harness: one successful call of each
	// tool, each with what the tool returns.
	check := func(t *testing.T, calls []aiLiveCall, out []byte) {
		t.Helper()
		want := map[string][]string{
			tools.NameSearch:    {own, `"scope":"worktree"`, `"untrusted":true`},
			tools.NameRead:      {"Amissingcaseinthelexer.Fixedit.", `"untrusted":true`},
			tools.NameHarnesses: {`"harnesses":[`, `"harness":"claude"`, `"harness":"codex"`},
		}
		done := map[string]bool{}
		for _, c := range calls {
			markers, known := want[c.tool]
			switch {
			case !known:
				t.Errorf("a call of %s, which is no tool asked for", c.tool)
			case !c.ok:
				t.Errorf("the call of %s failed: %s", c.tool, c.result)
			default:
				for _, m := range markers {
					if !strings.Contains(c.result, m) {
						t.Errorf("the result of %s lacks %s: %s", c.tool, m, c.result)
					}
				}
				done[c.tool] = true
			}
		}
		for name := range want {
			if !done[name] {
				t.Errorf("no successful call of %s", name)
			}
		}
		if t.Failed() {
			t.Logf("the harness's events:\n%s", out)
		}
	}

	t.Run("claude", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "mcp.json")
		b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"devtools": map[string]any{
			"type": "stdio", "command": devtools, "args": []string{"ai", "mcp"},
		}}})
		if err := os.WriteFile(cfg, b, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		allowed := "mcp__devtools__" + tools.NameSearch + ",mcp__devtools__" + tools.NameRead + ",mcp__devtools__" + tools.NameHarnesses
		cmd := exec.CommandContext(ctx, "claude", "-p", "--output-format", "stream-json", "--verbose",
			"--mcp-config", cfg, "--strict-mcp-config", "--allowedTools", allowed, "--model", "haiku", prompt)
		cmd.Dir, cmd.Env = w.main, env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("claude: %v\n%s", err, out)
		}
		check(t, aiLiveClaudeCalls(t, out), out)
	})
	t.Run("codex", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		vars, _ := json.Marshal(aiLiveEnvVars)
		cmd := exec.CommandContext(ctx, "codex", "exec", "--json", "--skip-git-repo-check",
			"-c", "mcp_servers.devtools.command="+strconv.Quote(devtools),
			"-c", `mcp_servers.devtools.args=["ai","mcp"]`,
			"-c", "mcp_servers.devtools.env_vars="+string(vars),
			"-c", "mcp_servers.devtools.tool_timeout_sec=900",
			"-c", `approval_policy="never"`, "-s", "read-only", prompt)
		cmd.Dir, cmd.Env = w.main, env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("codex: %v\n%s", err, out)
		}
		check(t, aiLiveCodexCalls(t, out), out)
	})
}

// aiAsDevtools is the helper that makes this test binary devtools itself
// when it is started by a path that does not end in devtools: the
// headless launcher of a spawn starts os.Executable, which is the link
// devtools on macOS but the test binary it points at on Linux.
const aiAsDevtools = "ai-devtools"

func init() {
	testkit.RegisterHelper(aiAsDevtools, func(args []string) int { return Run(args, os.Stdout, os.Stderr) })
}

func TestAiMcpWithoutACredentialCanSpawnAChildWithNoParent(t *testing.T) {
	// An external caller: a devtools ai mcp without a credential, as a
	// claude or codex the user configured starts it, in main. No devtools
	// server runs, so the child is spawned headless, as devtools ai host
	// <id> of this test binary, on fake-claude playing a text turn.
	w := newAIWorld(t)
	aitest.Link(t, w.bin)
	raw, err := os.ReadFile(filepath.Join("..", "ai", "harness", "claude", "testdata", "text-turn.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(w.base, "claude.ndjson")
	aiWrite(t, transcript, string(raw))
	log := filepath.Join(w.base, "fake.log")
	t.Cleanup(func() {
		if got := aitest.FakeLog(t, log); got != "" {
			t.Errorf("fake-claude failed:\n%s", got)
		}
	})
	_, helper := testkit.HelperCommand(aiAsDevtools)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, aiCredVar+"=") {
			env = append(env, kv)
		}
	}
	env = append(append(env, helper...), aitest.TranscriptVar(harness.Claude)+"="+transcript, aitest.LogVar+"="+log, "GORACE=atexit_sleep_ms=0")
	call, _, _, stderr := aiMCPProcess(t, w.bin, w.main, env)
	call("initialize", `{"protocolVersion":"2025-11-25"}`, false)

	prompt := "Reply with exactly the word pong and nothing else."
	text, sc := toolText(t, call("tools/call", `{"name":"conversation_spawn","arguments":{"harness":"claude","prompt":"`+prompt+`"}}`, false))
	ref, _ := sc["ref"].(map[string]any)
	id, _ := ref["id"].(string)
	if !store.Valid(id) {
		t.Fatalf("the spawn returned %v\n%s\nstderr:\n%s", sc, text, stderr)
	}
	t.Cleanup(func() {
		r, ok := w.state.LiveRun(id)
		if !ok {
			return
		}
		syscall.Kill(r.Pid, syscall.SIGTERM)
		testkit.Eventually(t, 10*time.Second, "the end of the spawned conversation", func() bool {
			start, err := platform.StartTime(r.Pid)
			return err != nil || start != r.HostStart
		})
	})
	if ref["source"] != "devtools" || sc["depth"] != float64(1) || sc["turn"] == "" || sc["machine"] == "" {
		t.Fatalf("the spawn returned %v", sc)
	}
	// The child records no parent: the caller is no conversation.
	rec, err := w.state.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Origin != store.OriginSpawn || rec.Parent != "" || rec.Depth != 1 || rec.Cwd != w.main || string(rec.SpawnTurn) != sc["turn"] {
		t.Fatalf("the child's record says %+v", rec)
	}
	// The caller waits for the turn and reads its answer.
	args, _ := json.Marshal(map[string]any{"refs": []any{ref}, "until": "done", "timeout_s": 30})
	text, sc = toolText(t, call("tools/call", `{"name":"conversation_wait","arguments":`+string(args)+`}`, false))
	convs, _ := sc["conversations"].([]any)
	if len(convs) != 1 || sc["timed_out"] != false {
		t.Fatalf("the wait returned %v", sc)
	}
	got := convs[0].(map[string]any)
	if got["status"] != "idle" || got["final_message"] != "pong" || got["turn"] != string(rec.SpawnTurn) || got["live"] != true {
		t.Fatalf("the wait returned %v\n%s", got, text)
	}
}

func TestTheViewOfAConversationListsItsLiveChildrenAndAttachesToThem(t *testing.T) {
	w := newAIWorld(t)
	h, _ := aiHostOnFakeClaude(t, w, nil)
	// A child of the running conversation, whose host is a live process
	// of the test's (its parent, with the start time the host would have
	// recorded), and one whose host has gone.
	up := os.Getppid()
	upStart, err := platform.StartTime(up)
	if err != nil {
		t.Skipf("no start time of the parent process: %v", err)
	}
	now := w.tick()
	child, gone := store.NewID(), store.NewID()
	for _, id := range []string{child, gone} {
		r := &store.Record{ID: id, Parent: h.ID(), Depth: 1, Title: "Write the release notes", Origin: store.OriginSpawn,
			Created: now, Updated: now, StatusLast: "blocked", Segments: []store.Segment{{Harness: harness.Codex}}}
		if err := w.state.WriteRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.state.WriteRunFile(up, store.RunFile{ID: child, Key: store.Key(child), Gen: 1, HostStart: upStart}); err != nil {
		t.Fatal(err)
	}
	if err := w.state.WriteRunFile(1<<30, store.RunFile{ID: gone, Key: store.Key(gone), Gen: 1, HostStart: upStart}); err != nil {
		t.Fatal(err)
	}

	// devtools ai resume of the running conversation gives its view the
	// sidebar.
	savedTerminal, savedView := aiTerminal, aiView
	t.Cleanup(func() { aiTerminal, aiView = savedTerminal, savedView })
	aiTerminal = func() bool { return true }
	var view tui.Options
	var snapID string
	aiView = func(ctx context.Context, o tui.Options) (tui.Result, error) {
		view, snapID = o, o.Conv.Snapshot().ID
		return tui.Result{}, nil
	}
	if r := runCommand("ai", "resume", h.ID()); r.code != 0 {
		t.Fatalf("ai resume = %d, stderr %q", r.code, r.stderr)
	}
	if view.Children == nil || view.Attach == nil {
		t.Fatal("the view of a running conversation has no sidebar")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if snapID != h.ID() {
		t.Fatalf("the view's conversation has the id %q, want %s", snapID, h.ID())
	}
	source := view.Children(ctx, snapID)
	kids, err := source.List(ctx)
	want := []tui.Child{{ID: child, Harness: harness.Codex, Status: aiconv.Blocked, Title: "Write the release notes"}}
	if err != nil || !slices.Equal(kids, want) {
		t.Fatalf("Children = %+v, %v; want %+v", kids, err, want)
	}

	// Attach opens a conversation over its endpoint, and refuses one
	// without a live endpoint.
	c, err := view.Attach(ctx, h.ID())
	if err != nil {
		t.Fatal(err)
	}
	r, ok := c.(*wire.Remote)
	if !ok || r.Snapshot().ID != h.ID() {
		t.Fatalf("Attach opened %T", c)
	}
	r.Close()
	if c, err := view.Attach(ctx, child); err == nil || c != nil || !strings.Contains(err.Error(), ui.AI("not-attachable", child)) {
		t.Fatalf("Attach of a child without an endpoint = %v, %v", c, err)
	}
	// Nor does it start a second host of a conversation without a record.
	unknown := store.NewID()
	if c, err := view.Attach(ctx, unknown); err == nil || c != nil || !strings.Contains(err.Error(), ui.AI("no-record", unknown)) {
		t.Fatalf("Attach of a conversation without a record = %v, %v", c, err)
	}
	// The host goes on after its view's attach closed.
	select {
	case <-h.Done():
		t.Fatal("the host ended with the attach")
	case <-time.After(50 * time.Millisecond):
	}

	// A canceled poll lists nothing.
	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := source.List(done); err == nil {
		t.Fatal("a canceled poll listed the children")
	}
}

func TestOpeningAChildWhoseHostHasEndedStartsAHeadlessHostOfIt(t *testing.T) {
	w := newAIWorld(t)
	aitest.Link(t, w.bin)
	fakeLog := filepath.Join(w.base, "fake.log")
	t.Cleanup(func() {
		if got := aitest.FakeLog(t, fakeLog); got != "" {
			t.Errorf("fake-claude failed:\n%s", got)
		}
	})
	_, helper := testkit.HelperCommand(aiAsDevtools)
	for _, kv := range helper {
		name, value, _ := strings.Cut(kv, "=")
		t.Setenv(name, value)
	}
	t.Setenv(aitest.TranscriptVar(harness.Claude), aiFakeClaudeIdle(t, w.base))
	t.Setenv(aitest.LogVar, fakeLog)
	t.Setenv("DEVTOOLS_INHIBIT_SLEEP", "0")
	child := w.record(w.main, "a child", store.Segment{Harness: harness.Claude, HarnessSession: store.NewID()})
	if _, live := w.state.LiveRun(child); live {
		t.Fatal("the child has a host already")
	}

	c, err := aiAttach(w.state)(t.Context(), child)
	t.Cleanup(func() {
		r, ok := w.state.LiveRun(child)
		if !ok {
			return
		}
		syscall.Kill(r.Pid, syscall.SIGTERM)
		testkit.Eventually(t, 10*time.Second, "the end of the child's host", func() bool {
			start, err := platform.StartTime(r.Pid)
			return err != nil || start != r.HostStart
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	remote, ok := c.(*wire.Remote)
	if !ok || remote.Snapshot().ID != child {
		t.Fatalf("Attach opened %T", c)
	}
	first, _ := w.state.LiveRun(child)
	remote.Close()

	// The host is the child's from then on: opening it again attaches to
	// the same one.
	c, err = aiAttach(w.state)(t.Context(), child)
	if err != nil {
		t.Fatal(err)
	}
	c.(*wire.Remote).Close()
	if again, ok := w.state.LiveRun(child); !ok || again.Pid != first.Pid {
		t.Fatalf("the child's host is %d after a second attach, was %d", again.Pid, first.Pid)
	}
}

func TestOpeningAnEndedChildBeyondTheLimitsSaysWhyAtOnce(t *testing.T) {
	w := newAIWorld(t)
	// A parent with one live child, the most its limit allows, and one
	// whose host has ended.
	config := filepath.Join(w.base, "config")
	aiWrite(t, config, "ai-spawn 4 1 32\n")
	t.Setenv("DEVTOOLS_CONFIG", config)
	up := os.Getppid()
	upStart, err := platform.StartTime(up)
	if err != nil {
		t.Skipf("no start time of the parent process: %v", err)
	}
	parent, live, ended := store.NewID(), store.NewID(), store.NewID()
	now := time.Now()
	for _, id := range []string{live, ended} {
		if err := w.state.WriteRecord(&store.Record{ID: id, Parent: parent, Depth: 1, Origin: store.OriginSpawn, Cwd: w.main,
			Created: now, Updated: now, Segments: []store.Segment{{Harness: harness.Claude}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.state.WriteRunFile(up, store.RunFile{ID: live, Key: store.Key(live), Gen: 1, HostStart: upStart}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if c, err := aiAttach(w.state)(t.Context(), ended); c != nil || !errors.Is(err, spawn.ErrChildren) {
		t.Fatalf("Attach beyond the limit = %v, %v; want ErrChildren", c, err)
	}
	if took := time.Since(began); took > aiAttachTimeout/2 {
		t.Fatalf("the refusal took %v", took)
	}
	if _, runs := w.state.LiveRun(ended); runs {
		t.Fatal("a host was started beyond the limit")
	}
}

func TestTheViewOfAConversationThisCommandRunsHasTheSidebarToo(t *testing.T) {
	w := newAIWorld(t)
	aitest.Link(t, w.bin)
	fakeLog := filepath.Join(w.base, "fake.log")
	t.Cleanup(func() {
		if got := aitest.FakeLog(t, fakeLog); got != "" {
			t.Errorf("fake-claude failed:\n%s", got)
		}
	})
	t.Setenv(aitest.TranscriptVar(harness.Claude), aiFakeClaudeIdle(t, w.base))
	t.Setenv(aitest.LogVar, fakeLog)
	t.Setenv("DEVTOOLS_INHIBIT_SLEEP", "0")
	id := w.record(w.main, "local", store.Segment{Harness: harness.Claude, HarnessSession: store.NewID()})
	child := w.record(w.main, "a child")
	r, err := w.state.ReadRecord(child)
	if err != nil {
		t.Fatal(err)
	}
	r.Parent = id
	if err := w.state.WriteRecord(r); err != nil {
		t.Fatal(err)
	}

	savedTerminal, savedView := aiTerminal, aiView
	t.Cleanup(func() { aiTerminal, aiView = savedTerminal, savedView })
	aiTerminal = func() bool { return true }
	var kids []tui.Child
	var listErr error
	var attach tui.AttachFunc
	var snapID string
	aiView = func(ctx context.Context, o tui.Options) (tui.Result, error) {
		if o.Children == nil {
			return tui.Result{}, nil
		}
		// The view lists the children of its conversation's id, as
		// its snapshot has it. The child has no live host: it is not
		// listed.
		snapID = o.Conv.Snapshot().ID
		kids, listErr = o.Children(ctx, snapID).List(ctx)
		attach = o.Attach
		return tui.Result{}, nil
	}
	if res := runCommand("ai", "resume", id); res.code != 0 {
		t.Fatalf("ai resume = %d, stderr %q", res.code, res.stderr)
	}
	if attach == nil || listErr != nil || len(kids) != 0 || snapID != id {
		t.Fatalf("the local view's sidebar: attach %v, children of %s %+v, %v", attach != nil, snapID, kids, listErr)
	}
}

// aiMachine is how one machine of aiMachines answers devtools ai list
// --machines: a failure of its dial, a welcome without ai-index, or the
// conversations and notices of its page.
type aiMachine struct {
	fail    *remote.Failure
	noIndex bool
	convs   []proto.AIConversation
	notices []proto.AINotice
	// answer, when set, answers each query in place of convs and notices,
	// as a server that pages does.
	answer func(q proto.AISearch) proto.AISearchResult
}

// aiMachines stands for the dialer of devtools ai list --machines: each
// link answers ai.search as its machine says and records the query.
type aiMachines struct {
	t        *testing.T
	machines map[string]aiMachine
	// noLogin says that no dial may log in: the dials of the picker under
	// a view and of the tools of a conversation. Without it every dial
	// must be allowed to, as a person runs devtools ai list.
	noLogin bool

	mu      sync.Mutex
	dials   []string
	queries []proto.AISearch
	links   []*aiMachineLink
}

// fakeMachines replaces the command's dialer with one of the machines for
// the test, and points the config at one whose machine lines are names.
func fakeMachines(t *testing.T, machines map[string]aiMachine, names ...string) *aiMachines {
	t.Helper()
	d := &aiMachines{t: t, machines: machines}
	saved := aiPeerDialer
	t.Cleanup(func() { aiPeerDialer = saved })
	aiPeerDialer = func() remote.Dialer { return d }
	var cfg strings.Builder
	for _, n := range names {
		cfg.WriteString("machine " + n + "\n")
	}
	path := filepath.Join(t.TempDir(), "config")
	aiWrite(t, path, cfg.String())
	t.Setenv("DEVTOOLS_CONFIG", path)
	return d
}

func (d *aiMachines) Dial(ctx context.Context, machine string, login bool) (remote.Link, *remote.Failure) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dials = append(d.dials, machine)
	switch {
	case d.noLogin && login:
		d.t.Errorf("the dial to %s may log in, though nobody may be there to answer ssh", machine)
	case !d.noLogin && !login:
		d.t.Errorf("the dial to %s may not log in, though a person runs the command", machine)
	}
	m, ok := d.machines[machine]
	switch {
	case !ok:
		d.t.Errorf("a dial to %s, which the test does not know", machine)
		return nil, &remote.Failure{Reason: remote.Unreachable}
	case m.fail != nil:
		return nil, m.fail
	}
	l := &aiMachineLink{d: d, m: m, recv: make(chan proto.Msg, 4)}
	if !m.noIndex {
		l.caps = []string{proto.CapAIIndex}
	}
	d.links = append(d.links, l)
	return l, nil
}

// closedAll fails the test unless every link was closed.
func (d *aiMachines) closedAll() {
	d.t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, l := range d.links {
		if !l.closed {
			d.t.Errorf("a link of devtools ai list --machines was left open")
		}
	}
}

type aiMachineLink struct {
	d      *aiMachines
	m      aiMachine
	caps   []string
	recv   chan proto.Msg
	closed bool
}

func (l *aiMachineLink) Send(m proto.Msg) error {
	var q proto.AISearch
	if err := m.Decode(&q); m.T != proto.TypeAISearch || err != nil {
		l.d.t.Errorf("a machine was sent %s (%v)", m.T, err)
	}
	l.d.mu.Lock()
	l.d.queries = append(l.d.queries, q)
	l.d.mu.Unlock()
	// The list is there even when nothing matched, as a server sends it.
	res := proto.AISearchResult{Machine: "self-named", Conversations: append([]proto.AIConversation{}, l.m.convs...), Notices: l.m.notices}
	if l.m.answer != nil {
		res = l.m.answer(q)
	}
	l.recv <- proto.OKReply(m.ID, res)
	return nil
}

func (l *aiMachineLink) Recv() <-chan proto.Msg { return l.recv }
func (l *aiMachineLink) Welcome() proto.Welcome { return proto.Welcome{Gen: proto.Gen, Caps: l.caps} }
func (l *aiMachineLink) Err() *remote.Failure   { return nil }

func (l *aiMachineLink) Close() {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	if !l.closed {
		l.closed = true
		close(l.recv)
	}
}

// aiRemoteConv is a conversation of another machine, updated at.
func aiRemoteConv(at time.Time, title string) proto.AIConversation {
	return proto.AIConversation{
		Ref: "devtools:" + store.NewID(), Harnesses: []string{"claude"}, Title: title,
		Cwd: "/Users/other/dev/proj/main", Updated: at.UTC().Format(time.RFC3339Nano),
	}
}

func TestAiSearchMachinesMergesTheMachinesNewestFirstAndNamesEach(t *testing.T) {
	w := newAIWorld(t)
	host, _ := os.Hostname()
	older := w.here(w.main, "The quokka fixture", "Fixed.")
	miniOld := aiRemoteConv(w.tick(), "Quokka on the mini")
	newer := w.here(w.plain, "Quokka notes", "Tidied.")
	bookNew := aiRemoteConv(w.tick(), "Quokka on the book")
	miniNew := aiRemoteConv(w.tick(), "Quokka again on the mini")
	d := fakeMachines(t, map[string]aiMachine{
		"macmini": {convs: []proto.AIConversation{miniNew, miniOld},
			notices: []proto.AINotice{{Source: "codex", Kind: "skipped"}}},
		"macbook": {convs: []proto.AIConversation{bookNew}, notices: []proto.AINotice{{Source: "codex", Kind: "skipped"}}},
	}, "macmini", "macbook")

	r := w.in(w.main, "ai", "search", "quokka", "--machines", "--json", "--harness", "claude", "--limit", "4")
	if r.code != 0 {
		t.Fatalf("ai search --machines --json = %d, stderr %q", r.code, r.stderr)
	}
	var doc aiListDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("the document %q: %v", r.stdout, err)
	}
	var got []string
	for _, c := range doc.Conversations {
		got = append(got, c.Machine+" "+c.Ref)
	}
	want := []string{"macmini " + miniNew.Ref, "macbook " + bookNew.Ref, host + " devtools:" + newer, "macmini " + miniOld.Ref}
	if !slices.Equal(got, want) || !doc.More || doc.Scope != "all" {
		t.Errorf("the merged search is %v (more %v, scope %s), want %v, more and the scope all", got, doc.More, doc.Scope, want)
	}
	wantMachines := []aiMachineJSON{{Name: host, Searched: true}, {Name: "macmini", Searched: true, Remote: true}, {Name: "macbook", Searched: true, Remote: true}}
	if !slices.Equal(doc.Machines, wantMachines) {
		t.Errorf("the machines are %+v, want %+v", doc.Machines, wantMachines)
	}
	// --harness claude asks no codex here; the machines say they asked
	// none either.
	wantNotices := []aiNoticeJSON{
		{Source: "codex", Kind: "skipped", Machine: "macmini"},
		{Source: "codex", Kind: "skipped", Machine: "macbook"},
	}
	if !slices.Equal(doc.Notices, wantNotices) {
		t.Errorf("the notices are %+v, want %+v", doc.Notices, wantNotices)
	}
	if !strings.Contains(r.stderr, "macmini: "+ui.AI("notice-skipped", "codex")) {
		t.Errorf("the notice of macmini's Codex is not named after it: %q", r.stderr)
	}
	for _, q := range d.queries {
		if q != (proto.AISearch{Text: "quokka", Harness: "claude", Limit: 4}) {
			t.Errorf("a machine was asked %+v", q)
		}
	}
	if len(d.dials) != 2 {
		t.Errorf("the dials are %v, want one to each machine", d.dials)
	}
	d.closedAll()

	// The table names the machine of every row, before its ref.
	r = w.in(w.main, "ai", "list", "--machines")
	if r.code != 0 {
		t.Fatalf("ai list --machines = %d, stderr %q", r.code, r.stderr)
	}
	refs := listed(t, r.stdout)
	if want := []string{miniNew.Ref, bookNew.Ref, "devtools:" + newer, miniOld.Ref, "devtools:" + older}; !slices.Equal(refs, want) {
		t.Errorf("the table lists %v, want %v", refs, want)
	}
	lines := strings.Split(r.stdout, "\n")
	if f := strings.Fields(lines[0]); len(f) < 2 || f[len(f)-2] != ui.AI("col-machine") {
		t.Errorf("the heading %q has no machine column before the ref", lines[0])
	}
	for i, m := range []string{"macmini", "macbook", host, "macmini", host} {
		if f := strings.Fields(lines[i+1]); len(f) < 2 || f[len(f)-2] != m {
			t.Errorf("row %d is %q, want the machine %s", i, lines[i+1], m)
		}
	}

	// Without --machines nothing is dialed, and the table has no machine.
	n := len(d.dials)
	r = w.in(w.main, "ai", "list", "--scope", "all")
	if len(d.dials) != n || strings.Contains(strings.Split(r.stdout, "\n")[0], ui.AI("col-machine")) {
		t.Errorf("ai list without --machines dialed or shows machines: %q", r.stdout)
	}
	var plain aiListDoc
	r = w.in(w.main, "ai", "list", "--json")
	if err := json.Unmarshal([]byte(r.stdout), &plain); err != nil || plain.Machines != nil || strings.Contains(r.stdout, `"machines"`) {
		t.Errorf("ai list --json without --machines names machines: %v, %q", err, r.stdout)
	}
}

func TestAiSearchMachinesNamesTheSkippedMachinesInNotices(t *testing.T) {
	w := newAIWorld(t)
	host, _ := os.Hostname()
	local := w.conv(w.main, "The quokka fixture", "Fixed.")
	d := fakeMachines(t, map[string]aiMachine{
		"stopped": {fail: &remote.Failure{Reason: remote.NoServer, Text: "no server"}},
		"old":     {noIndex: true, convs: []proto.AIConversation{aiRemoteConv(w.tick(), "Never asked")}},
		"keyless": {fail: &remote.Failure{Reason: remote.HostKey, Text: "Host key verification failed."}},
		"answers": {convs: []proto.AIConversation{aiRemoteConv(w.tick(), "Quokka over there")}},
	}, "stopped", "old", "keyless", "answers")

	r := w.in(w.main, "ai", "search", "quokka", "--machines", "--json")
	if r.code != 0 {
		t.Fatalf("ai search --machines = %d, stderr %q", r.code, r.stderr)
	}
	for _, s := range []string{
		ui.AI("machine-skipped", "stopped", "no-server", "no server"),
		ui.AI("machine-skipped", "old", "no-index", ""),
		ui.AI("machine-skipped", "keyless", "host-key", ""),
	} {
		if !strings.Contains(r.stderr, s+"\n") {
			t.Errorf("the notices %q do not say %q", r.stderr, s)
		}
	}
	if strings.Contains(r.stderr, "answers skipped") {
		t.Errorf("the machine that answered is said to be skipped: %q", r.stderr)
	}
	var doc aiListDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("the document %q: %v", r.stdout, err)
	}
	var reasons []string
	for _, m := range doc.Machines {
		reasons = append(reasons, fmt.Sprintf("%s %v %s", m.Name, m.Searched, m.Reason))
	}
	if want := []string{host + " true ", "stopped false no-server", "old false no-index", "keyless false host-key", "answers true "}; !slices.Equal(reasons, want) {
		t.Errorf("the machines are %v, want %v", reasons, want)
	}
	if len(doc.Conversations) != 2 || doc.Conversations[0].Machine != "answers" || doc.Conversations[1].Ref != "devtools:"+local {
		t.Errorf("the conversations are %+v", doc.Conversations)
	}
	if len(d.queries) != 1 {
		t.Errorf("%d machines were asked, want only the one with ai-index that answered", len(d.queries))
	}
	d.closedAll()

	// With no machine lines this machine alone is searched, and the
	// command says so.
	d = fakeMachines(t, nil)
	r = w.in(w.main, "ai", "search", "quokka", "--machines")
	if got := listed(t, r.stdout); r.code != 0 || !slices.Equal(got, []string{"devtools:" + local}) || !strings.Contains(r.stderr, ui.AI("no-machines")+"\n") {
		t.Errorf("ai search --machines without machines = %d, %v, stderr %q", r.code, got, r.stderr)
	}
	if len(d.dials) != 0 {
		t.Errorf("without machine lines %v were dialed", d.dials)
	}
}

func TestAiSearchMachinesRefusesAnyScopeButAll(t *testing.T) {
	w := newAIWorld(t)
	w.conv(w.main, "The quokka fixture", "Fixed.")
	d := fakeMachines(t, map[string]aiMachine{"macmini": {}}, "macmini")
	for _, args := range [][]string{
		{"--scope", "worktree"}, {"--scope", "project"}, {"--scope", "directory"}, {"--dir", w.plain},
		{"--scope", "all", "--dir", w.plain}, {"--scope", "nowhere"},
		// --dir given empty, as an unset variable gives it, is --dir all
		// the same.
		{"--dir="}, {"--dir", ""}, {"--scope", "all", "--dir="},
	} {
		for _, cmd := range [][]string{{"ai", "search", "quokka"}, {"ai", "list"}} {
			full := append(append(append([]string(nil), cmd...), "--machines"), args...)
			r := w.in(w.main, full...)
			if r.code == 0 || r.stdout != "" || !strings.Contains(r.stderr, ui.AI("machines-scope")) {
				t.Errorf("%v = %d, stdout %q, stderr %q; want the refusal", full, r.code, r.stdout, r.stderr)
			}
		}
	}
	if len(d.dials) != 0 {
		t.Errorf("a refused command dialed %v", d.dials)
	}
	if r := w.in(w.main, "ai", "search", "quokka", "--machines", "--scope", "all"); r.code != 0 || len(d.dials) != 1 {
		t.Errorf("--scope all with --machines = %d, %d dials; stderr %q", r.code, len(d.dials), r.stderr)
	}
}

func TestThePickerOffersTheMachinesScopeWithMachineLines(t *testing.T) {
	w := newAIWorld(t)
	mine := w.record(w.main, "Fix the lexer")
	fakeMachines(t, map[string]aiMachine{"macmini": {}}, "macmini")
	scopes, def := scriptPicker(t, mine, []index.Result{{Ref: index.Ref{Source: index.SourceDevtools, ID: mine}, Title: "Anything"}}, "\x1b")
	if r := w.in(w.main, "ai", "resume"); r.code != 0 {
		t.Fatalf("ai resume = %d, stderr %q", r.code, r.stderr)
	}
	if want := []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll, index.ScopeMachines}; !slices.Equal(*scopes, want) || *def != index.ScopeWorktree {
		t.Fatalf("with a machine line the picker offers %q from %q", *scopes, *def)
	}
	// Without machine lines it offers no machines scope.
	fakeMachines(t, nil)
	scopes, _ = scriptPicker(t, mine, []index.Result{{Ref: index.Ref{Source: index.SourceDevtools, ID: mine}, Title: "Anything"}}, "\x1b")
	if r := w.in(w.main, "ai", "resume"); r.code != 0 || slices.Contains(*scopes, index.ScopeMachines) {
		t.Fatalf("without machine lines ai resume = %d and offers %q", r.code, *scopes)
	}
}

func TestThePickersMachinesScopeAsksTheMachinesWithoutLoginAndMergesThem(t *testing.T) {
	w := newAIWorld(t)
	local := w.record(w.plain, "Quokka notes")
	// A session Claude Code keeps itself is not listed: only the
	// conversations of devtools ai can be resumed.
	w.claude("", w.plain, "Quokka elsewhere", "Noted.")
	there := aiRemoteConv(w.tick(), "Quokka over there")
	there.Ref = "devtools:" + store.NewID()
	d := fakeMachines(t, map[string]aiMachine{
		"macmini": {convs: []proto.AIConversation{there}, notices: []proto.AINotice{{Source: "codex", Kind: "skipped"}}},
		"macbook": {fail: &remote.Failure{Reason: remote.NoServer, Text: "no server"}},
	}, "macmini", "macbook")
	d.noLogin = true
	ix, err := (&app{stdout: io.Discard, stderr: io.Discard}).aiIndex()
	if err != nil {
		t.Fatal(err)
	}
	search := aiSearch(ix, w.main)

	res, err := search(context.Background(), "quokka", index.ScopeMachines, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res.Items {
		got = append(got, fmt.Sprintf("%s %s %v", r.Machine, r.Ref, r.Remote))
	}
	// Every directory of this machine is searched, not the worktree.
	if want := []string{"macmini " + there.Ref + " true", "recorded-box devtools:" + local + " false"}; !slices.Equal(got, want) {
		t.Errorf("the machines scope lists %v, want %v", got, want)
	}
	// The machine skipped comes first, then this machine's notices (none:
	// neither Claude Code's sessions nor Codex's threads are asked for),
	// then those of the macmini's sources.
	var notices []string
	for _, n := range res.Notices {
		notices = append(notices, fmt.Sprintf("%s/%s/%s/%s", n.Machine, n.Source, n.Kind, n.Reason))
	}
	if want := []string{"macbook//skipped/no-server", "macmini/codex/skipped/"}; !slices.Equal(notices, want) {
		t.Errorf("the notices are %v, want %v", notices, want)
	}
	if len(d.queries) != 1 || d.queries[0] != (proto.AISearch{Text: "quokka", Limit: index.MaxLimit}) {
		t.Errorf("the machines were asked %+v", d.queries)
	}
	d.closedAll()

	// The other scopes ask no machine.
	n := len(d.dials)
	for _, scope := range []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll} {
		if _, err := search(context.Background(), "quokka", scope, "", false); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.dials) != n {
		t.Errorf("a scope other than machines dialed %v", d.dials[n:])
	}
}

func TestTheToolsOfTheHostAndOfAiMcpAskTheMachinesWithoutLogin(t *testing.T) {
	w := newAIWorld(t)
	w.conv(w.plain, "Quokka notes", "Noted.")
	there := aiRemoteConv(w.tick(), "Quokka over there")
	d := fakeMachines(t, map[string]aiMachine{"macmini": {convs: []proto.AIConversation{there}}}, "macmini")
	d.noLogin = true
	a := &app{stdout: io.Discard, stderr: io.Discard}

	var o host.Options
	closeTools := a.aiTools(&o)
	defer closeTools()
	hostTools, ok := o.Tools.(*tools.Tools)
	if !ok {
		t.Fatalf("the host's tools are a %T", o.Tools)
	}
	local := &aiLocalTools{index: a.aiIndex}
	defer local.close()
	mcpTools, err := local.tools()
	if err != nil {
		t.Fatal(err)
	}
	for name, ts := range map[string]*tools.Tools{"the host": hostTools, "devtools ai mcp": mcpTools} {
		res, err := ts.Run(context.Background(), tools.Caller{Cwd: w.main}, tools.NameSearch, json.RawMessage(`{"query":"quokka","machines":true}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, _ := json.Marshal(res.Value)
		var out struct {
			Conversations []struct{ Machine string } `json:"conversations"`
			Machines      []struct {
				Name     string `json:"name"`
				Searched bool   `json:"searched"`
			} `json:"machines"`
		}
		if err := json.Unmarshal(b, &out); err != nil || len(out.Conversations) != 2 || out.Conversations[0].Machine != "macmini" ||
			len(out.Machines) != 2 || out.Machines[1].Name != "macmini" || !out.Machines[1].Searched {
			t.Errorf("%s searched the machines with %s", name, b)
		}
	}
	if len(d.dials) != 2 {
		t.Errorf("the dials were %v, want one of each tools", d.dials)
	}
	d.closedAll()
}

func TestTheCliSetsPaneGraphicsFromTheWelcomeCaps(t *testing.T) {
	f := newFakeServer(t, proto.Snapshot{})
	t.Setenv(proto.EnvSocket, f.socket)
	d := store.At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	for _, c := range []struct {
		name string
		pane string
		caps []string
		want bool
		says bool // PaneReports
	}{
		{"a pane of a server that passes images on", "p1", []string{proto.CapStateGet, proto.CapGraphics}, true, false},
		{"a pane of a server that reports changes too", "p1", []string{proto.CapGraphics, proto.CapGraphicsReport}, true, true},
		{"a pane of a server older than graphics", "p1", []string{proto.CapStateGet, proto.CapCatalog}, false, false},
		{"a pane of a server that lists no caps", "p1", nil, false, false},
		{"outside a pane", "", []string{proto.CapGraphics, proto.CapGraphicsReport}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(proto.EnvPane, c.pane)
			f.set(func(f *fakeServer) { f.caps, f.hellos = c.caps, nil })
			var view tui.Options
			aiImages(&view, os.Environ(), d)
			if view.InPane != (c.pane != "") || view.PaneGraphics != c.want || view.PaneReports != c.says {
				t.Fatalf("InPane %v, PaneGraphics %v, PaneReports %v; want %v, %v, %v", view.InPane, view.PaneGraphics, view.PaneReports, c.pane != "", c.want, c.says)
			}
			hellos := f.Hellos()
			if c.pane == "" {
				// Outside a pane nothing is asked: the answer would
				// change nothing.
				if len(hellos) != 0 {
					t.Fatalf("outside a pane the server was asked: %+v", hellos)
				}
				return
			}
			// One one-shot hello without a pane, and no request after it.
			if len(hellos) != 1 || hellos[0].Kind != proto.KindOneshot || hellos[0].Pane != "" || hellos[0].Version != version {
				t.Fatalf("the hellos were %+v, want one one-shot without a pane", hellos)
			}
			if r := f.Requests(); len(r) != 0 {
				t.Fatalf("the hello was followed by %q", r)
			}
		})
	}
}

func TestAServerThatDoesNotAnswerLeavesPaneGraphicsOff(t *testing.T) {
	old := aiPaneGraphicsWait
	aiPaneGraphicsWait = 300 * time.Millisecond
	t.Cleanup(func() { aiPaneGraphicsWait = old })
	t.Setenv(proto.EnvPane, "p1")
	silent := newFakeServer(t, proto.Snapshot{})
	silent.set(func(f *fakeServer) { f.silent, f.caps = true, []string{proto.CapGraphics} })
	garbage := newFakeServer(t, proto.Snapshot{})
	garbage.set(func(f *fakeServer) { f.garbage, f.caps = true, []string{proto.CapGraphics} })
	for name, socket := range map[string]string{
		"a server that never answers":        silent.socket,
		"a server that answers garbage":      garbage.socket,
		"a socket nothing listens on":        refusedSocket(t),
		"no socket":                          filepath.Join(testkit.ShortTempDir(t), "none.sock"),
		"a socket path that is not absolute": "relative.sock",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(proto.EnvSocket, socket)
			start := time.Now()
			if on, _ := aiPaneGraphics(os.Environ()); on {
				t.Fatal("PaneGraphics is on")
			}
			// Bounded by the wait, with room for a loaded machine.
			if took := time.Since(start); took > aiPaneGraphicsWait+2*time.Second {
				t.Fatalf("the hello took %v, past its bound of %v", took, aiPaneGraphicsWait)
			}
		})
	}
}

func TestAWelcomeOfAGenerationThisBuildDoesNotSpeakLeavesPaneGraphicsOff(t *testing.T) {
	// A socket that answers the hello with a welcome this build cannot
	// read (no generation, or one from the future) is not a server whose
	// caps can be trusted, whatever they claim: the view must draw half
	// blocks rather than placeholders the pane's server may never pass on.
	t.Setenv(proto.EnvPane, "p1")
	f := newFakeServer(t, proto.Snapshot{})
	t.Setenv(proto.EnvSocket, f.socket)
	for _, gen := range []int{0, proto.Gen + 100} {
		t.Run(fmt.Sprint("gen ", gen), func(t *testing.T) {
			f.set(func(f *fakeServer) { f.gen, f.caps, f.hellos = &gen, []string{proto.CapGraphics}, nil })
			if on, _ := aiPaneGraphics(os.Environ()); on {
				t.Fatal("PaneGraphics is on")
			}
			caps, err := backend.ServerCaps(context.Background(), os.Environ(), version)
			if err == nil || caps != nil {
				t.Fatalf("ServerCaps = %v, %v; want an error and no caps", caps, err)
			}
			if len(f.Hellos()) != 2 {
				t.Fatalf("the server was greeted %d times, want 2", len(f.Hellos()))
			}
		})
	}
	// The same server in this build's generation passes images on.
	f.set(func(f *fakeServer) { f.gen = nil })
	if on, _ := aiPaneGraphics(os.Environ()); !on {
		t.Fatal("PaneGraphics is off for a welcome of this build's generation")
	}
}

func TestAHostRegistersWithTheServerOfItsSocketOnlyOutsideAPane(t *testing.T) {
	t.Setenv(proto.EnvSocket, "/tmp/dt-test/server.sock")
	t.Setenv(host.EnvRegister, "")
	if got := aiRegister(false); got != "/tmp/dt-test/server.sock" {
		t.Fatalf("outside a pane the host registers with %q, want the socket", got)
	}
	if got := aiRegister(true); got != "" {
		t.Fatalf("inside a pane the host registers with %q, want nothing", got)
	}
	t.Setenv(host.EnvRegister, "0")
	if got := aiRegister(false); got != "" {
		t.Fatalf("with %s=0 the host registers with %q, want nothing", host.EnvRegister, got)
	}
	t.Setenv(host.EnvRegister, "")
	t.Setenv(proto.EnvSocket, "relative.sock")
	if got := aiRegister(false); got != "" {
		t.Fatalf("with a socket path that is not absolute the host registers with %q", got)
	}
}

func TestAiSearchMachinesShowsAtMostItsLimitWhenTwoMachinesShareASession(t *testing.T) {
	// The newest session of a home this machine and macmini share, the
	// same ref at the same time on both, and an older one here.
	w := newAIWorld(t)
	host, _ := os.Hostname()
	older := w.here(w.main, "The quokka fixture", "Fixed.")
	shared := w.here(w.main, "Quokka notes", "Tidied.")
	copied := aiRemoteConv(w.clock, "Quokka notes")
	copied.Ref = "devtools:" + shared
	fakeMachines(t, map[string]aiMachine{"macmini": {convs: []proto.AIConversation{copied}}}, "macmini")

	for _, c := range []struct {
		limit string
		want  []string
	}{
		{"1", []string{host + " devtools:" + shared}},
		{"2", []string{host + " devtools:" + shared, "macmini devtools:" + shared}},
		{"3", []string{host + " devtools:" + shared, "macmini devtools:" + shared, host + " devtools:" + older}},
	} {
		r := w.in(w.main, "ai", "search", "quokka", "--machines", "--json", "--limit", c.limit)
		var doc aiListDoc
		if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
			t.Fatalf("the document %q: %v (stderr %q)", r.stdout, err, r.stderr)
		}
		var got []string
		for _, conv := range doc.Conversations {
			got = append(got, conv.Machine+" "+conv.Ref)
		}
		if host > "macmini" && len(c.want) > 1 {
			c.want[0], c.want[1] = c.want[1], c.want[0] // the copies in the order of their machines
			if c.limit == "1" {
				c.want = []string{"macmini devtools:" + shared}
			}
		}
		if !slices.Equal(got, c.want) || doc.More != (c.limit != "3") {
			t.Errorf("--limit %s lists %v, more %v; want %v", c.limit, got, doc.More, c.want)
		}
	}
}

func TestAiSearchMachinesFillsAPageAMachineCutShort(t *testing.T) {
	// macmini's server left all but its newest conversation out of its
	// first page, which the bound of the wire allowed no more of; this
	// machine's older one must not take the place of the others.
	w := newAIWorld(t)
	local := w.conv(w.main, "The quokka fixture", "Fixed.")
	var convs []proto.AIConversation
	for i := range 3 {
		convs = append(convs, aiRemoteConv(w.tick(), "Quokka "+strconv.Itoa(i)))
	}
	slices.Reverse(convs)
	var asked []proto.AISearch
	fakeMachines(t, map[string]aiMachine{"macmini": {answer: func(q proto.AISearch) proto.AISearchResult {
		asked = append(asked, q)
		if q.Cursor == "" {
			return proto.AISearchResult{Conversations: convs[:1], Next: "after-the-first"}
		}
		return proto.AISearchResult{Conversations: convs[1:]}
	}}}, "macmini")

	r := w.in(w.main, "ai", "search", "quokka", "--machines", "--limit", "3")
	if got, want := listed(t, r.stdout), []string{convs[0].Ref, convs[1].Ref, convs[2].Ref}; r.code != 0 || !slices.Equal(got, want) {
		t.Errorf("ai search --machines --limit 3 = %d, %v; want %v, not this machine's older %s", r.code, got, want, local)
	}
	if len(asked) != 2 || asked[1].Cursor != "after-the-first" || asked[1].Limit != 2 {
		t.Errorf("macmini was asked %+v, want its first page, then two more after its next", asked)
	}
}

func TestAiSearchMachinesTellsThisMachineFromAMachineLineOfItsName(t *testing.T) {
	// A machine line names another machine as this one is named, and
	// both have a copy of the same session.
	w := newAIWorld(t)
	host, _ := os.Hostname()
	if !session.ValidMachine(host) {
		t.Skipf("the host name %q cannot be a machine line", host)
	}
	shared := w.here(w.main, "Quokka notes", "Tidied.")
	copied := aiRemoteConv(w.clock, "Quokka notes")
	copied.Ref = "devtools:" + shared
	fakeMachines(t, map[string]aiMachine{host: {convs: []proto.AIConversation{copied}}}, host)

	r := w.in(w.main, "ai", "search", "quokka", "--machines", "--json")
	var doc aiListDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("the document %q: %v (stderr %q)", r.stdout, err, r.stderr)
	}
	var got []string
	for _, c := range doc.Conversations {
		got = append(got, fmt.Sprintf("%s %s %v", c.Machine, c.Ref, c.Remote))
	}
	if want := []string{host + " devtools:" + shared + " false", host + " devtools:" + shared + " true"}; !slices.Equal(got, want) {
		t.Errorf("the conversations are %v, want this machine's copy and the other's, told apart by remote", got)
	}
	if want := []aiMachineJSON{{Name: host, Searched: true}, {Name: host, Searched: true, Remote: true}}; !slices.Equal(doc.Machines, want) {
		t.Errorf("the machines are %+v, want %+v", doc.Machines, want)
	}

	// The table says which row is this machine's.
	r = w.in(w.main, "ai", "search", "quokka", "--machines")
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	var rows []string
	for _, l := range lines[1:] {
		if !strings.HasPrefix(l, "  ") {
			rows = append(rows, l)
		}
	}
	here := ui.AI("machine-here", host)
	if len(rows) != 2 || !strings.Contains(rows[0], here) || strings.Contains(rows[1], here) || !strings.Contains(rows[1], host) {
		t.Errorf("the table is %q, want this machine's row marked %q and the other's not", r.stdout, here)
	}
}

// aiStalledSSH is the helper that plays an ssh that never gets as far as
// the bridge, as one that waits for a login does: it writes its pid to
// the file of aiSSHPidVar and waits, whatever happens to its stdin.
const (
	aiStalledSSH = "ai-stalled-ssh"
	aiSSHPidVar  = "DEVTOOLS_TEST_SSH_PID"
)

func init() {
	testkit.RegisterHelper(aiStalledSSH, func(args []string) int {
		if err := os.WriteFile(os.Getenv(aiSSHPidVar), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			return 1
		}
		time.Sleep(time.Hour)
		return 0
	})
}

func TestAnInterruptedSearchOfTheMachinesLeavesNoSSH(t *testing.T) {
	w := newAIWorld(t)
	w.conv(w.main, "The quokka fixture", "Fixed.")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"devtools", "ssh"} {
		if err := os.Symlink(exe, filepath.Join(w.bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(w.base, "config")
	aiWrite(t, cfg, "machine faraway\n")
	pidFile := filepath.Join(w.base, "ssh.pid")
	_, helper := testkit.HelperCommand(aiStalledSSH)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		os.Remove(pidFile)
		cmd := exec.Command(filepath.Join(w.bin, "devtools"), "ai", "search", "quokka", "--machines")
		cmd.Dir = w.plain
		cmd.Env = append(append(os.Environ(), helper...), "DEVTOOLS_CONFIG="+cfg, aiSSHPidVar+"="+pidFile)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		var ssh int
		testkit.Eventually(t, 10*time.Second, "the ssh of the search", func() bool {
			b, err := os.ReadFile(pidFile)
			ssh, _ = strconv.Atoi(string(b))
			return err == nil && ssh > 0
		})
		// The signal reaches the command alone, not its ssh, as kill
		// <pid> does.
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			cmd.Process.Kill()
			syscall.Kill(ssh, syscall.SIGKILL)
			t.Fatalf("the search went on for 15 s after %v", sig)
		}
		if got, want := cmd.ProcessState.ExitCode(), 128+int(sig); got != want || stdout.Len() != 0 {
			t.Errorf("after %v the search exited %d, want %d; stdout %q, stderr %q", sig, got, want, stdout.String(), stderr.String())
		}
		// The command waited for its ssh to be killed and reaped before it
		// went: the pid is free, not an orphan's.
		if err := syscall.Kill(ssh, 0); err == nil {
			syscall.Kill(ssh, syscall.SIGKILL)
			t.Errorf("after %v the search left its ssh %d running", sig, ssh)
		}
	}
}

func TestAForkInTheViewOpensTheForkWithItsDraft(t *testing.T) {
	w := newAIWorld(t)
	aitest.Link(t, w.bin)
	fakeLog := filepath.Join(w.base, "fake.log")
	t.Cleanup(func() {
		if got := aitest.FakeLog(t, fakeLog); got != "" {
			t.Errorf("fake-claude failed:\n%s", got)
		}
	})
	t.Setenv(aitest.TranscriptVar(harness.Claude), aiFakeClaudeIdle(t, w.base))
	t.Setenv(aitest.LogVar, fakeLog)
	t.Setenv("DEVTOOLS_INHIBIT_SLEEP", "0")
	id := w.record(w.main, "local", store.Segment{Harness: harness.Claude, HarnessSession: store.NewID()})

	savedTerminal, savedView := aiTerminal, aiView
	t.Cleanup(func() { aiTerminal, aiView = savedTerminal, savedView })
	aiTerminal = func() bool { return true }
	type shown struct{ id, draft string }
	var views []shown
	var forkErr error
	aiView = func(ctx context.Context, o tui.Options) (tui.Result, error) {
		views = append(views, shown{o.Conv.Snapshot().ID, o.Draft})
		if len(views) > 1 {
			return tui.Result{}, nil
		}
		// The first view forks the whole conversation and ends with
		// the fork, as the view's /fork does.
		forked, err := o.Conv.Fork(ctx, aiconv.ForkAt{})
		if err != nil {
			forkErr = err
			return tui.Result{}, nil
		}
		return tui.Result{Forked: &tui.Forked{ID: forked, Draft: "Try again."}}, nil
	}
	res := runCommand("ai", "resume", id)
	if res.code != 0 {
		t.Fatalf("ai resume = %d, stderr %q", res.code, res.stderr)
	}
	if forkErr != nil {
		t.Fatalf("the fork failed: %v", forkErr)
	}
	if len(views) != 2 || views[0].id != id || views[1].id == id || views[1].draft != "Try again." {
		t.Fatalf("the views shown: %+v", views)
	}
	r, err := w.state.ReadRecord(views[1].id)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Forked || r.ContinuedFrom == nil {
		t.Fatalf("the fork's record %+v", r)
	}
	// Both conversations can be resumed: the command says how for each.
	for _, c := range []string{id, views[1].id} {
		if !strings.Contains(res.stdout, ui.AI("resume-hint", c)) {
			t.Errorf("the command does not say how to resume %s:\n%s", c, res.stdout)
		}
	}
}
