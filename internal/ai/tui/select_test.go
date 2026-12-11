package tui

import (
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// clipboardOf runs cmd and the commands it batches and returns the text
// of the OSC 52 copy among their messages (tea's message of
// tea.SetClipboard), and whether there was one. A command that sleeps (a
// tick) is not run: the tests run under their own clocks.
func clipboardOf(t *testing.T, cmd tea.Cmd) (string, bool) {
	t.Helper()
	if cmd == nil {
		return "", false
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			if s, ok := clipboardOf(t, c); ok {
				return s, true
			}
		}
	default:
		v := reflect.ValueOf(msg)
		if !v.IsValid() || v.Kind() != reflect.String {
			return "", false
		}
		if want := tea.SetClipboard(v.String())(); msg != want {
			return "", false
		}
		return v.String(), true
	}
	return "", false
}

// mouse hands the model a mouse event of the left button at x, y: a
// press, a motion with it held, or its release, and returns the command.
func mouse(m *Model, kind widget.MouseAction, x, y int) tea.Cmd {
	mm := tea.Mouse{X: x, Y: y, Button: tea.MouseLeft}
	var msg tea.Msg
	switch kind {
	case widget.Press:
		msg = tea.MouseClickMsg(mm)
	case widget.Motion:
		msg = tea.MouseMotionMsg(mm)
	default:
		msg = tea.MouseReleaseMsg(mm)
	}
	_, cmd := m.Update(msg)
	m.View()
	return cmd
}

// drag presses at x0, y0, moves to x1, y1 and lets go there, and returns
// the command of the release.
func drag(m *Model, x0, y0, x1, y1 int) tea.Cmd {
	mouse(m, widget.Press, x0, y0)
	mouse(m, widget.Motion, x1, y1)
	return mouse(m, widget.Release, x1, y1)
}

func TestADragSelectsAcrossItemsAndCopiesTheSourceTextOverOSC52(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "Write a parser for the config format.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone,
		Text: "Here is **the plan**: one pass.\n\nThen the `tree`, and a [link](https://example.com)."})
	feed(m)
	x0, y0 := cellOf(t, m, "Write a parser")
	x1, y1 := cellOf(t, m, "Then the tree")
	x1 += len("Then the tree") - 1

	// The press starts on the mark before the user's message: the mark is
	// not text, and the selection starts with the message.
	cmd := drag(m, x0-2, y0, x1, y1)
	got, ok := clipboardOf(t, cmd)
	want := "Write a parser for the config format.\nHere is the plan: one pass.\nThen the tree"
	if !ok || got != want {
		t.Fatalf("the release copied %q (%v), want %q", got, ok, want)
	}
	if !toastSays(m, ui.AI("copied", "3")) {
		t.Errorf("no notice of the copy: %+v", m.toasts)
	}
	// The release keeps the selection, painted.
	if sel, ok := m.p.Selection(); !ok || sel.Start.Key == "" {
		t.Fatalf("the selection is gone after the release: %+v %v", sel, ok)
	}
	if st := m.canvas.At(x0, y0).Style; st == m.canvas.At(x0, y0-2).Style {
		t.Errorf("the selected cell is drawn like the blank above it: %+v", st)
	}

	// A double click selects a word, and copies it.
	px, py := cellOf(t, m, "parser")
	mouse(m, widget.Press, px+2, py)
	mouse(m, widget.Release, px+2, py)
	mouse(m, widget.Press, px+2, py)
	if got, ok := clipboardOf(t, mouse(m, widget.Release, px+2, py)); !ok || got != "parser" {
		t.Fatalf("a double click copied %q (%v)", got, ok)
	}

	// A press elsewhere, on the composer, clears it.
	r, _ := m.p.Rect(keyComposer)
	mouse(m, widget.Press, r.X+3, r.Y+1)
	mouse(m, widget.Release, r.X+3, r.Y+1)
	if _, ok := m.p.Selection(); ok {
		t.Fatal("a click on the composer kept the selection")
	}
}

