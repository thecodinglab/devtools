package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// completePrefixes are the prefixes the view asked to complete.
func completePrefixes(c *aitest.Conversation) []string {
	var got []string
	for _, call := range convCalls(c, aitest.ConvComplete) {
		got = append(got, call.Prefix)
	}
	return got
}

// runAsync runs cmd on a goroutine of its own, as bubbletea does, and
// hands every message it gives (those of a batch one by one) to the
// channel it returns, which it closes after the last.
func runAsync(cmd tea.Cmd) <-chan tea.Msg {
	out := make(chan tea.Msg, 16)
	var run func(tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			for _, c := range msg {
				run(c)
			}
		case nil:
		default:
			out <- msg
		}
	}
	go func() {
		defer close(out)
		run(cmd)
	}()
	return out
}

// completedWithin returns the completedMsg ch gives within 10 seconds.
func completedWithin(t *testing.T, ch <-chan tea.Msg) completedMsg {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				t.Fatal("the command gave no completion")
			}
			if c, ok := msg.(completedMsg); ok {
				return c
			}
		case <-timeout:
			t.Fatal("no completion came within 10s")
		}
	}
}

// keyOf is the key press that types r.
func keyOf(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Text: string(r)} }

func TestAnAtStartsCompletionAndTabInsertsTheQuotedPath(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	c.SetComplete(func(prefix string) []string {
		all := []string{"README.md", "docs/", "my notes/", "my notes/plan one.md", "my notes/todo.md", "mypy.ini"}
		var out []string
		for _, p := range all {
			if strings.HasPrefix(p, prefix) {
				out = append(out, p)
			}
		}
		return out
	})

	// An @ inside a word is no mention.
	typeText(t, m, "mail me@my")
	if m.compl.on || len(completePrefixes(c)) != 0 {
		t.Fatalf("an @ inside a word asked to complete %q", completePrefixes(c))
	}
	m.comp.Reset()

	typeText(t, m, "Read @")
	if !m.compl.visible() || !slices.Equal(completePrefixes(c), []string{""}) {
		t.Fatalf("an @ did not complete the empty prefix: asked %q, shown %v", completePrefixes(c), m.compl.paths)
	}
	typeText(t, m, "my")
	if got := completePrefixes(c); !slices.Equal(got, []string{"", "m", "my"}) {
		t.Fatalf("asked %q, want every prefix", got)
	}
	s := screenText(m)
	if !strings.Contains(s, "my notes/plan one.md") || !m.completeShown() || strings.Contains(s, "README.md") {
		t.Fatalf("the popup of my:\n%s", s)
	}

	// The cursor moves within the mention: nothing is asked again.
	press(t, m, keyLeft)
	press(t, m, keyRight)
	if n := len(completePrefixes(c)); n != 3 {
		t.Fatalf("a move of the cursor asked again: %q", completePrefixes(c))
	}

	// down, then tab inserts the path with a space, quoted.
	press(t, m, keyDown)
	press(t, m, keyTab)
	if got, want := m.comp.Text(), `Read @"my notes/plan one.md" `; got != want || m.comp.cur != len(want) {
		t.Fatalf("tab left %q (cursor %d), want %q", got, m.comp.cur, want)
	}
	if m.compl.on || m.menuOpen() {
		t.Fatal("the completion goes on after the inserted path")
	}

	// A directory is inserted without the space: the completion goes on
	// inside it, and enter takes a path as tab does.
	typeText(t, m, "and @do")
	press(t, m, keyEnter)
	if got := m.comp.Text(); got != `Read @"my notes/plan one.md" and @docs/` {
		t.Fatalf("enter on a directory left %q", got)
	}
	if got := completePrefixes(c); got[len(got)-1] != "docs/" {
		t.Fatalf("the directory was not completed inside: %q", got)
	}
	// A quoted directory keeps its closing quote, the cursor before it;
	// the file inside replaces it.
	m.comp.Reset()
	typeText(t, m, "@my")
	press(t, m, keyEnter)
	if got := m.comp.Text(); got != `@"my notes/"` || m.comp.cur != len(got)-1 {
		t.Fatalf("a directory with a space left %q (cursor %d)", got, m.comp.cur)
	}
	if got := completePrefixes(c); got[len(got)-1] != "my notes/" {
		t.Fatalf("the quoted directory was not completed inside: %q", got)
	}
	typeText(t, m, "to")
	press(t, m, keyTab)
	if got := m.comp.Text(); got != `@"my notes/todo.md" ` {
		t.Fatalf("the file in the quoted directory left %q", got)
	}

	// esc closes the popup and keeps the text; the mention stays without
	// one until the cursor leaves it, and enter sends.
	m.comp.Reset()
	typeText(t, m, "see @READ")
	press(t, m, keyEsc)
	if m.menuOpen() || m.comp.Text() != "see @READ" {
		t.Fatalf("esc left the popup %v and the composer %q", m.menuOpen(), m.comp.Text())
	}
	typeText(t, m, "M")
	if m.menuOpen() {
		t.Fatal("the popup opened again in the mention closed with esc")
	}
	press(t, m, keyEnter)
	if got := sentTexts(c); !slices.Equal(got, []string{"see @READM"}) {
		t.Fatalf("enter sent %q", got)
	}
	if len(convCalls(c, aitest.ConvInterrupt)) != 0 {
		t.Fatal("the esc of the popup interrupted")
	}
}

