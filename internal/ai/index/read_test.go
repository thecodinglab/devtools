package index

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// logItems writes the entries of a devtools conversation's item log.
func (w *workspace) logItems(id string, entries ...store.Entry) {
	w.t.Helper()
	l, err := w.state.OpenItemLog(id)
	if err != nil {
		w.t.Fatal(err)
	}
	defer l.Close()
	for _, e := range entries {
		if err := l.Append(e); err != nil {
			w.t.Fatal(err)
		}
	}
}

// turnEntries are the entries of one turn of segment seg: the prompt, a
// command, commentary and the final answer.
func turnEntries(seg, n int, prompt, answer string) []store.Entry {
	id := func(s string) string { return fmt.Sprintf("%s-%d-%d", s, seg, n) }
	return []store.Entry{
		{Segment: seg, Item: harness.Item{ID: id("u"), Type: harness.ItemUser, State: harness.ItemDone, Text: prompt}},
		{Segment: seg, Item: harness.Item{ID: id("r"), Type: harness.ItemReasoning, State: harness.ItemDone, Text: "thinking it over"}},
		{Segment: seg, Item: harness.Item{ID: id("c"), Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test\n./...", Output: "ok"}},
		{Segment: seg, Item: harness.Item{ID: id("a"), Type: harness.ItemAgent, State: harness.ItemDone, Text: "looking", Phase: harness.PhaseCommentary}},
		{Segment: seg, Item: harness.Item{ID: id("f"), Type: harness.ItemAgent, State: harness.ItemDone, Text: answer, Phase: harness.PhaseFinal}},
	}
}

func read(t *testing.T, ix *Index, ref Ref, opts ReadOptions) Transcript {
	t.Helper()
	tr, err := ix.Read(testCtx(t), ref, opts)
	if err != nil {
		t.Fatalf("Read(%s, %+v): %v", ref, opts, err)
	}
	if !tr.Untrusted {
		t.Fatalf("Read(%s) is not marked untrusted", ref)
	}
	return tr
}

func TestReadCutsAtMaxBytesAndNamesTheNextTurn(t *testing.T) {
	w := newWorkspace(t)
	id := w.record(w.plain, "five turns")
	var entries []store.Entry
	for n := range 5 {
		entries = append(entries, turnEntries(0, n, fmt.Sprintf("question %d %s", n, strings.Repeat("q", 40)), fmt.Sprintf("answer %d %s", n, strings.Repeat("a", 40)))...)
	}
	w.logItems(id, entries...)
	ix := w.index()
	ref := Ref{SourceDevtools, id}

	// Each turn in summary mode is 51 + 49 bytes: 250 bytes hold two.
	tr := read(t, ix, ref, ReadOptions{MaxBytes: 250})
	if !tr.Truncated || tr.NextTurn != 2 || len(tr.Turns) != 4 || tr.Turns[3].Turn != 1 {
		t.Fatalf("a read of 250 bytes: %d messages, truncated %v, next turn %d; want turns 0 and 1 and next 2", len(tr.Turns), tr.Truncated, tr.NextTurn)
	}
	var turns []int
	for from := 0; from != 0 || len(turns) == 0; {
		tr = read(t, ix, ref, ReadOptions{MaxBytes: 250, FromTurn: from})
		for _, m := range tr.Turns {
			if m.Role == RoleUser {
				turns = append(turns, m.Turn)
			}
		}
		from = tr.NextTurn
	}
	if !reflect.DeepEqual(turns, []int{0, 1, 2, 3, 4}) {
		t.Fatalf("reading on from each NextTurn gives the turns %v, want every turn once", turns)
	}
	if tr.Truncated {
		t.Fatal("the last read, which reached the end, is truncated")
	}

	// A first turn larger than MaxBytes is cut, so that the read goes
	// on: the next turn is the one after it.
	tr = read(t, ix, ref, ReadOptions{MaxBytes: 60, FromTurn: 3})
	if !tr.Truncated || !tr.TurnCut || tr.NextTurn != 4 || messagesSize(tr.Turns) != 60 || len(tr.Turns) != 2 ||
		!strings.HasPrefix(tr.Turns[0].Text, "question 3") || tr.Turns[1].Text != "answer 3 " {
		t.Fatalf("a read of 60 bytes from turn 3 = %+v, next %d; want turn 3 cut to 60 bytes and next 4", tr.Turns, tr.NextTurn)
	}
	// The last turn cut so has no turn after it to go on from: the read
	// says it was cut, and names no next turn.
	tr = read(t, ix, ref, ReadOptions{MaxBytes: 60, FromTurn: 4})
	if !tr.Truncated || !tr.TurnCut || tr.NextTurn != 0 || messagesSize(tr.Turns) != 60 || !strings.HasPrefix(tr.Turns[0].Text, "question 4") {
		t.Fatalf("a read of 60 bytes from the last turn = %+v, truncated %v, turn cut %v, next %d; want it cut, without a next turn",
			tr.Turns, tr.Truncated, tr.TurnCut, tr.NextTurn)
	}
	// From past the end there is nothing, and nothing is cut.
	tr = read(t, ix, ref, ReadOptions{FromTurn: 9})
	if len(tr.Turns) != 0 || tr.Truncated || tr.NextTurn != 0 {
		t.Fatalf("a read from past the end = %+v", tr)
	}
}

func TestReadOfEachSourceGivesTurnsWithToolBriefs(t *testing.T) {
	w := newWorkspace(t)
	ix := w.index()

	// devtools: two segments, one turn each, the second on codex.
	to := 1
	own := w.record(w.plain, "a devtools conversation",
		store.Segment{Harness: harness.Claude, HarnessSession: "s", ToTurn: &to},
		store.Segment{Harness: harness.Codex, HarnessSession: "t", FromTurn: 1})
	w.logItems(own, append(turnEntries(0, 0, "first", "one"), turnEntries(1, 1, "second", "two")...)...)

	// claude: a prompt, a tool use between two texts.
	session := store.NewID()
	writeSession(t, w.home, "-plain", session,
		titleLine(t, "custom-title", "A claude session"),
		userLine(t, w.plain, "main", "list the files"),
		assistantLine(t, w.plain, "main",
			map[string]any{"type": "text", "text": "I will list them."},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "ls -la"}},
		),
		assistantLine(t, w.plain, "main", map[string]any{"type": "text", "text": "There are three."}),
	)

	// codex: a thread with an MCP call and a file change.
	thread := w.codexThread(w.plain, "A codex thread")
	w.codex.items[thread] = []harness.Item{
		{ID: "1", Turn: "t1", Type: harness.ItemUser, Text: "probe it"},
		{ID: "2", Turn: "t1", Type: harness.ItemMCP, Server: "devtools", Tool: "probe", Input: `{"query":"env"}`},
		{ID: "3", Turn: "t1", Type: harness.ItemFileChange, Files: []harness.File{{Path: "a.go", Op: harness.FileUpdate}, {Path: "b.go", Op: harness.FileAdd}}},
		{ID: "4", Turn: "t1", Type: harness.ItemAgent, Text: "Probed.", Phase: harness.PhaseFinal},
	}

	for _, c := range []struct {
		ref        Ref
		title      string
		transcript []Message
		summary    []Message
	}{
		{
			Ref{SourceDevtools, own}, "a devtools conversation",
			[]Message{
				{Turn: 0, Role: RoleUser, Harness: harness.Claude, Text: "first"},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "looking", Tools: []Tool{{"command", "go test ./..."}}},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "one"},
				{Turn: 1, Role: RoleUser, Harness: harness.Codex, Text: "second"},
				{Turn: 1, Role: RoleAssistant, Harness: harness.Codex, Text: "looking", Tools: []Tool{{"command", "go test ./..."}}},
				{Turn: 1, Role: RoleAssistant, Harness: harness.Codex, Text: "two"},
			},
			[]Message{
				{Turn: 0, Role: RoleUser, Harness: harness.Claude, Text: "first"},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "one"},
				{Turn: 1, Role: RoleUser, Harness: harness.Codex, Text: "second"},
				{Turn: 1, Role: RoleAssistant, Harness: harness.Codex, Text: "two"},
			},
		},
		{
			Ref{SourceClaude, session}, "A claude session",
			[]Message{
				{Turn: 0, Role: RoleUser, Harness: harness.Claude, Text: "list the files"},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "I will list them."},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "There are three.", Tools: []Tool{{"Bash", "ls -la"}}},
			},
			[]Message{
				{Turn: 0, Role: RoleUser, Harness: harness.Claude, Text: "list the files"},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "There are three."},
			},
		},
		{
			Ref{SourceCodex, thread}, "A codex thread",
			[]Message{
				{Turn: 0, Role: RoleUser, Harness: harness.Codex, Text: "probe it"},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Codex, Text: "Probed.", Tools: []Tool{{"mcp__devtools__probe", "env"}, {"file_change", "a.go, b.go"}}},
			},
			[]Message{
				{Turn: 0, Role: RoleUser, Harness: harness.Codex, Text: "probe it"},
				{Turn: 0, Role: RoleAssistant, Harness: harness.Codex, Text: "Probed."},
			},
		},
	} {
		tr := read(t, ix, c.ref, ReadOptions{Mode: ModeTranscript})
		if tr.Title != c.title || !reflect.DeepEqual(tr.Turns, c.transcript) || tr.Truncated || tr.NextTurn != 0 {
			t.Errorf("the transcript of %s = %q\n%+v\ntruncated %v, next %d; want %q\n%+v", c.ref, tr.Title, tr.Turns, tr.Truncated, tr.NextTurn, c.title, c.transcript)
		}
		if tr.Cwd != w.plain || len(tr.Segments) == 0 || tr.Machine == "" {
			t.Errorf("the transcript of %s: cwd %q, segments %+v, machine %q", c.ref, tr.Cwd, tr.Segments, tr.Machine)
		}
		tr = read(t, ix, c.ref, ReadOptions{})
		if !reflect.DeepEqual(tr.Turns, c.summary) {
			t.Errorf("the summary of %s =\n%+v\nwant\n%+v", c.ref, tr.Turns, c.summary)
		}
	}
	if tr := read(t, ix, Ref{SourceDevtools, own}, ReadOptions{}); tr.Machine != "recorded-box" || len(tr.Segments) != 2 {
		t.Errorf("a devtools conversation reads as of machine %q with %d segments, want its record's", tr.Machine, len(tr.Segments))
	}
	if tr := read(t, ix, Ref{SourceClaude, session}, ReadOptions{}); tr.Machine != "testbox" {
		t.Errorf("a claude session reads as of machine %q, want this one's", tr.Machine)
	}
	for _, ref := range []Ref{{SourceDevtools, store.NewID()}, {SourceClaude, store.NewID()}} {
		if _, err := ix.Read(testCtx(t), ref, ReadOptions{}); !errors.Is(err, ErrNotFound) {
			t.Errorf("Read of the missing %s = %v, want ErrNotFound", ref, err)
		}
	}
}

