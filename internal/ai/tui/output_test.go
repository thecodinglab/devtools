package tui

import (
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/widget"
)

// outputDelta pushes a piece of the output of an item.
func outputDelta(c *aitest.Conversation, id, text string) {
	c.PushHarness(harness.Event{Delta: &harness.Delta{Item: id, Field: harness.FieldOutput, Text: text}})
}

// numberedLines is "line from" to "line to", each ending with a newline.
func numberedLines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		b.WriteString("line " + itoa(i) + "\n")
	}
	return b.String()
}

// colouredOutput is the output of a test run with colours: green passes,
// a red failure, a bold summary, and some lines before them.
func colouredOutput() string {
	var b strings.Builder
	for i := 1; i <= 12; i++ {
		b.WriteString("\x1b[32mok\x1b[0m  \tdevtools/internal/pkg" + itoa(i) + "\t0." + itoa(i) + "s\n")
	}
	b.WriteString("\x1b[31m--- FAIL: TestParseTabs (0.00s)\x1b[0m\n")
	b.WriteString("    parse_test.go:41: got \x1b[1m\"a\\tb\"\x1b[22m, want \x1b[1m\"a b\"\x1b[0m\n")
	b.WriteString("\x1b[1;31mFAIL\x1b[0m\tdevtools/internal/config\t0.31s\n")
	return b.String()
}

func TestTheScreenOfColouredCommandOutputInACappedPanel(t *testing.T) {
	tieredScreens(t, "output", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		one := 1
		userSaid(c, "u1", "Run the tests.")
		item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemFailed, Command: "go test ./... | tee /tmp/test.log",
			Output: colouredOutput(), ExitCode: &one})
		feed(m)
		openCard(m, "c1")
		text := screenText(m)
		// the panel is capped at 12 rows, a third of the screen at most,
		// and shows the end of the output
		rows := min(outputPanelRows, m.h/outputPanelShare)
		if r, ok := m.p.Rect("c1" + keyOutput); !ok || r.H != rows {
			t.Errorf("the output's panel is %+v (%v), want %d rows", r, ok, rows)
		}
		if strings.Contains(text, "pkg1\t") || !strings.Contains(text, "FAIL    devtools/internal/config") {
			t.Errorf("the panel does not show the end of the output:\n%s", text)
		}
		red, green := screen.Color{Kind: 1, V: 1}, screen.Color{Kind: 1, V: 2}
		x, y := cellOf(t, m, "--- FAIL: TestParseTabs")
		if st := m.canvas.At(x, y).Style; st.Fg != red || st.Attrs&screen.Bold != 0 {
			t.Errorf("the failure is drawn %+v, want red", st)
		}
		x, y = cellOf(t, m, "FAIL    devtools")
		if st := m.canvas.At(x, y).Style; st.Fg != red || st.Attrs&screen.Bold == 0 {
			t.Errorf("the summary is drawn %+v, want bold red", st)
		}
		if st := m.canvas.At(x+4, y).Style; st.Fg != (screen.Color{}) || st.Attrs != 0 {
			t.Errorf("the text after the reset is drawn %+v", st)
		}
		x, y = cellOf(t, m, "ok      devtools/internal/pkg12")
		if st := m.canvas.At(x, y).Style; st.Fg != green {
			t.Errorf("ok is drawn %+v, want green", st)
		}
		x, y = cellOf(t, m, "\"a\\tb\"")
		if st := m.canvas.At(x, y).Style; st.Attrs&screen.Bold == 0 || st.Fg != (screen.Color{}) {
			t.Errorf("the bold value is drawn %+v", st)
		}
	})
}

