package devgit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The gits of a merge run hooks and signers, and what they do decides what
// the user is told: a hook that refused, a signature that failed, or a
// signer that waits for somebody who is not there. git's messages do not
// say it reliably, so git is asked to write down the programs it starts
// (its trace2 events, GIT_TRACE2_EVENT) into a file, which is read while it
// runs.

const (
	// watchEvery is how often the events are read while git runs: 100 ms.
	// It only decides how late a program over its limit is noticed. git
	// appends to a plain file, since a pipe would stall it, or a program it
	// left behind, once nobody reads.
	watchEvery = 100 * time.Millisecond
	// watchLineBytes bounds one event, whose size is that of the arguments
	// of the program: 1 MiB. A longer one is passed over.
	watchLineBytes = 1 << 20
	// saidBytes is the most of what git, a hook or a signer wrote that is
	// told, its end: 4 KiB.
	saidBytes = 4 << 10
)

// The kinds of a program that git starts.
const (
	kindHook = "hook"
	kindSign = "sign"
)

// watchLimits is how long one hook and one signature may take; zero is any
// time.
type watchLimits struct{ hook, sign time.Duration }

// child is a hook or a signer that git started.
type child struct {
	kind  string
	hook  string // its name
	depth int    // 0 for one git itself started, more below another git
	since time.Time
	ended bool
	code  int
}

// gitWatch reads the events of one git.
type gitWatch struct {
	file     *os.File
	rest     []byte
	skipping bool // the rest of a line that was too long
	byID     map[string]*child
	children []*child
	late     *child // the one that was over its limit
}

// traceEvent is what is read of an event of trace2.
type traceEvent struct {
	Event      string   `json:"event"`
	SID        string   `json:"sid"`
	ChildID    int      `json:"child_id"`
	ChildClass string   `json:"child_class"`
	HookName   string   `json:"hook_name"`
	Argv       []string `json:"argv"`
	Code       int      `json:"code"`
}

// poll reads the events git has written since the last call.
func (w *gitWatch) poll(now time.Time) {
	buf := make([]byte, 64<<10)
	for {
		n, err := w.file.Read(buf)
		p := buf[:n]
		for len(p) > 0 {
			i := bytes.IndexByte(p, '\n')
			if i < 0 {
				if len(w.rest)+len(p) > watchLineBytes {
					w.skipping, w.rest = true, nil
				}
				if !w.skipping {
					w.rest = append(w.rest, p...)
				}
				break
			}
			if !w.skipping {
				w.event(append(w.rest, p[:i]...), now)
			}
			w.rest, w.skipping = w.rest[:0], false
			p = p[i+1:]
		}
		if n == 0 || err != nil {
			return
		}
	}
}

func (w *gitWatch) event(line []byte, now time.Time) {
	var e traceEvent
	if json.Unmarshal(line, &e) != nil {
		return
	}
	key := e.SID + "#" + strconv.Itoa(e.ChildID)
	switch e.Event {
	case "child_start":
		c := &child{depth: strings.Count(e.SID, "/"), since: now}
		switch {
		case e.ChildClass == "hook":
			c.kind, c.hook = kindHook, e.HookName
		case signs(e.Argv):
			c.kind = kindSign
		default:
			return
		}
		w.byID[key] = c
		w.children = append(w.children, c)
	case "child_exit":
		if c := w.byID[key]; c != nil {
			c.ended, c.code = true, e.Code
		}
	}
}

// signs says whether these are the arguments git gives a signer: gpg's and
// gpgsm's -bsau, ssh-keygen's -Y sign. The program itself is the user's
// choice (gpg.program, gpg.ssh.program).
func signs(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	for i, a := range argv[1:] {
		if a == "-bsau" || a == "-Y" && i+2 < len(argv) && argv[i+2] == "sign" {
			return true
		}
	}
	return false
}

// over is a program that has run past its limit, or nil.
func (w *gitWatch) over(l watchLimits, now time.Time) *child {
	for _, c := range w.children {
		limit := l.hook
		if c.kind == kindSign {
			limit = l.sign
		}
		if !c.ended && limit > 0 && now.Sub(c.since) > limit {
			return c
		}
	}
	return nil
}

