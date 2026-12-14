package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
)

// searchCall is one call of a scripted Search.
type searchCall struct {
	query string
	scope index.ScopeKind
	ctx   context.Context
}

// scripted is a Search that answers each scope with canned results and
// records its calls. A test that sets hold gets each call's answer only
// once it sends on the channel the call put in held.
type scripted struct {
	mu    sync.Mutex
	calls []searchCall
	by    map[index.ScopeKind]index.Results
	hold  bool
	held  chan chan struct{}
}

func newScripted(by map[index.ScopeKind]index.Results) *scripted {
	return &scripted{by: by, held: make(chan chan struct{}, 16)}
}

func (s *scripted) search(ctx context.Context, query string, scope index.ScopeKind, cursor string, archived bool) (index.Results, error) {
	s.mu.Lock()
	s.calls = append(s.calls, searchCall{query: query, scope: scope, ctx: ctx})
	hold := s.hold
	res := s.by[scope]
	s.mu.Unlock()
	if hold {
		release := make(chan struct{})
		s.held <- release
		<-release
	}
	// The canned results of a query keep only the titles that hold it.
	if query != "" {
		var keep []index.Result
		for _, r := range res.Items {
			if strings.Contains(strings.ToLower(r.Title), strings.ToLower(query)) {
				keep = append(keep, r)
			}
		}
		res.Items = keep
	}
	return res, nil
}

func (s *scripted) called() []searchCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// newPick returns the model of Pick at w by h in the palette tier with
// UTF-8 glyphs, its debounce none, its first search not started yet.
func newPick(t *testing.T, o PickOptions, w, h int, clk *clock) *pickModel {
	t.Helper()
	if clk == nil {
		clk = newClock()
	}
	o.Now = clk.now
	m := newPickModel(context.Background(), o, ui.ThemeOptions{UTF8: true}, ui.Theme{})
	m.picker.debounce = 0
	t.Cleanup(m.close)
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return m
}

// runPick runs the command an update of the picker returned, and hands
// the ends of its debounces and the answers of its searches back, until
// none is left.
func runPick(t *testing.T, m tea.Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			runPick(t, m, c)
		}
	case pickDueMsg, pickResultsMsg:
		_, next := m.Update(msg)
		runPick(t, m, next)
	}
}

// pickKey presses k in the picker and runs what it starts.
func pickKey(t *testing.T, m tea.Model, k tea.KeyPressMsg) tea.Cmd {
	t.Helper()
	_, cmd := m.Update(k)
	return cmd
}

// pickType types s into the picker, running each search it starts.
func pickType(t *testing.T, m tea.Model, s string) {
	t.Helper()
	for _, r := range s {
		runPick(t, m, pickKey(t, m, tea.KeyPressMsg{Code: r, Text: string(r)}))
	}
}

var (
	keyTab      = tea.KeyPressMsg{Code: tea.KeyTab}
	keyShiftTab = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
)

// pickScreen returns the rows of the picker's frame without styles.
func pickScreen(m *pickModel) string {
	m.render()
	var rows []string
	for _, l := range m.canvas.Lines() {
		rows = append(rows, golden.PlainRow(l))
	}
	return strings.Join(rows, "\n")
}

