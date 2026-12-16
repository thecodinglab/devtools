package index

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// carriedSize is the bytes items take as a JSON array, as a spawn spec
// holds them.
func carriedSize(t *testing.T, items []harness.Item) int {
	t.Helper()
	b, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// userTexts are the texts of the user items of items.
func userTexts(items []harness.Item) []string {
	var out []string
	for _, it := range items {
		if it.Type == harness.ItemUser {
			out = append(out, it.Text)
		}
	}
	return out
}

func TestCarryKeepsTheNewestTurnsOfADevtoolsConversationWithinItsBudget(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()
	to := 20
	id := w.record(w.plain, "forty turns",
		store.Segment{Harness: harness.Claude, HarnessSession: "s", ToTurn: &to},
		store.Segment{Harness: harness.Codex, HarnessSession: "t", FromTurn: 20})
	// The notice of a conversation that continued another opens the log;
	// it is not carried on.
	entries := []store.Entry{{Segment: 0, Item: harness.Item{ID: conv.ContinuedID, Type: harness.ItemCompaction, State: harness.ItemDone, Text: "claude:x"}}}
	for n := range 40 {
		seg := 0
		if n >= 20 {
			seg = 1
		}
		entries = append(entries, turnEntries(seg, n, fmt.Sprintf("question %d <%s>", n, strings.Repeat("q", 200)), fmt.Sprintf("answer %d %s", n, strings.Repeat("a", 200)))...)
	}
	// The last answer is logged again, longer: the later entry is carried.
	entries = append(entries, store.Entry{Segment: 1, Item: harness.Item{ID: "f-1-39", Type: harness.ItemAgent, State: harness.ItemDone, Text: "answer 39, revised", Phase: harness.PhaseFinal}})
	w.logItems(id, entries...)
	ref := Ref{SourceDevtools, id}

	// The whole conversation fits a large budget: every turn, from both
	// harnesses, so From names none.
	items, from, err := ix.Carry(testCtx(t), ref, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got := userTexts(items); len(got) != 40 || from != "" {
		t.Fatalf("a carry of 1 MiB has %d user messages from %q, want 40 from no one harness", len(got), from)
	}
	for _, it := range items {
		switch {
		case it.ID == conv.ContinuedID:
			t.Fatal("the notice of the conversation's own continuation was carried")
		case it.Type == harness.ItemReasoning:
			t.Fatal("reasoning was carried")
		case it.Type == harness.ItemCommand && it.Command != "go test ./...":
			t.Fatalf("a command was carried as %q, not on one line as CarryItem makes it", it.Command)
		}
	}
	last := items[len(items)-1]
	if last.ID != "f-1-39" || last.Text != "answer 39, revised" {
		t.Fatalf("the last item carried is %+v, want the answer logged again", last)
	}
	if n := strings.Count(fmt.Sprint(items), "answer 39"); n != 1 {
		t.Fatalf("the answer logged twice is carried %d times", n)
	}

	// A budget of a few turns keeps the newest whole turns within it,
	// after a first item that counts those left out; they are of codex
	// alone.
	const budget = 6 << 10
	items, from, err = ix.Carry(testCtx(t), ref, budget)
	if err != nil {
		t.Fatal(err)
	}
	if n := carriedSize(t, items); n > budget {
		t.Fatalf("the carried items take %d bytes, more than %d", n, budget)
	}
	users := userTexts(items)
	if len(users) < 2 || len(users) > 20 || from != harness.Codex {
		t.Fatalf("a carry of %d bytes kept %d user messages from %q", budget, len(users), from)
	}
	if !strings.HasPrefix(users[len(users)-1], "question 39 ") {
		t.Fatalf("the newest turn is not carried: %q", users[len(users)-1])
	}
	if items[0].Type != harness.ItemCompaction || !strings.Contains(items[0].Text, fmt.Sprintf("The %d earliest turns", 40-len(users))) {
		t.Fatalf("the first item does not say how many turns were left out: %+v", items[0])
	}
	if items[1].Type != harness.ItemUser {
		t.Fatalf("the turns carried do not begin with a whole turn: %+v", items[1])
	}

	// A message larger than the budget is cut at its start rather than
	// lost; nothing at all fits a budget of nothing.
	long := w.record(w.plain, "one long answer")
	w.logItems(long, turnEntries(0, 0, "explain it all", strings.Repeat("<all>", 10000)+" the end")...)
	items, _, err = ix.Carry(testCtx(t), Ref{SourceDevtools, long}, budget)
	if err != nil {
		t.Fatal(err)
	}
	if n := carriedSize(t, items); n > budget || len(items) == 0 {
		t.Fatalf("the long answer was carried in %d items of %d bytes", len(items), n)
	}
	if final := items[len(items)-1]; !strings.HasPrefix(final.Text, carryCutText) || !strings.HasSuffix(final.Text, " the end") {
		t.Fatalf("the long answer was not cut at its start: %.80q", final.Text)
	}
	if items, _, err = ix.Carry(testCtx(t), Ref{SourceDevtools, long}, 0); err != nil || len(items) != 0 {
		t.Fatalf("a carry of 0 bytes = %d items, %v", len(items), err)
	}

	// A conversation that is not there is not found.
	if _, _, err := ix.Carry(testCtx(t), Ref{SourceDevtools, store.NewID()}, budget); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a carry of an unknown conversation = %v, want ErrNotFound", err)
	}
}

func TestForkSourceOfADevtoolsConversationAndNoneOfAForeignSession(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()

	session := store.NewID()
	writeSession(t, w.home, "-plain", session,
		userLine(t, w.plain, "main", "list the files"),
		assistantLine(t, w.plain, "main", map[string]any{"type": "text", "text": "There are three."}),
	)
	thread := w.codexThread(w.plain, "A codex thread")

	// A session of Claude Code or a thread of Codex is no conversation of
	// devtools ai: neither carried nor forked, and nothing is read.
	for _, ref := range []Ref{{SourceClaude, session}, {SourceCodex, thread}} {
		if _, err := ix.ForkSource(testCtx(t), ref); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("ForkSource(%s) = %v, want it refused as no conversation of devtools ai", ref, err)
		}
		if _, _, err := ix.Carry(testCtx(t), ref, 1<<10); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Carry(%s) = %v, want it refused as no conversation of devtools ai", ref, err)
		}
	}
	if w.codex.opens != 0 {
		t.Errorf("the refusals opened codex %d times", w.codex.opens)
	}

	to := 1
	own := w.record(w.main, "switched",
		store.Segment{Harness: harness.Claude, HarnessSession: "s1", ToTurn: &to},
		store.Segment{Harness: harness.Codex, HarnessSession: "t2", FromTurn: 1})
	if got, err := ix.ForkSource(testCtx(t), Ref{SourceDevtools, own}); err != nil ||
		got != (ForkSource{Harness: harness.Codex, Session: "t2", Cwd: w.main}) {
		t.Errorf("ForkSource of a devtools conversation = %+v, %v; want its latest segment", got, err)
	}
	// A devtools conversation on claude forks in the directory the
	// session's file records, which claude looks under; a session whose
	// file is gone cannot be forked.
	moved := w.record(w.feat, "resumed elsewhere", store.Segment{Harness: harness.Claude, HarnessSession: session})
	if got, err := ix.ForkSource(testCtx(t), Ref{SourceDevtools, moved}); err != nil ||
		got != (ForkSource{Harness: harness.Claude, Session: session, Cwd: w.plain}) {
		t.Errorf("ForkSource of a devtools conversation on claude = %+v, %v; want the session's own directory", got, err)
	}
	lost := w.record(w.feat, "lost", store.Segment{Harness: harness.Claude, HarnessSession: store.NewID()})
	if _, err := ix.ForkSource(testCtx(t), Ref{SourceDevtools, lost}); !errors.Is(err, ErrNotFound) {
		t.Errorf("ForkSource of a devtools conversation whose claude session is gone = %v, want ErrNotFound", err)
	}
	// The session a record names comes from the state directory: one that
	// is no id Claude makes, a path out of the projects directory to a
	// session file there, is refused before any file is read, and its cwd
	// never becomes the fork's.
	outside := store.NewID()
	writeSession(t, w.home, filepath.Join("..", "outside"), outside,
		userLine(t, w.feat, "main", "elsewhere"),
	)
	if _, err := os.Stat(filepath.Join(w.home, ".claude", "outside", outside+".jsonl")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../../outside/" + outside, "..", "a/b", "", strings.Repeat("a", 257)} {
		bad := w.record(w.main, "a bad session", store.Segment{Harness: harness.Claude, HarnessSession: id})
		if got, err := ix.ForkSource(testCtx(t), Ref{SourceDevtools, bad}); err == nil {
			t.Errorf("ForkSource of a conversation whose claude session is %q = %+v, want it refused", id, got)
		}
	}
	fresh := w.record(w.main, "no session yet")
	if _, err := ix.ForkSource(testCtx(t), Ref{SourceDevtools, fresh}); !errors.Is(err, ErrNotForkable) {
		t.Errorf("ForkSource of a conversation without a session = %v, want ErrNotForkable", err)
	}
	for _, ref := range []Ref{{SourceDevtools, store.NewID()}} {
		if _, err := ix.ForkSource(testCtx(t), ref); !errors.Is(err, ErrNotFound) {
			t.Errorf("ForkSource(%s) = %v, want ErrNotFound", ref, err)
		}
		if _, _, err := ix.Carry(testCtx(t), ref, 1<<10); !errors.Is(err, ErrNotFound) {
			t.Errorf("Carry(%s) = %v, want ErrNotFound", ref, err)
		}
	}
}

func TestACarryWindowDropsTheCopiesAnItemLoggedAgainReplacedBehindOneThatStays(t *testing.T) {
	w := newCarryWindow(1 << 20)
	w.add(harness.Item{ID: "u", Type: harness.ItemUser, State: harness.ItemDone, Text: "go"}, harness.Codex)
	for n := range 10000 {
		w.add(harness.Item{ID: "a", Type: harness.ItemAgent, State: harness.ItemDone, Text: fmt.Sprintf("%d %s", n, strings.Repeat("x", 1<<10))}, harness.Codex)
		if len(w.items) > 2*carryCompact+2 {
			t.Fatalf("after %d copies the window holds %d slots, more than twice what it keeps and carryCompact", n+1, len(w.items))
		}
	}
	items, _, _ := w.result()
	if len(items) != 2 || items[0].Text != "go" || !strings.HasPrefix(items[1].Text, "9999 ") {
		t.Fatalf("the window gives %d items, want the first and the last copy of the other", len(items))
	}
	if w.size != itemSize(items[0])+itemSize(items[1]) {
		t.Fatalf("the window counts %d bytes, want those of the two items it keeps", w.size)
	}
}
