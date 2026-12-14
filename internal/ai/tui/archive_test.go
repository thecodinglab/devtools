package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ui"
)

var (
	keyArchive = tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl}
	keyExpand  = tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}
)

// archiveRig is a Search and an Archive that record their calls. The
// search answers the history, or the archive when it is asked for it.
type archiveRig struct {
	mu       sync.Mutex
	history  []index.Result
	archive  []index.Result
	searches []bool // the archived argument of each search
	calls    []archiveCall
	err      error
}

type archiveCall struct {
	res      index.Result
	archived bool
}

func (a *archiveRig) search(ctx context.Context, query string, scope index.ScopeKind, cursor string, archived bool) (index.Results, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.searches = append(a.searches, archived)
	if archived {
		return index.Results{Items: slices.Clone(a.archive)}, nil
	}
	return index.Results{Items: slices.Clone(a.history)}, nil
}

func (a *archiveRig) doArchive(ctx context.Context, r index.Result, archived bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, archiveCall{r, archived})
	return a.err
}

func (a *archiveRig) searched() []bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.searches)
}

func (a *archiveRig) archiveCalls() []archiveCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

func newArchiveRig() *archiveRig {
	now := newClock().now()
	r := func(id, title string) index.Result {
		return index.Result{Ref: index.Ref{Source: index.SourceClaude, ID: id}, Title: title, Updated: now}
	}
	return &archiveRig{
		history: []index.Result{r("a", "first conversation"), r("b", "second conversation"), r("c", "third conversation")},
		archive: []index.Result{r("x", "an archived one"), r("y", "another archived one")},
	}
}

// runPickAll is runPick that also hands back the answer of ctrl+x.
func runPickAll(t *testing.T, m tea.Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			runPickAll(t, m, c)
		}
	case pickDueMsg, pickResultsMsg, pickArchivedMsg:
		_, next := m.Update(msg)
		runPickAll(t, m, next)
	}
}

func pickTitles(m *pickModel) []string {
	var out []string
	for _, r := range m.picker.res.Items {
		out = append(out, r.Title)
	}
	return out
}

func newArchivePick(t *testing.T, a *archiveRig) *pickModel {
	t.Helper()
	m := newPick(t, PickOptions{Search: a.search, Archive: a.doArchive,
		Scopes: []index.ScopeKind{index.ScopeAll}, Default: index.ScopeAll}, 100, 30, nil)
	runPickAll(t, m, m.picker.start())
	return m
}

func TestCtrlXArchivesTheHighlightedResultAndTheRowDisappears(t *testing.T) {
	a := newArchiveRig()
	m := newArchivePick(t, a)
	runPickAll(t, m, pickKey(t, m, keyDown)) // the second row

	runPickAll(t, m, pickKey(t, m, keyArchive))

	calls := a.archiveCalls()
	if len(calls) != 1 || calls[0].res.Ref.ID != "b" || !calls[0].archived {
		t.Fatalf("the archive func was called %+v, want once with b and archived=true", calls)
	}
	if got, want := pickTitles(m), []string{"first conversation", "third conversation"}; !slices.Equal(got, want) {
		t.Fatalf("the rows = %q, want %q", got, want)
	}
	// The highlight stays where it was, on the row that took its place.
	if r, ok := m.picker.chosen(); !ok || r.Ref.ID != "c" {
		t.Fatalf("the highlighted row = %+v, %v; want c", r, ok)
	}
	if got, want := m.picker.said, []string{ui.AI("pick-archived")}; !slices.Equal(got, want) {
		t.Fatalf("the footer says %q, want %q", got, want)
	}
	if screen := pickScreen(m); strings.Contains(screen, "second conversation") || !strings.Contains(screen, "third conversation") {
		t.Fatalf("the screen:\n%s", screen)
	}
	// No search was made for it: the row was dropped from the list.
	if got := a.searched(); !slices.Equal(got, []bool{false}) {
		t.Fatalf("the searches were %v, want only the first", got)
	}

	// The last row archived takes the highlight to the one before it.
	runPickAll(t, m, pickKey(t, m, keyArchive))
	if r, ok := m.picker.chosen(); !ok || r.Ref.ID != "a" {
		t.Fatalf("after archiving the last row the highlight is %+v, %v; want a", r, ok)
	}
	runPickAll(t, m, pickKey(t, m, keyArchive))
	if len(m.picker.res.Items) != 0 {
		t.Fatalf("rows left: %q", pickTitles(m))
	}
	// Nothing highlighted: ctrl+x does nothing.
	runPickAll(t, m, pickKey(t, m, keyArchive))
	if n := len(a.archiveCalls()); n != 3 {
		t.Fatalf("the archive func was called %d times, want 3", n)
	}
}