// assertPickScreen compares the Runs form of the picker's frame with
// testdata/<name>.golden, as assertScreen does for a view.
func assertPickScreen(t *testing.T, name string, m *pickModel) {
	t.Helper()
	m.render()
	got := golden.Screen{Cols: m.w, Rows: m.h, Lines: m.canvas.Lines()}.Runs()
	path := filepath.Join("testdata", name+".golden")
	if golden.Updating() {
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

// home is the home directory of the canned results.
const home = "/Users/dev"

// canned are the results of each scope of the goldens, newest first, as
// the index gives them, relative to the clock of newClock.
func canned() map[index.ScopeKind]index.Results {
	now := newClock().now()
	ref := func(src index.Source, id string) index.Ref { return index.Ref{Source: src, ID: id} }
	both := []harness.Name{harness.Claude, harness.Codex}
	claude, codex := []harness.Name{harness.Claude}, []harness.Name{harness.Codex}
	worktree := []index.Result{
		{Ref: ref(index.SourceDevtools, "0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"), Harnesses: both, Title: "Fix the lexer for tabs in the config format",
			Worktree: "devtools/feature-ai", Updated: now.Add(-3 * time.Minute), Live: true, Status: "working"},
		{Ref: ref(index.SourceClaude, "6f2c1e0a-9b8d-4c7e-a1f2-3b4c5d6e7f80"), Harnesses: claude, Title: "Write the README section on devtools ai resume",
			Worktree: "devtools/feature-ai", Updated: now.Add(-2 * time.Hour)},
		{Ref: ref(index.SourceCodex, "019a7c2e-4b1d-7f00-9e3a-2c5d8b6f1a90"), Harnesses: codex, Title: "Why does the parser\x1b[2J test fail on CI?",
			Worktree: "devtools/feature-ai", Updated: now.Add(-26 * time.Hour)},
		{Ref: ref(index.SourceDevtools, "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f"), Harnesses: codex,
			Worktree: "devtools/feature-ai", Updated: now.Add(-9 * 24 * time.Hour)},
		{Ref: ref(index.SourceClaude, "7a8b9c0d-1e2f-4a3b-8c4d-5e6f7a8b9c0d"), Harnesses: claude,
			Title:    "Plan the migration of the canvas from internal/client/screen to internal/screen, with every import rule that names it",
			Worktree: "devtools/feature-ai", Updated: now.Add(-70 * 24 * time.Hour)},
	}
	all := []index.Result{
		worktree[0],
		{Ref: ref(index.SourceCodex, "019a7c2e-0000-7f00-9e3a-2c5d8b6f1a91"), Harnesses: codex, Title: "Port the lexer to the new token type",
			Worktree: "parser/main", Updated: now.Add(-40 * time.Minute)},
		{Ref: ref(index.SourceClaude, "8b9c0d1e-2f3a-4b4c-9d5e-6f7a8b9c0d1e"), Harnesses: claude, Title: "Notes on lexer state machines",
			Cwd: home + "/notes/lexers", Updated: now.Add(-5 * time.Hour)},
		{Ref: ref(index.SourceClaude, "9c0d1e2f-3a4b-4c5d-8e6f-7a8b9c0d1e2f"), Harnesses: claude, Title: "Try a lexer generator",
			Cwd: "/tmp/scratch", Updated: now.Add(-3 * 24 * time.Hour)},
	}
	return map[index.ScopeKind]index.Results{
		index.ScopeWorktree: {Items: worktree},
		index.ScopeProject:  {Items: worktree},
		index.ScopeAll: {Items: all, Notices: []index.Notice{
			{Source: index.SourceCodex, Kind: index.NoticeCut, Detail: "more than 500 threads in one directory"},
		}},
	}
}

// scopesIn are the scopes inside a worktree.
var scopesIn = []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll}

func TestTheScreenOfThePickerInTheWorktreeScope(t *testing.T) {
	for _, size := range sizes {
		t.Run(sizeName(size), func(t *testing.T) {
			s := newScripted(canned())
			m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree, Home: home}, size[0], size[1], nil)
			runPick(t, m, m.picker.start())
			runPick(t, m, pickKey(t, m, keyDown))
			assertPickScreen(t, "picker-worktree-"+sizeName(size), m)
		})
	}
}

func TestTheScreenOfThePickerInTheAllScopeWithAQuery(t *testing.T) {
	s := newScripted(canned())
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree, Home: home}, 160, 48, nil)
	runPick(t, m, m.picker.start())
	pickType(t, m, "lexer")
	runPick(t, m, pickKey(t, m, keyShiftTab))
	assertPickScreen(t, "picker-all-160x48", m)
}

func TestTabCyclesTheScopesAndKeepsTheQuery(t *testing.T) {
	s := newScripted(canned())
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, 80, 24, nil)
	runPick(t, m, m.picker.start())
	pickType(t, m, "lex")
	for _, k := range []tea.KeyPressMsg{keyTab, keyTab, keyTab, keyShiftTab} {
		runPick(t, m, pickKey(t, m, k))
	}
	var got []string
	for _, c := range s.called() {
		got = append(got, string(c.scope)+":"+c.query)
	}
	want := []string{"worktree:", "worktree:l", "worktree:le", "worktree:lex", "project:lex", "all:lex", "worktree:lex", "all:lex"}
	if !slices.Equal(got, want) {
		t.Fatalf("the searches were %q, want %q", got, want)
	}
	if m.picker.query.Text() != "lex" || m.picker.current() != index.ScopeAll {
		t.Fatalf("after the tabs the query is %q in %s", m.picker.query.Text(), m.picker.current())
	}
	// The bar shows every scope, the query stays in its field.
	screen := pickScreen(m)
	if !strings.Contains(screen, "lex") || !strings.Contains(screen, "worktree  project  all") {
		t.Fatalf("the picker shows:\n%s", screen)
	}
}

func TestTheDirectoryScopeAppearsOnlyOutsideAProject(t *testing.T) {
	for _, c := range []struct {
		inWorktree, inProject bool
		want                  []index.ScopeKind
	}{
		{true, true, []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll}},
		{false, true, []index.ScopeKind{index.ScopeProject, index.ScopeAll}},
		{false, false, []index.ScopeKind{index.ScopeDirectory, index.ScopeAll}},
	} {
		scopes, def := PickScopes(c.inWorktree, c.inProject, false)
		if !slices.Equal(scopes, c.want) || def != c.want[0] {
			t.Errorf("PickScopes(%v, %v) = %q, %q; want %q, %q", c.inWorktree, c.inProject, scopes, def, c.want, c.want[0])
		}
		s := newScripted(nil)
		m := newPick(t, PickOptions{Search: s.search, Scopes: scopes, Default: def}, 80, 24, nil)
		runPick(t, m, m.picker.start())
		bar := strings.SplitN(pickScreen(m), "\n", 3)[1]
		if strings.Contains(bar, "directory") != !c.inProject {
			t.Errorf("inside a project %v, the scope bar is %q", c.inProject, bar)
		}
		if calls := s.called(); len(calls) != 1 || calls[0].scope != def {
			t.Errorf("the first search was %+v, want one in %s", calls, def)
		}
	}
}