func TestReadRefusesMaxBytesOver256KiB(t *testing.T) {
	w := newWorkspace(t)
	id := w.record(w.plain, "x")
	w.logItems(id, turnEntries(0, 0, "q", "a")...)
	ix := w.index()
	ref := Ref{SourceDevtools, id}
	read(t, ix, ref, ReadOptions{MaxBytes: MaxReadBytes})
	for _, opts := range []ReadOptions{
		{MaxBytes: MaxReadBytes + 1}, {MaxBytes: -1}, {FromTurn: -1}, {Mode: "everything"},
	} {
		if _, err := ix.Read(testCtx(t), ref, opts); !errors.Is(err, ErrBadRead) {
			t.Errorf("Read with %+v = %v, want ErrBadRead", opts, err)
		}
	}
	if _, err := ix.Read(testCtx(t), Ref{SourceClaude, "../x"}, ReadOptions{}); err == nil {
		t.Error("a claude ref with a path in its id was read")
	}
}

func TestACodexThreadTheListerReadOnlyInPartIsTruncated(t *testing.T) {
	w := newWorkspace(t)
	thread := w.codexThread(w.plain, "A long codex thread")
	w.codex.items[thread] = []harness.Item{
		{ID: "1", Turn: "t1", Type: harness.ItemUser, Text: "first"},
		{ID: "2", Turn: "t1", Type: harness.ItemAgent, Text: "one", Phase: harness.PhaseFinal},
	}
	ix := w.index()
	if tr := read(t, ix, Ref{SourceCodex, thread}, ReadOptions{}); tr.Truncated {
		t.Fatalf("a whole thread read as truncated: %+v", tr)
	}
	// A turn past the lister's line bound, or a thread past its read
	// bound, leaves part of the thread out.
	w.codex.readCut[thread] = true
	if tr := read(t, ix, Ref{SourceCodex, thread}, ReadOptions{}); !tr.Truncated || len(tr.Turns) != 2 {
		t.Fatalf("a thread the lister cut = %+v, want its turns, truncated", tr)
	}
}