func TestAClickOnACardHeaderStillTogglesTheCard(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	zero := 0
	userSaid(c, "u1", "Run the tests.")
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./internal/config",
		Output: "ok  \tdevtools/internal/config\t0.31s\n", ExitCode: &zero, Duration: 1400 * time.Millisecond})
	feed(m)
	x, y := cellOf(t, m, "go test ./internal/config")

	// The press alone opens nothing: the release without motion does.
	mouse(m, widget.Press, x+2, y)
	if m.tr.entries["c1"].expanded {
		t.Fatal("the press opened the card before the release")
	}
	if cmd := mouse(m, widget.Release, x+2, y); cmd != nil {
		if s, ok := clipboardOf(t, cmd); ok {
			t.Fatalf("the click copied %q", s)
		}
	}
	if !m.tr.entries["c1"].expanded || !strings.Contains(screenText(m), "devtools/internal/config") {
		t.Fatalf("the click did not open the card:\n%s", screenText(m))
	}
	if _, ok := m.p.Selection(); ok {
		t.Fatal("the click made a selection")
	}
	// A click on the mark before it closes it again.
	mouse(m, widget.Press, 1, y)
	mouse(m, widget.Release, 1, y)
	if m.tr.entries["c1"].expanded {
		t.Fatal("a second click did not close the card")
	}

	// A drag from the header selects and leaves the card as it was.
	cmd := drag(m, x, y, x+6, y)
	if got, ok := clipboardOf(t, cmd); !ok || got != "go test" {
		t.Fatalf("a drag on the header copied %q (%v)", got, ok)
	}
	if m.tr.entries["c1"].expanded {
		t.Fatal("a drag on the header opened the card")
	}
}

// manyMessages pushes n agent messages of two lines each at 80 columns.
func manyMessages(c *aitest.Conversation, n int) {
	for i := range n {
		item(c, harness.Item{ID: "a" + itoa(i), Type: harness.ItemAgent, State: harness.ItemDone,
			Text: "Message " + itoa(i) + " of the transcript, which says enough to wrap onto a second line at eighty columns."})
	}
}