func TestThePickerCyclesToTheMachinesScopeOnlyWithMachinesConfigured(t *testing.T) {
	for _, c := range []struct {
		inWorktree, inProject bool
		want                  []index.ScopeKind
	}{
		{true, true, []index.ScopeKind{index.ScopeWorktree, index.ScopeProject, index.ScopeAll, index.ScopeMachines}},
		{false, true, []index.ScopeKind{index.ScopeProject, index.ScopeAll, index.ScopeMachines}},
		{false, false, []index.ScopeKind{index.ScopeDirectory, index.ScopeAll, index.ScopeMachines}},
	} {
		scopes, def := PickScopes(c.inWorktree, c.inProject, true)
		if !slices.Equal(scopes, c.want) || def != c.want[0] {
			t.Errorf("PickScopes(%v, %v, true) = %q, %q; want %q, %q", c.inWorktree, c.inProject, scopes, def, c.want, c.want[0])
		}
		// Without machine lines the machines scope is never there.
		if scopes, _ := PickScopes(c.inWorktree, c.inProject, false); slices.Contains(scopes, index.ScopeMachines) {
			t.Errorf("PickScopes(%v, %v, false) = %q, with the machines scope", c.inWorktree, c.inProject, scopes)
		}
	}

	// Tab comes to machines after all, keeps the query, and wraps.
	scopes, def := PickScopes(true, true, true)
	s := newScripted(canned())
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopes, Default: def}, 160, 48, nil)
	runPick(t, m, m.picker.start())
	pickType(t, m, "lex")
	for _, k := range []tea.KeyPressMsg{keyTab, keyTab, keyTab, keyTab, keyShiftTab} {
		runPick(t, m, pickKey(t, m, k))
	}
	var got []string
	for _, c := range s.called()[4:] {
		got = append(got, string(c.scope)+":"+c.query)
	}
	if want := []string{"project:lex", "all:lex", "machines:lex", "worktree:lex", "machines:lex"}; !slices.Equal(got, want) {
		t.Fatalf("the searches were %q, want %q", got, want)
	}
	if m.picker.current() != index.ScopeMachines || m.picker.query.Text() != "lex" {
		t.Fatalf("after the tabs the query is %q in %s", m.picker.query.Text(), m.picker.current())
	}
	if screen := pickScreen(m); !strings.Contains(screen, "worktree  project  all  machines") {
		t.Fatalf("the scope bar does not end with machines:\n%s", screen)
	}

	// Without machine lines tab goes from all back to the worktree.
	scopes, def = PickScopes(true, true, false)
	s = newScripted(canned())
	m = newPick(t, PickOptions{Search: s.search, Scopes: scopes, Default: def}, 160, 48, nil)
	runPick(t, m, m.picker.start())
	for range 3 {
		runPick(t, m, pickKey(t, m, keyTab))
	}
	for _, c := range s.called() {
		if c.scope == index.ScopeMachines {
			t.Fatalf("a picker without machines searched the machines scope: %+v", s.called())
		}
	}
	if m.picker.current() != index.ScopeWorktree || strings.Contains(pickScreen(m), "machines") {
		t.Fatalf("three tabs without machines end in %s:\n%s", m.picker.current(), pickScreen(m))
	}
}

// acrossMachines are the results of the machines scope: those of this
// machine, of the macmini and of the macbook, newest first, as the
// cli merges them, with the notices of a machine that was skipped and of
// a source of another machine.
func acrossMachines() map[index.ScopeKind]index.Results {
	now := newClock().now()
	all := canned()[index.ScopeAll]
	claude := []harness.Name{harness.Claude}
	items := []index.Result{
		all.Items[0],
		{Ref: index.Ref{Source: index.SourceClaude, ID: "2d3e4f5a-6b7c-4d8e-9f0a-1b2c3d4e5f6a"}, Harnesses: claude, Title: "Tune the lexer on the mini",
			Cwd: "/Users/other/dev/parser/main", Updated: now.Add(-10 * time.Minute), Machine: "macmini", Remote: true},
		all.Items[1],
		{Ref: index.Ref{Source: index.SourceDevtools, ID: "3e4f5a6b-7c8d-4e9f-8a1b-2c3d4e5f6a7b"}, Harnesses: claude, Title: "Lexer benchmarks",
			Worktree: "parser/bench", Updated: now.Add(-3 * time.Hour), Machine: "a-machine-with-a-very-long-name", Remote: true},
		all.Items[2],
	}
	return map[index.ScopeKind]index.Results{index.ScopeMachines: {Items: items, Notices: []index.Notice{
		{Machine: "macbook", Kind: index.NoticeSkipped, Reason: "no-server", Detail: "no server"},
		{Machine: "macmini", Source: index.SourceCodex, Kind: index.NoticeSkipped},
	}}}
}

