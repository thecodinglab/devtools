package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"devtools/internal/platform"
)

// ViewFile is <state>/ai/views/<pid>.json, what a devtools ai keeps that
// shows a conversation whose host is another process (devtools ai resume
// of one that runs elsewhere). It has no run file, since it runs nothing,
// so the server would not know which conversation its pane shows
// (proto.Agent.Conversation). The view writes the file when it opens the
// conversation, again when it changes to another, and removes it at its
// end.
//
// As with a run file the reader is internal/agent/resume, which imports no
// ai package, so the format stays flat: an object with exactly these two
// members. Start is platform.StartTime of the process, and a file whose
// Start is not that of the process with the pid belongs to a view that was
// killed. The server takes it for Agent.Conversation only, never for what
// a pane resumes after a restart.
type ViewFile struct {
	ID    string `json:"id"`
	Start int64  `json:"start"`
}

// MaxViewFile bounds what is read of a view file.
const MaxViewFile = 4 << 10

// Views returns <root>/views, which WriteViewFile creates.
func (d Dir) Views() string { return filepath.Join(d.root, "views") }

// ViewPath returns the path of the view file of the process pid.
func (d Dir) ViewPath(pid int) string { return filepath.Join(d.Views(), strconv.Itoa(pid)+".json") }

// WriteViewFile writes the view file of the process pid, atomically with
// mode 0600.
func (d Dir) WriteViewFile(pid int, v ViewFile) error {
	if err := checkID(v.ID); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("store: the view file: %w", err)
	}
	if err := d.Make(); err != nil {
		return err
	}
	if err := ownDir(d.Views()); err != nil {
		return err
	}
	return writeAtomic(d.ViewPath(pid), append(b, '\n'))
}

// RemoveViewFile removes the view file of the process pid; one that is
// gone already is no error.
func (d Dir) RemoveViewFile(pid int) error {
	if err := os.Remove(d.ViewPath(pid)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// HoldView writes the view file of this process for the conversation id,
// and returns what removes it at the end of the view. The files of views
// that were killed, among the first maxScan names of the directory, go
// first: nobody else removes them.
func (d Dir) HoldView(id string) (release func(), err error) {
	pid := os.Getpid()
	start, err := platform.StartTime(pid)
	if err != nil {
		return nil, fmt.Errorf("store: the view file: %w", err)
	}
	d.pruneViews()
	if err := d.WriteViewFile(pid, ViewFile{ID: id, Start: start}); err != nil {
		return nil, err
	}
	return func() { d.RemoveViewFile(pid) }, nil
}

// pruneViews removes the view files whose process has gone, or is another
// one that got its pid.
func (d Dir) pruneViews() {
	f, err := openDir(d.Views())
	if err != nil {
		return
	}
	names, _ := f.Readdirnames(maxScan)
	f.Close()
	for _, name := range names {
		digits, ok := strings.CutSuffix(name, ".json")
		pid, err := strconv.Atoi(digits)
		if !ok || err != nil || pid <= 0 || strconv.Itoa(pid) != digits {
			continue
		}
		b, err := readBounded(d.ViewPath(pid), MaxViewFile)
		var v ViewFile
		if err != nil || json.Unmarshal(b, &v) != nil {
			continue
		}
		if start, err := platform.StartTime(pid); err != nil || start != v.Start {
			d.RemoveViewFile(pid)
		}
	}
}
