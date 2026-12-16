package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

// The session of testdata/sessions, built by hand in the shapes of the
// session files Claude Code 2.1.348 writes (cut.go), with invented
// content: a first turn that tells claude to remember kiwi, its records
// chained user ← attachment ×3 ← assistant (thinking) ← assistant ("OK"),
// with an api-request record without a uuid among them, then a prompt
// snapshot and the second turn, which tells it mango instead. claude
// spelled its cwd /private/tmp, as on macOS.
const (
	cutSession   = "00000000-0000-4000-8000-000000000001"
	cutCwd       = "/private/tmp/live-w1"
	cutFirstUser = "00000000-0000-4000-8000-000000000101" // "Remember the word kiwi."
	cutThinking  = "00000000-0000-4000-8000-000000000105"
	cutKiwiOK    = "00000000-0000-4000-8000-000000000106" // the "OK" that answered it
	cutMango     = "00000000-0000-4000-8000-000000000108" // "Forget kiwi and remember the word mango instead."
)

// cutTree copies the session into a claude configuration directory of the
// test's own, in the project of cutCwd, and returns the configuration
// directory and the session's file.
func cutTree(t *testing.T) (config, file string) {
	t.Helper()
	config = t.TempDir()
	file = filepath.Join(config, "projects", projectDir(cutCwd), cutSession+".jsonl")
	b, err := os.ReadFile(filepath.Join("testdata", "sessions", cutSession+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return config, file
}

// TestAForkCutBeforeAMessageResumesAtTheMessageBeforeIt plays
// testdata/fork-cut.ndjson: a fork of the session cut before its mango
// message runs --resume-session-at with the "OK" before it, right after
// --fork-session, and reports the new id as a plain fork does. The
// session's file lies in the project claude named after /private/tmp, so
// the driver, started in /tmp, finds it by its search.
func TestAForkCutBeforeAMessageResumesAtTheMessageBeforeIt(t *testing.T) {
	const forked = "00000000-0000-4000-8000-000000000004"
	tr, err := aitest.Load(filepath.Join("testdata", "fork-cut.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(tr.Argv, "--fork-session")
	if i < 0 || i+2 >= len(tr.Argv) || tr.Argv[i+1] != "--resume-session-at" || tr.Argv[i+2] != cutKiwiOK {
		t.Fatalf("the transcript's argv %q has no --resume-session-at %s right after --fork-session", tr.Argv, cutKiwiOK)
	}
	config, file := cutTree(t)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	d := testDriver()
	d.ConfigDir = config
	o := harness.Options{Cwd: tr.Cwd, Resume: cutSession, Fork: true, Cut: &harness.Cut{Item: cutMango, Turn: cutMango}, Model: "haiku", StrictMCP: true}
	r := aitest.NewReplay(t, tr)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hs, err := d.Start(ctx, r, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Last().Argv(); !slices.Equal(got, tr.Argv) {
		t.Fatalf("the driver ran\n %q\nnot\n %q", got, tr.Argv)
	}
	if id := hs.Info().ID; id != "" {
		t.Fatalf("before system/init the cut fork reports the id %q", id)
	}
	ref, err := hs.Send(ctx, harness.Input{Text: userText(t, nextClient(tr, firstClient(tr)).Text)})
	if err != nil {
		t.Fatal(err)
	}
	var final string
	for ev := range hs.Events() {
		if ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded {
			if ev.Turn.Ref != ref || ev.Turn.Status != harness.TurnOK {
				t.Fatalf("the turn ended as %+v", ev.Turn)
			}
			final = ev.Turn.Final
			break
		}
	}
	if final != "kiwi" {
		t.Fatalf("the cut fork answered %q", final)
	}
	if id := hs.Info().ID; id != forked {
		t.Fatalf("the cut fork reports the id %q, not %q", id, forked)
	}
	hs.Close()
	// The session forked from is only read.
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
		t.Fatalf("the session's file changed: %v", err)
	}
}

// TestACutResumesAtTheNearestMessageUpTheChain walks the chain of
// parentUuid up from the message the fork leaves out, past the records
// that are no message (the prompt snapshot of the fixture, the system
// records added here), to the nearest user or assistant record, whatever
// cwd the driver was given.
func TestACutResumesAtTheNearestMessageUpTheChain(t *testing.T) {
	config, file := cutTree(t)
	ctx := context.Background()
	for _, cwd := range []string{cutCwd, "/tmp/live-w1", ""} {
		at, err := cutAt(ctx, config, cwd, cutSession, cutMango)
		if err != nil || at != cutKiwiOK {
			t.Fatalf("cut before the mango message in %q: %q, %v; want %s", cwd, at, err, cutKiwiOK)
		}
	}

	// A record of many megabytes is skipped by its length, and records
	// that are no message are skipped by their type, however many.
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(b), "\n")
	huge := `{"parentUuid":"` + cutKiwiOK + `","type":"attachment","attachment":{"content":"` + strings.Repeat("x", maxRecordLine) + `"},"uuid":"00000000-0000-4000-8000-000000000199"}` + "\n"
	var extra []string
	parent := cutKiwiOK
	for i := range 50 {
		uuid := fmt.Sprintf("00000000-0000-4000-8000-%012d", 200+i)
		extra = append(extra, `{"parentUuid":"`+parent+`","type":"system","subtype":"hook","uuid":"`+uuid+`"}`+"\n")
		parent = uuid
	}
	mango := strings.Replace(lines[9], `"parentUuid":"00000000-0000-4000-8000-000000000107"`, `"parentUuid":"`+parent+`"`, 1)
	if mango == lines[9] {
		t.Fatal("the fixture's mango message has another parent")
	}
	long := slices.Concat(lines[:8], []string{huge}, extra, []string{mango}, lines[10:])
	if err := os.WriteFile(file, []byte(strings.Join(long, "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if at, err := cutAt(ctx, config, cutCwd, cutSession, cutMango); err != nil || at != cutKiwiOK {
		t.Fatalf("cut past 50 system records and a record of %d bytes: %q, %v", len(huge), at, err)
	}
}

// TestAMessageThatCannotBeCutFailsWithErrNoCutBeforeClaudeStarts: the
// first message of the session, a message the file does not hold, a uuid
// that is no user message, a session without a file or whose file is a
// symlink, and a chain that names a record the file does not hold, each
// fail with harness.ErrNoCut, and Start spawns no claude for them.
func TestAMessageThatCannotBeCutFailsWithErrNoCutBeforeClaudeStarts(t *testing.T) {
	config, file := cutTree(t)
	ctx := context.Background()
	for _, c := range []struct{ name, config, session, item string }{
		{"the first message", config, cutSession, cutFirstUser},
		{"a message the session does not hold", config, cutSession, "00000000-0000-4000-8000-000000000999"},
		{"an assistant record", config, cutSession, cutKiwiOK},
		{"a thinking record", config, cutSession, cutThinking},
		{"a session without a file", config, "00000000-0000-4000-8000-000000000002", cutMango},
		{"no configuration directory", "", cutSession, cutMango},
		{"a configuration directory without projects", t.TempDir(), cutSession, cutMango},
		{"a session id that is a path", config, "../" + cutSession, cutMango},
		{"an item id that is none", config, cutSession, ""},
	} {
		if at, err := cutAt(ctx, c.config, cutCwd, c.session, c.item); !errors.Is(err, harness.ErrNoCut) {
			t.Errorf("%s: %q, %v; want ErrNoCut", c.name, at, err)
		}
	}

	// Start refuses it before any claude runs.
	d := testDriver()
	d.ConfigDir = config
	r := aitest.NewReplay(t)
	o := harness.Options{Cwd: cutCwd, Resume: cutSession, Fork: true, Cut: &harness.Cut{Item: cutFirstUser, Turn: cutFirstUser}}
	if _, err := d.Start(ctx, r, o); !errors.Is(err, harness.ErrNoCut) {
		t.Fatalf("Start of a fork cut before the first message: %v", err)
	}
	o.Fork = false
	if _, err := d.Start(ctx, r, o); !errors.Is(err, harness.ErrCutWithoutFork) {
		t.Fatalf("Start of a cut without a fork: %v", err)
	}
	if n := len(r.Pipes()); n != 0 {
		t.Fatalf("Start spawned %d claudes for cuts it refused", n)
	}

	// A chain whose record before the message is not in the file.
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	cut := strings.Replace(string(b), `"uuid":"00000000-0000-4000-8000-000000000107"`, `"uuid":"00000000-0000-4000-8000-000000000177"`, 1)
	if err := os.WriteFile(file, []byte(cut), 0o644); err != nil {
		t.Fatal(err)
	}
	if at, err := cutAt(ctx, config, cutCwd, cutSession, cutMango); !errors.Is(err, harness.ErrNoCut) {
		t.Fatalf("a chain with a record missing: %q, %v", at, err)
	}

	// A symlink in the file's place leads nowhere, even to the session's
	// own file elsewhere.
	real := filepath.Join(t.TempDir(), "real.jsonl")
	if err := os.WriteFile(real, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, file); err != nil {
		t.Fatal(err)
	}
	if at, err := cutAt(ctx, config, cutCwd, cutSession, cutMango); !errors.Is(err, harness.ErrNoCut) {
		t.Fatalf("a symlinked session file: %q, %v", at, err)
	}
	// So does a directory of the file's name.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o755); err != nil {
		t.Fatal(err)
	}
	if at, err := cutAt(ctx, config, cutCwd, cutSession, cutMango); !errors.Is(err, harness.ErrNoCut) {
		t.Fatalf("a directory in the file's place: %q, %v", at, err)
	}
}

func TestResumeSessionAtFollowsForkSessionAndNeedsAFork(t *testing.T) {
	o := harness.Options{Resume: "s", Fork: true, Model: "haiku"}
	argv := Argv("claude", o, Paths{ResumeAt: "u"})
	i := slices.Index(argv, "--resume")
	if i < 0 || !slices.Equal(argv[i:i+7], []string{"--resume", "s", "--fork-session", "--resume-session-at", "u", "--model", "haiku"}) {
		t.Fatalf("argv %q", argv)
	}
	o.Fork = false
	if argv := Argv("claude", o, Paths{ResumeAt: "u"}); slices.Contains(argv, "--resume-session-at") {
		t.Fatalf("a resume, not a fork, is cut in place: %q", argv)
	}
	if argv := Argv("claude", harness.Options{Resume: "s", Fork: true}, Paths{}); slices.Contains(argv, "--resume-session-at") {
		t.Fatalf("a fork without a cut: %q", argv)
	}
}

func TestPeekRecordReadsTheTopLevelTypeUUIDAndParent(t *testing.T) {
	for _, c := range []struct {
		line string
		want peeked
		ok   bool
	}{
		{`{"parentUuid":"p","message":{"type":"x","uuid":"inner"},"type":"user","uuid":"u","timestamp":"t"}`, peeked{"user", "u", "p"}, true},
		{`{"parentUuid":null,"type":"user","uuid":"u"}`, peeked{"user", "u", ""}, true},
		{`{"type":"last-prompt","lastPrompt":"a \"quoted\" }"}`, peeked{typ: "last-prompt"}, true},
		{`{"uuid":"a\"b","type":"user"}`, peeked{typ: "user"}, true},
		{`{}`, peeked{}, true},
		{`[1]`, peeked{}, false},
		{`{"type":"user","uuid":`, peeked{typ: "user"}, false},
	} {
		got, ok := peekRecord([]byte(c.line))
		if got != c.want || ok != c.ok {
			t.Errorf("peekRecord(%s) = %+v, %v; want %+v, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}
