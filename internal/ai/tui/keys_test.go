package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

var keyF1 = tea.KeyPressMsg{Code: tea.KeyF1}

// keysScene is a conversation with prompts, cards and answers, for the
// screens of the list of every key and the modes of the hints.
func keysScene(c *aitest.Conversation) {
	zero := 0
	userSaid(c, "u1", "Fix the lexer for tabs.")
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./lexer", Output: "ok  \tlexer\t0.2s\n", ExitCode: &zero})
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The lexer passes now."})
	userSaid(c, "u2", "Now the parser.")
	item(c, harness.Item{ID: "c2", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./parser", Output: "ok  \tparser\t0.4s\n", ExitCode: &zero})
	item(c, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The parser passes now."})
}

func TestTheScreenOfTheListOfEveryKey(t *testing.T) {
	tieredScreens(t, "keys", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		keysScene(c)
		feed(m)
		press(t, m, keyF1)
	})
}

func TestF1AndSlashKeysOpenTheListOfEveryKeyOverWhatHasTheKeys(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 40, nil)
	keysScene(c)
	feed(m)

	// f1 opens it over the composer, whose draft stays; every group is
	// there, and every key goes to the list, not the draft.
	typeText(t, m, "draft")
	press(t, m, keyF1)
	if m.help == nil {
		t.Fatal("f1 did not open the list")
	}
	screen := screenText(m)
	for _, g := range keyGroups {
		if !strings.Contains(screen, ui.AI("keys-group", g)) {
			t.Errorf("the group %s is not listed:\n%s", g, screen)
		}
	}
	typeText(t, m, "x")
	press(t, m, keyEnter)
	if m.comp.Text() != "draft" || len(convCalls(c, "Send")) != 0 {
		t.Fatalf("a key went past the list: the draft is %q", m.comp.Text())
	}
	m.Update(tea.PasteMsg{Content: "pasted"})
	if m.comp.Text() != "draft" {
		t.Fatalf("a paste went past the list: the draft is %q", m.comp.Text())
	}
	press(t, m, keyEsc)
	if m.help != nil || len(convCalls(c, "Interrupt")) != 0 {
		t.Fatal("esc did not close the list, or interrupted")
	}
	press(t, m, keyF1)
	press(t, m, keyF1)
	if m.help != nil {
		t.Fatal("f1 did not close the list")
	}

	// Over the line cursor, which has the keys again after it.
	m.comp.Reset()
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	press(t, m, keyF1)
	if m.help == nil || !m.lines.on {
		t.Fatalf("f1 in the transcript: list %v, cursor %+v", m.help != nil, m.lines)
	}
	press(t, m, keyEsc)
	if m.help != nil || !m.lines.on {
		t.Fatalf("esc closed the list and the cursor: list %v, cursor %+v", m.help != nil, m.lines)
	}

	// ? opens it in a normal mode, and q and ? close it.
	pressKeys(t, m, "?")
	if m.help == nil {
		t.Fatal("? in the transcript did not open the list")
	}
	pressKeys(t, m, "q")
	if m.help != nil || !m.lines.on {
		t.Fatal("q did not close the list")
	}
	press(t, m, keyEsc)
	pressKeys(t, m, "?")
	if m.help == nil || !m.vim.normal {
		t.Fatal("? in the composer's normal mode did not open the list")
	}
	pressKeys(t, m, "?", "i")
	if m.help != nil || m.vim.normal {
		t.Fatal("? did not close the list")
	}

	// /keys, typed or chosen in the palette, opens it too; with
	// arguments it says how it is used.
	command(t, m, "/keys")
	if m.help == nil || len(convCalls(c, "Send")) != 0 {
		t.Fatal("/keys did not open the list, or was sent")
	}
	press(t, m, keyEsc)
	typeText(t, m, "/key")
	if names := paletteNames(m); len(names) == 0 || names[0] != strings.TrimPrefix(cmdKeys, "/") {
		t.Fatalf("the palette lists %q for /key", names)
	}
	press(t, m, keyEnter)
	if m.help == nil {
		t.Fatal("/keys from the palette did not open the list")
	}
	press(t, m, keyEsc)
	command(t, m, "/keys all")
	if m.help != nil || !toastSays(m, ui.AI("keys-usage")) {
		t.Fatal("/keys with arguments opened the list, or said nothing")
	}

	// A click outside it, above it where it is lower than the screen,
	// closes it.
	m.Update(sizeMsg(200, 60))
	press(t, m, keyF1)
	m.View()
	mouse(m, widget.Press, 0, 0)
	mouse(m, widget.Release, 0, 0)
	if m.help != nil {
		t.Fatal("a click outside the list did not close it")
	}
}

func TestTheListOfEveryKeyScrollsWhenTallerThanTheScreen(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	press(t, m, keyF1)
	m.View()
	k := m.help
	if k.total <= k.shown {
		t.Fatalf("the list of %d lines fits in %d:\n%s", k.total, k.shown, screenText(m))
	}
	first := screenText(m)
	press(t, m, tea.KeyPressMsg{Code: tea.KeyEnd})
	m.View()
	if k.top != k.total-k.shown || screenText(m) == first {
		t.Fatalf("end scrolled to %d of %d", k.top, k.total-k.shown)
	}
	press(t, m, keyDown)
	m.View()
	if k.top != k.total-k.shown {
		t.Fatalf("down scrolled past the end to %d", k.top)
	}
	press(t, m, tea.KeyPressMsg{Code: tea.KeyHome})
	press(t, m, keyUp)
	m.View()
	if k.top != 0 || screenText(m) != first {
		t.Fatalf("home and up scrolled to %d", k.top)
	}
	// and as vim does: G, k, j, gg
	pressKeys(t, m, "G", "k")
	m.View()
	if k.top != k.total-k.shown-1 {
		t.Fatalf("G k scrolled to %d of %d", k.top, k.total-k.shown)
	}
	pressKeys(t, m, "j", "g", "g")
	m.View()
	if k.top != 0 || m.help == nil {
		t.Fatalf("j gg scrolled to %d", k.top)
	}

	// Where everything fits it does not scroll.
	m.Update(sizeMsg(200, 60))
	m.View()
	if k.total > k.shown {
		t.Fatalf("the list of %d lines in %d:\n%s", k.total, k.shown, screenText(m))
	}
}

func TestKeyColumnsAreBalancedAndKeepTheOrder(t *testing.T) {
	line := keyLine{key: "k", label: "l"}
	blocks := [][]keyLine{
		slices.Repeat([]keyLine{line}, 4), slices.Repeat([]keyLine{line}, 2), slices.Repeat([]keyLine{line}, 3),
		slices.Repeat([]keyLine{line}, 5), slices.Repeat([]keyLine{line}, 1),
	}
	cols := keyColumns(blocks, 2)
	if len(cols) != 2 || len(cols[0]) != 11 || len(cols[1]) != 7 {
		t.Fatalf("two columns of %v", lens(cols))
	}
	if cols := keyColumns(blocks, 1); len(cols) != 1 || len(cols[0]) != 15+4 {
		t.Fatalf("one column of %v", lens(cols))
	}
	if cols := keyColumns(blocks, 9); len(cols) != 5 || len(cols[0]) != 4 {
		t.Fatalf("nine columns at most of %v", lens(cols))
	}
}

func lens(cols [][]keyLine) []int {
	var out []int
	for _, c := range cols {
		out = append(out, len(c))
	}
	return out
}

func TestEscOnACardInAChildGoesBack(t *testing.T) {
	r := newAttachRig(t)
	cm := showSecondChild(t, r)
	kid := r.kids[someChildren[1].ID].Conversation
	kid.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	kid.PushHarness(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval, Text: "rm -rf build", Decisions: []string{"accept", "decline"}}})
	feedChild(r.m)
	if cm.card == nil {
		t.Fatal("the child's card is not shown")
	}
	press(t, r.m, keyEsc)
	if r.m.child != nil || len(convCalls(kid, "Interrupt")) != 0 {
		t.Fatal("esc did not go back, or interrupted the child")
	}
}

