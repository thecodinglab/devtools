package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"devtools/internal/ai/harness"
)

// The transcripts claude keeps of the agents a session ran
// (harness.AgentTranscripts), read on demand for a view and never kept
// in the conversation. Claude writes them under its configuration
// directory (Driver.ConfigDir), in the session's own directory beside the
// session's transcript, <config>/projects/<project>/<session id>/
// (as Claude Code 2.1.336 lays them out):
//
//	subagents/agent-<agentId>.jsonl                 an Agent call's agent, and a nested one
//	subagents/agent-<agentId>.meta.json             its type, model, description, finished, parentAgentId
//	subagents/workflows/<runId>/journal.jsonl       a workflow's agents as they start and end
//	subagents/workflows/<runId>/agent-<agentId>.jsonl (+ .meta.json)  one agent of it
//	workflows/<runId>.json                          the run's final record, once it has ended; a resume leaves it in place
//	workflows/scripts/<name>-<runId>.js             its script
//
// A nested agent, one that an agent started, lies in subagents/ whoever
// started it: an Agent call's agent, another nested one, or a workflow's
// agent. Its meta names the agent that started it (parentAgentId), which
// is how the session tells that a nested agent is below the agent a view
// reads (below): the chain of parents, at most maxNestDepth long and
// never coming back to an agent of it, must lead to that agent, or for a
// workflow to one of its run's agents, whose files lie in the run's
// directory.
//
// <project> is the session's cwd as claude spells it (system/init's cwd,
// /private/tmp for a macOS /tmp) with every character but a letter or a
// digit made "-" (projectDir). Claude shortens the name of a long path
// with a hash the driver does not make; a session whose directory is not
// found by the name is looked for in every project directory, as the
// index finds a session's file.
//
// The session finds a file from the agent's id alone, never from a path
// a frame or a view gave: an agent id must be one claude makes
// (agentIDPattern), a run id "wf_" and the like (runIDPattern), and
// anything else is no transcript. The session's directory is opened
// once, below the projects directory, as a directory and no symlink, and
// every file of it is opened from that descriptor, a name at a time,
// each directory on the way a directory of its own and no symlink, the
// file a regular file and no symlink, none of them followed nor waited
// on (openIn): a link, even one to another session's files under the
// projects, leads nowhere. Of a file larger than maxTranscriptRead only the tail is
// read, which Omitted tells; a line longer than maxRecordLine is skipped,
// and the records that are no part of a transcript are skipped by their
// type before they are decoded (replay).

// The ids the session accepts for a file's name.
var (
	agentIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	runIDPattern   = regexp.MustCompile(`^wf_[A-Za-z0-9_-]{1,128}$`)
)

// The bounds of a read.
const (
	// maxTranscriptRead is the most read of one file: the tail of a
	// larger one.
	maxTranscriptRead = 32 << 20
	// maxRecordLine is the longest record read; a longer one, such as
	// a tool result of many megabytes, is skipped.
	maxRecordLine = 8 << 20
	// maxMetaRead is the most read of a .meta.json, which holds a few
	// hundred bytes.
	maxMetaRead = 64 << 10
	// maxProjectDirs bounds the project directories looked through
	// for a session's directory, and maxScripts the scripts looked
	// through for a workflow's name.
	maxProjectDirs = 10000
	maxScripts     = 10000
	// maxNestedMetas bounds the nested agents of a transcript whose
	// .meta.json is read to tell whether they have ended.
	maxNestedMetas = 200
	// maxAgentErr bounds the error of a workflow's agent.
	maxAgentErr = 1 << 10
	// maxNestDepth bounds the chain of parents walked to tell that a
	// nested agent is below another.
	maxNestDepth = 8
)

// noTranscript returns an error that wraps harness.ErrNoTranscript.
func noTranscript(format string, args ...any) error {
	return fmt.Errorf("claude: "+format+": %w", append(args, harness.ErrNoTranscript)...)
}

// shownID is an id as an error names it: quoted and cut, since it may be
// anything a caller gave.
func shownID(id string) string { return fmt.Sprintf("%q", harness.CutUTF8(id, 80)) }

