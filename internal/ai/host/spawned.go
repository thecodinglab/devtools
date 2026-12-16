package host

// A conversation another conversation spawned (section 2 of
// docs/ai-plan.md, "Records and locks" and "Launchers"). The spawning side
// writes a spawn spec, <state>/ai/spawn/<id>.json, under the quota lock
// (spawn.Reserve), and then has a launcher start a host for the id: the
// server's pane runs `devtools ai resume <id>`, the headless launcher
// `devtools ai host <id>`. Both start the host as a resume of id, and the
// id has no record yet. Start then takes the spec (spawn.Claim, under the
// same quota lock, which removes it) and starts a new conversation with
// that id instead: its record says Origin spawn, with the spec's Parent
// and Depth, its harness, model, effort, title and directory. Its record
// and run file are written before the quota lock is let go, so the place
// of the per-machine quota passes from the spec to the live host without a
// moment in which neither holds it.
//
// A spawned conversation runs Claude Code with --strict-mcp-config
// (harness.Options.StrictMCP), on every start of its harness, resumes and
// switches back to Claude included: it loads only the devtools MCP server
// the host injects, never the user's own servers, which a conversation
// the user starts keeps (section 11 of the plan). Codex has no such switch.
//
// The spec's prompt is the conversation's first message. Start sends it
// once the harness runs and before the endpoint answers a hello, records
// the ref of its turn as Record.SpawnTurn and gives it in every welcome
// (wire.Welcome.SpawnTurn), so the spawner, which waits for that hello,
// reads the turn its conversation_status and conversation_wait are bound
// to. A later host of the same conversation gives the same ref from the
// record.
//
// A spec with Review is a review (section 7 of the plan, preset review):
// its first turn is the review, started natively by a session that
// offers reviews as a custom review of the composed prompt, and the
// prompt sent as a message otherwise (firstTurn).
//
// A spec whose ReadyBy has passed before the prompt could be sent (a
// harness slow to start) sends no prompt and stops the host: the spawner
// has given up by then and reported the spawn failed (ErrSpawnTooLate).
//
// A spec with Carry or Fork continues another conversation (section 7 of
// the plan, continue_from and fork). Carry's items become the preamble of
// the new session (harness.Options.Preamble, rendered fenced and labelled
// as an earlier part of the conversation by the driver), From the harness
// that held them. They are kept besides, with the record
// (store.WriteCarried), since the item log holds only the notice of the
// source: every later session of the conversation that starts anew, not
// as a resume of one that had them, gets them first in its preamble
// (carryFor), so that a switch of harness does not lose them. Fork starts
// the harness as a resume of the source's session with Options.Fork, so
// that the harness continues it under a new session id. The first
// segment's HarnessSession is never the source's: it stays "" until the
// driver reports the new session, and is that id from then on
// (noteSession), so that a later resume of this conversation resumes its
// own session and never the source's. Until that session has run a turn
// it may not be stored by its harness, so a later start forks the
// source's session again (Record.ForkedSession, carryFor) rather than
// start a session without its history. The record keeps the source in
// ContinuedFrom and Forked, and the item log begins with a notice that
// names it (conv.ContinuedID, conv.ForkedID), which a view draws as a
// divider.
//
// A spec is taken once: a second host of the id, or one that starts after
// the spec went stale and the spawner removed it, finds no record and no
// spec and fails with ErrNoRecord, as a resume of an unknown id does.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
)

