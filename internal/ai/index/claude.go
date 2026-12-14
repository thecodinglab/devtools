package index

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

// Claude Code's stored transcripts, as P0 found them with Claude Code
// 2.1.336 (docs/ai-p0-results.md, "Stored transcripts"):
//
//   - Each session is one file, <home>/.claude/projects/<dir>/<session>.jsonl,
//     where <dir> is the real path of the session's cwd with both / and _
//     replaced by -, and <session> is the session id.
//   - Each line is one JSON record with a "type". The conversation is in
//     "user" and "assistant" records, each carrying the cwd and gitBranch
//     of the moment; the titles are in "custom-title" (customTitle),
//     "ai-title" (aiTitle), "last-prompt" (lastPrompt) and "summary"
//     (summary) records, of which the last of a kind wins.
//   - Most records are not conversation: api-request-shape (97 KB lines),
//     api-request, api-request-blob, attachment (up to 118 KB a line),
//     queue-operation, atis-latch, cost-state, mode, tools-used and more.
//     Their "type" is found by walking the top-level keys of the line
//     without decoding anything (peekType), and they are skipped.
//   - In a user record "type" comes before the message; in an assistant
//     record after it, so the walk passes over the message's bytes.

// The bounds of the Claude source (section 5 of the plan, "The index").
const (
	// claudeWindow is each of the two windows the light parse reads, at
	// the head and at the tail of a file: at most 2*claudeWindow bytes of
	// a file are read to list it.
	claudeWindow = 64 << 10
	// claudeMaxFiles is the most session files one List considers; the
	// list reports Truncated past it.
	claudeMaxFiles = 20000
	// dirBatch is how many directory entries are read at once, so that a
	// huge directory is read only up to claudeMaxFiles.
	dirBatch = 256

	titleMax  = 512  // a title or a first prompt, in bytes
	cwdMax    = 4096 // a longer cwd is not a path Claude wrote, and is ignored
	branchMax = 256  // a longer gitBranch is ignored

	searchPerFile = 8 << 20     // bytes the full-text pass reads of one file
	searchTotal   = 300_000_000 // bytes it reads of all files together
	searchTime    = 2 * time.Second
	maxTerm       = 1 << 10 // the longest search term, in bytes
	snippetAround = 96      // bytes of context on each side of a match
	snippetMax    = 512     // the longest snippet, in bytes

	readBytesDefault = 64 << 20 // ReadBounds.Bytes of 0
	readTextDefault  = 1 << 20  // ReadBounds.Text of 0
	readLineMax      = 8 << 20  // a longer line of a session is skipped by ReadClaude
	briefMax         = 160      // the brief of a tool use, in bytes
)

// ErrNotRegular is the error of a path that is not a regular file, or a
// symlink to one; such a path is never opened.
var ErrNotRegular = errors.New("index: not a regular file")

// ClaudeSession is one stored Claude session as the light parse found it.
type ClaudeSession struct {
	// ID is the session id: the file's name without .jsonl.
	ID string
	// Path is the session's file.
	Path string
	// Project is the name of the directory under projects: the session's
	// cwd with / and _ replaced by -. It is not reversible, and serves
	// only for display.
	Project string
	// Title follows the order of Claude's SDK: the last custom-title, else
	// the last ai-title, else the last last-prompt, else the last summary,
	// else the first prompt. Whitespace is folded to single spaces and
	// control characters to spaces; at most titleMax bytes. "" when the
	// windows held none of them.
	Title string
	// Cwd is the first cwd in the file, as Claude recorded it: not made
	// canonical. "" when the windows held none.
	Cwd string
	// Branch is the last gitBranch in the file, "" when none.
	Branch string
	// FirstPrompt is the first prompt the user typed, if the head window
	// holds it, folded and cut as Title is.
	FirstPrompt string
	// Empty is set for a session that holds no message: a file read
	// whole, well-formed, in which neither the user nor the assistant
	// said anything (a session left before its first prompt, or that ran
	// commands alone). The listing leaves it out. A file larger than the
	// two windows is never Empty.
	Empty bool
	// Modified and Size are the file's, as it was parsed.
	Modified time.Time
	Size     int64

	// titleFrom is the kind of record Title came from: "custom-title",
	// "ai-title", "last-prompt", "summary", or "" for the first prompt or
	// no title. The search uses it to match a title from a last-prompt,
	// which it does not search in the file.
	titleFrom string
}

// ClaudeList is the result of a List.
type ClaudeList struct {
	// Sessions are newest first by Modified.
	Sessions []ClaudeSession
	// Skipped counts the *.jsonl paths that were not listed: not a regular
	// file, unreadable, or holding no well-formed record in its windows
	// (corrupt or binary), and project directories that could not be read.
	Skipped int
	// Truncated is set when there were more than claudeMaxFiles files and
	// the rest were not considered.
	Truncated bool
}

// Claude lists, searches and reads the sessions stored under
// <home>/.claude/projects. It keeps the light parse of every file it has
// read in memory by path, size and mtime, and drops the entries of files
// that a later List no longer finds. Its methods are safe for concurrent
// use; they run one at a time, and one that waits for another to finish
// stops waiting at the end of its ctx.
type Claude struct {
	home string
	// maxFiles is claudeMaxFiles; the tests choose a smaller one.
	maxFiles int

	// sem holds one token while a method runs: a lock that a ctx can
	// abandon, which a sync.Mutex is not. It guards cache.
	sem   chan struct{}
	cache map[string]cachedFile
	// opened, when set, is called with every path just before it is
	// opened. It is for tests, which prove with it what is never opened.
	opened func(path string)
}

// cachedFile is the light parse of one file, valid while the file keeps
// its size and mtime. A file that was corrupt is kept too, with ok false,
// so that it is not read again until it changes.
type cachedFile struct {
	size    int64
	mtime   time.Time
	ok      bool
	session ClaudeSession
}

