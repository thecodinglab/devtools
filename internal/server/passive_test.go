package server

import (
	"slices"
	"testing"
	"time"

	"devtools/internal/pane"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
	"devtools/internal/vt"
)

// phone dials the connection of a phone: interactive, over the bridge,
// without colours, as docs/mobile-protocol.md, section 2, has it.
func (ts *testServer) phone(caps ...string) *prototest.Client {
	ts.t.Helper()
	h := prototest.Interactive()
	h.Colors, h.Remote, h.Caps = nil, true, caps
	return prototest.Dial(ts.t, ts.socket, h)
}

// watch sets a passive view.
func watch(c *prototest.Client, session, pane string) proto.ViewOK {
	return c.View(proto.ViewSet{Session: session, Pane: pane, Passive: true})
}

// desk is a session a window displays: two panes in the tab of the first,
// and a second tab, which is the current one.
type desk struct {
	ts         *testServer
	win        *prototest.Client
	s, t1, t2  string
	p1, p2, p3 string
	f1, f2, f3 *fakePane
}

func newDesk(t *testing.T, opts ...func(*Options)) *desk {
	t.Helper()
	ts := newTestServer(t, opts...)
	c := ts.oneshot()
	d := &desk{ts: ts}
	d.s, d.t1, d.p1 = ts.open(c)
	h := prototest.Interactive()
	h.Caps = []string{proto.CapAgents, proto.CapGraphics}
	d.win = prototest.Dial(t, ts.socket, h)
	ts.view(d.win, d.s, 100, 30)
	d.f1 = ts.pane(d.p1)
	var sp proto.PaneSplitResult
	ok(t, c, proto.PaneSplit{Pane: d.p1, Direction: proto.SplitRight}).Msg.Decode(&sp)
	d.p2, d.f2 = sp.Pane, ts.pane(sp.Pane)
	var tn proto.TabNewResult
	ok(t, c, proto.TabNew{Session: d.s}).Msg.Decode(&tn)
	d.t2, d.p3, d.f3 = tn.Tab, tn.Pane, ts.pane(tn.Pane)
	focusIs(t, d.f3, true)
	return d
}

// all is everything a passive view must leave as it is, read once the
// server has nothing left to do.
type all struct {
	size               [2]int
	session            proto.Session
	tabs               []proto.Tab
	panes              []proto.Pane
	resizes1, resizes3 int
	colors1, colors3   int
	focus1, focus3     int
	graphics1, started int
	interact           int
}

func (d *desk) all() all {
	d.ts.t.Helper()
	d.ts.sync(d.win)
	time.Sleep(50 * time.Millisecond) // the goroutines of the focus reports
	st := d.ts.stateGet(d.win)
	a := all{size: d.ts.size(d.s), session: st.Sessions[0], tabs: st.Tabs, panes: st.Panes, started: d.ts.panes.started()}
	d.f1.mu.Lock()
	a.resizes1 = len(d.f1.resizes)
	d.f1.mu.Unlock()
	d.f3.mu.Lock()
	a.resizes3 = len(d.f3.resizes)
	d.f3.mu.Unlock()
	a.colors1, a.colors3 = len(d.f1.colorLog()), len(d.f3.colorLog())
	a.focus1, a.focus3 = len(d.f1.focusCalls()), len(d.f3.focusCalls())
	d.ts.do(func(c *core) {
		c.handles[d.p1].mu.Lock()
		a.graphics1 = c.handles[d.p1].graphics
		c.handles[d.p1].mu.Unlock()
		a.interact = int(c.ticks)
	})
	return a
}

func (d *desk) unchanged(before all, what string) {
	d.ts.t.Helper()
	if after := d.all(); !equalAll(before, after) {
		d.ts.t.Fatalf("%s changed something at the desk:\n before %+v\n after  %+v", what, before, after)
	}
}

func equalAll(a, b all) bool {
	same := equalSession(a.session, b.session) && slices.EqualFunc(a.panes, b.panes, equalPane) &&
		slices.EqualFunc(a.tabs, b.tabs, func(x, y proto.Tab) bool {
			return x.ID == y.ID && x.Focused == y.Focused && x.Zoomed == y.Zoomed && slices.Equal(x.Panes, y.Panes)
		})
	a.session, a.tabs, a.panes, b.session, b.tabs, b.panes = proto.Session{}, nil, nil, proto.Session{}, nil, nil
	return same && a.size == b.size && a.resizes1 == b.resizes1 && a.resizes3 == b.resizes3 && a.colors1 == b.colors1 &&
		a.colors3 == b.colors3 && a.focus1 == b.focus1 && a.focus3 == b.focus3 && a.graphics1 == b.graphics1 &&
		a.started == b.started && a.interact == b.interact
}

