package host

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// Rewinding and forking (section 5 of docs/ai-plan.md, "Rewinding and
// forking"). Both cut the conversation before a user message the user
// chose (the cut), and both go on from a fork of the harness session
// that message went to, cut before it inside the harness
// (harness.Options.Cut: claude's --resume-session-at, codex's thread/fork
// and thread/revert), so that the model knows exactly what came before
// the cut, and the session that went on past it stays as it was in its
// harness. A rewind does this in place; a fork makes a new conversation
// of the cut and leaves this one alone.
//
// The cut is planned from the item log (planCut) before anything
// changes, and by turn, since codex cuts at turns and a turn half kept
// would be no turn of either harness:
//
//   - The cut item must be a user message the log holds. The cut is made
//     before the turn the message ended in, at the message that began
//     that turn: a message steered or taken into a running turn is cut at
//     the turn's own message, and one that was steered into a turn and
//     then ran as a turn of its own (claude starts one that no tool call
//     took in after the turn) is cut at its own turn, the turn it was
//     steered into kept.
//   - The turns that go are the cut turn and every turn logged from the
//     cut on that no message kept began (a compaction's too); a message
//     of no turn logged from the cut on counts as one. The items that go
//     (cutPlan.drop) are those of the turns that go, and those of no turn
//     first logged from the cut on: an item of a kept turn logged later
//     (a background agent that ended after) stays.
//   - The record keeps the segments up to the cut's, that one only when
//     some of its items are kept, and the count of turns less those that
//     go.
//   - The segment the conversation goes on in is of the cut's harness and
//     model. Its session is forked from the cut's session, cut before it,
//     when that session holds something of the conversation before the
//     cut: a kept message of the user went to it, or the segment's session
//     began with history of its own (the first segment of a conversation
//     spawned as a fork or adopted, or a segment that a rewind began).
//     Otherwise (the message opened its session, or it was the first
//     message after a harness came back and carried its catch-up) the new
//     segment starts as a switch to that harness would after the cut
//     (carryFor): a new session with the turns before the cut carried, or
//     the resume of an earlier session that holds nothing past the cut,
//     with a catch-up. So does a fork that the harness cannot cut
//     (harness.ErrNoCut, or any other failure of the fork).
//   - In place, every session that went on past the cut (the cut's, and
//     those of the segments dropped) is marked Stale in the segments kept,
//     and is never resumed again. A fork copies the segments with no
//     session at all: they are the source conversation's.
//
// Until the new segment has had a turn, a start of it (a resume of the
// conversation) forks again from the same session and cut
// (store.Segment.Fork), as a spawned fork does, since the harness may not
// have stored the forked session yet. A fork of a whole conversation
// names no message to cut before, and its source may go on meanwhile: it
// keeps where the source's log stood (SegmentFork.From, After, Logged),
// and is made again cut before the first message the source logged
// since (carryPinned).
//
// A rewind runs as a switch does (switch.go), claiming the conversation
// so that a message or a control call waits for its end: it checks the
// cut, waits for the calls in progress, interrupts a running turn and
// drops the queue when asked to (and is refused otherwise), closes the
// harness and the items it left running, plans the cut, writes the record
// with the segment that goes on (pending until its session has started,
// so that a host that ends meanwhile is resumed into it), cuts the log,
// leaves the items cut out of its state (conv.State.Drop), tells the views
// (conv.KindRewind, after which they take the snapshot) and starts the
// session that goes on. A rewind that cannot cut goes on with the harness
// it had, resumed. The worktree is not touched: files the cut turns
// changed stay as they are. A fork claims the conversation as well, so
// that the log and the record it copies are of one moment.

// cutEntry is what a cut reads of an entry of the item log.
type cutEntry struct {
	id, turn string
	user     bool
	seg      int
}

// readCut reads the whole item log for a cut, in bounded pieces
// (store.Dir.ScanItems), keeping of each entry only what planCut needs.
func (h *Host) readCut() ([]cutEntry, error) {
	var out []cutEntry
	err := h.dir.ScanItems(h.id, func(e store.Entry) {
		out = append(out, cutEntry{id: e.Item.ID, turn: e.Item.Turn, user: e.Item.Type == harness.ItemUser, seg: e.Segment})
	})
	return out, err
}

