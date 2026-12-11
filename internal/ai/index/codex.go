package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/proc"
)

// The Codex source (section 5 of the plan, "Codex limits"). Codex's
// threads come from a `codex app-server` of the index's own, opened for
// one List or Read and closed after it; Codex's files are never read.
//
//   - The worktree and directory scopes ask thread/list for the exact cwd,
//     once in each of the spellings of Resolved.Exact: Codex resolves the
//     symlinks of a cwd that exists, but once it is deleted it matches only
//     the spelling a thread was started with.
//   - Every scope also lists the newest threads of every cwd, up to
//     codexWide of them, and keeps those whose cwd, made canonical, is in
//     the scope: the threads of a subdirectory, and the wider scopes.
//   - A Text is searched with thread/search, which reads the threads'
//     text of every cwd: its hits are filtered by scope as above, and the
//     search goes on from Codex's cursor until codexWide hits are in the
//     scope or codexScan hits are read, so that the hits of a narrow scope
//     are found behind those of other cwds. thread/list's searchTerm,
//     which matches titles, adds up to codexWide threads, filtered the
//     same way, also after a thread/search that Codex answered with an
//     error.
//
// A bound that stopped a listing is a NoticeCut. An app-server that cannot
// be started (Codex not installed), refuses the version, or does not
// answer within codexBudget is a NoticeFailed, and the threads already
// listed are kept.

// The bounds of the Codex source.
const (
	// codexWide is the most threads one listing of every cwd, or one
	// search, asks for: five pages of thread/list.
	codexWide = 500
	// codexExact is the most threads of one exact cwd.
	codexExact = 1000
	// codexScan is the most hits of thread/search one listing reads, in
	// the scope or not: four times codexWide.
	codexScan = 4 * codexWide
	// codexBudget bounds the whole of one List's or Read's use of the
	// app-server, start included; each call is bounded besides by the
	// lister's own timeout.
	codexBudget = 20 * time.Second
)

// CodexThreads is an open lister of Codex's threads; *codex.Threads is
// one.
type CodexThreads interface {
	List(ctx context.Context, q codex.ListQuery) ([]codex.Thread, string, error)
	Search(ctx context.Context, q codex.SearchQuery) ([]codex.SearchHit, string, error)
	Read(ctx context.Context, threadID string) (codex.Thread, []harness.Item, bool, error)
	ReadNewest(ctx context.Context, threadID string, enough func([]harness.Item) bool) (codex.Thread, []harness.Item, bool, error)
	Thread(ctx context.Context, threadID string) (codex.Thread, error)
	Close() error
}

// CodexOpener opens a lister in the directory cwd. The lister lives until
// it is closed or ctx ends.
type CodexOpener interface {
	Open(ctx context.Context, cwd string) (CodexThreads, error)
}

// CodexApp opens codex.OpenThreads over a spawner: Spawner nil is
// proc.Spawner, which starts the `codex` of Env's PATH (Env nil is the
// index's own environment).
type CodexApp struct {
	Spawner harness.Spawner
	Env     []string
}

// Open starts the app-server.
func (a CodexApp) Open(ctx context.Context, cwd string) (CodexThreads, error) {
	sp := a.Spawner
	if sp == nil {
		sp = proc.Spawner{}
	}
	th, err := codex.OpenThreads(ctx, sp, a.Env, cwd)
	if err != nil {
		return nil, err // not a nil *Threads in a non-nil interface
	}
	return th, nil
}

// codexDir is the directory the app-server runs in: the home, which
// thread/list does not depend on, or the index's own directory when the
// home is not a directory, so that a missing home does not fail the start.
func (ix *Index) codexDir() string {
	if fi, err := os.Stat(ix.Home); err == nil && fi.IsDir() {
		return ix.Home
	}
	return ""
}