func TestCtrlXThatFailsKeepsTheRowAndSaysWhy(t *testing.T) {
	a := newArchiveRig()
	a.err = errors.New("disk full")
	m := newArchivePick(t, a)
	runPickAll(t, m, pickKey(t, m, keyArchive))

	if got := pickTitles(m); len(got) != 3 {
		t.Fatalf("the rows = %q, want all three", got)
	}
	if got, want := m.picker.said, []string{ui.AI("not-archived", "disk full")}; !slices.Equal(got, want) {
		t.Fatalf("the footer says %q, want %q", got, want)
	}
}

func TestCtrlXWithoutAnArchiveFuncOrOnARemoteResultArchivesNothing(t *testing.T) {
	a := newArchiveRig()
	m := newPick(t, PickOptions{Search: a.search, Scopes: []index.ScopeKind{index.ScopeAll}, Default: index.ScopeAll}, 100, 30, nil)
	runPickAll(t, m, m.picker.start())
	runPickAll(t, m, pickKey(t, m, keyArchive))
	if got := pickTitles(m); len(got) != 3 || !slices.Equal(m.picker.said, []string{ui.AI("no-archive")}) {
		t.Fatalf("without a func: rows %q, footer %q", got, m.picker.said)
	}

	a = newArchiveRig()
	a.history[0].Remote, a.history[0].Machine = true, "other"
	m = newArchivePick(t, a)
	runPickAll(t, m, pickKey(t, m, keyArchive))
	if n := len(a.archiveCalls()); n != 0 {
		t.Fatalf("a remote result was archived (%d calls)", n)
	}
	if got := pickTitles(m); len(got) != 3 || !slices.Equal(m.picker.said, []string{ui.AI("pick-archive-remote")}) {
		t.Fatalf("on a remote result: rows %q, footer %q", got, m.picker.said)
	}
}

func TestCtrlOShowsTheArchiveAndSearchesAgainWithArchivedSet(t *testing.T) {
	a := newArchiveRig()
	m := newArchivePick(t, a)
	pickType(t, m, "x") // a query, kept across the switch
	if m.picker.archived {
		t.Fatal("the picker opens on the archive")
	}

	runPickAll(t, m, pickKey(t, m, keyExpand))
	if !m.picker.archived {
		t.Fatal("ctrl+o did not show the archive")
	}
	if got := a.searched(); len(got) < 2 || got[len(got)-1] != true || slices.Contains(got[:len(got)-1], true) {
		t.Fatalf("the searches' archived flags were %v, want false... then one true", got)
	}
	if got, want := pickTitles(m), []string{"an archived one", "another archived one"}; !slices.Equal(got, want) {
		t.Fatalf("the rows = %q, want %q", got, want)
	}
	if m.picker.query.Text() != "x" {
		t.Fatalf("the query is %q after ctrl+o, want it kept", m.picker.query.Text())
	}
	if screen := pickScreen(m); !strings.Contains(screen, ui.AI("archive-title")) || strings.Contains(screen, ui.AI("resume-title")) {
		t.Fatalf("the title of the archive is missing:\n%s", screen)
	}

	// Typing in the archive keeps searching it.
	pickType(t, m, "y")
	if got := a.searched(); !got[len(got)-1] {
		t.Fatalf("a search typed in the archive had archived=false: %v", got)
	}

	// ctrl+x in the archive takes the row out of it.
	runPickAll(t, m, pickKey(t, m, keyArchive))
	calls := a.archiveCalls()
	if len(calls) != 1 || calls[0].archived || calls[0].res.Ref.ID != "x" {
		t.Fatalf("the archive func was called %+v, want once with x and archived=false", calls)
	}
	if got, want := pickTitles(m), []string{"another archived one"}; !slices.Equal(got, want) {
		t.Fatalf("the rows in the archive = %q, want %q", got, want)
	}
	if got, want := m.picker.said, []string{ui.AI("pick-unarchived")}; !slices.Equal(got, want) {
		t.Fatalf("the footer says %q, want %q", got, want)
	}

	// ctrl+o again is back to the history.
	runPickAll(t, m, pickKey(t, m, keyExpand))
	if m.picker.archived {
		t.Fatal("the second ctrl+o left the archive shown")
	}
	if got := a.searched(); got[len(got)-1] {
		t.Fatalf("the search back in the history had archived=true: %v", got)
	}
	if screen := pickScreen(m); !strings.Contains(screen, ui.AI("resume-title")) {
		t.Fatalf("the title of the history is missing:\n%s", screen)
	}
}

