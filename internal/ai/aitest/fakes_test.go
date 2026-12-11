package aitest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/proc"
	"devtools/internal/testkit"
)

// The test binary is the fakes when it is started as claude or codex.
func TestMain(m *testing.M) {
	if run, ok := Fakes()[filepath.Base(os.Args[0])]; ok {
		os.Exit(run(os.Args[1:]))
	}
	testkit.RunHelper()
	os.Exit(m.Run())
}

// fakeRun is one fake started as a process.
type fakeRun struct {
	p   *proc.Process
	out *bufio.Reader
	log string
}

// startFake writes the transcript, links the fakes and starts the fake of
// name with the modes.
func startFake(t *testing.T, name harness.Name, transcript string, modes ...string) *fakeRun {
	t.Helper()
	return startFakeArgs(t, name, transcript, []string{string(name), "--any", "args"}, modes...)
}

// startFakeArgs is startFake with the fake's argv, argv[0] its name.
func startFakeArgs(t *testing.T, name harness.Name, transcript string, argv []string, modes ...string) *fakeRun {
	t.Helper()
	return startFakeEnv(t, name, transcript, argv, nil, modes...)
}

// startFakeEnv is startFakeArgs with the variables of env added to the
// fake's environment.
func startFakeEnv(t *testing.T, name harness.Name, transcript string, argv, env []string, modes ...string) *fakeRun {
	t.Helper()
	return startFakeIn(t, name, transcript, argv, env, "", modes...)
}

// startFakeIn is startFakeEnv with the fake running in dir; "" is the
// test's own directory.
func startFakeIn(t *testing.T, name harness.Name, transcript string, argv, env []string, dir string, modes ...string) *fakeRun {
	t.Helper()
	bin, files := t.TempDir(), t.TempDir()
	Link(t, bin)
	path := filepath.Join(files, "t.ndjson")
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(files, "fake.log")
	env = cleanEnv(t, append([]string{"PATH=" + bin, TranscriptVar(name) + "=" + path, LogVar + "=" + log,
		ModeVar + "=" + strings.Join(modes, ",")}, env...)...)
	p, err := proc.Start(context.Background(), argv, env, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Kill()
		p.Wait()
		p.Close()
	})
	return &fakeRun{p: p, out: bufio.NewReader(p), log: log}
}

// line reads a line of the fake's stdout, failing after ten seconds.
func (f *fakeRun) line(t *testing.T) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		s, _ := f.out.ReadString('\n')
		got <- s
	}()
	select {
	case s := <-got:
		return strings.TrimSuffix(s, "\n")
	case <-time.After(10 * time.Second):
		t.Fatal("no line from the fake within 10s")
		return ""
	}
}

func (f *fakeRun) write(t *testing.T, s string) {
	t.Helper()
	if _, err := io.WriteString(f.p, s+"\n"); err != nil {
		t.Fatal(err)
	}
}

// exit waits at most ten seconds for the fake's exit code.
func (f *fakeRun) exit(t *testing.T) int {
	t.Helper()
	select {
	case <-f.p.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("the fake did not exit within 10s")
	}
	var ee *harness.ExitError
	switch err := f.p.Wait(); {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.Signal == "":
		return ee.Code
	default:
		t.Fatalf("the fake ended with %v", err)
		return 0
	}
}

const greeting = `# A greeting with a client id.
> {"type":"hello","request_id":"req_0001"}
# stderr greeted
< {"type":"welcome","request_id":"req_0001"}
> {"type":"bye"}
# {"eof":true}
# {"exit":7}
`

func TestTheFakePlaysATranscriptAndExitsWithItsCode(t *testing.T) {
	f := startFake(t, harness.Codex, `# {"pace":"60ms"}`+"\n"+greeting)
	start := time.Now()
	f.write(t, `{"type":"hello","request_id":"r-42"}`)
	if got := f.line(t); got != `{"type":"welcome","request_id":"r-42"}` {
		t.Fatalf("the fake answered %s, want the client's id in its line", got)
	}
	if took := time.Since(start); took < 60*time.Millisecond {
		t.Fatalf("the line came after %v, before its pace of 60ms", took)
	}
	f.write(t, `{"type":"bye"}`)
	f.p.CloseWrite()
	if code := f.exit(t); code != 7 {
		t.Fatalf("exit code %d, want 7", code)
	}
	if errOut, _ := io.ReadAll(f.p.Stderr()); string(errOut) != "greeted\n" {
		t.Fatalf("stderr %q", errOut)
	}
	if l := FakeLog(t, f.log); l != "" {
		t.Fatalf("the fake logged %q", l)
	}
}

