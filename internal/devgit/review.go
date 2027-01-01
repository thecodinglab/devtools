package devgit

import "context"

// What devtools phone, and later devtools merge, ask of a worktree: its
// changes file by file, what a merge would do, and a merge that is
// prepared away from both trees (docs/mobile-plan.md, section 6,
// "Merging"). The functions are declared as types, so that their callers
// can be built and tested without git: WorktreeReview is a ReviewFunc,
// PlanMerge a PlanFunc and MergeWorktree a MergeFunc.

// ReviewFunc returns what worktree holds beside its base, uncommitted and
// untracked files included: the diff from the base (ResolveBaseRef) to a
// Snapshot of the worktree, with renames found. file limits it to one path
// of an earlier Review, "" does not. max bounds Patch in bytes, as in Diff.
type ReviewFunc func(ctx context.Context, worktree string, base BaseKind, file string, max int) (Review, error)

// Review is the changes of a worktree. Files are all of them, up to the
// 2,000 first by path, Omitted counting the rest; Patch is git's unified
// diff with three lines of context, whole files only: one whose part does
// not fit max is left out of it, and is marked Truncated, unless it is the
// one that was asked for, whose part is cut at a line end. With a file
// asked for, Files holds that one alone, or none when it has no change any
// more; the totals are of the whole diff all the same.
type Review struct {
	Ref, Commit string // of the base
	Files       []ReviewFile
	Omitted     int
	Additions   int // of all files, the omitted ones too
	Deletions   int
	Patch       string
}

// ReviewFile is one changed file. Op is git's letter: A, D, M, R (T, a
// change of type, is M).
type ReviewFile struct {
	Path, OldPath string // OldPath of a rename only
	Op            byte
	Additions     int
	Deletions     int
	Binary        bool
	Truncated     bool
	Patch         string // its part of Review.Patch, "" when left out

	typeChange bool // git's T, which its patch has as two parts
}

// PlanFunc says what merging the branch of the worktree at path into the
// project's main branch would do. It changes neither tree, nor any ref,
// nor leaves a worktree behind.
type PlanFunc func(ctx context.Context, root, project, path string) (MergePlan, error)

// MergePlan is that. Everything that stands in the way is in it, but for
// the agents that work there, which git does not know.
type MergePlan struct {
	Branch           string // "" for a detached HEAD
	Head             string
	MainBranch       string
	MainPath         string
	Main             string
	Base             string
	Commits          []MergeCommit // the newest first, at most 200
	Count            int
	Behind           int
	Files            int
	Additions        int
	Deletions        int
	MainChanges      int  // uncommitted files in the checkout of main
	Changes          int  // and in the worktree, untracked ones included
	MainDetached     bool // the checkout of main is on no branch
	IsMain           bool // path is the checkout of main itself
	MergeCommits     bool // the branch holds merges, which a rebase would drop
	MainOperation    bool // a rebase, merge or cherry-pick is under way in the checkout of main
	Operation        bool // and in the worktree
	Conflicts        []MergeConflict
	SuggestedMessage string
}

// MergeCommit is one commit; At is its commit time in unix ms.
type MergeCommit struct {
	Commit, Subject, Author string
	At                      int64
}

// MergeConflict is one file that does not merge. Kind is content, delete,
// rename, binary or add; Lines are the places in the worktree's version,
// from 1, both ends included, at most 100 of them; none are told for a
// kind other than content and add, nor for a very large file.
type MergeConflict struct {
	File  string
	Kind  string
	Lines [][2]int
}

// The styles of a merge.
const (
	MergeRebase = "rebase"
	MergeSquash = "squash"
)

// MergeFunc merges as MergeRequest says. It prepares the commits in a
// temporary worktree, publishes them with one fast-forward of main, and
// then finishes the branch. It returns a *MergeError when main was not
// changed; then neither tree, neither branch nor any other ref is changed,
// and no temporary worktree is left. Whatever goes wrong after main has
// moved is in MergeReport.Unfinished and no error.
//
// A project takes one merge at a time, held by a lock in its git
// directory. ctx is looked at until main is about to move and no longer
// after.
type MergeFunc func(ctx context.Context, r MergeRequest) (MergeReport, error)

// MergeRequest is one merge.
type MergeRequest struct {
	Root, Project, Path string
	Head, Main          string // the heads the user saw: full object names
	Style               string // MergeRebase, MergeSquash
	Message             string // of the squashed commit, at most 64 KiB
	Remove              bool   // remove the worktree and its branch afterwards
	// Busy is asked just before main is moved, and again before the
	// worktree is removed, whether an agent works in one of the
	// directories: a word about it, or "". An error counts as busy.
	// Without it nobody is asked.
	Busy func(ctx context.Context, dirs ...string) (string, error)
	// Terminal says that a person sits at this process's terminal: git
	// prepares the commits in the foreground, so that a signer or a hook
	// can ask there, without the limits a merge from afar has, and a squash
	// without a Message opens the editor on git's own proposal.
	Terminal bool
	// IgnoreUntracked lets a worktree with files git does not know merge
	// all the same. They stay where they are, and keep the worktree from
	// being removed.
	IgnoreUntracked bool
}

// MergeReport is a merge that was done.
type MergeReport struct {
	MainBranch string
	Main       string // its new head
	Branch     string // the new head of the branch, "" when it was removed
	Commits    int
	Removed    bool
	Unfinished []MergeStep
}

// MergeStep is a step after the merge that failed: "reset" (the branch
// keeps its old commits) or "remove".
type MergeStep struct{ Step, Text string }

// The reasons of a MergeError, which are also the codes the phone is told
// (phonewire.CodeMoved and on).
const (
	MergeMoved     = "moved"   // a head is not the one of the request
	MergeBlocked   = "blocked" // a tree is not clean, an agent works, an operation is under way
	MergeConflicts = "conflict"
	MergeHook      = "hook"
	MergeSign      = "sign"
	MergeBusy      = "busy" // another merge of the project runs
	// MergeFailed is any other reason: git could not start, the disk is
	// full, the context ended. It is proto.CodeInternal.
	MergeFailed = "internal"
)

// MergeError is a merge that did not happen. Text is what git or the hook
// said, at most 4 KiB.
type MergeError struct {
	Reason    string
	Text      string
	Conflicts []MergeConflict // of MergeConflicts
	err       error           // what it comes from, a context's end say
}

func (e *MergeError) Error() string { return e.Text }

func (e *MergeError) Unwrap() error { return e.err }