// cutPlan is a cut of a conversation, as planCut works it out.
type cutPlan struct {
	at       string          // the user message the cut is before; "" for a fork of the whole conversation
	keep     map[string]bool // the items the log keeps: those it held when planned, less drop
	drop     map[string]bool // the items the cut leaves out of the log and the state
	segments []store.Segment // the segments of the conversation after the cut
	turns    int             // the conversation's count of turns after the cut (Record.Turns)
	next     store.Segment   // the segment the conversation goes on in: harness, model, FromTurn and Fork
}

// cutItem is what planCut knows of an item of the log: where it was
// first logged, under which segment and turn, and the turn it was last
// logged in.
type cutItem struct {
	first, seg      int
	firstTurn, turn string
	user            bool
}

// planCut plans the cut of the conversation of r and its log before the
// user message item, or, for a fork (forking) with item "", no cut at
// all: the whole conversation, going on from a fork of its last segment's
// session. It changes neither r nor log. A forking plan copies no
// session into its segments.
func planCut(r *store.Record, log []cutEntry, item string, forking bool) (cutPlan, error) {
	if len(r.Segments) == 0 {
		return cutPlan{}, errors.New("host: the conversation has no segment to cut")
	}
	users := map[int]bool{}
	items := map[string]*cutItem{}
	turnStart := map[string]int{} // the entry each turn was first logged at
	for i, e := range log {
		if e.user {
			users[e.seg] = true
		}
		it := items[e.id]
		if it == nil {
			it = &cutItem{first: i, seg: e.seg, firstTurn: e.turn, user: e.user}
			items[e.id] = it
		}
		if e.turn != "" {
			it.turn = e.turn
			if _, ok := turnStart[e.turn]; !ok {
				turnStart[e.turn] = i
			}
		}
	}
	p := cutPlan{keep: map[string]bool{}, drop: map[string]bool{}}
	if item == "" {
		if !forking {
			return cutPlan{}, fmt.Errorf("%w: no item", conv.ErrNotPrompt)
		}
		p.turns = r.Turns
		p.segments = cloneSegments(r.Segments)
		last := len(p.segments) - 1
		if p.segments[last].ToTurn == nil {
			n := r.Turns
			p.segments[last].ToTurn = &n
		}
		s := r.Segments[last]
		p.next = store.Segment{Harness: s.Harness, Model: s.Model, FromTurn: p.turns}
		switch {
		case s.HarnessSession != "" && !s.Stale && hasTurns(r, last, users):
			p.next.Fork = &store.SegmentFork{Session: s.HarnessSession}
		case s.Fork != nil && !hasTurns(r, last, users):
			f := *s.Fork
			p.next.Fork = &f
		}
		for id := range items {
			p.keep[id] = true
		}
		unshare(p.segments)
		return p, nil
	}

	target := items[item]
	if target == nil || !target.user {
		return cutPlan{}, fmt.Errorf("%w: %q", conv.ErrNotPrompt, item)
	}

	// The cut: the entry the cut turn begins at, or the first message of
	// the turn logged in it or in none, whichever came first; the harness
	// cuts before the turn's first message, steered in early or not.
	turn := target.turn
	cutID, at := item, target.first
	if turn != "" {
		at = turnStart[turn]
		first := true
		for i, e := range log {
			it := items[e.id]
			if it.first != i || !it.user || it.turn != turn {
				continue
			}
			if first {
				cutID, first = e.id, false
			}
			if it.firstTurn == "" || it.firstTurn == turn {
				at = min(at, i)
				break
			}
		}
	}
	k := log[at].seg
	if k < 0 || k >= len(r.Segments) {
		return cutPlan{}, fmt.Errorf("host: the item %q is logged under the segment %d of %d", cutID, k, len(r.Segments))
	}
	p.at = cutID

	// The turns that go: the cut turn and every turn first logged from the
	// cut on, and a message of no turn logged from the cut on, one each.
	// A message steered in early is tagged with the turn it was steered
	// into until its own turn takes it; it goes with that turn.
	gone := map[string]bool{}
	if turn != "" {
		gone["turn:"+turn] = true
	}
	for t, i := range turnStart {
		if i >= at {
			gone["turn:"+t] = true
		}
	}
	for id, it := range items {
		if it.user && it.turn == "" && it.first >= at {
			gone["item:"+id] = true
		}
	}
	keepK, before := false, false
	for id, it := range items {
		if it.turn != "" && gone["turn:"+it.turn] || it.turn == "" && it.first >= at {
			p.drop[id] = true
			continue
		}
		p.keep[id] = true
		if it.seg == k {
			keepK = true
			before = before || it.user
		}
	}
	p.turns = max(0, r.Turns-len(gone))

	n := k
	if keepK {
		n = k + 1
	}
	p.segments = cloneSegments(r.Segments[:n])
	for i := range p.segments {
		s := &p.segments[i]
		s.FromTurn = min(s.FromTurn, p.turns)
		if s.ToTurn != nil || i == n-1 {
			to := p.turns
			if s.ToTurn != nil {
				to = min(*s.ToTurn, p.turns)
			}
			s.ToTurn = &to
		}
	}
	src := r.Segments[k]
	p.next = store.Segment{Harness: src.Harness, Model: src.Model, FromTurn: p.turns}
	own := k == 0 && (r.Forked || src.Adopted) || src.Fork != nil
	if src.HarnessSession != "" && (before || own) {
		p.next.Fork = &store.SegmentFork{Session: src.HarnessSession, Cut: &harness.Cut{Item: cutID, Turn: turn}}
	}

	if forking {
		unshare(p.segments)
		return p, nil
	}
	// The sessions that went on past the cut: the cut's, and those of the
	// segments the cut drops.
	stale := map[string]bool{}
	for _, s := range r.Segments[k:] {
		if s.HarnessSession != "" {
			stale[string(s.Harness)+"\x00"+s.HarnessSession] = true
		}
	}
	for i := range p.segments {
		s := &p.segments[i]
		if s.HarnessSession != "" && stale[string(s.Harness)+"\x00"+s.HarnessSession] {
			s.Stale = true
		}
	}
	return p, nil
}

