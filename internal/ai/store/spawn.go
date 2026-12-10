package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// SpawnSpec is <state>/ai/spawn/<id>.json, what a conversation that spawns
// another hands the host of the new one (section 2 of the plan, "Records
// and locks"). The spawning side writes it under the quota lock
// (spawn.Reserve), and while it lies there it holds a place of the
// per-machine quota; the host started for the id takes it (TakeSpawnSpec),
// which removes it, and from then on its record and run file hold the place
// instead. Only the host of ID reads it.
//
// Parent is the id of the spawning conversation, "" when the spawn came
// from an external caller (a claude or codex the user configured with
// `devtools ai mcp`, which is no conversation of devtools ai), and Depth
// the depth of the new one, one more than its parent's (a conversation a
// user started, and an external caller, have depth 0). Model and Effort
// are "" for the harness's defaults, Title "" for none. Prompt is the first
// message, sent once the harness runs. Cwd is the absolute directory the
// new conversation works in. Placement says where a launcher opens it
// (PlacementTab, PlacementSplit, or "" for the launcher's default).
// Created is when the spec was made. ReadyBy, when set, is the moment the
// spawner stops waiting for the new conversation's hello
// (spawn.StartWithin): a host that has not sent the prompt by then sends
// nothing and stops, since its spawner has reported the spawn failed and
// may spawn the task again. The zero ReadyBy sets no such bound.
type SpawnSpec struct {
	ID        string       `json:"id"`
	Parent    string       `json:"parent"`
	Depth     int          `json:"depth"`
	Harness   harness.Name `json:"harness"`
	Model     string       `json:"model,omitempty"`
	Effort    string       `json:"effort,omitempty"`
	Prompt    string       `json:"prompt"`
	Title     string       `json:"title,omitempty"`
	Cwd       string       `json:"cwd"`
	Placement string       `json:"placement,omitempty"`
	Created   time.Time    `json:"created"`
	ReadyBy   time.Time    `json:"ready_by,omitzero"`
}

// The placements of a spawn spec: a new tab in the session of the caller's
// worktree, or a split beside the caller's pane. "" leaves it to the
// launcher.
const (
	PlacementTab   = "tab"
	PlacementSplit = "split"
)

// The bounds of a spawn spec. MaxSpawnSpec bounds the file, prompt
// included: a prompt is a model's message to another model, and a megabyte
// is some 250,000 tokens, more than a context window holds. MaxSpawnDepth
// is the largest depth any configuration allows (the bound of the depth of
// the ai-spawn directive of internal/config). The other bounds keep the
// short fields short: a model or effort name is a word, a title a line.
const (
	MaxSpawnSpec  = 1 << 20
	MaxSpawnDepth = 16
	maxSpawnWord  = 256
	maxSpawnTitle = 4096
)

// maxSpawnNames bounds the names SpawnSpecs reads of the spawn directory.
// The specs there are at most the per-machine limit, 256 at most, and
// leftovers a few more; a directory of millions of stray files costs no
// more than this many of them.
const maxSpawnNames = 4096

// ErrInvalidSpawnSpec is the error of a spawn spec that does not hold what
// a spec must: see SpawnSpec.Check.
var ErrInvalidSpawnSpec = errors.New("store: not a valid spawn spec")