func TestAStaleCompletionResultIsDropped(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	release := make(chan struct{})
	c.SetComplete(func(prefix string) []string {
		if prefix == "a" {
			<-release
			return []string{"a-stale.go"}
		}
		return []string{prefix + ".go"}
	})
	press(t, m, keyOf('@'))
	// The first prefix, answered last.
	_, cmd := m.Update(keyOf('a'))
	first := runAsync(cmd)
	// The second, typed quickly, answered at once.
	_, cmd = m.Update(keyOf('b'))
	second := completedWithin(t, runAsync(cmd))
	m.Update(second)
	if !slices.Equal(m.compl.paths, []string{"ab.go"}) {
		t.Fatalf("the popup shows %q, want the answer for ab", m.compl.paths)
	}
	close(release)
	stale := completedWithin(t, first)
	if stale.gen == second.gen {
		t.Fatal("both answers have the same generation")
	}
	m.Update(stale)
	if !slices.Equal(m.compl.paths, []string{"ab.go"}) {
		t.Fatalf("the stale answer replaced the paths: %q", m.compl.paths)
	}
	if s := screenText(m); strings.Contains(s, "a-stale.go") || !strings.Contains(s, "ab.go") {
		t.Fatalf("the screen shows the stale answer:\n%s", s)
	}
}

func TestASlowCompletionNeverStallsTheFrame(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	release := make(chan struct{})
	started := make(chan string, 16)
	c.SetComplete(func(prefix string) []string {
		started <- prefix
		<-release
		return []string{prefix}
	})
	var pending []<-chan tea.Msg
	typeKeys := func(text string) {
		for _, r := range text {
			k := keyOf(r)
			if r == ' ' {
				k = keySpace
			}
			_, cmd := m.Update(k)
			pending = append(pending, runAsync(cmd))
			m.View()
		}
	}
	// The completion of @src reaches the harness, and hangs there; those
	// of the shorter prefixes may never get so far, canceled first.
	typeKeys("@src")
	timeout := time.After(10 * time.Second)
	for got := ""; got != "src"; {
		select {
		case got = <-started:
		case <-timeout:
			t.Fatalf("the completion of src never reached the harness: asked %q", completePrefixes(c))
		}
	}
	// Every key returns at once while it hangs.
	start := time.Now()
	typeKeys(" please")
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("seven keys took %v", took)
	}
	if s := screenText(m); !strings.Contains(s, "@src please") {
		t.Fatalf("the typed text is not on screen:\n%s", s)
	}
	// A message sent meanwhile is not held behind the completions.
	_, cmd := m.Update(keyEnter)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for range runAsync(cmd) {
		}
	}()
	select {
	case <-sent:
	case <-time.After(10 * time.Second):
		t.Fatal("the send waited for the completions that hang")
	}
	if got := sentTexts(c); !slices.Equal(got, []string{"@src please"}) {
		t.Fatalf("sent %q", got)
	}
	close(release)
	for _, ch := range pending {
		for msg := range ch {
			m.Update(msg)
		}
	}
	if !m.comp.Empty() || m.compl.on || m.menuOpen() {
		t.Fatalf("the composer %q, the completion %v after the late answers", m.comp.Text(), m.compl.on)
	}
}