// codexThreads returns Codex's threads in the scope as candidates.
func (l *listing) codexThreads(ctx context.Context) []candidate {
	ctx, cancel := context.WithTimeout(ctx, codexBudget)
	defer cancel()
	th, err := l.ix.codex().Open(ctx, l.ix.codexDir())
	if err != nil {
		l.notice(SourceCodex, NoticeFailed, err.Error())
		return nil
	}
	defer th.Close()

	type found struct {
		t       codex.Thread
		snippet string
	}
	var order []string
	byID := map[string]*found{}
	add := func(t codex.Thread, snippet string) {
		if f, ok := byID[t.ID]; ok {
			if f.snippet == "" {
				f.snippet = snippet
			}
			return
		}
		byID[t.ID] = &found{t: t, snippet: snippet}
		order = append(order, t.ID)
	}
	// list asks thread/list and adds what it gives; it reports false,
	// after a NoticeFailed, when the call failed.
	list := func(q codex.ListQuery) bool {
		ts, next, err := th.List(ctx, q)
		for _, t := range ts {
			add(t, "")
		}
		if err != nil {
			l.notice(SourceCodex, NoticeFailed, err.Error())
			return false
		}
		if next != "" {
			l.notice(SourceCodex, NoticeCut, fmt.Sprintf("more than %d threads", q.Limit))
		}
		return true
	}

	if l.q.Text == "" {
		ok := true
		for _, cwd := range l.scope.Exact {
			if ok = list(codex.ListQuery{Cwd: cwd, Limit: codexExact}); !ok {
				break
			}
		}
		if ok {
			list(codex.ListQuery{Limit: codexWide})
		}
	} else {
		// The title search is asked even when the text search failed, if
		// Codex answered it with an error (an app-server that does not
		// know thread/search, or refused it): the app-server runs, and
		// the threads whose title holds the text are still found. One
		// that did not answer, or ended, is not asked again.
		var rpc *codex.RPCError
		if err := l.search(ctx, th, add); err == nil || errors.As(err, &rpc) && ctx.Err() == nil {
			list(codex.ListQuery{SearchTerm: l.q.Text, Limit: codexWide})
		}
	}

	var out []candidate
	for _, id := range order {
		f := byID[id]
		if !l.inScope(f.t.Cwd) {
			continue
		}
		out = append(out, candidate{matched: true, Result: Result{
			Ref:       Ref{Source: SourceCodex, ID: f.t.ID},
			Harnesses: []harness.Name{harness.Codex},
			Title:     oneLine(f.t.Title, titleMax),
			Snippet:   oneLine(f.snippet, snippetMax),
			Cwd:       f.t.Cwd,
			Worktree:  l.worktree(f.t.Cwd),
			Updated:   f.t.Updated,
			Machine:   l.ix.machine(),
		}})
	}
	return out
}

// search asks thread/search for the listing's text and adds every hit,
// following Codex's cursor while fewer than codexWide hits are in the
// scope and fewer than codexScan are read. A cursor left at either bound
// is a NoticeCut. It returns the error of a call that failed, after a
// NoticeFailed; the hits before it are added.
func (l *listing) search(ctx context.Context, th CodexThreads, add func(codex.Thread, string)) error {
	var read, inScope int
	cursor := ""
	for {
		hits, next, err := th.Search(ctx, codex.SearchQuery{Term: l.q.Text, Limit: min(codexWide, codexScan-read), Cursor: cursor})
		for _, h := range hits {
			add(h.Thread, h.Snippet)
			if l.inScope(h.Thread.Cwd) {
				inScope++
			}
		}
		read += len(hits)
		switch {
		case err != nil:
			l.notice(SourceCodex, NoticeFailed, err.Error())
			return err
		case next == "" || next == cursor:
			return nil
		case inScope >= codexWide || read >= codexScan || len(hits) == 0:
			l.notice(SourceCodex, NoticeCut, fmt.Sprintf("the text search read %d threads and has more", read))
			return nil
		}
		cursor = next
	}
}
