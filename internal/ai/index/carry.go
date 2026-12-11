package index

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"unicode/utf8"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/store"
)

// Continuing another conversation (section 7 of the plan, the continue_from
// and fork of conversation_spawn; section 5 for the carried context). A
// spawn that continues a conversation either carries its newest turns into
// the new one (Carry), which works across harnesses and for any source, or
// forks its harness session inside the harness (ForkSource names it),
// which keeps everything the session holds but stays in that harness.
//
// Carry gives the turns as items, as harness.CarryItem shapes them, for
// harness.RenderPreamble to fence and label as untrusted: the items of a
// devtools conversation come from its item log, each item at its last
// entry, as the host's switch reads that log; a Claude session or a Codex
// thread is grouped into turns as Read groups it in transcript mode
// (turnsBuilder) and turned into user, agent and tool items. Reasoning,
// plans and tool output are never carried; a tool is its name and a brief
// of its input.
//
// A foreign source is read from its newest turns back, since those are
// what a continuation must not lose, where a Read reads from the oldest
// so that every turn keeps its number: of a Claude session the lines that
// begin within the last claudeCarryTail bytes of its file (ReadClaude's
// Tail), of a Codex thread its pages of turns newest first until the
// parts they hold would fill the bound (codex's ReadNewest), within the
// bounds of a Read of the thread. A source read from a point after its
// start counts as cut: the items kept begin with a whole turn, and the
// first item says that earlier turns were left out, without a count.
//
// The bound is on the JSON of the items (each item's encoding with
// encoding/json's defaults, and a comma), since they travel in a spawn
// spec that store.MaxSpawnSpec bounds, and JSON escapes can make a text
// up to six times longer. The oldest items go first; the items kept begin
// with a whole turn where one fits, and a first item, a compaction, says
// how many earlier turns were left out. A single message larger than half
// the bound is cut at its start, so that the newest turn is never lost to
// one long message; any other item that large (a file change of very many
// lines) is left out of its turn.

// ErrNotForkable is the error of ForkSource for a devtools conversation
// whose latest segment has no harness session yet: its harness has not
// reported one, so there is nothing to fork.
var ErrNotForkable = errors.New("index: no harness session to fork")

// The bounds of Carry. carryMarkRoom is the part of the bound kept for
// the first item that says how many turns were left out; carryMinCut the
// least room for which a long item is cut rather than left out.
// claudeCarryTail is what Carry reads of the end of a Claude session, both
// as bytes of the file and as bytes of text kept, so that the text bound
// never stops the read before the file's end: 16 MiB, the text a Read
// keeps of a session (claudeReadText), and more than thirty times the
// largest carry a spawn takes. carryCompact is the least number of items
// replaced by a later copy that a carryWindow lets pile up before it
// compacts its items.
const (
	carryMarkRoom   = 512
	carryMinCut     = 256
	claudeCarryTail = 16 << 20
	carryCompact    = 64
)

// The words of the first carried item, a compaction, when turns were left
// out, and of a message cut at its start. They go to the harness, never
// to the screen.
const (
	carryLeftOut = "The %d earliest turns of the conversation this one continues are not carried here: " +
		"they did not fit. Only the turns below are."
	carryLeftSome = "The earlier turns of the conversation this one continues are not carried here: " +
		"they did not fit. Only the turns below are."
	carryCutText = "[the start of this message was cut to fit]\n"
	carryLeftID  = "devtools-left-out"
)

// ForkSource is the harness session a fork of a conversation starts from:
// its harness, its id there, and the directory it ran in as recorded, ""
// when that is not known.
type ForkSource struct {
	Harness harness.Name
	Session string
	Cwd     string
}