// NewClaude returns the Claude source of the user whose home is home. The
// home is always given, never taken from the environment here, so that a
// test cannot read the developer's own sessions.
func NewClaude(home string) *Claude {
	return &Claude{home: home, maxFiles: claudeMaxFiles, sem: make(chan struct{}, 1), cache: map[string]cachedFile{}}
}

// lock waits for c's token until ctx ends; on nil the caller holds it and
// must unlock.
func (c *Claude) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Claude) unlock() { <-c.sem }

// projectsDir is <home>/.claude/projects.
func (c *Claude) projectsDir() string {
	return filepath.Join(c.home, ".claude", "projects")
}

// List returns every session under <home>/.claude/projects/*/*.jsonl,
// newest first. A home without that directory lists nothing. A file that
// cannot be listed is counted in Skipped; only a projects path that
// exists and is not a directory that can be read (a fifo there fails at
// once, without blocking), or the end of ctx, waiting for another call
// included, fails the List.
func (c *Claude) List(ctx context.Context) (ClaudeList, error) {
	if err := c.lock(ctx); err != nil {
		return ClaudeList{}, err
	}
	defer c.unlock()
	out, _, err := c.list(ctx)
	return out, err
}

// list is List with c's token held. Besides the list it returns the files
// that are regular and were read but held no well-formed record in their
// windows (counted in Skipped too), which the search still reads: a
// record longer than the windows can hide a valid session from them.
func (c *Claude) list(ctx context.Context) (ClaudeList, []ClaudeSession, error) {
	paths, skipped, truncated, err := c.files(ctx)
	if err != nil {
		return ClaudeList{}, nil, err
	}
	var p parsed
	if c.parse(ctx, paths, &p) < len(paths) {
		return ClaudeList{}, nil, ctx.Err()
	}
	c.prune(paths)
	out, corrupt := p.list(skipped, truncated)
	return out, corrupt, nil
}

// parsed gathers the light parses of the files a list reads.
type parsed struct {
	sessions, corrupt []ClaudeSession
	skipped           int
}

// list is the ClaudeList of p, with the skipped and truncated of the
// files' listing, and its corrupt files, each session once and newest
// first.
func (p *parsed) list(skipped int, truncated bool) (ClaudeList, []ClaudeSession) {
	out := ClaudeList{Skipped: skipped + p.skipped, Truncated: truncated}
	var corrupt []ClaudeSession
	out.Sessions, corrupt = oneCopy(p.sessions, p.corrupt)
	slices.SortStableFunc(out.Sessions, newestFirst)
	return out, corrupt
}

// parse adds the light parse of each of paths to p, in order, until ctx
// ends; it returns how many it parsed. A corrupt file counts in skipped
// too.
func (c *Claude) parse(ctx context.Context, paths []string, p *parsed) int {
	for i, path := range paths {
		if ctx.Err() != nil {
			return i
		}
		s, state := c.light(path)
		switch state {
		case lightListed:
			p.sessions = append(p.sessions, s)
		case lightCorrupt:
			p.corrupt = append(p.corrupt, s)
			p.skipped++
		default:
			p.skipped++
		}
	}
	return len(paths)
}

// prune forgets the cached parses of the files that are not among paths,
// every file there is.
func (c *Claude) prune(paths []string) {
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		seen[path] = true
	}
	for path := range c.cache {
		if !seen[path] {
			delete(c.cache, path)
		}
	}
}

// ProjectName is the name of the directory under <home>/.claude/projects
// that Claude gives the sessions started in dir: dir with every byte that
// is not an ASCII letter or digit made a '-' (the recorded directories
// have '/', '.' and '_' each made one). Claude shortens a very long name
// and appends a hash; such a name is not this one.
func ProjectName(dir string) string {
	b := []byte(dir)
	for i, c := range b {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

// oneCopy keeps, of the sessions and the corrupt files that share an id
// (copies of one session in two project directories), only the copy that
// find, and so a Read, takes: the first by newestFirst, the newest by
// mtime, of equal mtimes the first by path. So a reference names one
// file, the listing shows that file's cwd and title, a scope keeps or
// leaves out the copy a Read would read, and no two results share a ref
// for the cursor to tie on.
func oneCopy(listed, corrupt []ClaudeSession) ([]ClaudeSession, []ClaudeSession) {
	best := make(map[string]ClaudeSession, len(listed)+len(corrupt))
	for _, s := range slices.Concat(listed, corrupt) {
		if b, ok := best[s.ID]; !ok || newestFirst(s, b) < 0 {
			best[s.ID] = s
		}
	}
	keep := func(ss []ClaudeSession) []ClaudeSession {
		out := ss[:0]
		for _, s := range ss {
			if best[s.ID].Path == s.Path {
				out = append(out, s)
			}
		}
		return out
	}
	return keep(listed), keep(corrupt)
}

// newestFirst orders sessions by Modified, newest first, then by path.
func newestFirst(a, b ClaudeSession) int {
	if d := b.Modified.Compare(a.Modified); d != 0 {
		return d
	}
	return strings.Compare(a.Path, b.Path)
}

// files returns the paths of every <dir>/*.jsonl under the projects
// directory, in a fixed order, at most c.maxFiles of them. Only real
// directories are entered; a project directory that cannot be read, or is
// no longer a directory when it is opened, is counted in skipped. What
// the paths are is checked when they are opened. The end of ctx, checked
// before each directory, fails it, even when there is nothing to read.
func (c *Claude) files(ctx context.Context) (paths []string, skipped int, truncated bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, false, err
	}
	root := c.projectsDir()
	projects, more, err := readDirBounded(root, c.maxFiles)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("index: reading %s: %w", root, err)
	}
	truncated = more
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, false, err
		}
		dir := filepath.Join(root, p.Name())
		entries, more, err := readDirBounded(dir, c.maxFiles-len(paths))
		if err != nil {
			skipped++
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if len(name) > len(".jsonl") && strings.HasSuffix(name, ".jsonl") {
				paths = append(paths, filepath.Join(dir, name))
			}
		}
		if more {
			truncated = true
		}
		if len(paths) >= c.maxFiles {
			truncated = true
			break
		}
	}
	return paths, skipped, truncated, nil
}

