package tui

import (
	"bytes"
	"context"
	"image/color"
	"io"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/testkit"
)

// lockedBuffer is the output of a program under test, read while it runs.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// errWriter fails every write with err, counting them.
type errWriter struct {
	err error
	mu  sync.Mutex
	n   int
}

func (w *errWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.n++
	w.mu.Unlock()
	return 0, w.err
}

// errReader returns err from every read.
type errReader struct{ err error }

func (r errReader) Read(p []byte) (int, error) { return 0, r.err }

// blockReader blocks every read until the test ends: a terminal nobody
// types into.
type blockReader struct{ done chan struct{} }

func (r blockReader) Read(p []byte) (int, error) {
	<-r.done
	return 0, io.EOF
}

// runView runs a view of c in the background with In and Out, at 80x24,
// and returns how it ended once it did.
func runView(t *testing.T, c conv.Conversation, in io.Reader, out io.Writer) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		res, err := Run(ctx, Options{Conv: c, In: in, Out: out, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Width: 80, Height: 24})
		if err == nil && !res.Gone && !res.Ended && ctx.Err() == nil {
			err = io.ErrUnexpectedEOF // ended for no reason
		}
		if err == nil && res.Gone {
			err = errGone
		}
		done <- err
	}()
	return done
}

// errGone stands for a Result with Gone in runView.
var errGone = &goneError{}

type goneError struct{}

func (*goneError) Error() string { return "the terminal is gone" }

// waitOutput waits until the output holds want after from, and returns
// where it ends.
func waitOutput(t *testing.T, out *lockedBuffer, from int, want string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := out.String()
		if i := strings.Index(s[from:], want); i >= 0 {
			return from + i + len(want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the output has no %q after byte %d:\n%q", want, from, s[from:])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTheViewWritesWorkingBlockedAndIdleWithOsc7501AndTheTitleWithOsc2(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	out := &lockedBuffer{}
	in, typing := io.Pipe()
	t.Cleanup(func() { typing.Close() })
	done := runView(t, c, in, out)

	waitOutput(t, out, 0, ansi.SetWindowTitle("devtools ai"))
	at := waitOutput(t, out, 0, "\x1b]7501;state=idle")
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
	c.Push(conv.Event{Kind: conv.KindTitle, Title: "Write a parser"})
	at = waitOutput(t, out, at, "\x1b]7501;state=working")
	waitOutput(t, out, 0, ansi.SetWindowTitle("Write a parser"))
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	at = waitOutput(t, out, at, "\x1b]7501;state=blocked")
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	at = waitOutput(t, out, at, "\x1b]7501;state=idle")
	if s := out.String(); !strings.Contains(s, ansi.SetProgramStatus(tea.ProgramStatus{State: tea.ProgramStateBlocked, Kind: tea.ProgramStatusKindQuestion})) {
		t.Fatalf("blocked is not reported as a question:\n%q", s)
	}

	// The conversation ends while it works, as a host that stops ends it:
	// the view reports idle and stays, until ctrl+d quits it.
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
	at = waitOutput(t, out, at, "\x1b]7501;state=working")
	hostEnds(c)
	waitOutput(t, out, at, "\x1b]7501;state=idle")
	select {
	case err := <-done:
		t.Fatalf("the view ended with the conversation, with %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	io.WriteString(typing, "\x04")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ctrl+d after the end ended the view with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ctrl+d did not end the view of an ended conversation")
	}
}

func TestAViewWhoseEventsEndWithoutTheHostSayingSoReportsTheConnectionLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(c *aitest.Conversation)
		lost bool
	}{
		{"lost", func(c *aitest.Conversation) { c.End() }, true},
		{"ended", hostEnds, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := aitest.NewConversation(fakeState(harness.Claude))
			c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
			out := &lockedBuffer{}
			in, typing := io.Pipe()
			t.Cleanup(func() { typing.Close() })
			got := make(chan Result, 1)
			go func() {
				res, _ := Run(context.Background(), Options{Conv: c, In: in, Out: out, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Width: 80, Height: 24})
				got <- res
			}()
			at := waitOutput(t, out, 0, "\x1b]7501;state=working")
			tc.end(c)
			waitOutput(t, out, at, "\x1b]7501;state=idle")
			time.Sleep(100 * time.Millisecond)
			io.WriteString(typing, "\x04")
			select {
			case res := <-got:
				if !res.Ended || res.Lost != tc.lost || res.Gone {
					t.Fatalf("the view ended with %+v", res)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ctrl+d did not end the view")
			}
		})
	}
}