// ForkSource looks up the harness session a fork of ref starts from,
// writing nothing: for a devtools conversation, the session of its latest
// segment (ErrNotForkable when that has none yet) and its record's
// directory, or for a Claude session the directory its file records, which
// must be found; for a Claude session, the session itself, in the first cwd
// its file records; for a Codex thread, the thread, read through an
// app-server of the index's own within the index's bound, in its cwd:
// thread/read alone, never a page of its turns. A
// conversation that is not on this machine is ErrNotFound (for Codex, the
// app-server's error).
func (ix *Index) ForkSource(ctx context.Context, ref Ref) (ForkSource, error) {
	ix.init()
	if err := ref.Valid(); err != nil {
		return ForkSource{}, err
	}
	switch ref.Source {
	case SourceDevtools:
		r, err := ix.record(ref.ID)
		if err != nil {
			return ForkSource{}, err
		}
		last, ok := r.Last()
		if !ok || last.HarnessSession == "" || !last.Harness.Valid() {
			return ForkSource{}, fmt.Errorf("%w: devtools:%s has not reported the session of its harness yet", ErrNotForkable, ref.ID)
		}
		fs := ForkSource{Harness: last.Harness, Session: last.HarnessSession, Cwd: r.Cwd}
		if fs.Harness == harness.Claude {
			// Claude finds a session only under the project directory of
			// the cwd it ran in, which its file records; the record's own
			// directory may have moved since (a resume in another one).
			cs, err := ix.ForkSource(ctx, Ref{Source: SourceClaude, ID: fs.Session})
			if err != nil {
				return ForkSource{}, fmt.Errorf("the claude session of devtools:%s: %w", ref.ID, err)
			}
			if cs.Cwd != "" {
				fs.Cwd = cs.Cwd
			}
		}
		return fs, nil
	case SourceClaude:
		path, err := ix.claude.find(ref.ID)
		if err != nil {
			return ForkSource{}, err
		}
		ix.claude.lock(context.Background()) // Background never ends: the wait cannot fail
		s, _ := ix.claude.light(path)
		ix.claude.unlock()
		return ForkSource{Harness: harness.Claude, Session: ref.ID, Cwd: s.Cwd}, nil
	default:
		t, err := ix.codexThread(ctx, ref.ID)
		if err != nil {
			return ForkSource{}, err
		}
		return ForkSource{Harness: harness.Codex, Session: ref.ID, Cwd: t.Cwd}, nil
	}
}

// Carry returns the newest turns of the conversation ref as items whose
// JSON takes at most max bytes (see the comment at the top of the file),
// oldest first, and the harness that held them: for a devtools
// conversation the harness of every segment they come from when that is
// one, "" when it is more than one; claude or codex for their own
// sessions. A max too small for any item gives none. A conversation that
// is not on this machine is ErrNotFound (for Codex, the app-server's
// error). It writes nothing.
func (ix *Index) Carry(ctx context.Context, ref Ref, max int) ([]harness.Item, harness.Name, error) {
	ix.init()
	if err := ref.Valid(); err != nil {
		return nil, "", err
	}
	w := newCarryWindow(max)
	switch ref.Source {
	case SourceDevtools:
		r, err := ix.record(ref.ID)
		if err != nil {
			return nil, "", err
		}
		err = ix.Dir.ScanItems(ref.ID, func(e store.Entry) {
			if conv.IsContinuedNotice(e.Item) || !carried(e.Item.Type) {
				return
			}
			h := harness.Name("")
			if e.Segment >= 0 && e.Segment < len(r.Segments) {
				h = r.Segments[e.Segment].Harness
			}
			w.add(harness.CarryItem(e.Item), h)
		})
		if err != nil {
			return nil, "", err
		}
	case SourceClaude:
		path, err := ix.claude.find(ref.ID)
		if err != nil {
			return nil, "", err
		}
		tail := ix.claudeTail()
		ct, err := ReadClaude(path, ReadBounds{Bytes: tail, Text: int(tail), Tail: true})
		if err != nil {
			return nil, "", err
		}
		// The read is bounded by its tail, so the builder keeps all of it.
		b := newTurnsBuilder(0, math.MaxInt64)
		addClaude(b, ct)
		w.early = ct.Cut
		turnItems(b, func(it harness.Item) { w.add(it, harness.Claude) })
	case SourceCodex:
		// The pages go on until the parts they hold fill the window: a
		// part counts its text, tool and brief, which its item's JSON
		// holds at least once, so no page that could still be carried is
		// left unread.
		b := newTurnsBuilder(0, math.MaxInt64)
		var got int64
		cut, err := ix.codexNewest(ctx, ref.ID, b, func(items []harness.Item) bool {
			for _, it := range items {
				if p, ok := itemPart(it, harness.Codex); ok {
					got += p.size()
				}
			}
			return got >= int64(w.max)
		})
		if err != nil {
			return nil, "", err
		}
		w.early = cut
		turnItems(b, func(it harness.Item) { w.add(it, harness.Codex) })
	}
	return w.result()
}

// claudeTail is what Carry reads of the end of a Claude session:
// claudeCarryTail, or the tests' own.
func (ix *Index) claudeTail() int64 {
	if ix.carryTail > 0 {
		return ix.carryTail
	}
	return claudeCarryTail
}

