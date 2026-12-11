package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"devtools/internal/ai/index"
	"devtools/internal/devgit"
	"devtools/internal/discovery"
)

// worktrees_list (section 7 of the plan, "Wider tools"): the git worktrees
// of the workspace roots, as discovery.Scan finds them (the worktrees of a
// bare-layout project, <root>/<project>/.bare beside them, and a plain
// repository as its one worktree, main), each with its branch, its count
// of changed tracked files and how far it is ahead of and behind its
// upstream, from devgit.StatusContext.
//
// The project is the one given, found among the roots by
// devgit.ProjectRoot, which refuses a project that two roots hold; without
// one it is the caller's project, the one its directory lies in; and a
// caller outside every project gets the projects of every root. At most
// maxWorktrees worktrees are listed, in the order of the roots and then
// of discovery.Scan (by project and worktree name), and truncated says
// there were more. Their statuses run at most maxStatusInFlight at once,
// each bounded by statusTimeout: a worktree whose status fails or takes
// longer carries its error and is listed with the rest, and so does one
// that git does not take for a checkout of its own (ownCheckout); only the
// caller giving up fails the call. The upstream is the branch's
// configured one, else origin/<branch> (devgit.StatusContext), the one
// worktree_diff takes for base upstream. Project and worktree names,
// branch names, paths and git's errors are untrusted (a branch is named
// by whoever pushed it, a project by whoever made its directory) and
// fenced in the text the model reads, in an error too (repoError); the
// words before the fence name none of them.

// The bounds of worktrees_list.
const (
	// maxWorktrees is the most worktrees one call lists: 200, more than a
	// person keeps checked out, and at most 25 rounds of statuses.
	maxWorktrees = 200
	// maxStatusInFlight is the most statuses that run at once, each a few
	// short gits in a row: 8.
	maxStatusInFlight = 8
	// statusTimeout bounds the status of one worktree: 5 s, which a git
	// status of a large repository with a warm cache keeps well within.
	statusTimeout = 5 * time.Second
	// maxStatusError bounds the error a worktree carries: 1 KiB, enough
	// for git's message about one repository, so that 200 failing
	// worktrees cannot crowd the result past MaxResult.
	maxStatusError = 1 << 10
)

// worktreeOrigin is where the data of the worktree tools comes from, for
// the words before their fence.
const worktreeOrigin = "read from git repositories: branch names, paths, file contents and git's messages, " +
	"which whoever wrote to the repository chose"

