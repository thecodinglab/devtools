package phonewire

// The methods about a whole worktree. A path is the worktree's own, as the
// catalog names it, of a configured root; anything else is CodeNoWorktree.

// WorktreeDiff is the request worktree.diff: what the worktree holds beside
// its base, files not yet committed or added included. File, a path of an
// earlier reply, asks for that file alone, for one that came without its
// hunks.
type WorktreeDiff struct {
	Path string `json:"path"`
	Base string `json:"base,omitempty"` // a Base constant; "": BaseMain
	File string `json:"file,omitempty"`
}

// The bases of a diff (devgit.BaseKind).
const (
	BaseMain        = "main"        // where the branch left the project's main branch
	BaseUpstream    = "upstream"    // where it left its upstream
	BaseUncommitted = "uncommitted" // HEAD
)

// The bounds of a diff.
const (
	MaxDiffFiles = 2000
	MaxDiffPatch = 256 << 10 // bytes of git's patch that are read
	MaxDiffLine  = 2 << 10   // bytes of one line; a longer one is cut
)

// WorktreeDiffReply is the ok of worktree.diff. The totals are of the whole
// diff, whatever Files leaves out.
type WorktreeDiffReply struct {
	Base      DiffBase   `json:"base"`
	Files     []DiffFile `json:"files"`
	Omitted   int        `json:"omitted,omitempty"` // files beyond MaxDiffFiles
	Additions int        `json:"additions"`
	Deletions int        `json:"deletions"`
}

// DiffBase is what the diff was made against.
type DiffBase struct {
	Kind   string `json:"kind"`   // a Base constant
	Ref    string `json:"ref"`    // "main", "origin/feature", "HEAD"
	Commit string `json:"commit"` // the full object name
}