func TestADragPastTheBottomScrollsAtMostOneStepPerFrame(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, clk)
	manyMessages(c, 40)
	feed(m)
	m.View()
	m.scroll.Measure(time.Hour) // every height known: Position is exact
	press(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	press(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	m.View()
	top := func() int {
		m.View()
		n, _ := m.scroll.Position()
		return n
	}
	before := top()
	r, _ := m.p.Rect(keyTranscript)

	mouse(m, widget.Press, 4, r.Y+2)
	// Five motions two rows below the transcript within one frame: one
	// step, of two lines.
	var cmds []tea.Cmd
	for range 5 {
		cmds = append(cmds, mouse(m, widget.Motion, 10, r.Y+r.H+1))
	}
	if got := top() - before; got != 2 {
		t.Fatalf("five motions past the edge in one frame scrolled %d lines, want one step of 2", got)
	}
	ticks := 0
	for _, cmd := range cmds {
		if cmd != nil {
			ticks++
		}
	}
	if ticks != 1 {
		t.Errorf("the motions asked for %d ticks, want 1", ticks)
	}
	if !m.drag.held || m.drag.edge != 2 {
		t.Fatalf("the drag is %+v", m.drag)
	}
	// The tick of the next frame makes the next step, with the pointer
	// resting there; a tick within the same frame makes none.
	m.Update(dragMsg{})
	if got := top() - before; got != 2 {
		t.Fatalf("a tick within the frame scrolled to %d", got)
	}
	clk.advance(dragFrame)
	m.Update(dragMsg{})
	if got := top() - before; got != 4 {
		t.Fatalf("the tick of the next frame scrolled to %d, want 4", got)
	}
	// The selection followed to the last row shown.
	text := m.p.SelectedText()
	rows := strings.Split(screenText(m), "\n")
	last := strings.TrimSpace(rows[r.Y+r.H-1])
	if !strings.HasSuffix(text, last) {
		t.Errorf("the selection %q does not end with the last row %q", text, last)
	}
	// Back inside, the steps stop.
	mouse(m, widget.Motion, 10, r.Y+5)
	clk.advance(dragFrame)
	m.Update(dragMsg{})
	if got := top() - before; got != 4 {
		t.Errorf("a drag back inside scrolled on to %d", got)
	}
	if _, ok := clipboardOf(t, mouse(m, widget.Release, 10, r.Y+5)); !ok {
		t.Error("the release copied nothing")
	}
}

func TestTheKeyboardSelectsLinesAndYCopiesThem(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "List three things.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Alpha one.\n\nBeta two.\n\nGamma three."})
	feed(m)
	m.View()
	keyAltUp := tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt}
	keyShiftUp := tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift}

	// The cursor starts on the last row with text, which it selects.
	press(t, m, keyAltUp)
	if !m.lines.on || m.p.SelectedText() != "Gamma three." {
		t.Fatalf("alt+up put the cursor on %q (%+v)", m.p.SelectedText(), m.lines)
	}
	if !strings.Contains(screenText(m), ui.AI("hint-transcript")) {
		t.Errorf("the bar of the cursor is not shown:\n%s", screenText(m))
	}
	// up passes the blank row between the paragraphs
	press(t, m, keyUp)
	if got := m.p.SelectedText(); got != "Beta two." {
		t.Fatalf("up moved to %q", got)
	}
	press(t, m, keyDown)
	press(t, m, keyShiftUp)
	press(t, m, keyShiftUp)
	if got := m.p.SelectedText(); got != "Alpha one.\nBeta two.\nGamma three." {
		t.Fatalf("shift+up twice selected %q", got)
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if got, ok := clipboardOf(t, cmd); !ok || got != "Alpha one.\nBeta two.\nGamma three." {
		t.Fatalf("y copied %q (%v)", got, ok)
	}
	if !toastSays(m, ui.AI("copied", "3")) || m.lines.on {
		t.Fatalf("after y the cursor is %+v, the notices %+v", m.lines, m.toasts)
	}
	if _, ok := m.p.Selection(); ok {
		t.Fatal("the selection of the cursor stayed after it left")
	}

	// v, then up, then enter: from the user's message down to the first
	// paragraph; the y typed while the cursor is out goes to the composer.
	press(t, m, keyAltUp)
	press(t, m, keyUp)
	press(t, m, keyUp)
	press(t, m, tea.KeyPressMsg{Code: 'v', Text: "v"})
	press(t, m, keyUp)
	if got := m.p.SelectedText(); got != "List three things.\nAlpha one." {
		t.Fatalf("v and up selected %q", got)
	}
	_, cmd = m.Update(keyEnter)
	if got, ok := clipboardOf(t, cmd); !ok || got != "List three things.\nAlpha one." {
		t.Fatalf("enter copied %q (%v)", got, ok)
	}
	if len(convCalls(c, "Send")) != 0 {
		t.Fatal("enter in the transcript sent a message")
	}
	// esc leaves without copying or interrupting
	press(t, m, keyAltUp)
	_, cmd = m.Update(keyEsc)
	if m.lines.on || cmd != nil || len(convCalls(c, "Interrupt")) != 0 {
		t.Fatalf("esc: the cursor is %+v, the command %v", m.lines, cmd != nil)
	}
	typeText(t, m, "y")
	if m.comp.Text() != "y" {
		t.Fatalf("the composer has %q", m.comp.Text())
	}
}

func TestACopyOverOneMebibyteIsCutAndSaysSo(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	text := strings.Repeat("wörd ", proto.MaxClip/6+40000) + "end"
	userSaid(c, "u1", text)
	feed(m)
	x, y := cellOf(t, m, "end")
	// a triple click selects the paragraph: the whole message
	var cmd tea.Cmd
	for range 3 {
		mouse(m, widget.Press, x, y)
		cmd = mouse(m, widget.Release, x, y)
	}
	got, ok := clipboardOf(t, cmd)
	if !ok {
		t.Fatal("the triple click copied nothing")
	}
	if len(got) > proto.MaxClip || len(got) < proto.MaxClip-utf8.UTFMax || !utf8.ValidString(got) || !strings.HasPrefix(text, got) {
		t.Fatalf("the copy is %d bytes (valid %v), want the first MaxClip bytes of the message cut on a rune", len(got), utf8.ValidString(got))
	}
	if !toastSays(m, ui.AI("copy-cut")) || !toastSays(m, ui.AI("copied", "1")) {
		t.Fatalf("the notices are %+v", m.toasts)
	}
}

