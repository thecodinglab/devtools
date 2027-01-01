package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/testkit/golden"
)

// The folding examples: what a view must make of a stream of events. Each
// file under testdata/folding is one conversation, written by go test
// -update from the recorded sessions of both harnesses
// (internal/ai/harness/*/testdata/*.events.golden) and from a few made up
// here for what no recording shows. The app of docs/mobile-plan.md, which
// folds the same events in Swift, tests itself against the same files, so
// that the two cannot drift apart unseen:
//
//	{"name": "...", "start": <conv.State>,
//	 "events": [<conv.Event>, ...],
//	 "checkpoints": [{"seq": n, "cut": [ids], "state": <conv.State>}, ...]}
//
// A reader folds the events into start, in order, and after the event of
// each checkpoint's seq holds its state, and its cut items (State.Cut,
// sorted), which are no part of the state's JSON. The last checkpoint is
// after the last event.

type foldingFile struct {
	Name        string
	Start       conv.State
	Events      []conv.Event
	Checkpoints []checkpoint
}

type checkpoint struct {
	Seq   uint64     `json:"seq"`
	Cut   []string   `json:"cut"`
	State conv.State `json:"state"`
}

// foldAll folds the events of f and sets its checkpoints: after every
// request of the harness and every rewind, once in the middle, and at the
// end.
func (f *foldingFile) foldAll() {
	s := f.Start.Clone()
	f.Checkpoints = nil
	for i, ev := range f.Events {
		fold(&s, ev)
		want := i == len(f.Events)/2 || i == len(f.Events)-1 || ev.Kind == conv.KindRewind || ev.Harness != nil && ev.Harness.Request != nil
		if !want {
			continue
		}
		cut := []string{}
		for id := range s.Cut {
			cut = append(cut, id)
		}
		slices.Sort(cut)
		f.Checkpoints = append(f.Checkpoints, checkpoint{Seq: ev.Seq, Cut: cut, State: s.Clone()})
	}
}

