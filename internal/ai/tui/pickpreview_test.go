package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ui"
)

var keyRemove = tea.KeyPressMsg{Code: 'x', Mod: tea.ModAlt}

// previewRig is a PreviewFunc and a RemoveFunc that record their calls.
// The preview of every conversation is the same two messages.
type previewRig struct {
	mu       sync.Mutex
	previews []string // the id of each conversation whose preview was read
	removed  []string // the id of each conversation deleted
	err      error    // the error of every delete
}

func (r *previewRig) preview(ctx context.Context, res index.Result) ([]harness.Item, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.previews = append(r.previews, res.Ref.ID)
	return []harness.Item{
		{Type: harness.ItemUser, Text: "Why do tabs break the lexer?"},
		{Type: harness.ItemTool, Text: "rg tab"},
		{Type: harness.ItemAgent, Text: "The lexer counts a tab as one column."},
	}, nil
}

func (r *previewRig) remove(ctx context.Context, res index.Result) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.removed = append(r.removed, res.Ref.ID)
	return nil
}

func (r *previewRig) read() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.previews)
}

func (r *previewRig) deleted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.removed)
}

// runPickPreview is runPick that also hands back the answers of the
// preview and of the delete.
func runPickPreview(t *testing.T, m tea.Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			runPickPreview(t, m, c)
		}
	case pickDueMsg, pickResultsMsg, pickPreviewMsg, pickRemovedMsg:
		_, next := m.Update(msg)
		runPickPreview(t, m, next)
	}
}

func newPreviewPick(t *testing.T, rig *previewRig, w int) *pickModel {
	t.Helper()
	m := newPick(t, PickOptions{Search: newScripted(canned()).search, Preview: rig.preview, Remove: rig.remove,
		Scopes: scopesIn, Default: index.ScopeWorktree, Home: home}, w, 40, nil)
	runPickPreview(t, m, m.picker.start())
	return m
}

func TestTheMarkOfARunningResultIsTheGlyphOfItsStatus(t *testing.T) {
	st := newStyles(ui.Theme{}, 0)
	for _, c := range []struct {
		status string
		glyph  ui.Glyph
	}{
		{"working", ui.GlyphWorking}, {"blocked", ui.GlyphBlocked}, {"idle", ui.GlyphIdle}, {"", ui.GlyphWorking},
	} {
		if got, _ := liveMark(index.Result{Live: true, Status: c.status}, st); got != st.theme.Glyph(c.glyph) {
			t.Errorf("the mark of a result %q is %q, want %q", c.status, got, st.theme.Glyph(c.glyph))
		}
	}
}