func TestASteeredMessageStaysInTheTurnItWasSteeredInto(t *testing.T) {
	w := newWorkspace(t)
	// Codex runs a steer in the turn it was sent into: the steering
	// message has that turn's id, between its commentary and its answer.
	thread := w.codexThread(w.plain, "A steered thread")
	w.codex.items[thread] = []harness.Item{
		{ID: "1", Turn: "t1", Type: harness.ItemUser, Text: "fix the parser"},
		{ID: "2", Turn: "t1", Type: harness.ItemAgent, Text: "looking at the lexer", Phase: harness.PhaseCommentary},
		{ID: "3", Turn: "t1", Type: harness.ItemUser, Text: "the tests too"},
		{ID: "4", Turn: "t1", Type: harness.ItemCommand, Command: "go test ./..."},
		{ID: "5", Turn: "t1", Type: harness.ItemAgent, Text: "fixed, tests pass", Phase: harness.PhaseFinal},
		{ID: "6", Turn: "t2", Type: harness.ItemUser, Text: "thanks"},
		{ID: "7", Turn: "t2", Type: harness.ItemAgent, Text: "you are welcome", Phase: harness.PhaseFinal},
	}
	// Claude runs a steer as a turn of its own, whose user message can
	// come between the items of the turn before; a devtools log holds the
	// items as they came.
	id := w.record(w.plain, "a steered conversation")
	w.logItems(id,
		store.Entry{Item: harness.Item{ID: "u1", Turn: "c1", Type: harness.ItemUser, Text: "fix the parser"}},
		store.Entry{Item: harness.Item{ID: "a1", Turn: "c1", Type: harness.ItemAgent, Text: "looking at the lexer"}},
		store.Entry{Item: harness.Item{ID: "u2", Turn: "c2", Type: harness.ItemUser, Text: "the tests too"}},
		store.Entry{Item: harness.Item{ID: "f1", Turn: "c1", Type: harness.ItemAgent, Text: "fixed the parser"}},
		store.Entry{Item: harness.Item{ID: "f2", Turn: "c2", Type: harness.ItemAgent, Text: "tests pass"}},
	)
	ix := w.index()

	tr := read(t, ix, Ref{SourceCodex, thread}, ReadOptions{})
	want := []Message{
		{Turn: 0, Role: RoleUser, Harness: harness.Codex, Text: "fix the parser"},
		{Turn: 0, Role: RoleUser, Harness: harness.Codex, Text: "the tests too"},
		{Turn: 0, Role: RoleAssistant, Harness: harness.Codex, Text: "fixed, tests pass"},
		{Turn: 1, Role: RoleUser, Harness: harness.Codex, Text: "thanks"},
		{Turn: 1, Role: RoleAssistant, Harness: harness.Codex, Text: "you are welcome"},
	}
	if !reflect.DeepEqual(tr.Turns, want) {
		t.Fatalf("the summary of a steered codex turn =\n%+v\nwant\n%+v", tr.Turns, want)
	}
	tr = read(t, ix, Ref{SourceCodex, thread}, ReadOptions{Mode: ModeTranscript})
	want = []Message{
		{Turn: 0, Role: RoleUser, Harness: harness.Codex, Text: "fix the parser"},
		{Turn: 0, Role: RoleAssistant, Harness: harness.Codex, Text: "looking at the lexer"},
		{Turn: 0, Role: RoleUser, Harness: harness.Codex, Text: "the tests too"},
		{Turn: 0, Role: RoleAssistant, Harness: harness.Codex, Text: "fixed, tests pass", Tools: []Tool{{"command", "go test ./..."}}},
		{Turn: 1, Role: RoleUser, Harness: harness.Codex, Text: "thanks"},
		{Turn: 1, Role: RoleAssistant, Harness: harness.Codex, Text: "you are welcome"},
	}
	if !reflect.DeepEqual(tr.Turns, want) {
		t.Fatalf("the transcript of a steered codex turn =\n%+v\nwant\n%+v", tr.Turns, want)
	}
	if tr = read(t, ix, Ref{SourceCodex, thread}, ReadOptions{FromTurn: 1}); len(tr.Turns) != 2 || tr.Turns[0].Text != "thanks" {
		t.Fatalf("a read from turn 1 = %+v, want the turn after the steered one", tr.Turns)
	}

	tr = read(t, ix, Ref{SourceDevtools, id}, ReadOptions{})
	want = []Message{
		{Turn: 0, Role: RoleUser, Harness: harness.Claude, Text: "fix the parser"},
		{Turn: 0, Role: RoleAssistant, Harness: harness.Claude, Text: "fixed the parser"},
		{Turn: 1, Role: RoleUser, Harness: harness.Claude, Text: "the tests too"},
		{Turn: 1, Role: RoleAssistant, Harness: harness.Claude, Text: "tests pass"},
	}
	if !reflect.DeepEqual(tr.Turns, want) {
		t.Fatalf("the summary of a claude steer in a devtools log =\n%+v\nwant\n%+v", tr.Turns, want)
	}
}