func TestARowOfAnotherMachineShowsItsMachine(t *testing.T) {
	scopes, _ := PickScopes(true, true, true)
	for _, size := range sizes {
		t.Run(sizeName(size), func(t *testing.T) {
			s := newScripted(acrossMachines())
			m := newPick(t, PickOptions{Search: s.search, Scopes: scopes, Default: index.ScopeMachines, Home: home}, size[0], size[1], nil)
			runPick(t, m, m.picker.start())
			screen := pickScreen(m)
			rows := strings.Split(screen, "\n")
			for _, c := range []struct{ title, machine string }{
				// A name past pickMachineW is cut.
				{"Tune the lexer", "macmini"}, {"Lexer bench", "a-machine-with-…"},
			} {
				i := slices.IndexFunc(rows, func(r string) bool { return strings.Contains(r, c.title) })
				if i < 0 || !strings.Contains(rows[i], c.machine+" "+c.title) {
					t.Errorf("the row of %q does not name %s before it:\n%s", c.title, c.machine, screen)
				}
			}
			if i := slices.IndexFunc(rows, func(r string) bool { return strings.Contains(r, "Fix the lexer") }); i < 0 || strings.Contains(rows[i], "macmini") {
				t.Errorf("a row of this machine names a machine:\n%s", screen)
			}
			// The first notice is the machine that was skipped.
			if want := ui.AI("machine-skipped", "macbook", "no-server", "no server"); !strings.Contains(screen, want[:min(len(want), size[0]/2)]) {
				t.Errorf("the status line does not say %q:\n%s", want, screen)
			}
			assertPickScreen(t, "picker-machines-"+sizeName(size), m)
		})
	}
}

func TestPickingARowOfAnotherMachineResumesNothingAndSaysWhere(t *testing.T) {
	scopes, _ := PickScopes(true, true, true)
	devtoolsWords := ui.AI("remote-pick-run", "3e4f5a6b-7c8d-4e9f-8a1b-2c3d4e5f6a7b")
	claudeWords := ui.AI("remote-pick-on", "macmini")

	// Pick: enter on a row of another machine keeps the picker open and
	// says where in its status line; a row of this machine is picked.
	s := newScripted(acrossMachines())
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopes, Default: index.ScopeMachines}, 160, 48, nil)
	runPick(t, m, m.picker.start())
	runPick(t, m, pickKey(t, m, keyDown))
	if _, cmd := m.Update(keyEnter); cmd != nil || m.picked != nil || m.quitting {
		t.Fatalf("enter on a session of the macmini picked %+v", m.picked)
	}
	if screen := pickScreen(m); !strings.Contains(screen, claudeWords) {
		t.Fatalf("the picker does not say %q:\n%s", claudeWords, screen)
	}
	// A click too, on the devtools conversation of the other machine.
	if _, out := m.picker.click(keyResumeRow + "3"); out != pickChosen {
		t.Fatal("a click on a row of another machine did not choose it")
	}
	m.outcome(nil, pickChosen)
	if m.picked != nil || m.quitting || !strings.Contains(pickScreen(m), devtoolsWords) {
		t.Fatalf("a click on a conversation of another machine picked %+v:\n%s", m.picked, pickScreen(m))
	}
	// The next search says what it found again.
	runPick(t, m, pickKey(t, m, keyTab))
	runPick(t, m, pickKey(t, m, keyShiftTab))
	if screen := pickScreen(m); strings.Contains(screen, devtoolsWords) || !strings.Contains(screen, ui.AI("found", "5")) {
		t.Fatalf("after a new search the picker shows:\n%s", screen)
	}
	runPick(t, m, pickKey(t, m, keyUp))
	if _, cmd := m.Update(keyEnter); cmd == nil || m.picked == nil || m.picked.Remote || !strings.Contains(m.picked.Title, "Fix the lexer") {
		t.Fatalf("enter on a row of this machine picked %+v", m.picked)
	}

	// /resume: the view stays, its picker too, and a toast says where.
	c := aitest.NewConversation(fakeState(harness.Claude))
	v := newModel(t, c, 160, 48, nil)
	v.o.Search, v.o.Scopes, v.o.DefaultScope = newScripted(acrossMachines()).search, scopes, index.ScopeMachines
	typeText(t, v, "/resume")
	_, cmd := v.Update(keyEnter)
	runPick(t, v, cmd)
	if v.resume == nil || len(v.resume.res.Items) != 5 {
		t.Fatal("/resume did not open the picker with the results of the machines")
	}
	press(t, v, keyDown)
	press(t, v, keyEnter)
	if v.resume == nil || v.picked != nil || v.quitting || !strings.Contains(screenText(v), claudeWords) {
		t.Fatalf("enter on a session of the macmini in /resume picked %+v, shows:\n%s", v.picked, screenText(v))
	}
	if sent := convCalls(c, "Send"); len(sent) != 0 {
		t.Fatalf("the pick was sent to the harness: %+v", sent)
	}
}

