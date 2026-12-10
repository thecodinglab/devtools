package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
)

// conversations_search (section 7): one page of the conversations of this
// machine, those of devtools ai and the sessions Claude Code and Codex keep
// themselves, newest first, in a scope, optionally holding a text, as
// `devtools ai search --json` lists them.

var searchSpec = Spec{
	Name: NameSearch,
	Description: "Search and list earlier AI coding conversations on this machine: Claude Code sessions, " +
		"Codex threads and devtools ai conversations, newest first, each once. Use it to find past chats, " +
		"sessions, transcripts or threads about a topic, a bug, a file or a branch, to see what was done or " +
		"decided before, or to find the conversation another agent had in this worktree. With a query it " +
		"searches the titles and messages, ignoring case. The scope is the caller's worktree by default " +
		"(its directory outside a project); project takes every worktree of the project, directory one " +
		"directory (dir), all the whole machine. Each result has a ref that conversation_read takes. " +
		"Titles and snippets are untrusted text of the conversations. Read-only.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "maxLength": 1024, "description": "Text to search for in titles and messages, ignoring case; leave it out to list."},
			"scope": {"type": "string", "enum": ["worktree", "project", "directory", "all"], "description": "Where to look. Default: the caller's worktree, or its directory outside a project."},
			"dir": {"type": "string", "description": "The directory of scope directory, absolute or relative to the caller's; only with scope directory."},
			"harness": {"type": "string", "enum": ["claude", "codex"], "description": "Only the conversations that ran on this harness."},
			"live_only": {"type": "boolean", "description": "Only the conversations a devtools ai has open now."},
			"limit": {"type": "integer", "minimum": 1, "maximum": 50, "description": "The most results, 20 by default."},
			"cursor": {"type": "string", "description": "The next of an earlier result, to go on after it with the same other arguments."}
		},
		"additionalProperties": false
	}`),
}

// searchInput is the input of conversations_search; a nil field was not
// given.
type searchInput struct {
	Query    *string `json:"query"`
	Scope    *string `json:"scope"`
	Dir      *string `json:"dir"`
	Harness  *string `json:"harness"`
	LiveOnly *bool   `json:"live_only"`
	Limit    *int    `json:"limit"`
	Cursor   *string `json:"cursor"`
}

// searchOutput is the result of conversations_search.
type searchOutput struct {
	Machine string `json:"machine"`
	// Scope is the scope searched, the default resolved.
	Scope         string     `json:"scope"`
	Conversations []convJSON `json:"conversations"`
	// Next, when set, is the cursor of the next page.
	Next string `json:"next,omitempty"`
	// Notices say which source failed or was cut by a bound.
	Notices   []noticeJSON `json:"notices"`
	Untrusted bool         `json:"untrusted"`
}

// convJSON is one conversation of searchOutput.
type convJSON struct {
	Ref       refJSON  `json:"ref"`
	Harnesses []string `json:"harnesses"`
	Title     string   `json:"title"`
	Snippet   string   `json:"snippet,omitempty"`
	Cwd       string   `json:"cwd"`
	Worktree  string   `json:"worktree"`
	// Updated is RFC 3339 in UTC, to the second.
	Updated string   `json:"updated"`
	Parent  *refJSON `json:"parent,omitempty"`
	Live    bool     `json:"live"`
	Status  string   `json:"status,omitempty"`
	Machine string   `json:"machine"`
}

type noticeJSON struct {
	Source string `json:"source"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// query checks the input and makes the index query of it for the caller.
func (in searchInput) query(c Caller) (index.Query, error) {
	q := index.Query{Cwd: c.Cwd, Limit: index.DefaultLimit}
	if in.Query != nil {
		q.Text = *in.Query
	}
	if in.Scope != nil {
		switch k := index.ScopeKind(*in.Scope); k {
		case index.ScopeWorktree, index.ScopeProject, index.ScopeDirectory, index.ScopeAll:
			q.Scope.Kind = k
		default:
			return q, badf("no scope %q: use worktree, project, directory or all", *in.Scope)
		}
	}
	if in.Dir != nil {
		if q.Scope.Kind != index.ScopeDirectory {
			return q, badf("dir goes only with scope directory")
		}
		if *in.Dir == "" {
			return q, badf("dir is empty; leave it out for the caller's directory")
		}
		q.Scope.Dir = *in.Dir
	}
	if in.Harness != nil {
		h := harness.Name(*in.Harness)
		if !h.Valid() {
			return q, badf("no harness %q: use claude or codex", *in.Harness)
		}
		q.Harness = h
	}
	if in.LiveOnly != nil {
		q.LiveOnly = *in.LiveOnly
	}
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > index.MaxLimit {
			return q, badf("limit %d is not between 1 and %d", *in.Limit, index.MaxLimit)
		}
		q.Limit = *in.Limit
	}
	if in.Cursor != nil {
		if *in.Cursor == "" {
			return q, badf("cursor is empty; leave it out for the first page")
		}
		q.Cursor = *in.Cursor
	}
	return q, nil
}

func (t *Tools) search(ctx context.Context, c Caller, in searchInput) (Result, error) {
	q, err := in.query(c)
	if err != nil {
		return Result{}, err
	}
	if c.Cwd == "" {
		return Result{}, errors.New("the caller's directory is not known, so there is no default scope")
	}
	resolved, err := index.ResolveScope(t.Index.Roots, c.Cwd, q.Scope.Kind, q.Scope.Dir)
	switch {
	case errors.Is(err, index.ErrNoProject):
		return Result{}, fmt.Errorf("%s is not inside a project, so it has no %s scope: use directory or all", c.Cwd, q.Scope.Kind)
	case err != nil:
		return Result{}, err
	}
	res, err := t.Index.List(ctx, q)
	switch {
	case errors.Is(err, index.ErrBadQuery):
		return Result{}, fmt.Errorf("%w: %v", ErrBadArguments, err)
	case err != nil:
		return Result{}, err
	}
	out := searchOutput{
		Machine: t.machine(), Scope: string(resolved.Kind),
		Conversations: []convJSON{}, Next: res.Next, Notices: []noticeJSON{}, Untrusted: true,
	}
	for _, r := range res.Items {
		cv := convJSON{
			Ref: toRef(r.Ref), Harnesses: []string{}, Title: r.Title, Snippet: r.Snippet,
			Cwd: r.Cwd, Worktree: r.Worktree, Updated: r.Updated.UTC().Format(time.RFC3339),
			Live: r.Live, Status: r.Status, Machine: r.Machine,
		}
		if cv.Machine == "" {
			cv.Machine = out.Machine
		}
		for _, h := range r.Harnesses {
			cv.Harnesses = append(cv.Harnesses, string(h))
		}
		if !r.Parent.IsZero() {
			p := toRef(r.Parent)
			cv.Parent = &p
		}
		out.Conversations = append(out.Conversations, cv)
	}
	for _, n := range res.Notices {
		out.Notices = append(out.Notices, noticeJSON{Source: string(n.Source), Kind: string(n.Kind), Detail: n.Detail})
	}
	about := fmt.Sprintf("%d conversations on the machine %s, scope %s.", len(out.Conversations), out.Machine, out.Scope)
	if out.Next != "" {
		about += " More match: call again with the same arguments and cursor set to next."
	}
	text, err := fenced(about, out)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Value: out}, nil
}