// cloneSegments returns a copy of segs that shares nothing with it.
func cloneSegments(segs []store.Segment) []store.Segment {
	out := slices.Clone(segs)
	for i, s := range out {
		if s.ToTurn != nil {
			n := *s.ToTurn
			out[i].ToTurn = &n
		}
		if s.Fork != nil {
			f := *s.Fork
			out[i].Fork = &f
		}
	}
	return out
}

// unshare takes out of segs, copied into a fork, every session and
// everything that would start one: they are the source conversation's,
// and the fork goes on from a session of its own (cutPlan.next).
func unshare(segs []store.Segment) {
	for i := range segs {
		segs[i].HarnessSession = ""
		segs[i].Adopted = false
		segs[i].Fork = nil
		segs[i].Stale = false
	}
}

// busy reports whether a turn runs, is about to start, or a message waits
// in the queue or on its way to the harness. It runs on the owner
// goroutine.
func (h *Host) busy() bool {
	return len(h.running) > 0 || h.awaitTurn || h.inflight > 0 || len(h.st.Queue) > 0
}

// claimConv claims the conversation as a switch does: a message or a control
// call from here on waits for unclaim, and a switch, a rewind or a fork
// is refused. It returns the claim and the session that runs.
func (h *Host) claimConv(ctx context.Context) (*switching, *live, error) {
	sw := &switching{done: make(chan struct{})}
	var old *live
	var refused error
	err := h.do(ctx, func() {
		switch {
		case h.isStopping() || h.ended:
			refused = conv.ErrEnded
		case h.sw != nil:
			refused = conv.ErrSwitching
		default:
			h.sw, old = sw, h.cur
			h.checkIdle()
			h.mu.Lock()
			h.switchDone = sw.done
			h.mu.Unlock()
		}
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		return nil, nil, err
	}
	return sw, old, nil
}

// unclaim ends the claim sw.
func (h *Host) unclaim(sw *switching) {
	h.do(context.Background(), func() {
		h.sw = nil
		h.checkIdle()
	})
	h.mu.Lock()
	h.switchDone = nil
	h.mu.Unlock()
	close(sw.done)
}

// planNow plans the cut before item of the conversation as its record and
// its log are now.
func (h *Host) planNow(ctx context.Context, item string, forking bool) (cutPlan, []cutEntry, store.Record, error) {
	log, err := h.readCut()
	if err != nil {
		return cutPlan{}, nil, store.Record{}, fmt.Errorf("host: reading the item log for the cut: %w", err)
	}
	var rec store.Record
	if err := h.do(ctx, func() { rec = cloneRecord(&h.rec) }); err != nil {
		return cutPlan{}, nil, store.Record{}, err
	}
	p, err := planCut(&rec, log, item, forking)
	return p, log, rec, err
}

// rewind is Conversation.Rewind; see the comment at the top of the file.
func (h *Host) rewind(ctx context.Context, to conv.RewindTo) error {
	if to.Item == "" {
		return fmt.Errorf("%w: no item", conv.ErrNotPrompt)
	}
	sw, old, err := h.claimConv(ctx)
	if err != nil {
		return err
	}
	defer h.unclaim(sw)
	return h.runRewind(ctx, sw, old, to)
}

// runRewind is the rewind from old, claimed.
func (h *Host) runRewind(ctx context.Context, sw *switching, old *live, to conv.RewindTo) error {
	if err := h.waitUntil(ctx, func() bool { return h.inflight == 0 && h.controls == 0 }); err != nil {
		return err
	}
	// A cut that cannot be made is refused before anything changes; the
	// plan is made again once the harness has ended, with what it logged
	// last.
	if _, _, _, err := h.planNow(ctx, to.Item, false); err != nil {
		return err
	}
	var busy bool
	if err := h.do(ctx, func() { busy = h.busy() }); err != nil {
		return err
	}
	if busy {
		if !to.Interrupt {
			return conv.ErrBusy
		}
		if err := old.session().Interrupt(ctx, true); err != nil {
			return fmt.Errorf("host: interrupting the turn before the rewind: %w", err)
		}
		if err := h.waitUntil(ctx, func() bool { return !h.busy() }); err != nil {
			return err
		}
	}
	ctx = context.WithoutCancel(ctx)

	// The harness ends; the host goes on. The items it left running, its
	// background agents', end with it, under its segment, so that the plan
	// knows where the log has them.
	if err := h.do(ctx, func() { old.retired.Store(true) }); err != nil {
		return err
	}
	h.retire(old, sw)
	if err := h.do(ctx, func() { h.closeRunning(h.cur) }); err != nil {
		return err
	}
	plan, _, _, err := h.planNow(ctx, to.Item, false)
	if err != nil {
		return h.goOn(old, err)
	}

	// The record first, with the segment that goes on, pending: once the
	// log is cut, a host that ends before that segment's session has
	// started is resumed into it, never into a session that went on past
	// the cut. Then the log, the state and the views.
	var cutErr error
	if err := h.do(ctx, func() {
		prev := cloneRecord(&h.rec)
		h.rec.Segments = append(cloneSegments(plan.segments), plan.next)
		h.rec.Turns = plan.turns
		// The outcome and the snapshot of the last turn are of a turn
		// that went, or of one before it that they no longer describe.
		h.rec.LastTurn, h.rec.TurnBase = nil, nil
		h.rec.Updated = h.now()
		if cutErr = h.dir.WriteRecord(&h.rec); cutErr != nil {
			h.rec = prev
			return
		}
		if h.items != nil {
			h.items.Close()
			h.items = nil
		}
		if _, cutErr = h.dir.CutItems(h.id, h.id, plan.keep); cutErr != nil {
			h.rec = prev
			h.writeRecord()
		} else {
			h.pending = true
			h.logFull = false
			// The segments the state holds are the record's last ones.
			segs := len(h.st.Segments) - (len(prev.Segments) - len(plan.segments))
			h.st.Drop(plan.drop, segs)
			h.emit(conv.Event{Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: plan.at}})
		}
		var err error
		if h.items, err = h.dir.OpenItemLog(h.id); err != nil {
			h.logf("the item log of %s: %v", h.id, err)
			h.items = nil
		}
	}); err != nil {
		return err
	}
	if cutErr != nil {
		return h.goOn(old, cutErr)
	}

	l, fork, model, err := h.startNext(plan.next)
	if err != nil {
		if h.isStopping() {
			return conv.ErrEnded
		}
		h.logf("starting %s after the rewind of %s: %v", plan.next.Harness, h.id, err)
		h.Stop()
		return fmt.Errorf("host: starting %s: %w", plan.next.Harness, err)
	}
	return h.begin(l, model, fork, nil, nil)
}

