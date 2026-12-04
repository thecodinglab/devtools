package resume

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Codex resumes Codex. A running Codex keeps the rollout file of every
// thread it has started or resumed open, from the thread's first message
// on: <home>/sessions/YYYY/MM/DD/rollout-<time>-<id>.jsonl, whose first
// line is the thread's session_meta. The open files are read from
// /proc/<pid>/fd, so Codex is resumed on Linux only; where there is no
// /proc the lookup finds nothing. Seen with Codex 0.172.0; neither the
// files nor their names are a documented interface, so a Codex that
// changes them is simply not resumed. `codex resume <id>` opens the thread
// again.
//
// One process can hold several: a /new leaves the thread before it open,
// and subagents (a spawned thread, a guardian review) have rollout files
// of their own, whose session_meta has a source object {"subagent": ...}
// where the user's threads have a string ("cli"). The thread of the pane
// is the user's thread written to last, else (FromArgs) the thread named
// by `codex resume <id>` in the arguments. A thread switched to with
// /resume is found only once it is written to: until then the one before
// is restored.
type Codex struct{}

// procRoot is the mount point of procfs; the tests replace it.
var procRoot = "/proc"

// maxSessionMeta bounds the read of the first line of a rollout file; the
// real ones are some 25 kilobytes, most of it the base instructions.
const maxSessionMeta = 1 << 20

// rolloutFile is one rollout file a Codex process holds open.
type rolloutFile struct {
	fd       string // its path under /proc/<pid>/fd
	id       string // the thread id in its name
	modified time.Time
}

func (Codex) Lookup(a Process) (string, bool) {
	if a.Pid <= 0 {
		return "", false
	}
	dir := filepath.Join(procRoot, strconv.Itoa(a.Pid), "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	var files []rolloutFile
	for _, e := range entries {
		fd := filepath.Join(dir, e.Name())
		target, err := os.Readlink(fd)
		if err != nil {
			continue
		}
		id, ok := rolloutID(filepath.Base(target))
		if !ok {
			continue
		}
		info, err := os.Stat(fd)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, rolloutFile{fd: fd, id: id, modified: info.ModTime()})
	}
	// The latest first; the ids are UUIDv7, which sort by their time, for
	// files written in the same instant.
	slices.SortFunc(files, func(x, y rolloutFile) int {
		if c := y.modified.Compare(x.modified); c != 0 {
			return c
		}
		return strings.Compare(y.id, x.id)
	})
	for _, f := range files {
		if userThread(f.fd, f.id) {
			return f.id, true
		}
	}
	return "", false
}

// FromArgs is the thread a Codex started as `codex resume <id>` was asked
// to resume (resumedID), for Find when no Codex process holds a rollout
// file open.
func (Codex) FromArgs(a Process) (string, bool) { return resumedID(a.Args) }

// resumedID returns the thread a Codex started as `codex [options] resume
// [options] <id>` was asked to resume: the first UUID after "resume". A
// resumed thread's rollout file is opened only with its next message, so
// until then the arguments are all there is (a restored pane's Codex
// among them).
func resumedID(args []string) (string, bool) {
	i := slices.Index(args, "resume")
	if i < 1 {
		return "", false
	}
	for _, a := range args[i+1:] {
		if isUUID(a) {
			return a, true
		}
	}
	return "", false
}

func (Codex) Valid(id string) bool { return isUUID(id) }

func (Codex) Command(id string) []string { return []string{"codex", "resume", id} }

// rolloutID returns the thread id in the name of a rollout file,
// rollout-<time>-<id>.jsonl.
func rolloutID(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, "rollout-")
	if !ok {
		return "", false
	}
	rest, ok = strings.CutSuffix(rest, ".jsonl")
	if !ok || len(rest) < 37 || rest[len(rest)-37] != '-' {
		return "", false
	}
	id := rest[len(rest)-36:]
	if !isUUID(id) {
		return "", false
	}
	return id, true
}

// userThread reports whether the rollout file at path is the thread id of
// the user, not of a subagent: its first line is a session_meta of that id
// whose source is a string, or absent (the files of older Codex versions).
func userThread(path, id string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	// A line cut by the bound, or not yet written whole, does not parse.
	line, err := bufio.NewReader(io.LimitReader(f, maxSessionMeta)).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return false
	}
	var rec struct {
		Type    string `json:"type"`
		Payload struct {
			ID     string          `json:"id"`
			Source json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &rec) != nil || rec.Type != "session_meta" || !strings.EqualFold(rec.Payload.ID, id) {
		return false
	}
	src := bytes.TrimSpace(rec.Payload.Source)
	return len(src) == 0 || src[0] == '"'
}
