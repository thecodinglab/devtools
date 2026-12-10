package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// RunFile is <state>/ai/run/<pid>.json, the file a live host keeps for
// the conversation it runs. The host with that pid writes it when it
// starts, again once its harness runs, and removes it when it ends; a run
// file whose host is gone is left over from a host that was killed.
//
// Two others read it. The next host of the same conversation ends the
// leftover harness it names (after checking its start time and its argv)
// and removes its socket. resume.AI of the devtools server finds the
// conversation a pane ran from the pid of the pane's program; that reader
// parses the JSON without importing any ai package, so the format stays
// small, flat and stable, an object with exactly these members, every one
// always present:
//
//	{"id": "<conversation id>", "key": "<socket key>", "gen": 3,
//	 "socket": "<absolute path, or \"\" without an endpoint>",
//	 "host_start": 1796836712001234,
//	 "harness_pid": 4242, "harness_start": 1796836712345678,
//	 "harness_argv": ["claude", "-p", "..."]}
//
// host_start is platform.StartTime of the host itself, 0 when it could
// not be read. The pid in the name alone does not name the host: a run
// file whose host was killed stays behind, and the pid can go to another
// process later (after a reboot the pids start over). resume.AI takes the
// run file only for the process that has the pid and that start time.
//
// harness_pid and harness_start are 0 and harness_argv empty before the
// harness runs. harness_start is platform.StartTime of the harness, read
// as soon as it was started: with the pid it names that one process, so
// that a later host never signals a process that got the pid afterwards
// and runs the same command line (every Codex runs `codex app-server`). It
// is 0 when the start time could not be read.
type RunFile struct {
	ID           string   `json:"id"`
	Key          string   `json:"key"`
	Gen          uint64   `json:"gen"`
	Socket       string   `json:"socket"`
	HostStart    int64    `json:"host_start"`
	HarnessPid   int      `json:"harness_pid"`
	HarnessStart int64    `json:"harness_start"`
	HarnessArgv  []string `json:"harness_argv"`
}

// MaxRunFile bounds what ReadRunFile reads: a harness argv is a few
// hundred bytes; the carried context never goes on argv (section 5).
const MaxRunFile = 64 << 10

// maxRunFiles bounds the run files RunFiles looks at: one per live host,
// and the per-machine limit of spawned hosts is 32.
const maxRunFiles = 4096

// WriteRunFile writes the run file of the host with this pid, atomically
// with mode 0600.
func (d Dir) WriteRunFile(pid int, rf RunFile) error {
	if err := checkID(rf.ID); err != nil {
		return err
	}
	if rf.HarnessArgv == nil {
		rf.HarnessArgv = []string{}
	}
	b, err := json.Marshal(rf)
	if err != nil {
		return fmt.Errorf("store: the run file: %w", err)
	}
	return writeAtomic(d.RunPath(pid), append(b, '\n'))
}

// ReadRunFile reads the run file at path, at most MaxRunFile bytes.
func ReadRunFile(path string) (RunFile, error) {
	b, err := readBounded(path, MaxRunFile)
	if err != nil {
		return RunFile{}, err
	}
	var rf RunFile
	if err := json.Unmarshal(b, &rf); err != nil {
		return RunFile{}, fmt.Errorf("store: the run file %s: %w", path, err)
	}
	if !Valid(rf.ID) {
		return RunFile{}, fmt.Errorf("store: the run file %s: %w", path, ErrInvalidID)
	}
	return rf, nil
}

// RemoveRunFile removes the run file of the host with this pid; one that
// is gone already is no error.
func (d Dir) RemoveRunFile(pid int) error {
	if err := os.Remove(d.RunPath(pid)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// Run is one run file found by RunFiles: the host pid its name carries
// and what it holds.
type Run struct {
	Pid int
	RunFile
}

// RunFiles returns the run files that name the conversation id, looking
// at no more than maxRunFiles names of the run directory. Files that
// cannot be read or parsed are skipped: they belong to no conversation
// this host can act for.
func (d Dir) RunFiles(id string) ([]Run, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	all, err := d.Runs()
	if err != nil {
		return nil, err
	}
	var out []Run
	for _, r := range all {
		if r.ID == id {
			out = append(out, r)
		}
	}
	return out, nil
}

// Runs returns every run file of the run directory, of any conversation,
// looking at no more than maxRunFiles names of it: the index reads them
// once to tell which conversations are live. Files that cannot be read or
// parsed, that are not regular files (never opened in a way that blocks),
// and names that are not <pid>.json, are skipped. A run directory that
// does not exist has no run files.
func (d Dir) Runs() ([]Run, error) {
	f, err := openDir(d.Run())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer f.Close()
	names, err := f.Readdirnames(maxRunFiles)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("store: %w", err)
	}
	var out []Run
	for _, name := range names {
		digits, ok := strings.CutSuffix(name, ".json")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(digits)
		if err != nil || pid <= 0 || strconv.Itoa(pid) != digits {
			continue
		}
		rf, err := ReadRunFile(d.RunPath(pid))
		if err != nil {
			continue
		}
		out = append(out, Run{Pid: pid, RunFile: rf})
	}
	return out, nil
}