// goOn is the end of a rewind that could not cut, after old has ended:
// the conversation goes on as it was, with old's harness resumed, and the
// rewind fails with err.
func (h *Host) goOn(old *live, err error) error {
	h.logf("the rewind of %s: %v; going on with %s", h.id, err, old.name)
	l, model, serr := h.startCarried(old.name, "")
	if serr != nil {
		h.logf("starting %s again for %s: %v", old.name, h.id, serr)
		h.Stop()
		return fmt.Errorf("host: the rewind: %w", err)
	}
	if berr := h.begin(l, model, nil, nil, nil); berr != nil {
		return berr
	}
	return fmt.Errorf("host: the rewind: %w", err)
}

// startNext starts the session the conversation goes on in after a cut:
// the fork next names, and when there is none, or it fails, the session
// a switch to next's harness would start (startCarried). It returns the
// fork it made, nil for none, and the model asked for.
func (h *Host) startNext(next store.Segment) (*live, *store.SegmentFork, string, error) {
	if f := next.Fork; f != nil {
		var cwd string
		h.do(context.Background(), func() { cwd = h.rec.Cwd })
		l, err := h.startLive(next.Harness, harness.Options{Cwd: cwd, Resume: f.Session, Fork: true, Cut: f.Cut, Model: next.Model})
		if err == nil {
			return l, f, next.Model, nil
		}
		if h.isStopping() {
			return nil, nil, "", conv.ErrEnded
		}
		h.logf("forking %s %s for %s: %v; starting with the turns before carried", next.Harness, f.Session, h.id, err)
	}
	l, model, err := h.startCarried(next.Harness, next.Model)
	return l, nil, model, err
}