// Check reports whether s is a spec a host may start from: ID is a Valid
// id, and Parent is "" (an external caller) or another Valid id; Depth is
// from 1 to MaxSpawnDepth; Harness is one of harness.Names; Cwd is an
// absolute, clean path; Placement is one of the placements or "";
// Created is set; Model and Effort are at most 256 bytes and Title at most
// 4096, none of the three with a control character. Any other value is
// ErrInvalidSpawnSpec.
func (s *SpawnSpec) Check() error {
	bad := func(what string) error { return fmt.Errorf("%w: %s", ErrInvalidSpawnSpec, what) }
	switch {
	case !Valid(s.ID):
		return bad(fmt.Sprintf("the id %q", s.ID))
	case s.Parent != "" && (!Valid(s.Parent) || s.Parent == s.ID):
		return bad(fmt.Sprintf("the parent %q", s.Parent))
	case s.Depth < 1 || s.Depth > MaxSpawnDepth:
		return bad(fmt.Sprintf("the depth %d", s.Depth))
	case !s.Harness.Valid():
		return bad(fmt.Sprintf("the harness %q", s.Harness))
	case s.Cwd == "" || !filepath.IsAbs(s.Cwd) || filepath.Clean(s.Cwd) != s.Cwd:
		return bad(fmt.Sprintf("the directory %q", s.Cwd))
	case s.Placement != "" && s.Placement != PlacementTab && s.Placement != PlacementSplit:
		return bad(fmt.Sprintf("the placement %q", s.Placement))
	case s.Created.IsZero():
		return bad("no time of creation")
	case !shortText(s.Model, maxSpawnWord) || !shortText(s.Effort, maxSpawnWord):
		return bad("the model or the effort")
	case !shortText(s.Title, maxSpawnTitle):
		return bad("the title")
	}
	return nil
}

// shortText reports whether s has at most max bytes and no control
// character.
func shortText(s string, max int) bool {
	return len(s) <= max && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// WriteSpawnSpec writes s as spawn/<id>.json, atomically with mode 0600,
// creating the spawn directory 0700 under a state directory it makes as
// Make does. A spec that fails Check, or whose JSON is larger than
// MaxSpawnSpec, is refused and nothing is written. A spec of the id that
// is there already is replaced. The per-machine quota is spawn.Reserve's,
// which calls this under the quota lock; nothing else should.
func (d Dir) WriteSpawnSpec(s *SpawnSpec) error {
	if err := s.Check(); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("store: the spawn spec of %s: %w", s.ID, err)
	}
	if len(b)+1 > MaxSpawnSpec {
		return fmt.Errorf("%w: %d bytes, more than %d", ErrInvalidSpawnSpec, len(b)+1, MaxSpawnSpec)
	}
	if err := d.Make(); err != nil {
		return err
	}
	if err := ownDir(d.Spawn()); err != nil {
		return err
	}
	return writeAtomic(d.SpawnSpecPath(s.ID), append(b, '\n'))
}

// ReadSpawnSpec reads the spawn spec of the conversation id, at most
// MaxSpawnSpec bytes of a regular file, and checks it (SpawnSpec.Check,
// and that it names id). It leaves the file where it is: the quota reads
// the specs of others with it, to count them by parent. A spec that does
// not exist is an error matching os.ErrNotExist.
func (d Dir) ReadSpawnSpec(id string) (*SpawnSpec, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	b, err := readBounded(d.SpawnSpecPath(id), MaxSpawnSpec)
	if err != nil {
		return nil, err
	}
	var s SpawnSpec
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrInvalidSpawnSpec, id, err)
	}
	if s.ID != id {
		return nil, fmt.Errorf("%w: the spec of %s names %q", ErrInvalidSpawnSpec, id, s.ID)
	}
	if err := s.Check(); err != nil {
		return nil, err
	}
	return &s, nil
}