func TestTheAnswerOfCtrlXForAListThatChangedMeanwhileDropsNoRow(t *testing.T) {
	a := newArchiveRig()
	m := newArchivePick(t, a)
	// ctrl+x on the history is pending when the picker goes to the
	// archive; the row of the answer is not in the archive's list, and
	// the archive's list stays whole.
	cmd := pickKey(t, m, keyArchive)
	runPickAll(t, m, pickKey(t, m, keyExpand))
	runPickAll(t, m, cmd)
	if got := pickTitles(m); len(got) != 2 {
		t.Fatalf("the rows of the archive = %q, want both", got)
	}
}

func TestCtrlXAndCtrlOWorkInTheResumePickerOfTheView(t *testing.T) {
	a := newArchiveRig()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	m.o.Search, m.o.Archive, m.o.Scopes = a.search, a.doArchive, []index.ScopeKind{index.ScopeAll}
	typeText(t, m, "/resume")
	_, cmd := m.Update(keyEnter)
	runPickAll(t, m, cmd)
	if m.resume == nil || len(m.resume.res.Items) != 3 {
		t.Fatal("/resume did not open the picker with its results")
	}

	_, cmd = m.Update(keyArchive)
	runPickAll(t, m, cmd)
	if calls := a.archiveCalls(); len(calls) != 1 || calls[0].res.Ref.ID != "a" || !calls[0].archived {
		t.Fatalf("the archive func was called %+v, want once with a and archived=true", calls)
	}
	if len(m.resume.res.Items) != 2 {
		t.Fatalf("the picker has %d rows after ctrl+x, want 2", len(m.resume.res.Items))
	}

	_, cmd = m.Update(keyExpand)
	runPickAll(t, m, cmd)
	if got := a.searched(); !m.resume.archived || !got[len(got)-1] {
		t.Fatalf("after ctrl+o: archived %v, searches %v", m.resume.archived, got)
	}
	if !strings.Contains(screenText(m), ui.AI("archive-title")) {
		t.Fatalf("the view does not show the archive:\n%s", screenText(m))
	}
}

func TestAnArchivedResultStaysOutOfAStalePageAndTheHighlightKeepsItsResult(t *testing.T) {
	rig := newArchiveRig()
	p := newConvPicker(context.Background(), rig.search, nil, nil, index.ScopeAll, "", nil)
	p.archive = rig.doArchive
	// The results of a search are shown.
	p.results(pickResultsMsg{p: p, gen: p.gen, res: index.Results{Items: slices.Clone(rig.history)}})
	// ctrl+x on "a", then the highlight moves down to "c" before the
	// answer comes.
	cmd := p.toggleArchived()
	p.move(2)
	p.archivedDone(cmd().(pickArchivedMsg))
	if got := p.res.Items; len(got) != 2 || got[0].Ref.ID != "b" || got[1].Ref.ID != "c" {
		t.Fatalf("the list after ctrl+x = %v", got)
	}
	if r, ok := p.chosen(); !ok || r.Ref.ID != "c" {
		t.Fatalf("the highlight is on %v, want c, where it was", r.Ref)
	}
	// A search that read the archive before the change answers with "a".
	p.bump()
	p.results(pickResultsMsg{p: p, gen: p.gen, res: index.Results{Items: slices.Clone(rig.history)}})
	for _, r := range p.res.Items {
		if r.Ref.ID == "a" {
			t.Fatalf("a stale page brought back the archived result: %v", p.res.Items)
		}
	}
}
