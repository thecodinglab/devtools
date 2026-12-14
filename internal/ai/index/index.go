package index

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// The index proper (section 5 of the plan, "The index"; section 7 for the
// shapes conversations_search and conversation_read return): devtools's
// own records, Claude's stored sessions and Codex's threads, merged into
// one list that is filtered by scope, harness and liveness, searched by
// text and paged by an opaque cursor.
//
// A harness session that a devtools conversation names in a segment is
// that conversation: it is listed once, as the devtools conversation, and
// its Harnesses name every harness the conversation ran on. A source that
// fails (Codex not installed, an app-server that does not answer) gives a
// Notice and the others are still listed; only a query that cannot be
// asked, or the end of the caller's ctx, fails a List.

// The bounds of a List.
const (
	// MaxLimit is the most results one page holds (section 7: limit≤50);
	// DefaultLimit is a Limit of 0.
	MaxLimit     = 50
	DefaultLimit = 20
	// maxText is the longest search text, in bytes, as Claude's search
	// takes it.
	maxText = maxTerm
	// maxCursor is the longest cursor taken: one Updated and one Ref.
	maxCursor = 1024
)

// Index lists, searches and reads the conversations of this machine. The
// zero value of each field but Dir and Home has a default; Dir and Home
// are always given, so that a test never reads the developer's files.
// Its methods are safe for concurrent use.
type Index struct {
	// Dir is the state directory of devtools ai, the source of its own
	// records, run files and item logs.
	Dir store.Dir
	// Home is the home directory Claude's sessions are found under, at
	// <Home>/.claude/projects.
	Home string
	// Codex opens the lister of Codex's threads for one List or Read;
	// nil is CodexApp over proc, a `codex app-server` of the index's own.
	Codex CodexOpener
	// SkipCodex keeps Codex out entirely: Codex is never opened, a List
	// that would have asked it lists the other sources and a Notice of
	// kind NoticeSkipped says so, and a Read or a Carry that needs it
	// fails. It is how a machine answers the search of another
	// (`devtools ai search-answer`), which starts no codex.
	SkipCodex bool
	// Roots are the workspace roots of the config, absolute, under which
	// the worktree and project scopes find their projects.
	Roots []string
	// Machine names this machine in the results of the foreign sources
	// (Claude, Codex); a devtools conversation names the machine of its
	// record. "" is os.Hostname.
	Machine string
	// Now is the clock of the time bounds; nil is time.Now.
	Now func() time.Time

	// readKeep, when positive, is what a Read keeps of a source in place
	// of readKeep; the tests choose a smaller one.
	readKeep int64
	// carryTail, when positive, is what Carry reads of the end of a Claude
	// session in place of claudeCarryTail; the tests choose a smaller one.
	carryTail int64

	once   sync.Once
	claude *Claude
}

// Query asks List for one page of conversations.
type Query struct {
	// Text, when not blank, keeps the conversations whose text holds it,
	// case-insensitively: devtools's titles and item logs, Claude's
	// sessions (Claude.Search) and Codex's threads (thread/search, and
	// thread/list by title). At most 1 KiB.
	Text string
	// Scope is the scope, resolved for Cwd by ResolveScope.
	Scope Scope
	// Cwd is the caller's working directory, absolute: the worktree and
	// project scopes, and the default scope, are found from it.
	Cwd string
	// Harness, when set, keeps the conversations that ran on it: a
	// devtools conversation that used it in any segment, and the sessions
	// of that harness. The other harness's source is asked only for a
	// Text that a conversation kept may hold in its session there.
	Harness harness.Name
	// LiveOnly keeps the conversations a live host runs; only devtools
	// conversations can be live, so the foreign sources are asked only
	// for a Text that a live conversation may hold in its sessions.
	LiveOnly bool
	// Archived says what the listing does with the conversations of the
	// archive (store.Dir.ReadArchive): the zero value leaves them out.
	Archived ArchiveFilter
	// Limit is the most results of the page: 0 is DefaultLimit, more
	// than MaxLimit is refused.
	Limit int
	// Cursor continues the listing after the page whose Next it was.
	Cursor string
}

