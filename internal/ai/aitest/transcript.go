// Package aitest holds what the tests of devtools ai share: the transcript
// format of the recorded harness sessions, the structural JSON matcher that
// binds the recordings' normalized ids to the ids a driver really uses, the
// Replay spawner that plays a transcript to a driver in memory, and the
// helper that compares a session's events with a golden file (section 4 of
// docs/ai-plan.md, Tests and protocol drift).
//
// It is a test-only package (import rule 8): no non-test package imports
// it.
package aitest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// A transcript is one recorded harness process, one line per frame:
//
//	> {...}   a frame the client wrote to the harness's stdin
//	< {...}   a frame the harness wrote to its stdout
//	# text    a note
//
// Some notes are directives, a JSON object of known keys after "# ":
//
//	# {"argv":[...],"cwd":"..."}  how the harness was started
//	# {"exit":1}                  the exit code, at the end
//	# {"pace":"5ms"}              wait this long before each following < line
//	# {"pause":"100ms"}           wait this long once, here
//	# {"eof":true}                the client closes stdin here
//	# {"barrier":true}            the client writes the next > line only after
//	                              the harness has written every line above
//	# {"mcp":{"tool":"<name>","arguments":{...}},"as":"<name>","expect":{...}}
//	                              the harness calls a tool of its injected MCP
//	                              server here (mcpcall.go); with "error" in
//	                              place of as and expect the call must fail
//	# {"write":"<path>","text":"..."}
//	                              the harness writes text to the file at path,
//	                              relative to its working directory, as a
//	                              harness's edit tool does
//	# {"await":"<path>"}          the harness goes on only once a file exists
//	                              at path, relative to its working directory,
//	                              which the test creates when what it waits
//	                              for has happened elsewhere; at most a
//	                              minute (AwaitMax), past which it fails
//
// and "# stderr <text>" is a line the harness wrote to stderr. The keys
// mcp, as, expect and error are reserved: an object with any of them at its
// top is an mcp directive, and one with mcp missing or with a key besides
// these four is an error, so that a misspelt key fails the parse instead of
// turning the call into a comment the fake would pass over. Any other note,
// JSON or not, is a comment. Blank lines are skipped. The frames of > and <
// lines must be valid JSON.

// Kind is the kind of a transcript line.
type Kind int

const (
	Note    Kind = iota // a comment
	Client              // > : the client wrote Text
	Harness             // < : the harness wrote Text
	Argv                // how the harness was started: Argv, Cwd
	Exit                // the exit code: Code
	Pace                // the delay before each following harness line: Delay
	Pause               // a delay here: Delay
	EOF                 // the client closes stdin here
	Stderr              // the harness wrote Text to stderr
	Barrier             // the next client line comes only after the lines above
	MCP                 // the harness calls a tool of its MCP server: Call
	Write               // the harness writes Text to the file Path
	Await               // the harness waits until the file Path exists
)

// AwaitMax bounds how long a fake waits at an await directive for its
// file: the tests that create it do so within their own waits, which are
// shorter, so a fake still waiting past it has been left behind.
const AwaitMax = time.Minute

func (k Kind) String() string {
	switch k {
	case Client:
		return ">"
	case Harness:
		return "<"
	case Argv:
		return "argv"
	case Exit:
		return "exit"
	case Pace:
		return "pace"
	case Pause:
		return "pause"
	case EOF:
		return "eof"
	case Stderr:
		return "stderr"
	case Barrier:
		return "barrier"
	case MCP:
		return "mcp"
	case Write:
		return "write"
	case Await:
		return "await"
	}
	return "#"
}

// Line is one line of a transcript.
type Line struct {
	N    int // the line number in the file, from 1
	Kind Kind
	Text string // the frame of a > or < line, the text of a note or of stderr

	Argv  []string
	Cwd   string
	Code  int
	Delay time.Duration
	Call  *ToolCall // the call of an mcp directive
	Path  string    // the file of a write or await directive, relative and local
}

// Transcript is a parsed transcript file.
type Transcript struct {
	Name  string // the file it came from, for messages
	Lines []Line

	// Argv and Cwd come from the argv directive and Code from the exit
	// directive, the last of each; Code is 0 without one.
	Argv []string
	Cwd  string
	Code int
}

// Count returns how many lines are of kind k.
func (t *Transcript) Count(k Kind) int {
	n := 0
	for _, l := range t.Lines {
		if l.Kind == k {
			n++
		}
	}
	return n
}

// MaxTranscript bounds the size of a transcript file Load reads.
const MaxTranscript = 64 << 20

// Load reads and parses a transcript file of at most MaxTranscript bytes.
func Load(path string) (*Transcript, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxTranscript+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxTranscript {
		return nil, fmt.Errorf("%s: longer than %d bytes", path, MaxTranscript)
	}
	return Parse(filepath.Base(path), bytes.NewReader(b))
}

// Parse parses a transcript. name is used in messages only.
func Parse(name string, r io.Reader) (*Transcript, error) {
	t := &Transcript{Name: name}
	lr := harness.NewLineReader(r, harness.MaxLine)
	for n := 1; ; n++ {
		raw, err := lr.Next()
		if errors.Is(err, io.EOF) {
			return t, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, n, err)
		}
		text := string(raw)
		if strings.TrimSpace(text) == "" {
			continue
		}
		l, err := parseLine(n, text)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, n, err)
		}
		switch l.Kind {
		case Argv:
			t.Argv, t.Cwd = l.Argv, l.Cwd
		case Exit:
			t.Code = l.Code
		}
		t.Lines = append(t.Lines, l)
	}
}

