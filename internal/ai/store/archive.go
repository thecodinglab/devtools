package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"devtools/internal/platform"
)

// The archive: the conversations the user put out of the way of the
// history (the picker of devtools ai resume and devtools ai list), kept
// in one file,
//
//	<state>/ai/archive.json   {"conversations": {"<source>:<id>": <when>}}
//	<state>/ai/archive.lock   the flock of a change of it
//
// keyed by the text form of a reference (index.Ref.String),
// devtools:<id>. An earlier version also archived the sessions Claude Code
// and Codex keep themselves, under claude:<id> and codex:<id>; such keys
// are still read, and kept, but name no conversation listed. Archiving
// changes nothing else: the conversation stays where it is, is read and
// resumed by its reference as before, and the archive is listed on its
// own.

// MaxArchive bounds the conversations the archive holds, and with it the
// file: a reference is at most a few hundred bytes.
const MaxArchive = 100000

// maxArchiveFile bounds what ReadArchive reads.
const maxArchiveFile = 64 << 20

// archiveLockWait is how long SetArchived waits for another change of
// the archive to end.
const archiveLockWait = 2 * time.Second

// ErrArchiveFull is returned by SetArchived when archiving would take the
// archive past MaxArchive.
var ErrArchiveFull = errors.New("store: the archive is full")

// ArchivePath returns <root>/archive.json.
func (d Dir) ArchivePath() string { return filepath.Join(d.root, "archive.json") }

// archiveLockPath returns <root>/archive.lock.
func (d Dir) archiveLockPath() string { return filepath.Join(d.root, "archive.lock") }

// archiveFile is the shape of archive.json.
type archiveFile struct {
	Conversations map[string]time.Time `json:"conversations"`
}

// ReadArchive returns the archived conversations, each key the text form
// of its reference and each value when it was archived. An archive that
// does not exist is empty.
func (d Dir) ReadArchive() (map[string]time.Time, error) {
	b, err := readBounded(d.ArchivePath(), maxArchiveFile)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]time.Time{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f archiveFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("store: the archive: %w", err)
	}
	if f.Conversations == nil {
		f.Conversations = map[string]time.Time{}
	}
	return f.Conversations, nil
}

// devtoolsKey is the prefix of the key of a devtools conversation, as
// index.Ref.String writes it.
const devtoolsKey = "devtools:"

// ArchiveKeys returns the keys under which the conversation of r is
// archived: its own, "devtools:<id>", and that of every harness session
// it ran, "<harness>:<session>", as index.Ref.String writes the refs of
// claude and codex. A session the user archived as the harness's own,
// and then resumed in devtools ai, is that conversation: it stays
// archived.
func ArchiveKeys(r *Record) []string {
	keys := []string{devtoolsKey + r.ID}
	for _, s := range r.Segments {
		if s.HarnessSession != "" {
			keys = append(keys, string(s.Harness)+":"+s.HarnessSession)
		}
	}
	return keys
}

// Archived reports whether any key of keys is in the archive m.
func Archived(m map[string]time.Time, keys []string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// SetArchived archives the conversations of keys at now (archived true),
// or takes them out of the archive (false). A key archived already keeps
// its time, and one that is not archived is not taken out; changes is how
// many conversations changed. A devtools conversation must have a record
// to be archived (an error matching os.ErrNotExist otherwise), checked
// under the archive's lock, which Cleanup holds while it removes one; one
// taken out of the archive takes the keys of its harness sessions out
// with it (ArchiveKeys). It holds the archive's lock while it reads and
// writes it, waiting up to archiveLockWait for another change, and writes
// it atomically. An archive that cannot be read is not written over.
func (d Dir) SetArchived(keys []string, archived bool, now time.Time) (changes int, err error) {
	err = d.changeArchive(func(m map[string]time.Time) error {
		for _, k := range keys {
			all := []string{k}
			if id, ok := strings.CutPrefix(k, devtoolsKey); ok {
				r, err := d.ReadRecord(id)
				switch {
				case err == nil && !archived:
					all = ArchiveKeys(r)
				case err != nil && archived:
					return err
				}
			}
			changed := false
			for _, k := range all {
				_, had := m[k]
				switch {
				case archived && !had:
					if len(m) >= MaxArchive {
						return fmt.Errorf("%w: %d conversations", ErrArchiveFull, MaxArchive)
					}
					m[k] = now.UTC()
					changed = true
				case !archived && had:
					delete(m, k)
					changed = true
				}
			}
			if changed {
				changes++
			}
		}
		return nil
	})
	if err != nil {
		changes = 0 // nothing was written
	}
	return changes, err
}

// lockArchive takes the archive's lock, waiting up to archiveLockWait for
// another holder; closing the file returned releases it.
func (d Dir) lockArchive() (*os.File, error) {
	deadline := time.Now().Add(archiveLockWait)
	for {
		f, err := platform.Lock(d.archiveLockPath())
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, platform.ErrLocked) {
			return nil, fmt.Errorf("store: the lock of the archive: %w", err)
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fmt.Errorf("store: the archive is being changed by another devtools")
		}
		time.Sleep(min(lockPoll, left))
	}
}

// changeArchive reads the archive, lets change change it, and writes it
// back when change returned nil, all under the archive's lock.
func (d Dir) changeArchive(change func(map[string]time.Time) error) error {
	if err := d.Make(); err != nil {
		return err
	}
	lock, err := d.lockArchive()
	if err != nil {
		return err
	}
	defer lock.Close()
	m, err := d.ReadArchive()
	if err != nil {
		return err
	}
	before := len(m)
	if err := change(m); err != nil {
		return err
	}
	if len(m) == 0 && before == 0 {
		if _, err := os.Lstat(d.ArchivePath()); errors.Is(err, os.ErrNotExist) {
			return nil // nothing to write, and no file to make
		}
	}
	b, err := json.MarshalIndent(archiveFile{Conversations: m}, "", "  ")
	if err != nil {
		return fmt.Errorf("store: the archive: %w", err)
	}
	return writeAtomic(d.ArchivePath(), append(b, '\n'))
}