func TestEveryMachineSkippedIsNamedWithItsReason(t *testing.T) {
	scopes, _ := PickScopes(true, true, true)
	twoSkipped := func() map[index.ScopeKind]index.Results {
		by := acrossMachines()
		res := by[index.ScopeMachines]
		res.Notices = append([]index.Notice{{Machine: "macstudio", Kind: index.NoticeSkipped, Reason: "login"}}, res.Notices...)
		by[index.ScopeMachines] = res
		return by
	}
	login := ui.AI("machine-skipped", "macstudio", "login", "")
	noServer := ui.AI("machine-skipped", "macbook", "no-server", "no server")
	codex := noticeWords(index.Notice{Machine: "macmini", Source: index.SourceCodex, Kind: index.NoticeSkipped})
	for _, size := range sizes {
		t.Run(sizeName(size), func(t *testing.T) {
			m := newPick(t, PickOptions{Search: newScripted(twoSkipped()).search, Scopes: scopes, Default: index.ScopeMachines}, size[0], size[1], nil)
			runPick(t, m, m.picker.start())
			screen := pickScreen(m)
			for _, want := range []string{login, noServer, codex, ui.AI("found", "5"), "Notes on lexer state machines"} {
				if !strings.Contains(screen, want) {
					t.Errorf("the picker does not say %q:\n%s", want, screen)
				}
			}
		})
	}

	// A page after the first, which asks every machine again, adds no
	// notice twice.
	m := newPick(t, PickOptions{Search: newScripted(twoSkipped()).search, Scopes: scopes, Default: index.ScopeMachines}, 80, 24, nil)
	runPick(t, m, m.picker.start())
	page := twoSkipped()[index.ScopeMachines]
	page.Items = nil
	m.picker.results(pickResultsMsg{p: m.picker, gen: m.picker.gen, more: true, res: page})
	if n := len(m.picker.res.Notices); n != 3 || strings.Count(pickScreen(m), "macstudio skipped") != 1 {
		t.Errorf("after a second page the picker holds %d notices:\n%s", n, pickScreen(m))
	}

	// A window too short for every notice says how many it leaves out,
	// and the highlighted result stays in sight as the footer grows.
	m = newPick(t, PickOptions{Search: newScripted(twoSkipped()).search, Scopes: scopes, Default: index.ScopeMachines}, 80, 11, nil)
	runPick(t, m, m.picker.start())
	for range 4 {
		runPick(t, m, pickKey(t, m, keyDown))
	}
	screen := pickScreen(m)
	if !strings.Contains(screen, ui.AI("more-notices", "3")) || !strings.Contains(screen, "Notes on lexer state machines") {
		t.Errorf("an 80x11 picker on its last result shows:\n%s", screen)
	}
	if got, want := m.picker.rowsFit(m.w, m.h), 11-2-1-maxFootLines(11); got != want || len(m.picker.footer(m.w-4, m.h)) != maxFootLines(11) {
		t.Errorf("an 80x11 picker fits %d rows and %d footer lines, want %d and %d", got, len(m.picker.footer(m.w-4, m.h)), want, maxFootLines(11))
	}
}

func TestTheWhereOfAPickOfAnotherMachineIsReadWholeInANarrowPicker(t *testing.T) {
	scopes, _ := PickScopes(true, true, true)
	const machine, id = "a-machine-with-a-very-long-name", "3e4f5a6b-7c8d-4e9f-8a1b-2c3d4e5f6a7b"
	for _, w := range []int{80, 60, 40} {
		m := newPick(t, PickOptions{Search: newScripted(acrossMachines()).search, Scopes: scopes, Default: index.ScopeMachines}, w, 24, nil)
		runPick(t, m, m.picker.start())
		if _, out := m.picker.click(keyResumeRow + "3"); out != pickChosen {
			t.Fatal("a click on a row of another machine did not choose it")
		}
		m.outcome(nil, pickChosen)
		screen := pickScreen(m)
		// From 60 columns each part is a line; below, the machine's name
		// and the id are each still on one line.
		wants := []string{machine, id}
		if w >= 60 {
			wants = []string{ui.AI("remote-pick-on", machine), ui.AI("remote-pick-run", id)}
		}
		for _, want := range wants {
			if !strings.Contains(screen, want) {
				t.Errorf("a %d-column picker does not show %q whole:\n%s", w, want, screen)
			}
		}
	}
}