func TestAPassiveViewShowsAPaneOfAnotherTabAndChangesNothing(t *testing.T) {
	d := newDesk(t)
	ph := d.ts.phone()
	if !slices.Contains(ph.Welcome().Caps, proto.CapViewPassive) {
		t.Fatalf("welcome.caps %v lacks %s", ph.Welcome().Caps, proto.CapViewPassive)
	}
	before := d.all()

	got := watch(ph, d.s, d.p1)
	if got.Session != d.s || got.Tab != d.t1 || got.Dir != before.session.Dir || !slices.Equal(got.Panes, []string{d.p1}) {
		t.Fatalf("view.ok %+v", got)
	}
	d.f1.write(3, "for the phone")
	ph.WaitFor(d.p1, "for the phone")
	// Half of the desk's width, as the pane has it.
	frames, _ := framesOf(t, ph, 0, d.p1)
	if f := frames[0]; f.Cols != d.f1.lastResize()[0] || f.Rows != 30 || !f.Full {
		t.Fatalf("the first frame is %dx%d full=%t, the pane %v", f.Cols, f.Rows, f.Full, d.f1.lastResize())
	}
	d.unchanged(before, "a passive view.set")

	// What the phone sends reaches its pane, and nothing else.
	ph.Key(d.p1, "x", 0, "x")
	ph.Send(proto.Paste{Pane: d.p1, Text: "words"})
	ph.Send(proto.Mouse{Pane: d.p1, Kind: "press", Button: "left", X: 1, Y: 1})
	ph.Key(d.p3, "y", 0, "y") // not the pane it shows
	ph.Send(proto.PaneScroll{Pane: d.p1})
	ph.Send(proto.Focus{Focused: false})
	ph.Send(proto.Focus{Focused: true})
	ph.Send(proto.ViewColors{Fg: "#111111", Bg: "#fafafa"})
	ph.Send(proto.ViewResize{Cols: 40, Rows: 20})
	d.ts.sync(ph)
	if want := []string{"key x", `paste "words" first=true last=true`, "mouse press left 1 1"}; !slices.Equal(d.f1.inputLog(), want) {
		t.Fatalf("the pane got %q, want %q", d.f1.inputLog(), want)
	}
	if len(d.f3.inputLog()) != 0 {
		t.Fatalf("a pane the phone does not show got %q", d.f3.inputLog())
	}
	d.unchanged(before, "the input of a passive view")
	d.ts.do(func(c *core) {
		for _, cn := range c.reg.list() {
			if cn.visitor && (!cn.focused || cn.colorsKnown || !cn.lastInput.IsZero() || cn.typed.IsZero()) {
				t.Errorf("focused %t, colours known %t, last input %v, typed %v", cn.focused, cn.colorsKnown, cn.lastInput, cn.typed)
			}
		}
	})

	// The desk goes to another tab and back: the sequence of the phone's
	// frames goes on (prototest fails otherwise).
	ok(t, d.win, proto.TabSelect{Session: d.s, Tab: d.t1})
	d.f1.write(4, "still there")
	ph.WaitFor(d.p1, "still there")
	ok(t, d.win, proto.TabSelect{Session: d.s, Tab: d.t2})
	d.f1.write(5, "and there")
	ph.WaitFor(d.p1, "and there")
}

func TestAPassiveViewLeavesDoneAndShownAsTheyAre(t *testing.T) {
	ts := agentServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	win := agentsWindow(t, ts)
	ts.view(win, s, 80, 24)
	f := runClaude(t, ts, win, p, fakePidBase+9700)
	win.Send(proto.Focus{Focused: false})
	ph := ts.phone()
	watch(ph, s, p)
	ts.sync(win)
	f.report(vt.AgentReport{State: "working", Kind: "claude"})
	waitStatus(win, p, proto.StatusWorking)
	from := len(win.Received())
	f.report(vt.AgentReport{State: "idle", Kind: "claude"})
	waitStatus(win, p, proto.StatusDone)
	m := win.WaitMessage(proto.TypeEventAgent, from)
	var ev proto.AgentEvent
	m.Decode(&ev)
	if ev.Shown {
		t.Error("event.agent says the pane is shown while only a phone shows it")
	}
	ph.Key(p, "x", 0, "x")
	ph.Send(proto.Focus{Focused: true})
	ts.sync(ph)
	if a := ts.stateGet(win).Agents[0]; a.Status != proto.StatusDone {
		t.Fatalf("the phone turned done into %s", a.Status)
	}
}

