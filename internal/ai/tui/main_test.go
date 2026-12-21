package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
	"devtools/internal/ai/store"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
)

// TestMain: the view reads no environment of its own (Options.Env is the
// test's), and its clock is the test's (Options.Now).
func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// clock is a clock a test moves by hand.
type clock struct{ t time.Time }

func newClock() *clock                   { return &clock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)} }
func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// newModel returns a model of c at w by h in the palette tier with UTF-8
// glyphs, as Run would build it, but paced by the test: the test hands it
// the events with feed, the tick does not run, and a completion of paths
// is asked for without its debounce.
func newModel(t *testing.T, c conv.Conversation, w, h int, clk *clock) *Model {
	t.Helper()
	return newModelIn(t, c, w, h, clk, ui.ThemeOptions{UTF8: true})
}

// newModelIn is newModel in the theme look gives.
func newModelIn(t *testing.T, c conv.Conversation, w, h int, clk *clock, look ui.ThemeOptions) *Model {
	t.Helper()
	if clk == nil {
		clk = newClock()
	}
	theme, err := ui.NewTheme(look)
	if err != nil {
		t.Fatal(err)
	}
	m := New(Options{Conv: c, Now: clk.now, Place: "devtools/feature-ai"}, look, theme)
	m.pace = nil
	m.ticking = true
	m.completeDelay = 0
	t.Cleanup(m.Close)
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return m
}

// feed hands the model every event its subscription holds now, as one
// batch.
func feed(m *Model) {
	evs, ended := drain(m.sub, nil)
	if len(evs) == 0 && !ended {
		return
	}
	m.Update(eventsMsg{events: evs, ended: ended})
}

// exec runs the command an update returned, and hands the messages of the
// calls into the conversation and the listing of the harnesses' models
// back to the model, until none is left.
func exec(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			exec(t, m, c)
		}
	case doneMsg, infosMsg, attachedMsg, childMsg, completedMsg, clipboardMsg, draftDueMsg:
		_, next := m.Update(msg)
		exec(t, m, next)
	}
}

// openCard opens the card of item id, and first the fold of its turn when
// that hides the card (fold.go), as a click on the fold line and one on
// the card's header do.
func openCard(m *Model, id string) {
	if key := m.tr.foldOf(id); key != "" {
		m.tr.setFold(key, true)
	}
	m.tr.toggle(id)
	m.dirty = true
}

// press sends one key to the model and runs what it starts.
func press(t *testing.T, m *Model, k tea.KeyPressMsg) {
	t.Helper()
	_, cmd := m.Update(k)
	exec(t, m, cmd)
}