// readDirBounded reads at most limit entries of dir, sorted by name, in
// batches, so that a directory of millions of entries costs no more than
// limit of them. more is set when entries were left unread. dir is opened
// as a directory only and non-blocking: a fifo, or anything else that is
// not a directory, is refused by the open itself instead of blocking it,
// even when it was swapped in after the caller looked.
func readDirBounded(dir string, limit int) (entries []fs.DirEntry, more bool, err error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	for len(entries) < limit {
		batch, err := f.ReadDir(min(dirBatch, limit-len(entries)))
		entries = append(entries, batch...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	if len(entries) >= limit {
		probe, _ := f.ReadDir(1)
		more = len(probe) > 0
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, more, nil
}

// lightState is what the light parse made of one path.
type lightState int

const (
	// lightFailed: the path is not a regular file, or could not be read.
	lightFailed lightState = iota
	// lightCorrupt: the file was read, and its windows held no well-formed
	// record. The session carries the file's ID, Path, Project, Modified
	// and Size, and nothing else.
	lightCorrupt
	// lightListed: the file holds a session.
	lightListed
)

// light returns the light parse of the file at path, from the cache while
// the file keeps its size and mtime.
func (c *Claude) light(path string) (ClaudeSession, lightState) {
	info, err := statRegular(path)
	if err != nil {
		return ClaudeSession{}, lightFailed
	}
	if e, hit := c.cache[path]; hit && e.size == info.Size() && e.mtime.Equal(info.ModTime()) {
		return e.session, e.state()
	}
	f, info, err := openRegular(path, c.opened)
	if err != nil {
		return ClaudeSession{}, lightFailed
	}
	p, err := lightParse(f, info.Size())
	f.Close()
	if err != nil {
		// An error of the read is not cached: it may pass.
		return ClaudeSession{}, lightFailed
	}
	s := p.session(path, info)
	e := cachedFile{size: info.Size(), mtime: info.ModTime(), ok: p.wellFormed, session: s}
	c.cache[path] = e
	return s, e.state()
}

// state is the lightState of a cached parse.
func (e cachedFile) state() lightState {
	if e.ok {
		return lightListed
	}
	return lightCorrupt
}

// session is the session p describes, of the file at path.
func (p *lightResult) session(path string, info fs.FileInfo) ClaudeSession {
	s := ClaudeSession{
		ID:       strings.TrimSuffix(filepath.Base(path), ".jsonl"),
		Path:     path,
		Project:  filepath.Base(filepath.Dir(path)),
		Modified: info.ModTime(),
		Size:     info.Size(),
	}
	if p.wellFormed {
		s.Title, s.titleFrom = p.title()
		s.Cwd, s.Branch, s.FirstPrompt = p.cwd, p.branch, p.firstPrompt
		s.Empty = p.whole && !p.messages
	}
	return s
}

// statRegular returns the FileInfo of path if it is a regular file or a
// symlink to one, and ErrNotRegular otherwise. It opens nothing.
func statRegular(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		if info, err = os.Stat(path); err != nil {
			return nil, err
		}
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotRegular
	}
	return info, nil
}

// openRegular opens path for reading if it is a regular file or a symlink
// to one. The path is checked before it is opened, it is opened
// non-blocking so that a fifo swapped in between cannot block the open,
// and the open file is checked again through its descriptor: a file that
// is no longer regular, or no longer the one checked, is closed unread.
// O_NONBLOCK changes nothing for the reads of a regular file. opened, when
// not nil, is called just before the open.
func openRegular(path string, opened func(string)) (*os.File, fs.FileInfo, error) {
	before, err := statRegular(path)
	if err != nil {
		return nil, nil, err
	}
	if opened != nil {
		opened(path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return nil, nil, ErrNotRegular
	}
	return f, info, nil
}

// lightResult is what the light parse found in the windows of one file.
type lightResult struct {
	// wellFormed is set once one line was a whole record: a wanted one
	// that decoded, or another that is valid JSON. A type that can be read
	// at the start of a line is not enough, since peekType stops there. A
	// file without one is corrupt or binary.
	wellFormed bool

	customTitle, aiTitle, lastPrompt, summary, firstPrompt string
	cwd, branch                                            string

	// messages is set once a line held a message of the main thread: a
	// prompt of the user's or an answer of the assistant. whole is set
	// when the parse read the whole file, not two windows of it.
	messages, whole bool

	// What the parse did, for the tests: the bytes it read, the lines it
	// decoded, the lines it skipped by their type alone, the lines a
	// window edge cut, and the lines that were not a record.
	read    int64
	decoded int
	peeked  int
	cut     int
	corrupt int
}

// title is the session's title in the order of Claude's SDK, and the
// kind of record it came from ("" for the first prompt).
func (p *lightResult) title() (title, from string) {
	for _, t := range []struct{ title, from string }{
		{p.customTitle, "custom-title"}, {p.aiTitle, "ai-title"}, {p.lastPrompt, "last-prompt"},
		{p.summary, "summary"}, {p.firstPrompt, ""},
	} {
		if t.title != "" {
			return t.title, t.from
		}
	}
	return "", ""
}

// lightParse reads the head and the tail window of a file of size bytes
// from r and parses their lines in file order. A file of at most two
// windows is read once, whole. Otherwise only [0, claudeWindow) and
// [size-claudeWindow, size) are read, through a SectionReader each: the
// line the head window's end cuts, and the line the tail window's start
// cuts, are dropped undecoded; a line that begins exactly at the tail
// window's start is dropped with it, since the window cannot tell. A
// last line without its newline is a record being written, and is tried.
//
// A file that shrank while it was read is parsed as far as it was read;
// any other error of the read is returned.
func lightParse(r io.ReaderAt, size int64) (*lightResult, error) {
	p := &lightResult{}
	if size <= 2*claudeWindow {
		buf, err := readSection(r, 0, size, p)
		if err != nil {
			return nil, err
		}
		p.window(buf, false, false)
		p.whole = true
		return p, nil
	}
	head, err := readSection(r, 0, claudeWindow, p)
	if err != nil {
		return nil, err
	}
	p.window(head, false, int64(len(head)) == claudeWindow)
	tail, err := readSection(r, size-claudeWindow, claudeWindow, p)
	if err != nil {
		return nil, err
	}
	p.window(tail, true, false)
	return p, nil
}

// readSection reads n bytes of r at off, or fewer when the file ends
// before, and adds what it read to p.read.
func readSection(r io.ReaderAt, off, n int64, p *lightResult) ([]byte, error) {
	buf := make([]byte, n)
	got, err := io.ReadFull(io.NewSectionReader(r, off, n), buf)
	p.read += int64(got)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:got], nil
}

// window parses the lines of one window. cutStart drops the text up to
// the first newline, cutEnd the text after the last one.
func (p *lightResult) window(buf []byte, cutStart, cutEnd bool) {
	if cutStart {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			p.cut++
			return
		}
		p.cut++
		buf = buf[i+1:]
	}
	if cutEnd {
		i := bytes.LastIndexByte(buf, '\n')
		if i < 0 {
			p.cut++
			return
		}
		if i < len(buf)-1 {
			p.cut++
		}
		buf = buf[:i+1]
	}
	for len(buf) > 0 {
		line := buf
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			line, buf = buf[:i], buf[i+1:]
		} else {
			buf = nil
		}
		p.line(bytes.TrimSuffix(line, []byte{'\r'}))
	}
}