// startCarried starts a session of name as a switch to it would, from the
// record and the item log as they are (carryFor), with model, or the model
// of name's latest segment when model is "". A segment pending after a
// rewind (Host.pending) is not the record's yet: the session started is
// to be it. The harness the conversation ran on has ended, so no summary
// is asked for: the oldest turns that do not fit are left out, and the
// carried text says so.
func (h *Host) startCarried(name harness.Name, model string) (*live, string, error) {
	var rec store.Record
	h.do(context.Background(), func() {
		rec = cloneRecord(&h.rec)
		if h.pending && len(rec.Segments) > 0 {
			rec.Segments = rec.Segments[:len(rec.Segments)-1]
		}
	})
	c := h.carryPinned(&rec, h.readLog(), name)
	if model == "" {
		model = c.model
	}
	opts := harness.Options{Cwd: rec.Cwd, Model: model}
	c.options(&opts)
	l, err := h.startLive(name, opts)
	return l, model, err
}

// forkConv is Conversation.Fork; see the comment at the top of the file.
// It writes the record and the item log of a new conversation under its
// lock, and starts nothing: a resume of the new id starts it.
func (h *Host) forkConv(ctx context.Context, at conv.ForkAt) (string, error) {
	sw, _, err := h.claimConv(ctx)
	if err != nil {
		return "", err
	}
	defer h.unclaim(sw)
	if err := h.waitUntil(ctx, func() bool { return h.inflight == 0 && h.controls == 0 }); err != nil {
		return "", err
	}
	var busy bool
	if err := h.do(ctx, func() { busy = h.busy() }); err != nil {
		return "", err
	}
	if busy {
		return "", conv.ErrBusy
	}
	plan, log, rec, err := h.planNow(ctx, at.Item, true)
	if err != nil {
		return "", err
	}
	carried := h.carried
	// A whole fork of this conversation's last session keeps where this
	// log stands, for a fork made again later (carryPinned).
	if f := plan.next.Fork; plan.at == "" && f != nil && f.Cut == nil && f.From == "" && len(log) > 0 {
		f.From, f.After, f.Logged = h.id, log[len(log)-1].id, len(log)
	}

	id := store.NewID()
	lock, err := h.dir.LockWait(id, 0)
	if err != nil {
		return "", err
	}
	defer lock.Release()
	now := h.now()
	nrec := store.Record{
		ID: id, Machine: rec.Machine, Cwd: rec.Cwd, Project: rec.Project, Worktree: rec.Worktree,
		Title: rec.Title, Origin: store.OriginTUI, Created: now, Updated: now,
		StatusLast:    string(conv.Ended),
		Turns:         plan.turns,
		ContinuedFrom: &store.SourceRef{Source: "devtools", ID: h.id},
		Forked:        true,
		Segments:      append(plan.segments, plan.next),
	}
	fail := func(err error) (string, error) {
		if derr := h.dir.Discard(id); derr != nil {
			h.logf("the fork %s of %s, whose making failed: %v", id, h.id, derr)
		}
		return "", fmt.Errorf("host: the fork of %s: %w", h.id, err)
	}
	// Only the items the plan knew: one a background agent of this
	// conversation logs meanwhile is none of the fork's.
	if _, err := h.dir.CutItems(h.id, id, plan.keep); err != nil {
		return fail(err)
	}
	l, err := h.dir.OpenItemLog(id)
	if err != nil {
		return fail(err)
	}
	notice := harness.Item{ID: conv.ForkedID + "/" + id, Type: harness.ItemCompaction, State: harness.ItemDone,
		Text: nrec.ContinuedFrom.String()}
	err = l.Append(store.Entry{Segment: len(nrec.Segments) - 1, At: now, Item: notice})
	l.Close()
	if err != nil {
		return fail(err)
	}
	if carried != nil {
		if err := h.dir.WriteCarried(id, carried); err != nil {
			return fail(err)
		}
	}
	if err := h.dir.WriteRecord(&nrec); err != nil {
		return fail(err)
	}
	h.logf("forked %s into %s, cut before %q", h.id, id, plan.at)
	return id, nil
}

