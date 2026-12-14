package index

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/platform"
)

// The bounds of the text search of devtools's own conversations: of each
// item log at most its last ownLogRead bytes are read (store.ReadItems,
// the part a resumed view draws), of all logs together ownSearchTotal
// bytes, and for ownSearchTime; a conversation whose log a bound left
// unread, wholly or in part, is matched by its title and what was read
// alone, and the listing gives a NoticeCut that says which bound.
const (
	ownLogRead     = 4 << 20
	ownSearchTotal = 256 << 20
	ownSearchTime  = 2 * time.Second
)

// records returns the devtools conversations of the state directory as
// candidates, every one that passes the scope, the harness and the
// liveness filters, matched when there is no Text or when its own text
// holds it; and the map from every harness session that any record names
// (filtered or not) to its conversation's id, by which the foreign
// sessions are collapsed into their conversation. A state directory that
// cannot be read is a NoticeFailed; only the end of ctx is an error.
func (l *listing) records(ctx context.Context) ([]candidate, map[string]string, error) {
	sessions := map[string]string{}
	list, err := l.ix.Dir.Records()
	if err != nil {
		l.notice(SourceDevtools, NoticeFailed, err.Error())
		return nil, sessions, nil
	}
	if list.Truncated {
		l.notice(SourceDevtools, NoticeCut, fmt.Sprintf("more than %d conversations", store.MaxRecords))
	}
	live := l.liveHosts()
	m := newTextMatcher(l.q.Text)
	deadline := l.ix.now().Add(ownSearchTime)
	var read int64
	cut := false
	partly := 0 // the logs without a match of which only the end was read
	var out []candidate
	for _, r := range list.Records {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		for _, s := range r.Segments {
			if s.HarnessSession != "" {
				sessions[sessionKey(s.Harness, s.HarnessSession)] = r.ID
			}
		}
		if !l.inScope(r.Cwd) || (l.q.Harness != "" && !slices.Contains(harnessesOf(r), l.q.Harness)) {
			continue
		}
		c := candidate{Result: l.recordResult(r, live[r.ID])}
		if l.archiveKeys == nil {
			l.archiveKeys = map[string][]string{}
		}
		l.archiveKeys[r.ID] = store.ArchiveKeys(r)
		if l.q.LiveOnly && !c.Live {
			continue
		}
		// A conversation that never had a message is no part of the
		// history, once nothing has it open: one open now is listed, as
		// the conversation a view or an agent is in.
		if !c.Live && l.ix.Dir.Empty(r) {
			continue
		}
		switch {
		case m == nil:
			c.matched = true
		default:
			if snip, ok := m.find(r.Title); ok {
				c.matched, c.Snippet = true, snip
				break
			}
			if cut || read >= ownSearchTotal || !l.ix.now().Before(deadline) {
				cut = true
				break
			}
			snip, n, whole, ok := searchLog(l.ix.Dir, r.ID, m)
			read += n
			if !whole && !ok {
				partly++
			}
			if ok {
				c.matched, c.Snippet = true, snip
			}
		}
		out = append(out, c)
	}
	if partly > 0 {
		l.notice(SourceDevtools, NoticeCut, fmt.Sprintf("the text search read only the last %d bytes of %d logs it found nothing in", ownLogRead, partly))
	}
	if cut {
		l.notice(SourceDevtools, NoticeCut, fmt.Sprintf("the text search stopped after %d bytes", read))
	}
	return out, sessions, nil
}

// recordResult is the Result of a record.
func (l *listing) recordResult(r *store.Record, live bool) Result {
	res := Result{
		Ref:       Ref{Source: SourceDevtools, ID: r.ID},
		Harnesses: harnessesOf(r),
		Title:     oneLine(r.Title, titleMax),
		Cwd:       r.Cwd,
		Worktree:  l.worktree(r.Cwd),
		Updated:   r.Updated,
		Live:      live,
		Machine:   r.Machine,
	}
	if r.Project != "" && r.Worktree != "" {
		res.Worktree = r.Project + "/" + r.Worktree
	}
	if store.Valid(r.Parent) {
		res.Parent = Ref{Source: SourceDevtools, ID: r.Parent}
	}
	if res.Machine == "" {
		res.Machine = l.ix.machine()
	}
	res.Status = string(conv.Ended)
	if live && r.StatusLast != "" {
		res.Status = r.StatusLast
	}
	return res
}

// harnessesOf returns the harnesses of a record's segments, each once, in
// the order the conversation first used them.
func harnessesOf(r *store.Record) []harness.Name {
	var out []harness.Name
	for _, s := range r.Segments {
		if s.Harness != "" && !slices.Contains(out, s.Harness) {
			out = append(out, s.Harness)
		}
	}
	return out
}

// liveHosts returns the ids of the conversations a host runs now: those
// of a run file whose host is the process that has its pid and the start
// time it recorded (platform.StartTime), as resume.AI takes a run file. A
// run file left by a killed host names a pid that is gone, or that another
// process has now, and does not count; nor does one whose host could not
// read its own start time. A run directory that cannot be read counts no
// host live, and says so in a notice.
func (l *listing) liveHosts() map[string]bool {
	runs, err := l.ix.Dir.Runs()
	if err != nil {
		l.notice(SourceDevtools, NoticeFailed, err.Error())
	}
	live := map[string]bool{}
	for _, r := range runs {
		if r.HostStart == 0 {
			continue
		}
		if start, err := platform.StartTime(r.Pid); err == nil && start == r.HostStart {
			live[r.ID] = true
		}
	}
	return live
}

// searchLog looks for the term in the item log of the conversation id,
// in the user's and the agent's texts of at most its last ownLogRead
// bytes, and returns the snippet of the first match, the bytes the read
// cost, and whether the window held the whole log: a longer log was
// searched only in its end, and a match before it is not found. A log
// that cannot be read matches nothing.
func searchLog(d store.Dir, id string, m *matcher) (snippet string, read int64, whole, ok bool) {
	info, err := os.Stat(d.ItemsPath(id))
	if err != nil {
		return "", 0, true, false
	}
	read, whole = min(info.Size(), ownLogRead), info.Size() <= ownLogRead
	entries, err := d.ReadItems(id, ownLogRead)
	if err != nil {
		return "", read, whole, false
	}
	for _, e := range entries {
		if e.Item.Type != harness.ItemUser && e.Item.Type != harness.ItemAgent {
			continue
		}
		if s, ok := m.find(e.Item.Text); ok {
			return s, read, whole, true
		}
	}
	return "", read, whole, false
}

// newTextMatcher returns the matcher of a query's text, nil for none.
func newTextMatcher(text string) *matcher {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return newMatcher(text)
}
