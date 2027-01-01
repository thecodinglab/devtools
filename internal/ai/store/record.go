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
	"syscall"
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

	// Turns counts the turns of the conversation that have ended, in
	// every segment; the host writes it at the end of each turn, so that
	// a host that starts again knows how many turns the last segment had.
	Turns int `json:"turns,omitempty"`

	// SpawnTurn is the TurnRef of the message a spawn sent as the first
	// prompt of a spawned conversation, "" for any other conversation:
	// conversation_status and conversation_wait of the parent are bound to
	// that turn (section 7 of the plan).
	SpawnTurn harness.TurnRef `json:"spawn_turn,omitempty"`

	// LastTurn is the outcome of the conversation's last turn that ended,
	// or that its harness ended before it finished, nil before the first:
	// the host writes it at the end of every turn and once more when it
	// stops, so that a conversation whose host has gone (an idle exit, a
	// stop) still answers for its last turn, and a host that starts again
	// answers ai.turn for it.
	LastTurn *LastTurn `json:"last_turn,omitempty"`

	// TurnBase is the git snapshot of the conversation's directory taken
	// before the message that started the latest turn begun from idle
	// reached the harness, nil before the first such turn, outside a git
	// worktree, and in a record written before it was kept. A steered or
	// queued message and a slash command take none, and a snapshot that
	// failed or took too long leaves the one before in place, so Ref says
	// which turn it was taken for.
	TurnBase *TurnBase `json:"turn_base,omitempty"`

	// ContinuedFrom is the conversation a spawn with continue_from made
	// this one continue (section 7 of the plan), nil for any other; Forked
	// says that it was forked from that conversation's harness session
	// rather than started with its newest turns carried. The session of a
	// fork is the new one its harness reports, in the first segment, never
	// the source's: a resume of this conversation must not continue the
	// source. ForkedSession is the source's session the fork was made from
	// (SpawnFork.Session), "" for a record written before it was kept: a
	// fork whose first segment never ran a turn is made again from it,
	// since the new session may not be stored by its harness yet, and a
	// session the harness reports that is this one is never recorded.
	ContinuedFrom *SourceRef `json:"continued_from,omitempty"`
	Forked        bool       `json:"forked,omitempty"`
	ForkedSession string     `json:"forked_session,omitempty"`

	// NotifyParent is set for a conversation spawned with notify (section
	// 2 of the plan, "Results back to the parent"): at the end of each of
	// its turns its host asks the host of Parent to queue a short note of
	// it (ai.notify). It is never set without a Parent, and a parent
	// queues a note only for a child whose record has it.
	NotifyParent bool `json:"notify_parent,omitempty"`

	// Asking is the request the conversation waits on the user for while
	// its status is blocked, nil while it is not: the oldest open one,
	// which a view's card shows first. A conversation spawned with notify
	// asks its parent's host to queue a note of it (ai.notify with a
	// request), and the parent composes that note from this record.
	Asking *Asking `json:"asking,omitempty"`

	// Clients are the ids senders gave their messages (wire.Send.Client),
	// the newest wire.MaxClients of them, in the order they came, and
	// ClientsDropped the time in the newest id let go for a later one, in
	// milliseconds since 1970, 0 while none was: an id that is not here and
	// not newer than it may have been sent (host/client.go). A rewind keeps
	// both; a fork starts without.
	Clients        []Client `json:"clients,omitempty"`
	ClientsDropped int64    `json:"clients_dropped,omitempty"`

	// First is the first message of a conversation that was prepared
	// (Prepared.First), nil for any other.
	First *First `json:"first,omitempty"`

	Segments []Segment `json:"segments"`
}

// Client is a message by its sender's id: Ref is what the message got from
// the harness, "" from before the harness gets it until the ref is known. A
// host that finds one without a ref in the record of a host before it cannot
// tell whether the message was sent.
type Client struct {
	ID  string          `json:"id"`
	Ref harness.TurnRef `json:"ref,omitempty"`
}

// Asking is a request a conversation waits on the user for: the request's
// id, its kind and its title, cut to MaxAskingTitle bytes, which are the
// harness's text, untrusted; Subagent is set when one of the harness's
// agents asks rather than its own turn.
type Asking struct {
	Request  string              `json:"request"`
	Kind     harness.RequestKind `json:"kind,omitempty"`
	Title    string              `json:"title,omitempty"`
	Subagent bool                `json:"subagent,omitempty"`
}

// MaxAskingTitle bounds the title an Asking keeps, in bytes.
const MaxAskingTitle = 200