// claimSpawn starts the spawned conversation h.id from its spawn spec, for
// a resume of an id that has no record: it takes the spec under the quota
// lock, makes the conversation's record from it, writes the record and the
// host's run file before the lock is let go, and returns the segment the
// harness starts. From then on the start is that of a new conversation,
// not a resume. Without a spec it is ErrNoRecord; a spec that is there but
// invalid has been removed by the take, and its error is returned.
func (h *Host) claimSpawn() (store.Segment, error) {
	var seg store.Segment
	spec, err := spawn.Claim(h.dir, h.id, func(s *store.SpawnSpec) error {
		seg = h.spawnRecord(s)
		if s.Carry != nil {
			// Before the record, so that no record of a carried
			// continuation is ever without its carried context.
			if err := h.dir.WriteCarried(h.id, s.Carry); err != nil {
				return err
			}
		}
		h.created = true
		h.rec.Updated = h.now()
		if err := h.dir.WriteRecord(&h.rec); err != nil {
			return err
		}
		return h.writeRunFile()
	})
	if errors.Is(err, os.ErrNotExist) {
		return store.Segment{}, fmt.Errorf("%w: %s", ErrNoRecord, h.id)
	}
	if err != nil {
		return store.Segment{}, fmt.Errorf("host: the spawn spec of %s: %w", h.id, err)
	}
	h.spec = spec
	h.o.Resume, h.o.Effort = false, spec.Effort
	if spec.Parent == "" {
		h.logf("%s was spawned by an external caller at depth %d", h.id, spec.Depth)
	} else {
		h.logf("%s was spawned by %s at depth %d", h.id, spec.Parent, spec.Depth)
	}
	switch {
	case spec.Carry != nil:
		h.logf("%s continues %s with %d items carried", h.id, spec.Carry.Source, len(spec.Carry.Items))
	case spec.Fork != nil:
		h.logf("%s is a fork of %s, the %s session %s", h.id, spec.Fork.Source, spec.Fork.Harness, spec.Fork.Session)
	}
	if r := spec.Review; r != nil {
		h.logf("%s reviews the changes against %s %s (focus: %v)", h.id, r.Base, r.Branch, r.Focus)
	}
	return seg, nil
}

// spawnRecord makes h.rec the record of the new conversation the spec s
// describes and returns its first segment: the spec's harness and model,
// in the spec's directory, with its title cut as a first message's is,
// and the spec's NotifyParent when it has a parent (notify.go).
func (h *Host) spawnRecord(s *store.SpawnSpec) store.Segment {
	machine := h.o.Machine
	if machine == "" {
		machine, _ = os.Hostname()
	}
	now := h.now()
	seg := store.Segment{Harness: s.Harness, Model: s.Model}
	h.rec = store.Record{
		ID: h.id, Machine: machine, Cwd: s.Cwd, Parent: s.Parent, Depth: s.Depth,
		Title: titleOf(s.Title), Origin: store.OriginSpawn, NotifyParent: s.NotifyParent && s.Parent != "",
		Created: now, Updated: now, StatusLast: string(conv.Idle),
		Segments: []store.Segment{seg},
	}
	switch {
	case s.Carry != nil:
		src := s.Carry.Source
		h.rec.ContinuedFrom = &src
	case s.Fork != nil:
		src := s.Fork.Source
		h.rec.ContinuedFrom, h.rec.Forked, h.rec.ForkedSession = &src, true, s.Fork.Session
	}
	return seg
}

// loadCarried sets h.carried, the carried context of a spawn with
// continue_from: the spec's on the start that took it, else the one the
// store kept for a record that continues another conversation: a spawn
// without a fork, or a fork made in a view (rewind.go). One that cannot be read is logged, and the conversation goes on
// without it, as it did before it was kept.
func (h *Host) loadCarried() {
	switch {
	case h.spec != nil:
		h.carried = h.spec.Carry
	case h.rec.ContinuedFrom != nil:
		// A spawned fork keeps none; a fork made in a view keeps the
		// source's, for a session that starts new.
		c, err := h.dir.ReadCarried(h.id)
		if h.rec.Forked && errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			h.logf("the carried context of %s: %v", h.id, err)
			return
		}
		h.carried = c
	}
}

// continueOptions sets in o what the spec of a spawned conversation
// carries of the conversation it continues: the items of Carry as the
// preamble, from the harness that held them, or the session of Fork to
// resume as a fork. It leaves o as it is for a spec that continues
// nothing, and for a host that did not start from a spec.
func (h *Host) continueOptions(o *harness.Options) {
	if h.spec == nil {
		return
	}
	switch s := h.spec; {
	case s.Carry != nil:
		o.Preamble, o.From = s.Carry.Items, s.Carry.From
	case s.Fork != nil:
		o.Resume, o.Fork = s.Fork.Session, true
	}
}