func TestACopyOfAnEmojiTheTerminalCannotMeasureCopiesTheEmoji(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	if m.mode2027 {
		t.Fatal("the terminal reported mode 2027")
	}
	const said = "We ship it with ❤️ today."
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: said})
	feed(m)
	x, y := cellOf(t, m, "We ship")
	if !strings.Contains(screenText(m), "\uFFFD") {
		t.Fatalf("the heart is drawn as itself without mode 2027:\n%s", screenText(m))
	}
	cmd := drag(m, x, y, x+40, y)
	if got, ok := clipboardOf(t, cmd); !ok || got != said {
		t.Fatalf("the copy is %q (%v), want %q", got, ok, said)
	}
}

func TestASelectionIsClearedWhenItsItemsAreDropped(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "The first message.")
	userSaid(c, "u2", "The second message.")
	feed(m)
	x, y := cellOf(t, m, "The first")
	drag(m, x, y, x+8, y)
	if _, ok := m.p.Selection(); !ok {
		t.Fatal("no selection")
	}
	// conv.MaxItems more items: the state drops the oldest ones.
	for i := range conv.MaxItems {
		userSaid(c, "n"+itoa(i), "Another message.")
		if i%512 == 0 {
			feed(m)
		}
	}
	feed(m)
	m.View()
	if m.st.Omitted == 0 {
		t.Fatalf("the state dropped no item")
	}
	if _, ok := m.p.Selection(); ok {
		t.Fatalf("the selection outlived its item: %q", m.p.SelectedText())
	}
}

func TestAReleaseAfterTheOutputUnderADragShrankCopiesWithoutAPanic(t *testing.T) {
	// The output a drag is selecting is replaced by a much shorter one,
	// as a running command's is when it completes, before the button is
	// let go: before a frame shows the new output, the copy is what the
	// screen showed; after one, it is what is left of the selection.
	for _, painted := range []bool{false, true} {
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 80, 24, nil)
		var long strings.Builder
		for i := range 4 {
			long.WriteString("line " + itoa(i) + " of the build's output, long enough to matter\n")
		}
		item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "make all", Output: long.String()})
		feed(m)
		if !m.tr.entries["c1"].expanded {
			m.tr.toggle("c1")
			m.dirty = true
		}
		x0, y0 := cellOf(t, m, "line 0 of")
		x1, y1 := x0+40, y0
		mouse(m, widget.Press, x0, y0)
		mouse(m, widget.Motion, x1, y1)
		zero := 0
		item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "make all", Output: "ok\n", ExitCode: &zero})
		feed(m)
		if painted {
			m.View()
		}
		mm := tea.Mouse{X: x1, Y: y1, Button: tea.MouseLeft}
		_, cmd := m.Update(tea.MouseReleaseMsg(mm))
		got, _ := clipboardOf(t, cmd)
		if painted && got != "ok" {
			t.Fatalf("the copy after a frame holds output that is gone: %q", got)
		}
		if !painted && !strings.HasPrefix(got, "line 0 of") {
			t.Fatalf("the copy before a frame is %q, not what the screen showed", got)
		}
		m.View()
	}
}

func TestASecondClickOnTheDisclosureMarkClosesTheCardAgain(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	zero := 0
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go vet ./...",
		Output: "all clean\n", ExitCode: &zero})
	feed(m)
	_, y := cellOf(t, m, "go vet ./...")
	// Both clicks on the same cell, at the same time of the test's clock:
	// well within a double click.
	mouse(m, widget.Press, 1, y)
	mouse(m, widget.Release, 1, y)
	if !m.tr.entries["c1"].expanded {
		t.Fatal("the first click did not open the card")
	}
	mouse(m, widget.Press, 1, y)
	if s, ok := clipboardOf(t, mouse(m, widget.Release, 1, y)); ok {
		t.Fatalf("the second click copied %q", s)
	}
	if m.tr.entries["c1"].expanded {
		t.Fatal("the second click did not close the card")
	}
	if _, ok := m.p.Selection(); ok {
		t.Fatal("the second click made a selection")
	}
	// A double click in a message's text still selects a word.
	userSaid(c, "u1", "Ship the parser today.")
	feed(m)
	px, py := cellOf(t, m, "parser")
	mouse(m, widget.Press, px+1, py)
	mouse(m, widget.Release, px+1, py)
	mouse(m, widget.Press, px+1, py)
	if got, ok := clipboardOf(t, mouse(m, widget.Release, px+1, py)); !ok || got != "parser" {
		t.Fatalf("a double click in text copied %q (%v)", got, ok)
	}
}
