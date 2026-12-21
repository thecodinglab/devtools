package tui

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ui"
)

// memDrafts is a DraftStore in memory that counts its writes.
type memDrafts struct {
	mu     sync.Mutex
	drafts map[string]store.Draft
	writes int
}

func newMemDrafts() *memDrafts { return &memDrafts{drafts: map[string]store.Draft{}} }

func (s *memDrafts) ReadDraft(id string) (store.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.drafts[id]
	if !ok {
		return store.Draft{}, os.ErrNotExist
	}
	return d, nil
}

func (s *memDrafts) WriteDraft(id string, d store.Draft) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	if d.Empty() {
		delete(s.drafts, id)
		return nil
	}
	s.drafts[id] = d
	return nil
}

// get returns the draft of id and whether there is one.
func (s *memDrafts) get(id string) (store.Draft, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.drafts[id]
	return d, ok
}

// newDraftModel is newModel with the drafts of ds and the first draft
// draft, its writes due at once.
func newDraftModel(t *testing.T, c *aitest.Conversation, ds DraftStore, draft string) *Model {
	t.Helper()
	look := ui.ThemeOptions{UTF8: true}
	theme, err := ui.NewTheme(look)
	if err != nil {
		t.Fatal(err)
	}
	m := New(Options{Conv: c, Now: newClock().now, Drafts: ds, Draft: draft}, look, theme)
	m.pace = nil
	m.ticking = true
	m.completeDelay = 0
	m.draftDelay = 0
	t.Cleanup(m.Close)
	press := func(msg tea.Msg) {
		_, cmd := m.Update(msg)
		exec(t, m, cmd)
	}
	press(tea.WindowSizeMsg{Width: 80, Height: 24})
	return m
}

// imageFile writes an image file and returns its path.
func imageFile(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("\x89PNG\r\n\x1a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAFailedSendPutsItsMessageBackIntoTheEmptyComposer(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	shot := imageFile(t, "shot.png")
	typeText(t, m, "look at")
	m.comp.Insert(" ")
	m.comp.InsertChip(shot, m.chipLabel(shot))
	typeText(t, m, " now")
	before := m.comp.snap()
	c.FailNext(aitest.ConvSend, errors.New("the host has gone"))
	press(t, m, keyEnter)
	if !toastSays(m, "Not sent: the host has gone") {
		t.Fatalf("no notice of the failure: %+v", m.toasts)
	}
	if m.comp.s != before.s || m.comp.cur != len(before.s) || !reflect.DeepEqual(m.comp.chips, before.chips) {
		t.Fatalf("the composer holds %q, cursor %d, chips %v; want the message %q back with its chips", m.comp.s, m.comp.cur, m.comp.chips, before.s)
	}
	// It goes again as it went the first time.
	press(t, m, keyEnter)
	sent := convCalls(c, aitest.ConvSend)
	if len(sent) != 1 || sent[0].Input.Text != "look at now" || len(sent[0].Input.Images) != 1 || sent[0].Input.Images[0].Path != shot {
		t.Fatalf("sent again %+v", sent)
	}
}

func TestAFailedSendGoesInFrontOfWhatWasTypedSince(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "first")
	c.FailNext(aitest.ConvSend, errors.New("refused"))
	_, cmd := m.Update(keyEnter)
	typeText(t, m, "second")
	press(t, m, keyLeft)
	exec(t, m, cmd)
	if want := "first\n\nsecond"; m.comp.s != want {
		t.Fatalf("the composer holds %q, want %q", m.comp.s, want)
	}
	if want := len("first\n\nsecon"); m.comp.cur != want {
		t.Fatalf("the cursor is at %d, want %d, where it was in what was typed", m.comp.cur, want)
	}
}

func TestAFailedSendDuringACommandLineGoesInFrontOfTheDraftPutAside(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "lost")
	c.FailNext(aitest.ConvSend, errors.New("refused"))
	_, cmd := m.Update(keyEnter)
	typeText(t, m, "kept")
	press(t, m, keyEsc)
	typeText(t, m, ":")
	exec(t, m, cmd)
	if m.vim.stash == nil || m.comp.s != "/" {
		t.Fatalf("the command line is gone: %q", m.comp.s)
	}
	press(t, m, keyEsc)
	if want := "lost\n\nkept"; m.comp.s != want {
		t.Fatalf("after the command line the draft is %q, want %q", m.comp.s, want)
	}
}

func TestAFailedSendOfAPaletteRowPutsBackItsCommandNotTheFilter(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, paletteCommands)
	typeText(t, m, "/rvw")
	if names := paletteNames(m); len(names) == 0 || names[0] != "review" {
		t.Fatalf("the filter rvw lists %q", names)
	}
	c.FailNext(aitest.ConvSend, errors.New("refused"))
	press(t, m, keyEnter)
	if got := sentTexts(c); len(got) != 0 {
		t.Fatalf("sent %q", got)
	}
	if !toastSays(m, "Not sent: refused") {
		t.Fatalf("no notice of the failure: %+v", m.toasts)
	}
	if m.comp.s != "/review" || m.comp.cur != len("/review") {
		t.Fatalf("the composer holds %q, cursor %d; want /review back", m.comp.s, m.comp.cur)
	}
}

