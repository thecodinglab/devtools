package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"devtools/internal/ai/harness"
)

// emptyLogRead bounds what Empty reads of an item log: a conversation
// that never had a message logs a few items at most, and a log longer
// than this holds a message.
const emptyLogRead = 1 << 20

// Empty reports whether the conversation of r never had a message: no
// turn ended or began in it, it has no title (the first message gives
// one), it is no spawn (whose first prompt is its message), no
// continuation and no adoption of a session a harness keeps itself (which
// has messages of its own), it has no draft (one written and not sent is
// what its view would open with, and WriteDraft removes an empty one), no
// first message from a phone waits for its next start (Prepared), and
// its item log holds no message of the user or of the agent. Such a
// conversation is left out of the history while nothing has it open; it
// costs a read of the log only when the record says nothing else.
func (d Dir) Empty(r *Record) bool {
	if r.Title != "" {
		return false
	}
	if fi, err := os.Lstat(d.DraftPath(r.ID)); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		return false
	}
	if _, err := os.Lstat(d.PreparedPath(r.ID)); err == nil {
		return false // its first message, from a phone, waits for the next start
	}
	return d.silent(r)
}

// silent reports whether nothing was ever said in the conversation of r, as
// far as its record and its item log tell.
func (d Dir) silent(r *Record) bool {
	if r.Turns > 0 || r.LastTurn != nil || r.TurnBase != nil ||
		r.SpawnTurn != "" || r.ContinuedFrom != nil || r.Origin == OriginSpawn {
		return false
	}
	for _, s := range r.Segments {
		if s.Adopted {
			return false
		}
	}
	fi, err := os.Lstat(d.ItemsPath(r.ID))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return true
	case err != nil || !fi.Mode().IsRegular() || fi.Size() > emptyLogRead:
		return false
	case fi.Size() == 0:
		return true
	}
	entries, err := d.ReadItems(r.ID, emptyLogRead)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Item.Type == harness.ItemUser || e.Item.Type == harness.ItemAgent {
			return false
		}
	}
	return true
}

// Remove deletes the conversation id and everything of it under the state
// directory: its item log, carried context, headless log, spawn spec,
// spawn times and composer draft, what it was prepared from and the files
// its harness sessions were handed, then its
// record, so that a removal cut short leaves the record by which the
// next cleanup finds the rest, and last its lock. It
// takes the conversation's lock without waiting, and returns ErrBusy when
// a host runs it. Files that are gone already are no error.
func (d Dir) Remove(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	lock, err := d.Lock(id)
	if err != nil {
		return err
	}
	defer lock.Release()
	return d.removeLocked(id)
}

