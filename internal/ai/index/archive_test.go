package index

import (
	"errors"
	"os"
	"slices"
	"testing"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/platform"
)

// writeClaude writes a Claude session of cwd with the lines, its mtime the
// next tick, and returns its id.
func (w *workspace) writeClaude(cwd string, lines ...string) string {
	w.t.Helper()
	id := store.NewID()
	path := writeSession(w.t, w.home, ProjectName(cwd), id, lines...)
	at := w.tick()
	if err := os.Chtimes(path, at, at); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// archive puts the conversations of refs into the archive.
func (w *workspace) archive(refs ...Ref) {
	w.t.Helper()
	var keys []string
	for _, r := range refs {
		keys = append(keys, r.String())
	}
	if n, err := w.state.SetArchived(keys, true, w.tick()); err != nil || n != len(keys) {
		w.t.Fatalf("SetArchived = %d, %v", n, err)
	}
}

func TestTheLightParseSaysWhichClaudeSessionsHaveNoMessage(t *testing.T) {
	w := newWorkspace(t)
	cwd := w.plain
	command := userLine(t, cwd, "main", "<command-name>/clear</command-name>")
	output := userLine(t, cwd, "main", "<local-command-stdout></local-command-stdout>")
	interrupt := userLine(t, cwd, "main", "[Request interrupted by user]")
	sidechain := jsonLine(t, map[string]any{"type": "assistant", "isSidechain": true, "cwd": cwd, "sessionId": "s",
		"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "a subagent"}}}})

	onlyCommand := w.writeClaude(cwd, command, output)
	nothing := w.writeClaude(cwd, titleLine(t, "last-prompt", "typed"), command, interrupt, sidechain)
	w.writeClaude(cwd, userLine(t, cwd, "main", "fix the build"))
	w.writeClaude(cwd, command, assistantLine(t, cwd, "main", map[string]any{"type": "text", "text": "hello"}))
	w.writeClaude(cwd, command, userLine(t, cwd, "main", "now the real prompt"))

	l := listWithin(t, NewClaude(w.home))
	if len(l.Sessions) != 5 {
		t.Fatalf("Claude lists %q, want all five sessions", ids(l))
	}
	for _, s := range l.Sessions {
		wantEmpty := s.ID == onlyCommand || s.ID == nothing
		if s.Empty != wantEmpty {
			t.Errorf("session %s: Empty = %v, want %v", s.ID, s.Empty, wantEmpty)
		}
	}
}

func TestAClaudeSessionLongerThanTheTwoWindowsIsNeverEmpty(t *testing.T) {
	w := newWorkspace(t)
	cwd := w.plain
	command := userLine(t, cwd, "main", "<command-name>/clear</command-name>")
	// Commands and padding alone, but more of it than the head and the
	// tail windows read: a message may be in the part not read.
	lines := []string{command}
	for range 3 {
		lines = append(lines, paddedLine(t, "attachment", claudeWindow))
	}
	lines = append(lines, command)
	long := w.writeClaude(cwd, lines...)
	short := w.writeClaude(cwd, command) // short, and empty

	l := listWithin(t, NewClaude(w.home))
	if len(l.Sessions) != 2 {
		t.Fatalf("Claude lists %q, want both sessions", ids(l))
	}
	for _, s := range l.Sessions {
		if wantEmpty := s.ID == short; s.Empty != wantEmpty {
			t.Errorf("session %s (long %v): Empty = %v, want %v", s.ID, s.ID == long, s.Empty, wantEmpty)
		}
	}
}

func TestADevtoolsConversationWithoutAMessageIsHiddenUnlessItIsLive(t *testing.T) {
	w := newWorkspace(t)
	cwd := w.plain
	ix := w.index()

	blank := w.record(cwd, "")
	titled := w.record(cwd, "has a title")
	withUser := w.record(cwd, "")
	withCommand := w.record(cwd, "")
	logItems := func(id string, items ...harness.Item) {
		t.Helper()
		l, err := w.state.OpenItemLog(id)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		for _, it := range items {
			if err := l.Append(store.Entry{At: w.clock, Item: it}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cmd := harness.Item{ID: "c", Type: harness.ItemCommand, State: harness.ItemDone, Text: "ls"}
	logItems(withUser, cmd, harness.Item{ID: "u", Type: harness.ItemUser, State: harness.ItemDone, Text: "hello"})
	logItems(withCommand, cmd)

	res := list(t, ix, Query{Cwd: cwd})
	want := refStrings([]Ref{{SourceDevtools, titled}, {SourceDevtools, withUser}})
	if got := refs(res.Items); !slices.Equal(got, want) {
		t.Fatalf("the listing = %v, want %v (not %s, %s)", got, want, blank, withCommand)
	}

	// The conversation that a host runs now is listed, empty as it is.
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Skipf("the start time of this process cannot be read: %v", err)
	}
	if err := w.state.WriteRunFile(os.Getpid(), store.RunFile{ID: blank, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	res = list(t, ix, Query{Cwd: cwd})
	want = refStrings([]Ref{{SourceDevtools, titled}, {SourceDevtools, withUser}, {SourceDevtools, blank}})
	if got := refs(res.Items); !slices.Equal(got, want) {
		t.Fatalf("the listing with %s live = %v, want %v", blank, got, want)
	}
	for _, r := range res.Items {
		if r.Live != (r.Ref.ID == blank) {
			t.Errorf("%s: live = %v", r.Ref, r.Live)
		}
	}
}

func TestTheArchiveFilterHidesListsOrAddsTheArchivedConversations(t *testing.T) {
	w := newWorkspace(t)
	cwd := w.plain
	kept := w.everywhere(cwd, "kept")
	gone := w.everywhere(cwd, "gone")
	w.archive(gone...)
	ix := w.index()

	// The zero value is the history.
	res := list(t, ix, Query{Cwd: cwd})
	if got, want := refs(res.Items), refStrings(kept); !slices.Equal(got, want) {
		t.Fatalf("the history = %v, want %v", got, want)
	}
	for _, r := range res.Items {
		if r.Archived {
			t.Errorf("%s of the history is marked archived", r.Ref)
		}
	}

	res = list(t, ix, Query{Cwd: cwd, Archived: ArchiveHide})
	if got, want := refs(res.Items), refStrings(kept); !slices.Equal(got, want) {
		t.Fatalf("ArchiveHide = %v, want %v", got, want)
	}

	res = list(t, ix, Query{Cwd: cwd, Archived: ArchiveOnly})
	if got, want := refs(res.Items), refStrings(gone); !slices.Equal(got, want) {
		t.Fatalf("ArchiveOnly = %v, want %v", got, want)
	}
	for _, r := range res.Items {
		if !r.Archived {
			t.Errorf("%s of the archive is not marked archived", r.Ref)
		}
	}

	res = list(t, ix, Query{Cwd: cwd, Archived: ArchiveAlso})
	if got, want := refs(res.Items), refStrings(kept, gone); !slices.Equal(got, want) {
		t.Fatalf("ArchiveAlso = %v, want %v", got, want)
	}
	for _, r := range res.Items {
		if want := slices.Contains(gone, r.Ref); r.Archived != want {
			t.Errorf("%s: Archived = %v, want %v", r.Ref, r.Archived, want)
		}
	}

	// Taking them out of the archive brings them back.
	var keys []string
	for _, r := range gone {
		keys = append(keys, r.String())
	}
	if _, err := w.state.SetArchived(keys, false, w.tick()); err != nil {
		t.Fatal(err)
	}
	res = list(t, ix, Query{Cwd: cwd})
	if got, want := refs(res.Items), refStrings(kept, gone); !slices.Equal(got, want) {
		t.Fatalf("after unarchiving = %v, want %v", got, want)
	}
	res = list(t, ix, Query{Cwd: cwd, Archived: ArchiveOnly})
	if len(res.Items) != 0 {
		t.Fatalf("the archive after unarchiving = %v, want none", refs(res.Items))
	}
}

func TestTheArchiveFilterAppliesToATextSearchAndPaging(t *testing.T) {
	w := newWorkspace(t)
	cwd := w.plain
	// The conversations hold the text in their claude sessions alone.
	kept := w.onClaude(cwd, "kept", "needle one")
	gone := w.onClaude(cwd, "gone", "needle two")
	w.archive(Ref{SourceDevtools, gone})
	// A session archived as Claude's own before it was resumed in devtools
	// ai keeps its conversation archived.
	session := store.NewID()
	w.claudeSessionID(session, cwd, "needle three")
	old := w.record(cwd, "archived before", store.Segment{Harness: harness.Claude, HarnessSession: session})
	w.archive(Ref{SourceClaude, session})
	ix := w.index()

	res := list(t, ix, Query{Cwd: cwd, Text: "needle"})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, kept}}); !slices.Equal(got, want) {
		t.Fatalf("a search of the history = %v, want %v", got, want)
	}
	res = list(t, ix, Query{Cwd: cwd, Text: "needle", Archived: ArchiveOnly})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, gone}, {SourceDevtools, old}}); !slices.Equal(got, want) {
		t.Fatalf("a search of the archive = %v, want %v", got, want)
	}
	for _, r := range res.Items {
		if !r.Archived {
			t.Errorf("%s of the archive is not marked archived", r.Ref)
		}
	}
	// A page of one of the history does not run short of the archived
	// conversations it skips, newer as they are.
	res = list(t, ix, Query{Cwd: cwd, Limit: 1})
	if len(res.Items) != 1 || res.Items[0].Ref.ID != kept || res.Next != "" {
		t.Fatalf("the page = %v, next %q; want %s alone", refs(res.Items), res.Next, kept)
	}
}

func TestAnUnknownArchiveFilterIsABadQuery(t *testing.T) {
	w := newWorkspace(t)
	_, err := w.index().List(testCtx(t), Query{Cwd: w.plain, Archived: ArchiveAlso + 1})
	if !errors.Is(err, ErrBadQuery) {
		t.Fatalf("List = %v, want ErrBadQuery", err)
	}
}

func TestAnArchiveThatCannotBeReadListsEverythingWithANotice(t *testing.T) {
	w := newWorkspace(t)
	cwd := w.plain
	a := w.record(cwd, "a")
	b := w.onClaude(cwd, "b", "the session of b")
	if err := os.WriteFile(w.state.ArchivePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ix := w.index()

	res := list(t, ix, Query{Cwd: cwd})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, a}, {SourceDevtools, b}}); !slices.Equal(got, want) {
		t.Fatalf("the history = %v, want %v", got, want)
	}
	var noticed bool
	for _, n := range res.Notices {
		noticed = noticed || n.Source == SourceDevtools && n.Kind == NoticeFailed && n.Detail != ""
	}
	if !noticed {
		t.Fatalf("the notices = %+v, want one that the archive failed", res.Notices)
	}
	if res := list(t, ix, Query{Cwd: cwd, Archived: ArchiveOnly}); len(res.Items) != 0 {
		t.Fatalf("the archive = %v, want none", refs(res.Items))
	}
}

func TestAClaudeSessionOfAnImageAloneIsNotEmpty(t *testing.T) {
	p := &lightResult{}
	p.line([]byte(`{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}}`))
	if !p.messages {
		t.Fatal("a prompt of an image alone counts as no message")
	}
}