func TestStreamedOutputIsConvertedOnlyWhereItGrew(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./...", Output: "=== RUN   TestA\n"})
	feed(m)
	openCard(m, "c1")
	m.View()
	e := m.tr.entries["c1"]
	if e == nil || e.out == nil {
		t.Fatal("the open card of a command with output has no output view")
	}
	var pieces []string
	e.out.onRead = func(s string) { pieces = append(pieces, s) }

	// The escape of the colour is cut between two deltas, and so is the
	// bold of the failure.
	deltas := []string{"\x1b[3", "2mok\x1b[0m  devtools/a\n", "--- \x1b[1mFAIL", "\x1b[22m: TestB\n"}
	for _, d := range deltas {
		outputDelta(c, "c1", d)
		feed(m)
		m.View()
		m.Update(tickMsg{}) // the spinner's tick builds the card again
		m.View()
	}
	if !reflect.DeepEqual(pieces, deltas) {
		t.Errorf("the converter read %q, want the deltas %q", pieces, deltas)
	}
	x, y := cellOf(t, m, "ok  devtools/a")
	if st := m.canvas.At(x, y).Style; st.Fg != (screen.Color{Kind: 1, V: 2}) || m.canvas.At(x+4, y).Style.Fg != (screen.Color{}) {
		t.Errorf("the colour split over two deltas is lost: %+v", st)
	}
	x, y = cellOf(t, m, "--- FAIL: TestB")
	if m.canvas.At(x+4, y).Style.Attrs&screen.Bold == 0 || m.canvas.At(x+8, y).Style.Attrs&screen.Bold != 0 || m.canvas.At(x, y).Style.Attrs&screen.Bold != 0 {
		t.Errorf("the bold split over two deltas is wrong: %+v %+v", m.canvas.At(x+4, y).Style, m.canvas.At(x+8, y).Style)
	}
	if got := e.out.stream.Text(); got != "=== RUN   TestA\nok  devtools/a\n--- FAIL: TestB" {
		t.Errorf("the stream holds %q", got)
	}

	// A snapshot that replaces the output is read again from its start.
	pieces = nil
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...", Output: "\x1b[31mrerun\x1b[0m\n"})
	feed(m)
	m.View()
	if !reflect.DeepEqual(pieces, []string{"\x1b[31mrerun\x1b[0m\n"}) || e.out.stream.Text() != "rerun" {
		t.Errorf("after a new snapshot the converter read %q and holds %q", pieces, e.out.stream.Text())
	}
}

func TestTheOutputPanelFollowsWhileTheCommandRunsAndStaysWhereTheReaderScrolled(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 40, nil)
	userSaid(c, "u1", "Run it.")
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "./count.sh", Output: numberedLines(1, 30)})
	feed(m)
	openCard(m, "c1")
	text := screenText(m)
	pn := m.tr.entries["c1"].outPanel
	r, ok := m.p.Rect("c1" + keyOutput)
	if !ok || r.H != outputPanelRows || !pn.Following() || !strings.Contains(text, "line 30") || strings.Contains(text, "line 18\n") {
		t.Fatalf("the panel is %+v, following %v:\n%s", r, pn.Following(), text)
	}

	// It follows the output while the command runs.
	outputDelta(c, "c1", numberedLines(31, 35))
	feed(m)
	if text = screenText(m); !strings.Contains(text, "line 35") || !pn.Following() {
		t.Fatalf("the panel did not follow:\n%s", text)
	}

	// The wheel over it scrolls the panel, not the transcript.
	m.Update(tea.MouseWheelMsg{X: r.X + 2, Y: r.Y + 2, Button: tea.MouseWheelUp})
	scrolled := screenText(m)
	top, total, view := pn.Position()
	if pn.Following() || top != total-view-widget.WheelLines || !m.scroll.Following() {
		t.Fatalf("after the wheel the panel is at %d of %d in %d, following %v; the transcript follows %v", top, total, view, pn.Following(), m.scroll.Following())
	}

	// More output leaves the reader where they are.
	outputDelta(c, "c1", numberedLines(36, 50))
	feed(m)
	if text = screenText(m); text != scrolled || pn.Following() {
		t.Fatalf("more output moved the reader:\nbefore\n%s\nafter\n%s", scrolled, text)
	}
	if now, _, _ := pn.Position(); now != top {
		t.Fatalf("the panel moved from %d to %d", top, now)
	}

	// Back at the bottom it follows again.
	for range 10 {
		m.Update(tea.MouseWheelMsg{X: r.X + 2, Y: r.Y + 2, Button: tea.MouseWheelDown})
	}
	screenText(m)
	outputDelta(c, "c1", numberedLines(51, 52))
	feed(m)
	if text = screenText(m); !strings.Contains(text, "line 52") || !pn.Following() {
		t.Fatalf("at the bottom the panel does not follow again:\n%s", text)
	}
}