func TestTheTurnsOfALogLongerThanAReadKeepTheirNumbers(t *testing.T) {
	if testing.Short() {
		t.Skip("writes an item log of 72 MiB")
	}
	w := newWorkspace(t)
	id := w.record(w.plain, "a long conversation")
	// Two short turns, then answers of 960 KiB each, past 64 MiB in all.
	entries := append(turnEntries(0, 0, "question 0", "answer 0"), turnEntries(0, 1, "question 1", "answer 1")...)
	big := strings.Repeat("a", 960<<10)
	const turns = 72
	for n := 2; n < turns; n++ {
		entries = append(entries, turnEntries(0, n, fmt.Sprintf("question %d", n), big)...)
	}
	w.logItems(id, entries...)
	ix := w.index()
	ref := Ref{SourceDevtools, id}
	for _, from := range []int{0, 1, 2, turns - 1} {
		tr := read(t, ix, ref, ReadOptions{FromTurn: from, MaxBytes: 64})
		if len(tr.Turns) == 0 || tr.Turns[0].Turn != from || tr.Turns[0].Text != fmt.Sprintf("question %d", from) {
			t.Fatalf("a read from turn %d begins with %+v, want question %d", from, tr.Turns[:min(1, len(tr.Turns))], from)
		}
	}
	// A NextTurn taken while the log was short still names its turn.
	tr := read(t, ix, ref, ReadOptions{MaxBytes: 30})
	if tr.NextTurn != 1 {
		t.Fatalf("a read of 30 bytes from the start goes on from %d, want 1", tr.NextTurn)
	}
	if tr = read(t, ix, ref, ReadOptions{FromTurn: tr.NextTurn, MaxBytes: 30}); tr.Turns[0].Text != "question 1" {
		t.Fatalf("the read from its NextTurn begins with %q, want question 1", tr.Turns[0].Text)
	}
}