// line takes one whole line: a conversation or title record is decoded,
// any other record is skipped on its type alone. Only while no record has
// shown the file well-formed is a skipped record checked to be valid
// JSON, without decoding it, since it would be the only evidence; after
// that, a huge record is passed over unread.
func (p *lightResult) line(b []byte) {
	if len(bytes.TrimSpace(b)) == 0 {
		return
	}
	typ, ok := peekType(b)
	if !ok {
		p.corrupt++
		return
	}
	if !wanted(typ) {
		if !p.wellFormed && !json.Valid(b) {
			p.corrupt++
			return
		}
		p.wellFormed = true
		p.peeked++
		return
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil {
		p.corrupt++
		return
	}
	p.wellFormed = true
	p.decoded++
	switch rec.Type {
	case "custom-title":
		setTitle(&p.customTitle, rec.CustomTitle)
	case "ai-title":
		setTitle(&p.aiTitle, rec.AITitle)
	case "last-prompt":
		setTitle(&p.lastPrompt, rec.LastPrompt)
	case "summary":
		setTitle(&p.summary, rec.Summary)
	case "user", "assistant":
		if p.cwd == "" && rec.Cwd != "" && len(rec.Cwd) <= cwdMax {
			p.cwd = rec.Cwd
		}
		if rec.GitBranch != "" && len(rec.GitBranch) <= branchMax {
			p.branch = rec.GitBranch
		}
		if p.firstPrompt == "" && rec.Type == "user" {
			if text, ok := rec.prompt(); ok && !systemText(text) {
				p.firstPrompt = oneLine(text, titleMax)
			}
		}
		if !p.messages {
			// A session that holds nothing but commands and the records
			// Claude writes itself (a command's output, an interrupt) has
			// no message; a prompt of images or documents alone is one.
			if rec.Type == "assistant" {
				p.messages = !rec.IsSidechain
			} else if text, ok := rec.prompt(); ok && !systemText(text) || rec.attached() {
				p.messages = true
			}
		}
	}
}

// setTitle keeps the later title of a kind, the last one winning as in
// Claude; a blank one changes nothing.
func setTitle(dst *string, s string) {
	if t := oneLine(s, titleMax); t != "" {
		*dst = t
	}
}

// wanted reports whether records of type typ are decoded: the
// conversation and its titles. Every other type is skipped.
func wanted(typ string) bool {
	switch typ {
	case "user", "assistant", "custom-title", "ai-title", "last-prompt", "summary":
		return true
	}
	return false
}

// record is the part of a stored record the index reads. The other
// fields, among them toolUseResult with its originalFile (which can hold
// a whole file), are never decoded into memory.
type record struct {
	Type             string `json:"type"`
	Timestamp        string `json:"timestamp"`
	Cwd              string `json:"cwd"`
	GitBranch        string `json:"gitBranch"`
	IsSidechain      bool   `json:"isSidechain"`
	IsMeta           bool   `json:"isMeta"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	Message          struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	CustomTitle string `json:"customTitle"`
	AITitle     string `json:"aiTitle"`
	LastPrompt  string `json:"lastPrompt"`
	Summary     string `json:"summary"`
}

// block is one block of a message's content. A tool_result's content is
// not decoded.
type block struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// blocks returns the content of the record's message as blocks: a string
// content is one text block. nil when the content is neither.
func (r *record) blocks() []block {
	c := bytes.TrimSpace(r.Message.Content)
	if len(c) == 0 {
		return nil
	}
	if c[0] == '"' {
		var s string
		if json.Unmarshal(c, &s) != nil {
			return nil
		}
		return []block{{Type: "text", Text: s}}
	}
	var bs []block
	if json.Unmarshal(c, &bs) != nil {
		return nil
	}
	return bs
}

// prompt returns what the user typed in a user record: the text of its
// message, its text blocks joined by newlines, leaving out the blocks
// Claude wrote itself (claudeWritten). ok is false for a record that is
// no prompt of the user's: a sidechain's, a meta record, a compaction's
// summary, or one holding only tool results, images or Claude's own text,
// such as the "[Request interrupted by user]" of an interrupt.
func (r *record) prompt() (string, bool) {
	if r.Type != "user" || r.IsSidechain || r.IsMeta || r.IsCompactSummary {
		return "", false
	}
	var parts []string
	for _, b := range r.blocks() {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" && !claudeWritten(b.Text) {
			parts = append(parts, b.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}

// agentTexts returns the text blocks of an assistant record that is not a
// sidechain's; thinking and tool uses are not text.
func (r *record) agentTexts() []string {
	if r.Type != "assistant" || r.IsSidechain {
		return nil
	}
	var out []string
	for _, b := range r.blocks() {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			out = append(out, b.Text)
		}
	}
	return out
}

// writtenPrefixes open the texts of user records that Claude writes
// itself, which the user never typed: the output of a slash command or a
// shell escape, a reminder, and the marker of an interrupt, "[Request
// interrupted by user]" or "... for tool use]". They are no prompt: not a
// turn of the user's when a session is read, not searched, and no title.
var writtenPrefixes = []string{
	"<local-command-stdout>", "<local-command-stderr>", "<local-command-caveat>",
	"<bash-stdout>", "<bash-stderr>", "<system-reminder>",
	"[Request interrupted by user",
}

// commandPrefixes open the records Claude writes for what the user typed
// as a slash command or a shell escape. They are the user's, so a read
// keeps them as turns and the search finds them, but they make a poor
// title and are no first prompt.
var commandPrefixes = []string{
	"<command-name>", "<command-message>", "<command-args>", "<bash-input>",
}

// claudeWritten reports whether a text of a user record is one Claude
// wrote itself.
func claudeWritten(s string) bool {
	return hasAnyPrefix(strings.TrimSpace(s), writtenPrefixes)
}

// systemText reports whether a prompt is no first prompt: one Claude
// wrote, or a command.
func systemText(s string) bool {
	s = strings.TrimSpace(s)
	return hasAnyPrefix(s, writtenPrefixes) || hasAnyPrefix(s, commandPrefixes)
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// peekType returns the "type" of a line that is a JSON object, walking
// its top-level keys and stepping over their values without decoding
// them, and stopping at "type". ok is false for a line that is not a JSON
// object as far as the walk went; an object without "type", or with a
// type that is not a plain string, has type "". The walk allocates
// nothing but the type it returns.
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

// oneLine folds every run of whitespace and control characters in s to
// one space, trims it, and cuts it to at most max bytes on a rune
// boundary. Transcript text is untrusted; a title must not carry a
// terminal's escape or a line break into a list.
func oneLine(s string, max int) string {
	var sb strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == utf8.RuneError {
			space = true
			continue
		}
		if space && sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		space = false
		if sb.Len()+utf8.RuneLen(r) > max {
			break
		}
		sb.WriteRune(r)
	}
	return strings.TrimRight(sb.String(), " ")
}

// cutUTF8 cuts s to at most n bytes without splitting a rune.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ClaudeHit is one session the full-text pass found the term in.
type ClaudeHit struct {
	Session ClaudeSession
	// Snippet is the text around the first match, folded as a title is,
	// at most snippetMax bytes.
	Snippet string
	// Matches counts the messages and titles that hold the term, in the
	// part of the file that was read.
	Matches int
}

// ClaudeSearch is the result of a Search.
type ClaudeSearch struct {
	// Hits are newest first, as List orders the sessions.
	Hits []ClaudeHit
	// Skipped counts what the listing skipped and the files that could
	// not be opened for the search, less the files the listing skipped as
	// corrupt in which the search found a session.
	Skipped int
	// FilesCut counts the files of the scope of which only the first
	// searchPerFile bytes were searched.
	FilesCut int
	// Cut is set when the total or the time bound ended the pass before
	// every file of the scope had been read to its own bound.
	Cut bool
	// Unlisted counts the files outside the scope's project directories
	// that the listing had no time to read: whether their sessions are in
	// the scope is not known.
	Unlisted int
	// Truncated is set when there were more than claudeMaxFiles files, as
	// in List, and the rest were not searched.
	Truncated bool
}

// searchBounds are the bounds of one full-text pass; the tests choose
// smaller ones.
type searchBounds struct {
	perFile int64
	total   int64
	time    time.Duration
}

// Search looks for term, case-insensitively, in the text of every
// session: what the user typed and the agent wrote, and the titles; not
// tool inputs, tool results or thinking. It reads the sessions newest
// first, at most 8 MiB of each from its start, 300 MB in all, and for at
// most 2 s from its call, waiting for another method of c included, the
// deadline going through ctx; it reports in FilesCut and Cut where a bound
// cut it, and in Truncated that there were more files than it considers.
// A file whose windows the light parse could not read, such as one whose
// only record is longer than both, is searched too, and its session is
// made from the records the search read. A blank term, or one over 1 KiB,
// is refused. Only the end of the caller's ctx fails a Search; its own
// deadline cuts it.
//
// keep, when not nil, is the caller's scope: a listed session it does not
// keep is neither read nor counted against a bound, so that the bounds go
// to the sessions the caller wants, and FilesCut and Cut say only what was
// lost of those. near, when not nil, tells the project directories (by
// name, see ProjectName) where the sessions of the scope are likely to
// be: their files are listed first, under the whole deadline, and the
// files of the others only for half of the time then left, so that the
// light parse of other projects on a cold cache cannot spend the time of
// the scope's; Unlisted counts what that half left unlisted. Whether a
// session is in the scope is still told by keep alone.
//
// A corrupt file, whose cwd is known only once read, is read; it yields a
// hit only when keep keeps the session made of it, and counts in FilesCut
// and Cut unless what was read of it shows it outside the scope: one
// whose cwd a bound left unread counts.
func (c *Claude) Search(ctx context.Context, term string, keep func(ClaudeSession) bool, near func(project string) bool) (ClaudeSearch, error) {
	return c.search(ctx, term, keep, near, searchBounds{perFile: searchPerFile, total: searchTotal, time: searchTime})
}

func (c *Claude) search(ctx context.Context, term string, keep func(ClaudeSession) bool, near func(project string) bool, b searchBounds) (ClaudeSearch, error) {
	if keep == nil {
		keep = func(ClaudeSession) bool { return true }
	}
	if strings.TrimSpace(term) == "" {
		return ClaudeSearch{}, errors.New("index: the search term is blank")
	}
	if len(term) > maxTerm {
		return ClaudeSearch{}, fmt.Errorf("index: the search term is longer than %d bytes", maxTerm)
	}
	// The deadline starts before the wait for c's token, so that a search
	// queued behind a long List keeps its bound.
	tctx, cancel := context.WithTimeout(ctx, b.time)
	defer cancel()
	// stopped tells the end of the caller's ctx, an error, from the end of
	// the pass's own deadline, a cut.
	stopped := func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		return tctx.Err() != nil, nil
	}

	var out ClaudeSearch
	if err := c.lock(tctx); err != nil {
		if _, cerr := stopped(); cerr != nil {
			return ClaudeSearch{}, cerr
		}
		out.Cut = true
		return out, nil
	}
	defer c.unlock()
	// cut ends the search at the end of a ctx: the caller's fails it, its
	// own deadline cuts it.
	cut := func(err error) (ClaudeSearch, error) {
		stop, cerr := stopped()
		if cerr != nil {
			return ClaudeSearch{}, cerr
		}
		if stop {
			return ClaudeSearch{Cut: true}, nil
		}
		return ClaudeSearch{}, err
	}
	paths, skipped, truncated, err := c.files(tctx)
	if err != nil {
		return cut(err)
	}
	// The files of the scope's likely directories are listed first.
	first, rest := paths, []string(nil)
	if near != nil {
		first, rest = nil, nil
		for _, p := range paths {
			if near(filepath.Base(filepath.Dir(p))) {
				first = append(first, p)
			} else {
				rest = append(rest, p)
			}
		}
	}
	var p parsed
	if c.parse(tctx, first, &p) < len(first) {
		return cut(tctx.Err())
	}
	if len(rest) > 0 {
		dl, _ := tctx.Deadline()
		rctx, rcancel := context.WithDeadline(tctx, time.Now().Add(time.Until(dl)/2))
		out.Unlisted = len(rest) - c.parse(rctx, rest, &p)
		rcancel()
		if err := ctx.Err(); err != nil {
			return ClaudeSearch{}, err
		}
	}
	if out.Unlisted == 0 {
		c.prune(paths)
	}
	list, corrupt := p.list(skipped, truncated)
	out.Skipped, out.Truncated = list.Skipped, list.Truncated
	// The candidates are the listed sessions and the corrupt files, newest
	// first; a corrupt one is searched with a light parse of its own.
	type candidate struct {
		s       ClaudeSession
		recover bool
	}
	cands := make([]candidate, 0, len(list.Sessions)+len(corrupt))
	for _, s := range list.Sessions {
		cands = append(cands, candidate{s: s})
	}
	for _, s := range corrupt {
		cands = append(cands, candidate{s: s, recover: true})
	}
	slices.SortStableFunc(cands, func(a, b candidate) int { return newestFirst(a.s, b.s) })

	m := newMatcher(term)
	var total int64
	// pending reports whether a candidate from i on may be in the scope:
	// a bound that ends the pass before it cuts the search.
	pending := func(i int) bool {
		return slices.ContainsFunc(cands[i:], func(cd candidate) bool { return cd.recover || keep(cd.s) })
	}
	for i, cd := range cands {
		if !cd.recover && !keep(cd.s) {
			continue
		}
		if stop, err := stopped(); err != nil {
			return ClaudeSearch{}, err
		} else if stop {
			out.Cut = true
			break
		}
		if total >= b.total {
			out.Cut = true
			break
		}
		limit := min(b.perFile, b.total-total)
		var rec *lightResult
		if cd.recover {
			rec = &lightResult{}
		}
		fm, n, size, err := c.searchFile(tctx, cd.s.Path, m, limit, rec)
		total += n
		deadline := false
		if err != nil {
			stop, cerr := stopped()
			if cerr != nil {
				return ClaudeSearch{}, cerr
			}
			if !stop {
				// A corrupt file is already counted in Skipped.
				if !cd.recover {
					out.Skipped++
				}
				continue
			}
			// What the pass found before its deadline still counts.
			deadline = true
		}
		s := cd.s
		if rec != nil && rec.wellFormed {
			// The file the windows could not read holds a session after
			// all: it is described by what the search read of it.
			s.Title, s.titleFrom = rec.title()
			s.Cwd, s.Branch, s.FirstPrompt = rec.cwd, rec.branch, rec.firstPrompt
			out.Skipped--
		}
		// A corrupt file outside the scope lost nothing the caller wants
		// to a bound. One whose cwd the pass did not reach may be in it:
		// a bound that cut it cuts the search.
		wanted := !cd.recover || keep(s)
		mayWant := wanted || cd.recover && s.Cwd == ""
		switch {
		case deadline:
			out.Cut = out.Cut || mayWant || pending(i+1)
		case size > limit && mayWant:
			if limit == b.perFile {
				out.FilesCut++
			} else {
				out.Cut = true
			}
		}
		m.title(s, &fm)
		if fm.hit.Matches > 0 && wanted {
			fm.hit.Session = s
			out.Hits = append(out.Hits, fm.hit)
		}
		if deadline {
			break
		}
	}
	return out, nil
}

// fileMatch is what the pass found in one file.
type fileMatch struct {
	hit ClaudeHit
	// prompts counts the user's prompts among hit.Matches.
	prompts int
}

// searchFile searches the first limit bytes of the file at path. It
// returns what it found, the bytes it read, and the file's size. A line
// longer than limit is skipped; the line limit cuts fails to decode and is
// passed over. rec, when not nil, is given every line, as the light parse
// would take it. Only the end of ctx fails it once the file is open.
func (c *Claude) searchFile(ctx context.Context, path string, m *matcher, limit int64, rec *lightResult) (fm fileMatch, read, size int64, err error) {
	f, info, err := openRegular(path, c.opened)
	if err != nil {
		return fileMatch{}, 0, 0, err
	}
	defer f.Close()
	cr := &countReader{r: io.LimitReader(f, limit)}
	lr := harness.NewLineReader(cr, int(min(limit, readLineMax)))
	for {
		if err := ctx.Err(); err != nil {
			return fm, cr.n, info.Size(), err
		}
		line, err := lr.Next()
		if errors.Is(err, harness.ErrLineTooLong) {
			continue
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fm, cr.n, info.Size(), err
		}
		if rec != nil {
			rec.line(line)
		}
		m.line(line, &fm)
	}
	return fm, cr.n, info.Size(), nil
}

// countReader counts the bytes read through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// matcher finds one term in the lines of a session.
type matcher struct {
	low string // the term, lower-cased
	// ascii is set when the term is printable ASCII that JSON never needs
	// to escape: a line can then be passed over undecoded when its bytes
	// do not hold the term in any case and could not decode to text that
	// does (rawMayHide).
	ascii bool
}

func newMatcher(term string) *matcher {
	m := &matcher{low: strings.ToLower(term), ascii: true}
	for i := 0; i < len(term); i++ {
		if c := term[i]; c < 0x20 || c > 0x7e || strings.IndexByte(`"\<>&`, c) >= 0 {
			m.ascii = false
		}
	}
	return m
}