func agentsWindow(t *testing.T, ts *testServer) *prototest.Client {
	h := prototest.Interactive()
	h.Caps = []string{proto.CapAgents}
	return prototest.Dial(t, ts.socket, h)
}

func TestAPassiveViewStartsNothing(t *testing.T) {
	ts := newTestServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	ph := ts.phone()
	if r := ph.Request(proto.ViewSet{Session: s, Pane: p, Passive: true}); r.OK || r.Code != proto.CodeNoPane {
		t.Fatalf("a dormant pane was answered %+v", r)
	}
	for name, q := range map[string]proto.ViewSet{
		"no pane": {Session: s, Passive: true}, "a dir": {Dir: ts.dir, Pane: p, Passive: true}, "nothing": {Passive: true},
	} {
		if r := ph.Request(q); r.OK || r.Code != proto.CodeInvalid {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := ph.Request(proto.ViewSet{Session: "s99", Pane: p, Passive: true}); r.OK || r.Code != proto.CodeNoSession {
		t.Errorf("a wrong session: %+v", r)
	}
	if ts.panes.started() != 0 {
		t.Fatal("a passive view started a pane")
	}

	win := ts.interactive()
	ts.view(win, s, 80, 24)
	f := ts.pane(p)
	f.write(0, "the end")
	f.exit(0, "SIGKILL")
	win.WaitState("the pane exited", func(st proto.State) bool { return st.Panes[p].State == proto.PaneExited })
	watch(ph, s, p)
	ph.WaitFor(p, "the end")
	ph.Key(p, "enter", 0, "")
	ts.sync(ph)
	if n := ts.panes.started(); n != 1 {
		t.Fatalf("enter of a passive view started the program again (%d starts)", n)
	}
	// Enter at the desk does, and the phone sees the new program.
	win.Key(p, "enter", 0, "")
	testkit.Eventually(t, 5*time.Second, "the program starts again", func() bool { return ts.panes.started() == 2 })
	ts.pane(p).write(0, "again")
	ph.WaitFor(p, "again")
}

func TestAPassiveViewGetsTheClipboardOnlyWhenItAsked(t *testing.T) {
	d := newDesk(t)
	clip := func(f *fakePane, text string) {
		f.o.Notify(pane.Event{Pane: f.o.ID, Kind: pane.Clipboard, Clipboard: []byte(text)})
	}
	count := func(c *prototest.Client) int { ms, _ := messagesOf(c, 0, proto.TypeEventClipboard); return len(ms) }
	quiet, asks := d.ts.phone(), d.ts.phone()
	watch(quiet, d.s, d.p1)
	asks.View(proto.ViewSet{Session: d.s, Pane: d.p1, Passive: true, Clipboard: true})
	clip(d.f1, "one")  // the pane of the phones, in a tab the desk does not show
	clip(d.f2, "two")  // beside it
	clip(d.f3, "desk") // the current tab
	d.win.WaitMessage(proto.TypeEventClipboard, 0)
	d.ts.sync(asks)
	d.ts.sync(quiet)
	d.ts.sync(d.win)
	if a, q, w := count(asks), count(quiet), count(d.win); a != 1 || q != 0 || w != 1 {
		t.Fatalf("the clipboard came %d times to the one that asked, %d to the other, %d to the desk", a, q, w)
	}
}

func TestAPassiveViewEndsWithItsPaneAndItsSession(t *testing.T) {
	d := newDesk(t)
	ph := d.ts.phone()
	watch(ph, d.s, d.p1)
	ok(t, d.win, proto.PaneClose{Pane: d.p1})
	ph.WaitState("the pane is gone", func(st proto.State) bool { _, ok := st.Panes[d.p1]; return !ok })
	ph.Key(d.p1, "x", 0, "x")
	watch(ph, d.s, d.p2)
	d.f2.write(0, "the other")
	ph.WaitFor(d.p2, "the other")
	ok(t, d.win, proto.SessionClose{Session: d.s})
	ph.WaitMessage(proto.TypeViewEnded, 0)
	if err := ph.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestFitTakesTheSizeAndGivesItBack(t *testing.T) {
	ends := map[string]func(d *desk, ph *prototest.Client){
		"a passive view.set": func(d *desk, ph *prototest.Client) { watch(ph, d.s, d.p1) },
		"view.clear":         func(d *desk, ph *prototest.Client) { ph.Send(proto.ViewClear{}) },
		"the end":            func(d *desk, ph *prototest.Client) { ph.Close() },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			ph := d.ts.phone()
			fit := proto.ViewSet{Session: d.s, Pane: d.p3, Cols: 45, Rows: 50}

			// With a window that shows the session.
			watch(ph, d.s, d.p3)
			ph.View(fit)
			d.ts.waitSize(d.s, d.f3, [2]int{45, 50})
			end(d, ph)
			d.ts.waitSize(d.s, d.f3, [2]int{100, 30})

			// Without one: the size the session had, although the window
			// that had it left meanwhile, and a second phone came.
			ph, second := d.ts.phone(), d.ts.phone()
			watch(ph, d.s, d.p3)
			ph.View(fit)
			d.ts.waitSize(d.s, d.f3, [2]int{45, 50})
			d.win.Send(proto.ViewClear{})
			d.ts.sync(d.win)
			watch(second, d.s, d.p3)
			second.View(proto.ViewSet{Session: d.s, Cols: 60, Rows: 40})
			d.ts.waitSize(d.s, d.f3, [2]int{60, 40})
			end(d, ph)
			d.ts.sync(d.win)
			if got := d.ts.size(d.s); got != [2]int{60, 40} {
				t.Fatalf("the size went from under the second phone: %v", got)
			}
			if c, r := savedSize(d.ts, d.s); c != 100 || r != 30 {
				t.Fatalf("state.json would hold %dx%d", c, r)
			}
			end(d, second)
			d.ts.waitSize(d.s, d.f3, [2]int{100, 30})
			d.ts.do(func(c *core) {
				if len(c.lent) != 0 {
					t.Errorf("%d sessions are still lent", len(c.lent))
				}
			})
		})
	}
}

func savedSize(ts *testServer, s string) (cols, rows int) {
	ts.do(func(c *core) {
		for _, x := range c.saved().Sessions {
			if x.ID == s {
				cols, rows = x.Cols, x.Rows
			}
		}
	})
	return cols, rows
}

func TestAWindowThatTakesTheSizeBackKeepsIt(t *testing.T) {
	d := newDesk(t)
	ph := d.ts.phone()
	watch(ph, d.s, d.p3)
	ph.View(proto.ViewSet{Session: d.s, Cols: 45, Rows: 50})
	d.ts.waitSize(d.s, d.f3, [2]int{45, 50})
	d.win.Key(d.p3, "x", 0, "x")
	d.ts.waitSize(d.s, d.f3, [2]int{100, 30})
	d.win.Send(proto.ViewResize{Cols: 90, Rows: 25})
	d.ts.waitSize(d.s, d.f3, [2]int{90, 25})
	ph.Close()
	d.win.Close()
	testkit.Eventually(t, 5*time.Second, "both are gone", func() bool { return d.ts.connsOnTheLoop() == 1 })
	if got := d.ts.size(d.s); got != [2]int{90, 25} {
		t.Fatalf("the session has %v, not what the window left it", got)
	}
}

// A window that never asked for a passive view is served as before: the
// session keeps the size of the last one that showed it.
func TestAWindowsSizeStaysWhenItLeaves(t *testing.T) {
	d := newDesk(t)
	b := d.ts.interactive()
	d.ts.view(b, d.s, 80, 20)
	d.ts.waitSize(d.s, d.f3, [2]int{80, 20})
	d.win.Send(proto.ViewClear{})
	d.ts.sync(d.win)
	b.Close()
	testkit.Eventually(t, 5*time.Second, "it is gone", func() bool { return d.ts.connsOnTheLoop() == 2 })
	if got := d.ts.size(d.s); got != [2]int{80, 20} {
		t.Fatalf("the session has %v", got)
	}
}
