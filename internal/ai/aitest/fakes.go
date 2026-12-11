package aitest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// The fake binaries (section 4 of the plan, Tests and protocol drift):
// fake-claude and fake-codex are FakeClaude and FakeCodex, run when a test
// binary is started under the name claude or codex. A test links its own
// binary under both names into a directory (Link) and puts that directory
// on the PATH of the harness's environment; the test binary's TestMain
// dispatches on the base name of argv[0] before anything else:
//
//	func TestMain(m *testing.M) {
//		if run, ok := aitest.Fakes()[filepath.Base(os.Args[0])]; ok {
//			os.Exit(run(os.Args[1:]))
//		}
//		testkit.RunHelper()
//		os.Exit(m.Run())
//	}
//
// The entry points are plain functions, so that a TestMain whose package has
// a fake of the same name already (internal/e2e has a fake agent named
// claude) can route between them.
//
// A fake plays the transcript named by TranscriptVar of its harness, as a
// real process over its stdin, stdout and stderr: it writes the < lines and
// the stderr notes, keeps the pace and pause directives, reads a line from
// stdin for every > line and matches it the way Replay does (Binder), waits
// for stdin to end at an eof directive, and exits with the code of the exit
// directive. At an mcp directive fake-claude calls a tool of the MCP
// server its --mcp-config names, as claude does when its model uses the
// tool, and holds the result to the directive's expect (mcpcall.go). At a
// write directive a fake writes the file, relative to its working
// directory (the harness's cwd, which its host chose), as the edit tool of
// a harness changes a file within a turn; the directive's path never
// leaves that directory, and the file's directory must exist.
// Anything it does not expect (a line that does not match, a line where
// stdin should end, a line after the last input the transcript expects
// while the fake still writes or pauses, stdin ending while a line is
// expected, a transcript it cannot read, a tool call that fails or whose
// result does not match) fails the fake: it writes one line to its
// stderr and appends it to the file LogVar names, and exits with
// FakeFailed. A test reads that file with FakeLog and fails on anything in
// it, since a driver that sees its harness exit cannot tell why.
//
// A real harness answers some requests whenever they come, outside the
// order of any turn: the requests a view makes as the user types an @
// mention or picks a model. A transcript cannot know when they come, so a
// fake answers them by itself, out of band, wherever the line it reads is
// not the one the transcript expects (or the transcript expects none
// there): fake-claude the control requests file_suggestions, set_model and
// apply_flag_settings, fake-codex fuzzyFileSearch (outOfBand). A line
// the transcript expects is matched first, so a transcript that records
// such a request still holds the client to it. The files they offer are
// those of FilesVar; fake-codex fails when a search has any root but its
// own working directory, as a driver must never search elsewhere. A
// request that comes while the fake writes or pauses waits until it next
// reads a line.

// The variables a fake reads.
const (
	// LogVar names the file a fake appends its failures to, one line
	// each; unset, they go to stderr only.
	LogVar = "DEVTOOLS_AI_FAKE_LOG"
	// ModeVar holds the misbehaviour modes of a fake, separated by commas.
	ModeVar = "DEVTOOLS_AI_FAKE_MODE"
	// FilesVar holds the paths the fakes offer to complete an @ mention,
	// one per line, relative to the fake's working directory, a directory
	// ending in /. Unset, they offer none.
	FilesVar = "DEVTOOLS_AI_FAKE_FILES"
)

// The misbehaviour modes, for the tests of the stop sequence.
const (
	// ModeIgnoreEOF makes the fake ignore the end of its stdin: where it
	// would go on or fail, it waits until it is killed.
	ModeIgnoreEOF = "ignore-eof"
	// ModeIgnoreTerm makes the fake ignore SIGTERM.
	ModeIgnoreTerm = "ignore-term"
)

// FakeFailed is the exit code of a fake that met something it did not
// expect.
const FakeFailed = 3

// maxFakeLog bounds what FakeLog reads.
const maxFakeLog = 1 << 20

