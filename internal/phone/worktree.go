package phone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/store"
	"devtools/internal/devgit"
	"devtools/internal/discovery"
	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// The methods about a worktree, and what they accept as one: a worktree
// the catalog lists for a project of a configured root
// (discovery.ProjectWorktrees), its path compared after symlinks are
// resolved on both sides.

// place is a worktree the app named.
type place struct {
	root string // as configured
	discovery.Target
	real string // Path with its symlinks resolved
	dir  string // what was asked for: Path, or the directory below it
}

func errNoWorktree() error {
	return &CallError{phonewire.CodeNoWorktree, "the path is no worktree of a configured root"}
}

// worktree finds the worktree at path. With inside, path may also be a
// directory in one.
func (o *Options) worktree(path string, inside bool) (place, error) {
	if !filepath.IsAbs(path) || len(path) > proto.MaxAIPath || strings.ContainsRune(path, 0) {
		return place{}, errNoWorktree()
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return place{}, errNoWorktree()
	}
	roots, err := o.Roots()
	if err != nil {
		return place{}, err
	}
	var best place
	for _, root := range roots {
		projects, err := discovery.Projects(root)
		if err != nil {
			continue // a root that cannot be read has nothing to offer
		}
		for _, project := range projects {
			targets, err := discovery.ProjectWorktrees(root, project)
			if err != nil {
				continue
			}
			for _, t := range targets {
				at, err := filepath.EvalSymlinks(t.Path)
				if err != nil || at != real && !(inside && below(real, at)) {
					continue
				}
				// The innermost one, when a worktree lies in another.
				if len(at) > len(best.real) {
					// Not the path that was given: without its links
					// resolved, /outside/link/.. is /outside.
					best = place{root, t, at, filepath.Join(t.Path, strings.TrimPrefix(real, at))}
				}
			}
		}
	}
	if best.real == "" {
		return best, errNoWorktree()
	}
	return best, nil
}