// keyMsg is the key press bubbletea names name.
func keyMsg(t *testing.T, name string) tea.KeyPressMsg {
	t.Helper()
	var mod tea.KeyMod
	base := name
	for _, p := range []struct {
		prefix string
		mod    tea.KeyMod
	}{{"ctrl+", tea.ModCtrl}, {"alt+", tea.ModAlt}, {"shift+", tea.ModShift}} {
		if rest, ok := strings.CutPrefix(base, p.prefix); ok && rest != "" {
			base, mod = rest, mod|p.mod
		}
	}
	msg := tea.KeyPressMsg{Mod: mod}
	if r, ok := keyCodes[base]; ok {
		msg.Code = r
		if base == "space" && mod == 0 {
			msg.Text = " "
		}
	} else if rs := []rune(base); len(rs) == 1 {
		msg.Code = rs[0]
		if mod == 0 {
			msg.Text = base
		}
	} else {
		t.Fatalf("no key %q", name)
	}
	if msg.String() != name {
		t.Fatalf("the key %q is named %q by bubbletea", name, msg.String())
	}
	return msg
}

// keyCodes are the keys of a name of more than one letter.
var keyCodes = map[string]rune{
	"enter": tea.KeyEnter, "esc": tea.KeyEscape, "space": tea.KeySpace, "tab": tea.KeyTab, "up": tea.KeyUp, "down": tea.KeyDown,
	"left": tea.KeyLeft, "right": tea.KeyRight, "pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown, "home": tea.KeyHome, "end": tea.KeyEnd,
	"backspace": tea.KeyBackspace, "delete": tea.KeyDelete, "f1": tea.KeyF1,
}

