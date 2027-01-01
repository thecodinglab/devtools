package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
)

// openAI asks for a pane of the conversation id in dir.
func openAI(t *testing.T, c *prototest.Client, id, dir string) proto.AIOpenResult {
	t.Helper()
	var res proto.AIOpenResult
	ok(t, c, proto.AIOpen{Conversation: id, Cwd: dir, Name: "devtools/feature"}).Msg.Decode(&res)
	return res
}

func resumes(f *fakePane, id string) bool {
	return len(f.o.Argv) == 4 && strings.Contains(f.o.Argv[3], "devtools ai resume "+id+" || true; exec ")
}

func TestAiOpenStartsAPaneInATabThatIsNotMadeCurrent(t *testing.T) {
	ts := agentServer(t)
	win := ts.interactive()
	if !slices.Contains(win.Welcome().Caps, proto.CapAIOpen) {
		t.Fatalf("welcome.caps %v lacks %s", win.Welcome().Caps, proto.CapAIOpen)
	}
	s, tab, p := ts.open(ts.oneshot())
	ts.view(win, s, 100, 30)
	ts.pane(p)

	ph := ts.phone()
	got := openAI(t, ph, aiConv, ts.dir)
	if !got.Started || got.Session != s || got.Tab == tab || got.Pane == p {
		t.Fatalf("ai.open answered %+v beside pane %s of tab %s", got, p, tab)
	}
	f := ts.pane(got.Pane)
	if !resumes(f, aiConv) || f.lastResize() != [2]int{100, 30} {
		t.Fatalf("the pane runs %q at %v", f.o.Argv, f.lastResize())
	}
	st := ts.stateGet(win)
	if x := st.Sessions[0]; x.Current != tab || len(x.Tabs) != 2 || x.Tabs[1] != got.Tab {
		t.Fatalf("the session is %+v after ai.open", x)
	}
	// A repeat, from another connection too, gives the same pane.
	for _, c := range []*prototest.Client{ph, ts.oneshot(), win} {
		again := openAI(t, c, aiConv, ts.dir)
		want := got
		want.Started = false
		if again != want {
			t.Fatalf("a repeat was answered %+v, want %+v", again, want)
		}
	}
	if n := ts.panes.started(); n != 2 {
		t.Fatalf("%d panes were started, want 2", n)
	}
	// It is saved: a restart brings the conversation back.
	waitSavedAI(t, ts, got.Pane, aiConv)

	other := openAI(t, ph, hostID(7), ts.dir)
	if other.Pane == got.Pane || !other.Started {
		t.Fatalf("another conversation was given %+v", other)
	}
}

func TestAiOpenInADirectoryWithoutASessionOpensOne(t *testing.T) {
	ts := agentServer(t)
	got := openAI(t, ts.oneshot(), aiConv, ts.dir)
	st := ts.stateGet(ts.oneshot())
	if len(st.Sessions) != 1 || st.Sessions[0].Label != "devtools/feature" || len(st.Tabs) != 1 || st.Tabs[0].Panes[0] != got.Pane {
		t.Fatalf("ai.open %+v left the state %+v", got, st)
	}
	if f := ts.pane(got.Pane); !resumes(f, aiConv) {
		t.Fatalf("the pane runs %q", f.o.Argv)
	}
	// A window that opens it displays the running pane at its own size.
	win := ts.interactive()
	ts.view(win, got.Session, 90, 25)
	ts.waitSize(got.Session, ts.pane(got.Pane), [2]int{90, 25})
	if n := ts.panes.started(); n != 1 {
		t.Fatalf("%d starts", n)
	}
}