// carryPinned is carryFor, for a session of name of the conversation in
// r and its log, with a whole fork of another conversation
// (SegmentFork.From) made again pinned to where the fork was made: cut
// before the first message of the user that conversation has logged
// since, so that it holds no turn that conversation ran meanwhile. When
// that log is no longer the one the fork copied (it was rewound since),
// the fork is left out of r, as a fork that cannot be made is, and the
// session starts from the conversation's own items.
func (h *Host) carryPinned(r *store.Record, lr *logRead, name harness.Name) carry {
	c := carryFor(r, lr, name, h.carried)
	if !c.fork || c.at != nil {
		return c
	}
	for i := len(r.Segments) - 1; i >= 0; i-- {
		s := &r.Segments[i]
		if s.Harness != name || s.Fork == nil || s.Fork.From == "" || s.Fork.Cut != nil || s.Fork.Session != c.resume {
			continue
		}
		cut, err := h.pinCut(*s.Fork)
		if err == nil {
			c.at = cut
			return c
		}
		h.logf("the fork %s of %s: %v; starting with the turns before carried", h.id, s.Fork.From, err)
		s.Fork = nil
		return carryFor(r, lr, name, h.carried)
	}
	return c
}

// pinCut returns where the whole fork f of another conversation is cut
// when made again: before the first message of the user its log has
// logged since the fork copied it, nil for none. It fails when that log
// is no longer the one the fork copied.
func (h *Host) pinCut(f store.SegmentFork) (*harness.Cut, error) {
	seen := map[string]bool{}
	var cut *harness.Cut
	n := 0
	same := false
	err := h.dir.ScanItems(f.From, func(e store.Entry) {
		n++
		switch {
		case n == f.Logged:
			same = e.Item.ID == f.After
		case n > f.Logged && cut == nil && !seen[e.Item.ID] && e.Item.Type == harness.ItemUser:
			cut = &harness.Cut{Item: e.Item.ID, Turn: e.Item.Turn}
		case cut != nil && e.Item.ID == cut.Item && e.Item.Turn != "":
			cut.Turn = e.Item.Turn
		}
		seen[e.Item.ID] = true
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("reading its log: %w", err)
	case !same:
		return nil, fmt.Errorf("its log changed since the fork: %w", harness.ErrNoCut)
	}
	return cut, nil
}