// pressKeys presses the keys of names, one after the other.
func pressKeys(t *testing.T, m *Model, names ...string) {
	t.Helper()
	for _, k := range names {
		press(t, m, keyMsg(t, k))
	}
}

// listKeys are the keys a line of the list of every key names, each a
// sequence of presses: the keys of a line are apart by spaces ("j k" is j
// or k), a slash joins those of a pair ("up/down"), "shift/alt+enter" is
// shift+enter or alt+enter, a key written twice is pressed twice ("ctrl+c
// ctrl+c"), and a run of letters that names no key is typed one letter
// after another ("gg", "dw", "3w", ":q").
func listKeys(k string) [][]string {
	if mods, key, ok := strings.Cut(k, "+"); ok && !strings.Contains(key, "+") && strings.Contains(mods, "/") {
		var out [][]string
		for _, mod := range strings.Split(mods, "/") {
			out = append(out, []string{mod + "+" + key})
		}
		return out
	}
	if k == "/" {
		return [][]string{{k}}
	}
	f := strings.Fields(k)
	if len(f) == 2 && f[0] == f[1] {
		return [][]string{f}
	}
	var out [][]string
	for _, tok := range f {
		parts := []string{tok}
		if len(tok) > 1 && strings.Contains(tok, "/") {
			parts = strings.Split(tok, "/")
		}
		if len(tok) == 3 && tok[1] == '-' && tok[0] >= '0' && tok[2] <= '9' && tok[0] < tok[2] {
			parts = nil
			for d := tok[0]; d <= tok[2]; d++ {
				parts = append(parts, string(d))
			}
		}
		for _, p := range parts {
			if _, named := keyCodes[p]; named || len([]rune(p)) == 1 || strings.Contains(p, "+") {
				out = append(out, []string{p})
				continue
			}
			var seq []string
			for _, r := range p {
				seq = append(seq, string(r))
			}
			out = append(out, seq)
		}
	}
	return out
}

func TestListKeysReadsTheLinesOfTheList(t *testing.T) {
	for k, want := range map[string][][]string{
		"j k":             {{"j"}, {"k"}},
		"up/down":         {{"up"}, {"down"}},
		"shift/alt+enter": {{"shift+enter"}, {"alt+enter"}},
		"ctrl+c ctrl+c":   {{"ctrl+c", "ctrl+c"}},
		"gg G":            {{"g", "g"}, {"G"}},
		"dw de db d$":     {{"d", "w"}, {"d", "e"}, {"d", "b"}, {"d", "$"}},
		"3w 2dd":          {{"3", "w"}, {"2", "d", "d"}},
		":q":              {{":", "q"}},
		"/":               {{"/"}},
		"? f1":            {{"?"}, {"f1"}},
		"1-3":             {{"1"}, {"2"}, {"3"}},
		"xx":              {{"x", "x"}},
	} {
		if got := listKeys(k); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("listKeys(%q) = %q, want %q", k, got, want)
		}
	}
}