func TestATranscriptPastWhatAReadKeepsGoesOnFromItsFirstTurnLeftOut(t *testing.T) {
	w := newWorkspace(t)
	id := w.record(w.plain, "five turns")
	var entries []store.Entry
	for n := range 5 {
		entries = append(entries, turnEntries(0, n, fmt.Sprintf("question %d", n), strings.Repeat("a", 1000))...)
	}
	w.logItems(id, entries...)
	ix := w.index()
	// About 1050 bytes a turn: a read keeps three turns of 2500 bytes.
	ix.readKeep = 2500
	ref := Ref{SourceDevtools, id}
	tr := read(t, ix, ref, ReadOptions{MaxBytes: MaxReadBytes})
	if !tr.Truncated || tr.NextTurn != 3 || tr.Turns[len(tr.Turns)-1].Turn != 2 {
		t.Fatalf("a read past what it keeps: last turn %d, truncated %v, next %d; want turns 0 to 2 and next 3",
			tr.Turns[len(tr.Turns)-1].Turn, tr.Truncated, tr.NextTurn)
	}
	tr = read(t, ix, ref, ReadOptions{MaxBytes: MaxReadBytes, FromTurn: tr.NextTurn})
	if tr.Truncated || tr.NextTurn != 0 || len(tr.Turns) != 4 || tr.Turns[0].Text != "question 3" || tr.Turns[3].Turn != 4 {
		t.Fatalf("the read from there = %+v, truncated %v; want turns 3 and 4, whole", tr.Turns, tr.Truncated)
	}
}
