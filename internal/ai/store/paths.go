// Package store holds the files of devtools ai under its state directory
// (section 2 of docs/ai-plan.md, "Records and locks" and "Host endpoint";
// section 5 for the record):
//
//	<state>/ai/conversations/<id>.json         the record, written only by its host
//	<state>/ai/conversations/<id>.lock         the host's exclusive flock
//	<state>/ai/conversations/<id>.items.ndjson the item log, append-only and bounded
//	<state>/ai/conversations/<id>.carried.json the turns a spawn with continue_from carried in (spawn.go)
//	<state>/ai/run/<pid>.json                  the run file of the host with this pid
//	<state>/ai/run/<key>.<gen>.sock            the host's unix endpoint
//	<state>/ai/mcp/<key>.<session>.<kind>      a file a harness session reads by path (files.go)
//	<state>/ai/spawn/<id>.json                 the spec of a spawned conversation, until its host takes it (spawn.go)
//	<state>/ai/rate/<id>.json                  the times of a conversation's recent spawns, for its rate limit (spawn.go)
//	<state>/ai/quota.lock                      the flock of the per-machine spawn quota (internal/ai/spawn)
//	<state>/ai/log/<id>.log                    the output of a headless host (P3)
//	<state>/ai/images/<16 hex>/<name>          an image a view took from the clipboard (images.go)
//	<state>/ai/drafts/<id>.json                what a view's composer holds of the conversation, unsent (drafts.go)
//	<state>/ai/prepared/<id>.json              a conversation started from a phone, until its first message is sent (prepared.go)
//	<state>/ai/prepared/<id>.failed            why the last start of a conversation failed (startfailure.go)
//	<state>/ai/views/<pid>.json                the conversation a view shows whose host is another process (viewfile.go)
//
// The state directory is fixed once, by Resolve: DEVTOOLS_AI_STATE when it
// is set to an absolute path, else proto.StateDir()/ai. The host passes it
// on in DEVTOOLS_AI_STATE to everything it starts (the harness, and from
// P2 on the MCP child and spawned hosts), so that a change of HOME or
// XDG_STATE_HOME on the way cannot split one conversation over two
// directories.
//
// Every directory store makes is 0700 and every file 0600: a record names
// the user's directories and the first line of their messages, and the
// item log holds the transcript.
//
// The item log is this package's choice; the plan does not say where the
// devtools transcript lives. A resumed host reads it back, bounded, to
// draw the history, and P2's carried context reads it when the
// conversation switches harness.
package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"devtools/internal/proto"
)

// EnvState names the variable that fixes the state directory of devtools
// ai for the host and everything it starts.
const EnvState = proto.EnvAIState

// Dir is the state directory of devtools ai, <state>/ai. The zero value
// is not usable; Resolve or At returns one.
type Dir struct {
	root string
}

// Resolve returns the state directory: $DEVTOOLS_AI_STATE when it is an
// absolute path, else proto.StateDir()/ai. A relative DEVTOOLS_AI_STATE is
// an error rather than ignored: it was set by a host, and a host only sets
// absolute paths.
func Resolve() (Dir, error) {
	if s := os.Getenv(EnvState); s != "" {
		if !filepath.IsAbs(s) {
			return Dir{}, fmt.Errorf("store: %s %q is not an absolute path", EnvState, s)
		}
		return Dir{root: filepath.Clean(s)}, nil
	}
	st, err := proto.StateDir()
	if err != nil {
		return Dir{}, err
	}
	return Dir{root: filepath.Join(st, "ai")}, nil
}

// At returns the state directory at root, an absolute path; tests and
// Resolve use it.
func At(root string) Dir { return Dir{root: filepath.Clean(root)} }

// Root returns the directory itself.
func (d Dir) Root() string { return d.root }

// Env returns "DEVTOOLS_AI_STATE=<root>", for the environment of the
// processes the host starts.
func (d Dir) Env() string { return EnvState + "=" + d.root }

// Conversations returns <root>/conversations.
func (d Dir) Conversations() string { return filepath.Join(d.root, "conversations") }

// Run returns <root>/run, the directory of the run files and the sockets.
func (d Dir) Run() string { return filepath.Join(d.root, "run") }