// keyState is what a key may change: the frame with its styles, the
// cursor, the line cursor of the transcript, whose extension shows
// nowhere until it moves, the mode of the composer, its register, and
// whether the search's query has the keys.
func keyState(m *Model) string {
	v := m.View()
	shown := m
	for shown.child != nil {
		shown = shown.child.m
	}
	s := golden.Screen{Cols: m.w, Rows: m.h, Lines: shown.canvas.Lines()}.Runs()
	if v.Cursor != nil {
		s += fmt.Sprint(v.Cursor.Position, v.Cursor.Shape)
	}
	return s + fmt.Sprintf("%+v %v %q %v", shown.lines, shown.vim.normal, shown.vim.reg, shown.find != nil && shown.find.typing)
}

// keyMode is where a group of the list of every key acts: setup builds a
// view there, and pre does what a key needs first to have something to
// act on (k before j at the end of the draft, gg before G), by the keys
// of the line's sequence (zc), or else by its first key. setupFor
// builds the view for a key of the group that acts in another place than
// setup's (the busy composer for ctrl+c, the picker of /model for h and
// l).
type keyMode struct {
	setup    func(t *testing.T) *Model
	pre      map[string][]string
	setupFor map[string]func(t *testing.T) *Model
}

// normalDraft is the draft of the composer in normal mode of the walk: two
// lines of words, the cursor on the last letter.
const normalDraft = "alpha beta.gamma\ndelta epsilon zeta"