// TranscriptVar returns the variable that names, by absolute path, the
// transcript the fake of harness name plays: DEVTOOLS_AI_FAKE_CLAUDE or
// DEVTOOLS_AI_FAKE_CODEX. Each harness has its own, so that one environment
// can serve both fakes.
func TranscriptVar(name harness.Name) string {
	return "DEVTOOLS_AI_FAKE_" + strings.ToUpper(string(name))
}

// Fakes returns the fakes by the name a test binary is started under.
func Fakes() map[string]func(args []string) int {
	return map[string]func(args []string) int{
		string(harness.Claude): FakeClaude,
		string(harness.Codex):  FakeCodex,
	}
}

// FakeClaude is fake-claude: it plays the transcript of
// DEVTOOLS_AI_FAKE_CLAUDE and returns the exit code. The arguments are not
// checked: the recordings were made with command lines of the P0 spikes,
// not the drivers'.
func FakeClaude(args []string) int { return runFake(harness.Claude, args) }

// FakeCodex is fake-codex: it plays the transcript of
// DEVTOOLS_AI_FAKE_CODEX and returns the exit code.
func FakeCodex(args []string) int { return runFake(harness.Codex, args) }

// Link links the running test binary into dir under the name of every
// fake, for a PATH that finds the fakes in place of the real harnesses.
func Link(t testing.TB, dir string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("aitest: the test binary: %v", err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		t.Fatalf("aitest: the test binary: %v", err)
	}
	for name := range Fakes() {
		if err := os.Symlink(exe, filepath.Join(dir, name)); err != nil {
			t.Fatalf("aitest: linking the fake %s: %v", name, err)
		}
	}
}

// FakeLog returns what the fakes appended to the log at path, the first
// mebibyte of it; a log that does not exist is empty.
func FakeLog(t testing.TB, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatalf("aitest: the fakes' log: %v", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFakeLog))
	if err != nil {
		t.Fatalf("aitest: the fakes' log: %v", err)
	}
	return string(b)
}

// fake is one run of a fake binary.
type fake struct {
	name      harness.Name
	args      []string // the arguments after the program's name
	log       string   // the failure log, "" for none
	ignoreEOF bool
	stdout    io.Writer
	stderr    io.Writer
	// servers are the MCP servers the mcp directives started, by name;
	// bound the results of the calls with an "as", by that name
	// (mcpcall.go).
	servers map[string]*mcpClient
	bound   map[string]json.RawMessage
	// files are the paths of FilesVar.
	files []string
}

// runFake sets the fake up from its arguments and environment and plays
// its transcript; the MCP servers it started end with it.
func runFake(name harness.Name, args []string) int {
	f := &fake{name: name, args: args, log: os.Getenv(LogVar), stdout: os.Stdout, stderr: os.Stderr,
		bound: map[string]json.RawMessage{}}
	for _, m := range strings.Split(os.Getenv(ModeVar), ",") {
		switch strings.TrimSpace(m) {
		case "":
		case ModeIgnoreEOF:
			f.ignoreEOF = true
		case ModeIgnoreTerm:
			signal.Ignore(syscall.SIGTERM)
		default:
			return f.fail("%s: no mode %q", ModeVar, m)
		}
	}
	for _, p := range strings.Split(os.Getenv(FilesVar), "\n") {
		if p = strings.TrimSpace(p); p != "" {
			f.files = append(f.files, p)
		}
	}
	path := os.Getenv(TranscriptVar(name))
	if !filepath.IsAbs(path) {
		return f.fail("%s is %q, not an absolute path", TranscriptVar(name), path)
	}
	tr, err := Load(path)
	if err != nil {
		return f.fail("%v", err)
	}
	code := f.play(tr, os.Stdin)
	f.endMCP()
	return code
}

// stdinLine is one line of stdin, or the error that ended it.
type stdinLine struct {
	text string
	err  error
}