func TestAiOpenRefusals(t *testing.T) {
	ts := agentServer(t)
	c := ts.oneshot()
	for name, tc := range map[string]struct {
		q    proto.AIOpen
		code string
	}{
		"not an id":      {proto.AIOpen{Conversation: "latest", Cwd: ts.dir}, proto.CodeInvalid},
		"no id":          {proto.AIOpen{Cwd: ts.dir}, proto.CodeInvalid},
		"a relative dir": {proto.AIOpen{Conversation: aiConv, Cwd: "work"}, proto.CodeInvalid},
		"no such dir":    {proto.AIOpen{Conversation: aiConv, Cwd: filepath.Join(ts.dir, "gone")}, proto.CodeNoDir},
	} {
		if r := c.Request(tc.q); r.OK || r.Code != tc.code {
			t.Errorf("%s: %+v, want %s", name, r, tc.code)
		}
	}
	if st := ts.stateGet(c); len(st.Sessions) != 0 {
		t.Fatalf("a refused ai.open opened %+v", st.Sessions)
	}
	for i := range maxReserved {
		openAI(t, c, hostID(i+1), ts.dir)
	}
	if r := c.Request(proto.AIOpen{Conversation: aiConv, Cwd: ts.dir}); r.OK || r.Code != proto.CodeLimit {
		t.Errorf("one conversation too many: %+v", r)
	}

	shell := newTestServer(t, func(o *Options) { o.Shell = []string{"/bin/bash", "--norc"} })
	c = shell.oneshot()
	if slices.Contains(c.Welcome().Caps, proto.CapAIOpen) {
		t.Errorf("a server with a configured shell announces %s", proto.CapAIOpen)
	}
	if r := c.Request(proto.AIOpen{Conversation: aiConv, Cwd: shell.dir}); r.OK || r.Code != proto.CodeUnsupported {
		t.Errorf("a configured shell: %+v", r)
	}
}

// A conversation that a pane sleeps with is started in that pane.
func TestAiOpenStartsThePaneThatSleepsWithTheConversation(t *testing.T) {
	ts := agentServer(t)
	c := ts.oneshot()
	s, _, _ := ts.open(c)
	first := openAI(t, c, aiConv, ts.dir)
	waitSavedAI(t, ts, first.Pane, aiConv)
	ts.s.Shutdown()

	next := newTestServer(t, func(o *Options) { o.StateDir = ts.state })
	c = next.oneshot()
	before := next.stateGet(c)
	got := openAI(t, c, aiConv, ts.dir)
	if got.Pane != first.Pane || !got.Started || got.Session != s {
		t.Fatalf("after a restart ai.open gave %+v, the conversation sleeps in %+v", got, first)
	}
	if f := next.pane(got.Pane); !resumes(f, aiConv) {
		t.Fatalf("the pane runs %q", f.o.Argv)
	}
	after := next.stateGet(c)
	if len(after.Tabs) != len(before.Tabs) || after.Sessions[0].Current != before.Sessions[0].Current {
		t.Fatalf("the tabs changed: %+v, before %+v", after.Tabs, before.Tabs)
	}
	if n := next.panes.started(); n != 1 {
		t.Fatalf("%d panes were started", n)
	}
}

// fallBack makes the pane's shell what the pane's command ends with: the
// login shell in the foreground.
func fallBack(t *testing.T, f *fakePane) {
	t.Helper()
	shell := f.Info().Shell
	setProcs(t, platform.Proc{Pid: shell, PPid: 1, Pgid: shell, Name: "sh", Args: []string{"/bin/sh", "-l"}})
	f.write(0, "$ ") // its prompt
}

func (ts *testServer) failed(conv string) (failed, reserved bool) {
	ts.do(func(c *core) {
		if r, ok := c.reserved[conv]; ok {
			failed, reserved = r.failed, true
		}
	})
	return failed, reserved
}

func TestAnAttemptThatFailedIsRepeatedInItsPane(t *testing.T) {
	shortGrace(t, 100*time.Millisecond)
	ts := agentServer(t)
	c := ts.oneshot()
	got := openAI(t, c, aiConv, ts.dir)
	f := ts.pane(got.Pane)

	// While the shell's startup files still run, also past the grace of the
	// record, a repeat starts nothing.
	shell := f.Info().Shell
	setProcs(t, platform.Proc{Pid: shell, PPid: 1, Pgid: shell, Name: "sh", Args: append([]string{"-sh"}, f.o.Argv[1:]...)})
	f.write(0, "loading")
	time.Sleep(3 * resumeGrace)
	if again := openAI(t, c, aiConv, ts.dir); again.Started || again.Pane != got.Pane {
		t.Fatalf("a repeat during the start was answered %+v", again)
	}

	fallBack(t, f)
	testkit.Eventually(t, 5*time.Second, "the shell is noticed", func() bool { failed, _ := ts.failed(aiConv); return failed })
	waitSavedAI(t, ts, got.Pane, "")
	again := openAI(t, c, aiConv, ts.dir)
	if !again.Started || again.Pane != got.Pane {
		t.Fatalf("after a failure ai.open gave %+v, want the pane %s started again", again, got.Pane)
	}
	if n := ts.pane(got.Pane); n == f || !resumes(n, aiConv) {
		t.Fatal("the pane's program was not started again")
	}
	testkit.Eventually(t, 5*time.Second, "the old program is closed", f.isClosed)

	// A shell somebody typed into is theirs.
	f = ts.pane(got.Pane)
	fallBack(t, f)
	testkit.Eventually(t, 5*time.Second, "the shell is noticed again", func() bool { failed, _ := ts.failed(aiConv); return failed })
	win := ts.interactive()
	ts.view(win, got.Session, 80, 24)
	win.Key(got.Pane, "l", 0, "l")
	ts.sync(win)
	third := openAI(t, c, aiConv, ts.dir)
	if third.Pane == got.Pane || !third.Started || f.isClosed() {
		t.Fatalf("ai.open took the shell of the user: %+v", third)
	}
}