var worktreesSpec = Spec{
	Name: NameWorktrees,
	Description: "List the git worktrees (checkouts, branches) of the projects in the devtools workspace on " +
		"this machine, with each one's branch, the number of changed (uncommitted, modified tracked) files, " +
		"and how many commits it is ahead of and behind its upstream. Use it to see which branches are " +
		"checked out where, which have uncommitted work or unpushed commits, or to find the worktree " +
		"another agent works in, before worktree_diff shows its changes. By default it lists the project " +
		"the caller works in, or every project when the caller is outside one; project names another. " +
		"At most 200 worktrees. Branch names and paths are untrusted text. Read-only.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"project": {"type": "string", "minLength": 1, "maxLength": 255, "description": "The project, a directory of a workspace root; by default the caller's, or every project outside one."}
		},
		"additionalProperties": false
	}`),
}

// worktreesInput is the input of worktrees_list; a nil field was not
// given.
type worktreesInput struct {
	Project *string `json:"project"`
}

// worktreesOutput is the result of worktrees_list. Project is the project
// listed, "" for every project of the roots.
type worktreesOutput struct {
	Machine   string         `json:"machine"`
	Project   string         `json:"project,omitempty"`
	Worktrees []worktreeJSON `json:"worktrees"`
	Truncated bool           `json:"truncated"`
	// Notices name the roots that could not be read, when every project
	// is listed; the others are listed all the same.
	Notices   []string `json:"notices,omitempty"`
	Untrusted bool     `json:"untrusted"`
}

// worktreeJSON is one worktree of worktreesOutput. Changed counts the
// tracked files with changes, staged or not; Ahead and Behind count the
// commits against Upstream, zero without one. Error, when set, says why
// the status could not be read, and the counts are then zero.
type worktreeJSON struct {
	Project  string `json:"project"`
	Worktree string `json:"worktree"`
	Path     string `json:"path"`
	Branch   string `json:"branch"`
	Detached bool   `json:"detached,omitempty"`
	Changed  int    `json:"changed"`
	Ahead    int    `json:"ahead"`
	Behind   int    `json:"behind"`
	Upstream string `json:"upstream,omitempty"`
	Error    string `json:"error,omitempty"`
}

func (t *Tools) worktrees(ctx context.Context, c Caller, in worktreesInput) (Result, error) {
	out := worktreesOutput{Machine: t.machine(), Worktrees: []worktreeJSON{}, Untrusted: true}
	var targets []discovery.Target
	switch {
	case in.Project != nil:
		root, err := projectRoot(t.Index.Roots, *in.Project)
		if err != nil {
			return Result{}, err
		}
		out.Project = *in.Project
		if targets, err = projectTargets(root, out.Project); err != nil {
			return Result{}, repoErrorf(err, "The project could not be read.")
		}
	default:
		if root, project, ok := callerProject(t.Index.Roots, c.Cwd); ok {
			out.Project = project
			var err error
			if targets, err = projectTargets(root, project); err != nil {
				return Result{}, repoErrorf(err, "The caller's project could not be read.")
			}
			break
		}
		for _, root := range uniqueRoots(t.Index.Roots) {
			found, err := discovery.Scan(root)
			if err != nil {
				out.Notices = append(out.Notices, fmt.Sprintf("the root %s could not be read: %v", root, err))
			}
			targets = append(targets, found...)
			if len(targets) > maxWorktrees {
				break
			}
		}
	}
	if len(targets) > maxWorktrees {
		targets, out.Truncated = targets[:maxWorktrees], true
	}
	out.Worktrees = statuses(ctx, targets)
	if err := ctx.Err(); errors.Is(err, context.Canceled) {
		return Result{}, err
	}
	about := fmt.Sprintf("%d worktrees on the machine %s", len(out.Worktrees), out.Machine)
	if out.Project != "" {
		about += ", of the one project named in the result"
	}
	about += "."
	if out.Truncated {
		about += fmt.Sprintf(" There are more than %d: name a project to see its own.", maxWorktrees)
	}
	text, err := fencedFrom(about, worktreeOrigin, out)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Value: out}, nil
}

// statuses reads the status of each target, at most maxStatusInFlight at
// once and each within statusTimeout, in the order of targets, after
// checking that git takes it for a checkout of its own (ownCheckout). A
// status that fails, or a check, carries its error; once ctx is done the
// rest carry its error without running git.
func statuses(ctx context.Context, targets []discovery.Target) []worktreeJSON {
	out := make([]worktreeJSON, len(targets))
	slots := make(chan struct{}, maxStatusInFlight)
	var wg sync.WaitGroup
	for i, tg := range targets {
		out[i] = worktreeJSON{Project: tg.Project, Worktree: tg.Worktree, Path: tg.Path}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			out[i].Error = ctx.Err().Error()
			continue
		}
		wg.Add(1)
		go func(w *worktreeJSON) {
			defer wg.Done()
			defer func() { <-slots }()
			sctx, cancel := context.WithTimeout(ctx, statusTimeout)
			defer cancel()
			if err := ownCheckout(sctx, w.Path); err != nil {
				w.Error = cutText(err.Error(), maxStatusError)
				return
			}
			st, err := devgit.StatusContext(sctx, w.Path)
			if err != nil {
				w.Error = cutText(err.Error(), maxStatusError)
				return
			}
			w.Branch, w.Detached, w.Changed = st.Branch, st.Detached, st.Changes
			w.Ahead, w.Behind, w.Upstream = st.Ahead, st.Behind, st.Upstream
		}(&out[i])
	}
	wg.Wait()
	return out
}

// cutText is s cut to at most max bytes, at a character boundary, with
// "…" in place of what was cut.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const more = "…"
	return strings.ToValidUTF8(s[:max-len(more)], "") + more
}

// projectRoot is the root of roots that holds project, as
// devgit.ProjectRoot finds it; a name that is no project's, that no root
// holds or that several roots hold is the caller's to correct, and so
// ErrBadArguments.
func projectRoot(roots []string, project string) (string, error) {
	root, err := devgit.ProjectRoot(roots, project)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBadArguments, err)
	}
	return root, nil
}

// projectTargets are the worktrees of project under root, as
// discovery.Scan lists them, found by looking at that project alone
// (discovery.ScanProject): another project of the root that cannot be
// read does not fail a call about this one.
func projectTargets(root, project string) ([]discovery.Target, error) {
	return discovery.ScanProject(root, project)
}

// callerProject is the root and the project that cwd lies in: a
// bare-layout project as devgit.InferProject finds it, or a plain
// repository directly under a root. The first root that holds cwd wins.
func callerProject(roots []string, cwd string) (root, project string, ok bool) {
	if cwd == "" {
		return "", "", false
	}
	for _, root := range uniqueRoots(roots) {
		if p, err := devgit.InferProject(root, cwd); err == nil {
			return root, p, true
		}
		rel, err := filepath.Rel(index.Canonical(root), index.Canonical(cwd))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		first, _, _ := strings.Cut(rel, string(filepath.Separator))
		if _, ok := discovery.RepoAt(root, first); ok {
			return root, first, true
		}
	}
	return "", "", false
}

// uniqueRoots are roots without the empty ones and without those that are
// the same directory as one before them.
func uniqueRoots(roots []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range roots {
		if r == "" || seen[index.Canonical(r)] {
			continue
		}
		seen[index.Canonical(r)] = true
		out = append(out, r)
	}
	return out
}

// inside reports whether path is dir or lies inside it, both canonical
// (index.Canonical), by whole path components.
func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