// ArchiveFilter says what a listing does with archived conversations.
type ArchiveFilter uint8

const (
	// ArchiveHide leaves the archived conversations out: the history.
	ArchiveHide ArchiveFilter = iota
	// ArchiveOnly lists the archived conversations alone: the archive.
	ArchiveOnly
	// ArchiveAlso lists every conversation, archived or not: what the
	// tools of a conversation search.
	ArchiveAlso
)

// Result is one conversation of a listing.
type Result struct {
	Ref Ref
	// Harnesses are the harnesses the conversation ran on, in the order
	// it first used them.
	Harnesses []harness.Name
	// Title is the conversation's title, "" when it has none yet. It is
	// the harness's or the user's text: untrusted.
	Title string
	// Snippet is the text around the match of a text search, folded to
	// one line, "" without a Text. Untrusted, as Title is.
	Snippet string
	// Cwd is the working directory as the source recorded it.
	Cwd string
	// Worktree is "<project>/<worktree>" of the worktree that holds Cwd
	// under the workspace roots, "" outside every project.
	Worktree string
	// Updated is when the conversation last changed.
	Updated time.Time
	// Parent is the conversation that spawned this one, zero for none.
	Parent Ref
	// Live is set while a host runs the conversation.
	Live bool
	// Status is the host's last status (working, blocked, idle) while
	// it is live and ended once it is not; "" for the foreign sources,
	// whose state the index does not know.
	Status string
	// Machine is the machine the conversation ran on.
	Machine string
	// Archived is set on a conversation of the archive of this machine.
	Archived bool
	// Remote is set on a result of another machine's answer (FromWire):
	// its conversation is on that machine, Machine, and can be neither
	// read nor resumed here. A result of this machine's index never has
	// it, whatever its Machine says (a record keeps the host name of its
	// day, which may have changed since).
	Remote bool
}

// Results is one page of a listing.
type Results struct {
	Items []Result
	// Next continues the listing after Items; "" when there is no more.
	// It is opaque, and it stays valid as conversations are added: a page
	// read with it never repeats a result of the pages before it, nor
	// leaves out one that was listed after them.
	Next string
	// Notices say which sources failed or were cut by a bound; the
	// results of the others are there.
	Notices []Notice
}

// NoticeKind says what a Notice reports.
type NoticeKind string

const (
	// NoticeFailed: the source could not be asked; none of its
	// conversations are listed.
	NoticeFailed NoticeKind = "failed"
	// NoticeCut: a bound of the source stopped it before it had given
	// everything; older or larger conversations may be missing.
	NoticeCut NoticeKind = "cut"
	// NoticeSkipped: the source was not asked, by the index's choice
	// (Index.SkipCodex); none of its conversations are listed.
	NoticeSkipped NoticeKind = "skipped"
)

// Notice is what one source reports besides its conversations. Detail is
// the error or the bound, in the source's own words; the tool layer
// words the notice for the user.
//
// The notices of a search across machines carry Machine, the name the
// config gives another machine, which the caller that merged the pages
// sets (the index of this machine never does): a notice of a source of
// that machine has its Source; one without a Source says that the
// machine itself was not searched, of kind NoticeSkipped, with Reason
// why (a reason of internal/ai/peers: no-server, login, timeout and the
// like) and Detail the one line the reason came with.
type Notice struct {
	Source  Source
	Kind    NoticeKind
	Detail  string
	Machine string
	Reason  string
}

// ErrBadQuery is the error of a query that cannot be asked: a limit over
// MaxLimit, a text over its bound, a harness or a cursor that is not
// one.
var ErrBadQuery = errors.New("index: bad query")

func (ix *Index) init() {
	ix.once.Do(func() { ix.claude = NewClaude(ix.Home) })
}

func (ix *Index) now() time.Time {
	if ix.Now != nil {
		return ix.Now()
	}
	return time.Now()
}

// machine is the name of this machine in the foreign sources' results.
func (ix *Index) machine() string {
	if ix.Machine != "" {
		return ix.Machine
	}
	h, _ := os.Hostname()
	return h
}

// ErrCodexSkipped is the error of a Read or a Carry that needs Codex of
// an index with SkipCodex set.
var ErrCodexSkipped = errors.New("index: codex is not asked here")

