package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"devtools/internal/ai/harness"
)

// Origin says how a conversation began.
type Origin string

const (
	OriginTUI   Origin = "tui"   // a user started it with devtools ai
	OriginSpawn Origin = "spawn" // another conversation spawned it (P3)
)

// Record is a conversation's record, the shape of section 5 of the plan.
// Only the conversation's host writes it, under its lock.
type Record struct {
	ID       string `json:"id"`
	Machine  string `json:"machine,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
	Project  string `json:"project,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Parent   string `json:"parent,omitempty"`
	Depth    int    `json:"depth,omitempty"`
	Title    string `json:"title,omitempty"`
	Origin   Origin `json:"origin"`

	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// StatusLast is the host's last status: working, blocked, idle or
	// ended (conv.Status).
	StatusLast string `json:"status_last,omitempty"`
	// EndpointGen is the generation of the last endpoint; the next host
	// listens at the one after it.
	EndpointGen uint64 `json:"endpoint_gen"`

	Segments []Segment `json:"segments"`
}

// Segment is one harness session of a conversation. FromTurn is the
// number of turns the conversation had when it began; ToTurn is set when
// it ended, which in P1, without switching, it never does.
type Segment struct {
	Harness        harness.Name `json:"harness"`
	HarnessSession string       `json:"harness_session,omitempty"`
	Model          string       `json:"model,omitempty"`
	FromTurn       int          `json:"from_turn"`
	ToTurn         *int         `json:"to_turn,omitempty"`
}

// Last returns the last segment, the one a resume starts.
func (r *Record) Last() (Segment, bool) {
	if len(r.Segments) == 0 {
		return Segment{}, false
	}
	return r.Segments[len(r.Segments)-1], true
}

// MaxRecord bounds what ReadRecord reads. A record is a few hundred bytes
// plus one line per segment; a megabyte is ten thousand switches.
const MaxRecord = 1 << 20

// WriteRecord writes r to its path atomically with mode 0600: a reader
// sees the old record or the new one, never a part.
func (d Dir) WriteRecord(r *Record) error {
	if err := checkID(r.ID); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("store: the record of %s: %w", r.ID, err)
	}
	return writeAtomic(d.RecordPath(r.ID), append(b, '\n'))
}

// ReadRecord reads the record of the conversation id, at most MaxRecord
// bytes of it. A record that does not exist is an error matching
// os.ErrNotExist.
func (d Dir) ReadRecord(id string) (*Record, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	b, err := readBounded(d.RecordPath(id), MaxRecord)
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("store: the record of %s: %w", id, err)
	}
	if r.ID != id {
		return nil, fmt.Errorf("store: the record of %s names %q", id, r.ID)
	}
	return &r, nil
}

// writeAtomic writes b to path through a temporary file in the same
// directory, created 0600, synced, then renamed over path. A failure
// removes the temporary file and leaves path as it was.
func writeAtomic(path string, b []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	// CreateTemp makes the file 0600 already; the chmod states it.
	if err = f.Chmod(0o600); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if _, err = f.Write(b); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err = os.Rename(tmp, path); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// errTooLarge is returned for a file longer than its bound.
var errTooLarge = errors.New("store: the file is larger than its bound")

// readBounded reads the file at path when it has at most max bytes.
func readBounded(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w: %s, %d bytes", errTooLarge, path, max)
	}
	return b, nil
}
