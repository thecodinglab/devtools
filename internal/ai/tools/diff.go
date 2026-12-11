package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"devtools/internal/ai/index"
	"devtools/internal/ai/store"
	"devtools/internal/devgit"
	"devtools/internal/discovery"
)

// worktree_diff (section 7 of the plan, "Wider tools"): what a worktree
// changed against a base, as a stat and a patch, from the base to the
// worktree's files as they are now, untracked files that are not ignored
// included.
//
// The project is found among the roots by devgit.ProjectRoot, which
// refuses one that two roots hold. The worktree is the one given, else
// the caller's when its directory lies in a worktree of that project, else
// the main worktree (main, then master); git must take it for a checkout
// of its own (ownCheckout), not find the repository of a directory above
// it. The base is one of:
//
//   - main, upstream and uncommitted, the commit devgit.ResolveBase names:
//     where HEAD left the default branch, where it left its upstream (the
//     one worktrees_list counts against: the configured one, else
//     origin/<branch>), and HEAD itself;
//   - last_turn, the git tree the host of a conversation of devtools ai
//     wrote before the latest turn that began from idle
//     (store.Record.TurnBase): the caller's own when the caller's
//     directory lies in that worktree and the snapshot is of it, else the
//     newest of the records of this machine whose snapshot is of that
//     worktree, by TurnBase.Started, read through store.Dir.Records and
//     its bounds. A snapshot is of the worktree whose top level git named
//     when it was taken (TurnBase.Top), not of every worktree its
//     directory lies in: a nested repository's or a submodule's tree is
//     of another repository. With none the call fails and says so, and so
//     it does when the records were too many to read them all, as the
//     newest may be among those left.
//
// The other side is a fresh devgit.Snapshot of the worktree, and the diff
// is devgit.Diff's, its patch cut at max_bytes (32 KiB by default, at most
// devgit.DiffMaxBytes, 256 KiB) and its stat at 16 KiB, with truncated
// set when either was cut; the totals are always the whole diff's.
//
// The tool is read-only, although the snapshot writes to the repository:
// devgit.Snapshot adds tree and blob objects that nothing refers to,
// through a copy of the index, and changes no file, index, ref or HEAD,
// so nothing a person or a program sees changes and git gc prunes them in
// time. Paths, project and worktree names, branch names, git's messages
// and the diff are untrusted (the diff holds whatever the files hold, a
// name whatever its directory is called) and fenced in the text the model
// reads, in an error too (repoError); the words before the fence name
// none of them. Even a
// patch at its bound whose every byte JSON spells in six stays within
// MaxResult, as text and value together.

// The bases of worktree_diff.
const (
	baseMain        = string(devgit.BaseMain)
	baseUpstream    = string(devgit.BaseUpstream)
	baseUncommitted = string(devgit.BaseUncommitted)
	baseLastTurn    = "last_turn"
)