func TestTypingSearchesAndAStaleSearchIsDropped(t *testing.T) {
	s := newScripted(canned())
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, 80, 24, nil)
	runPick(t, m, m.picker.start())
	if n := len(m.picker.res.Items); n != 5 {
		t.Fatalf("the first search shows %d results", n)
	}
	s.mu.Lock()
	s.hold = true
	s.mu.Unlock()

	// A key starts a debounce; its end starts a search, which waits.
	due := pickKey(t, m, tea.KeyPressMsg{Code: 'p', Text: "p"})
	first := due().(pickDueMsg)
	_, search := m.Update(first)
	answers := make(chan tea.Msg, 2)
	go func() { answers <- search() }()
	release1 := <-s.held
	if !m.picker.searching() || !strings.Contains(pickScreen(m), ui.AI("searching")) {
		t.Fatal("the picker does not say that it searches")
	}

	// The next key cancels it; a debounce that ends late is no search.
	due2 := pickKey(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
	calls := s.called()
	if err := calls[len(calls)-1].ctx.Err(); err == nil {
		t.Fatal("the search of p was not canceled by the next key")
	}
	if _, cmd := m.Update(first); cmd != nil {
		t.Fatal("the end of an earlier debounce started a search")
	}
	_, search2 := m.Update(due2().(pickDueMsg))
	go func() { answers <- search2() }()
	release2 := <-s.held
	close(release2)
	second := <-answers
	if _, cmd := m.Update(second); cmd != nil || m.picker.searching() {
		t.Fatal("the answer of pa was not taken")
	}
	got := m.picker.res.Items
	if len(got) != 1 || !strings.Contains(got[0].Title, "parser") {
		t.Fatalf("pa shows %+v", got)
	}

	// The search of p answers last, and is dropped.
	close(release1)
	m.Update(<-answers)
	if len(m.picker.res.Items) != 1 || m.picker.query.Text() != "pa" {
		t.Fatalf("the stale answer replaced the results: %d of them for %q", len(m.picker.res.Items), m.picker.query.Text())
	}
	if calls := s.called(); len(calls) != 3 || calls[1].query != "p" || calls[2].query != "pa" {
		t.Fatalf("the searches were %+v", calls)
	}
}

// pickRun runs Pick in the background on in and out at 80x24 and
// returns how it ended once it did.
func pickRun(t *testing.T, o PickOptions, in io.Reader, out io.Writer) <-chan Result {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	o.In, o.Out, o.Env, o.Width, o.Height = in, out, []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, 80, 24
	done := make(chan Result, 1)
	go func() {
		res, err := Pick(ctx, o)
		if err != nil {
			t.Errorf("Pick: %v", err)
		}
		done <- res
	}()
	return done
}

// ended waits up to ten seconds for a Result.
func ended(t *testing.T, done <-chan Result) Result {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("the picker did not end within 10s")
	}
	return Result{}
}

func TestEnterPicksAndEscCancels(t *testing.T) {
	// enter with nothing listed yet picks nothing.
	s := newScripted(nil)
	m := newPick(t, PickOptions{Search: s.search}, 80, 24, nil)
	if cmd := pickKey(t, m, keyEnter); cmd != nil || m.picked != nil {
		t.Fatal("enter before any result ended the picker")
	}

	// enter picks the highlighted result.
	s = newScripted(canned())
	in, typing := io.Pipe()
	defer typing.Close()
	out := &lockedBuffer{}
	done := pickRun(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, in, out)
	waitOutput(t, out, 0, "README section")
	if _, err := io.WriteString(typing, "\x1b[B\r"); err != nil { // down, enter
		t.Fatal(err)
	}
	res := ended(t, done)
	if res.Picked == nil || res.Picked.Ref.Source != index.SourceClaude || !strings.Contains(res.Picked.Title, "README") {
		t.Fatalf("enter picked %+v", res.Picked)
	}

	// esc cancels: no pick, no error.
	in, typing = io.Pipe()
	defer typing.Close()
	out = &lockedBuffer{}
	done = pickRun(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, in, out)
	waitOutput(t, out, 0, "README section")
	if _, err := io.WriteString(typing, "\x1b"); err != nil {
		t.Fatal(err)
	}
	if res := ended(t, done); res.Picked != nil || res.Gone {
		t.Fatalf("esc ended the picker with %+v", res)
	}

	// A Pick without a Search is refused.
	if _, err := Pick(context.Background(), PickOptions{}); err != ErrNoSearch {
		t.Fatalf("a Pick without a Search = %v", err)
	}
}

func TestSlashResumeEndsTheViewWithThePick(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	s := newScripted(canned())
	in, typing := io.Pipe()
	defer typing.Close()
	out := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Result, 1)
	go func() {
		res, err := Run(ctx, Options{Conv: c, In: in, Out: out, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Width: 80, Height: 24,
			Search: s.search, Scopes: scopesIn, DefaultScope: index.ScopeProject})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- res
	}()
	if _, err := io.WriteString(typing, "/resume\r"); err != nil {
		t.Fatal(err)
	}
	from := waitOutput(t, out, 0, ui.AI("resume-title"))
	waitOutput(t, out, from, "Fix the lexer")
	if _, err := io.WriteString(typing, "\r"); err != nil {
		t.Fatal(err)
	}
	var res Result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the view did not end within 10s of the pick")
	}
	if res.Picked == nil || res.Picked.Ref.ID != "0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b" || res.Ended || res.Gone {
		t.Fatalf("the view ended with %+v, picked %+v", res, res.Picked)
	}
	if calls := s.called(); len(calls) == 0 || calls[0].scope != index.ScopeProject {
		t.Fatalf("the picker searched %+v, want first the project scope", calls)
	}
	if sent := convCalls(c, "Send"); len(sent) != 0 {
		t.Fatalf("/resume was sent to the harness: %+v", sent)
	}
}