// TestASendHeldBehindASwitchOutlivesTheViewClosing: a send that waits for
// a switch has not reached the host, so closing the view before the switch
// returns, which drops it, keeps it in the draft written.
func TestASendHeldBehindASwitchOutlivesTheViewClosing(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	m := newDraftModel(t, c, ds, "")
	m.o.Harnesses = fakeHarnesses
	m.draftDelay = draftDebounce
	// The switch's command is never run, so it never returns: the send
	// made after it waits for it until the view closes.
	command := func(text string) tea.Cmd {
		typeText(t, m, text)
		_, cmd := m.Update(keyEnter)
		return cmd
	}
	command("/harness codex")
	if !m.switching {
		t.Fatal("no switch on its way")
	}
	sent := runAside(command("held"))
	typeText(t, m, "typed after")
	m.Close()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the held send did not end with the view")
	}
	if n := len(convCalls(c, aitest.ConvSend)); n != 0 {
		t.Fatalf("%d sends reached the conversation", n)
	}
	d, ok := ds.get(id)
	if !ok || len(d.Parts) != 1 || d.Parts[0].Text != "held\n\ntyped after" {
		t.Fatalf("after Close the draft is %+v, want the held send in front of what was typed", d)
	}
}

func TestASendDroppedBehindASwitchIsNotKeptAsTheViewCloses(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	m := newDraftModel(t, c, ds, "")
	m.o.Harnesses = fakeHarnesses
	runTurn(t, c, m)
	typeText(t, m, "/harness codex")
	press(t, m, keyEnter)
	m.Update(keyEnter) // wait for the turn; the switch is never run
	if !m.switching {
		t.Fatal("no switch on its way")
	}
	typeText(t, m, "dropped")
	_, cmd := m.Update(keyEnter)
	sent := runAside(cmd)
	m.Update(keyCtrlC)
	m.Update(keyCtrlC)
	m.Close()
	<-sent
	if d, ok := ds.get(id); ok {
		t.Fatalf("after Close the draft is %+v, want none: the second ctrl+c dropped the send", d)
	}
}

// runAside runs cmd, and the commands of its batches, each on a goroutine
// of its own, dropping the messages they return, and returns a channel
// closed once all have returned.
func runAside(cmd tea.Cmd) <-chan struct{} {
	var wg sync.WaitGroup
	var run func(tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, ok := cmd().(tea.BatchMsg); ok {
				for _, c := range b {
					run(c)
				}
			}
		}()
	}
	run(cmd)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

func TestADraftIsWrittenReadBackAndRemovedOnSend(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	shot := imageFile(t, "shot.png")
	ds.drafts[id] = store.Draft{Parts: []store.DraftPart{
		{Text: "see "}, {Image: shot}, {Image: filepath.Join(t.TempDir(), "gone.png")}, {Text: " here"},
	}}
	m := newDraftModel(t, c, ds, "")
	if got, want := m.comp.message(); got != "see here" || len(want) != 1 || want[0].Path != shot {
		t.Fatalf("the draft read back is %q with %v; want the text and only the image still there", got, want)
	}
	typeText(t, m, "!")
	d, ok := ds.get(id)
	if !ok || len(d.Parts) != 3 || d.Parts[1].Image != shot || d.Parts[2].Text != " here!" {
		t.Fatalf("the draft written is %+v", d)
	}
	press(t, m, keyEnter)
	if _, ok := ds.get(id); ok {
		t.Fatal("the draft is still there after the send")
	}
	if n := len(convCalls(c, aitest.ConvSend)); n != 1 {
		t.Fatalf("%d sends", n)
	}
}

func TestCtrlCClearingTheDraftRemovesItAndAStaleWriteDoesNothing(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	m := newDraftModel(t, c, ds, "")
	m.draftDelay = draftDebounce
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if cmd == nil {
		t.Fatal("a change of the draft asked for no write")
	}
	stale := m.draft.gen
	m.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
	if _, cmd := m.Update(draftDueMsg{gen: stale}); cmd != nil {
		t.Fatal("the write due for an older change still runs")
	}
	_, cmd = m.Update(draftDueMsg{gen: m.draft.gen})
	exec(t, m, cmd)
	if d, ok := ds.get(id); !ok || d.Parts[0].Text != "ab" {
		t.Fatalf("the draft written is %+v", d)
	}
	press(t, m, keyCtrlC)
	if _, ok := ds.get(id); ok {
		t.Fatal("ctrl+c cleared the composer but not its file")
	}
}

func TestCloseWritesTheDraftNotWrittenYet(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	m := newDraftModel(t, c, ds, "")
	m.draftDelay = draftDebounce
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if _, ok := ds.get(id); ok {
		t.Fatal("the draft was written before its delay")
	}
	m.Close()
	if d, ok := ds.get(id); !ok || d.Parts[0].Text != "x" {
		t.Fatalf("after Close the draft is %+v", d)
	}
}

func TestTheDraftOfAForkTakesPrecedenceAndIsWritten(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	ds.drafts[id] = store.Draft{Parts: []store.DraftPart{{Text: "older"}}}
	m := newDraftModel(t, c, ds, "from the fork")
	if m.comp.s != "from the fork" {
		t.Fatalf("the composer holds %q", m.comp.s)
	}
	if d, _ := ds.get(id); len(d.Parts) != 1 || d.Parts[0].Text != "from the fork" {
		t.Fatalf("the draft written is %+v", d)
	}
}

func TestRecallingMessagesWritesTheDraftInProgressNotTheMessageShown(t *testing.T) {
	ds := newMemDrafts()
	c := aitest.NewConversation(fakeState(harness.Claude))
	id := c.Snapshot().ID
	userSaid(c, "u1", "an earlier message")
	m := newDraftModel(t, c, ds, "")
	feed(m)
	writes := ds.writes
	press(t, m, keyUp)
	if m.comp.s != "an earlier message" {
		t.Fatalf("up recalled %q", m.comp.s)
	}
	if _, ok := ds.get(id); ok || ds.writes != writes {
		t.Fatal("the message recalled was written as the draft")
	}
	typeText(t, m, "!")
	if d, ok := ds.get(id); !ok || d.Parts[0].Text != "an earlier message!" {
		t.Fatalf("the recalled message edited is not the draft: %+v", d)
	}
}
