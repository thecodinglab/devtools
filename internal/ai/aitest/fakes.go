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
// tool, and holds the result to the directive's expect (mcpcall.go).
// Anything it does not expect (a line that does not match, a line where
// stdin should end, a line after the last input the transcript expects
// while the fake still writes or pauses, stdin ending while a line is
// expected, a transcript it cannot read, a tool call that fails or whose
// result does not match) fails the fake: it writes one line to its
// stderr and appends it to the file LogVar names, and exits with
// FakeFailed. A test reads that file with FakeLog and fails on anything in
// it, since a driver that sees its harness exit cannot tell why.

// The variables a fake reads.
const (
	// LogVar names the file a fake appends its failures to, one line
	// each; unset, they go to stderr only.
	LogVar = "DEVTOOLS_AI_FAKE_LOG"
	// ModeVar holds the misbehaviour modes of a fake, separated by commas.
	ModeVar = "DEVTOOLS_AI_FAKE_MODE"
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
			line, err := bind.Substitute([]byte(l.Text))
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
		case Client:
			in := <-lines
			if in.err != nil {
				if errors.Is(in.err, io.EOF) && f.ignoreEOF {
					f.hang()
				}
				return f.fail("%s:%d: stdin ended (%v) while the transcript expects:\n  want %s",
					tr.Name, l.N, in.err, bind.SubstituteText(l.Text))
			}
			if err := bind.Match([]byte(l.Text), []byte(in.text)); err != nil {
				return f.fail("%s:%d: the client wrote a line the transcript does not expect: %v\n  want %s\n  got  %s",
					tr.Name, l.N, err, bind.SubstituteText(l.Text), in.text)
			}
		case EOF:
			in := <-lines
			if in.err == nil {
				return f.fail("%s:%d: the client wrote a line where its stdin should end:\n  got  %s", tr.Name, l.N, in.text)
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
				return f.fail("%s: the client wrote a line after %s, the last input the transcript expects:\n  got  %s",
					tr.Name, after, in.text)
			}
		default:
		}
	}
	return tr.Code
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