// Spawn returns <root>/spawn, the directory of the spawn specs. Make
// does not create it; WriteSpawnSpec does, 0700, when it writes the first.
func (d Dir) Spawn() string { return filepath.Join(d.root, "spawn") }

// SpawnSpecPath returns the path of the spawn spec of the conversation id.
func (d Dir) SpawnSpecPath(id string) string { return filepath.Join(d.Spawn(), id+".json") }

// Rate returns <root>/rate, the directory of the times of the recent
// spawns of each conversation (SpawnTimes). Make does not create it;
// WriteSpawnTimes does, 0700, when it writes the first.
func (d Dir) Rate() string { return filepath.Join(d.root, "rate") }

// SpawnTimesPath returns the path of the spawn times of the conversation
// id, <root>/rate/<id>.json.
func (d Dir) SpawnTimesPath(id string) string { return filepath.Join(d.Rate(), id+".json") }

// QuotaLockPath returns <root>/quota.lock, the file whose flock serializes
// the reservations of the per-machine spawn quota.
func (d Dir) QuotaLockPath() string { return filepath.Join(d.root, "quota.lock") }

// Logs returns <root>/log, the directory of the output of headless hosts.
// Make does not create it; MakeLogs does.
func (d Dir) Logs() string { return filepath.Join(d.root, "log") }

// LogPath returns the path of the log of the headless host of the
// conversation id, <root>/log/<id>.log. The id must be Valid; the caller
// checks it, as for every path of this package.
func (d Dir) LogPath(id string) string { return filepath.Join(d.Logs(), id+".log") }

// MakeLogs makes the state directory as Make does, and the log directory
// in it, 0700.
func (d Dir) MakeLogs() error {
	if err := d.Make(); err != nil {
		return err
	}
	return ownDir(d.Logs())
}

// RecordPath returns the path of the record of the conversation id.
func (d Dir) RecordPath(id string) string { return filepath.Join(d.Conversations(), id+".json") }

// LockPath returns the path of the lock of the conversation id.
func (d Dir) LockPath(id string) string { return filepath.Join(d.Conversations(), id+".lock") }

// ItemsPath returns the path of the item log of the conversation id.
func (d Dir) ItemsPath(id string) string {
	return filepath.Join(d.Conversations(), id+".items.ndjson")
}

// CarriedPath returns the path of the carried context of the conversation
// id, which a spawn with continue_from started with (WriteCarried).
func (d Dir) CarriedPath(id string) string {
	return filepath.Join(d.Conversations(), id+".carried.json")
}

// RunPath returns the path of the run file of the host with this pid.
func (d Dir) RunPath(pid int) string { return filepath.Join(d.Run(), fmt.Sprintf("%d.json", pid)) }

// Make creates the state directory, its conversations directory and its
// run directory, each 0700. A directory that exists with a wider mode is
// narrowed to 0700; one that is not a directory, or that belongs to
// another user, is an error.
func (d Dir) Make() error {
	if d.root == "" || !filepath.IsAbs(d.root) {
		return fmt.Errorf("store: the state directory %q is not an absolute path", d.root)
	}
	for _, dir := range []string{d.root, d.Conversations(), d.Run()} {
		if err := ownDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// ownDir creates dir with mode 0700 (and its parents), and makes sure that
// it is a directory of this user with mode 0700.
func ownDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("store: %s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("store: %s belongs to another user", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("store: %w", err)
		}
	}
	return nil
}

// ErrInvalidID is returned for a conversation id that is not of the form
// NewID makes.
var ErrInvalidID = errors.New("store: not a conversation id")

// NewID returns a new conversation id: a version 4 UUID from crypto/rand,
// in lower case, 36 characters.
func NewID() string {
	var b [16]byte
	rand.Read(b[:]) // never fails (crypto/rand)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Valid reports whether id has the form NewID makes: 8-4-4-4-12 lower
// case hex digits, version 4, variant 10. It is the check every path of
// this package relies on, so an id from a file or the wire never names a
// path outside the state directory.
func Valid(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return id[14] == '4' && (id[19] == '8' || id[19] == '9' || id[19] == 'a' || id[19] == 'b')
}

func checkID(id string) error {
	if !Valid(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}