// typeText types s key by key.
func typeText(t *testing.T, m *Model, s string) {
	t.Helper()
	for _, r := range s {
		if r == ' ' {
			press(t, m, tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
			continue
		}
		press(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// The keys of the tests.
var (
	keyEnter      = tea.KeyPressMsg{Code: tea.KeyEnter}
	keyShiftEnter = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}
	keyAltEnter   = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}
	keyEsc        = tea.KeyPressMsg{Code: tea.KeyEscape}
	keyCtrlO      = tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}
	keyCtrlC      = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	keyDown       = tea.KeyPressMsg{Code: tea.KeyDown}
	keyUp         = tea.KeyPressMsg{Code: tea.KeyUp}
	keyRight      = tea.KeyPressMsg{Code: tea.KeyRight}
	keyLeft       = tea.KeyPressMsg{Code: tea.KeyLeft}
	keySpace      = tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
)

// screenText returns the rows of the model's frame without styles,
// right-trimmed, one per line.
func screenText(m *Model) string {
	m.View()
	if m.canvas == nil {
		return ""
	}
	var rows []string
	for _, l := range m.canvas.Lines() {
		rows = append(rows, golden.PlainRow(l))
	}
	return strings.Join(rows, "\n")
}

// assertScreen compares the Runs form of the model's frame (its
// characters, then every styled run) with testdata/<name>.golden; under
// -update it writes the file.
func assertScreen(t *testing.T, name string, m *Model) {
	t.Helper()
	m.View()
	got := golden.Screen{Cols: m.w, Rows: m.h, Lines: m.canvas.Lines()}.Runs()
	path := filepath.Join("testdata", name+".golden")
	if golden.Updating() {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden %s: %v (run go test ./internal/ai/tui -update); got:\n%s", name, err, got)
	}
	if msg, ok := golden.Diff(string(want), got); !ok {
		t.Errorf("golden %s: %s", name, msg)
	}
}

// sizes are the two screens of the goldens.
var sizes = [][2]int{{80, 24}, {160, 48}}

// threeSizes are the screens of the goldens that run in both tiers: the
// narrow one, and two from 120 columns on, where diffs go side by side.
var threeSizes = [][2]int{{80, 24}, {120, 40}, {160, 48}}

// goldenTokens are the color lines of the truecolor goldens: those the
// systems config generates (the values of internal/ui's tests).
var goldenTokens = []ui.Token{
	{Name: "muted", Light: 0x55585f, Dark: 0xa6a8b0},
	{Name: "raised", Light: 0xe3e4e8, Dark: 0x30323a},
	{Name: "selection", Light: 0xd6dde9, Dark: 0x3a4150},
	{Name: "strong", Light: 0x111214, Dark: 0xe6e7eb},
	{Name: "warning", Light: 0xb04a00, Dark: 0xec8a3f},
}

// tiers are the two colour tiers of the goldens, by the name a golden
// carries: the palette tier with UTF-8 glyphs, and the truecolor tier of a
// terminal that answered a dark background and reports 24-bit colour,
// with goldenTokens.
var tiers = []struct {
	name string
	look ui.ThemeOptions
}{
	{"palette", ui.ThemeOptions{UTF8: true}},
	{"truecolor", ui.ThemeOptions{Tokens: goldenTokens, Dark: true, Known: true, Colors: 1 << 24, UTF8: true}},
}

// sizeName is the suffix of a golden at a size: "80x24".
func sizeName(s [2]int) string { return itoa(s[0]) + "x" + itoa(s[1]) }

// fakeState is the snapshot of a conversation of Claude Code, idle, with
// the model and the usage the status bar shows, and its first segment.
func fakeState(h harness.Name) conv.State {
	cost := 0.4213
	st := conv.State{
		ID: "0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b", Status: conv.Idle, Harness: h,
		Session: harness.SessionInfo{Harness: h, Model: "claude-opus-5-5", Effort: "high"},
		Usage:   &harness.Usage{In: 12000, Out: 345, ContextUsed: 42000, ContextMax: 200000, CostUSD: &cost},
	}
	if h == harness.Codex {
		st.Session.Model = "gpt-6-sol"
		st.Session.Effort = "medium"
		st.Usage = &harness.Usage{In: 8100, Out: 900, ContextUsed: 172000, ContextMax: 200000}
	}
	st.Segments = []conv.Segment{{Harness: h, Model: st.Session.Model}}
	return st
}

// item pushes an item snapshot.
func item(c *aitest.Conversation, it harness.Item) {
	c.PushHarness(harness.Event{Item: &it})
}

// delta pushes a piece of text of an item.
func delta(c *aitest.Conversation, id, text string) {
	c.PushHarness(harness.Event{Delta: &harness.Delta{Item: id, Field: harness.FieldText, Text: text}})
}

// hostConv starts a host whose harness is a harness.Fake, as the host's
// own tests do, and returns its local conversation and the Fake.
func hostConv(t *testing.T) (conv.Conversation, *harness.Fake) {
	t.Helper()
	d := &harness.FakeDriver{Harness: harness.Claude}
	o := host.Options{
		Dir:     store.At(filepath.Join(testkit.ShortTempDir(t), "ai")),
		Drivers: map[harness.Name]func([]string) harness.Driver{harness.Claude: func([]string) harness.Driver { return d }},
		Signals: make(chan os.Signal, 4),
		Env:     testkit.CleanEnv(t.TempDir()),
		Cwd:     t.TempDir(),
		Machine: "test",
		Log:     t.Logf,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := host.Start(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Stop()
		select {
		case <-h.Done():
		case <-time.After(5 * time.Second):
			t.Errorf("the host did not stop within 5s")
		}
	})
	return h.Conversation(), d.Started()[0]
}

// waitUntil feeds the model the events of its conversation until cond
// holds, failing the test after ten seconds.
func waitUntil(t *testing.T, m *Model, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		feed(m)
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 10s; the screen:\n%s", what, screenText(m))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// fakeCalls returns the calls of a Fake of one method.
func fakeCalls(f *harness.Fake, method string) []harness.Call {
	var out []harness.Call
	for _, c := range f.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// convCalls returns the calls of a fake conversation of one method.
func convCalls(c *aitest.Conversation, method string) []aitest.ConvCall {
	var out []aitest.ConvCall
	for _, call := range c.Calls() {
		if call.Method == method {
			out = append(out, call)
		}
	}
	return out
}

// sizeMsg is a resize of the terminal to w by h.
func sizeMsg(w, h int) tea.WindowSizeMsg { return tea.WindowSizeMsg{Width: w, Height: h} }