func TestTheDebounceAsksOnlyForThePrefixTypedLast(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	c.SetComplete(func(prefix string) []string { return []string{prefix + ".go"} })
	m.completeDelay = time.Second
	var pending []<-chan tea.Msg
	for _, r := range "@xyz" {
		_, cmd := m.Update(keyOf(r))
		pending = append(pending, runAsync(cmd))
	}
	for _, ch := range pending {
		for msg := range ch {
			m.Update(msg)
		}
	}
	if got := completePrefixes(c); !slices.Equal(got, []string{"xyz"}) {
		t.Fatalf("the keys typed in a row asked for %q, want only the last prefix", got)
	}
	if !slices.Equal(m.compl.paths, []string{"xyz.go"}) {
		t.Fatalf("the popup shows %q", m.compl.paths)
	}
}

func TestUnsupportedCompletionSaysSoOnce(t *testing.T) {
	c, m := paletteModel(t, harness.Codex, nil)
	c.FailNext(aitest.ConvComplete, errors.ErrUnsupported)
	typeText(t, m, "@a")
	want := ui.AI("no-completion", "codex")
	count := func() int {
		n := 0
		for _, ts := range m.toasts {
			if ts.text == want {
				n++
			}
		}
		return n
	}
	if count() != 1 {
		t.Fatalf("the hint is not shown once: %+v", m.toasts)
	}
	typeText(t, m, "b @c")
	if count() != 1 || len(completePrefixes(c)) != 0 || m.menuOpen() {
		t.Fatalf("after the hint: shown %d times, asked %q", count(), completePrefixes(c))
	}

	// Another failure is said, once until a completion succeeds.
	c2, m2 := paletteModel(t, harness.Claude, nil)
	c2.FailNext(aitest.ConvComplete, errors.New("claude: file_suggestions timed out"))
	typeText(t, m2, "@x")
	if !toastSays(m2, ui.AI("not-completed", "claude: file_suggestions timed out")) {
		t.Fatalf("the failure is not a notice: %+v", m2.toasts)
	}
}

func TestTheScreenOfAPathCompletion(t *testing.T) {
	tieredScreens(t, "complete", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.SetComplete(func(prefix string) []string {
			return []string{
				"internal/ai/tui/complete.go",
				"internal/ai/tui/complete_test.go",
				"internal/ai/harness/claude/testdata/p0/handshake-text-interrupt-tools.events.golden",
				"internal/ai/conv/",
				"internal/ai/tui/testdata/my notes/palette and completion.md",
			}
		})
		userSaid(c, "u1", "Why does the parser test fail?")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The test feeds a tab where the lexer expects spaces."})
		feed(m)
		typeText(t, m, "Compare it with @int")
		press(t, m, keyDown)
	})
}

// prefixCompletions completes a prefix to the paths of all that start
// with it.
func prefixCompletions(all ...string) func(string) []string {
	return func(prefix string) []string {
		var out []string
		for _, p := range all {
			if strings.HasPrefix(p, prefix) {
				out = append(out, p)
			}
		}
		return out
	}
}