// play walks the transcript and returns the exit code. stdin is read on a
// goroutine of its own, so the fake writes its lines whatever the client
// does, as a harness would.
func (f *fake) play(tr *Transcript, stdin io.Reader) int {
	lines := make(chan stdinLine)
	go func() {
		lr := harness.NewLineReader(stdin, harness.MaxLine)
		for {
			raw, err := lr.Next()
			if err != nil {
				lines <- stdinLine{err: err}
				var long *harness.LineTooLongError
				if errors.As(err, &long) {
					continue
				}
				return
			}
			lines <- stdinLine{text: string(raw)}
		}
	}()
	// After the last > line or eof directive the transcript expects no
	// more input: a line that comes then, while the fake still writes or
	// pauses, fails it, even when the transcript ends without an eof
	// directive.
	last := -1
	for i, l := range tr.Lines {
		if l.Kind == Client || l.Kind == EOF {
			last = i
		}
	}
	after := "its start"
	if last >= 0 {
		after = fmt.Sprintf("line %d", tr.Lines[last].N)
	}
	stdinEnded := false
	// wait sleeps d; past the last expected input it watches stdin
	// meanwhile and reports a line that comes as the failure's exit code.
	wait := func(i int, d time.Duration) (int, bool) {
		if i <= last || stdinEnded {
			time.Sleep(d)
			return 0, false
		}
		t := time.NewTimer(d)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				return 0, false
			case in := <-lines:
				if in.err == nil {
					if answered, code, failed := f.outOfBand(in.text); failed {
						return code, true
					} else if answered {
						continue
					}
					return f.fail("%s: the client wrote a line after %s, the last input the transcript expects:\n  got  %s",
						tr.Name, after, in.text), true
				}
				if !errors.Is(in.err, io.EOF) {
					return f.fail("%s: after %s, the last input the transcript expects, stdin gave %v",
						tr.Name, after, in.err), true
				}
				stdinEnded = true
				<-t.C
				return 0, false
			}
		}
	}
	bind := NewBinder()
	var pace time.Duration
	for i, l := range tr.Lines {
		switch l.Kind {
		case Pace:
			pace = l.Delay
		case Pause:
			if code, failed := wait(i, l.Delay); failed {
				return code
			}
		case Harness:
			if code, failed := wait(i, pace); failed {
				return code
			}
			text, err := interpolate(l.Text, f.bound)
			if err != nil {
				return f.fail("%s:%d: the harness line cannot take the results bound so far: %v", tr.Name, l.N, err)
			}
			line, err := bind.Substitute([]byte(text))
			if err != nil {
				return f.fail("%s:%d: the harness line cannot take the client's ids: %v", tr.Name, l.N, err)
			}
			if _, err := f.stdout.Write(append(line, '\n')); err != nil {
				return f.fail("%s:%d: writing stdout: %v", tr.Name, l.N, err)
			}
		case Stderr:
			io.WriteString(f.stderr, l.Text+"\n")
		case MCP:
			if code, failed := f.callTool(tr, l); failed {
				return code
			}
		case Write:
			if err := writeInside(l.Path, l.Text); err != nil {
				return f.fail("%s:%d: writing %s: %v", tr.Name, l.N, l.Path, err)
			}
		case Await:
			// The file is looked for every awaitPoll, through the same
			// root as a write, and stdin is watched in between as in a
			// pause.
			deadline := time.Now().Add(AwaitMax)
			for {
				there, err := existsInside(l.Path)
				if err != nil {
					return f.fail("%s:%d: awaiting %s: %v", tr.Name, l.N, l.Path, err)
				}
				if there {
					break
				}
				if time.Now().After(deadline) {
					return f.fail("%s:%d: %s did not appear within %v", tr.Name, l.N, l.Path, AwaitMax)
				}
				if code, failed := wait(i, awaitPoll); failed {
					return code
				}
			}
		case Client:
			want, err := interpolate(l.Text, f.bound)
			if err != nil {
				return f.fail("%s:%d: the client line cannot take the results bound so far: %v", tr.Name, l.N, err)
			}
			l.Text = want
			for {
				in := <-lines
				if in.err != nil {
					if errors.Is(in.err, io.EOF) && f.ignoreEOF {
						f.hang()
					}
					return f.fail("%s:%d: stdin ended (%v) while the transcript expects:\n  want %s",
						tr.Name, l.N, in.err, bind.SubstituteText(l.Text))
				}
				err := bind.Match([]byte(l.Text), []byte(in.text))
				if err == nil {
					break
				}
				if answered, code, failed := f.outOfBand(in.text); failed {
					return code
				} else if answered {
					continue
				}
				return f.fail("%s:%d: the client wrote a line the transcript does not expect: %v\n  want %s\n  got  %s",
					tr.Name, l.N, err, bind.SubstituteText(l.Text), in.text)
			}
		case EOF:
			in := <-lines
			for in.err == nil {
				answered, code, failed := f.outOfBand(in.text)
				if failed {
					return code
				}
				if !answered {
					return f.fail("%s:%d: the client wrote a line where its stdin should end:\n  got  %s", tr.Name, l.N, in.text)
				}
				in = <-lines
			}
			if !errors.Is(in.err, io.EOF) {
				return f.fail("%s:%d: stdin ended with %v", tr.Name, l.N, in.err)
			}
			stdinEnded = true
			if f.ignoreEOF {
				f.hang()
			}
		}
	}
	// A line the client wrote at the very end, read already.
	if !stdinEnded {
		select {
		case in := <-lines:
			if in.err == nil {
				if answered, code, failed := f.outOfBand(in.text); failed {
					return code
				} else if !answered {
					return f.fail("%s: the client wrote a line after %s, the last input the transcript expects:\n  got  %s",
						tr.Name, after, in.text)
				}
			}
		default:
		}
	}
	return tr.Code
}