// noteContinued puts the notice of the conversation a spawned one
// continues first in its state and its item log, under the first
// segment: a compaction item, done, of the id conv.ContinuedID or
// conv.ForkedID, whose text is the source's reference. It runs in Start,
// before the owner goroutine and the endpoint, so no view has seen the
// state yet.
func (h *Host) noteContinued() {
	src := h.rec.ContinuedFrom
	if h.spec == nil || src == nil {
		return
	}
	it := harness.Item{ID: conv.ContinuedID, Type: harness.ItemCompaction, State: harness.ItemDone, Text: src.String()}
	if h.rec.Forked {
		it.ID = conv.ForkedID
	}
	h.st.Put(it)
	if h.items == nil {
		return
	}
	if err := h.items.Append(store.Entry{Segment: 0, At: h.now(), Item: it}); err != nil {
		h.logf("the item log of %s: %v", h.id, err)
	}
}

// ErrSpawnTooLate is the error of the start of a spawned conversation
// whose spawner stopped waiting (the spec's ReadyBy) before the host could
// send the spec's prompt: the prompt is not sent and the host stops, since
// the spawner has reported the spawn failed and may spawn the task again.
var ErrSpawnTooLate = errors.New("host: the spawner stopped waiting before the prompt could be sent")

// sendSpawnPrompt sends the spec's prompt as the first message of the
// spawned conversation, records the ref of its turn in the record
// (Record.SpawnTurn), and makes it the welcome's. It runs in Start, after
// the owner goroutine has started and before the endpoint serves, within
// ctx, the bound of the start, and within the spec's ReadyBy when it has
// one: past that moment it sends nothing and is ErrSpawnTooLate, and a
// send or a review still under way at that moment is cut short by it. ReadyBy is the
// spawner's wall clock, which this host shares, being on the same machine.
func (h *Host) sendSpawnPrompt(ctx context.Context) error {
	if by := h.spec.ReadyBy; !by.IsZero() {
		if !time.Now().Before(by) {
			return fmt.Errorf("%w: %s, at %s", ErrSpawnTooLate, h.id, by.Local().Format(time.RFC3339))
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, by)
		defer cancel()
	}
	ref, err := h.firstTurn(ctx)
	if err != nil {
		return fmt.Errorf("host: sending the spawn's prompt to %s: %w", h.id, err)
	}
	if err := h.do(ctx, func() {
		h.rec.SpawnTurn = ref
		h.writeRecord()
	}); err != nil {
		return fmt.Errorf("host: recording the spawn's turn of %s: %w", h.id, err)
	}
	h.mu.Lock()
	h.spawnTurn = ref
	h.mu.Unlock()
	return nil
}

// firstTurn starts the first turn of the spawned conversation and returns
// its ref: the spec's prompt as a message, or for a spec with Review the
// review. A review goes to the session natively when it is a
// harness.Reviewer (codex's review/start), always as a custom review
// whose instructions are the spec's prompt: the composed review, with the
// diff the spawn took attached and the focus, if any, in it. Codex's own
// targets are not used, with or without a focus: they diff the worktree
// again when the review starts, which may have changed since the spawn
// described its diff, and the one of a base branch has the model run git
// diff from the merge base, which leaves out the untracked files the
// spawn's diff counts. A session that is no Reviewer (claude's), or whose
// harness does not know reviews (errors.ErrUnsupported), gets the prompt
// as a plain message instead, within the same send (deliver), so that
// the fallback goes on the review's claim of the turn's base and its
// snapshot rather than take a second one under the same ReadyBy; any
// other failure of the review is the start's. Both go through the host's
// send path, so the turn's base is taken and its ref is the ledger's, the
// one ai.turn answers for.
func (h *Host) firstTurn(ctx context.Context) (harness.TurnRef, error) {
	in := harness.Input{Text: h.spec.Prompt}
	if h.spec.Review == nil {
		return h.Conversation().Send(ctx, in)
	}
	t := harness.ReviewTarget{Kind: harness.ReviewCustom, Instructions: h.spec.Prompt}
	return local{h}.send(ctx, in, &t)
}

// SpawnTurn returns the ref of the first message of a spawned
// conversation, its spawn spec's prompt, "" for any other conversation.
func (h *Host) SpawnTurn() harness.TurnRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.spawnTurn
}