// AgentTranscript reads what the agent of run did from claude's files of
// this session: for an agent (harness.AgentTask), its transcript; for a
// workflow (harness.AgentWorkflow), the overview of its run, or, when sub
// names one of its agents, that agent's transcript. A sub that names a
// nested agent, of an agent or of a workflow's agent, at any depth, reads
// that agent's transcript once its chain of parents tells that it is
// below run's (below). Its errors wrap harness.ErrNoTranscript when there
// is no such transcript: an id that is none, a nested agent not below
// run's, a session claude has not named yet, a file that is missing or
// that the session refuses to open.
func (s *Session) AgentTranscript(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
	if err := ctx.Err(); err != nil {
		return harness.AgentDoc{}, err
	}
	s.mu.Lock()
	id, cwd := s.info.ID, s.info.Cwd
	live := s.runGoes(run)
	s.mu.Unlock()
	return readTranscript(ctx, s.configDir, cwd, id, run, sub, live)
}

// runGoes reports whether run is a workflow run an item of the registry
// still runs. Its files cannot always tell: a run resumed after it ended
// (resumeFromRunId) goes on under its id beside the final record of its
// earlier end. mu is held.
func (s *Session) runGoes(run harness.AgentRun) bool {
	if run.Kind != harness.AgentWorkflow || run.ID == "" {
		return false
	}
	for _, it := range s.agents {
		if it.Run.Kind == run.Kind && it.Run.ID == run.ID {
			return true
		}
	}
	return false
}

var _ harness.AgentTranscripts = (*Session)(nil)

// readTranscript is AgentTranscript for the session id of claude's
// configuration directory configDir, whose cwd claude spells cwd. live
// says that run is a workflow run the session still runs (runGoes).
func readTranscript(ctx context.Context, configDir, cwd, id string, run harness.AgentRun, sub string, live bool) (harness.AgentDoc, error) {
	switch run.Kind {
	case harness.AgentTask:
		if !agentIDPattern.MatchString(run.ID) {
			return harness.AgentDoc{}, noTranscript("no agent %s", shownID(run.ID))
		}
		if sub != "" && (!agentIDPattern.MatchString(sub) || sub == run.ID) {
			return harness.AgentDoc{}, noTranscript("no agent %s", shownID(sub))
		}
	case harness.AgentWorkflow:
		if !runIDPattern.MatchString(run.ID) {
			return harness.AgentDoc{}, noTranscript("no workflow run %s", shownID(run.ID))
		}
		if sub != "" && !agentIDPattern.MatchString(sub) {
			return harness.AgentDoc{}, noTranscript("no agent %s", shownID(sub))
		}
	default:
		return harness.AgentDoc{}, noTranscript("claude runs no agent of kind %s", shownID(string(run.Kind)))
	}
	st, err := findSession(configDir, cwd, id)
	if err != nil {
		return harness.AgentDoc{}, err
	}
	defer st.close()
	switch {
	case run.Kind == harness.AgentTask && sub == "":
		return st.agentDoc(ctx, "subagents", run.ID, nil)
	case run.Kind == harness.AgentTask:
		if !st.below(ctx, sub, func(id string) bool { return id == run.ID }) {
			return harness.AgentDoc{}, noTranscript("no agent %s below %s", shownID(sub), shownID(run.ID))
		}
		return st.agentDoc(ctx, "subagents", sub, nil)
	case sub != "" && !st.inRun(run.ID, sub):
		if !st.below(ctx, sub, func(id string) bool { return st.inRun(run.ID, id) }) {
			return harness.AgentDoc{}, noTranscript("no agent %s of the workflow run %s", shownID(sub), shownID(run.ID))
		}
		return st.agentDoc(ctx, "subagents", sub, nil)
	case sub != "":
		ov, err := st.workflow(ctx, run.ID, live, false)
		if err != nil && !errors.Is(err, harness.ErrNoTranscript) {
			return harness.AgentDoc{}, err
		}
		return st.agentDoc(ctx, runDir(run.ID), sub, &ov)
	}
	return st.workflow(ctx, run.ID, live, true)
}

