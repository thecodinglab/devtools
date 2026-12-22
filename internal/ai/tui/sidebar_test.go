package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/config"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The children of the tests: one working, one waiting on a question, one
// idle.
var someChildren = []Child{
	{ID: "11111111-1111-4111-8111-111111111111", Harness: harness.Claude, Status: conv.Working, Title: "Port the lexer to the new tokens"},
	{ID: "22222222-2222-4222-8222-222222222222", Harness: harness.Codex, Status: conv.Blocked, Title: "Write the release notes"},
	{ID: "33333333-3333-4333-8333-333333333333", Harness: harness.Claude, Status: conv.Idle, Title: "Check the benchmarks"},
}

var keyCtrlT = tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl}

// childrenOf is Options.Children of a test: list lists, and changed says
// that the children changed; nil: they never do.
func childrenOf(changed <-chan struct{}, list func(ctx context.Context, parent string) ([]Child, error)) ChildrenFunc {
	return func(_ context.Context, parent string) Children {
		return Children{List: func(ctx context.Context) ([]Child, error) { return list(ctx, parent) }, Changed: changed}
	}
}

// listChildren hands the model a poll's children, as the poll would.
func listChildren(m *Model, kids []Child) {
	m.Update(childrenMsg{children: kids})
}

// parentScene is a parent conversation with an exchange in it.
func parentScene(c *aitest.Conversation) {
	c.Push(conv.Event{Kind: conv.KindTitle, Title: "Release the parser"})
	userSaid(c, "u1", "Split the release into parts and hand them out.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "I spawned three conversations for the parts."})
}

// sidebarScreens runs scene at each size and compares each frame with its
// golden, named name-<size>.
func sidebarScreens(t *testing.T, name string, sizes [][2]int, scene func(t *testing.T, c *aitest.Conversation, m *Model)) {
	for _, size := range sizes {
		t.Run(sizeName(size), func(t *testing.T) {
			c := aitest.NewConversation(fakeState(harness.Claude))
			m := newModel(t, c, size[0], size[1], nil)
			parentScene(c)
			feed(m)
			scene(t, c, m)
			assertScreen(t, name+"-"+sizeName(size), m)
		})
	}
}

// sidebarRows returns the rows of the screen inside the sidebar.
func sidebarRows(t *testing.T, m *Model) []string {
	t.Helper()
	rows := strings.Split(screenText(m), "\n")
	r, ok := m.p.Rect(keySidebar)
	if !ok {
		t.Fatalf("no sidebar on screen:\n%s", strings.Join(rows, "\n"))
	}
	var out []string
	for y := r.Y; y < r.Y+r.H && y < len(rows); y++ {
		row := []rune(rows[y])
		if len(row) < r.X {
			out = append(out, "")
			continue
		}
		out = append(out, string(row[r.X:min(len(row), r.X+r.W)]))
	}
	return out
}

func TestTheSidebarListsLiveChildrenWithHarnessStatusAndTitle(t *testing.T) {
	sidebarScreens(t, "sidebar", [][2]int{{120, 30}, {160, 48}}, func(t *testing.T, c *aitest.Conversation, m *Model) {
		listChildren(m, someChildren)
		press(t, m, keyCtrlT)
		press(t, m, keyDown)
		side := strings.Join(sidebarRows(t, m), "\n")
		for _, want := range []string{
			"Port the lexer", "working", "Claude Code",
			"Write the release notes", ui.AgentWord("blocked"), "Codex",
			"Check the benchmarks", "idle",
		} {
			if !strings.Contains(side, want) {
				t.Errorf("the sidebar does not say %q:\n%s", want, side)
			}
		}
		if m.side.sel != 1 || m.side.selID != someChildren[1].ID {
			t.Errorf("down chose row %d (%s)", m.side.sel, m.side.selID)
		}
	})
}

func TestTheSidebarHidesWithoutChildrenAndOnANarrowTerminal(t *testing.T) {
	sidebarScreens(t, "sidebar-none", [][2]int{{160, 48}}, func(t *testing.T, c *aitest.Conversation, m *Model) {
		listChildren(m, nil)
		m.View()
		if _, ok := m.p.Rect(keySidebar); ok {
			t.Error("the sidebar shows without children")
		}
		press(t, m, keyCtrlT)
		if m.side.focused {
			t.Error("ctrl+t gave the keys to a sidebar that is not shown")
		}
	})
	sidebarScreens(t, "sidebar-narrow", [][2]int{{80, 24}}, func(t *testing.T, c *aitest.Conversation, m *Model) {
		listChildren(m, someChildren)
		m.View()
		if _, ok := m.p.Rect(keySidebar); ok {
			t.Error("the sidebar shows on a screen 80 wide")
		}
		// It reflows: wide enough it shows, with the keys; narrow again it
		// hides, and gives the keys back to the composer.
		m.Update(sizeMsg(140, 30))
		press(t, m, keyCtrlT)
		m.View()
		if r, ok := m.p.Rect(keySidebar); !ok || r.W != sidebarWidth(140) || !m.side.focused {
			t.Errorf("at 140 columns the sidebar is %d wide (%v), focused %v", r.W, ok, m.side.focused)
		}
		if r, ok := m.p.Rect(keyComposer); !ok || r.W != 140-sidebarWidth(140) {
			t.Errorf("the composer beside the sidebar is %d wide", r.W)
		}
		m.Update(sizeMsg(80, 24))
		if m.side.focused {
			t.Error("the hidden sidebar kept the keys")
		}
		typeText(t, m, "hi")
		if composerText(m) != "hi" {
			t.Errorf("the composer holds %q after the sidebar hid", composerText(m))
		}
		press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
		press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	})
}

func TestALongTitleIsCutToTheSidebar(t *testing.T) {
	long := "Rewrite the whole configuration parser so that every error points at the line and column it came from"
	sidebarScreens(t, "sidebar-long", [][2]int{{120, 30}}, func(t *testing.T, c *aitest.Conversation, m *Model) {
		listChildren(m, []Child{{ID: someChildren[0].ID, Harness: harness.Codex, Status: conv.Working, Title: long + "\x1b[2J"}})
		rows := sidebarRows(t, m)
		w := sidebarWidth(m.w)
		found := false
		for _, row := range rows {
			if ui.Width(row) > w {
				t.Errorf("the row %q is wider than the sidebar, %d", row, w)
			}
			if strings.Contains(row, "Rewrite the") {
				found = true
				if !strings.Contains(row, m.styles.theme.Glyph(ui.GlyphEllipsis)) || strings.Contains(row, "column") {
					t.Errorf("the long title is not cut: %q", row)
				}
			}
		}
		if !found {
			t.Fatalf("the title is not in the sidebar:\n%s", strings.Join(rows, "\n"))
		}
		if strings.Contains(screenText(m), "\x1b") {
			t.Error("the title's escape reached the screen")
		}
	})
}

// closingConv is a fake conversation that records its Close, as a remote
// conversation's connection is closed.
type closingConv struct {
	*aitest.Conversation
	closed atomic.Int32
}

func (c *closingConv) Close() error {
	c.closed.Add(1)
	return nil
}

// attachRig is a parent with the three children listed at 120x30, whose
// Attach opens the child asked for from kids, recording the ids; a test
// may make it wait (pend), for the views of every level, which share it.
type attachRig struct {
	parent *aitest.Conversation
	kids   map[string]*closingConv
	m      *Model

	mu      sync.Mutex
	ids     []string
	err     error
	pending *pendingAttach
}

func newAttachRig(t *testing.T) *attachRig {
	t.Helper()
	r := &attachRig{parent: aitest.NewConversation(fakeState(harness.Claude)), kids: map[string]*closingConv{}}
	for _, k := range someChildren {
		st := fakeState(k.Harness)
		st.ID, st.Title = k.ID, k.Title
		r.kids[k.ID] = &closingConv{Conversation: aitest.NewConversation(st)}
	}
	r.m = newModel(t, r.parent, 120, 30, nil)
	r.m.o.Attach = func(ctx context.Context, id string) (conv.Conversation, error) {
		r.mu.Lock()
		r.ids = append(r.ids, id)
		p, err := r.pending, r.err
		r.pending = nil
		r.mu.Unlock()
		if p != nil {
			p.wait(ctx)
		}
		if err != nil {
			return nil, err
		}
		return r.kids[id], nil
	}
	parentScene(r.parent)
	feed(r.m)
	listChildren(r.m, someChildren)
	return r
}

func (r *attachRig) attached() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ids)
}