// line adds one line of a session to fm: the texts of a conversation or
// title record that hold the term each count once, and the first one
// gives the snippet. last-prompt records are not searched: Claude writes
// one, a copy of the latest prompt cut to some 200 characters, after
// nearly every record of a turn; the title one gives is matched by title.
func (m *matcher) line(b []byte, fm *fileMatch) {
	typ, ok := peekType(b)
	if !ok || !wanted(typ) || typ == "last-prompt" {
		return
	}
	if m.ascii && !containsFoldASCII(b, m.low) && !rawMayHide(b) {
		return
	}
	var rec record
	if json.Unmarshal(b, &rec) != nil {
		return
	}
	var texts []string
	switch rec.Type {
	case "user":
		if t, ok := rec.prompt(); ok {
			texts = append(texts, t)
		}
	case "assistant":
		texts = rec.agentTexts()
	case "custom-title":
		texts = append(texts, rec.CustomTitle)
	case "ai-title":
		texts = append(texts, rec.AITitle)
	case "summary":
		texts = append(texts, rec.Summary)
	}
	for _, t := range texts {
		if m.add(t, &fm.hit) && rec.Type == "user" {
			fm.prompts++
		}
	}
}

// title matches the title of s when it came from a last-prompt, which
// line does not search. It counts only when no prompt of the file matched:
// a last-prompt copies a prompt, so a matching one most likely copies a
// prompt that was counted already.
func (m *matcher) title(s ClaudeSession, fm *fileMatch) {
	if s.titleFrom == "last-prompt" && fm.prompts == 0 {
		m.add(s.Title, &fm.hit)
	}
}