// removeLocked is Remove under the lock the caller holds.
func (d Dir) removeLocked(id string) error {
	if _, err := d.RemoveSessionFiles(id); err != nil {
		return err
	}
	for _, path := range []string{
		d.ItemsPath(id), d.CarriedPath(id), d.LogPath(id), d.SpawnSpecPath(id), d.SpawnTimesPath(id),
		d.DraftPath(id), d.PreparedPath(id), d.StartFailurePath(id), d.RecordPath(id),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: %w", err)
		}
	}
	// The record is gone, so no host will start the conversation again: a
	// resume of its id finds no record. The lock file goes last, while it
	// is held, so that the conversations directory does not fill with the
	// locks of conversations long removed.
	if err := os.Remove(d.LockPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// CleanupStampPath returns <root>/cleanup.stamp, whose modification time
// is when Cleanup last ran to its end.
func (d Dir) CleanupStampPath() string { return filepath.Join(d.root, "cleanup.stamp") }

// CleanupResult is what a Cleanup did.
type CleanupResult struct {
	// Removed are the ids of the conversations removed (or, for a dry
	// run, that would be).
	Removed []string
	// Busy counts the old conversations a host ran, which were left.
	Busy int
	// Failed counts those whose removal failed part way, and Err is the
	// first such error.
	Failed int
	Err    error
	// Truncated is set when the listing of the records was cut by its
	// bound (Records), and older conversations may be left for the next
	// cleanup.
	Truncated bool
}

// CleanupOptions say what a Cleanup removes.
type CleanupOptions struct {
	// Before removes the conversations that last changed before it.
	Before time.Time
	// Keep, when it reports true for an id, keeps that conversation
	// whatever its age.
	Keep func(id string) bool
	// KeepArchived keeps the conversations of the archive whatever their
	// age (ArchiveKeys): the archive is read again, under its lock, as
	// each one is removed, so that one archived meanwhile is kept.
	KeepArchived bool
	// DryRun lists what would be removed and removes nothing.
	DryRun bool
}

// Cleanup removes the conversations of devtools ai that last changed
// before o.Before and that no host runs, but those the options keep, and
// the parents of every conversation it keeps, so that a chain of spawns
// is never cut in the middle (IsDescendant walks it). Only devtools's own
// files are removed; the sessions Claude Code and Codex keep themselves
// are theirs. Each conversation is taken under its lock and its record
// read again, so that one a host started meanwhile, or one that changed
// since it was listed, is left. The drafts of conversations that have no
// record, last written before o.Before, go too (pruneDrafts), but not on a
// dry run, and they are not counted. On a run that removed what it had
// to, the cleanup stamp is touched (CleanupDue).
func (d Dir) Cleanup(o CleanupOptions) (CleanupResult, error) {
	var res CleanupResult
	list, err := d.Records()
	if err != nil {
		return res, err
	}
	res.Truncated = list.Truncated
	old := map[string]bool{}
	for _, r := range list.Records {
		if r.Updated.Before(o.Before) && (o.Keep == nil || !o.Keep(r.ID)) {
			old[r.ID] = true
		}
	}
	// A conversation kept keeps its parent, and that parent its own.
	for changed := true; changed; {
		changed = false
		for _, r := range list.Records {
			if !old[r.ID] && old[r.Parent] {
				delete(old, r.Parent)
				changed = true
			}
		}
	}
	for _, r := range list.Records {
		if !old[r.ID] {
			continue
		}
		removed, err := d.cleanOne(r.ID, o)
		switch {
		case errors.Is(err, ErrBusy):
			res.Busy++
		case err != nil:
			res.Failed++
			res.Err = cmpErr(res.Err, err)
		case removed:
			res.Removed = append(res.Removed, r.ID)
		}
	}
	if !o.DryRun {
		d.pruneDrafts(o.Before)
	}
	if !o.DryRun && res.Failed == 0 {
		d.touchCleanup()
	}
	return res, nil
}

// cleanOne removes the conversation id for Cleanup, under its lock and,
// with KeepArchived, under the archive's, unless it changed since it was
// listed or is archived now. removed says whether it was (or, for a dry
// run, would be).
func (d Dir) cleanOne(id string, o CleanupOptions) (removed bool, err error) {
	lock, err := d.Lock(id)
	if err != nil {
		return false, err
	}
	defer lock.Release()
	r, err := d.ReadRecord(id)
	if err != nil || !r.Updated.Before(o.Before) {
		return false, nil
	}
	if o.KeepArchived {
		alock, err := d.lockArchive()
		if err != nil {
			return false, err
		}
		defer alock.Close()
		m, err := d.ReadArchive()
		if err != nil {
			// An archive that does not read may hold it.
			return false, err
		}
		if Archived(m, ArchiveKeys(r)) {
			return false, nil
		}
	}
	if o.DryRun {
		return true, nil
	}
	return true, d.removeLocked(id)
}

// cmpErr keeps the first error.
func cmpErr(first, err error) error {
	if first != nil {
		return first
	}
	return err
}

// touchCleanup makes the cleanup stamp say now; a stamp that cannot be
// written makes the next start clean up again, which is harmless.
func (d Dir) touchCleanup() {
	path := d.CleanupStampPath()
	now := time.Now()
	if err := os.Chtimes(path, now, now); errors.Is(err, os.ErrNotExist) {
		if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600); err == nil {
			f.Close()
		}
	}
}

// CleanupDue reports whether the last Cleanup that ran to its end was
// longer than every ago, or never ran.
func (d Dir) CleanupDue(every time.Duration, now time.Time) bool {
	fi, err := os.Stat(d.CleanupStampPath())
	if err != nil {
		return true
	}
	return now.Sub(fi.ModTime()) >= every
}