// text is the file: one event and one checkpoint per line, so that a
// change shows as the lines it changes.
func (f foldingFile) text(t *testing.T) string {
	t.Helper()
	line := func(v any) string {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	var b strings.Builder
	b.WriteString("{\"name\":" + line(f.Name) + ",\n\"start\":" + line(f.Start) + ",\n\"events\":[\n")
	for i, ev := range f.Events {
		b.WriteString(line(ev))
		if i < len(f.Events)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("],\n\"checkpoints\":[\n")
	for i, c := range f.Checkpoints {
		b.WriteString(line(c))
		if i < len(f.Checkpoints)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("]}\n")
	return b.String()
}

// foldingID is the conversation of the examples.
const foldingID = "0f8e6a3c-2b1d-4c5e-9f70-1a2b3c4d5e6f"

// eventLog numbers conversation events as a host does.
type eventLog struct {
	seq    uint64
	events []conv.Event
}

func (l *eventLog) add(ev conv.Event) {
	l.seq++
	ev.Seq = l.seq
	l.events = append(l.events, ev)
}

func (l *eventLog) harness(ev harness.Event) {
	l.add(conv.Event{Kind: conv.KindHarness, Harness: &ev})
}

// recordedFolding is the conversation of a recorded session: its segment,
// the session's events, each At a second after the one before, since the
// goldens drop it, and the status a host would give after each: working
// from the start of a turn, blocked while a request is open, idle after.
func recordedFolding(t *testing.T, name harness.Name, path string) foldingFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var l eventLog
	l.add(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: name}})
	status, turn, open := conv.Idle, false, map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var ev harness.Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		ev.At = at.Add(time.Duration(ev.Seq) * time.Second)
		l.harness(ev)
		switch {
		case ev.Turn != nil:
			turn = ev.Turn.Phase == harness.TurnStarted
		case ev.Request != nil:
			open[ev.Request.ID] = true
		case ev.Resolved != nil:
			delete(open, ev.Resolved.ID)
		}
		now := conv.Idle
		switch {
		case len(open) > 0:
			now = conv.Blocked
		case turn:
			now = conv.Working
		}
		if now != status {
			status = now
			l.add(conv.Event{Kind: conv.KindStatus, Status: now})
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return foldingFile{
		Name:   string(name) + "-" + strings.TrimSuffix(filepath.Base(path), ".events.golden"),
		Start:  conv.State{ID: foldingID, Status: conv.Idle, Harness: name},
		Events: l.events,
	}
}

// madeFolding are the examples no recording shows.
func madeFolding() []foldingFile {
	item := func(id string, typ harness.ItemType, state harness.ItemState, text string) harness.Item {
		return harness.Item{ID: id, Turn: "t1", Type: typ, State: state, Text: text}
	}
	delta := func(id string, f harness.DeltaField, text string) harness.Event {
		return harness.Event{Kind: harness.KindDelta, At: at, Delta: &harness.Delta{Item: id, Field: f, Text: text}}
	}
	put := func(it harness.Item) harness.Event { return harness.Event{Kind: harness.KindItem, At: at, Item: &it} }
	turn := func(tn harness.Turn, when time.Time) harness.Event {
		return harness.Event{Kind: harness.KindTurn, At: when, Turn: &tn}
	}
	notice := func(code, text string) harness.Event {
		return harness.Event{Kind: harness.KindNotice, At: at, Notice: &harness.Notice{Level: harness.NoticeWarn, Code: code, Text: text}}
	}
	usage := &harness.Usage{In: 10, Out: 2, ContextUsed: 12, ContextMax: 200000}
	start := conv.State{ID: foldingID, Seq: 0, Status: conv.Idle, Title: "Glaze presets", Harness: harness.Claude,
		Session: harness.SessionInfo{Harness: harness.Claude, ID: "s1", Cwd: "/w", Model: "claude-opus-5-5"},
		Items:   []harness.Item{item("u0", harness.ItemUser, harness.ItemDone, "Earlier"), item("a0", harness.ItemAgent, harness.ItemDone, "Yes.")},
		History: 2, Omitted: 40, Segments: []conv.Segment{{Harness: harness.Claude, Model: "claude-opus-5-5", Reported: true}}}

	// Text that comes in pieces, for each field; pieces of an unknown item
	// and of an unknown field go nowhere; a later snapshot replaces both.
	var deltas eventLog
	deltas.harness(put(item("a1", harness.ItemAgent, harness.ItemRunning, "The ")))
	deltas.harness(delta("a1", harness.FieldText, "race ä"))
	deltas.harness(put(item("r1", harness.ItemReasoning, harness.ItemRunning, "")))
	deltas.harness(delta("r1", harness.FieldThinking, "Two imports share it."))
	deltas.harness(put(item("c1", harness.ItemCommand, harness.ItemRunning, "")))
	deltas.harness(delta("c1", harness.FieldOutput, "ok\n"))
	deltas.harness(delta("c1", harness.FieldOutput, "\x1b[31mFAIL\x1b[0m\n"))
	deltas.harness(delta("nobody", harness.FieldText, "lost"))
	deltas.harness(delta("a1", "later", "lost"))
	deltas.harness(put(item("a1", harness.ItemAgent, harness.ItemDone, "The race is gone.")))
	deltas.harness(put(item("c1", harness.ItemCommand, harness.ItemDone, "")))

	// What the host marks cut, and whole again.
	var cuts eventLog
	a1, c1 := item("a1", harness.ItemAgent, harness.ItemRunning, "long"), item("c1", harness.ItemCommand, harness.ItemRunning, "")
	d := delta("c1", harness.FieldOutput, "more")
	cuts.add(conv.Event{Kind: conv.KindHarness, Truncated: true, Harness: &harness.Event{Kind: harness.KindItem, At: at, Item: &a1}})
	cuts.harness(put(c1))
	cuts.add(conv.Event{Kind: conv.KindHarness, Truncated: true, Harness: &d})
	cuts.harness(put(item("a1", harness.ItemAgent, harness.ItemDone, "whole")))
	cuts.harness(delta("c1", harness.FieldOutput, " and more"))

	// A request asked again under its id takes the last place; an unknown
	// one resolved changes nothing; a segment drops what is open.
	var requests eventLog
	ask := func(id, title, token string) harness.Event {
		return harness.Event{Kind: harness.KindRequest, At: at, Request: &harness.Request{ID: id, Kind: harness.RequestApproval, Title: title, Token: token, Decisions: []string{"allow", "deny"}}}
	}
	requests.add(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	requests.harness(ask("1", "Run it?", "00000000000000000000000000000001"))
	requests.harness(ask("2", "Write it?", "00000000000000000000000000000002"))
	requests.harness(ask("1", "Run it now?", "00000000000000000000000000000003"))
	requests.harness(harness.Event{Kind: harness.KindResolved, At: at, Resolved: &harness.Resolved{ID: "9"}})
	requests.harness(harness.Event{Kind: harness.KindResolved, At: at, Resolved: &harness.Resolved{ID: "2"}})
	requests.add(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 42}})

	// The host's own: title, queue, a switch and a restart. The first keeps
	// neither usage nor limit nor the failure of the tools; the second,
	// the same harness again, keeps usage and limit. The first model the
	// new session reports is the segment's; a later one is not.
	var hostly eventLog
	session := func(name harness.Name, model string) harness.Event {
		return harness.Event{Kind: harness.KindSession, At: at, Session: &harness.SessionInfo{Harness: name, ID: "s2", Cwd: "/w", Model: model}}
	}
	use := harness.Event{Kind: harness.KindUsage, At: at, Usage: usage}
	full := harness.Event{Kind: harness.KindLimit, At: at, Limit: &harness.Limit{UsedPercent: 91, Window: 5 * time.Hour, ResetsAt: at.Add(time.Hour), Name: "five_hour"}}
	hostly.add(conv.Event{Kind: conv.KindTitle, Title: "Glaze presets from a file"})
	hostly.add(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "r1", Text: "Then the changelog."}, {Ref: "r2", Text: "Then commit."}}})
	hostly.harness(use)
	hostly.harness(full)
	hostly.harness(notice(harness.NoticeMCPFailed, strings.Repeat("é", conv.MCPFailedMax/2)+"x"))
	hostly.harness(notice(harness.NoticeStalled, "5m0s"))
	hostly.add(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, Model: "luna", AtItem: 42,
		Carried: &harness.Carried{Turns: 12, Dropped: 3, Tokens: 40000, Budget: 60000}}})
	hostly.harness(session(harness.Codex, "gpt-6-luna"))
	hostly.harness(session(harness.Codex, "gpt-6.3-astra"))
	hostly.harness(use)
	hostly.harness(full)
	hostly.add(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 42, Restarted: true}})
	hostly.add(conv.Event{Kind: conv.KindQueue})

	// A limit: a failure marks it reached and keeps a reset that has not
	// passed; a turn that ends ok marks it gone, and one that then tells
	// nothing leaves none.
	var limits eventLog
	failed := harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Class: harness.ErrLimit, Err: "429"}
	ok := harness.Turn{ID: "t2", Phase: harness.TurnEnded, Status: harness.TurnOK}
	limits.harness(turn(harness.Turn{ID: "t1", Phase: harness.TurnStarted}, at))
	limits.harness(turn(failed, at))
	limits.harness(turn(harness.Turn{ID: "t2", Phase: harness.TurnStarted}, at))
	limits.harness(turn(ok, at))
	limits.harness(full)
	limits.harness(turn(failed, at.Add(time.Minute)))
	limits.harness(turn(failed, at.Add(2*time.Hour)))

	// A rewind inside the items held, and one before them.
	var rewinds eventLog
	rewinds.harness(put(item("u1", harness.ItemUser, harness.ItemDone, "Add presets")))
	rewinds.harness(put(item("a1", harness.ItemAgent, harness.ItemDone, "Done.")))
	rewinds.add(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 44}})
	rewinds.harness(put(item("u2", harness.ItemUser, harness.ItemDone, "And a preview")))
	rewinds.add(conv.Event{Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: "a1"}})
	rewinds.harness(put(item("u3", harness.ItemUser, harness.ItemDone, "Another way")))
	rewinds.add(conv.Event{Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: "gone"}})

	// What an older or a newer host may send: notices, statuses and items
	// that change nothing the state holds, or that a view has no word for.
	var plain eventLog
	plain.harness(harness.Event{Kind: harness.KindStatus, At: at, Status: &harness.Status{State: harness.StatusRetrying, Text: "retrying"}})
	plain.harness(notice(harness.NoticeStalled, "5m0s"))
	plain.harness(notice(harness.NoticeStallCleared, ""))
	plain.harness(notice("later", "a code of a later version"))
	plain.harness(put(harness.Item{ID: "x1", Type: "later", State: "later", Text: "a type of a later version"}))
	plain.add(conv.Event{Kind: conv.KindStatus, Status: conv.Ended})

	made := func(name string, l eventLog) foldingFile {
		return foldingFile{Name: name, Start: start, Events: l.events}
	}
	return []foldingFile{made("made-deltas", deltas), made("made-cut", cuts), made("made-requests", requests), made("made-host", hostly),
		made("made-limit", limits), made("made-rewind", rewinds), made("made-plain", plain)}
}