// add counts text in hit if it holds the term, the first match giving the
// snippet, and reports whether it did.
func (m *matcher) add(text string, hit *ClaudeHit) bool {
	snip, ok := m.find(text)
	if !ok {
		return false
	}
	if hit.Matches == 0 {
		hit.Snippet = snip
	}
	hit.Matches++
	return true
}

// find returns the snippet around the first match of the term in text.
// The match is found in the lower-cased text; when lower-casing kept the
// length, the snippet is cut from the text as written, else from the
// lower-cased text.
func (m *matcher) find(text string) (string, bool) {
	low := strings.ToLower(text)
	i := strings.Index(low, m.low)
	if i < 0 {
		return "", false
	}
	src := text
	if len(low) != len(text) {
		src = low
	}
	start := max(0, i-snippetAround)
	for start > 0 && !utf8.RuneStart(src[start]) {
		start--
	}
	end := min(len(src), i+len(m.low)+snippetAround)
	for end < len(src) && !utf8.RuneStart(src[end]) {
		end++
	}
	return oneLine(src[start:end], snippetMax), true
}

// containsFoldASCII reports whether b holds low, an ASCII lower-case
// string, in any case of its letters.
func containsFoldASCII(b []byte, low string) bool {
	n := len(low)
	if n == 0 {
		return true
	}
	first, upper := low[0], low[0]
	if 'a' <= first && first <= 'z' {
		upper = first - 'a' + 'A'
	}
	for i := 0; i+n <= len(b); i++ {
		if c := b[i]; c != first && c != upper {
			continue
		}
		j := 1
		for ; j < n; j++ {
			c := b[i+j]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != low[j] {
				break
			}
		}
		if j == n {
			return true
		}
	}
	return false
}

