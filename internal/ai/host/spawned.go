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
// A spec whose ReadyBy has passed before the prompt could be sent (a
// harness slow to start) sends no prompt and stops the host: the spawner
// has given up by then and reported the spawn failed (ErrSpawnTooLate).
//
// A spec is taken once: a second host of the id, or one that starts after
// the spec went stale and the spawner removed it, finds no record and no
// spec and fails with ErrNoRecord, as a resume of an unknown id does.

import (
	"context"
	"errors"
	"fmt"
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
	return seg, nil
}

// spawnRecord makes h.rec the record of the new conversation the spec s
// describes and returns its first segment: the spec's harness and model,
// in the spec's directory, with its title cut as a first message's is.
func (h *Host) spawnRecord(s *store.SpawnSpec) store.Segment {
	machine := h.o.Machine
	if machine == "" {
		machine, _ = os.Hostname()
	}
	now := h.now()
	seg := store.Segment{Harness: s.Harness, Model: s.Model}
	h.rec = store.Record{
		ID: h.id, Machine: machine, Cwd: s.Cwd, Parent: s.Parent, Depth: s.Depth,
		Title: titleOf(s.Title), Origin: store.OriginSpawn,
		Created: now, Updated: now, StatusLast: string(conv.Idle),
		Segments: []store.Segment{seg},
	}
	return seg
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
// send still under way at that moment is cut short by it. ReadyBy is the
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
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: h.spec.Prompt})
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

// SpawnTurn returns the ref of the first message of a spawned
// conversation, its spawn spec's prompt, "" for any other conversation.
func (h *Host) SpawnTurn() harness.TurnRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.spawnTurn
}