// skippedCodex is the opener of an index with SkipCodex: it opens
// nothing.
type skippedCodex struct{}

func (skippedCodex) Open(context.Context, string) (CodexThreads, error) {
	return nil, ErrCodexSkipped
}

// codex is the opener of Codex's listers: Codex, CodexApp when it is nil,
// and one that opens nothing under SkipCodex, so that no path of the
// index can start a codex then.
func (ix *Index) codex() CodexOpener {
	if ix.SkipCodex {
		return skippedCodex{}
	}
	if ix.Codex != nil {
		return ix.Codex
	}
	return CodexApp{}
}

// candidate is a result before the merge: the result, and for a foreign
// session the harness session it is, which a devtools segment may claim.
type candidate struct {
	Result
	// matched is set for a devtools conversation whose own text matched
	// the query's Text, or for any result when there is no Text.
	matched bool
}

// List returns one page of the conversations of the query, newest first
// by Updated (ties by Ref), and the cursor of the next page. Each source
// is asked in full, within its bounds, for every page: the cursor is the
// position in the merged order, so pages neither repeat nor skip a
// conversation while new ones come in at the top.
func (ix *Index) List(ctx context.Context, q Query) (Results, error) {
	ix.init()
	if q.Limit < 0 || q.Limit > MaxLimit {
		return Results{}, fmt.Errorf("%w: a limit of %d, more than %d", ErrBadQuery, q.Limit, MaxLimit)
	}
	if q.Limit == 0 {
		q.Limit = DefaultLimit
	}
	if len(q.Text) > maxText {
		return Results{}, fmt.Errorf("%w: a text of %d bytes, longer than %d", ErrBadQuery, len(q.Text), maxText)
	}
	q.Text = strings.TrimSpace(q.Text)
	if q.Harness != "" && !q.Harness.Valid() {
		return Results{}, fmt.Errorf("%w: no harness %q", ErrBadQuery, q.Harness)
	}
	if q.Archived > ArchiveAlso {
		return Results{}, fmt.Errorf("%w: no archive filter %d", ErrBadQuery, q.Archived)
	}
	after, err := decodeCursor(q.Cursor)
	if err != nil {
		return Results{}, err
	}
	scope, err := ResolveScope(ix.Roots, q.Cwd, q.Scope.Kind, q.Scope.Dir)
	if err != nil {
		return Results{}, err
	}
	l := &listing{ix: ix, q: q, scope: scope, keys: map[string]string{}, worktrees: map[string]string{}}

	own, sessions, err := l.records(ctx)
	if err != nil {
		return Results{}, err
	}
	byID := make(map[string]*candidate, len(own))
	for i := range own {
		byID[own[i].Ref.ID] = &own[i]
	}
	// standalone reports whether the sessions of harness h that no
	// devtools conversation names are listed: not for a live listing,
	// nor under the other harness's filter. linked reports whether a
	// devtools conversation the filters kept, and whose own text did not
	// match, names a session of h: a text search of h's source can still
	// find it through that session, so the source is asked for it even
	// when its own sessions are not listed.
	standalone := func(h harness.Name) bool { return !q.LiveOnly && (q.Harness == "" || q.Harness == h) }
	linked := func(h harness.Name) bool {
		if q.Text == "" {
			return false
		}
		for key, id := range sessions {
			if o := byID[id]; o != nil && !o.matched && strings.HasPrefix(key, string(h)+":") {
				return true
			}
		}
		return false
	}
	var foreign []candidate
	if standalone(harness.Claude) || linked(harness.Claude) {
		foreign = append(foreign, l.claudeSessions(ctx)...)
	}
	if standalone(harness.Codex) || linked(harness.Codex) {
		if ix.SkipCodex {
			l.notice(SourceCodex, NoticeSkipped, "")
		} else {
			foreign = append(foreign, l.codexThreads(ctx)...)
		}
	}
	if err := ctx.Err(); err != nil {
		return Results{}, err
	}

	// A foreign session that a devtools conversation names is that
	// conversation: its match, and its snippet when the conversation's
	// own text gave none, go to the conversation, and it is not listed
	// on its own. A session of a conversation that the scope or the
	// filters left out is left out with it, and one of no conversation
	// only when its harness's sessions are listed.
	var out []Result
	for _, c := range foreign {
		if c.Ref.Valid() != nil {
			// An id a reference cannot carry: a file name or a thread id
			// no harness makes, which no Read could address.
			continue
		}
		if id, ok := sessions[sessionKey(c.Harnesses[0], c.Ref.ID)]; ok {
			if o := byID[id]; o != nil && !o.matched {
				o.matched, o.Snippet = true, c.Snippet
			}
			continue
		}
		if standalone(c.Harnesses[0]) {
			out = append(out, c.Result)
		}
	}
	for _, o := range own {
		if o.matched {
			out = append(out, o.Result)
		}
	}
	out = l.archive(out)
	sortResults(out)
	return page(out, after, q.Limit, l.notices), nil
}