// codexThread reads the Codex thread id alone, without its turns, on an
// app-server of the index's own, within codexBudget.
func (ix *Index) codexThread(ctx context.Context, id string) (codex.Thread, error) {
	ctx, cancel := context.WithTimeout(ctx, codexBudget)
	defer cancel()
	th, err := ix.codex().Open(ctx, ix.codexDir())
	if err != nil {
		return codex.Thread{}, err
	}
	defer th.Close()
	return th.Thread(ctx, id)
}

// codexNewest adds the newest turns of the Codex thread id to b, read
// newest first until enough says so (codex's ReadNewest), on an
// app-server of the index's own, within codexBudget. cut reports that the
// turns do not reach back to the thread's first, or that one of them lost
// its items to a bound.
func (ix *Index) codexNewest(ctx context.Context, id string, b *turnsBuilder, enough func([]harness.Item) bool) (cut bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, codexBudget)
	defer cancel()
	th, err := ix.codex().Open(ctx, ix.codexDir())
	if err != nil {
		return false, err
	}
	defer th.Close()
	_, items, cut, err := th.ReadNewest(ctx, id, enough)
	if err != nil {
		return false, err
	}
	for _, it := range items {
		addItem(b, it, harness.Codex)
	}
	return cut, nil
}

// record reads the record of the devtools conversation id; one that does
// not exist is ErrNotFound.
func (ix *Index) record(id string) (*store.Record, error) {
	r, err := ix.Dir.ReadRecord(id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: devtools:%s", ErrNotFound, id)
	}
	return r, err
}

// carried reports whether items of type t are carried: the types
// harness.CarryItem keeps something of.
func carried(t harness.ItemType) bool {
	switch t {
	case harness.ItemUser, harness.ItemAgent, harness.ItemCompaction, harness.ItemCommand, harness.ItemTool,
		harness.ItemMCP, harness.ItemFileChange, harness.ItemWebSearch, harness.ItemSubagent:
		return true
	}
	return false
}

// turnItems gives the turns b kept as items, in order: a user message as
// a user item, an agent text as an agent item (final when the harness
// marked it so), a tool call as a tool item whose Input is its brief. The
// items of turn i have the turn id "carried-<i>" and ids of their own
// under it.
func turnItems(b *turnsBuilder, fn func(harness.Item)) {
	for j, t := range b.turns {
		turn := fmt.Sprintf("carried-%d", b.from+j)
		for k, p := range t.parts {
			it := harness.Item{ID: fmt.Sprintf("%s-%d", turn, k), Turn: turn, State: harness.ItemDone}
			switch {
			case p.user:
				it.Type, it.Text = harness.ItemUser, p.text
			case p.tool != "":
				it.Type, it.Tool, it.Input = harness.ItemTool, p.tool, p.brief
			default:
				it.Type, it.Text = harness.ItemAgent, p.text
				if p.final {
					it.Phase = harness.PhaseFinal
				}
			}
			fn(it)
		}
	}
}

// carryWindow keeps the newest items whose sizes (itemSize) add up to at
// most its bound, as they are added oldest first: an item added again
// under its id replaces the earlier one, and the oldest go while the sum
// is over the bound. A replaced copy is cleared at once and leaves an
// empty slot, and once there are more such slots than live items, and at
// least carryCompact, the items are compacted: so however often an item
// is logged again behind one that stays, its memory is the bound, the ids
// it keeps and at most as many slots again.
type carryWindow struct {
	max   int
	items []windowItem
	base  int            // the number of the first of items, counting from the first added or the last compaction
	at    map[string]int // the number of the copy kept of each id
	size  int
	gone  int // the slots of items that a later copy replaced
	// left counts the user messages left out, cut whether part of the
	// conversation went, early whether the source was read from a point
	// after its start.
	left  int
	cut   bool
	early bool
}

// windowItem is one item of a carryWindow, of the harness h, n bytes;
// gone is set, and the rest cleared, once a later copy of it replaced it.
type windowItem struct {
	it   harness.Item
	h    harness.Name
	n    int
	gone bool
}

// newCarryWindow returns a window of max bytes, less the room of the
// item that says how many turns were left out when max is large enough to
// spare it.
func newCarryWindow(max int) *carryWindow {
	if max >= 4*carryMarkRoom {
		max -= carryMarkRoom
	}
	return &carryWindow{max: max, at: map[string]int{}}
}