func TestAWidePickerPreviewsTheHighlightedConversationOfDevtools(t *testing.T) {
	rig := &previewRig{}
	m := newPreviewPick(t, rig, 160)
	if got, want := rig.read(), []string{"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}; !slices.Equal(got, want) {
		t.Fatalf("the previews read = %q, want %q", got, want)
	}
	screen := pickScreen(m)
	for _, want := range []string{ui.AI("preview-you"), "Why do tabs break the lexer?", ui.AI("preview-agent"), "The lexer counts a tab as one column."} {
		if !strings.Contains(screen, want) {
			t.Fatalf("the preview does not show %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "rg tab") {
		t.Fatalf("the preview shows a tool call:\n%s", screen)
	}

	// A conversation of Claude Code has no preview, and none is read.
	runPickPreview(t, m, pickKey(t, m, keyDown))
	if screen := pickScreen(m); !strings.Contains(screen, "No preview") {
		t.Fatalf("the pane of a conversation of Claude Code:\n%s", screen)
	}
	if n := len(rig.read()); n != 1 {
		t.Fatalf("%d previews read, want 1", n)
	}

	// Back on the first: its preview is read again.
	runPickPreview(t, m, pickKey(t, m, keyUp))
	if n := len(rig.read()); n != 2 {
		t.Fatalf("%d previews read, want 2", n)
	}
}

func TestAPreviewOnItsWayIsCanceledWhenTheHighlightMovesOn(t *testing.T) {
	rig := &previewRig{}
	m := newPreviewPick(t, rig, 160)
	runPickPreview(t, m, pickKey(t, m, keyDown))
	runPickPreview(t, m, pickKey(t, m, keyDown))
	// On the fourth, of devtools: its read is started but not run yet.
	read := pickKey(t, m, keyDown)
	if read == nil || !m.picker.pv.loading {
		t.Fatal("no read of the preview of the fourth result")
	}
	runPickPreview(t, m, pickKey(t, m, keyUp))
	runPickPreview(t, m, read)
	if got := rig.read(); len(got) != 1 {
		t.Fatalf("the previews read = %q, want only the first", got)
	}
	if m.picker.pv.loading || m.picker.pv.err != nil || len(m.picker.pv.items) != 0 {
		t.Fatalf("the canceled read was taken: %+v", m.picker.pv)
	}
}

func TestANarrowPickerOrOneWithoutAPreviewFuncShowsNoPane(t *testing.T) {
	rig := &previewRig{}
	m := newPreviewPick(t, rig, 100)
	if got := rig.read(); len(got) != 0 {
		t.Fatalf("a picker 100 wide read previews %q", got)
	}
	if screen := pickScreen(m); strings.Contains(screen, ui.AI("preview-loading")) {
		t.Fatalf("a picker 100 wide shows the pane:\n%s", screen)
	}
	// Widened, it reads the preview of the result highlighted.
	_, cmd := m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	runPickPreview(t, m, cmd)
	if got := rig.read(); len(got) != 1 {
		t.Fatalf("a widened picker read previews %q, want one", got)
	}
}

func TestAltXTwiceDeletesTheHighlightedConversation(t *testing.T) {
	rig := &previewRig{}
	m := newPreviewPick(t, rig, 100)
	for range 3 {
		runPickPreview(t, m, pickKey(t, m, keyDown))
	}
	r, _ := m.picker.chosen()
	runPickPreview(t, m, pickKey(t, m, keyRemove))
	if got, want := m.picker.said, []string{ui.AI("pick-delete-confirm", "")}; !slices.Equal(got, want) || len(rig.deleted()) != 0 {
		t.Fatalf("the first alt+x: the footer says %q, deleted %q", got, rig.deleted())
	}
	// Another key takes the question back.
	runPickPreview(t, m, pickKey(t, m, keyUp))
	runPickPreview(t, m, pickKey(t, m, keyDown))
	runPickPreview(t, m, pickKey(t, m, keyRemove))
	if len(rig.deleted()) != 0 || m.picker.removing != r.Ref {
		t.Fatalf("alt+x after another key deleted %q", rig.deleted())
	}
	runPickPreview(t, m, pickKey(t, m, keyRemove))
	if got := rig.deleted(); !slices.Equal(got, []string{r.Ref.ID}) {
		t.Fatalf("deleted %q, want %s", got, r.Ref.ID)
	}
	if slices.ContainsFunc(m.picker.res.Items, func(x index.Result) bool { return x.Ref == r.Ref }) {
		t.Fatal("the deleted conversation is still listed")
	}
	if got, want := m.picker.said, []string{ui.AI("pick-deleted")}; !slices.Equal(got, want) {
		t.Fatalf("the footer says %q, want %q", got, want)
	}
}

func TestAltXRefusesARunningOrAForeignConversationAndSaysAFailedDelete(t *testing.T) {
	rig := &previewRig{}
	m := newPreviewPick(t, rig, 100)
	for _, c := range []struct {
		down int
		want string
	}{{0, "pick-delete-live"}, {1, "pick-delete-foreign"}} {
		for range c.down {
			runPickPreview(t, m, pickKey(t, m, keyDown))
		}
		runPickPreview(t, m, pickKey(t, m, keyRemove))
		runPickPreview(t, m, pickKey(t, m, keyRemove))
		if got, want := m.picker.said, []string{ui.AI(c.want)}; !slices.Equal(got, want) {
			t.Fatalf("the footer says %q, want %q", got, want)
		}
	}
	if got := rig.deleted(); len(got) != 0 {
		t.Fatalf("deleted %q", got)
	}

	rig.err = errors.New("it runs")
	runPickPreview(t, m, pickKey(t, m, keyDown))
	runPickPreview(t, m, pickKey(t, m, keyDown))
	runPickPreview(t, m, pickKey(t, m, keyRemove))
	runPickPreview(t, m, pickKey(t, m, keyRemove))
	if got, want := m.picker.said, []string{ui.AI("not-deleted", "it runs")}; !slices.Equal(got, want) {
		t.Fatalf("the footer says %q, want %q", got, want)
	}
	if len(m.picker.res.Items) != 5 {
		t.Fatalf("a failed delete left %d rows, want 5", len(m.picker.res.Items))
	}
}

func TestSlashResumePreviewsAndDeletes(t *testing.T) {
	rig := &previewRig{}
	_, m := paletteModel(t, harness.Claude, nil)
	m.o.Search, m.o.Scopes, m.o.Preview, m.o.Remove = newScripted(canned()).search, scopesIn, rig.preview, rig.remove
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 48})
	typeText(t, m, "/resume")
	_, cmd := m.Update(keyEnter)
	runPickPreview(t, m, cmd)
	if m.resume == nil {
		t.Fatal("the picker is not open")
	}
	if got := rig.read(); len(got) != 1 {
		t.Fatalf("the previews read = %q, want one", got)
	}
	if !strings.Contains(screenText(m), "The lexer counts a tab as one column.") {
		t.Fatalf("/resume shows no preview:\n%s", screenText(m))
	}
	for range 3 {
		runPickPreview(t, m, func() tea.Cmd { _, c := m.Update(keyDown); return c }())
	}
	for range 2 {
		runPickPreview(t, m, func() tea.Cmd { _, c := m.Update(keyRemove); return c }())
	}
	if got := rig.deleted(); len(got) != 1 {
		t.Fatalf("/resume deleted %q, want one", got)
	}
}