func TestThePathsOfThePrefixBeforeAreNeverInsertedForANewOne(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	c.SetComplete(prefixCompletions("apple.go", "abacus.go"))
	typeText(t, m, "@a")
	if !m.menuOpen() || !slices.Equal(m.compl.paths, []string{"apple.go", "abacus.go"}) {
		t.Fatalf("@a shows %q", m.compl.paths)
	}
	// b is typed; its answer has not come when tab is pressed.
	_, cmd := m.Update(keyOf('b'))
	if m.menuOpen() || len(m.compl.paths) != 0 || strings.Contains(screenText(m), "apple.go") {
		t.Fatalf("the paths of @a are still offered for @ab: %q", m.compl.paths)
	}
	press(t, m, keyTab)
	if got := m.comp.Text(); got != "@ab" {
		t.Fatalf("tab before the answer left %q", got)
	}
	exec(t, m, cmd)
	if !m.menuOpen() || !slices.Equal(m.compl.paths, []string{"abacus.go"}) {
		t.Fatalf("the answer for @ab shows %q", m.compl.paths)
	}
	press(t, m, keyTab)
	if got := m.comp.Text(); got != "@abacus.go " {
		t.Fatalf("tab after the answer left %q", got)
	}
}

func TestAQuotedDirectoryInTheMiddleOfALineStopsAtItsQuote(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	c.SetComplete(prefixCompletions("my notes/", "my notes/todo.md", "mypy.ini"))
	typeText(t, m, "Read @my then summarize")
	for range len(" then summarize") {
		press(t, m, keyLeft)
	}
	if !m.menuOpen() || m.compl.prefix != "my" {
		t.Fatalf("the cursor back in @my completes %q (popup %v)", m.compl.prefix, m.menuOpen())
	}
	press(t, m, keyEnter)
	if got, want := m.comp.Text(), `Read @"my notes/" then summarize`; got != want || m.comp.cur != len(`Read @"my notes/`) {
		t.Fatalf("the directory left %q (cursor %d), want %q", got, m.comp.cur, want)
	}
	if got := completePrefixes(c); got[len(got)-1] != "my notes/" {
		t.Fatalf("the completion inside the directory asked %q", got)
	}
	typeText(t, m, "to")
	if m.compl.prefix != "my notes/to" {
		t.Fatalf("the prefix took in the text after the mention: %q", m.compl.prefix)
	}
	press(t, m, keyTab)
	if got, want := m.comp.Text(), `Read @"my notes/todo.md" then summarize`; got != want || m.comp.cur != len(`Read @"my notes/todo.md" `) {
		t.Fatalf("the file left %q (cursor %d), want %q", got, m.comp.cur, want)
	}
}

