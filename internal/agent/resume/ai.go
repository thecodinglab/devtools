package resume

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// AI resumes a conversation of devtools ai (section 6 of
// docs/ai-plan.md). The host of a conversation, the devtools ai process in
// the pane, keeps <state>/ai/run/<pid>.json while it runs, named by its own
// pid and holding the conversation's id among a few other members
// (internal/ai/store.RunFile). Its format is devtools's own, so this
// reader parses it here without importing any ai package (import rule 6:
// the package imports the standard library and internal/agent only).
// `devtools ai resume <id>` starts a new host of the conversation; when
// the old host is still stopping (a cold restart sends it only SIGHUP, P0)
// it waits for it up to two seconds.
//
// The run file names its host by the pid and by host_start, the host's own
// start time as it read it (platform.StartTime); it is taken only for the
// process that has both, whose Start the server read the same way. A
// process without a known start time is found nothing for.
//
// State is <state>/ai, the server's to say: DEVTOOLS_AI_STATE when that
// is set and not empty, else the ai directory of the server's state
// directory, the rule the hosts in its panes follow with the environment
// they inherit. A resumer without it, or with a relative one, finds
// nothing; Valid and Command need none.
type AI struct {
	State string
}

// maxRunFile bounds the read of a run file: a few hundred bytes are
// written (the harness's argv is the longest member), and the host's own
// bound is 64 KiB.
const maxRunFile = 64 << 10

func (r AI) Lookup(a Process) (string, bool) {
	if a.Pid <= 0 || a.Start == 0 || r.State == "" || !filepath.IsAbs(r.State) {
		return "", false
	}
	b, ok := readRegular(filepath.Join(r.State, "run", strconv.Itoa(a.Pid)+".json"), maxRunFile)
	if !ok {
		return "", false
	}
	var rf struct {
		ID        string `json:"id"`
		HostStart int64  `json:"host_start"`
	}
	if err := json.Unmarshal(b, &rf); err != nil || !isConversationID(rf.ID) {
		return "", false
	}
	// A run file whose host was killed stays behind under its pid; a
	// later process that gets the pid (after a reboot, the pids start over)
	// runs some other conversation, or none, until it writes its own.
	if rf.HostStart != a.Start {
		return "", false
	}
	return rf.ID, true
}

// maxViewFile bounds the read of a view file, as the view's own bound does
// (internal/ai/store.MaxViewFile).
const maxViewFile = 4 << 10

// Viewed is the conversation the process a shows without running it: a view
// of a conversation whose host is another process has no run file and keeps
// <state>/ai/views/<pid>.json instead, its id and the view's own start time
// (internal/ai/store.ViewFile). It says what a pane shows
// (proto.Agent.Conversation) and never what the pane resumes after a
// restart, so Lookup does not know it.
func (r AI) Viewed(a Process) (string, bool) {
	if a.Pid <= 0 || a.Start == 0 || r.State == "" || !filepath.IsAbs(r.State) {
		return "", false
	}
	b, ok := readRegular(filepath.Join(r.State, "views", strconv.Itoa(a.Pid)+".json"), maxViewFile)
	if !ok {
		return "", false
	}
	var vf struct {
		ID    string `json:"id"`
		Start int64  `json:"start"`
	}
	if err := json.Unmarshal(b, &vf); err != nil || !isConversationID(vf.ID) || vf.Start != a.Start {
		return "", false
	}
	return vf.ID, true
}

// readRegular reads the regular file at path, at most max bytes; ok is
// false for anything else: a file that is longer, one that cannot be read,
// and what is not a regular file. A FIFO is opened without waiting for a
// writer (O_NONBLOCK), so that no path can hold a lookup on its goroutine.
func readRegular(path string, max int) (b []byte, ok bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	// One byte past the bound tells a file that is too long from one that
	// fits exactly; a file cut at the bound is never parsed.
	b, err = io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil || len(b) > max {
		return nil, false
	}
	return b, true
}

func (AI) Valid(id string) bool { return isConversationID(id) }

func (AI) Command(id string) []string { return []string{"devtools", "ai", "resume", id} }

// isConversationID reports whether s has the form of the conversation ids
// devtools ai makes: a version 4 UUID in lower case (variant 10). It is
// the check of internal/ai/store.Valid, which a host applies to every id
// it is given; an id read back from state.json must pass it to become part
// of a command line.
func isConversationID(s string) bool {
	if !isUUID(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if 'A' <= s[i] && s[i] <= 'F' {
			return false
		}
	}
	return s[14] == '4' && (s[19] == '8' || s[19] == '9' || s[19] == 'a' || s[19] == 'b')
}