// lowersToASCII are the UTF-8 forms of the runes outside ASCII that
// unicode.ToLower, and so strings.ToLower, maps into ASCII: the
// capital I with a dot to i and the Kelvin sign to k, in the order of
// their code points. A test checks every rune.
var lowersToASCII = [][]byte{[]byte("\u0130"), []byte("\u212A")}

// rawMayHide reports whether the bytes of a line may decode, and
// lower-case, to text that holds an ASCII term the bytes themselves do not
// hold in any case: through a JSON escape that decodes to printable ASCII,
// \u0020 to \u007f or \/ (the term holds no quote or backslash, so no
// other escape can be part of a match), or a rune of lowersToASCII.
func rawMayHide(b []byte) bool {
	if bytes.Contains(b, []byte(`\/`)) {
		return true
	}
	for i := 0; ; {
		j := bytes.Index(b[i:], []byte(`\u00`))
		if j < 0 {
			break
		}
		i += j + len(`\u00`)
		if i < len(b) && '2' <= b[i] && b[i] <= '7' {
			return true
		}
	}
	for _, r := range lowersToASCII {
		if bytes.Contains(b, r) {
			return true
		}
	}
	return false
}

// ReadBounds bound ReadClaude.
type ReadBounds struct {
	// Bytes is the most bytes of the file read, from its start, or from
	// its end with Tail: 0 is 64 MiB.
	Bytes int64
	// Text is the most bytes of text kept, over every prompt, agent text,
	// tool name and brief together: 0 is 1 MiB. A prompt or a text is
	// never longer than the line it is decoded from, nor a tool's name or
	// brief, so a Text of at least Bytes never stops a read.
	Text int
	// Tail reads the last Bytes bytes of a longer file rather than its
	// first, and leaves out the line they begin inside of: the newest
	// turns of a session, for a carried context, where a Read wants the
	// oldest so that every turn keeps its number.
	Tail bool
}