// archive marks the results of the archive Archived and keeps those the
// query's ArchiveFilter asks for. An archive that cannot be read archives
// nothing, and a notice says so: the history then shows every
// conversation, and the archive none.
func (l *listing) archive(rs []Result) []Result {
	archived, err := l.ix.Dir.ReadArchive()
	if err != nil {
		l.notice(SourceDevtools, NoticeFailed, err.Error())
	}
	out := rs[:0]
	for _, r := range rs {
		if keys, ok := l.archiveKeys[r.Ref.ID]; ok && r.Ref.Source == SourceDevtools {
			r.Archived = store.Archived(archived, keys)
		} else {
			_, r.Archived = archived[r.Ref.String()]
		}
		if l.q.Archived == ArchiveHide && r.Archived || l.q.Archived == ArchiveOnly && !r.Archived {
			continue
		}
		out = append(out, r)
	}
	return out
}

// sortResults orders results newest first, ties by their Ref's text, so
// that the order, and with it the cursor, is total.
func sortResults(rs []Result) {
	slices.SortStableFunc(rs, func(a, b Result) int {
		if d := b.Updated.Compare(a.Updated); d != 0 {
			return d
		}
		return strings.Compare(a.Ref.String(), b.Ref.String())
	})
}

// position is a place in the merged order: the Updated and the Ref of the
// last result of a page.
type position struct {
	Updated int64  `json:"u"`
	Ref     string `json:"r"`
}

// before reports whether r comes after p in the merged order, that is
// whether it belongs to a later page.
func (p position) before(r Result) bool {
	u := r.Updated.UnixNano()
	if u != p.Updated {
		return u < p.Updated
	}
	return r.Ref.String() > p.Ref
}

// page cuts the page after the position (nil from the start) out of the
// sorted results.
func page(rs []Result, after *position, limit int, notices []Notice) Results {
	start := 0
	if after != nil {
		start = len(rs)
		for i, r := range rs {
			if after.before(r) {
				start = i
				break
			}
		}
	}
	end := min(len(rs), start+limit)
	out := Results{Items: rs[start:end], Notices: notices}
	if out.Items == nil {
		out.Items = []Result{}
	}
	if end < len(rs) {
		last := rs[end-1]
		out.Next = encodeCursor(position{Updated: last.Updated.UnixNano(), Ref: last.Ref.String()})
	}
	return out
}