// keyModes are the places of every group of the list of every key.
func keyModes() map[string]keyMode {
	idle := func(t *testing.T) (*aitest.Conversation, *Model) {
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 120, 30, nil)
		keysScene(c)
		for i := range 12 {
			userSaid(c, "x"+itoa(i), "Another thing to do.")
		}
		feed(m)
		return c, m
	}
	short := func(t *testing.T) *Model {
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 120, 30, nil)
		keysScene(c)
		feed(m)
		return m
	}
	insert := func(t *testing.T) *Model {
		_, m := idle(t)
		typeText(t, m, "draft words")
		return m
	}
	empty := func(t *testing.T) *Model { _, m := idle(t); return m }
	normal := func(t *testing.T) *Model {
		_, m := idle(t)
		typeText(t, m, "alpha beta.gamma")
		press(t, m, keyShiftEnter)
		typeText(t, m, "delta epsilon zeta")
		press(t, m, keyEsc)
		if !m.vim.normal || m.comp.Text() != normalDraft {
			t.Fatalf("the draft in normal mode is %q (normal %v)", m.comp.Text(), m.vim.normal)
		}
		return m
	}
	normalEmpty := func(t *testing.T) *Model {
		_, m := idle(t)
		press(t, m, keyEsc)
		return m
	}
	busy := func(t *testing.T) *Model {
		c, m := idle(t)
		runTurn(t, c, m)
		typeText(t, m, "draft")
		return m
	}
	transcript := func(t *testing.T) *Model {
		_, m := idle(t)
		m.tr.openFolds() // the cards are steps of their turn: its fold shows them
		press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
		return m
	}
	folds := func(t *testing.T) *Model {
		m := short(t)
		press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
		return m
	}
	request := func(r harness.Request) func(t *testing.T) *Model {
		return func(t *testing.T) *Model {
			c, m := idle(t)
			c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
			c.PushHarness(harness.Event{Request: &r})
			feed(m)
			return m
		}
	}
	options := []harness.Option{{Label: "README"}, {Label: "docs"}, {Label: "CHANGELOG"}}
	palette := func(t *testing.T) *Model {
		_, m := paletteModel(t, harness.Claude, paletteCommands)
		typeText(t, m, "/")
		return m
	}
	agentView := func(t *testing.T) *Model {
		r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
		openAgentOf(t, r.m, "s2")
		return r.m
	}
	completing := func(t *testing.T) *Model {
		c, m := paletteModel(t, harness.Claude, nil)
		c.SetComplete(prefixCompletions("README.md", "docs/", "notes.md"))
		typeText(t, m, "Read @")
		if !m.compl.visible() {
			t.Fatal("the completion is not shown")
		}
		return m
	}
	searching := func(t *testing.T) *Model {
		_, m := idle(t)
		searchFor(t, m, "passes")
		return m
	}
	confirmed := func(t *testing.T) *Model {
		m := searching(t)
		press(t, m, keyEnter)
		if !m.lines.on || m.find == nil || m.find.typing {
			t.Fatal("enter did not put the cursor on the match")
		}
		return m
	}
	agentList := func(t *testing.T) *Model {
		r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
		press(t, r.m, keyCtrlT)
		return r.m
	}
	harnessPicker := func(t *testing.T) *Model {
		_, m := switchModel(t)
		command(t, m, "/harness")
		return m
	}
	modelPicker := func(t *testing.T) *Model {
		_, m := codexModel(t)
		command(t, m, "/model")
		return m
	}
	resume := func(t *testing.T) *Model {
		_, m := paletteModel(t, harness.Claude, nil)
		m.o.Search, m.o.Scopes = newScripted(canned()).search, scopesIn
		typeText(t, m, "/resume")
		_, cmd := m.Update(keyEnter)
		runPick(t, m, cmd)
		if m.resume == nil {
			t.Fatal("the picker is not open")
		}
		return m
	}
	question := request(harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "q", Text: "Where?", Options: options}}})
	var nine []harness.Option
	for i := range 9 {
		nine = append(nine, harness.Option{Label: "option " + itoa(i+1)})
	}
	ninefold := request(harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "q", Text: "Which?", Options: nine}}})
	second := func(t *testing.T) *Model {
		m := request(harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
			{ID: "q", Text: "Where?", Options: options}, {ID: "r", Text: "And then?", Options: options}}})(t)
		press(t, m, keyEnter)
		if m.card == nil || m.card.qi != 1 {
			t.Fatal("enter did not go on to the second question")
		}
		return m
	}
	multi := request(harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "q", Text: "Where?", Options: options, Multi: true}}})
	return map[string]keyMode{
		"modes": {setup: normal,
			setupFor: map[string]func(t *testing.T) *Model{"esc": insert, "k": normalEmpty, "ctrl+c": busy, "ctrl+d": empty, "f1": insert}},
		"insert": {setup: insert, pre: map[string][]string{"end": {"home"}, "alt+d": {"home"}, "/": {"ctrl+u"}, "down": {"up"}},
			setupFor: map[string]func(t *testing.T) *Model{"up": empty, "down": empty}},
		"normal": {setup: normal, pre: map[string][]string{
			"l": {"0"}, "j": {"k"}, "w": {"0"}, "e": {"0"}, "W": {"0"}, "E": {"0"}, "$": {"0"}, "G": {"g", "g"},
			"p": {"x"}, "P": {"x"}, "u": {"x"}, "ctrl+r": {"x", "u"}, "3": {"0"},
		}},
		"transcript": {setup: transcript, pre: map[string][]string{
			"ctrl+d": {"g", "g"}, "ctrl+f": {"g", "g"}, "pgdown": {"g", "g"}, "G": {"g", "g"},
			"}": {"{", "{"}, "]": {"[", "["}, "enter": {"["}, "l": {"["}, "o": {"["}, "space": {"["}, "e": {"["},
		}},
		"folds": {setup: folds, pre: map[string][]string{"zc": {"z", "o"}, "zM": {"z", "R"}}},
		"search": {setup: searching,
			setupFor: map[string]func(t *testing.T) *Model{"n": confirmed, "N": confirmed, "/": confirmed}},
		"agents": {setup: agentList, pre: map[string][]string{"k": {"j"}, "g": {"j"}},
			setupFor: map[string]func(t *testing.T) *Model{"left": agentView, "right": agentView}},
		"questions": {setup: question, pre: map[string][]string{"h": {"j"}, "k": {"j"}},
			setupFor: map[string]func(t *testing.T) *Model{"space": multi, "[": second, "shift+tab": second,
				"1": ninefold, "2": ninefold, "3": ninefold, "4": ninefold, "5": ninefold, "6": ninefold, "7": ninefold, "8": ninefold, "9": ninefold}},
		"pickers": {setup: harnessPicker, pre: map[string][]string{"k": {"j"}, "up": {"down"}, "ctrl+p": {"ctrl+n"}, "h": {"l"}},
			setupFor: map[string]func(t *testing.T) *Model{"h": modelPicker, "l": modelPicker, "ctrl+n": resume, "ctrl+p": resume, "tab": resume, "ctrl+x": resume, "alt+x": resume, "ctrl+o": resume}},
		"commands": {setup: palette, setupFor: map[string]func(t *testing.T) *Model{"tab": completing}},
	}
}