func parseLine(n int, text string) (Line, error) {
	l := Line{N: n}
	switch text[0] {
	case '>', '<':
		l.Kind = Client
		if text[0] == '<' {
			l.Kind = Harness
		}
		frame := strings.TrimSpace(text[1:])
		if !json.Valid([]byte(frame)) {
			return l, fmt.Errorf("the frame of a %s line is not valid JSON", l.Kind)
		}
		l.Text = frame
		return l, nil
	case '#':
		body := strings.TrimSpace(text[1:])
		if rest, ok := strings.CutPrefix(body, "stderr "); ok || body == "stderr" {
			l.Kind, l.Text = Stderr, rest
			return l, nil
		}
		l.Kind, l.Text = Note, body
		if strings.HasPrefix(body, "{") {
			return directive(l, body)
		}
		return l, nil
	}
	return l, fmt.Errorf("a line starts with neither >, < nor #: %.40q", text)
}

// mcpKeys are the keys of an mcp directive, reserved for it at the top of
// a note's object.
var mcpKeys = []string{"mcp", "as", "expect", "error"}

// directive reads a note that is a JSON object of directive keys. A note
// that is not an object, or has a key no directive knows, stays a note: the
// recordings keep other JSON in notes (what an MCP server logged, whose
// objects have the key argv beside others). The keys of mcpKeys are the
// exception: an object with one of them is an mcp directive or an error.
func directive(l Line, body string) (Line, error) {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &m) != nil {
		return l, nil
	}
	is := func(keys ...string) bool {
		if _, ok := m[keys[0]]; !ok {
			return false
		}
		for k := range m {
			found := false
			for _, want := range keys {
				found = found || k == want
			}
			if !found {
				return false
			}
		}
		return true
	}
	bad := func(err error) (Line, error) {
		return l, fmt.Errorf("the directive %s: %v", body, err)
	}
	if slices.ContainsFunc(mcpKeys, func(k string) bool { _, ok := m[k]; return ok }) {
		var other []string
		for k := range m {
			if !slices.Contains(mcpKeys, k) {
				other = append(other, k)
			}
		}
		if len(other) > 0 {
			slices.Sort(other)
			return bad(fmt.Errorf("an mcp directive takes only the keys mcp, as, expect and error, not %s", strings.Join(other, ", ")))
		}
		if _, ok := m["mcp"]; !ok {
			return bad(errors.New("as, expect and error belong to an mcp directive, which has no mcp"))
		}
	}
	switch {
	case is("argv", "cwd"):
		l.Kind = Argv
		if err := json.Unmarshal(m["argv"], &l.Argv); err != nil || len(l.Argv) == 0 {
			return bad(fmt.Errorf("argv is not a list of at least one string (%v)", err))
		}
		if c, ok := m["cwd"]; ok {
			if err := json.Unmarshal(c, &l.Cwd); err != nil {
				return bad(err)
			}
		}
	case is("exit"):
		l.Kind = Exit
		if err := json.Unmarshal(m["exit"], &l.Code); err != nil {
			return bad(err)
		}
	case is("pace"), is("pause"):
		l.Kind = Pace
		key := "pace"
		if _, ok := m["pause"]; ok {
			l.Kind, key = Pause, "pause"
		}
		var s string
		if err := json.Unmarshal(m[key], &s); err != nil {
			return bad(err)
		}
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return bad(fmt.Errorf("%q is not a duration of at least zero", s))
		}
		l.Delay = d
	case is("eof"), is("barrier"):
		key := "eof"
		l.Kind = EOF
		if _, ok := m["barrier"]; ok {
			key, l.Kind = "barrier", Barrier
		}
		var on bool
		if err := json.Unmarshal(m[key], &on); err != nil || !on {
			return bad(fmt.Errorf(`%s takes true`, key))
		}
	case is("mcp", "as", "expect", "error"):
		c, err := parseToolCall(m)
		if err != nil {
			return bad(err)
		}
		l.Kind, l.Call = MCP, c
	case is("await"):
		l.Kind = Await
		if err := json.Unmarshal(m["await"], &l.Path); err != nil || !filepath.IsLocal(l.Path) {
			return bad(fmt.Errorf("await is not a relative path that stays inside the working directory: %s", m["await"]))
		}
	case is("write", "text"):
		// Both keys are required: a write without its text would
		// truncate the file, which no scenario means.
		l.Kind = Write
		if err := json.Unmarshal(m["write"], &l.Path); err != nil || !filepath.IsLocal(l.Path) {
			return bad(fmt.Errorf("write is not a relative path that stays inside the working directory: %s", m["write"]))
		}
		// A JSON null decodes into a Go string without error and leaves
		// it empty, so the text must be a string literal on the line,
		// though the empty string remains a deliberate truncation.
		raw, ok := m["text"]
		if !ok {
			return bad(errors.New("a write directive needs its text"))
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return bad(errors.New("the text of a write is null, not a string"))
		}
		if err := json.Unmarshal(raw, &l.Text); err != nil {
			return bad(fmt.Errorf("the text of a write is not a string: %v", err))
		}
	}
	return l, nil
}