func TestTheFakeFailsOnALineItDoesNotExpect(t *testing.T) {
	for _, c := range []struct {
		name string
		act  func(t *testing.T, f *fakeRun)
		want string
	}{
		{"a wrong line", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"goodbye"}`)
		}, `t.ndjson:2: the client wrote a line the transcript does not expect`},
		{"a line where stdin should end", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.line(t)
			f.write(t, `{"type":"bye"}`)
			f.write(t, `{"type":"bye"}`)
		}, `t.ndjson:6: the client wrote a line where its stdin should end`},
		{"stdin ending early", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.line(t)
			f.p.CloseWrite()
		}, `t.ndjson:5: stdin ended (EOF) while the transcript expects`},
		{"an id bound to another value", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.line(t)
			f.write(t, `{"type":"hello","request_id":"r-2"}`)
		}, `t.ndjson:5: the client wrote a line the transcript does not expect`},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := greeting
			if c.name == "an id bound to another value" {
				tr = strings.Replace(greeting, `> {"type":"bye"}`, `> {"type":"hello","request_id":"req_0001"}`, 1)
			}
			f := startFake(t, harness.Claude, tr)
			c.act(t, f)
			if code := f.exit(t); code != FakeFailed {
				t.Fatalf("exit code %d, want %d", code, FakeFailed)
			}
			l := FakeLog(t, f.log)
			if !strings.HasPrefix(l, "fake-claude: ") || !strings.Contains(l, c.want) || strings.Count(l, "\n") != 1 {
				t.Fatalf("the log holds %q, want one line with %q", l, c.want)
			}
		})
	}
}

func TestTheFakeFailsWithoutAnAbsoluteTranscript(t *testing.T) {
	bin, files := t.TempDir(), t.TempDir()
	Link(t, bin)
	log := filepath.Join(files, "fake.log")
	for _, path := range []string{"", "t.ndjson", filepath.Join(files, "missing.ndjson")} {
		env := cleanEnv(t, "PATH="+bin, TranscriptVar(harness.Codex)+"="+path, LogVar+"="+log)
		p, err := proc.Start(context.Background(), []string{"codex", "app-server"}, env, files)
		if err != nil {
			t.Fatal(err)
		}
		f := &fakeRun{p: p}
		if code := f.exit(t); code != FakeFailed {
			t.Fatalf("%q: exit code %d, want %d", path, code, FakeFailed)
		}
		p.Close()
	}
	if l := FakeLog(t, log); strings.Count(l, "fake-codex: ") != 3 {
		t.Fatalf("the log holds %q, want three failures", l)
	}
}

func TestAFakeThatIgnoresEOFAndSIGTERMEndsOnlyBySIGKILL(t *testing.T) {
	f := startFake(t, harness.Claude, greeting, ModeIgnoreEOF, ModeIgnoreTerm)
	f.write(t, `{"type":"hello","request_id":"r-1"}`)
	f.line(t) // by now the fake ignores SIGTERM
	f.write(t, `{"type":"bye"}`)
	start := time.Now()
	err := proc.Stop(f.p, proc.DefaultBudget)
	var ee *harness.ExitError
	if !errors.As(err, &ee) || ee.Signal != "killed" {
		t.Fatalf("Stop: %v, want the fake killed", err)
	}
	if took := time.Since(start); took < proc.DefaultBudget.EOF+proc.DefaultBudget.Term {
		t.Fatalf("the fake ended after %v, before both waits of the stop", took)
	}
	if l := FakeLog(t, f.log); l != "" {
		t.Fatalf("the fake logged %q", l)
	}
}

func TestLinkPutsBothFakesInTheDirectory(t *testing.T) {
	dir := t.TempDir()
	Link(t, dir)
	exe, _ := os.Executable()
	for _, name := range []string{"claude", "codex"} {
		target, err := os.Readlink(filepath.Join(dir, name))
		if err != nil || target != exe {
			t.Fatalf("%s links to %q (%v), want the test binary %s", name, target, err, exe)
		}
		if Fakes()[name] == nil {
			t.Fatalf("no fake named %s", name)
		}
	}
}

// cleanEnv is testkit.CleanEnv in a fresh home, for a fake. The race
// runtime of a test binary built with -race sleeps a second at exit
// (GORACE atexit_sleep_ms); it is turned off, so that a fake exits as soon
// as the harness it stands for would.
func cleanEnv(t *testing.T, extra ...string) []string {
	return testkit.CleanEnv(t.TempDir(), append([]string{"GORACE=atexit_sleep_ms=0"}, extra...)...)
}

func TestTheFakeFailsOnALineAfterTheLastInputItExpects(t *testing.T) {
	// No eof directive: the transcript pauses and exits after its last >
	// line.
	const tr = `> {"type":"hello","request_id":"req_0001"}
< {"type":"welcome","request_id":"req_0001"}
# {"pause":"300ms"}
# {"exit":0}
`
	for _, c := range []struct {
		name string
		act  func(t *testing.T, f *fakeRun)
		code int
		want string
	}{
		{"an extra line right after the expected one", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.write(t, `{"type":"again"}`)
		}, FakeFailed, `t.ndjson: the client wrote a line after line 1, the last input the transcript expects`},
		{"an extra line during the pause", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.line(t)
			f.write(t, `{"type":"again"}`)
		}, FakeFailed, `got  {"type":"again"}`},
		{"stdin ending during the pause", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.line(t)
			f.p.CloseWrite()
		}, 0, ""},
		{"stdin left open", func(t *testing.T, f *fakeRun) {
			f.write(t, `{"type":"hello","request_id":"r-1"}`)
			f.line(t)
		}, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := startFake(t, harness.Codex, tr)
			c.act(t, f)
			if code := f.exit(t); code != c.code {
				t.Fatalf("exit code %d, want %d (log %q)", code, c.code, FakeLog(t, f.log))
			}
			l := FakeLog(t, f.log)
			if c.want == "" {
				if l != "" {
					t.Fatalf("the fake logged %q", l)
				}
				return
			}
			if !strings.HasPrefix(l, "fake-codex: ") || !strings.Contains(l, c.want) || strings.Count(l, "\n") != 1 {
				t.Fatalf("the log holds %q, want one line with %q", l, c.want)
			}
		})
	}
}

func TestTheScriptedConversationRecordsSetModelCompactCommandAndComplete(t *testing.T) {
	c := NewConversation(conv.State{ID: "c", Status: conv.Idle, Harness: harness.Claude})
	ctx := context.Background()
	c.SetComplete(func(prefix string) []string {
		c.Calls() // the function may look at the Conversation
		paths := []string{prefix + "a.go", prefix + "\x1bb.go"}
		for i := range conv.MaxCompletions {
			paths = append(paths, prefix+strconv.Itoa(i))
		}
		return paths
	})
	if err := c.SetModel(ctx, "claude-opus-5-5", "high"); err != nil {
		t.Fatal(err)
	}
	if err := c.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, "review", "main"); err != nil {
		t.Fatal(err)
	}
	paths, err := c.Complete(ctx, "internal/")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != conv.MaxCompletions || paths[0] != "internal/a.go" || paths[1] != "internal/b.go" {
		t.Fatalf("Complete = %d paths, the first %q", len(paths), paths[:2])
	}
	want := []ConvCall{
		{Method: ConvSetModel, Model: "claude-opus-5-5", Effort: "high"},
		{Method: ConvCompact},
		{Method: ConvCommand, Name: "review", Args: "main"},
		{Method: ConvComplete, Prefix: "internal/"},
	}
	if got := c.Calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the calls are %+v, want %+v", got, want)
	}

	// A scripted error comes back once, and is not recorded.
	c.FailNext(ConvComplete, errors.ErrUnsupported)
	if _, err := c.Complete(ctx, "x"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("a scripted failure of Complete = %v", err)
	}
	if _, err := c.Complete(ctx, "x"); err != nil {
		t.Fatalf("the Complete after it = %v", err)
	}
	c.FailNext(ConvSetModel, errors.ErrUnsupported)
	if err := c.SetModel(ctx, "m", ""); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("a scripted failure of SetModel = %v", err)
	}
	if n := len(c.Calls()); n != len(want)+1 {
		t.Fatalf("%d calls recorded, want %d", n, len(want)+1)
	}

	c.End()
	for name, call := range map[string]func() error{
		"SetModel": func() error { return c.SetModel(ctx, "m", "") },
		"Compact":  func() error { return c.Compact(ctx) },
		"Command":  func() error { return c.Command(ctx, "review", "") },
		"Complete": func() error { _, err := c.Complete(ctx, "x"); return err },
	} {
		if err := call(); !errors.Is(err, conv.ErrEnded) {
			t.Errorf("%s after the end = %v", name, err)
		}
	}
}

func TestTheFakesAnswerCompletionsAndModelSwitchesWheneverTheyCome(t *testing.T) {
	files := FilesVar + "=cmd/main.go\nREADME.md\ninternal/main/\n"
	// fake-claude, before the line the transcript expects and after the
	// last one: file_suggestions, set_model and apply_flag_settings.
	f := startFakeEnv(t, harness.Claude, greeting, []string{"claude"}, []string{files})
	f.write(t, `{"type":"control_request","request_id":"c-1","request":{"subtype":"file_suggestions","query":"MAIN"}}`)
	if got, want := f.line(t), `{"response":{"request_id":"c-1","response":{"suggestions":[{"path":"cmd/main.go"},{"path":"internal/main/"}]},"subtype":"success"},"type":"control_response"}`; got != want {
		t.Fatalf("file_suggestions answered\n %s\nwant\n %s", got, want)
	}
	f.write(t, `{"type":"hello","request_id":"r-1"}`)
	if got := f.line(t); got != `{"type":"welcome","request_id":"r-1"}` {
		t.Fatalf("after an answer out of band the transcript wrote %s", got)
	}
	f.write(t, `{"type":"control_request","request_id":"c-2","request":{"subtype":"set_model","model":"sonnet"}}`)
	if got := f.line(t); !strings.Contains(got, `"request_id":"c-2","response":{"model":"sonnet"},"subtype":"success"`) {
		t.Fatalf("set_model answered %s", got)
	}
	f.write(t, `{"type":"bye"}`)
	f.write(t, `{"type":"control_request","request_id":"c-3","request":{"subtype":"apply_flag_settings","settings":{"effortLevel":"low"}}}`)
	if got, want := f.line(t), `{"response":{"request_id":"c-3","subtype":"success"},"type":"control_response"}`; got != want {
		t.Fatalf("apply_flag_settings answered\n %s\nwant\n %s", got, want)
	}
	f.p.CloseWrite()
	if code := f.exit(t); code != 7 || FakeLog(t, f.log) != "" {
		t.Fatalf("fake-claude exited %d, log %q", code, FakeLog(t, f.log))
	}

	// fake-codex: fuzzyFileSearch under its own working directory, which
	// it takes as the root however a symbolic link spells it.
	dir := t.TempDir()
	f = startFakeIn(t, harness.Codex, greeting, []string{"codex"}, []string{files}, dir)
	f.write(t, `{"id":9,"method":"fuzzyFileSearch","params":{"query":"main","roots":[`+strconv.Quote(dir)+`],"cancellationToken":"t"}}`)
	want := `{"id":9,"result":{"files":[` +
		`{"root":` + strconv.Quote(dir) + `,"path":"cmd/main.go","file_name":"main.go","match_type":"file","score":2,"indices":null},` +
		`{"root":` + strconv.Quote(dir) + `,"path":"internal/main","file_name":"main","match_type":"directory","score":1,"indices":null}]}}`
	if got := f.line(t); got != want {
		t.Fatalf("fuzzyFileSearch answered\n %s\nwant\n %s", got, want)
	}
	f.write(t, `{"type":"hello","request_id":"r-1"}`)
	f.line(t)
	f.write(t, `{"type":"bye"}`)
	f.p.CloseWrite()
	if code := f.exit(t); code != 7 || FakeLog(t, f.log) != "" {
		t.Fatalf("fake-codex exited %d, log %q", code, FakeLog(t, f.log))
	}

	// A search of another directory fails fake-codex.
	f = startFakeIn(t, harness.Codex, greeting, []string{"codex"}, []string{files}, dir)
	f.write(t, `{"id":9,"method":"fuzzyFileSearch","params":{"query":"main","roots":[`+strconv.Quote(t.TempDir())+`],"cancellationToken":"t"}}`)
	if code := f.exit(t); code != FakeFailed || !strings.Contains(FakeLog(t, f.log), "not the working directory of the harness") {
		t.Fatalf("a search elsewhere: exit %d, log %q", code, FakeLog(t, f.log))
	}
}

func TestAWriteDirectiveWritesTheFileInTheFakesWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	const tr = `> {"id":1,"method":"turn/start"}
# {"write":"docs/notes.md","text":"one\ntwo\n"}
< {"id":1,"result":{}}
# {"eof":true}
`
	f := startFakeIn(t, harness.Codex, tr, []string{"codex", "app-server"}, nil, dir)
	f.write(t, `{"id":1,"method":"turn/start"}`)
	if got := f.line(t); got != `{"id":1,"result":{}}` {
		t.Fatalf("the fake wrote %s", got)
	}
	// The file is written before the line after the directive.
	if b, err := os.ReadFile(filepath.Join(dir, "docs", "notes.md")); err != nil || string(b) != "one\ntwo\n" {
		t.Fatalf("the file holds %q (%v)", b, err)
	}
	f.p.CloseWrite()
	if code := f.exit(t); code != 0 {
		t.Fatalf("exit code %d, log %q", code, FakeLog(t, f.log))
	}

	// A file whose directory is missing fails the fake.
	g := startFakeIn(t, harness.Codex, `# {"write":"missing/notes.md","text":"x"}`+"\n", []string{"codex"}, nil, dir)
	if code := g.exit(t); code != FakeFailed {
		t.Fatalf("exit code %d, want %d", code, FakeFailed)
	}
	if l := FakeLog(t, g.log); !strings.Contains(l, "t.ndjson:1: writing missing/notes.md") {
		t.Fatalf("the log holds %q", l)
	}
}

func TestAnAwaitDirectiveHoldsTheFakeUntilItsFileExists(t *testing.T) {
	dir := t.TempDir()
	const tr = `> {"id":1,"method":"turn/start"}
# {"await":"go-on"}
< {"id":1,"result":{}}
# {"eof":true}
`
	f := startFakeIn(t, harness.Codex, tr, []string{"codex", "app-server"}, nil, dir)
	f.write(t, `{"id":1,"method":"turn/start"}`)
	got := make(chan string, 1)
	go func() {
		s, _ := f.out.ReadString('\n')
		got <- strings.TrimSuffix(s, "\n")
	}()
	select {
	case l := <-got:
		t.Fatalf("the fake wrote %s before the file existed", l)
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(dir, "go-on"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case l := <-got:
		if l != `{"id":1,"result":{}}` {
			t.Fatalf("the fake wrote %s", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fake did not go on once the file existed")
	}
	f.p.CloseWrite()
	if code := f.exit(t); code != 0 {
		t.Fatalf("exit code %d, log %q", code, FakeLog(t, f.log))
	}
}

func TestAWriteDirectiveCannotReachOutsideTheWorkingDirectoryThroughASymlink(t *testing.T) {
	outside := t.TempDir()
	target := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(target, []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// One link names the outside file, the other the outside directory:
	// the parser passes both paths, as they are local in their text.
	if err := os.Symlink(target, filepath.Join(dir, "file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"file", "out/keep.txt", "out/new.txt"} {
		f := startFakeIn(t, harness.Codex, `# {"write":"`+path+`","text":"x"}`+"\n", []string{"codex"}, nil, dir)
		if code := f.exit(t); code != FakeFailed {
			t.Fatalf("%s: exit code %d, want %d", path, code, FakeFailed)
		}
		if l := FakeLog(t, f.log); !strings.Contains(l, "t.ndjson:1: writing "+path) {
			t.Fatalf("%s: the log holds %q", path, l)
		}
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "kept\n" {
		t.Fatalf("the outside file holds %q (%v)", b, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file was created outside: %v", err)
	}
}