// TestEveryListedKeyActsWhereItIsListed walks every group of the list of
// every key: in the place the group acts, each key it names does
// something, a call or a change of the screen, the mode or the register,
// so the list names no key that is not handled there. A key bound to
// nothing there does nothing, which the walk checks too, so that it
// cannot pass for everything.
func TestEveryListedKeyActsWhereItIsListed(t *testing.T) {
	modes := keyModes()
	for _, g := range keyGroups {
		if _, ok := modes[g]; !ok {
			t.Errorf("the group %s has no place in the walk", g)
		}
	}
	for group, mode := range modes {
		t.Run(group, func(t *testing.T) {
			{
				m := mode.setup(t)
				before := keyState(m)
				_, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl})
				if cmd != nil || keyState(m) != before {
					t.Fatalf("ctrl+y, bound to nothing, did something in this place")
				}
			}
			for _, h := range ui.AIHints("keys-" + group) {
				for _, seq := range listKeys(h[0]) {
					setup := mode.setup
					if f, ok := mode.setupFor[seq[0]]; ok {
						setup = f
					}
					m := setup(t)
					pre, ok := mode.pre[strings.Join(seq, "")]
					if !ok {
						pre = mode.pre[seq[0]]
					}
					pressKeys(t, m, pre...)
					pressKeys(t, m, seq[:len(seq)-1]...)
					before := keyState(m)
					_, cmd := m.Update(keyMsg(t, seq[len(seq)-1]))
					if cmd == nil && keyState(m) == before {
						t.Errorf("%s (%s %s) did nothing; the screen:\n%s", strings.Join(seq, " "), h[0], h[1], screenText(m))
					}
				}
			}
		})
	}
}

func TestTheListOfEveryKeyNamesEachKeyOnceInItsGroup(t *testing.T) {
	for _, b := range keyBlocks() {
		inBlock := map[string]bool{}
		for _, l := range b {
			if l.kind != keyLineKey {
				continue
			}
			for _, seq := range listKeys(l.key) {
				k := strings.Join(seq, " ")
				if inBlock[k] {
					t.Errorf("%s is listed twice in the group %q", k, b[0].label)
				}
				inBlock[k] = true
			}
		}
	}
}

func TestAPasteOverTheListOfKeysEditsNothingUnderIt(t *testing.T) {
	_, m := paletteModel(t, harness.Claude, nil)
	m.o.Search, m.o.Scopes = newScripted(canned()).search, scopesIn
	typeText(t, m, "/resume")
	_, cmd := m.Update(keyEnter)
	runPick(t, m, cmd)
	if m.resume == nil {
		t.Fatal("the picker is not open")
	}
	press(t, m, keyF1)
	if m.help == nil {
		t.Fatal("f1 did not open the list of every key over /resume")
	}
	_, cmd = m.Update(tea.PasteMsg{Content: "parser"})
	if got := m.resume.query.Text(); got != "" || cmd != nil {
		t.Fatalf("a paste over the list of every key edited the query of /resume under it: %q", got)
	}
	press(t, m, keyF1)
	m.Update(tea.PasteMsg{Content: "parser"})
	if got := m.resume.query.Text(); got != "parser" {
		t.Fatalf("a paste into /resume gave the query %q", got)
	}
}

func TestEscInTheAnswerFieldOfAChildsCardGoesToItsChoicesFirst(t *testing.T) {
	r := newAttachRig(t)
	cm := showSecondChild(t, r)
	kid := r.kids[someChildren[1].ID].Conversation
	kid.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	kid.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "x", Text: "Which branch?", Other: true, Options: []harness.Option{{Label: "main"}}},
	}}})
	feedChild(r.m)
	if cm.card == nil {
		t.Fatal("the child's card is not shown")
	}
	press(t, r.m, keyDown)
	typeText(t, r.m, "feature")
	if !cm.card.onField() || cm.card.other.Text() != "feature" {
		t.Fatalf("the answer typed is %q, on the field %v", cm.card.other.Text(), cm.card.onField())
	}
	press(t, r.m, keyEsc)
	if r.m.child == nil || cm.card == nil || cm.card.onField() || cm.card.other.Text() != "feature" {
		t.Fatalf("the first esc: the child shown %v, the card %v", r.m.child != nil, cm.card != nil)
	}
	press(t, r.m, keyEsc)
	if r.m.child != nil || len(convCalls(kid, "Interrupt")) != 0 {
		t.Fatal("the second esc did not go back, or interrupted the child")
	}
}
