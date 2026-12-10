package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"devtools/internal/ai/harness"
)

// The files a driver hands its harness by path (harness.Files): claude's
// appended system prompt and its MCP config, which holds the credential of
// the devtools MCP process. They live in <root>/mcp, a directory of mode
// 0700, each of mode 0600, named
//
//	<key>.<session>.<kind>
//
// with key the conversation's socket key (Key), session sixteen random hex
// digits for one harness session, and kind the harness.File kind. The host
// removes a session's files when the session has ended (Remove), and the
// next host of a conversation removes what a host killed outright left
// (RemoveSessionFiles), under the conversation's lock.

// MaxSessionFile bounds one file a session writes: the carried context is
// bounded by its share of the context window, a quarter of a million
// tokens at most, and an MCP config is a few hundred bytes.
const MaxSessionFile = 8 << 20

// maxScan bounds the entries of <root>/mcp that RemoveSessionFiles looks
// at: a few files per live session of every conversation of the machine.
const maxScan = 10000

// MCP returns <root>/mcp, the directory of the files of harness sessions.
func (d Dir) MCP() string { return filepath.Join(d.root, "mcp") }

// SessionFiles writes the files of one harness session of a conversation;
// it is the harness.Files the host hands the driver. It is safe for
// concurrent use.
type SessionFiles struct {
	dir    string
	prefix string // "<key>.<session>."

	mu      sync.Mutex
	written map[string]string // kind -> path
	removed bool
}

var _ harness.Files = (*SessionFiles)(nil)

// SessionFiles returns the files of a new harness session of the
// conversation id. Nothing is created before the first Write.
func (d Dir) SessionFiles(id string) (*SessionFiles, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	var b [8]byte
	rand.Read(b[:]) // never fails (crypto/rand)
	return &SessionFiles{
		dir:     d.MCP(),
		prefix:  Key(id) + "." + hex.EncodeToString(b[:]) + ".",
		written: map[string]string{},
	}, nil
}

// validKind reports whether kind may name a file: lower-case letters and
// dashes, at most 32 of them.
func validKind(kind string) bool {
	if kind == "" || len(kind) > 32 {
		return false
	}
	for _, c := range kind {
		if !(c >= 'a' && c <= 'z' || c == '-') {
			return false
		}
	}
	return true
}

// Write creates the file of kind holding data, mode 0600, in <root>/mcp,
// which it makes 0700 first, and returns its absolute path. Each kind is
// written once per session; the file must not exist (O_EXCL), so a file
// someone else put in its place is never written through. A file that
// could not be written whole is removed: it is not among the files Remove
// removes, so Write removes it itself, by the path it created, before it
// returns the error.
func (f *SessionFiles) Write(kind string, data []byte) (string, error) {
	if !validKind(kind) {
		return "", fmt.Errorf("store: no file kind %q", kind)
	}
	if len(data) > MaxSessionFile {
		return "", fmt.Errorf("store: the %s file of %d bytes is larger than %d", kind, len(data), MaxSessionFile)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removed {
		return "", errors.New("store: the session's files were removed")
	}
	if _, ok := f.written[kind]; ok {
		return "", fmt.Errorf("store: the %s file of the session is written already", kind)
	}
	if err := ownDir(f.dir); err != nil {
		return "", err
	}
	path := filepath.Join(f.dir, f.prefix+kind)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("store: %w", err)
	}
	_, err = file.Write(data)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return "", fmt.Errorf("store: %w", err)
	}
	f.written[kind] = path
	return path, nil
}

// Paths returns the paths of the files written, by kind.
func (f *SessionFiles) Paths() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.written))
	for k, p := range f.written {
		out[k] = p
	}
	return out
}

// Remove removes every file the session wrote; a later Write fails. A
// file that is gone already is no error. A nil SessionFiles has none.
func (f *SessionFiles) Remove() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = true
	var errs []error
	for kind, path := range f.written {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("store: %w", err))
			continue
		}
		delete(f.written, kind)
	}
	return errors.Join(errs...)
}

// RemoveSessionFiles removes the files of every harness session of the
// conversation id that are left in <root>/mcp, and returns how many it
// removed. Only the host of the conversation calls it, holding the lock,
// so no session of the conversation runs: what is there was left by a host
// that was killed. It looks at the first maxScan entries of the directory
// and removes only regular files named with the conversation's key; a
// directory that does not exist holds none.
func (d Dir) RemoveSessionFiles(id string) (int, error) {
	if err := checkID(id); err != nil {
		return 0, err
	}
	dir, err := os.Open(d.MCP())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	defer dir.Close()
	// The names are gathered first and removed after: removing entries
	// while the directory is read may make the read skip others.
	prefix := Key(id) + "."
	var names []string
	var errs []error
	for seen := 0; seen < maxScan; {
		entries, err := dir.ReadDir(256)
		for _, e := range entries {
			seen++
			if strings.HasPrefix(e.Name(), prefix) && e.Type().IsRegular() {
				names = append(names, e.Name())
			}
		}
		if errors.Is(err, io.EOF) || len(entries) == 0 {
			break
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("store: %w", err))
			break
		}
	}
	n := 0
	for _, name := range names {
		if err := os.Remove(filepath.Join(d.MCP(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("store: %w", err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}