// feedChild hands the child shown every event its subscription holds now,
// as the parent's program would.
func feedChild(m *Model) {
	cv := m.child
	evs, ended := drain(cv.m.sub, nil)
	if len(evs) == 0 && !ended {
		return
	}
	_, cmd := m.Update(childMsg{gen: cv.gen, msg: eventsMsg{events: evs, ended: ended}})
	_ = cmd
}

func TestSelectingAChildShowsItsConversationAndEscReturnsToTheParent(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	kid := r.kids[someChildren[1].ID]
	userSaid(kid.Conversation, "u1", "Write the release notes.")
	kid.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	kid.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{
		ID: "tone", Header: "Tone", Text: "Which tone should the notes take?", Options: []harness.Option{{Label: "Plain"}, {Label: "Lively"}},
	}}}})

	press(t, m, keyCtrlT)
	press(t, m, keyDown)
	press(t, m, keyEnter)
	if got := r.attached(); !slices.Equal(got, []string{someChildren[1].ID}) {
		t.Fatalf("Attach was asked for %q", got)
	}
	if m.child == nil || m.child.id != someChildren[1].ID {
		t.Fatalf("the child is not shown:\n%s", screenText(m))
	}
	screen := screenText(m.child.m)
	for _, want := range []string{"Write the release notes", ui.AI("child-of", "Release the parser"), "Which tone should the notes take?"} {
		if !strings.Contains(screen, want) {
			t.Errorf("the child's view does not say %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "I spawned three conversations") {
		t.Errorf("the child's view shows the parent's transcript:\n%s", screen)
	}
	// The frame of the program is the child's.
	if v := m.View(); !strings.Contains(v.Content, "Which tone") {
		t.Error("the program's frame is not the child's")
	}

	// The question is answered in the child, never in the parent.
	press(t, m, keyDown)
	press(t, m, keyEnter)
	answers := convCalls(kid.Conversation, "Answer")
	if len(answers) != 1 || answers[0].RequestID != "q1" || !slices.Equal(answers[0].Answer.Answers["tone"], []string{"Lively"}) {
		t.Fatalf("the child got the answers %+v", answers)
	}
	if n := len(convCalls(r.parent, "Answer")); n != 0 {
		t.Fatalf("the parent got %d answers", n)
	}
	// So does a message typed there, once the question is resolved.
	kid.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	kid.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feedChild(m)
	if m.child.m.card != nil {
		t.Fatal("the resolved question's card stays")
	}
	typeText(t, m, "Keep it short.")
	press(t, m, keyEnter)
	if sends := convCalls(kid.Conversation, "Send"); len(sends) != 1 || sends[0].Input.Text != "Keep it short." {
		t.Fatalf("the child got the sends %+v", sends)
	}
	if n := len(convCalls(r.parent, "Send")); n != 0 {
		t.Fatalf("the parent got %d sends", n)
	}

	// Events of the child reach its view.
	item(kid.Conversation, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Short it is."})
	feedChild(m)
	if !strings.Contains(screenText(m.child.m), "Short it is.") {
		t.Fatalf("the child's event is not shown:\n%s", screenText(m.child.m))
	}

	// esc goes back to the parent and closes the child's connection: the
	// first takes the child's composer to normal mode.
	if n := kid.closed.Load(); n != 0 {
		t.Fatalf("the child's connection was closed %d times while shown", n)
	}
	press(t, m, keyEsc)
	if m.child == nil || !m.child.m.vim.normal {
		t.Fatal("the first esc did not take the child's composer to normal mode")
	}
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc left the child shown")
	}
	if n := kid.closed.Load(); n != 1 {
		t.Fatalf("the child's connection was closed %d times after esc", n)
	}
	if n := len(convCalls(kid.Conversation, "Interrupt")) + len(convCalls(r.parent, "Interrupt")); n != 0 {
		t.Fatalf("esc interrupted %d times", n)
	}
	screen = screenText(m)
	if !strings.Contains(screen, "I spawned three conversations") || strings.Contains(screen, "Short it is.") {
		t.Fatalf("the parent is not shown again:\n%s", screen)
	}
	if !m.sidebarShown() {
		t.Fatal("the sidebar is gone after esc")
	}
	// A message of the child's program that comes after esc is dropped.
	m.Update(childMsg{gen: 1, msg: eventsMsg{ended: true}})
	if m.child != nil || m.quitting {
		t.Fatal("a stale message of the child changed the view")
	}
}

func TestAClickOnAChildRowSelectsIt(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	m.View()
	rect, ok := m.p.Rect(keySideRow + "2")
	if !ok {
		t.Fatalf("no row 2 in the sidebar:\n%s", screenText(m))
	}
	_, cmd := m.Update(tea.MouseClickMsg{X: rect.X + 2, Y: rect.Y + 1, Button: tea.MouseLeft})
	exec(t, m, cmd)
	if got := r.attached(); !slices.Equal(got, []string{someChildren[2].ID}) {
		t.Fatalf("the click attached %q", got)
	}
	if m.child == nil || m.child.id != someChildren[2].ID || !strings.Contains(screenText(m.child.m), "Check the benchmarks") {
		t.Fatalf("the clicked child is not shown:\n%s", screenText(m))
	}
	// ctrl+c with an empty composer goes back too: the child's quit; it
	// ends nothing.
	press(t, m, keyCtrlC)
	if m.child != nil || m.quitting {
		t.Fatalf("ctrl+c in the child: shown %v, quitting %v", m.child != nil, m.quitting)
	}
	if n := r.kids[someChildren[2].ID].closed.Load(); n != 1 {
		t.Fatalf("the child's connection was closed %d times", n)
	}
}

func TestAChildThatEndsWhileShownSaysEnded(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	press(t, m, keyCtrlT)
	press(t, m, keyEnter)
	if m.child == nil {
		t.Fatal("the child is not shown")
	}
	kid := r.kids[someChildren[0].ID]
	hostEnds(kid.Conversation)
	feedChild(m)
	if m.child == nil || m.quitting || m.ended {
		t.Fatalf("the child's end ended the view: shown %v, quitting %v, ended %v", m.child != nil, m.quitting, m.ended)
	}
	screen := screenText(m.child.m)
	for _, want := range []string{ui.AI("status-ended"), ui.AI("placeholder-ended"), ui.AI("ended-clean")} {
		if !strings.Contains(screen, want) {
			t.Errorf("the ended child does not say %q:\n%s", want, screen)
		}
	}
	press(t, m, keyEsc)
	if m.child != nil || kid.closed.Load() != 1 {
		t.Fatalf("esc after the end: shown %v, closed %d", m.child != nil, kid.closed.Load())
	}
}

func TestAnAttachThatFailsShowsANotice(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	r.err = errors.New("connection refused")
	press(t, m, keyCtrlT)
	press(t, m, keyEnter)
	if m.child != nil {
		t.Fatal("a child is shown after a failed attach")
	}
	if want := ui.AI("not-attached", "connection refused"); !toastSays(m, want) {
		t.Fatalf("no notice %q:\n%s", want, screenText(m))
	}
	// Without Attach, choosing a child says so.
	m.o.Attach = nil
	press(t, m, keyEnter)
	if want := ui.AI("not-attached", ui.AI("no-attach")); !toastSays(m, want) {
		t.Fatalf("no notice %q:\n%s", want, screenText(m))
	}
}

func TestAnAttachThatAnswersAsTheViewEndsIsClosed(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	kid := r.kids[someChildren[0].ID]
	m.o.Attach = func(ctx context.Context, id string) (conv.Conversation, error) {
		r.mu.Lock()
		r.ids = append(r.ids, id)
		r.mu.Unlock()
		<-ctx.Done()
		return kid, nil // an answer that came as the view ended
	}
	press(t, m, keyCtrlT)
	_, cmd := m.Update(keyEnter)
	got := make(chan tea.Msg, 1)
	go func() { got <- cmd() }()
	deadline := time.Now().Add(10 * time.Second)
	for len(r.attached()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the attach never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.Close()
	<-got
	if n := kid.closed.Load(); n != 1 {
		t.Fatalf("the connection of the attach was closed %d times", n)
	}
}

func TestAFailedPollKeepsTheChildrenAndSaysSoOnce(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	m.Update(childrenMsg{err: errors.New("permission denied")})
	m.Update(childrenMsg{err: errors.New("permission denied")})
	if len(m.children) != len(someChildren) {
		t.Fatalf("a failed poll left %d children", len(m.children))
	}
	n := 0
	for _, ts := range m.toasts {
		if ts.text == ui.AI("children-failed", "permission denied") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the failure was told %d times", n)
	}
}

func TestThePollsOfTheChildrenEndWithTheView(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	var calls, active atomic.Int32
	changed := make(chan struct{}, 1)
	children := func(ctx context.Context, parent string) ([]Child, error) {
		active.Add(1)
		defer active.Add(-1)
		calls.Add(1)
		return someChildren[:1], nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	in := blockReader{done: make(chan struct{})}
	defer close(in.done)
	go func() {
		_, err := Run(ctx, Options{Conv: c, In: in, Out: &lockedBuffer{}, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Width: 120, Height: 30, Children: childrenOf(changed, children)})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	polled := func(n int32) {
		t.Helper()
		for calls.Load() < n {
			if time.Now().After(deadline) {
				t.Fatalf("the children were polled %d times in 10s, want %d", calls.Load(), n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	polled(1)
	time.Sleep(childrenEvery + childrenEvery/2)
	if n := calls.Load(); n != 1 {
		t.Fatalf("the children were polled %d times and did not change", n)
	}
	changed <- struct{}{}
	polled(2)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := active.Load(); n != 0 {
		t.Fatalf("%d polls outlived the view", n)
	}
	after := calls.Load()
	changed <- struct{}{}
	time.Sleep(childrenEvery + childrenEvery/2)
	if n := calls.Load(); n != after {
		t.Fatalf("the children were polled %d times after the view ended", n-after)
	}
}

// pendingAttach holds the next attach of the rig until the test releases
// it; the attach then answers with the child asked for whatever its
// context says, as one whose connection came just as it was cancelled.
// started is signalled when the attach begins, done closed once it has
// seen its context done.
type pendingAttach struct {
	started, done, release chan struct{}
}

func (p *pendingAttach) wait(ctx context.Context) {
	p.started <- struct{}{}
	select {
	case <-ctx.Done():
		close(p.done)
		<-p.release
	case <-p.release:
	}
}

// pend makes the next attach of the rig wait, and returns its gate.
func (r *attachRig) pend() *pendingAttach {
	p := &pendingAttach{started: make(chan struct{}, 1), done: make(chan struct{}), release: make(chan struct{})}
	r.mu.Lock()
	r.pending = p
	r.mu.Unlock()
	return p
}

// startAttach hands the model a key or a click that opens a child, and
// runs the attach it starts on a goroutine of its own; the message the
// attach answers with comes on the channel returned.
func startAttach(t *testing.T, m *Model, msg tea.Msg, p *pendingAttach) <-chan tea.Msg {
	t.Helper()
	_, cmd := m.Update(msg)
	if cmd == nil {
		t.Fatal("no attach started")
	}
	got := make(chan tea.Msg, 1)
	go func() { got <- cmd() }()
	select {
	case <-p.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the attach never started")
	}
	return got
}

func TestBackingOutOfAPendingAttachKeepsTheParentShown(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	kid := r.kids[someChildren[0].ID]
	p := r.pend()

	// enter in the sidebar starts the attach; esc backs out of it before
	// it answers, and the user goes on typing to the parent.
	press(t, m, keyCtrlT)
	got := startAttach(t, m, keyEnter, p)
	press(t, m, keyEsc)
	if m.side.focused || m.attachCancel != nil {
		t.Fatalf("esc left the sidebar focused %v, an attach pending %v", m.side.focused, m.attachCancel != nil)
	}
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("esc did not cancel the attach's context")
	}
	typeText(t, m, "Carry on")
	close(p.release)
	msg := <-got
	exec(t, m, func() tea.Msg { return msg })
	if m.child != nil {
		t.Fatalf("an attach answered after esc took the view over:\n%s", screenText(m))
	}
	if n := kid.closed.Load(); n != 1 {
		t.Fatalf("the late attach's connection was closed %d times", n)
	}
	press(t, m, keyEnter)
	if sends := convCalls(r.parent, "Send"); len(sends) != 1 || sends[0].Input.Text != "Carry on" {
		t.Fatalf("the parent got the sends %+v", sends)
	}
	if n := len(convCalls(kid.Conversation, "Send")); n != 0 {
		t.Fatalf("the child got %d sends", n)
	}
	if n := len(convCalls(r.parent, "Interrupt")); n != 0 {
		t.Fatalf("the esc that backed out interrupted the parent %d times", n)
	}

	// A click starts one without the sidebar's keys: esc backs out of it
	// too, and interrupts nothing.
	p = r.pend()
	m.View()
	rect, ok := m.p.Rect(keySideRow + "0")
	if !ok {
		t.Fatalf("no row 0 in the sidebar:\n%s", screenText(m))
	}
	got = startAttach(t, m, tea.MouseClickMsg{X: rect.X + 2, Y: rect.Y, Button: tea.MouseLeft}, p)
	press(t, m, keyEsc)
	<-p.done
	close(p.release)
	msg = <-got
	exec(t, m, func() tea.Msg { return msg })
	if m.child != nil || kid.closed.Load() != 2 {
		t.Fatalf("after esc the clicked child is shown %v, its connection closed %d times", m.child != nil, kid.closed.Load())
	}
	if n := len(convCalls(r.parent, "Interrupt")); n != 0 {
		t.Fatalf("the esc that backed out interrupted the parent %d times", n)
	}

	// A second attach makes the first stale: only the second is shown.
	first := r.pend()
	press(t, m, keyCtrlT)
	gotFirst := startAttach(t, m, keyEnter, first)
	second := r.pend()
	press(t, m, keyDown)
	gotSecond := startAttach(t, m, keyEnter, second)
	<-first.done
	close(first.release)
	msg = <-gotFirst
	exec(t, m, func() tea.Msg { return msg })
	if m.child != nil || kid.closed.Load() != 3 {
		t.Fatalf("the first attach: shown %v, closed %d", m.child != nil, kid.closed.Load())
	}
	close(second.release)
	msg = <-gotSecond
	exec(t, m, func() tea.Msg { return msg })
	if m.child == nil || m.child.id != someChildren[1].ID {
		t.Fatalf("the second attach is not shown:\n%s", screenText(m))
	}
}

func TestAPollThatOutlivesItsDeadlineIsNotTaken(t *testing.T) {
	saved := childrenWait
	t.Cleanup(func() { childrenWait = saved })
	childrenWait = 50 * time.Millisecond
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	var asked atomic.Value
	m.o.Children = childrenOf(nil, func(ctx context.Context, parent string) ([]Child, error) {
		asked.Store(parent)
		<-ctx.Done()
		return someChildren, nil // a scan that went on past the deadline
	})
	msg, ok := m.pollChildren(0)().(childrenMsg)
	if !ok || !errors.Is(msg.err, context.DeadlineExceeded) || msg.children != nil {
		t.Fatalf("a poll past its deadline gave %+v", msg)
	}
	if got := asked.Load(); got != fakeState(harness.Claude).ID {
		t.Fatalf("the poll listed the children of %v", got)
	}
	m.Update(msg)
	if len(m.children) != 0 || m.sidebarShown() {
		t.Fatalf("the late list was taken: %+v", m.children)
	}
	if want := ui.AI("children-failed", context.DeadlineExceeded.Error()); !toastSays(m, want) {
		t.Fatalf("no notice %q:\n%s", want, screenText(m))
	}
}

// manyChildren returns n children, numbered from 1.
func manyChildren(n int) []Child {
	kids := make([]Child, n)
	for i := range kids {
		kids[i] = Child{ID: store.NewID(), Harness: harness.Codex, Status: conv.Working, Title: "Part " + itoa(i+1)}
	}
	return kids
}

func TestEveryChildTheSpawnLimitAllowsCanBeChosen(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	kids := manyChildren(config.MaxAISpawnChildren)
	listChildren(m, kids)
	if len(m.children) != len(kids) {
		t.Fatalf("the sidebar holds %d of %d children", len(m.children), len(kids))
	}
	press(t, m, keyCtrlT)
	for range len(kids) - 1 {
		_, _ = m.Update(keyDown)
	}
	last := kids[len(kids)-1]
	if m.side.selID != last.ID {
		t.Fatalf("down to the end chose %s, want the last child %s", m.side.selID, last.ID)
	}
	side := strings.Join(sidebarRows(t, m), "\n")
	if !strings.Contains(side, last.Title+"\n") && !strings.Contains(side, last.Title+" ") {
		t.Fatalf("the last child is not drawn:\n%s", side)
	}

	// A list longer than any limit allows is cut, and the hint counts the
	// children cut too.
	listChildren(m, manyChildren(config.MaxAISpawnChildren+1))
	m.View()
	drawn := 0
	for i := range m.children {
		if _, ok := m.p.Rect(keySideRow + itoa(i)); ok {
			drawn++
		}
	}
	if want := ui.AI("children-more", itoa(config.MaxAISpawnChildren+1-drawn)); !strings.Contains(strings.Join(sidebarRows(t, m), "\n"), want) {
		t.Fatalf("the sidebar of %d rows does not say %q:\n%s", drawn, want, strings.Join(sidebarRows(t, m), "\n"))
	}
}

func TestACrowdedSidebarDrawsEveryRowWhole(t *testing.T) {
	// The sidebar is as high as the screen. At 120x24 twelve children
	// are one row too many, and the line that counts the others takes
	// another; at 25 rows the line fits beside eleven; at 30 rows fifteen
	// are one too many. Each case: the rows of the screen, the children,
	// and the rows drawn unfocused and focused (the same: no line of
	// hints).
	for _, size := range [][4]int{{24, 12, 10, 10}, {25, 12, 11, 11}, {30, 15, 13, 13}} {
		h := size[0]
		for _, focused := range []bool{false, true} {
			want := size[2]
			if focused {
				want = size[3]
			}
			c := aitest.NewConversation(fakeState(harness.Claude))
			m := newModel(t, c, 120, h, nil)
			kids := manyChildren(size[1])
			listChildren(m, kids)
			if focused {
				press(t, m, keyCtrlT)
			}
			m.View()
			side := strings.Join(sidebarRows(t, m), "\n")
			drawn := 0
			for i := range kids {
				r, ok := m.p.Rect(keySideRow + itoa(i))
				if !ok {
					continue
				}
				drawn++
				if r.H != 2 || !strings.Contains(side, kids[i].Title+" ") && !strings.Contains(side, kids[i].Title+"\n") {
					t.Errorf("at %d rows, focused %v, the row of %q is %d high:\n%s", h, focused, kids[i].Title, r.H, side)
				}
			}
			if drawn != want {
				t.Fatalf("at %d rows, focused %v, %d rows are drawn, want %d", h, focused, drawn, want)
			}
			if r, ok := m.p.Rect(keySidebar); !ok || r.Y != 0 || r.H != h {
				t.Errorf("at %d rows the sidebar is at %+v, want the whole height", h, r)
			}
			if want := ui.AI("children-more", itoa(len(kids)-drawn)); !strings.Contains(side, want) {
				t.Errorf("at %d rows, focused %v, the sidebar does not say %q:\n%s", h, focused, want, side)
			}
		}
	}
}

func TestCtrlTHidesTheSidebarUntilCtrlTShowsItAgain(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	press(t, m, keyCtrlT)
	if !m.side.focused || !m.sidebarShown() {
		t.Fatalf("ctrl+t did not give the shown sidebar the keys:\n%s", screenText(m))
	}
	press(t, m, keyCtrlT)
	m.View()
	if _, ok := m.p.Rect(keySidebar); ok || m.side.focused {
		t.Fatalf("ctrl+t in the sidebar left it shown, focused %v:\n%s", m.side.focused, screenText(m))
	}
	if rc, ok := m.p.Rect(keyComposer); !ok || rc.W != 120 {
		t.Fatalf("the composer of a hidden sidebar is %d wide", rc.W)
	}
	// The choice stays across polls and resizes.
	listChildren(m, someChildren[:2])
	m.Update(sizeMsg(80, 24))
	m.Update(sizeMsg(140, 30))
	listChildren(m, someChildren)
	m.View()
	if _, ok := m.p.Rect(keySidebar); ok {
		t.Fatalf("a poll or a resize showed the hidden sidebar again:\n%s", screenText(m))
	}
	typeText(t, m, "hi")
	if composerText(m) != "hi" {
		t.Fatalf("the composer holds %q with the sidebar hidden", composerText(m))
	}
	// ctrl+t shows it again, with the keys.
	press(t, m, keyCtrlT)
	m.View()
	if _, ok := m.p.Rect(keySidebar); !ok || !m.side.focused {
		t.Fatalf("ctrl+t did not show the sidebar with the keys: focused %v\n%s", m.side.focused, screenText(m))
	}
	press(t, m, keyEsc)
	m.View()
	if _, ok := m.p.Rect(keySidebar); !ok || m.side.focused {
		t.Fatalf("esc hid the sidebar or kept its keys: focused %v", m.side.focused)
	}
}

func TestAChildThatEndsWithAQuestionPendingTakesNoAnswer(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	kid := r.kids[someChildren[1].ID]
	kid.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	kid.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{
		ID: "tone", Header: "Tone", Text: "Which tone should the notes take?", Options: []harness.Option{{Label: "Plain"}, {Label: "Lively"}},
	}}}})
	press(t, m, keyCtrlT)
	press(t, m, keyDown)
	press(t, m, keyEnter)
	if m.child == nil || m.child.m.card == nil {
		t.Fatalf("the child's question is not shown:\n%s", screenText(m))
	}
	m.View()
	button, ok := m.child.m.p.Rect(keyCard + keyButton + "0")
	if !ok {
		t.Fatalf("the question has no button:\n%s", screenText(m.child.m))
	}

	// The child's connection closes with the question still pending: its
	// card stays, grayed, saying that it can no longer be answered.
	kid.End()
	feedChild(m)
	if m.child == nil || m.child.m.card == nil || m.child.m.card.gone == "" {
		t.Fatalf("the ended child: shown %v, its question card not kept gone", m.child != nil)
	}
	if !strings.Contains(screenText(m.child.m), ui.AI("card-gone-ended")) {
		t.Fatalf("the ended child's card does not say why:\n%s", screenText(m.child.m))
	}
	if strings.Contains(screenText(m.child.m), "Lively") {
		t.Fatalf("the ended child still shows the question's options:\n%s", screenText(m.child.m))
	}
	press(t, m, keyDown)
	press(t, m, keyEnter)
	press(t, m, keySpace)
	_, cmd := m.Update(tea.MouseClickMsg{X: button.X + 1, Y: button.Y, Button: tea.MouseLeft})
	exec(t, m, cmd)
	if n := len(convCalls(kid.Conversation, "Answer")); n != 0 {
		t.Fatalf("the ended child got %d answers", n)
	}
}

func TestTheHeaderKeepsTheParentBesideALongChildTitle(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	long := "Rewrite the whole configuration parser so that every error points at its line"
	kid := r.kids[someChildren[0].ID]
	kid.Push(conv.Event{Kind: conv.KindTitle, Title: long})
	press(t, m, keyCtrlT)
	press(t, m, keyEnter)
	if m.child == nil {
		t.Fatal("the child is not shown")
	}
	m.Update(sizeMsg(80, 24))
	header := strings.Split(screenText(m.child.m), "\n")[0]
	if !strings.Contains(header, "Rewrite the") || !strings.Contains(header, "spawned by Release") {
		t.Fatalf("the header at 80 columns is %q", header)
	}
	if ui.Width(header) > 80 {
		t.Fatalf("the header is %d wide", ui.Width(header))
	}
	// Short titles are drawn whole, side by side.
	for _, c := range []struct{ tw, pw, avail, wantT, wantP int }{
		{10, 20, 50, 10, 20}, {60, 20, 50, 30, 20}, {10, 60, 50, 10, 40}, {60, 60, 50, 25, 25}, {5, 5, -3, 0, 0},
	} {
		if tw, pw := headerBudgets(c.tw, c.pw, c.avail); tw != c.wantT || pw != c.wantP {
			t.Errorf("headerBudgets(%d, %d, %d) = %d, %d; want %d, %d", c.tw, c.pw, c.avail, tw, pw, c.wantT, c.wantP)
		}
	}
}

func TestAChildShownInPlaceListsAndOpensItsOwnChildren(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	a, b := fakeState(harness.Claude).ID, someChildren[1].ID
	// C is a child of B that waits on a question; B has no pane, nor has C.
	cID := store.NewID()
	cState := fakeState(harness.Codex)
	cState.ID, cState.Title = cID, "Pick the changelog's tone"
	grandchild := &closingConv{Conversation: aitest.NewConversation(cState)}
	r.kids[cID] = grandchild
	grandchild.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	grandchild.PushHarness(harness.Event{Request: &harness.Request{ID: "q9", Kind: harness.RequestQuestion, Questions: []harness.Question{{
		ID: "tone", Header: "Tone", Text: "Formal or casual?", Options: []harness.Option{{Label: "Formal"}, {Label: "Casual"}},
	}}}})
	var mu sync.Mutex
	var asked []string
	m.o.Children = childrenOf(nil, func(ctx context.Context, parent string) ([]Child, error) {
		mu.Lock()
		asked = append(asked, parent)
		mu.Unlock()
		switch parent {
		case a:
			return someChildren, nil
		case b:
			return []Child{{ID: cID, Harness: harness.Codex, Status: conv.Blocked, Title: cState.Title}}, nil
		}
		return nil, nil
	})

	// A opens B; B lists its own children with the same function, for
	// its own id, and shows them in a sidebar of its own.
	press(t, m, keyCtrlT)
	press(t, m, keyDown)
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != b {
		t.Fatalf("B is not shown:\n%s", screenText(m))
	}
	bm := m.child.m
	if bm.o.Children == nil || bm.o.Attach == nil {
		t.Fatal("the view of B has no sidebar of its own")
	}
	msg := bm.pollChildren(0)()
	mu.Lock()
	got := slices.Clone(asked)
	mu.Unlock()
	if !slices.Equal(got, []string{b}) {
		t.Fatalf("the view of B listed the children of %q, want B's %s", got, b)
	}
	m.Update(childMsg{gen: m.child.gen, msg: msg})
	if side := strings.Join(sidebarRows(t, bm), "\n"); !strings.Contains(side, "Pick the changelog") {
		t.Fatalf("B's sidebar does not list C:\n%s", side)
	}

	// From B's view C opens in place, and its question is answered
	// there, in C only.
	press(t, m, keyCtrlT)
	if !bm.side.focused {
		t.Fatal("ctrl+t in B's view did not give B's sidebar the keys")
	}
	press(t, m, keyEnter)
	if bm.child == nil || bm.child.id != cID {
		t.Fatalf("C is not shown in B's view:\n%s", screenText(m))
	}
	screen := m.View().Content
	if !strings.Contains(screen, "Formal or casual?") || !strings.Contains(screenText(bm.child.m), ui.AI("child-of", someChildren[1].Title)) {
		t.Fatalf("the program's frame is not C's under B:\n%s", screenText(bm.child.m))
	}
	press(t, m, keyDown)
	press(t, m, keyEnter)
	if answers := convCalls(grandchild.Conversation, "Answer"); len(answers) != 1 || answers[0].RequestID != "q9" {
		t.Fatalf("C got the answers %+v", answers)
	}
	if n := len(convCalls(r.kids[b].Conversation, "Answer")) + len(convCalls(r.parent, "Answer")); n != 0 {
		t.Fatalf("B and A got %d answers", n)
	}

	// The card answered is gone, so C's composer has the keys: a first esc
	// takes it to normal mode. Then esc goes back one level at a time: to
	// B, whose sidebar has the keys on C's row again, then, once B's sidebar and composer let go of esc,
	// to A, whose sidebar has them on B's row.
	press(t, m, keyEsc)
	press(t, m, keyEsc)
	if m.child == nil || m.child.id != b || bm.child != nil || grandchild.closed.Load() != 1 {
		t.Fatalf("the first esc: B shown %v, C shown %v, C closed %d", m.child != nil, bm.child != nil, grandchild.closed.Load())
	}
	if !bm.side.focused || bm.side.selID != cID {
		t.Fatalf("back in B its sidebar has the keys %v, on %q", bm.side.focused, bm.side.selID)
	}
	press(t, m, keyEsc) // B's sidebar
	press(t, m, keyEsc) // B's composer, to normal mode
	press(t, m, keyEsc)
	if m.child != nil || r.kids[b].closed.Load() != 1 {
		t.Fatalf("the second esc: B shown %v, B closed %d", m.child != nil, r.kids[b].closed.Load())
	}
	if !m.side.focused || m.side.selID != b {
		t.Fatalf("back in A its sidebar has the keys %v, on %q", m.side.focused, m.side.selID)
	}

	// An attach B made that answers after B was left is closed.
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != b {
		t.Fatalf("B is not shown again:\n%s", screenText(m))
	}
	bm = m.child.m
	m.Update(childMsg{gen: m.child.gen, msg: bm.pollChildren(0)()})
	p := r.pend()
	press(t, m, keyCtrlT)
	_, cmd := m.Update(keyEnter)
	pending := make(chan tea.Msg, 1)
	go func() { pending <- cmd() }()
	<-p.started
	press(t, m, keyEsc) // backs out of B's attach, in B
	if m.child == nil || bm.attachCancel != nil {
		t.Fatalf("esc with B's attach pending: B shown %v, its attach pending %v", m.child != nil, bm.attachCancel != nil)
	}
	press(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.child != nil {
		t.Fatal("ctrl+c did not leave B")
	}
	<-p.done
	close(p.release)
	late := <-pending
	exec(t, m, func() tea.Msg { return late })
	if n := grandchild.closed.Load(); n != 2 {
		t.Fatalf("the connection of B's late attach was closed %d times", n)
	}
	if m.child != nil {
		t.Fatal("B's late attach changed the view")
	}
}

// clipboardThrough is clipboardOf of a parent's command whose messages may
// be those of its child: each is handed back to the parent, as its program
// would, and the copy is looked for in what the parent makes of them.
func clipboardThrough(t *testing.T, m *Model, cmd tea.Cmd) (string, bool) {
	t.Helper()
	if s, ok := clipboardOf(t, cmd); ok {
		return s, true
	}
	if cmd == nil {
		return "", false
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			if s, ok := clipboardThrough(t, m, c); ok {
				return s, true
			}
		}
	case childMsg:
		_, next := m.Update(msg)
		return clipboardThrough(t, m, next)
	}
	return "", false
}

// showSecondChild opens the second of the rig's children, which said
// one thing, in place.
func showSecondChild(t *testing.T, r *attachRig) *Model {
	t.Helper()
	m := r.m
	kid := r.kids[someChildren[1].ID]
	userSaid(kid.Conversation, "u1", "Write the release notes.")
	press(t, m, keyCtrlT)
	press(t, m, keyDown)
	press(t, m, keyEnter)
	if m.child == nil {
		t.Fatalf("the child is not shown:\n%s", screenText(m))
	}
	feedChild(m)
	return m.child.m
}

func TestACopyInAChildReachesTheClipboard(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	cm := showSecondChild(t, r)
	keyAltUp := tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt}
	press(t, m, keyAltUp)
	if !cm.lines.on {
		t.Fatal("alt+up did not put the line cursor in the child")
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if got, ok := clipboardThrough(t, m, cmd); !ok || got != "Write the release notes." {
		t.Fatalf("y in the child copied %q (%v)", got, ok)
	}
	// So does a drag.
	x, y := cellOf(t, cm, "release notes.")
	mouse(m, widget.Press, x, y)
	mouse(m, widget.Motion, x+6, y)
	_, cmd = m.Update(tea.MouseReleaseMsg(tea.Mouse{X: x + 6, Y: y, Button: tea.MouseLeft}))
	if got, ok := clipboardThrough(t, m, cmd); !ok || got != "release" {
		t.Fatalf("a drag in the child copied %q (%v)", got, ok)
	}
	// A copy of a child the parent left since is not made.
	press(t, m, keyAltUp)
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if cmd == nil {
		t.Fatal("y in the child made no command")
	}
	msg := cmd()
	press(t, m, keyEsc) // the line cursor
	press(t, m, keyEsc) // the child
	if m.child != nil {
		t.Fatal("esc did not leave the child")
	}
	if got, ok := clipboardThrough(t, m, func() tea.Msg { return msg }); ok {
		t.Fatalf("a copy of a child left since reached the clipboard: %q", got)
	}
}

func TestEscInAChildClosesItsSearchAndItsLineCursorFirst(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	cm := showSecondChild(t, r)
	press(t, m, keyCtrlR)
	if cm.find == nil {
		t.Fatal("ctrl+r did not open the child's search")
	}
	press(t, m, keyEsc)
	if m.child == nil || cm.find != nil {
		t.Fatalf("esc with the child's search open: the child shown %v, its search open %v", m.child != nil, cm.find != nil)
	}
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	if !cm.lines.on {
		t.Fatal("alt+up did not put the line cursor in the child")
	}
	press(t, m, keyEsc)
	if m.child == nil || cm.lines.on {
		t.Fatalf("esc with the child's line cursor: the child shown %v, the cursor on %v", m.child != nil, cm.lines.on)
	}
	// ctrl+c with the search open closes the search too; the composer is
	// in normal mode, where / opens it.
	typeText(t, m, "/")
	press(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.child == nil || cm.find != nil {
		t.Fatalf("ctrl+c with the child's search open: the child shown %v, its search open %v", m.child != nil, cm.find != nil)
	}
	// So does the palette of the child's composer.
	typeText(t, m, "i/")
	if cm.pal == nil {
		t.Fatal("/ did not open the child's palette")
	}
	press(t, m, keyEsc)
	if m.child == nil || cm.pal != nil {
		t.Fatalf("esc with the child's palette open: the child shown %v, its palette open %v", m.child != nil, cm.pal != nil)
	}
	cm.comp.Reset()
	press(t, m, keyEsc) // the composer, to normal mode
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc with nothing open in the child did not leave it")
	}
}

func TestEscInAChildClosesItsModelPickerBeforeLeavingIt(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	cm := showSecondChild(t, r)
	typeText(t, m, "/model")
	press(t, m, keyEnter)
	if cm.models == nil {
		t.Fatalf("/model did not open the child's model picker:\n%s", screenText(m))
	}
	press(t, m, keyEsc)
	if m.child == nil || cm.models != nil {
		t.Fatalf("esc with the child's model picker open: the child shown %v, its picker open %v", m.child != nil, cm.models != nil)
	}
	press(t, m, keyEsc) // the composer, to normal mode
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc with nothing open in the child did not leave it")
	}
}

// hasToast reports whether m shows a toast of kind k with text.
func hasToast(m *Model, k toastKind, text string) bool {
	return slices.ContainsFunc(m.toasts, func(o toast) bool { return o.kind == k && o.text == text })
}

func TestAChildOrAnAgentThatStartsToWaitIsAToastWhereverTheUserIs(t *testing.T) {
	r := newAttachRig(t)
	m := r.m
	// The first list, a child waiting in it, tells of no change.
	if len(m.toasts) != 0 {
		t.Fatalf("the first list made toasts: %+v", m.toasts)
	}
	kids := slices.Clone(someChildren)
	kids[0].Status = conv.Blocked
	listChildren(m, kids)
	want := ui.AI("child-waits", someChildren[0].Title)
	if !hasToast(m, toastWaits, want) || len(m.toasts) != 1 {
		t.Fatalf("the child that started to wait is not one toast: %+v", m.toasts)
	}
	listChildren(m, kids) // still waiting: no second toast
	if len(m.toasts) != 1 {
		t.Fatalf("a child still waiting made another toast: %+v", m.toasts)
	}

	// With the second child shown in place, the parent's toasts go to
	// the view on screen: the first child waits again, and an agent of
	// the parent asks.
	m.toasts = nil
	child := showSecondChild(t, r)
	kids[0].Status = conv.Working
	listChildren(m, kids)
	kids[0].Status = conv.Blocked
	listChildren(m, kids)
	r.parent.PushHarness(harness.Event{Item: &harness.Item{ID: "ag1", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "find the callers"}})
	r.parent.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Subagent: true, Agent: "ag1",
		Questions: []harness.Question{{ID: "x", Text: "Which package?"}}}})
	feed(m)
	if !hasToast(child, toastWaits, want) || !hasToast(child, toastWaits, ui.AI("agent-waits", "Explore: find the callers")) {
		t.Fatalf("the child shown has the toasts %+v", child.toasts)
	}
	if len(m.toasts) != 0 {
		t.Fatalf("the parent hidden under the child has the toasts %+v", m.toasts)
	}
	// The child shown, waiting itself, is not told of: its card shows it.
	child.toasts = nil
	kids[1].Status = conv.Working
	listChildren(m, kids)
	kids[1].Status = conv.Blocked
	listChildren(m, kids)
	if len(child.toasts) != 0 {
		t.Fatalf("the child shown is told that it waits: %+v", child.toasts)
	}
}