func TestSlashResumeWithArgumentsOrWithoutASearchIsANotice(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "/resume")
	press(t, m, keyEnter)
	if m.resume != nil || !strings.Contains(screenText(m), "Conversations cannot be searched") {
		t.Fatalf("/resume without a Search shows:\n%s", screenText(m))
	}
	m.o.Search, m.o.Scopes = newScripted(canned()).search, scopesIn
	typeText(t, m, "/resume now")
	press(t, m, keyEnter)
	if m.resume != nil || len(convCalls(c, "Send")) != 0 {
		t.Fatal("/resume with an argument opened the picker or was sent")
	}
	// Opened, esc closes it and leaves the view.
	typeText(t, m, "/resume")
	_, cmd := m.Update(keyEnter)
	runPick(t, m, cmd)
	if m.resume == nil || len(m.resume.res.Items) != 5 {
		t.Fatal("/resume did not open the picker with its results")
	}
	m.Update(keyEsc)
	if m.resume != nil || m.quitting || m.picked != nil {
		t.Fatal("esc did not close the picker alone")
	}
}

func TestEnterOrAClickWhileASearchRunsChoosesNothing(t *testing.T) {
	s := newScripted(canned())
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, 80, 24, nil)
	runPick(t, m, m.picker.start())
	if r, ok := m.picker.chosen(); !ok || !strings.Contains(r.Title, "Fix the lexer") {
		t.Fatalf("the first search highlights %+v", r)
	}
	// enter and enter again after typing do nothing until the results of
	// what was typed are in: the highlighted result is of the query
	// before.
	var due tea.Cmd
	for _, r := range "token" {
		due = pickKey(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	pickScreen(m)
	if cmd := pickKey(t, m, keyEnter); cmd != nil || m.picked != nil || m.quitting {
		t.Fatalf("enter before the search of token answered picked %+v", m.picked)
	}
	if _, out := m.picker.click(keyResumeRow + "0"); out != pickNone {
		t.Fatal("a click before the search of token answered chose its row")
	}
	runPick(t, m, due)
	if n := len(m.picker.res.Items); n != 0 {
		t.Fatalf("token in the worktree shows %d results", n)
	}

	// The same while the results of another scope are on their way.
	pickKey(t, m, keyTab)
	all := pickKey(t, m, keyTab)
	if cmd := pickKey(t, m, keyEnter); cmd != nil || m.picked != nil {
		t.Fatalf("enter before the search of the all scope answered picked %+v", m.picked)
	}
	runPick(t, m, all)
	if _, cmd := m.Update(keyEnter); cmd == nil || m.picked == nil || !strings.Contains(m.picked.Title, "Port the lexer") {
		t.Fatalf("enter once the all scope answered picked %+v", m.picked)
	}
}

// paged is a Search of n results of one title in one scope, answered in
// pages of index.MaxLimit with the index of the next as the cursor
// (forever when n is negative), that records its cursors.
type paged struct {
	n       int
	mu      sync.Mutex
	cursors []string
	queries []string
}

func (s *paged) search(ctx context.Context, query string, scope index.ScopeKind, cursor string, archived bool) (index.Results, error) {
	s.mu.Lock()
	s.cursors = append(s.cursors, cursor)
	s.queries = append(s.queries, string(scope)+":"+query)
	s.mu.Unlock()
	from := 0
	if cursor != "" {
		var err error
		if from, err = strconv.Atoi(cursor); err != nil {
			return index.Results{}, err
		}
	}
	var res index.Results
	for i := from; i < from+index.MaxLimit && (s.n < 0 || i < s.n); i++ {
		res.Items = append(res.Items, index.Result{
			Ref: index.Ref{Source: index.SourceClaude, ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i)}, Harnesses: []harness.Name{harness.Claude},
			Title: "Same title", Cwd: "/tmp/same", Updated: newClock().now().Add(-time.Duration(i) * time.Minute),
		})
	}
	if end := from + index.MaxLimit; s.n < 0 || end < s.n {
		res.Next = strconv.Itoa(end)
	}
	return res, nil
}

func (s *paged) seen() ([]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.cursors), slices.Clone(s.queries)
}