// ClaudeTranscript is one session read whole, within its bounds.
type ClaudeTranscript struct {
	ID     string
	Cwd    string // the first cwd, as recorded, of the part read
	Branch string // the last gitBranch
	Turns  []Turn
	// Cut is set when a bound stopped the read before the file's end, or
	// with ReadBounds.Tail began it after the file's start.
	Cut bool
	// Skipped counts the lines that were not a record (corrupt, binary,
	// the line the byte bound cut) or longer than 8 MiB.
	Skipped int
}

// Turn is one turn: the prompt that opened it and what the agent did.
type Turn struct {
	// Time is the prompt's timestamp, zero when it had none.
	Time time.Time
	// User is the prompt as typed, "" for agent text before any prompt.
	User string
	// Parts are the agent's texts and tool uses, in order.
	Parts []Part
}

// Part is one text of the agent's, or one tool use when Tool is set.
type Part struct {
	Text  string
	Tool  string // the tool's name, as mcp__server__tool for an MCP tool
	Brief string // the tool's main argument, folded to one line, at most briefMax bytes
}

// ReadClaude reads the session at path into turns, within b: from the
// start of its file, or with b.Tail its newest turns, from the first line
// that begins within its last b.Bytes. Sidechain, meta and compaction
// records are left out, as are tool results: a tool use keeps only its
// name and a brief of its input, and toolUseResult, with the
// originalFile that can hold a whole file, is never decoded. A line that
// is not a record is skipped and counted. Only a path that is not a
// regular file, or cannot be opened or read, is an error.
func ReadClaude(path string, b ReadBounds) (ClaudeTranscript, error) {
	if b.Bytes <= 0 {
		b.Bytes = readBytesDefault
	}
	if b.Text <= 0 {
		b.Text = readTextDefault
	}
	f, info, err := openRegular(path, nil)
	if err != nil {
		return ClaudeTranscript{}, err
	}
	defer f.Close()
	t := ClaudeTranscript{ID: strings.TrimSuffix(filepath.Base(path), ".jsonl")}
	left := b.Text
	// keep takes s within the text that is left, and marks the transcript
	// cut when it does not fit.
	keep := func(s string) string {
		if len(s) > left {
			s = cutUTF8(s, left)
			t.Cut = true
		}
		left -= len(s)
		return s
	}
	// A tail read begins one byte before the last Bytes, so that the line
	// it begins inside of, left out, is at least that byte, a newline when
	// a line begins at the cut: no whole line within the bound is lost.
	r, skip := io.Reader(io.LimitReader(f, b.Bytes)), false
	if b.Tail && info.Size() > b.Bytes {
		if _, err := f.Seek(info.Size()-b.Bytes-1, io.SeekStart); err != nil {
			return ClaudeTranscript{}, err
		}
		r, skip = io.LimitReader(f, b.Bytes+1), true
	}
	lr := harness.NewLineReader(r, int(min(b.Bytes, readLineMax)))
	for !t.Cut {
		line, err := lr.Next()
		if skip && !errors.Is(err, io.EOF) {
			skip = false
			if err == nil || errors.Is(err, harness.ErrLineTooLong) {
				continue
			}
		}
		if errors.Is(err, harness.ErrLineTooLong) {
			t.Skipped++
			continue
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ClaudeTranscript{}, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		typ, ok := peekType(line)
		if !ok {
			t.Skipped++
			continue
		}
		if typ != "user" && typ != "assistant" {
			continue
		}
		var rec record
		if json.Unmarshal(line, &rec) != nil {
			t.Skipped++
			continue
		}
		if rec.IsSidechain {
			continue
		}
		if t.Cwd == "" && rec.Cwd != "" && len(rec.Cwd) <= cwdMax {
			t.Cwd = rec.Cwd
		}
		if rec.GitBranch != "" && len(rec.GitBranch) <= branchMax {
			t.Branch = rec.GitBranch
		}
		if rec.Type == "user" {
			p, ok := rec.prompt()
			if !ok {
				continue
			}
			p = keep(p)
			ts, _ := time.Parse(time.RFC3339Nano, rec.Timestamp)
			t.Turns = append(t.Turns, Turn{Time: ts, User: p})
			continue
		}
		for _, bl := range rec.blocks() {
			var part Part
			switch bl.Type {
			case "text":
				if strings.TrimSpace(bl.Text) == "" {
					continue
				}
				part.Text = keep(bl.Text)
			case "tool_use":
				part.Tool = keep(oneLine(bl.Name, briefMax))
				part.Brief = keep(brief(bl.Input))
			default:
				continue
			}
			if len(t.Turns) == 0 {
				t.Turns = append(t.Turns, Turn{})
			}
			last := &t.Turns[len(t.Turns)-1]
			last.Parts = append(last.Parts, part)
			if t.Cut {
				break
			}
		}
	}
	if info.Size() > b.Bytes {
		t.Cut = true
	}
	return t, nil
}

// briefKeys are the inputs that say what a tool use does, in the order
// they are looked for: the first that is a non-blank string is the brief.
var briefKeys = []string{
	"command", "file_path", "notebook_path", "path", "pattern", "url", "query",
	"description", "prompt", "skill", "subject",
}

// brief returns the main argument of a tool use's input, folded to one
// line and cut to briefMax bytes; without one of briefKeys, the names of
// its inputs.
func brief(input json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	for _, k := range briefKeys {
		v, ok := m[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return oneLine(s, briefMax)
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return oneLine(strings.Join(keys, ", "), briefMax)
}

// attached reports whether a user record of the main thread holds an
// image or a document the user attached: a message without text.
func (r *record) attached() bool {
	if r.Type != "user" || r.IsSidechain || r.IsMeta || r.IsCompactSummary {
		return false
	}
	for _, b := range r.blocks() {
		if b.Type == "image" || b.Type == "document" {
			return true
		}
	}
	return false
}
