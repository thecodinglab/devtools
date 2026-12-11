package index

import (
	"encoding/json"
	"errors"
	"fmt"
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

func TestCarryOfAClaudeSessionAndACodexThreadGivesUserAgentAndToolItems(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()

	session := store.NewID()
	writeSession(t, w.home, "-plain", session,
		userLine(t, w.plain, "main", "list the files"),
		assistantLine(t, w.plain, "main",
			map[string]any{"type": "text", "text": "I will list them."},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "ls -la"}},
		),
		assistantLine(t, w.plain, "main", map[string]any{"type": "text", "text": "There are three."}),
	)
	thread := w.codexThread(w.plain, "A codex thread")
	w.codex.items[thread] = []harness.Item{
		{ID: "1", Turn: "t1", Type: harness.ItemUser, Text: "probe it"},
		{ID: "2", Turn: "t1", Type: harness.ItemReasoning, Text: "hmm"},
		{ID: "3", Turn: "t1", Type: harness.ItemMCP, Server: "devtools", Tool: "probe", Input: `{"query":"env"}`},
		{ID: "4", Turn: "t1", Type: harness.ItemAgent, Text: "Probed.", Phase: harness.PhaseFinal},
	}

	type want struct {
		typ  harness.ItemType
		text string // the text of a message, the tool and its input of a tool
	}
	shape := func(items []harness.Item) []want {
		var out []want
		for _, it := range items {
			if it.Type == harness.ItemTool {
				out = append(out, want{it.Type, it.Tool + " " + it.Input})
				continue
			}
			out = append(out, want{it.Type, it.Text})
		}
		return out
	}
	for _, c := range []struct {
		ref     Ref
		harness harness.Name
		want    []want
	}{
		{Ref{SourceClaude, session}, harness.Claude, []want{
			{harness.ItemUser, "list the files"},
			{harness.ItemAgent, "I will list them."},
			{harness.ItemTool, "Bash ls -la"},
			{harness.ItemAgent, "There are three."},
		}},
		{Ref{SourceCodex, thread}, harness.Codex, []want{
			{harness.ItemUser, "probe it"},
			{harness.ItemTool, "mcp__devtools__probe env"},
			{harness.ItemAgent, "Probed."},
		}},
	} {
		items, from, err := ix.Carry(testCtx(t), c.ref, 64<<10)
		if err != nil {
			t.Fatalf("Carry(%s): %v", c.ref, err)
		}
		if from != c.harness {
			t.Errorf("Carry(%s) is from %q, want %s", c.ref, from, c.harness)
		}
		got := shape(items)
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("Carry(%s) =\n %v\nwant\n %v", c.ref, got, c.want)
		}
		for _, it := range items {
			if it.ID == "" || it.Turn != items[0].Turn || it.State != harness.ItemDone {
				t.Errorf("Carry(%s): the item %+v has no id, is not done, or is not of the one turn", c.ref, it)
			}
		}
		// The rendering of the items is the fenced transcript a new
		// session takes.
		if p := harness.RenderPreamble(items, from, 0); !strings.Contains(p, "[user] "+c.want[0].text) {
			t.Errorf("the preamble of Carry(%s) does not hold its prompt:\n%s", c.ref, p)
		}
	}

	// ForkSource names the session of each, in the directory it ran in.
	for _, c := range []struct {
		ref  Ref
		want ForkSource
	}{
		{Ref{SourceClaude, session}, ForkSource{Harness: harness.Claude, Session: session, Cwd: w.plain}},
		{Ref{SourceCodex, thread}, ForkSource{Harness: harness.Codex, Session: thread, Cwd: w.plain}},
	} {
		got, err := ix.ForkSource(testCtx(t), c.ref)
		if err != nil || got != c.want {
			t.Errorf("ForkSource(%s) = %+v, %v; want %+v", c.ref, got, err, c.want)
		}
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
	fresh := w.record(w.main, "no session yet")
	if _, err := ix.ForkSource(testCtx(t), Ref{SourceDevtools, fresh}); !errors.Is(err, ErrNotForkable) {
		t.Errorf("ForkSource of a conversation without a session = %v, want ErrNotForkable", err)
	}
	for _, ref := range []Ref{{SourceClaude, store.NewID()}, {SourceDevtools, store.NewID()}} {
		if _, err := ix.ForkSource(testCtx(t), ref); !errors.Is(err, ErrNotFound) {
			t.Errorf("ForkSource(%s) = %v, want ErrNotFound", ref, err)
		}
		if _, _, err := ix.Carry(testCtx(t), ref, 1<<10); !errors.Is(err, ErrNotFound) {
			t.Errorf("Carry(%s) = %v, want ErrNotFound", ref, err)
		}
	}
}

