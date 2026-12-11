package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/store"
)

// The base of the last turn: a git snapshot of the conversation's
// directory taken before the message that starts a turn from idle reaches
// the harness, which the record keeps (store.Record.TurnBase), so that a
// diff from it shows everything the turn changed, the changes of the
// commands it ran too, which the file-change items of the harnesses
// (codex's turn/diff/updated, claude's structuredPatch) leave out.
//
// Which messages take one. Only a Send that begins while no turn runs
// and none is about to start (beginSend's wasIdle), and that is no slash
// command typed as a message (isCommand): a message steered into a
// running turn or queued behind it does not begin a turn of its own from
// the worktree as it is, and a slash command, typed or sent through
// Command, takes none. Idle is decided on the owner goroutine, in the step
// that counts the Send, which then holds the claim (h.claim) until its
// part in deliver; the snapshot is taken on a goroutine of its own,
// outside the owner, and the owner looks again once it is taken: when a
// turn started meanwhile, or a message or a command is about to start
// one, the Send is a steer after all, so its snapshot is not kept and it
// no longer counts as the one that left the conversation idle (sent).
//
// The claim holds the start of the turn as well as the snapshot. Another
// Send, and a control call that may start a turn (Compact, Command),
// that comes while it is held waits for the claim to be let go, before
// anything of it is counted, and then decides afresh: the claimant's
// message has reached the harness by then, so the caller's is a steer or
// queued behind it, or the claimant's failed and the caller may begin
// from idle itself. Without the wait it would reach the idle harness
// first, start the turn without a base and push the claimant's message
// behind it. A turn that starts during the snapshot all the same, one
// the harness began of itself, makes the Send a steer as said.
//
// An Interrupt while the claim is held stops its message: before the
// message is handed to the harness it is cut (baseClaim.cut) and its
// Send fails without reaching the harness; once it is on its way the
// Interrupt waits for the harness to take it, and then interrupts its
// turn as the harness's own Interrupt does with a turn about to start.
// An Interrupt that cancels the queue also drops the calls that were
// waiting behind the claim when it came (claimWait): they were queued
// behind the cut message.
//
// Bounds. The snapshot runs at most snapshotWait, cut by the caller's
// context too; past that the Send goes on without it and lets the
// snapshot's goroutine finish on its own: Options.Snapshot is expected
// to end soon after its context does (devgit.Snapshot kills its git
// processes), and its result is dropped into a buffered channel nobody
// reads. One that does not, held up in a filesystem call that no context
// reaches, keeps h.snapBusy set until it returns, and until then every
// Send goes without a snapshot, so that stalled goroutines never pile up
// one a turn. A failed or cut snapshot is logged and leaves the record's
// base as it was. A directory in no git worktree is passed over before
// any git runs: no .git (a directory, or the file of a linked worktree)
// in it or in any of at most maxGitWalk directories above it, the
// directory taken with its symbolic links resolved, as git finds its
// repository from the physical directory it runs in.

// snapshotWait bounds how long a message waits for the snapshot of its
// turn's base before it goes to the harness without one.
const snapshotWait = 2 * time.Second

// maxGitWalk bounds the directories looked at for a .git, the
// conversation's and those above it. A directory deeper than that below
// the nearest .git, or below the root, is left to git to tell.
const maxGitWalk = 64

// baseClaim is a Send's part in the base of its turn: it is h.claim from
// beginSend to its part in deliver. mark is h.started when the Send
// began, and base the snapshot once it has been taken and found to
// precede a turn from idle; nil when there is none to keep. done is
// closed when the claim is let go (settleBase), for the calls that wait
// behind it and an Interrupt that waits for its message. cut is set by an
// Interrupt before the message is on its way, and sending once it is (the
// owner's step of takeBase); the two never both.
type baseClaim struct {
	mark    uint64
	base    *store.TurnBase
	done    chan struct{}
	cut     bool
	sending bool
}

// errCut is what a Send returns whose message an Interrupt stopped while
// the snapshot of its turn's base was taken: it never reached the harness.
var errCut = errors.New("host: interrupted before the message reached the harness")

// errDropped is what a call returns that waited behind the claim of
// another Send when an Interrupt cancelled the queue.
var errDropped = errors.New("host: dropped with the queue before it reached the harness")

// claimBase runs on the owner goroutine in the step of beginSend: it
// returns the claim of a Send that began from idle, when the host takes
// snapshots, no other Send holds one and no snapshot's goroutine still
// runs, and nil otherwise.
func (h *Host) claimBase(wasIdle bool) *baseClaim {
	if !wasIdle || h.o.Snapshot == nil || h.claim != nil {
		return nil
	}
	if h.snapBusy.Load() {
		h.logf("the snapshot of %s before its turn is not taken: the one before has not ended", h.id)
		return nil
	}
	h.claim = &baseClaim{mark: h.started, done: make(chan struct{})}
	return h.claim
}

// claimWait is what a call that may start a turn keeps of its waits
// behind the claim of another Send (behindClaim): whether it waited, and
// h.drops when it first did.
type claimWait struct {
	waited bool
	drops  uint64
}