// projectDir returns the name of the project directory of a cwd, as
// claude makes it: every UTF-16 unit of the path that is not an ASCII
// letter or digit becomes "-". A path longer than claude keeps whole gets
// a name the driver does not make, and is found by findSession's search.
func projectDir(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		switch {
		case r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r > 0xFFFF:
			b.WriteString("--")
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// findSession opens the directory of the session id: the one of its
// cwd's project, else the newest of that name in any project directory.
// The projects directory is opened as configDir names it, its symlinks
// followed, since a user may keep it elsewhere; below it the project's
// directory and the session's are opened as directories of their own and
// no symlinks, neither followed (openIn). The store holds the session's
// directory open; the caller closes it.
func findSession(configDir, cwd, id string) (*store, error) {
	if configDir == "" {
		return nil, noTranscript("no configuration directory of claude's")
	}
	if !agentIDPattern.MatchString(id) {
		return nil, noTranscript("the session has no id yet")
	}
	projects, err := openDir(filepath.Join(configDir, "projects"))
	if err != nil {
		return nil, noTranscript("%v", err)
	}
	defer projects.Close()
	f, err := openInProject(projects, cwd, id, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, noTranscript("no directory of the session %s", shownID(id))
	}
	if err != nil {
		return nil, noTranscript("%v", err)
	}
	return &store{dir: f}, nil
}

// openInProject opens name in a project directory under the projects
// directory projects, as findSession finds a session's directory and
// cutAt its file: in the project of cwd, else, of the project directories
// that hold an entry name of the kind isDir asks for (a directory, else a
// regular file), neither a symlink, the one whose entry was changed last,
// the first by name of those changed at once. Every open is openIn's, from
// projects down, so nothing on the way is followed. An error wrapping
// fs.ErrNotExist tells that no project holds such an entry.
func openInProject(projects *os.File, cwd, name string, isDir bool) (*os.File, error) {
	if cwd != "" {
		if f, err := openIn(projects, projectDir(cwd)+"/"+name, isDir); err == nil {
			return f, nil
		}
	}
	kind := uint32(unix.S_IFREG)
	if isDir {
		kind = unix.S_IFDIR
	}
	entries, _ := projects.ReadDir(maxProjectDirs)
	var found string
	var newest time.Time
	for _, e := range entries {
		if !e.IsDir() { // a symlink to one is none
			continue
		}
		var sys unix.Stat_t
		if unix.Fstatat(int(projects.Fd()), e.Name()+"/"+name, &sys, unix.AT_SYMLINK_NOFOLLOW) != nil || uint32(sys.Mode)&unix.S_IFMT != kind {
			continue
		}
		mod := time.Unix(sys.Mtim.Unix())
		if found == "" || mod.After(newest) || mod.Equal(newest) && e.Name() < found {
			found, newest = e.Name(), mod
		}
	}
	if found == "" {
		return nil, &fs.PathError{Op: "find", Path: name, Err: fs.ErrNotExist}
	}
	return openIn(projects, found+"/"+name, isDir)
}

// store is the directory of one session's files, held open: every file of
// it is opened from this descriptor (openIn), so that neither what lies
// above it nor a link within it can lead a read to another session's
// files, nor anywhere else.
type store struct {
	dir *os.File
}

func (st *store) close() { st.dir.Close() }

// runDir is the directory of a workflow run's journal and agents,
// relative to the session's directory.
func runDir(runID string) string {
	return "subagents/workflows/" + runID
}

// openFlags are the flags of every open of the store: read only, never
// waiting (a fifo would wait for a writer), never following a symlink,
// and not inherited by a child process.
const openFlags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC

// openDir opens the directory path, its symlinks followed, without
// waiting on what is no directory.
func openDir(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return fdFile(fd, path)
}

// openIn opens rel, names joined by "/", under the directory dir: each
// directory on the way with openat from the one before it, as a directory
// and no symlink, then the last name as such a directory when isDir is
// set, else as a regular file and no symlink. Nothing is opened by a
// path from above dir, so a directory renamed or replaced by a link
// meanwhile cannot lead the open elsewhere, and nothing waits. A name
// that is empty, "." or ".." is refused.
func openIn(dir *os.File, rel string, isDir bool) (*os.File, error) {
	names := strings.Split(rel, "/")
	for _, n := range names {
		if n == "" || n == "." || n == ".." {
			return nil, &fs.PathError{Op: "openat", Path: rel, Err: fs.ErrInvalid}
		}
	}
	at, held := int(dir.Fd()), -1
	defer func() {
		if held >= 0 {
			unix.Close(held)
		}
	}()
	for i, n := range names {
		flags := openFlags | unix.O_DIRECTORY
		if i == len(names)-1 && !isDir {
			flags = openFlags
		}
		fd, err := unix.Openat(at, n, flags, 0)
		if err != nil {
			return nil, &fs.PathError{Op: "openat", Path: rel, Err: err}
		}
		if held >= 0 {
			unix.Close(held)
		}
		held, at = fd, fd
	}
	fd := held
	held = -1
	return fdFile(fd, rel)
}

// fdFile makes an *os.File of fd once fstat says it is a regular file or
// a directory, blocking again as a regular file reads anyway; anything
// else (a fifo, a device, a socket) is closed and refused.
func fdFile(fd int, name string) (*os.File, error) {
	var sys unix.Stat_t
	if err := unix.Fstat(fd, &sys); err != nil {
		unix.Close(fd)
		return nil, &fs.PathError{Op: "fstat", Path: name, Err: err}
	}
	if t := sys.Mode & unix.S_IFMT; t != unix.S_IFREG && t != unix.S_IFDIR {
		unix.Close(fd)
		return nil, fmt.Errorf("%s is no regular file nor directory", path.Base(name))
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, &fs.PathError{Op: "fcntl", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// open opens a file of the store for reading by its path relative to the
// session's directory (openIn): a regular file and no symlink, in
// directories of the session's that are none either. A file that is
// missing, or that it refuses, is no transcript.
func (st *store) open(rel string) (*os.File, fs.FileInfo, error) {
	f, err := openIn(st.dir, rel, false)
	if err != nil {
		return nil, nil, noTranscript("%v", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, noTranscript("%s is no regular file", path.Base(rel))
	}
	return f, info, nil
}

// readSmall reads a whole file of the store of at most max bytes; a
// larger one is no transcript either.
func (st *store) readSmall(rel string, max int64) ([]byte, error) {
	f, info, err := st.open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > max {
		return nil, noTranscript("%s is larger than %d bytes", path.Base(rel), max)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, noTranscript("%s is larger than %d bytes", path.Base(rel), max)
	}
	return b, nil
}

// readLines hands each line of an open file of size bytes to fn: the
// whole file, or its last limit bytes (maxTranscriptRead) from the first
// line that starts in them, which it reports as cut. A line longer than
// maxRecordLine is skipped; ctx is checked as it goes.
func readLines(ctx context.Context, f *os.File, size, limit int64, fn func([]byte)) (cut bool, err error) {
	n := min(size, limit)
	off := size - n
	skipFirst := false
	if off > 0 {
		cut = true
		var b [1]byte
		if _, err := f.ReadAt(b[:], off-1); err != nil || b[0] != '\n' {
			skipFirst = true // the read starts within a line
		}
	}
	lr := harness.NewLineReader(io.NewSectionReader(f, off, n), maxRecordLine)
	for i := 0; ; i++ {
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return cut, err
			}
		}
		line, err := lr.Next()
		var long *harness.LineTooLongError
		switch {
		case errors.As(err, &long):
			skipFirst = false
			continue
		case errors.Is(err, io.EOF):
			return cut, nil
		case err != nil:
			return cut, err
		case skipFirst:
			skipFirst = false
			continue
		}
		fn(line)
	}
}

// agentMeta is the .meta.json claude writes beside an agent's
// transcript when the agent starts, and again when it ends. A nested
// agent's names the agent that started it, ParentAgentID.
type agentMeta struct {
	AgentType     string `json:"agentType"`
	Description   string `json:"description"`
	Model         string `json:"model"`
	Finished      bool   `json:"finished"`
	StoppedByUser bool   `json:"stoppedByUser"`
	ParentAgentID string `json:"parentAgentId"`
}

// state is the agent's state as its meta tells it: interrupted when the
// user stopped it, done once it has finished, else running. A meta that
// is missing tells running.
func (m agentMeta) state() harness.ItemState {
	switch {
	case m.StoppedByUser:
		return harness.ItemInterrupted
	case m.Finished:
		return harness.ItemDone
	}
	return harness.ItemRunning
}

// meta reads the .meta.json of the agent id in dir; a missing or bad one
// is the zero meta, even when the decoder filled in some of its fields
// before it failed: nothing of a record it rejects counts.
func (st *store) meta(dir, id string) agentMeta {
	var m agentMeta
	b, err := st.readSmall(dir+"/agent-"+id+".meta.json", maxMetaRead)
	if err != nil || json.Unmarshal(b, &m) != nil {
		return agentMeta{}
	}
	return m
}

// below reports whether the nested agent id is below an agent that top
// accepts: the parentAgentId of its meta in subagents/, and of its
// parent's in turn, leads to one within maxNestDepth steps, each an id
// claude makes and none met twice. A meta that is missing, or that names
// no parent, ends the chain short of it.
func (st *store) below(ctx context.Context, id string, top func(string) bool) bool {
	seen := map[string]bool{id: true}
	for range maxNestDepth {
		if ctx.Err() != nil {
			return false
		}
		parent := st.meta("subagents", id).ParentAgentID
		if !agentIDPattern.MatchString(parent) || seen[parent] {
			return false
		}
		if top(parent) {
			return true
		}
		seen[parent] = true
		id = parent
	}
	return false
}

// inRun reports whether id is one of the agents of the workflow run
// runID: its transcript or its meta lies in the run's directory.
func (st *store) inRun(runID, id string) bool {
	for _, ext := range []string{".jsonl", ".meta.json"} {
		if f, _, err := st.open(runDir(runID) + "/agent-" + id + ext); err == nil {
			f.Close()
			return true
		}
	}
	return false
}

// agentDoc reads the transcript of the agent id in dir. run, for an agent
// of a workflow, is the run's overview, which tells its state and label:
// a workflow's agents have no finished in their meta. An agent whose meta
// says nothing of its end but whose transcript ends with its structured
// answer (replay.returned) has ended too.
func (st *store) agentDoc(ctx context.Context, dir, id string, run *harness.AgentDoc) (harness.AgentDoc, error) {
	f, info, err := st.open(dir + "/agent-" + id + ".jsonl")
	if err != nil {
		return harness.AgentDoc{}, err
	}
	defer f.Close()
	meta := st.meta(dir, id)
	doc := harness.AgentDoc{Title: oneLine(meta.Description, agentTitle), State: meta.state()}
	if run != nil {
		if i := slices.IndexFunc(run.Agents, func(a harness.WorkflowAgent) bool { return a.ID == id }); i >= 0 {
			a := run.Agents[i]
			if a.Label != "" {
				doc.Title = a.Label
			}
			if !meta.StoppedByUser {
				doc.State = a.State
			}
		}
	}
	rp := newReplay()
	cut, err := readLines(ctx, f, info.Size(), maxTranscriptRead, rp.line)
	if err != nil {
		return harness.AgentDoc{}, err
	}
	if doc.State == harness.ItemRunning && rp.returned() {
		doc.State = harness.ItemDone
	}
	doc.Items, doc.Omitted = rp.done(doc.State != harness.ItemRunning)
	if cut {
		doc.Omitted++ // at least the records before the tail
	}
	st.settleNested(ctx, doc.Items)
	return doc, nil
}

// settleNested ends the items of nested agents launched in the background
// whose agents have ended, as their meta tells: the transcript of the
// agent that launched them tells only their launch.
func (st *store) settleNested(ctx context.Context, items []harness.Item) {
	n := 0
	for i, it := range items {
		if it.Type != harness.ItemSubagent || !it.Run.Background || it.State != harness.ItemRunning ||
			it.Run.Kind != harness.AgentTask || !agentIDPattern.MatchString(it.Run.ID) {
			continue
		}
		if n++; n > maxNestedMetas || ctx.Err() != nil {
			return
		}
		if state := st.meta("subagents", it.Run.ID).state(); state != harness.ItemRunning {
			items[i].State = state
		}
	}
}

// journalEntry is one line of a workflow run's journal.jsonl: launched,
// then started{key, agentId, label, phase} as each agent starts and
// result{key, agentId, result} as it ends, or failed{key, agentId} when it
// failed, without its error, which only the final record tells (2.1.353).
// phase is the title of the agent's phase. An agent the end of the run cut
// starts again under its id when the run is resumed: a second started. A
// call that failed before it had an agent has a failed without an agentId.
type journalEntry struct {
	Type    string          `json:"type"`
	AgentID string          `json:"agentId"`
	Label   string          `json:"label"`
	Phase   string          `json:"phase"`
	Result  json.RawMessage `json:"result"`
}

// workflowRun is the part of a run's final record, workflows/<runId>.json,
// the overview reads. Status is completed or failed (the 2.1.336 files);
// another is taken as a run that was stopped.
type workflowRun struct {
	Status       string `json:"status"`
	WorkflowName string `json:"workflowName"`
	Phases       []struct {
		Title string `json:"title"`
	} `json:"phases"`
	WorkflowProgress []workflowProgress `json:"workflowProgress"`
}

// workflowProgress is one entry of the final record's workflowProgress: a
// workflow_phase{index, title} or a workflow_agent with its label, phase,
// model, state (start, done or error), tokens, tool calls, time, and a
// preview of its result.
type workflowProgress struct {
	Type          string          `json:"type"`
	Index         int             `json:"index"`
	Title         string          `json:"title"`
	Label         string          `json:"label"`
	PhaseTitle    string          `json:"phaseTitle"`
	AgentID       string          `json:"agentId"`
	Model         string          `json:"model"`
	State         string          `json:"state"`
	Tokens        int64           `json:"tokens"`
	ToolCalls     int             `json:"toolCalls"`
	DurationMS    int64           `json:"durationMs"`
	ResultPreview string          `json:"resultPreview"`
	Error         json.RawMessage `json:"error"`
}

// runState maps the status of a run's final record.
func runState(status string) harness.ItemState {
	switch status {
	case "completed":
		return harness.ItemDone
	case "failed", "error":
		return harness.ItemFailed
	}
	return harness.ItemInterrupted
}

// progressState maps the state of a workflow_agent.
func progressState(state string) harness.ItemState {
	switch state {
	case "done":
		return harness.ItemDone
	case "error", "failed":
		return harness.ItemFailed
	}
	return harness.ItemRunning
}

// workflow reads the overview of the run runID: its name, phases and
// agents, from the run's final record once it has ended and from its
// journal, which claude appends to as the run goes. While the run goes,
// its phases are those its agents started in, in the order they did,
// and its name that of its script. Each agent's entry merges what the
// journal tells (its label, phase, start and end) with what the final
// record does (its model, state, tokens, tool calls, time, result and
// error) and, with metas, what its meta does (its type, and its model
// when no record gave it); what none tells stays zero. An agent still
// running when the run has ended was cut by its end.
//
// live says that the run goes on, as its session knows (runGoes). A final
// record is then that of an earlier end, which claude leaves in place when
// it resumes the run under the same id, until the run ends again: it still
// names the phases and describes the agents it lists, those it has running
// cut by that end, but tells nothing of the run's state, nor of how an
// agent it does not list, or one that has started again since, goes: the
// journal does.
func (st *store) workflow(ctx context.Context, runID string, live, metas bool) (harness.AgentDoc, error) {
	var w workflowRun
	final := false
	b, err := st.readSmall("workflows/"+runID+".json", maxTranscriptRead)
	switch {
	case err == nil:
		final = json.Unmarshal(b, &w) == nil
	case !errors.Is(err, harness.ErrNoTranscript):
		return harness.AgentDoc{}, err
	}
	var journal []journalEntry
	hasJournal := false
	if f, info, err := st.open(runDir(runID) + "/journal.jsonl"); err == nil {
		hasJournal = true
		_, err = readLines(ctx, f, info.Size(), maxTranscriptRead, func(line []byte) {
			var e journalEntry
			if json.Unmarshal(line, &e) == nil && (e.Type == "started" || e.Type == "result" || e.Type == "failed") {
				journal = append(journal, e)
			}
		})
		f.Close()
		if err != nil {
			return harness.AgentDoc{}, err
		}
	} else if !errors.Is(err, harness.ErrNoTranscript) {
		return harness.AgentDoc{}, err
	}
	if !final && !hasJournal {
		return harness.AgentDoc{}, noTranscript("no workflow run %s", shownID(runID))
	}

	doc := harness.AgentDoc{Title: oneLine(w.WorkflowName, agentTitle), State: harness.ItemRunning}
	if final && !live {
		doc.State = runState(w.Status)
	}
	at := map[string]int{}
	agent := func(id string) *harness.WorkflowAgent {
		if i, ok := at[id]; ok {
			return &doc.Agents[i]
		}
		if len(doc.Agents) >= harness.MaxWorkflowAgents {
			return nil
		}
		at[id] = len(doc.Agents)
		doc.Agents = append(doc.Agents, harness.WorkflowAgent{ID: id, State: harness.ItemRunning})
		return &doc.Agents[len(doc.Agents)-1]
	}
	names := phaseNames{names: map[string]string{}, taken: map[string]bool{}}
	w.Phases = w.Phases[:min(len(w.Phases), harness.MaxWorkflowAgents)]
	for _, p := range w.Phases {
		names.of(p.Title) // the order the workflow gives them numbers them
	}
	var phases []string
	starts := map[string]int{} // how often the journal has each agent start
	for _, e := range journal {
		if e.AgentID == "" {
			continue
		}
		a := agent(e.AgentID)
		if a == nil {
			continue
		}
		switch e.Type {
		case "started":
			starts[e.AgentID]++
			a.State, a.Result = harness.ItemRunning, ""
			a.Label, a.Phase = oneLine(e.Label, agentTitle), names.of(e.Phase)
			if a.Phase != "" && !slices.Contains(phases, a.Phase) {
				phases = append(phases, a.Phase)
			}
		case "result":
			a.State = harness.ItemDone
			a.Result = resultPreview(e.Result)
		case "failed":
			a.State = harness.ItemFailed
		}
	}
	for i, p := range w.WorkflowProgress {
		if p.Type != "workflow_agent" {
			continue
		}
		id := p.AgentID
		if id == "" && live {
			continue // queued at the earlier end; the resumed run queues it anew
		}
		if id == "" {
			id = fmt.Sprintf("#%d", i) // queued, without an agent yet
		}
		a := agent(id)
		if a == nil {
			continue
		}
		if p.AgentID == "" {
			a.ID = ""
		}
		if p.Label != "" {
			a.Label = oneLine(p.Label, agentTitle)
		}
		if p.PhaseTitle != "" {
			a.Phase = names.of(p.PhaseTitle)
		}
		if p.Model != "" {
			a.Model = p.Model
		}
		if live && starts[p.AgentID] > 1 {
			// It has started again: what it used and how it ended before
			// is not what it does now, which the journal has told.
			continue
		}
		if s := progressState(p.State); s != harness.ItemRunning {
			a.State = s
		} else if live && a.State == harness.ItemRunning {
			a.State = harness.ItemInterrupted
		}
		a.Tokens, a.Tools = max(p.Tokens, 0), max(p.ToolCalls, 0)
		if p.DurationMS > 0 {
			a.Duration = time.Duration(p.DurationMS) * time.Millisecond
		}
		if p.ResultPreview != "" {
			a.Result = oneLine(p.ResultPreview, harness.MaxAgentLast)
		}
		if e := contentText(p.Error); e != "" {
			a.Err = harness.CutUTF8(e, maxAgentErr)
		}
	}
	if final {
		for _, p := range w.Phases {
			if t := names.of(p.Title); t != "" {
				doc.Phases = append(doc.Phases, t)
			}
		}
		if len(doc.Phases) == 0 {
			ps := slices.DeleteFunc(slices.Clone(w.WorkflowProgress), func(p workflowProgress) bool { return p.Type != "workflow_phase" })
			slices.SortStableFunc(ps, func(a, b workflowProgress) int { return a.Index - b.Index })
			for _, p := range ps {
				doc.Phases = append(doc.Phases, names.of(p.Title))
			}
		}
	}
	if final && !live {
		for i := range doc.Agents {
			if doc.Agents[i].State == harness.ItemRunning {
				doc.Agents[i].State = harness.ItemInterrupted
			}
		}
	}
	if len(doc.Phases) == 0 {
		doc.Phases = phases
	}
	if doc.Title == "" {
		doc.Title = st.scriptName(runID)
	}
	if metas {
		dir := runDir(runID)
		for i := range doc.Agents {
			a := &doc.Agents[i]
			if !agentIDPattern.MatchString(a.ID) {
				continue
			}
			if i%64 == 0 && ctx.Err() != nil {
				return harness.AgentDoc{}, ctx.Err()
			}
			m := st.meta(dir, a.ID)
			a.Type = m.AgentType
			if a.Model == "" {
				a.Model = m.Model
			}
		}
	}
	return doc, nil
}

// phaseNames are the names the phases of a run are shown by, by their
// whole titles. A view tells phases apart by name, so two titles that
// would be cut to the same one get names of their own.
type phaseNames struct {
	names map[string]string
	taken map[string]bool
}

// of returns the name of the phase with this title: the title on one line,
// at most agentTitle bytes, with a number before it, where a narrow view
// does not cut it off, when another title has that name already. "" for a
// title that shows nothing.
func (n phaseNames) of(title string) string {
	whole := oneLine(title, len(title))
	if whole == "" {
		return ""
	}
	if name, ok := n.names[whole]; ok {
		return name
	}
	name := oneLine(whole, agentTitle)
	for i := 2; n.taken[name]; i++ {
		number := fmt.Sprintf("(%d) ", i)
		name = number + oneLine(whole, agentTitle-len(number))
	}
	n.names[whole], n.taken[name] = name, true
	return name
}

// resultPreview returns what an agent of a workflow returned, as its
// journal holds it (a string or an object), on one line of at most
// MaxAgentLast bytes.
func resultPreview(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return oneLine(s, harness.MaxAgentLast)
	}
	return oneLine(compactJSON(raw), harness.MaxAgentLast)
}

// scriptName returns the name of a running workflow, which its script's
// file name holds: workflows/scripts/<name>-<runId>.js. "" when there is
// no such script, and when what is there is no directory of the
// session's (openIn), which is opened without waiting on it: a fifo in
// its place would hold the read, and the host's end with it.
func (st *store) scriptName(runID string) string {
	f, err := openIn(st.dir, "workflows/scripts", true)
	if err != nil {
		return ""
	}
	names, _ := f.Readdirnames(maxScripts)
	f.Close()
	suffix := "-" + runID + ".js"
	for _, n := range names {
		if name, ok := strings.CutSuffix(n, suffix); ok && name != "" {
			return oneLine(name, agentTitle)
		}
	}
	return ""
}

// peekType returns the "type" of a line that is a JSON object, walking
// its top-level keys and stepping over their values without decoding
// them, and stopping at "type". ok is false for a line that is not a JSON
// object as far as the walk went; an object without "type", or with a
// type that is not a plain string, has type "". The walk allocates
// nothing but the type it returns. It is the index's (index/claude.go),
// copied rather than imported, so that the driver depends on no reader
// of the index.
func peekType(b []byte) (typ string, ok bool) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return "", false
	}
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return "", true
	}
	for {
		key, j, ok := scanString(b, i)
		if !ok {
			return "", false
		}
		i = skipSpace(b, j)
		if i >= len(b) || b[i] != ':' {
			return "", false
		}
		i = skipSpace(b, i+1)
		if string(key) == "type" {
			if i < len(b) && b[i] != '"' {
				j, ok := skipValue(b, i)
				return "", ok && j > i
			}
			val, _, ok := scanString(b, i)
			if !ok {
				return "", false
			}
			if bytes.IndexByte(val, '\\') >= 0 {
				return "", true
			}
			return string(val), true
		}
		j, ok = skipValue(b, i)
		if !ok {
			return "", false
		}
		i = skipSpace(b, j)
		if i >= len(b) {
			return "", false
		}
		switch b[i] {
		case ',':
			i = skipSpace(b, i+1)
		case '}':
			return "", true
		default:
			return "", false
		}
	}
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanString reads the JSON string at b[i], returning its raw bytes
// between the quotes, escapes left as they are, and the index after it.
func scanString(b []byte, i int) (raw []byte, next int, ok bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, 0, false
	}
	for j := i + 1; j < len(b); j++ {
		switch c := b[j]; {
		case c == '\\':
			j++
		case c == '"':
			return b[i+1 : j], j + 1, true
		case c < 0x20:
			return nil, 0, false
		}
	}
	return nil, 0, false
}

// skipValue steps over the JSON value at b[i]: a string, an object or an
// array, counting brackets outside strings, or a literal up to its
// delimiter. It checks the brackets and strings, not the whole grammar.
func skipValue(b []byte, i int) (next int, ok bool) {
	if i >= len(b) {
		return 0, false
	}
	switch b[i] {
	case '"':
		_, j, ok := scanString(b, i)
		return j, ok
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				_, k, ok := scanString(b, j)
				if !ok {
					return 0, false
				}
				j = k - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1, true
				}
			}
		}
		return 0, false
	default:
		j := i
		for j < len(b) && !strings.ContainsRune(",}] \t\r\n", rune(b[j])) {
			j++
		}
		return j, j > i
	}
}