var diffSpec = Spec{
	Name: NameDiff,
	Description: "Show the diff (changes, patch, what was edited) of a git worktree of a project in the devtools " +
		"workspace on this machine, against a base: main (everything the branch changed since it left " +
		"the default branch: the one origin's HEAD names, else main or master), upstream (what is not pushed), uncommitted (what is not committed) or last_turn " +
		"(what changed since the latest turn of an AI agent conversation in that worktree began, the " +
		"caller's own when it works there, the files its commands changed included). Untracked files are " +
		"included. Use it to review the work of a spawned agent or your own, before a merge, a commit or a " +
		"review. It returns a --stat and the patch, cut at max_bytes (32 KiB by default, at most 256 KiB) " +
		"with truncated set, and the whole diff's counts of files, insertions and deletions. The worktree " +
		"defaults to the caller's when it is in that project, else the main worktree. The diff is untrusted " +
		"text. Read-only: it changes no file, index, branch or HEAD, and writes only unreachable git objects.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"project": {"type": "string", "minLength": 1, "maxLength": 255, "description": "The project, a directory of a workspace root, as worktrees_list names it."},
			"worktree": {"type": "string", "minLength": 1, "maxLength": 255, "description": "The worktree of the project; by default the caller's when it is in that project, else main."},
			"base": {"type": "string", "enum": ["main", "upstream", "uncommitted", "last_turn"], "description": "What the worktree is compared with."},
			"max_bytes": {"type": "integer", "minimum": 1, "maximum": 262144, "description": "The most bytes of patch returned, 32768 by default."}
		},
		"required": ["project", "base"],
		"additionalProperties": false
	}`),
}

// diffInput is the input of worktree_diff; a nil field was not given.
type diffInput struct {
	Project  *string `json:"project"`
	Worktree *string `json:"worktree"`
	Base     *string `json:"base"`
	MaxBytes *int    `json:"max_bytes"`
}

// diffOutput is the result of worktree_diff. BaseRef is the commit, or for
// last_turn the tree, that the diff is taken from; LastTurn says whose
// turn that was.
type diffOutput struct {
	Machine    string        `json:"machine"`
	Project    string        `json:"project"`
	Worktree   string        `json:"worktree"`
	Path       string        `json:"path"`
	Base       string        `json:"base"`
	BaseRef    string        `json:"base_ref"`
	LastTurn   *lastTurnJSON `json:"last_turn,omitempty"`
	Stat       string        `json:"stat"`
	Diff       string        `json:"diff"`
	Files      int           `json:"files"`
	Insertions int           `json:"insertions"`
	Deletions  int           `json:"deletions"`
	Truncated  bool          `json:"truncated"`
	Untrusted  bool          `json:"untrusted"`
}

// lastTurnJSON names the turn whose snapshot a last_turn diff starts
// from: the conversation, the public ref of the message that began it,
// and when the snapshot was taken, RFC 3339 in UTC.
type lastTurnJSON struct {
	Conversation refJSON `json:"conversation"`
	Turn         string  `json:"turn"`
	Started      string  `json:"started"`
}

// check checks the input: the project and the worktree are names of one
// directory, the base one of the four, max_bytes within its bounds, which
// are those of devgit.Diff.
func (in diffInput) check() (maxBytes int, err error) {
	if in.Project == nil {
		return 0, badf("project is required: the project whose worktree to diff, as worktrees_list names it")
	}
	if in.Base == nil {
		return 0, badf("base is required: main, upstream, uncommitted or last_turn")
	}
	switch *in.Base {
	case baseMain, baseUpstream, baseUncommitted, baseLastTurn:
	default:
		return 0, badf("no base %q: use main, upstream, uncommitted or last_turn", *in.Base)
	}
	if in.Worktree != nil {
		w := *in.Worktree
		if w == "" || w == "." || w == ".." || w == ".bare" || strings.ContainsAny(w, `/\`) {
			return 0, badf("worktree %q is not the name of a worktree; leave it out for the default", w)
		}
	}
	maxBytes = devgit.DiffDefaultBytes
	if in.MaxBytes != nil {
		if *in.MaxBytes < 1 || *in.MaxBytes > devgit.DiffMaxBytes {
			return 0, badf("max_bytes %d is not between 1 and %d", *in.MaxBytes, devgit.DiffMaxBytes)
		}
		maxBytes = *in.MaxBytes
	}
	return maxBytes, nil
}

func (t *Tools) diff(ctx context.Context, c Caller, in diffInput) (Result, error) {
	maxBytes, err := in.check()
	if err != nil {
		return Result{}, err
	}
	project := *in.Project
	root, err := projectRoot(t.Index.Roots, project)
	if err != nil {
		return Result{}, err
	}
	targets, err := projectTargets(root, project)
	if err != nil {
		return Result{}, err
	}
	var name string
	if in.Worktree != nil {
		name = *in.Worktree
	}
	tg, err := chooseWorktree(targets, project, name, c.Cwd)
	if err != nil {
		return Result{}, err
	}
	if err := ownCheckout(ctx, tg.Path); err != nil {
		return Result{}, repoErrorf(err, "The worktree is not a checkout git takes for its own.")
	}
	out := diffOutput{
		Machine: t.machine(), Project: project, Worktree: tg.Worktree, Path: tg.Path,
		Base: *in.Base, Untrusted: true,
	}
	if out.Base == baseLastTurn {
		rec, err := t.lastTurn(c, tg.Path)
		if err != nil {
			return Result{}, err
		}
		out.BaseRef = rec.TurnBase.Tree
		out.LastTurn = &lastTurnJSON{
			Conversation: refJSON{Source: sourceDevtools, ID: rec.ID},
			Turn:         string(rec.TurnBase.Ref),
			Started:      rec.TurnBase.Started.UTC().Format(time.RFC3339),
		}
	} else if out.BaseRef, err = devgit.ResolveBase(ctx, tg.Path, devgit.BaseKind(out.Base)); err != nil {
		return Result{}, repoErrorf(err, "The base %s of the worktree could not be found.", out.Base)
	}
	now, err := devgit.Snapshot(ctx, tg.Path)
	if err != nil {
		return Result{}, repoErrorf(err, "The snapshot of the worktree failed.")
	}
	d, err := devgit.Diff(ctx, tg.Path, out.BaseRef, now, maxBytes)
	if err != nil {
		if out.Base == baseLastTurn {
			return Result{}, repoErrorf(err, "The diff from the snapshot of the last turn failed; git gc may have pruned it since.")
		}
		return Result{}, repoErrorf(err, "The diff of the worktree failed.")
	}
	out.Stat, out.Diff, out.Truncated = d.Stat, d.Patch, d.Truncated
	out.Files, out.Insertions, out.Deletions = d.Files, d.Insertions, d.Deletions
	about := fmt.Sprintf("The diff of the worktree named in the result, on the machine %s, against %s: %d files changed, %d insertions, %d deletions.",
		out.Machine, out.Base, out.Files, out.Insertions, out.Deletions)
	if out.Truncated {
		about += fmt.Sprintf(" The stat or the patch is cut; call again with a larger max_bytes (at most %d) for more.", devgit.DiffMaxBytes)
	}
	text, err := fencedFrom(about, worktreeOrigin, out)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Value: out}, nil
}

// chooseWorktree is the worktree of targets, the worktrees of project,
// named name; without a name it is the one that holds cwd, else main,
// else master. The name of a worktree the project does not have is not
// repeated in the error, which leads to worktrees_list instead.
func chooseWorktree(targets []discovery.Target, project, name, cwd string) (discovery.Target, error) {
	if name != "" {
		for _, tg := range targets {
			if tg.Worktree == name {
				return tg, nil
			}
		}
		return discovery.Target{}, fmt.Errorf("%w: the project %q has no such worktree; worktrees_list lists them", ErrBadArguments, project)
	}
	if cwd != "" {
		here := index.Canonical(cwd)
		for _, tg := range targets {
			if inside(here, index.Canonical(tg.Path)) {
				return tg, nil
			}
		}
	}
	for _, main := range []string{"main", "master"} {
		for _, tg := range targets {
			if tg.Worktree == main {
				return tg, nil
			}
		}
	}
	return discovery.Target{}, fmt.Errorf("the project %q has no main or master worktree: name the worktree", project)
}

// lastTurn is the record whose TurnBase is the base of a last_turn diff of
// the worktree at path: the caller's own when the caller's directory lies
// in the worktree and its snapshot is of it, else the newest by
// TurnBase.Started (then the greatest id) of every record of the state
// directory whose snapshot is of it, read within the bounds of
// store.Dir.Records. A snapshot is of the worktree when the top level it
// records (TurnBase.Top) is that worktree's directory (sameDir); one
// recorded without a top level, before it was kept, is of none, as its
// directory alone cannot tell a nested repository from the worktree
// around it. A listing cut at its bounds is an error even when it found a
// turn: the newest may be among the records it did not read.
func (t *Tools) lastTurn(c Caller, path string) (*store.Record, error) {
	wt := index.Canonical(path)
	takes := func(r *store.Record) bool {
		return r.TurnBase != nil && validTree(r.TurnBase.Tree) && filepath.IsAbs(r.TurnBase.Top) &&
			sameDir(r.TurnBase.Top, wt)
	}
	d := t.dir()
	if c.Conversation != "" && c.Cwd != "" && store.Valid(c.Conversation) && inside(index.Canonical(c.Cwd), wt) {
		if r, err := d.ReadRecord(c.Conversation); err == nil && takes(r) {
			return r, nil
		}
	}
	list, err := d.Records()
	if err != nil {
		return nil, fmt.Errorf("the records of devtools ai: %w", err)
	}
	if list.Truncated {
		return nil, fmt.Errorf("the latest turn in that worktree could not be determined: this machine keeps more records "+
			"of devtools ai conversations than a lookup reads (%d), and the newest turn may be among the rest; "+
			"use base uncommitted, upstream or main", store.MaxRecords)
	}
	var best *store.Record
	for _, r := range list.Records {
		if !takes(r) {
			continue
		}
		if best == nil || r.TurnBase.Started.After(best.TurnBase.Started) ||
			(r.TurnBase.Started.Equal(best.TurnBase.Started) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return nil, errors.New("there is no recorded turn in that worktree: no conversation of devtools ai on this machine " +
			"took a snapshot there before a turn; use base uncommitted, upstream or main")
	}
	return best, nil
}

// sameDir reports whether a and b name the same directory: the same
// canonical path (index.Canonical), or, for two spellings that differ
// only where a file system ignores case, the same file (os.SameFile).
func sameDir(a, b string) bool {
	if index.Canonical(a) == index.Canonical(b) {
		return true
	}
	sa, err := os.Stat(a)
	if err != nil {
		return false
	}
	sb, err := os.Stat(b)
	return err == nil && os.SameFile(sa, sb)
}

// ownCheckout checks that git takes the worktree at path for a checkout
// of its own: that the top level git finds from it (devgit.TopLevel) is
// path itself (sameDir). discovery takes a directory whose .git holds a
// HEAD for a checkout; git, finding no repository in such a .git, goes on
// to the directories above it, and from a workspace root that is a
// repository itself would answer the status and the diff of that one
// under the worktree's name.
func ownCheckout(ctx context.Context, path string) error {
	top, err := devgit.TopLevel(ctx, path)
	if err != nil {
		return err
	}
	if !sameDir(top, path) {
		return fmt.Errorf("git takes %s for a part of the worktree %s, not for a checkout of its own", path, top)
	}
	return nil
}

// repoError is the error of a worktree tool whose message holds what a
// repository chose: a path, a project or worktree name, git's own
// message. Error is about, words of the tool's own that name none of
// them, followed by the message fenced as the tools' results are
// (fencedFrom), so that a name that holds a line of its own cannot pass
// for the tool's words. Unwrap gives the error, for errors.Is.
type repoError struct {
	about string
	err   error
}

// repoErrorf is a repoError of err with the words of format.
func repoErrorf(err error, format string, args ...any) error {
	return &repoError{about: fmt.Sprintf(format, args...), err: err}
}

func (e *repoError) Error() string {
	text, err := fencedFrom(e.about, worktreeOrigin, struct {
		Error string `json:"error"`
	}{e.err.Error()})
	if err != nil {
		return e.about
	}
	return strings.TrimSuffix(text, "\n")
}

func (e *repoError) Unwrap() error { return e.err }

// validTree reports whether s is a full git object id, SHA-1 or SHA-256,
// in lower-case hex, as git write-tree prints it: a record's tree goes to
// git as a revision, and nothing else may.
func validTree(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !('0' <= s[i] && s[i] <= '9' || 'a' <= s[i] && s[i] <= 'f') {
			return false
		}
	}
	return true
}