// TestTheRecordedConversationsFoldAsTheirExamplesSay writes and checks the
// folding examples, and folds each file as it was read back, so that what
// JSON loses would show.
func TestTheRecordedConversationsFoldAsTheirExamplesSay(t *testing.T) {
	files := madeFolding()
	recorded := 0
	for _, name := range harness.Names {
		paths, err := filepath.Glob(filepath.Join("..", "harness", string(name), "testdata", "*.events.golden"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			files = append(files, recordedFolding(t, name, p))
			recorded++
		}
	}
	if recorded < 47 {
		t.Fatalf("found only %d recorded sessions", recorded)
	}
	dir := filepath.Join("testdata", "folding")
	names := map[string]bool{}
	for _, f := range files {
		names[f.Name+".json"] = true
		f.foldAll()
		got, path := f.text(t), filepath.Join(dir, f.Name+".json")
		if golden.Updating() {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%v (run go test -update to write it)", err)
			continue
		}
		if msg, ok := golden.Diff(string(want), got); !ok {
			t.Errorf("%s: %s", path, msg)
			continue
		}
		var back foldingFile
		if err := json.Unmarshal(want, &back); err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		back.foldAll()
		if again := back.text(t); again != got {
			msg, _ := golden.Diff(got, again)
			t.Errorf("%s folds to something else once it was read back: %s", path, msg)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !names[e.Name()] {
			t.Errorf("%s is no example any more: remove it", e.Name())
		}
	}
}