func encodeCursor(p position) string {
	b, _ := json.Marshal(p) // a struct of an int and a string
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeCursor reads a cursor that encodeCursor made; "" is the start.
func decodeCursor(s string) (*position, error) {
	if s == "" {
		return nil, nil
	}
	if len(s) > maxCursor {
		return nil, fmt.Errorf("%w: the cursor is not one this index gave", ErrBadQuery)
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	var p position
	if err != nil || json.Unmarshal(b, &p) != nil || p.Ref == "" {
		return nil, fmt.Errorf("%w: the cursor is not one this index gave", ErrBadQuery)
	}
	return &p, nil
}

// sessionKey is the key of a harness session in the map of the sessions
// devtools segments name.
func sessionKey(h harness.Name, session string) string { return string(h) + ":" + session }

// listing is the state of one List: the query, its scope, the notices
// the sources give, and the paths already resolved.
type listing struct {
	ix      *Index
	q       Query
	scope   Resolved
	notices []Notice
	// archiveKeys are the keys under which each devtools conversation
	// listed is archived (store.ArchiveKeys), by its id.
	archiveKeys map[string][]string
	// keys and worktrees memoize pathKey and the worktree of a cwd: many
	// sessions share a cwd, and each costs a few system calls.
	keys      map[string]string
	worktrees map[string]string
}

func (l *listing) notice(src Source, kind NoticeKind, detail string) {
	l.notices = append(l.notices, Notice{Source: src, Kind: kind, Detail: detail})
}

// key is pathKey of cwd, memoized.
func (l *listing) key(cwd string) string {
	if k, ok := l.keys[cwd]; ok {
		return k
	}
	k := pathKey(cwd)
	l.keys[cwd] = k
	return k
}

// inScope reports whether a cwd is inside the query's scope. A cwd the
// source did not record matches only the all scope.
func (l *listing) inScope(cwd string) bool {
	if l.scope.Prefixes == nil {
		return true
	}
	return cwd != "" && l.scope.matches(l.key(cwd))
}

// worktree is "<project>/<worktree>" of the worktree that holds cwd under
// the roots, "" outside every project; memoized.
func (l *listing) worktree(cwd string) string {
	if !filepath.IsAbs(cwd) {
		return ""
	}
	if w, ok := l.worktrees[cwd]; ok {
		return w
	}
	w := worktreeLabel(l.ix.Roots, cwd)
	l.worktrees[cwd] = w
	return w
}

// claudeSessions returns Claude's stored sessions in the scope as
// candidates: every one listed, or with a Text every one its search
// found, with the snippet. A listing that fails is a NoticeFailed; one
// that a bound cut, or that skipped files, a NoticeCut.
func (l *listing) claudeSessions(ctx context.Context) []candidate {
	type session struct {
		s       ClaudeSession
		snippet string
	}
	var found []session
	if l.q.Text == "" {
		list, err := l.ix.claude.List(ctx)
		if err != nil {
			l.notice(SourceClaude, NoticeFailed, err.Error())
			return nil
		}
		if list.Truncated {
			l.notice(SourceClaude, NoticeCut, fmt.Sprintf("more than %d sessions", claudeMaxFiles))
		}
		for _, s := range list.Sessions {
			found = append(found, session{s: s})
		}
	} else {
		// The search reads only the sessions of the scope, so that its
		// bounds, and the cuts it reports, are those of the scope; it
		// lists the project directories of the scope first.
		res, err := l.ix.claude.Search(ctx, l.q.Text, func(s ClaudeSession) bool { return l.inScope(s.Cwd) }, l.scope.claudeNear())
		if err != nil {
			l.notice(SourceClaude, NoticeFailed, err.Error())
			return nil
		}
		if res.Truncated {
			l.notice(SourceClaude, NoticeCut, fmt.Sprintf("more than %d sessions", claudeMaxFiles))
		}
		if res.Cut || res.FilesCut > 0 {
			l.notice(SourceClaude, NoticeCut, fmt.Sprintf("the text search read part of the sessions (%d files cut)", res.FilesCut))
		}
		if res.Unlisted > 0 {
			l.notice(SourceClaude, NoticeCut, fmt.Sprintf("the text search had no time to list %d sessions of other project directories, which may hold some of the scope", res.Unlisted))
		}
		for _, h := range res.Hits {
			found = append(found, session{s: h.Session, snippet: h.Snippet})
		}
	}
	var out []candidate
	for _, f := range found {
		if !l.inScope(f.s.Cwd) || f.s.Empty {
			continue
		}
		title := f.s.Title
		if title == "" {
			title = f.s.FirstPrompt
		}
		out = append(out, candidate{matched: true, Result: Result{
			Ref:       Ref{Source: SourceClaude, ID: f.s.ID},
			Harnesses: []harness.Name{harness.Claude},
			Title:     title,
			Snippet:   f.snippet,
			Cwd:       f.s.Cwd,
			Worktree:  l.worktree(f.s.Cwd),
			Updated:   f.s.Modified,
			Machine:   l.ix.machine(),
		}})
	}
	return out
}