func TestCarryOfALongClaudeSessionKeepsItsNewestTurnsWhereAReadStopsBeforeThem(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()
	// Thirty turns, each with a tool result of 4 KiB that is never carried,
	// and a last turn that corrects the ones before it. The tail Carry reads
	// is made small, so that the session is longer than it, as a session
	// past claudeCarryTail is.
	var lines []string
	for n := range 30 {
		lines = append(lines,
			userLine(t, w.plain, "main", fmt.Sprintf("step %d", n)),
			assistantLine(t, w.plain, "main", map[string]any{"type": "text", "text": fmt.Sprintf("did step %d", n)}),
			jsonLine(t, map[string]any{"type": "user", "isSidechain": false, "toolUseResult": strings.Repeat("r", 4<<10),
				"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "t", "content": "ok"}}}}),
		)
	}
	lines = append(lines,
		userLine(t, w.plain, "main", "correction: use tabs, never spaces"),
		assistantLine(t, w.plain, "main", map[string]any{"type": "text", "text": "Tabs from now on."}),
	)
	session := store.NewID()
	path := writeSession(t, w.home, "-plain", session, lines...)
	ix.carryTail = 16 << 10

	// A read of the session's start within the same bound stops long
	// before the correction: what Carry read before it read the tail.
	head, err := ReadClaude(path, ReadBounds{Bytes: ix.carryTail, Text: int(ix.carryTail)})
	if err != nil {
		t.Fatal(err)
	}
	if !head.Cut || strings.Contains(fmt.Sprint(head.Turns), "correction") {
		t.Fatalf("the start of the session holds the correction (cut %v); the test needs a longer session", head.Cut)
	}

	items, from, err := ix.Carry(testCtx(t), Ref{SourceClaude, session}, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	users := userTexts(items)
	if from != harness.Claude || len(users) < 2 || len(users) > 10 || users[len(users)-1] != "correction: use tabs, never spaces" {
		t.Fatalf("the carry of the session's tail is from %q with the user messages %q, want its newest turns", from, users)
	}
	if last := items[len(items)-1]; last.Text != "Tabs from now on." {
		t.Fatalf("the last item carried is %+v, want the answer to the correction", last)
	}
	if items[0].ID != carryLeftID || items[0].Text != carryLeftSome || items[1].Type != harness.ItemUser {
		t.Fatalf("the carry does not begin with the item that says earlier turns were left out, then a whole turn: %+v, %+v", items[0], items[1])
	}
}

func TestCarryOfALongCodexThreadPagesItsNewestTurnsFirstAndStopsOnceTheyFill(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()
	thread := w.codexThread(w.plain, "a long codex thread")
	for n := range 200 {
		turn := fmt.Sprintf("t%d", n)
		w.codex.items[thread] = append(w.codex.items[thread],
			harness.Item{ID: turn + "-u", Turn: turn, Type: harness.ItemUser, Text: fmt.Sprintf("step %d %s", n, strings.Repeat("s", 200))},
			harness.Item{ID: turn + "-a", Turn: turn, Type: harness.ItemAgent, Text: fmt.Sprintf("did step %d", n), Phase: harness.PhaseFinal},
		)
	}
	items, from, err := ix.Carry(testCtx(t), Ref{SourceCodex, thread}, 8<<10)
	if err != nil {
		t.Fatal(err)
	}
	users := userTexts(items)
	if from != harness.Codex || len(users) < 2 || !strings.HasPrefix(users[len(users)-1], "step 199 ") {
		t.Fatalf("the carry of the thread is from %q with %d user messages, the last %.20q; want its newest turns", from, len(users), users[len(users)-1])
	}
	if items[0].ID != carryLeftID || items[0].Text != carryLeftSome || items[1].Type != harness.ItemUser {
		t.Fatalf("the carry does not begin with the item that says earlier turns were left out, then a whole turn: %+v, %+v", items[0], items[1])
	}
	if w.codex.reads != 1 {
		t.Fatalf("the carry read the thread %d times, want once", w.codex.reads)
	}
}

func TestForkSourceOfACodexThreadAsksForNoneOfItsTurns(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()
	thread := w.codexThread(w.plain, "a codex thread")
	w.codex.items[thread] = []harness.Item{{ID: "1", Turn: "t1", Type: harness.ItemUser, Text: "probe it"}}
	got, err := ix.ForkSource(testCtx(t), Ref{SourceCodex, thread})
	if err != nil || got != (ForkSource{Harness: harness.Codex, Session: thread, Cwd: w.plain}) {
		t.Fatalf("ForkSource = %+v, %v", got, err)
	}
	if w.codex.reads != 0 || w.codex.threadReads != 1 {
		t.Fatalf("the fork's lookup asked for turns %d times and for the thread %d times, want 0 and 1", w.codex.reads, w.codex.threadReads)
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

func TestATailReadOfAClaudeSessionKeepsALineThatBeginsAtTheCutAndLeavesOutOneCutInside(t *testing.T) {
	w := newWorkspace(t)
	one, two, three := userLine(t, w.plain, "main", "one"), userLine(t, w.plain, "main", "two"), userLine(t, w.plain, "main", "three")
	path := writeSession(t, w.home, "-plain", store.NewID(), one, two, three)
	prompts := func(bytes int) []string {
		t.Helper()
		ct, err := ReadClaude(path, ReadBounds{Bytes: int64(bytes), Text: bytes, Tail: true})
		if err != nil {
			t.Fatal(err)
		}
		if !ct.Cut {
			t.Fatalf("a tail of %d bytes of a longer session is not cut", bytes)
		}
		var out []string
		for _, turn := range ct.Turns {
			out = append(out, turn.User)
		}
		return out
	}
	whole := len(two) + 1 + len(three) + 1
	if got := prompts(whole); fmt.Sprint(got) != "[two three]" {
		t.Fatalf("a tail that begins with a line gives the prompts %q, want two and three", got)
	}
	if got := prompts(whole - 1); fmt.Sprint(got) != "[three]" {
		t.Fatalf("a tail that begins inside a line gives the prompts %q, want three alone", got)
	}
}