// below reports whether path is dir or lies in it; both are clean.
func below(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// worktreeAdd makes a worktree, or finds the one there is.
func (o *Options) worktreeAdd(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.WorktreeAdd
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	if q.Branch == "" || len(q.Branch) > 250 || len(q.From) > 250 || oneLine(q.Branch, 250) != q.Branch || oneLine(q.From, 250) != q.From {
		return nil, nil, invalid("a branch has a name of at most 250 bytes")
	}
	roots, err := o.Roots()
	if err != nil {
		return nil, nil, err
	}
	if q.Root != "" {
		same := func(r string) bool { return r == filepath.Clean(q.Root) || sameDir(r, q.Root) }
		if i := slices.IndexFunc(roots, same); i >= 0 {
			roots = roots[i : i+1]
		} else {
			return nil, nil, invalid("the root is not configured")
		}
	}
	root, err := devgit.ProjectRoot(roots, q.Project)
	if err != nil {
		return nil, nil, invalid(err.Error())
	}
	if _, err := os.Stat(filepath.Join(root, q.Project, ".bare")); err != nil {
		return nil, nil, invalid(q.Project + " is a plain repository: only a project of devtools (devtools clone, devtools migrate) has worktrees")
	}
	branch := strings.TrimPrefix(q.Branch, "refs/heads/")
	path := filepath.Join(root, q.Project, devgit.WorktreeName(branch))
	if _, err := os.Lstat(path); err == nil {
		// A repeat, or a directory in the way.
		if at := o.branchAt(ctx, root, q.Project, branch); at != "" {
			return phonewire.WorktreeAddReply{Path: at, Branch: branch}, nil, nil
		}
		return nil, nil, &CallError{phonewire.CodeExists, path + " exists and is not a worktree of " + branch}
	}
	from := q.From
	if from == "" {
		if from, err = devgit.MainBranch(root, q.Project); err != nil {
			return nil, nil, &CallError{phonewire.CodeNoBranch, "the project has no worktree of its main branch to start from"}
		}
	}
	res, err := devgit.AddWorktreeContext(ctx, root, q.Project, branch, from)
	if errors.Is(err, devgit.ErrExistingBranch) {
		res, err = devgit.AddWorktreeContext(ctx, root, q.Project, branch, "")
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		// Checked out elsewhere, outside the project's directory say.
		if at := o.branchAt(ctx, root, q.Project, branch); at != "" {
			return phonewire.WorktreeAddReply{Path: at, Branch: branch}, nil, nil
		}
		code := proto.CodeInvalid
		if strings.HasSuffix(err.Error(), "is not a commit") { // devgit's words for a from that names none
			code = phonewire.CodeNoBranch
		}
		return nil, nil, &CallError{code, err.Error()}
	}
	return phonewire.WorktreeAddReply{Path: res.WorktreePath, Branch: branch, Created: true}, nil, nil
}

func sameDir(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// branchAt is the path of the project's worktree that has branch checked
// out, "" when none has.
func (o *Options) branchAt(ctx context.Context, root, project, branch string) string {
	targets, err := discovery.ProjectWorktrees(root, project)
	if err != nil {
		return ""
	}
	// The one named for the branch first: it is it nearly always.
	slices.SortStableFunc(targets, func(a, b discovery.Target) int {
		name := devgit.WorktreeName(branch)
		return btoi(b.Worktree == name) - btoi(a.Worktree == name)
	})
	for _, t := range targets {
		if s, err := devgit.StatusContext(ctx, t.Path); err == nil && s.Branch == branch && !s.Detached {
			return t.Path
		}
	}
	return ""
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// worktreePlan says what a merge would do, and what stands in its way.
func (o *Options) worktreePlan(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.WorktreePlan
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	at, err := o.worktree(q.Path, false)
	if err != nil {
		return nil, nil, err
	}
	p, err := o.Plan(ctx, at.root, at.Project, at.Path)
	if err != nil {
		return nil, nil, err
	}
	r := phonewire.WorktreePlanReply{
		Project: at.Project, Branch: p.Branch, Head: p.Head, MainBranch: p.MainBranch, MainPath: p.MainPath, Main: p.Main, Base: p.Base,
		Commits: []phonewire.PlanCommit{}, Count: p.Count, Behind: p.Behind,
		Files: p.Files, Additions: p.Additions, Deletions: p.Deletions, Message: p.SuggestedMessage,
	}
	for _, x := range p.Commits[:min(len(p.Commits), phonewire.MaxPlanCommits)] {
		r.Commits = append(r.Commits, phonewire.PlanCommit{Commit: x.Commit, Subject: oneLine(x.Subject, 1<<10), Author: oneLine(x.Author, 256), At: x.At})
	}
	for _, x := range p.Conflicts {
		k := phonewire.Conflict{File: x.File, Kind: x.Kind}
		for _, l := range x.Lines {
			k.Lines = append(k.Lines, phonewire.LineRange{Start: l[0], End: l[1]})
		}
		r.Conflicts = append(r.Conflicts, k)
	}
	r.Blockers = blockers(p, at.Path)
	if !p.IsMain {
		agents, err := o.agents(ctx, []string{at.Path, p.MainPath})
		if err != nil {
			agents = []phonewire.Blocker{{Kind: phonewire.BlockUnknown, Text: "Whether an agent works there cannot be told: " + oneLine(err.Error(), 300) + "."}}
		}
		r.Blockers = append(r.Blockers, agents...)
	}
	return r, nil, nil
}

// blockers are those git knows of.
func blockers(p devgit.MergePlan, path string) []phonewire.Blocker {
	if p.IsMain {
		return []phonewire.Blocker{{Kind: phonewire.BlockMain, Path: path, Text: "This is the checkout of " + p.MainBranch + " itself."}}
	}
	var bs []phonewire.Blocker
	add := func(when bool, b phonewire.Blocker) {
		if when {
			bs = append(bs, b)
		}
	}
	files := func(n int) string {
		if n == 1 {
			return "1 file that is not committed"
		}
		return fmt.Sprintf("%d files that are not committed", n)
	}
	add(p.Branch == "", phonewire.Blocker{Kind: phonewire.BlockDetached, Path: path, Text: "The worktree is on no branch."})
	add(p.MainDetached, phonewire.Blocker{Kind: phonewire.BlockDetached, Path: p.MainPath, Text: "The checkout of " + p.MainBranch + " is on no branch."})
	add(p.Operation, phonewire.Blocker{Kind: phonewire.BlockOperation, Path: path, Text: "A rebase, merge or cherry-pick is under way in the worktree."})
	add(p.MainOperation, phonewire.Blocker{Kind: phonewire.BlockOperation, Path: p.MainPath, Text: "A rebase, merge or cherry-pick is under way in " + p.MainBranch + "."})
	add(p.Changes > 0, phonewire.Blocker{Kind: phonewire.BlockWorktreeDirty, Path: path, Count: p.Changes, Text: "The worktree holds " + files(p.Changes) + "."})
	add(p.MainChanges > 0, phonewire.Blocker{Kind: phonewire.BlockMainDirty, Path: p.MainPath, Count: p.MainChanges, Text: p.MainBranch + " holds " + files(p.MainChanges) + "."})
	add(p.MergeCommits, phonewire.Blocker{Kind: phonewire.BlockMergeCommits, Style: phonewire.StyleRebase, Text: "The branch holds merges, which a rebase would drop."})
	add(p.Count == 0 && p.Branch != "", phonewire.Blocker{Kind: phonewire.BlockNothing, Text: p.MainBranch + " has every commit of the branch."})
	return bs
}

// worktreeMerge merges, once: a repeat of a merge that was done gets the
// reply of the first, before anything is looked up, since the worktree may
// be gone.
func (o *Options) worktreeMerge(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.WorktreeMerge
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	switch {
	case !objectName(q.Head) || !objectName(q.Main):
		return nil, nil, invalid("head and main are full object names")
	case q.Style != phonewire.StyleRebase && q.Style != phonewire.StyleSquash:
		return nil, nil, invalid("style is rebase or squash")
	case len(q.Message) > phonewire.MaxMergeMessage || strings.ContainsRune(q.Message, 0):
		return nil, nil, invalid("the message is too long")
	case q.Style == phonewire.StyleSquash && strings.TrimSpace(q.Message) == "":
		return nil, nil, invalid("a squash needs a message")
	}
	if r, ok, err := o.Dir.mergeDone(q); err != nil {
		return nil, nil, err
	} else if ok {
		r.Repeated = true
		return r, nil, nil
	}
	at, err := o.worktree(q.Path, false)
	if err != nil {
		return nil, nil, err
	}
	rep, err := o.Merge(ctx, devgit.MergeRequest{
		Root: at.root, Project: at.Project, Path: at.Path, Head: q.Head, Main: q.Main,
		Style: q.Style, Message: q.Message, Remove: q.Remove,
		Busy: func(ctx context.Context, dirs ...string) (string, error) {
			agents, err := o.agents(ctx, dirs)
			if err != nil || len(agents) == 0 {
				return "", err
			}
			return agents[0].Text, nil
		},
	})
	if err != nil {
		// The first of two that overtook each other may have done it while
		// this one waited or looked.
		if r, ok, _ := o.Dir.mergeDone(q); ok {
			r.Repeated = true
			return r, nil, nil
		}
		var me *devgit.MergeError
		if errors.As(err, &me) {
			// The reasons are the codes (phonewire.CodeMoved and on).
			return nil, nil, &CallError{me.Reason, me.Text}
		}
		return nil, nil, err
	}
	r := phonewire.WorktreeMergeReply{Main: rep.Main, Branch: rep.Branch, Commits: rep.Commits, Removed: rep.Removed}
	for _, u := range rep.Unfinished {
		r.Unfinished = append(r.Unfinished, phonewire.Unfinished{Step: u.Step, Text: cut(u.Text, maxErrText)})
	}
	if err := o.Dir.keepMerge(q, r); err != nil {
		// main is merged: that is what is told. A repeat will be "moved".
		o.Dir.Log(c.Device.ID, "merges.json", oneLine(err.Error(), 200))
	}
	return r, nil, nil
}

// objectName reports whether s is a full object name of git, SHA-1 or
// SHA-256.
func objectName(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// mergeDone finds the reply of the merge q among the last ones.
func (d Dir) mergeDone(q phonewire.WorktreeMerge) (r phonewire.WorktreeMergeReply, ok bool, err error) {
	err = d.locked(func() error {
		var ms phonewire.Merges
		if err := d.readJSON(phonewire.MergesFile, &ms); err != nil {
			return err
		}
		for _, x := range ms.Merges {
			if x.Path == q.Path && x.Head == q.Head && x.Main == q.Main && x.Style == q.Style {
				r, ok = x.Reply, true
			}
		}
		return nil
	})
	return r, ok, err
}

func (d Dir) keepMerge(q phonewire.WorktreeMerge, r phonewire.WorktreeMergeReply) error {
	return d.locked(func() error {
		var ms phonewire.Merges
		if err := d.readJSON(phonewire.MergesFile, &ms); err != nil {
			return err
		}
		ms.Merges = append(ms.Merges, phonewire.MergeDone{At: time.Now().UnixMilli(), Path: q.Path, Head: q.Head, Main: q.Main, Style: q.Style, Reply: r})
		if n := len(ms.Merges) - phonewire.MaxMergesKept; n > 0 {
			ms.Merges = ms.Merges[n:]
		}
		return d.writeJSON(phonewire.MergesFile, ms)
	})
}

func (o *Options) agents(ctx context.Context, dirs []string) ([]phonewire.Blocker, error) {
	if o.Agents != nil {
		return o.Agents(ctx, dirs)
	}
	return o.agentsIn(ctx, dirs)
}

// agentsIn is the Agents of the machine: the server's state and the run
// files. An agent counts by its own directory or that of its pane, since a
// shell in the worktree may have started it elsewhere.
func (o *Options) agentsIn(ctx context.Context, dirs []string) ([]phonewire.Blocker, error) {
	var reals []string
	for _, dir := range dirs {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			reals = append(reals, real)
		}
	}
	in := func(path string) bool {
		if path == "" {
			return false
		}
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real
		}
		return slices.ContainsFunc(reals, func(dir string) bool { return below(path, dir) })
	}
	busy := func(status string) bool { return status == proto.StatusWorking || status == proto.StatusBlocked }
	blocker := func(kind, conversation, pane, title, status, path string, since int64) phonewire.Blocker {
		name := map[string]string{proto.AgentClaude: "Claude Code", proto.AgentCodex: "Codex"}[kind]
		if name == "" {
			name = "An agent"
		}
		does := " works"
		if status == proto.StatusBlocked {
			does = " waits for an answer"
		}
		return phonewire.Blocker{
			Kind: phonewire.BlockAgent, Path: path, Conversation: conversation, Pane: pane, Title: oneLine(title, phonewire.MaxTitle), Status: status, Since: since,
			Text: name + does + " in " + filepath.Base(path) + ".",
		}
	}
	var out []phonewire.Blocker
	known := map[string]bool{}   // conversations the server told of, busy or not
	unnamed := map[string]bool{} // directories of busy panes whose conversation it does not know yet
	s, err := dialServer(ctx, o.Version)
	switch {
	case errors.Is(err, errNoServer):
	case err != nil:
		return nil, err
	default:
		defer s.Close()
		snap, err := s.snapshot()
		if err != nil {
			return nil, err
		}
		panes := map[string]string{}
		for _, p := range snap.Panes {
			panes[p.ID] = p.Cwd
		}
		for _, a := range snap.Agents {
			if a.Conversation != "" {
				known[a.Conversation] = true
			}
			if !busy(a.Status) {
				continue
			}
			if a.Conversation == "" && a.Kind == proto.AgentAI {
				unnamed[a.Cwd] = true
			}
			for _, path := range []string{a.Cwd, panes[a.Pane]} {
				if in(path) {
					out = append(out, blocker(a.Kind, a.Conversation, a.Pane, a.Title, a.Status, path, a.Since))
					break
				}
			}
		}
		for _, h := range snap.Hosts {
			known[h.Conversation] = true
			if busy(h.Status) && in(h.Cwd) {
				out = append(out, blocker(h.Harness, h.Conversation, "", h.Title, h.Status, h.Cwd, h.Since))
			}
		}
	}
	d, err := o.state()
	if err != nil {
		return nil, err
	}
	runs, err := d.Runs()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, r := range runs {
		if known[r.ID] {
			continue
		}
		known[r.ID] = true
		if start, err := platform.StartTime(r.Pid); err != nil || r.HostStart == 0 || start != r.HostStart {
			continue
		}
		rec, err := d.ReadRecord(r.ID)
		if err != nil || unnamed[rec.Cwd] || !in(rec.Cwd) {
			continue
		}
		if s := conv.Status(rec.StatusLast); s == conv.Working || s == conv.Blocked {
			last, _ := rec.Last()
			out = append(out, blocker(string(last.Harness), r.ID, "", rec.Title, string(s), rec.Cwd, rec.Updated.UnixMilli()))
		}
	}
	return out, nil
}

// recordOf is the record of the conversation id, nil without one.
func recordOf(d store.Dir, id string) *store.Record {
	if r, err := d.ReadRecord(id); err == nil {
		return r
	}
	return nil
}