// behindClaim runs on the owner goroutine before a Send, or a control
// call that may start a turn, is counted. While another Send holds the
// claim it returns the claim's done, for the caller to wait for and then
// call again; with no claim held it returns nil, and errDropped for a
// caller that waited since before an Interrupt that cancelled the queue.
func (h *Host) behindClaim(w *claimWait) (<-chan struct{}, error) {
	if c := h.claim; c != nil {
		if !w.waited {
			w.waited, w.drops = true, h.drops
		}
		return c.done, nil
	}
	if w.waited && h.drops != w.drops {
		return nil, errDropped
	}
	return nil, nil
}

// cutClaim is an Interrupt's part in the claim, before it calls the
// harness: a claim whose message is not on its way yet is cut, and one
// whose message is is waited for, so that the harness has taken the
// message, and its turn is about to start, when the Interrupt reaches
// it. cancelQueued counts in h.drops, which drops the calls waiting
// behind the claim.
func (h *Host) cutClaim(ctx context.Context, cancelQueued bool) error {
	for {
		var wait <-chan struct{}
		err := h.do(ctx, func() {
			c := h.claim
			if c != nil && c.sending {
				wait = c.done
				return
			}
			if c != nil {
				c.cut = true
			}
			if cancelQueued {
				h.drops++
			}
		})
		if err != nil || wait == nil {
			return err
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// takeBase takes the snapshot of c's turn's base on the caller's
// goroutine, then asks the owner whether the conversation is still idle,
// and returns that: false when a turn runs or one is about to start,
// which makes the Send a steer. Only a snapshot during which no turn
// started is kept in c: a turn that started and ended meanwhile may have
// changed the files while they were read. cut reports a claim an
// Interrupt cut meanwhile: its message must not go. Otherwise the same
// step marks the message as on its way. A host whose owner has ended
// keeps nothing and leaves wasIdle as it was; the Send then fails on its
// own.
func (h *Host) takeBase(ctx context.Context, c *baseClaim) (stillIdle, cut bool) {
	at := h.now()
	tree, top, err := h.snapshot(ctx, h.cwd)
	if err != nil {
		h.logf("the snapshot of %s before its turn, kept from the turn before: %v", h.id, err)
	}
	var quiet bool
	if h.do(context.Background(), func() {
		if cut = c.cut; cut {
			return
		}
		c.sending = true
		stillIdle = len(h.running) == 0 && !h.awaitTurn
		quiet = h.started == c.mark
	}) != nil {
		return true, false
	}
	if err == nil && tree != "" && stillIdle && quiet && !cut {
		c.base = &store.TurnBase{Tree: tree, Dir: h.cwd, Top: top, Started: at}
	}
	return stillIdle, cut
}

// settleBase is the owner's part of c in deliver: it lets the claim go
// and, when the message reached the harness under the public ref pub,
// writes the base c holds into the record for that ref. A nil c does
// nothing.
func (h *Host) settleBase(c *baseClaim, pub harness.TurnRef, ok bool) {
	if c == nil {
		return
	}
	if h.claim == c {
		h.claim = nil
	}
	close(c.done)
	if !ok || c.base == nil || pub == "" {
		return
	}
	b := *c.base
	b.Ref = pub
	h.rec.TurnBase = &b
	h.writeRecord()
}

// isCommand reports whether a message of text to the harness name is one
// of its slash commands, typed into the composer and sent as a message:
// Claude Code reads a text that begins with "/" as one, as its driver
// does (claude.IsCommand); Codex's app-server has none, so there every
// text is a prompt.
func isCommand(name harness.Name, text string) bool {
	return name == harness.Claude && claude.IsCommand(text)
}

// snapResult is what a snapshot's goroutine hands back.
type snapResult struct {
	tree, top string
	err       error
}

// snapshot returns the tree and the top level of Options.Snapshot for
// dir within snapshotWait and ctx, "" without an error for a dir in no
// git worktree
// (inWorktree). It runs Options.Snapshot on a goroutine of its own, which
// h.snapBusy marks until it returns, and stops waiting for it at the
// bound, whatever it does. Only the claimant calls it, and claimBase
// gives no claim while h.snapBusy is set, so one such goroutine runs at a
// time.
func (h *Host) snapshot(ctx context.Context, dir string) (tree, top string, err error) {
	ctx, cancel := context.WithTimeout(ctx, snapshotWait)
	defer cancel()
	out := make(chan snapResult, 1)
	snap := h.o.Snapshot
	h.snapBusy.Store(true)
	go func() {
		var r snapResult
		if inWorktree(dir) {
			r.tree, r.top, r.err = snap(ctx, dir)
		}
		// cleared before the result is handed back, so that the next turn
		// of a Send that got it never finds it set
		h.snapBusy.Store(false)
		out <- r
	}()
	select {
	case r := <-out:
		return r.tree, r.top, r.err
	case <-ctx.Done():
		return "", "", fmt.Errorf("no snapshot within %v: %w", snapshotWait, ctx.Err())
	}
}

// inWorktree reports whether dir may be in a git worktree: whether dir,
// or one of the directories above it, at most maxGitWalk of them in all,
// holds a .git of any kind. dir is taken with its symbolic links
// resolved, since git looks for its repository above the physical
// directory it runs in: a link to a directory of a worktree is in that
// worktree wherever the link lies. One that cannot be resolved is walked
// as it is spelled. Past the bound it says yes and leaves the answer to
// git. A relative or empty dir is in none.
func inWorktree(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	dir = filepath.Clean(dir)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	for range maxGitWalk {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		up := filepath.Dir(dir)
		if up == dir {
			return false
		}
		dir = up
	}
	return true
}