// culprit is the program that made git fail: the one that was stopped, or
// else one that failed, the outermost before one that it started itself. A
// hook that runs after the fact (post-commit) stops nothing.
func (w *gitWatch) culprit() *child {
	if w.late != nil {
		return w.late
	}
	var found *child
	for _, c := range w.children {
		if c.ended && c.code == 0 || strings.HasPrefix(c.hook, "post-") {
			continue
		}
		if found == nil || c.depth <= found.depth {
			found = c
		}
	}
	return found
}

// watchedGit is one run of a git that may start hooks and signers.
type watchedGit struct {
	dir     string
	env     []string
	stdin   io.Reader
	trace   string // the file for the events, a new one; removed afterwards
	limits  watchLimits
	inFront bool // in the foreground of the terminal; limits do not hold
	editor  bool // with the terminal as its input and output; inFront too
}

// gitFailure is a git that failed. said is the end of what it wrote.
type gitFailure struct {
	command string // "git commit"
	said    string
	culprit *child
	err     error // ctx's end, a git that did not start, the exit status
}

func (f *gitFailure) Error() string {
	if f.said != "" {
		return f.said
	}
	if f.command != "" {
		return f.command + ": " + f.err.Error()
	}
	return f.err.Error()
}

func (f *gitFailure) Unwrap() error { return f.err }

// run runs git and returns nil or why it failed.
func (g watchedGit) run(ctx context.Context, args ...string) *gitFailure {
	file, err := os.OpenFile(g.trace, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return &gitFailure{err: err}
	}
	defer os.Remove(g.trace)
	defer file.Close()
	w := &gitWatch{file: file, byID: map[string]*child{}}
	said := &tailWriter{max: saidBytes}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		if g.inFront || g.limits == (watchLimits{}) {
			<-done
			return
		}
		tick := time.NewTicker(watchEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-tick.C:
				w.poll(now)
				if w.late = w.over(g.limits, now); w.late != nil {
					cancel()
					<-done
					return
				}
			}
		}
	}()
	// a git inside a hook writes into the same file, and names the git it
	// belongs to; one that itself runs inside a git must not look so
	env := append(slices.Clone(g.env), "GIT_TRACE2_EVENT="+g.trace, "GIT_TRACE2_EVENT_BRIEF=1")
	if g.inFront {
		err = g.front(runCtx, env, said, args)
	} else {
		err = runGitTo(runCtx, g.dir, env, g.stdin, func(func()) io.Writer { return said }, said, args...)
	}
	close(done)
	<-watched
	if err == nil {
		return nil
	}
	w.poll(time.Now())
	if ctx.Err() == nil && w.late == nil && errors.Is(err, context.Canceled) {
		err = errors.New("git was stopped")
	}
	return &gitFailure{command: commandOf(args), said: said.String(), culprit: w.culprit(), err: err}
}

// commandOf names the command of a git by its arguments, without the
// settings ahead of it.
func commandOf(args []string) string {
	for len(args) > 2 && args[0] == "-c" {
		args = args[2:]
	}
	return "git " + args[0]
}

// front runs git in the process group of this process, which is the
// terminal's foreground one, so that a signer or a hook can ask there. When
// ctx ends git is asked to end, and killed when it has not after a while.
func (g watchedGit) front(ctx context.Context, env []string, said io.Writer, args []string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(plainEnv(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = g.stdin, said, said
	if g.editor {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
	cut bool
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if over := len(w.buf) - w.max; over > 0 {
		w.buf = append(w.buf[:0], w.buf[over:]...)
		w.cut = true
	}
	return len(p), nil
}

// escapes are the sequences a program colours its output with.
var escapes = regexp.MustCompile("\x1b\\[[0-9;:?]*[ -/]*[@-~]")

// String is what was kept as plain text, from the start of a line.
func (w *tailWriter) String() string {
	b := w.buf
	if w.cut {
		if i := bytes.IndexByte(b, '\n'); i >= 0 && i+1 < len(b) {
			b = b[i+1:]
		}
	}
	s := escapes.ReplaceAllString(strings.ToValidUTF8(string(b), "\uFFFD"), "")
	s = strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	for len(s) > w.max {
		_, n := utf8.DecodeRuneInString(s)
		s = s[n:]
	}
	return s
}