// outOfBand answers a line that is one of the requests a fake answers
// whenever it comes (see the top of this file), and reports whether it
// did. A request it cannot answer as it should, a search of fake-codex
// outside its working directory, fails the fake: failed is set and code
// is the exit code. Any other line is left to the caller.
func (f *fake) outOfBand(text string) (answered bool, code int, failed bool) {
	var line any
	var err error
	switch f.name {
	case harness.Claude:
		line, answered = f.claudeAnswer(text)
	case harness.Codex:
		line, answered, err = f.codexAnswer(text)
	}
	if err != nil {
		return false, f.fail("%v:\n  got  %s", err, text), true
	}
	if !answered {
		return false, 0, false
	}
	b, err := json.Marshal(line)
	if err == nil {
		_, err = f.stdout.Write(append(b, '\n'))
	}
	if err != nil {
		return false, f.fail("answering %s: %v", text, err), true
	}
	return true, 0, false
}

// claudeAnswer returns the answer to a control request fake-claude takes
// out of band: for file_suggestions the paths of FilesVar that contain
// the query, case folded, in their order and relative to the cwd as claude
// gives them; for set_model a success with the model, and for
// apply_flag_settings a success without a body, as claude 2.1.336 answers
// it.
func (f *fake) claudeAnswer(text string) (any, bool) {
	var req struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
			Query   string `json:"query"`
			Model   string `json:"model"`
		} `json:"request"`
	}
	if json.Unmarshal([]byte(text), &req) != nil || req.Type != "control_request" || req.RequestID == "" {
		return nil, false
	}
	var body any
	switch req.Request.Subtype {
	case "file_suggestions":
		type suggestion struct {
			Path string `json:"path"`
		}
		list := []suggestion{}
		for _, p := range f.matches(req.Request.Query) {
			list = append(list, suggestion{Path: p})
		}
		body = map[string]any{"suggestions": list}
	case "set_model":
		body = map[string]any{"model": req.Request.Model}
	case "apply_flag_settings":
		return map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "success", "request_id": req.RequestID,
		}}, true
	default:
		return nil, false
	}
	return map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": req.RequestID, "response": body,
	}}, true
}