// TakeSpawnSpec reads the spawn spec of the conversation id as
// ReadSpawnSpec does, removes it, and returns it: what the host started
// for the id does once, before it writes its record. A spec that is there
// but cannot be taken (too large, not a regular file, corrupt, or naming
// another id) is removed all the same and its error returned: only the
// host of the id reads it, nothing would ever fix it, and left there it
// would hold a place of the quota until it went stale. An id that is not
// Valid touches no file.
func (d Dir) TakeSpawnSpec(id string) (*SpawnSpec, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	s, err := d.ReadSpawnSpec(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if rmErr := d.RemoveSpawnSpec(id); rmErr != nil && err == nil {
		// A spec that stays would be taken again by a second host of the
		// id; the take fails rather than hand it out twice.
		return nil, rmErr
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// RemoveSpawnSpec removes the spawn spec of the conversation id; one that
// is gone already is no error.
func (d Dir) RemoveSpawnSpec(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if err := os.Remove(d.SpawnSpecPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// PendingSpawn is one spec found by SpawnSpecs: its id and the time it was
// last written, from the file itself (lstat, so a symlink's own time).
type PendingSpawn struct {
	ID       string
	Modified time.Time
}

// SpawnSpecs lists the specs of the spawn directory, in the order of their
// ids, reading only their names and times: every <id>.json whose id is
// Valid. Temporary files of a write and other names are passed over. A
// spawn directory that does not exist lists nothing. The quota counts the
// list, so it is complete or an error: a directory of more than
// maxSpawnNames names is one matching ErrTooManyFiles, and no list.
func (d Dir) SpawnSpecs() ([]PendingSpawn, error) {
	f, err := openDir(d.Spawn())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer f.Close()
	names, err := f.Readdirnames(maxSpawnNames + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("store: %w", err)
	}
	if len(names) > maxSpawnNames {
		return nil, fmt.Errorf("%w: %s has more than %d names", ErrTooManyFiles, d.Spawn(), maxSpawnNames)
	}
	slices.Sort(names)
	var out []PendingSpawn
	for _, name := range names {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !Valid(id) {
			continue
		}
		fi, err := os.Lstat(d.SpawnSpecPath(id))
		if err != nil {
			continue
		}
		out = append(out, PendingSpawn{ID: id, Modified: fi.ModTime()})
	}
	return out, nil
}

// SpawnSpecTime returns the time the spawn spec of the conversation id was
// last written, from the file itself (lstat), as SpawnSpecs gives it: the
// time the quota measures a spec's age by. A spec that does not exist is
// an error matching os.ErrNotExist.
func (d Dir) SpawnSpecTime(id string) (time.Time, error) {
	if err := checkID(id); err != nil {
		return time.Time{}, err
	}
	fi, err := os.Lstat(d.SpawnSpecPath(id))
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

// MaxSpawnTimes bounds the times SpawnTimes reads and WriteSpawnTimes
// writes: the most a rate of spawns a minute may be (the bound of the
// rate of the ai-spawn directive of internal/config).
const MaxSpawnTimes = 600

// maxSpawnTimesFile bounds the file of SpawnTimes: MaxSpawnTimes times of
// some 40 bytes each as JSON, with room to spare.
const maxSpawnTimesFile = 64 << 10

// SpawnTimes reads <state>/ai/rate/<id>.json, the times at which the
// conversation id spawned its recent conversations, as WriteSpawnTimes
// wrote them, at most maxSpawnTimesFile bytes. The spawn rate limit is
// kept there rather than in its host, so that a host that ends and a new
// one of the same conversation share one window. A file that does not
// exist is no times and no error; one that cannot be read or parsed, or
// that holds more than MaxSpawnTimes times, is an error.
func (d Dir) SpawnTimes(id string) ([]time.Time, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	b, err := readBounded(d.SpawnTimesPath(id), maxSpawnTimesFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ts []time.Time
	if err := json.Unmarshal(b, &ts); err != nil {
		return nil, fmt.Errorf("store: the spawn times of %s: %w", id, err)
	}
	if len(ts) > MaxSpawnTimes {
		return nil, fmt.Errorf("store: the spawn times of %s: %d, more than %d", id, len(ts), MaxSpawnTimes)
	}
	return ts, nil
}

// WriteSpawnTimes writes the times of SpawnTimes of the conversation id,
// atomically with mode 0600, creating the rate directory 0700 under a
// state directory it makes as Make does; no times remove the file. More
// than MaxSpawnTimes times are refused and nothing is written. The spawn
// quota calls it under its lock; nothing else should.
func (d Dir) WriteSpawnTimes(id string, ts []time.Time) error {
	if err := checkID(id); err != nil {
		return err
	}
	if len(ts) > MaxSpawnTimes {
		return fmt.Errorf("store: the spawn times of %s: %d, more than %d", id, len(ts), MaxSpawnTimes)
	}
	if len(ts) == 0 {
		if err := os.Remove(d.SpawnTimesPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: %w", err)
		}
		return nil
	}
	b, err := json.Marshal(ts)
	if err != nil {
		return fmt.Errorf("store: the spawn times of %s: %w", id, err)
	}
	if err := d.Make(); err != nil {
		return err
	}
	if err := ownDir(d.Rate()); err != nil {
		return err
	}
	return writeAtomic(d.SpawnTimesPath(id), append(b, '\n'))
}