// LastTurn is the outcome of a turn as the record keeps it. Ref is the ref
// of the message that started it and Also the refs that share it (claude
// messages steered into it, messages a switch handed to the next harness
// under a new ref), at most MaxLastRefs of them. Ended is set when the
// harness ended before the turn did; otherwise Status and Err say how it
// ended. Final is its final message, cut to wire.FinalMax bytes and marked
// FinalTruncated when it was longer, and Usage the turn's usage.
type LastTurn struct {
	Ref            harness.TurnRef    `json:"ref"`
	Also           []harness.TurnRef  `json:"also,omitempty"`
	Ended          bool               `json:"ended,omitempty"`
	Status         harness.TurnStatus `json:"status,omitempty"`
	Err            string             `json:"err,omitempty"`
	Final          string             `json:"final,omitempty"`
	FinalTruncated bool               `json:"final_truncated,omitempty"`
	Usage          *harness.Usage     `json:"usage,omitempty"`
}

// TurnBase is a snapshot of the worktree a turn began from: Tree is the
// id of the git tree object that holds every file of the worktree as it
// was (tracked ones and untracked ones that are not ignored), written as
// an unreachable object of the repository; Dir is the directory it was
// taken in, the conversation's; Top is the top level of the worktree git
// took it of, as git names it (rev-parse --show-toplevel), which is not
// the worktree Dir lies in when Dir is in a nested repository or a
// submodule, and "" in a record written before it was kept; Started is
// when it was taken; Ref is the public ref of the message whose turn it
// precedes.
type TurnBase struct {
	Ref     harness.TurnRef `json:"ref"`
	Tree    string          `json:"tree"`
	Dir     string          `json:"dir"`
	Top     string          `json:"top,omitempty"`
	Started time.Time       `json:"started"`
}

// MaxLastRefs bounds LastTurn.Also: a turn shares its outcome with few
// messages, and the record stays small.
const MaxLastRefs = 16

// Segment is one harness session of a conversation (section 5). FromTurn
// is the number of turns that had ended when it began, ToTurn the number
// when it ended, at a switch; the last segment has no ToTurn and counts
// up to Record.Turns. ContextMax is the context window, in tokens, that
// the harness last reported in the segment, 0 before it reported one; a
// switch to the harness sizes the carried context by it. Adopted marks
// the first segment of a conversation that began by resuming a session
// the harness kept itself: earlier versions of devtools ai resume took
// over a claude or codex session picked there, and none does any more.
// It is still read, so that such a conversation goes on: its session has
// turns of its own, which the record does not count, so it is resumed,
// never started afresh, even before the first turn of devtools.
//
// Model is the model the segment's session runs, which a resume asks for:
// the one asked for, then each the session reports, a /model's among them.
// Took is the first model the session reported, the one that took over at
// the switch, which the divider of the segment names; "" until it
// reports one, and in a record written before it was kept.
//
// Fork is set on the segment a rewind or a fork at a message began
// (section 5 of the plan, "Rewinding and forking"): the session of the
// segment was forked from Fork.Session, cut before Fork.Cut, or whole. Until the
// segment has had a turn, every start of it forks again from there, since
// the harness may not have stored the new session yet, and a session the
// harness reports that is Fork.Session is never recorded.
//
// Stale marks a segment whose session holds turns the conversation no
// longer has: a rewind cut them from the conversation, and the session
// went on past the cut, in this segment or in a later one the rewind
// dropped. Such a session is never resumed; a harness that comes back
// starts from the conversation's own items instead.
//
// Restarted marks a segment the host began by starting the harness of the
// segment before it again, after that harness exited unexpectedly or was
// ended because it did not stop after an interrupt (host/recover.go): the
// same harness, resuming the same session when it could, else a new one
// with the conversation's items carried. A view draws no divider for it.
//
// Carried is what the switch of harness that began the segment carried to
// its session (harness.Carried), which the divider of the segment says;
// nil for a segment no switch began (the first, a restart, a rewind's), and
// in a record written before it was kept.
type Segment struct {
	Harness        harness.Name     `json:"harness"`
	HarnessSession string           `json:"harness_session,omitempty"`
	Model          string           `json:"model,omitempty"`
	Took           string           `json:"took,omitempty"`
	FromTurn       int              `json:"from_turn"`
	ToTurn         *int             `json:"to_turn,omitempty"`
	ContextMax     int64            `json:"context_max,omitempty"`
	Adopted        bool             `json:"adopted,omitempty"`
	Fork           *SegmentFork     `json:"fork,omitempty"`
	Stale          bool             `json:"stale,omitempty"`
	Restarted      bool             `json:"restarted,omitempty"`
	Carried        *harness.Carried `json:"carried,omitempty"`
}