func TestGoingDownPastTheLastResultLoadsTheNextPage(t *testing.T) {
	s := &paged{n: 120}
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, 80, 24, nil)
	runPick(t, m, m.picker.start())
	if n := len(m.picker.res.Items); n != index.MaxLimit || !strings.Contains(pickScreen(m), ui.AI("found-next", "50")) {
		t.Fatalf("the first page shows %d results:\n%s", n, pickScreen(m))
	}
	// Down within the page loads nothing; onto its last result, the next
	// page, of the same query and scope.
	for range index.MaxLimit - 2 {
		if cmd := pickKey(t, m, keyDown); cmd != nil {
			t.Fatalf("down to result %d started a search", m.picker.sel)
		}
	}
	runPick(t, m, pickKey(t, m, keyDown))
	if n, sel := len(m.picker.res.Items), m.picker.sel; n != 100 || sel != index.MaxLimit-1 {
		t.Fatalf("after the second page %d results are shown, the highlight on %d", n, sel)
	}
	for m.picker.sel < len(m.picker.res.Items)-1 {
		runPick(t, m, pickKey(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown}))
	}
	if cmd := pickKey(t, m, keyDown); cmd != nil {
		t.Fatal("down past the last page started a search")
	}
	cursors, queries := s.seen()
	if !slices.Equal(cursors, []string{"", "50", "100"}) || slices.ContainsFunc(queries, func(q string) bool { return q != "worktree:" }) {
		t.Fatalf("the searches asked for the cursors %q with %q", cursors, queries)
	}
	if !strings.Contains(pickScreen(m), ui.AI("found", "120")) {
		t.Fatalf("all pages loaded, the picker shows:\n%s", pickScreen(m))
	}
	// The oldest, behind two pages, can be chosen.
	if _, cmd := m.Update(keyEnter); cmd == nil || m.picked == nil || m.picked.Ref.ID != "00000000-0000-4000-8000-000000000119" {
		t.Fatalf("enter on the last result picked %+v", m.picked)
	}
}

func TestAPageOnItsWayIsDroppedByAChangeAndThePagesStopAtTheirBound(t *testing.T) {
	s := &paged{n: -1}
	m := newPick(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, 80, 24, nil)
	runPick(t, m, m.picker.start())
	m.picker.sel = index.MaxLimit - 2
	page := pickKey(t, m, keyDown)
	if page == nil || !strings.Contains(pickScreen(m), ui.AI("loading-more")) {
		t.Fatalf("down onto the last result loads nothing:\n%s", pickScreen(m))
	}
	// A key of the query cancels the page; its answer is dropped.
	due := pickKey(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if _, cmd := m.Update(page()); cmd != nil || len(m.picker.res.Items) != index.MaxLimit {
		t.Fatalf("the page asked for before x was taken: %d results", len(m.picker.res.Items))
	}
	runPick(t, m, due)

	// Pages load up to maxPickRows results, and no further.
	for range 2 * maxPickRows / index.MaxLimit {
		m.picker.sel = len(m.picker.res.Items) - 1
		runPick(t, m, pickKey(t, m, keyDown))
	}
	if n := len(m.picker.res.Items); n != maxPickRows || !strings.Contains(pickScreen(m), ui.AI("found-more", strconv.Itoa(maxPickRows))) {
		t.Fatalf("the picker holds %d results, at most %d:\n%s", n, maxPickRows, pickScreen(m))
	}
	cursors, queries := s.seen()
	if len(cursors) != 2+maxPickRows/index.MaxLimit || queries[len(queries)-1] != "worktree:x" {
		t.Fatalf("the searches asked for the cursors %q with %q", cursors, queries)
	}
}

// lingering is a Search that answers only when its ctx ends, and then
// only after a cleanup of linger, as a search of the index ends and reaps
// its `codex app-server`; cleaned is set once the cleanup is over.
type lingering struct {
	linger  time.Duration
	started chan struct{}
	cleaned atomic.Bool
}

func (s *lingering) search(ctx context.Context, query string, scope index.ScopeKind, cursor string, archived bool) (index.Results, error) {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	time.Sleep(s.linger)
	s.cleaned.Store(true)
	return index.Results{}, ctx.Err()
}

func TestTheEndOfThePickerWaitsForTheCleanupOfItsSearch(t *testing.T) {
	s := &lingering{linger: 300 * time.Millisecond, started: make(chan struct{}, 1)}
	in, typing := io.Pipe()
	defer typing.Close()
	out := &lockedBuffer{}
	done := pickRun(t, PickOptions{Search: s.search, Scopes: scopesIn, Default: index.ScopeWorktree}, in, out)
	<-s.started
	waitOutput(t, out, 0, ui.AI("searching"))
	if _, err := io.WriteString(typing, "\x1b"); err != nil {
		t.Fatal(err)
	}
	if res := ended(t, done); res.Picked != nil {
		t.Fatalf("esc picked %+v", res.Picked)
	}
	if !s.cleaned.Load() {
		t.Fatal("Pick returned before its canceled search had cleaned up")
	}
}

func TestTheEndOfTheViewWaitsForTheCleanupOfASearchOfSlashResume(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	s := &lingering{linger: 300 * time.Millisecond, started: make(chan struct{}, 1)}
	in, typing := io.Pipe()
	defer typing.Close()
	out := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := Run(ctx, Options{Conv: c, In: in, Out: out, Env: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Width: 80, Height: 24,
			Search: s.search, Scopes: scopesIn, DefaultScope: index.ScopeWorktree}); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	if _, err := io.WriteString(typing, "/resume\r"); err != nil {
		t.Fatal(err)
	}
	<-s.started
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the view did not end within 10s")
	}
	if !s.cleaned.Load() {
		t.Fatal("Run returned before the canceled search of /resume had cleaned up")
	}
}