func TestAConversationThatWasSeenIsFoundByItsRecord(t *testing.T) {
	ts := agentServer(t)
	c, w := ts.oneshot(), ts.interactive()
	ts.open(c)
	got := openAI(t, c, aiConv, ts.dir)
	pgid := fakePidBase + 9800
	writeAIRun(t, ts, pgid, aiConv)
	f := runAI(t, ts, w, got.Pane, pgid, "resume", aiConv)
	testkit.Eventually(t, 5*time.Second, "the reservation ends", func() bool { _, reserved := ts.failed(aiConv); return !reserved })
	if again := openAI(t, c, aiConv, ts.dir); again.Started || again.Pane != got.Pane {
		t.Fatalf("a running conversation: %+v", again)
	}
	// The user ended it at the desk: its pane is their shell.
	shell := f.Info().Shell
	setProcs(t, platform.Proc{Pid: shell, PPid: 1, Pgid: shell, Name: "sh", Args: []string{"/bin/sh", "-l"}})
	f.setFg(shell)
	w.WaitState("the agent ended", func(st proto.State) bool { return len(st.Agents) == 0 })
	if again := openAI(t, c, aiConv, ts.dir); !again.Started || again.Pane == got.Pane || f.isClosed() {
		t.Fatalf("a conversation that ended: %+v", again)
	}
}

func TestTheConversationOfAPaneIsToldAndFollowed(t *testing.T) {
	old := resumeRefresh
	resumeRefresh = 50 * time.Millisecond
	t.Cleanup(func() { resumeRefresh = old })
	ts := agentServer(t)
	s, _, p := ts.open(ts.oneshot())
	w := ts.interactive()
	ts.view(w, s, 80, 24)
	pgid := fakePidBase + 9850
	f := runAI(t, ts, w, p, pgid)
	says := func(id string) {
		t.Helper()
		w.WaitState("the conversation is "+id, func(st proto.State) bool { return st.Agents[p].Conversation == id })
	}
	if id := ts.stateGet(w).Agents[0].Conversation; id != "" {
		t.Fatalf("a conversation without a run file is %q", id)
	}
	// A view of a host elsewhere has a view file and no run file. It is
	// told, and never resumed.
	writeAIView(t, ts, pgid, hostID(3))
	f.write(1, "drawing")
	says(hostID(3))
	if r := savedResume(t, ts, p); r != nil {
		t.Fatalf("a view is saved as %+v", r)
	}
	// ai.open does not take the view for the conversation.
	if got := openAI(t, ts.oneshot(), hostID(3), ts.dir); got.Pane == p {
		t.Fatal("ai.open gave the pane of a view")
	}
	// The process runs a conversation itself now, then another.
	for i, id := range []string{aiConv, hostID(4)} {
		writeAIRun(t, ts, pgid, id)
		f.write(1, fmt.Sprint("drawing ", i))
		says(id)
		waitSavedAI(t, ts, p, id)
	}
	// A change of the status keeps it.
	f.report(aiReport("working"))
	if a := waitStatus(w, p, proto.StatusWorking); a.Conversation != hostID(4) {
		t.Fatalf("the agent is %+v", a)
	}
	// Claude Code in the same pane has none.
	runClaude(t, ts, w, p, pgid+10)
	if a := ts.stateGet(w).Agents; a[0].Conversation != "" {
		t.Fatalf("claude has the conversation %q", a[0].Conversation)
	}
}