func TestClearingTheComposerStopsItsCompletion(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	c.SetComplete(prefixCompletions("readme.md"))
	// No answer has come when ctrl+c clears the composer.
	var cmd tea.Cmd
	for _, r := range "@read" {
		_, cmd = m.Update(keyOf(r))
	}
	press(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if !m.comp.Empty() {
		t.Fatalf("ctrl+c left %q", m.comp.Text())
	}
	exec(t, m, cmd)
	if m.compl.on || m.menuOpen() || strings.Contains(screenText(m), "readme.md") {
		t.Fatalf("the answer of the cleared mention opened the popup: %q", m.compl.paths)
	}
	typeText(t, m, "hi")
	press(t, m, keyEnter)
	if got := sentTexts(c); !slices.Equal(got, []string{"hi"}) {
		t.Fatalf("enter after the clear sent %q", got)
	}
}

func TestThePopupTakesNoKeysWhileTheSearchHasThem(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, nil)
	c.SetComplete(prefixCompletions("readme.md"))
	userSaid(c, "u1", "read the README first")
	feed(m)
	// No answer has come when ctrl+r opens the search.
	var cmd tea.Cmd
	for _, r := range "@read" {
		_, cmd = m.Update(keyOf(r))
	}
	press(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if m.find == nil {
		t.Fatal("ctrl+r did not open the search")
	}
	exec(t, m, cmd)
	if m.menuOpen() || m.completeShown() {
		t.Fatal("the popup opened over the search bar")
	}
	typeText(t, m, "README")
	press(t, m, keyEnter)
	if got := m.comp.Text(); got != "@read" || m.find == nil || m.find.field.Text() != "README" {
		t.Fatalf("enter in the search left the composer %q", got)
	}
	// Back in the composer (i from the transcript, where enter put the
	// cursor on the match), the popup of its mention is there again.
	pressKeys(t, m, "i")
	if m.find != nil || !m.menuOpen() {
		t.Fatalf("after the search: search %v, popup %v", m.find != nil, m.menuOpen())
	}
	press(t, m, keyTab)
	if got := m.comp.Text(); got != "@readme.md " {
		t.Fatalf("tab back in the composer left %q", got)
	}
}

// ctxConv is a fake conversation that keeps the contexts of its
// completions.
type ctxConv struct {
	*aitest.Conversation
	mu   sync.Mutex
	ctxs []context.Context
}

func (c *ctxConv) Complete(ctx context.Context, prefix string) ([]string, error) {
	c.mu.Lock()
	c.ctxs = append(c.ctxs, ctx)
	c.mu.Unlock()
	return c.Conversation.Complete(ctx, prefix)
}

func TestAFinishedCompletionReleasesItsContext(t *testing.T) {
	c := &ctxConv{Conversation: aitest.NewConversation(fakeState(harness.Claude))}
	c.SetComplete(prefixCompletions("README.md"))
	m := newModel(t, c, 100, 30, nil)
	typeText(t, m, "@READ")
	if !m.menuOpen() {
		t.Fatal("no popup")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.ctxs) == 0 {
		t.Fatal("no completion was asked")
	}
	for i, ctx := range c.ctxs {
		if ctx.Err() == nil {
			t.Fatalf("the context of completion %d of %d is still live after its answer", i+1, len(c.ctxs))
		}
	}
	if m.ctx.Err() != nil {
		t.Fatal("the view's context ended")
	}
}

func TestThePopupFitsAboveTheComposerOfAShortScreen(t *testing.T) {
	var paths []string
	for i := range completeRows {
		paths = append(paths, fmt.Sprintf("file%d.go", i))
	}
	c := aitest.NewConversation(fakeState(harness.Claude))
	c.SetComplete(func(string) []string { return paths })
	m := newModel(t, c, 80, 12, nil)
	typeText(t, m, "@file")
	m.View()
	pop, ok := m.p.Rect(keyComplete)
	box := m.composerBox()
	if !ok || !m.menuOpen() {
		t.Fatal("no popup on an 80x12 screen")
	}
	if pop.Y < 0 || pop.Y+pop.H > box.Y || pop.H-3 != box.Y-3 {
		t.Fatalf("the popup at rows %d to %d, %d high, and the composer from row %d", pop.Y, pop.Y+pop.H-1, pop.H, box.Y)
	}
	// The highlight scrolls the rows that fit.
	for range completeRows - 1 {
		press(t, m, keyDown)
	}
	if s := screenText(m); !strings.Contains(s, paths[completeRows-1]) || strings.Contains(s, paths[0]) {
		t.Fatalf("the last path is not shown:\n%s", s)
	}

	// On a screen with no room for a row, there is no popup and enter
	// sends.
	c2 := aitest.NewConversation(fakeState(harness.Claude))
	c2.SetComplete(func(string) []string { return paths })
	m2 := newModel(t, c2, 80, 6, nil)
	typeText(t, m2, "@file")
	if m2.menuOpen() || strings.Contains(screenText(m2), "file0.go") {
		t.Fatal("the popup is open with no room for it")
	}
	press(t, m2, keyEnter)
	if got := sentTexts(c2); !slices.Equal(got, []string{"@file"}) {
		t.Fatalf("enter sent %q", got)
	}
}