// add adds it, of the harness h, as the newest item.
func (w *carryWindow) add(it harness.Item, h harness.Name) {
	n := itemSize(it)
	if n > w.max/2 {
		var ok bool
		if it, n, ok = cutItem(it, w.max/2); !ok {
			// Nothing of it fits: a tool call is one line of its turn,
			// which goes on without it, and a message is left out only
			// when the bound is too small for any.
			return
		}
	}
	if it.ID != "" {
		if i, ok := w.at[it.ID]; ok && i >= w.base {
			if old := &w.items[i-w.base]; !old.gone {
				w.size -= old.n
				*old = windowItem{gone: true}
				w.gone++
			}
		}
		w.at[it.ID] = w.base + len(w.items)
	}
	w.items = append(w.items, windowItem{it: it, h: h, n: n})
	w.size += n
	for w.size > w.max && len(w.items) > 0 {
		w.drop()
	}
	if w.gone >= carryCompact && w.gone > len(w.items)-w.gone {
		w.compact()
	}
}

// compact removes the slots of replaced items and numbers the items kept
// again from 0.
func (w *carryWindow) compact() {
	n := 0
	for _, wi := range w.items {
		if !wi.gone {
			w.items[n] = wi
			n++
		}
	}
	clear(w.items[n:])
	w.items = w.items[:n]
	w.base, w.gone = 0, 0
	clear(w.at)
	for i, wi := range w.items {
		if wi.it.ID != "" {
			w.at[wi.it.ID] = i
		}
	}
}

// drop leaves out the oldest item.
func (w *carryWindow) drop() {
	d := w.items[0]
	if d.gone {
		w.gone--
	} else {
		w.size -= d.n
		w.cut = true
		if d.it.Type == harness.ItemUser {
			w.left++
		}
		if w.at[d.it.ID] == w.base {
			delete(w.at, d.it.ID)
		}
	}
	w.items[0] = windowItem{}
	w.items = w.items[1:]
	w.base++
}

// result returns the items kept and the harness that held them. When
// part of the conversation was left out, the items begin at the first
// user message kept, so that the first turn is whole, unless none is
// kept; and a first compaction item says how many turns were left out,
// or only that some were when the source was read from a point after its
// start, within the room newCarryWindow kept for it.
func (w *carryWindow) result() ([]harness.Item, harness.Name, error) {
	var kept []windowItem
	for _, wi := range w.items {
		if !wi.gone {
			kept = append(kept, wi)
		}
	}
	if w.cut || w.early {
		first := -1
		for i, wi := range kept {
			if wi.it.Type == harness.ItemUser {
				first = i
				break
			}
		}
		if first > 0 {
			kept = kept[first:]
		}
	}
	var items []harness.Item
	held := map[harness.Name]bool{}
	for _, wi := range kept {
		items = append(items, wi.it)
		held[wi.h] = true
	}
	if (w.early || w.cut && w.left > 0) && len(items) > 0 {
		text := fmt.Sprintf(carryLeftOut, w.left)
		if w.early {
			text = carryLeftSome
		}
		mark := harness.Item{ID: carryLeftID, Type: harness.ItemCompaction, State: harness.ItemDone, Text: text}
		if itemSize(mark) <= carryMarkRoom {
			items = append([]harness.Item{mark}, items...)
		}
	}
	var from harness.Name
	if len(held) == 1 {
		for h := range held {
			from = h
		}
	}
	return items, from, nil
}

// itemSize is the bytes it takes in a JSON array: its encoding and a
// comma.
func itemSize(it harness.Item) int {
	b, err := json.Marshal(it)
	if err != nil {
		return int(^uint(0) >> 1) // never fits
	}
	return len(b) + 1
}

// cutItem cuts the text of it at its start, behind carryCutText, until
// its size is at most limit, and returns it with its size. Only a
// message, a summary and a subagent's task have a text to cut; other items
// and a limit below carryMinCut are not cut (ok false).
func cutItem(it harness.Item, limit int) (harness.Item, int, bool) {
	switch it.Type {
	case harness.ItemUser, harness.ItemAgent, harness.ItemCompaction, harness.ItemSubagent:
	default:
		return it, 0, false
	}
	if limit < carryMinCut {
		return it, 0, false
	}
	text := it.Text
	for range 8 {
		n := itemSize(it)
		if n <= limit {
			return it, n, true
		}
		// The text shrinks in proportion to the encoding, and by a tenth
		// more, so that escapes that cluster in its end are caught up
		// with in a round or two.
		keep := len(text) * limit / n * 9 / 10
		if keep <= 0 || keep >= len(text) {
			break
		}
		text = text[len(text)-keep:]
		for len(text) > 0 && !utf8.RuneStart(text[0]) {
			text = text[1:]
		}
		it.Text = carryCutText + strings.TrimLeft(text, "\n")
	}
	if n := itemSize(it); n <= limit {
		return it, n, true
	}
	return it, 0, false
}