// SegmentFork is where the session of a segment was forked from: Session,
// a session of the segment's harness, cut before the message Cut names,
// or whole when Cut is nil. A whole fork of another conversation, From,
// names the last entry of From's log it copied, by its item After and its
// count Logged: a fork made again later is cut before the first message
// of the user From logged after it, so that it holds no turn From ran
// since (host/rewind.go).
type SegmentFork struct {
	Session string       `json:"session"`
	Cut     *harness.Cut `json:"cut,omitempty"`
	From    string       `json:"from,omitempty"`
	After   string       `json:"after,omitempty"`
	Logged  int          `json:"logged,omitempty"`
}

// SegmentTurns returns the number of turns that ended in the segment at
// index i: up to its ToTurn, or up to Turns for a segment that has not
// ended. A record written by hand with turns out of order counts none.
func (r *Record) SegmentTurns(i int) int {
	if i < 0 || i >= len(r.Segments) {
		return 0
	}
	s := r.Segments[i]
	to := r.Turns
	if s.ToTurn != nil {
		to = *s.ToTurn
	}
	return max(0, to-s.FromTurn)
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

// Discard removes the record of the conversation id, its carried context,
// and its item log when the log is empty: what a host leaves of a new
// conversation whose start failed, so that the record does not claim a
// harness session that nothing runs. The caller holds the
// conversation's lock. A log that holds entries, of a conversation this
// is not the first start of, is left alone; files that are gone already
// are no error.
func (d Dir) Discard(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if err := os.Remove(d.RecordPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Remove(d.CarriedPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	if fi, err := os.Lstat(d.ItemsPath(id)); err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
		if err := os.Remove(d.ItemsPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: %w", err)
		}
	}
	return nil
}

// The bounds of Records. A conversation has up to four files in the
// conversations directory (record, lock, item log, carried context), so
// the names read are bounded by a multiple of the records kept: a directory of millions of
// stray files costs no more than maxRecordNames of them.
const (
	MaxRecords     = 10000
	maxRecordNames = 4 * MaxRecords
	recordBatch    = 256
)

// RecordList is the result of Records.
type RecordList struct {
	// Records are in the order of their ids, each read as ReadRecord
	// reads it.
	Records []*Record
	// Skipped counts the <id>.json files that could not be read or
	// parsed, that are not regular files (a fifo is never opened in a way
	// that blocks), or that name another id: they are left out, never fail
	// the listing.
	Skipped int
	// Truncated is set when the directory held more than maxRecordNames
	// names, or more than MaxRecords records, and the rest were not
	// looked at.
	Truncated bool
}

// Records lists the records of the conversations directory: every
// <id>.json whose id is Valid, read at most MaxRecord bytes each, at most
// MaxRecords of them, from at most maxRecordNames names of the directory.
// Other names (locks, item logs, temporary files of a write) are passed
// over unread. A conversations directory that does not exist lists
// nothing; only one that exists and cannot be read is an error.
func (d Dir) Records() (RecordList, error) {
	f, err := openDir(d.Conversations())
	if errors.Is(err, os.ErrNotExist) {
		return RecordList{}, nil
	}
	if err != nil {
		return RecordList{}, fmt.Errorf("store: %w", err)
	}
	defer f.Close()
	var out RecordList
	var names []string
	for len(names) < maxRecordNames {
		batch, err := f.Readdirnames(min(recordBatch, maxRecordNames-len(names)))
		names = append(names, batch...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return RecordList{}, fmt.Errorf("store: %w", err)
		}
	}
	if len(names) >= maxRecordNames {
		if probe, _ := f.Readdirnames(1); len(probe) > 0 {
			out.Truncated = true
		}
	}
	slices.Sort(names)
	for _, name := range names {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !Valid(id) {
			continue
		}
		if len(out.Records) == MaxRecords {
			out.Truncated = true
			break
		}
		r, err := d.ReadRecord(id)
		if err != nil {
			out.Skipped++
			continue
		}
		out.Records = append(out.Records, r)
	}
	return out, nil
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

// ErrNotRegular is the error of a state file that is not a regular file,
// or a symlink to one: a fifo or a device under a valid name is never
// read.
var ErrNotRegular = errors.New("store: not a regular file")

// openRead opens the file at path for reading if it is a regular file, or
// a symlink to one. It opens it non-blocking, so that a fifo cannot block
// the open (and with it a listing, past any deadline of its caller), and
// checks what it opened through the descriptor; anything that is not
// regular is closed unread and is ErrNotRegular. O_NONBLOCK changes
// nothing for the reads of a regular file. A path that does not exist is
// an error matching os.ErrNotExist.
func openRead(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	return f, fi, nil
}

// openDir opens the directory at path for reading its names, as a
// directory only and non-blocking: a fifo in its place fails the open
// instead of blocking it.
func openDir(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
}

// readBounded reads the file at path when it is regular (openRead) and
// has at most max bytes.
func readBounded(path string, max int64) ([]byte, error) {
	f, _, err := openRead(path)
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