func TestATerminalThatIsGoneIsNotFatal(t *testing.T) {
	cases := []struct {
		name string
		in   io.Reader
		out  func() io.Writer
	}{
		{"EOF on a read", strings.NewReader(""), func() io.Writer { return &lockedBuffer{} }},
		{"EIO on a read", errReader{syscall.EIO}, func() io.Writer { return &lockedBuffer{} }},
		{"EIO on a write", blockReader{done: make(chan struct{})}, func() io.Writer { return &errWriter{err: syscall.EIO} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := aitest.NewConversation(fakeState(harness.Claude))
			c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
			done := runView(t, c, tc.in, tc.out())
			select {
			case err := <-done:
				if err != errGone {
					t.Fatalf("the view ended with %v, want the terminal gone", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the view did not end when its terminal went away")
			}
			// The conversation goes on: nothing was interrupted, and it
			// still takes messages.
			if calls := c.Calls(); len(calls) != 0 {
				t.Fatalf("the view called the conversation: %+v", calls)
			}
			if _, err := c.Send(context.Background(), harness.Input{Text: "still here"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAWriteAfterTheTerminalWentIsDroppedQuietly(t *testing.T) {
	term := newTerminal()
	w := &errWriter{err: syscall.EIO}
	out := term.wrapOut(w)
	for range 3 {
		if n, err := out.Write([]byte("frame")); n != 5 || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if !term.isGone() || w.n != 1 {
		t.Fatalf("gone %v after %d writes reached the terminal, want 1", term.isGone(), w.n)
	}
	// A write that fails for another reason is no hangup.
	term = newTerminal()
	term.wrapOut(&errWriter{err: syscall.EAGAIN}).Write([]byte("x"))
	if term.isGone() {
		t.Fatal("EAGAIN marked the terminal gone")
	}
}

func TestAMode2027ReportSwitchesTheWidthFallbackOff(t *testing.T) {
	m := newModel(t, nil, 80, 24, nil)
	m.Update(tea.ModeReportMsg{Mode: ansi.ModeAutoWrap, Value: ansi.ModeSet})
	if m.p.Mode2027 {
		t.Fatal("another mode's report switched the fallback off")
	}
	m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeNotRecognized})
	if m.p.Mode2027 {
		t.Fatal("a terminal without mode 2027 switched the fallback off")
	}
	m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeSet})
	if !m.p.Mode2027 {
		t.Fatal("a report of mode 2027 left the fallback on")
	}
	// A new theme keeps it: the painter is built anew then.
	m.Update(tea.BackgroundColorMsg{Color: color.Black})
	if !m.p.Mode2027 {
		t.Fatal("a new theme turned the fallback back on")
	}
}

func TestTheViewRunsOnAPtyAndCtrlCEndsIt(t *testing.T) {
	master, slave := testkit.OpenPTY(t, 80, 24)
	out := &lockedBuffer{}
	go io.Copy(out, master)
	c := aitest.NewConversation(fakeState(harness.Claude))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var res Result
	go func() {
		var err error
		res, err = Run(ctx, Options{Conv: c, In: slave, Out: slave, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}})
		done <- err
	}()
	waitOutput(t, out, 0, "Write a message")
	if _, err := master.WriteString("hi\r"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(convCalls(c, "Send")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the message typed on the pty was not sent")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := convCalls(c, "Send")[0].Input.Text; got != "hi" {
		t.Fatalf("sent %q", got)
	}
	if _, err := master.WriteString("\x03"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || res.Gone || res.Ended {
			t.Fatalf("ctrl+c ended the view with %+v, %v", res, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ctrl+c did not end the view")
	}
}

// clusterOnScreen reports whether a cell of the model's last frame holds
// cluster cl.
func clusterOnScreen(m *Model, cl string) bool {
	m.View()
	w, h := m.canvas.Size()
	for y := range h {
		for x := range w {
			if m.canvas.At(x, y).S == cl {
				return true
			}
		}
	}
	return false
}

func TestTheComposerAndTablesKeepTheWidthFallbackUntilMode2027(t *testing.T) {
	const heart = "❤️" // VS16: two cells on the canvas, one by WcWidth
	for _, where := range []string{"composer", "table", "field"} {
		t.Run(where, func(t *testing.T) {
			c := aitest.NewConversation(fakeState(harness.Claude))
			m := newModel(t, c, 80, 24, nil)
			switch where {
			case "composer":
				m.comp.Insert("a" + heart + "b")
			case "table":
				item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "| a | b |\n|---|---|\n| " + heart + "x | y |\n"})
			case "field":
				c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "q", Text: "Which?", Other: true}}}})
				feed(m)
				m.card.other.Insert("a" + heart + "b")
			}
			feed(m)
			m.dirty = true
			if clusterOnScreen(m, heart) {
				t.Fatalf("the %s drew a cluster WcWidth measures otherwise before mode 2027:\n%s", where, screenText(m))
			}
			if !clusterOnScreen(m, "�") {
				t.Fatalf("the %s drew no stand-in:\n%s", where, screenText(m))
			}
			m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeSet})
			if !clusterOnScreen(m, heart) {
				t.Fatalf("the %s did not draw the cluster after mode 2027:\n%s", where, screenText(m))
			}
		})
	}
}

// terminalWaiters counts the goroutines that wait for a terminal to go.
func terminalWaiters() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Count(string(buf), "(*terminal).wait.func")
}

func TestAViewThatEndsLeavesNoWatchOfItsTerminal(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	in := blockReader{done: make(chan struct{})}
	defer close(in.done)
	go func() {
		_, err := Run(ctx, Options{Conv: c, In: in, Out: &lockedBuffer{}, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Width: 80, Height: 24})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for terminalWaiters() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the view never watched its terminal")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for terminalWaiters() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d watches of the terminal outlived the view", terminalWaiters())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