// codexAnswer returns the answer to a fuzzyFileSearch, which fake-codex
// takes out of band: the paths of FilesVar that contain the query, case
// folded, under the one root of the search, scored so that their order is
// kept. A search whose roots are not exactly the fake's working directory,
// as both resolve on disk, is an error.
func (f *fake) codexAnswer(text string) (any, bool, error) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Query string   `json:"query"`
			Roots []string `json:"roots"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(text), &req) != nil || req.Method != "fuzzyFileSearch" || len(req.ID) == 0 {
		return nil, false, nil
	}
	if len(req.Params.Roots) != 1 || !sameDir(req.Params.Roots[0]) {
		return nil, false, fmt.Errorf("fuzzyFileSearch searches %q, not the working directory of the harness", req.Params.Roots)
	}
	root := req.Params.Roots[0]
	type match struct {
		Root      string `json:"root"`
		Path      string `json:"path"`
		FileName  string `json:"file_name"`
		MatchType string `json:"match_type"`
		Score     int    `json:"score"`
		Indices   []int  `json:"indices"`
	}
	files := []match{}
	paths := f.matches(req.Params.Query)
	for i, p := range paths {
		m := match{Root: root, Path: strings.TrimSuffix(p, "/"), MatchType: "file", Score: len(paths) - i}
		if strings.HasSuffix(p, "/") {
			m.MatchType = "directory"
		}
		m.FileName = filepath.Base(m.Path)
		files = append(files, m)
	}
	return map[string]any{"id": req.ID, "result": map[string]any{"files": files}}, true, nil
}

// matches returns the paths of FilesVar that contain query, case folded,
// in their order.
func (f *fake) matches(query string) []string {
	var out []string
	for _, p := range f.files {
		if strings.Contains(strings.ToLower(p), strings.ToLower(query)) {
			out = append(out, p)
		}
	}
	return out
}

// sameDir reports whether dir is the working directory of the process,
// both with their symbolic links resolved: a macOS /tmp is /private/tmp.
func sameDir(dir string) bool {
	wd, err := os.Getwd()
	if err != nil {
		return false
	}
	a, err1 := filepath.EvalSymlinks(dir)
	b, err2 := filepath.EvalSymlinks(wd)
	return err1 == nil && err2 == nil && a == b
}

// writeInside writes text to path, a local path the parser has already
// checked, under the working directory of the process. The lexical check
// alone lets a symbolic link in a checked-out fixture lead the write to a
// file outside, so the write goes through an os.Root of the working
// directory, which refuses any path, link or ".." that resolves outside
// it; links that stay inside are followed as before.
func writeInside(path, text string) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()
	return root.WriteFile(path, []byte(text), 0o644)
}

// awaitPoll is how often a fake at an await directive looks for its file.
const awaitPoll = 10 * time.Millisecond

// existsInside reports whether a file exists at path, a local path the
// parser has already checked, under the working directory of the process,
// looked up through an os.Root as writeInside writes.
func existsInside(path string) (bool, error) {
	root, err := os.OpenRoot(".")
	if err != nil {
		return false, err
	}
	defer root.Close()
	_, err = root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// hang waits until the fake is killed: the behaviour of ModeIgnoreEOF.
// It sleeps rather than blocking on nothing, which the runtime would end
// as a deadlock.
func (f *fake) hang() {
	for {
		time.Sleep(time.Hour)
	}
}

// fail reports a failure on stderr and in the log, as one line with the
// line ends of the message replaced, and returns FakeFailed.
func (f *fake) fail(format string, args ...any) int {
	msg := fmt.Sprintf("fake-%s: ", f.name) + fmt.Sprintf(format, args...)
	msg = strings.ReplaceAll(msg, "\n", " | ")
	fmt.Fprintln(f.stderr, msg)
	if f.log != "" {
		if lf, err := os.OpenFile(f.log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			fmt.Fprintln(lf, msg)
			lf.Close()
		} else {
			fmt.Fprintf(f.stderr, "fake-%s: the log %s: %v\n", f.name, f.log, err)
		}
	}
	return FakeFailed
}