// DiffFile is one file. Op is an Op constant. Binary: it has no hunks.
// Truncated: some or all of its hunks were left out for MaxDiffPatch; ask
// for the file alone.
type DiffFile struct {
	Path      string     `json:"path"`
	OldPath   string     `json:"old_path,omitempty"` // of OpRename
	Op        string     `json:"op"`
	Additions int        `json:"additions"`
	Deletions int        `json:"deletions"`
	Binary    bool       `json:"binary,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
	Hunks     []DiffHunk `json:"hunks,omitempty"`
}

// What happened to a file.
const (
	OpAdd    = "add"
	OpDelete = "delete"
	OpModify = "modify"
	OpRename = "rename" // with or without a change
)

// DiffHunk is one hunk; Section is what git found to name it, a function
// say.
type DiffHunk struct {
	OldStart int        `json:"old_start"`
	OldLines int        `json:"old_lines"`
	NewStart int        `json:"new_start"`
	NewLines int        `json:"new_lines"`
	Section  string     `json:"section,omitempty"`
	Lines    []DiffLine `json:"lines"`
}

// DiffLine is one line, without its line feed. Old and New are its numbers
// in the two files, from 1, 0 where it is in one only.
type DiffLine struct {
	Op    string     `json:"op"` // LineContext, LineAdd, LineDelete
	Old   int        `json:"old,omitempty"`
	New   int        `json:"new,omitempty"`
	Text  string     `json:"text"`
	Spans []DiffSpan `json:"spans,omitempty"` // the highlighting: sorted, apart from each other
	// Emph are the parts that changed against the paired line of the other
	// side; their Class is "".
	Emph []DiffSpan `json:"emph,omitempty"`
}

// The Op of a DiffLine.
const (
	LineContext = " "
	LineAdd     = "+"
	LineDelete  = "-"
)

// DiffSpan is a range of the bytes of the UTF-8 of Text, Start included and
// End not. Class is how it is drawn: the word of a role of internal/ui and
// what syntax.Style adds, in this order and apart by a space: "accent",
// "strong bold", "accent italic", "ink underline". Unknown words are
// ignored; bytes in no span are drawn as ink.
type DiffSpan struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Class string `json:"class,omitempty"`
}

// The words of DiffSpan.Class, those of ui.RoleInk, RoleStrong, RoleMuted,
// RoleComment, RoleAccent, RoleWarning, RoleError, and the attributes.
const (
	ClassInk       = "ink"
	ClassStrong    = "strong"
	ClassMuted     = "muted"
	ClassComment   = "comment"
	ClassAccent    = "accent"
	ClassWarning   = "warning"
	ClassError     = "error"
	ClassBold      = "bold"
	ClassItalic    = "italic"
	ClassUnderline = "underline"
)

// WorktreePlan is the request worktree.plan: what merging the worktree's
// branch into the project's main branch would do. It changes nothing that
// anybody sees.
type WorktreePlan struct {
	Path string `json:"path"`
}

// MaxPlanCommits bounds WorktreePlanReply.Commits.
const MaxPlanCommits = 200

// WorktreePlanReply is the ok of worktree.plan. Head and Main are what a
// worktree.merge must name. A merge is possible with no Blockers and no
// Conflicts.
type WorktreePlanReply struct {
	Project    string `json:"project"`
	Branch     string `json:"branch,omitempty"` // "" for a detached HEAD, which blocks
	Head       string `json:"head"`             // the full object name
	MainBranch string `json:"main_branch"`
	MainPath   string `json:"main_path"`
	Main       string `json:"main"`
	Base       string `json:"base"` // where the two parted
	// Commits are those of the branch that main has not, the newest first,
	// at most MaxPlanCommits; Count is all of them. Behind counts those
	// main has and the branch has not.
	Commits   []PlanCommit `json:"commits"`
	Count     int          `json:"count"`
	Behind    int          `json:"behind"`
	Files     int          `json:"files"`
	Additions int          `json:"additions"`
	Deletions int          `json:"deletions"`
	Blockers  []Blocker    `json:"blockers,omitempty"`
	Conflicts []Conflict   `json:"conflicts,omitempty"`
	// Message is a proposal for a squash: the subject and body of the only
	// commit, else the branch's name and the subjects.
	Message string `json:"message"`
}

// PlanCommit is one commit.
type PlanCommit struct {
	Commit  string `json:"commit"` // the full object name
	Subject string `json:"subject"`
	Author  string `json:"author"`
	At      int64  `json:"at"` // unix ms, of the commit
}

// Blocker is one thing that stands in the way. Kind is a Block constant;
// Style, when set, names the only style it blocks. Text says it in words,
// for a kind the app does not know.
type Blocker struct {
	Kind  string `json:"kind"`
	Style string `json:"style,omitempty"`
	Path  string `json:"path,omitempty"`
	Count int    `json:"count,omitempty"` // of files
	Text  string `json:"text"`
	// of BlockAgent
	Conversation string `json:"conversation,omitempty"`
	Pane         string `json:"pane,omitempty"`
	Title        string `json:"title,omitempty"`
	Status       string `json:"status,omitempty"` // proto.StatusWorking, StatusBlocked
	Since        int64  `json:"since,omitempty"`  // unix ms
}

// The kinds of a Blocker.
const (
	BlockMainDirty     = "main-dirty"     // the checkout of main holds what is not committed
	BlockWorktreeDirty = "worktree-dirty" // the worktree does
	BlockAgent         = "agent"          // an agent works, or waits for an answer, in either
	BlockDetached      = "detached"       // either is on no branch
	BlockMain          = "main"           // the path is the checkout of main itself
	BlockMergeCommits  = "merge-commits"  // the branch holds merges, which a rebase drops; StyleRebase only
	BlockNothing       = "nothing"        // main has all of the branch
	BlockOperation     = "operation"      // a rebase, merge or cherry-pick is under way in either
	BlockUnknown       = "unknown"        // no server could say whether an agent works there
)

// Conflict is one file both changed. Lines are the places in the branch's
// version, the file that lies in the worktree, from 1 and both ends
// included, empty for a file that one side deleted, renamed or holds as
// binary (Kind).
type Conflict struct {
	File  string      `json:"file"`
	Kind  string      `json:"kind"` // "content", "delete", "rename", "binary", "add"
	Lines []LineRange `json:"lines,omitempty"`
}

// LineRange is a range of lines.
type LineRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// The styles of a merge.
const (
	StyleRebase = "rebase"
	StyleSquash = "squash"
)

// MaxMergeMessage bounds WorktreeMerge.Message.
const MaxMergeMessage = 64 << 10

// WorktreeMerge is the request worktree.merge. Head and Main are the heads
// of the plan the user confirmed: when either has moved, nothing happens
// (CodeMoved). A repeat of a merge that was done, the same path, heads and
// style, gets the reply of the first with Repeated.
type WorktreeMerge struct {
	Path    string `json:"path"`
	Head    string `json:"head"`
	Main    string `json:"main"`
	Style   string `json:"style"`             // StyleRebase, StyleSquash
	Message string `json:"message,omitempty"` // required by StyleSquash
	Remove  bool   `json:"remove,omitempty"`  // remove the worktree and its branch afterwards
}

// WorktreeMergeReply is the ok of worktree.merge: main is merged, whatever
// Unfinished says. An err means that nothing anybody sees was changed.
type WorktreeMergeReply struct {
	Main       string       `json:"main"`             // the new head of main
	Branch     string       `json:"branch,omitempty"` // the new head of the branch, "" when it was removed
	Commits    int          `json:"commits"`          // that main gained
	Removed    bool         `json:"removed,omitempty"`
	Unfinished []Unfinished `json:"unfinished,omitempty"`
	Repeated   bool         `json:"repeated,omitempty"`
}

// Unfinished is what could not be done after main had been merged.
type Unfinished struct {
	Step string `json:"step"` // StepReset, StepRemove
	Text string `json:"text"`
}

// The steps after a merge.
const (
	StepReset  = "reset"  // the branch still holds its old commits
	StepRemove = "remove" // the worktree or its branch is still there
)

func (WorktreeDiff) Type() string  { return MethodWorktreeDiff }
func (WorktreePlan) Type() string  { return MethodWorktreePlan }
func (WorktreeMerge) Type() string { return MethodWorktreeMerge }
