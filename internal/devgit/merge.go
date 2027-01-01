package devgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Merging a worktree's branch into the project's main branch without ever
// leaving a mess (docs/mobile-plan.md, section 6). A merge has three steps:
//
//   - prepare: the new commits are made in a temporary worktree, so that a
//     conflict, a hook or a signature that fails is seen by nobody but the
//     caller. A branch that sits on top of main already needs no new
//     commits, so nothing is prepared, and nothing is signed;
//   - publish: the heads and the trees are looked at once more, and main is
//     moved to the new commits with one fast-forward;
//   - finish: the branch follows with git reset --keep, or its worktree is
//     removed.
//
// Until main is about to move, the only things a merge writes are objects
// nobody points at, and the temporary worktree, which lives in a directory
// of its own inside the repository's git directory. That directory belongs
// to whoever holds the project's lock, so what a killed merge left there is
// removed by the next one, and by the next PlanMerge.

const (
	// mergeDirName holds the temporary worktree of a merge, inside the git
	// directory that all worktrees of the project share.
	mergeDirName = "devtools-merge"
	// mergeLockName is the file beside it whose lock the merge holds.
	mergeLockName = "devtools-merge.lock"
	// mergeMessageBytes bounds the message of a squash: 64 KiB.
	mergeMessageBytes = 64 << 10
	// planMaxCommits is the most commits a MergePlan lists.
	planMaxCommits = 200
	// planCommitBytes bounds the listing of them; a subject longer than
	// planSubjectBytes is cut.
	planCommitBytes  = 1 << 20
	planSubjectBytes = 1 << 10
)

// The time limits of a merge; variables so that a test can shorten them.
var (
	// signWait is how long one signature may take. A signer may ask for a
	// touch or a passphrase, and nobody may be there to give it: 60 s is
	// enough for somebody who is.
	signWait = 60 * time.Second
	// postHookWait is how long the hooks may take that run once main has
	// moved (post-merge). They can stop nothing any more, but would hold
	// the caller: 60 s.
	postHookWait = 60 * time.Second
	// mergeLockWait is how long a merge waits for the project's lock,
	// which a PlanMerge that cleans up holds for a moment: 2 s.
	mergeLockWait = 2 * time.Second
	// finishWait bounds the steps after main has moved, but for its hooks.
	finishWait = 2 * time.Minute
)

// mergeConfig is what the gits of a merge run with ahead of their command.
// Each setting keeps something of the user's configuration from reaching
// beyond the temporary worktree, or from hiding that something is wrong:
//   - rebase.updateRefs would move other branches that point into the
//     commits that are rebased;
//   - rebase.autoStash and merge.autoStash would move aside what somebody
//     writes at that very moment, where the merge is to be refused;
//   - rerere may resolve a conflict but stops all the same, and then no
//     file says that there was one;
//   - housekeeping that git starts at the end would be killed halfway.
var mergeConfig = []string{
	"-c", "rebase.updateRefs=false", "-c", "rebase.autoStash=false", "-c", "merge.autoStash=false",
	"-c", "rerere.enabled=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
}

// mergePlace is where a merge happens: the worktree and the checkout of
// main, each as git names it (symbolic links resolved), with its own git
// directory, and the git directory they share.
type mergePlace struct {
	project          string
	path, gitDir     string
	mainPath, mainGD string
	common           string
	isMain           bool
}

// findMergePlace finds the place of the worktree at path, which must be the
// top of a worktree of the project's repository. The checkout of main is
// the worktree main or master of a bare-layout project, and the directory
// itself of a plain repository.
func findMergePlace(ctx context.Context, root, project, path string) (mergePlace, error) {
	if err := validateName(project, "project"); err != nil {
		return mergePlace{}, err
	}
	p := mergePlace{project: project}
	projectPath := filepath.Join(root, project)
	main := projectPath
	if exists(filepath.Join(projectPath, bareDirName)) {
		var err error
		if _, main, err = mainWorktree(root, project); err != nil {
			return mergePlace{}, err
		}
	} else if info, err := os.Stat(filepath.Join(projectPath, ".git")); err != nil || !info.IsDir() {
		return mergePlace{}, fmt.Errorf("no repository in %s", projectPath)
	}
	var err error
	if p.mainPath, p.mainGD, p.common, err = gitDirs(ctx, main); err != nil {
		return mergePlace{}, err
	}
	var common string
	if p.path, p.gitDir, common, err = gitDirs(ctx, path); err != nil {
		return mergePlace{}, err
	}
	if common != p.common {
		return mergePlace{}, fmt.Errorf("%s is not a worktree of %s", path, project)
	}
	p.isMain = p.path == p.mainPath
	return p, nil
}

// gitDirs is the top of the worktree at path, which path must be, its own
// git directory and the one it shares with the repository's other
// worktrees, all with symbolic links resolved.
func gitDirs(ctx context.Context, path string) (top, own, common string, err error) {
	out, err := gitSmall(ctx, path, nil, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", "", "", err
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 3 {
		return "", "", "", fmt.Errorf("git does not say where the worktree %s is", path)
	}
	top, own, common = canonicalPath(lines[0]), canonicalPath(lines[1]), canonicalPath(lines[2])
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", "", err
	}
	if a, err1 := os.Stat(abs); err1 == nil {
		if b, err2 := os.Stat(top); err2 == nil && os.SameFile(a, b) {
			return top, own, common, nil
		}
	}
	return "", "", "", fmt.Errorf("%s is not the top of a worktree", path)
}

// treeState is what a merge asks of a checkout.
type treeState struct {
	branch    string // "" for a detached HEAD
	head      string
	changes   int
	operation bool
}

// stateOf reads the state of the checkout at path, whose git directory is
// gitDir. With untracked its changes count the files git does not know.
func stateOf(ctx context.Context, path, gitDir string, untracked bool) (treeState, error) {
	var s treeState
	out, err := gitSmall(ctx, path, nil, "branch", "--show-current")
	if err != nil {
		return s, err
	}
	s.branch = strings.TrimSpace(out)
	if s.head, err = revParseCommit(ctx, path, "HEAD"); err != nil {
		if ctx.Err() != nil {
			return s, err
		}
		return s, fmt.Errorf("%s has no commit yet", path)
	}
	files := "--untracked-files=no"
	if untracked {
		files = "--untracked-files=normal"
	}
	if s.changes, err = gitLines(ctx, path, "status", "--porcelain", files); err != nil {
		return s, err
	}
	s.operation = operationIn(gitDir)
	return s, nil
}

// operationIn says whether git has something under way in the worktree of
// this git directory: a rebase, a merge, a cherry-pick, a revert or git am.
func operationIn(gitDir string) bool {
	for _, name := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer"} {
		if exists(filepath.Join(gitDir, name)) {
			return true
		}
	}
	return false
}

// PlanMerge is the PlanFunc of the program.
func PlanMerge(ctx context.Context, root, project, path string) (MergePlan, error) {
	p, err := findMergePlace(ctx, root, project, path)
	if err != nil {
		return MergePlan{}, err
	}
	p.sweep()
	main, err := stateOf(ctx, p.mainPath, p.mainGD, false)
	if err != nil {
		return MergePlan{}, err
	}
	work, err := stateOf(ctx, p.path, p.gitDir, true)
	if err != nil {
		return MergePlan{}, err
	}
	plan := MergePlan{
		Branch: work.branch, Head: work.head,
		MainBranch: main.branch, MainPath: p.mainPath, Main: main.head,
		MainChanges: main.changes, Changes: work.changes,
		MainDetached: main.branch == "", IsMain: p.isMain,
		MainOperation: main.operation, Operation: work.operation,
	}
	if plan.Base, err = commonAncestor(ctx, p.path, main.head, work.head); err != nil {
		return MergePlan{}, err
	}
	out, err := gitSmall(ctx, p.path, nil, "rev-list", "--left-right", "--count", main.head+"..."+work.head)
	if err != nil {
		return MergePlan{}, err
	}
	if _, err := fmt.Sscan(out, &plan.Behind, &plan.Count); err != nil {
		return MergePlan{}, fmt.Errorf("unexpected count of commits: %q", strings.TrimSpace(out))
	}
	if plan.Count == 0 {
		return plan, nil
	}
	if plan.Commits, err = commitsBetween(ctx, p.path, main.head, work.head); err != nil {
		return MergePlan{}, err
	}
	if plan.MergeCommits, err = holdsMerges(ctx, p.path, main.head, work.head); err != nil {
		return MergePlan{}, err
	}
	if out, err = gitSmall(ctx, p.path, nil, "diff", "--no-ext-diff", "--no-textconv", "-M", "--shortstat", plan.Base, work.head, "--"); err != nil {
		return MergePlan{}, err
	}
	if plan.Files, plan.Additions, plan.Deletions, err = parseShortstat(out); err != nil {
		return MergePlan{}, err
	}
	if plan.Conflicts, err = conflictsOf(ctx, p.path, main.head, work.head); err != nil {
		return MergePlan{}, err
	}
	plan.SuggestedMessage, err = suggestMessage(ctx, p.path, plan)
	return plan, err
}

// commonAncestor is where two commits parted; it is an error when they
// share no history, as such branches cannot be merged here.
func commonAncestor(ctx context.Context, dir, a, b string) (string, error) {
	out, err := gitSmall(ctx, dir, nil, "merge-base", a, b)
	if ctx.Err() != nil {
		return "", err
	}
	base, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if err != nil || base == "" {
		return "", errors.New("the branch and main have no commit in common")
	}
	return base, nil
}

// holdsMerges says whether a merge commit is among those of head that main
// has not.
func holdsMerges(ctx context.Context, dir, main, head string) (bool, error) {
	out, err := gitSmall(ctx, dir, nil, "rev-list", "--merges", "--max-count=1", main+".."+head)
	return strings.TrimSpace(out) != "", err
}

// commitsBetween lists the commits of head that main has not, the newest
// first, at most planMaxCommits.
func commitsBetween(ctx context.Context, dir, main, head string) ([]MergeCommit, error) {
	out, cut, err := gitBounded(ctx, dir, nil, planCommitBytes, "log", "-z", "--topo-order", "--no-show-signature",
		"--max-count="+strconv.Itoa(planMaxCommits), "--format=%H%x1f%ct%x1f%an%x1f%s", main+".."+head, "--")
	if err != nil {
		return nil, err
	}
	records := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if cut {
		records = records[:len(records)-1] // its end is missing
	}
	var commits []MergeCommit
	for _, rec := range records {
		f := strings.SplitN(rec, "\x1f", 4)
		if len(f) != 4 {
			return nil, fmt.Errorf("unexpected line of git log: %q", rec)
		}
		at, err := unixMs(f[1])
		if err != nil {
			return nil, fmt.Errorf("unexpected time of a commit: %q", f[1])
		}
		commits = append(commits, MergeCommit{Commit: f[0], At: at, Author: cutText(f[2], planSubjectBytes), Subject: cutText(f[3], planSubjectBytes)})
	}
	return commits, nil
}

// cutText is s as valid UTF-8 of at most max bytes.
func cutText(s string, max int) string {
	if len(s) > max {
		s = s[:max]
	}
	return strings.TrimSpace(strings.ToValidUTF8(s, ""))
}

// suggestMessage is the message a squash is offered with: that of the only
// commit, or the branch's name and the subjects, the oldest first.
func suggestMessage(ctx context.Context, dir string, plan MergePlan) (string, error) {
	if plan.Count == 1 {
		out, _, err := gitBounded(ctx, dir, nil, mergeMessageBytes, "log", "--no-show-signature", "--max-count=1", "--format=%B", plan.Head, "--")
		return cutText(out, mergeMessageBytes), err
	}
	var b strings.Builder
	b.WriteString(plan.Branch + "\n\n")
	if more := plan.Count - len(plan.Commits); more > 0 {
		fmt.Fprintf(&b, "* %d older commits\n", more)
	}
	for _, c := range slices.Backward(plan.Commits) {
		if b.Len()+len(c.Subject)+3 > mergeMessageBytes {
			break
		}
		b.WriteString("* " + c.Subject + "\n")
	}
	return strings.TrimSpace(b.String()), nil
}

// errLocked is a lock that another merge holds.
var errLocked = errors.New("another merge of the project is under way")

// lock takes the project's lock, waiting for it no longer than wait. It
// belongs to the open file, so it ends with this process however that ends;
// git does not inherit it.
func (p mergePlace) lock(ctx context.Context, wait time.Duration) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(p.common, mergeLockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	until := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		if !time.Now().Before(until) {
			f.Close()
			return nil, errLocked
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// sweep removes what a merge that was killed left behind, unless a merge
// is under way.
func (p mergePlace) sweep() {
	if !exists(filepath.Join(p.common, mergeDirName)) {
		return
	}
	if unlock, err := p.lock(context.Background(), 0); err == nil {
		p.removeTemporary()
		unlock()
	}
}

// removeTemporary removes the directory of the temporary worktrees, and
// what git recorded of them. Only the holder of the lock may call it. The
// files go through the trash, like those of any worktree, since a checkout
// may be large.
func (p mergePlace) removeTemporary() {
	dir := filepath.Join(p.common, mergeDirName)
	for name, path := range p.records() {
		if within(path, dir) {
			_ = os.RemoveAll(filepath.Join(p.common, "worktrees", name))
		}
	}
	if err := os.Remove(dir); err == nil || errors.Is(err, os.ErrNotExist) {
		return
	}
	if os.Rename(dir, trashPath(p.common, "merge")) != nil {
		_ = os.RemoveAll(dir)
	}
	emptyTrash(p.common)
}

// records are the linked worktrees git knows of: their directories, by the
// names git gave them.
func (p mergePlace) records() map[string]string {
	entries, err := os.ReadDir(filepath.Join(p.common, "worktrees"))
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, e := range entries {
		admin := filepath.Join(p.common, "worktrees", e.Name())
		dotGit, err := readSmall(filepath.Join(admin, "gitdir"))
		if err != nil || dotGit == "" {
			continue
		}
		if !filepath.IsAbs(dotGit) {
			dotGit = filepath.Join(admin, dotGit)
		}
		// its parent may be gone, whose links can then not be resolved
		path := filepath.Dir(filepath.Clean(dotGit))
		if real := canonicalPath(path); real != path {
			path = real
		} else if real := canonicalPath(filepath.Dir(path)); real != filepath.Dir(path) {
			path = filepath.Join(real, filepath.Base(path))
		}
		out[e.Name()] = path
	}
	return out
}

// within says whether path is dir or lies below it.
func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// merge is one merge under way.
type merge struct {
	mergePlace
	r          MergeRequest
	branch     string // of the worktree
	mainBranch string
	traces     int
	moving     bool // git was started to move main
}

// MergeWorktree is the MergeFunc of the program.
func MergeWorktree(ctx context.Context, r MergeRequest) (MergeReport, error) {
	report, moving, err := mergeWorktree(ctx, r)
	if err == nil {
		return report, nil
	}
	var me *MergeError
	if !errors.As(err, &me) {
		me = &MergeError{Reason: MergeFailed, Text: err.Error(), err: err}
	}
	if ctx.Err() != nil && !moving {
		me = &MergeError{Reason: MergeFailed, Text: "the merge was stopped before anything was changed", err: ctx.Err()}
	}
	return MergeReport{}, me
}

// mergeWorktree is MergeWorktree with any error. moving says that main was
// about to move, so that the error is about that and not the end of ctx.
func mergeWorktree(ctx context.Context, r MergeRequest) (report MergeReport, moving bool, err error) {
	switch {
	case r.Style != MergeRebase && r.Style != MergeSquash:
		return MergeReport{}, false, fmt.Errorf("unknown style of a merge: %q", r.Style)
	case !isObjectName(r.Head) || !isObjectName(r.Main):
		return MergeReport{}, false, errors.New("a merge needs the full names of both heads")
	case len(r.Message) > mergeMessageBytes:
		return MergeReport{}, false, fmt.Errorf("the message is longer than %d bytes", mergeMessageBytes)
	case r.Style == MergeSquash && !r.Terminal && strings.TrimSpace(r.Message) == "":
		return MergeReport{}, false, errors.New("a squash needs a message")
	}
	place, err := findMergePlace(ctx, r.Root, r.Project, r.Path)
	if err != nil {
		return MergeReport{}, false, err
	}
	m := &merge{mergePlace: place, r: r}
	if m.isMain {
		return MergeReport{}, false, blocked("%s is the checkout of main itself", m.path)
	}
	unlock, err := m.lock(ctx, mergeLockWait)
	if errors.Is(err, errLocked) {
		return MergeReport{}, false, &MergeError{Reason: MergeBusy, Text: err.Error()}
	}
	if err != nil {
		return MergeReport{}, false, err
	}
	defer unlock()
	// now what an earlier merge left that was killed, later this one's
	m.removeTemporary()
	defer m.removeTemporary()
	if err := m.check(ctx); err != nil {
		return MergeReport{}, false, err
	}
	tip, err := m.prepare(ctx)
	m.removeTemporary()
	if err != nil {
		return MergeReport{}, false, err
	}
	report = MergeReport{MainBranch: m.mainBranch, Main: tip, Branch: r.Head}
	out, err := gitSmall(ctx, m.mainPath, nil, "rev-list", "--count", r.Main+".."+tip)
	if err != nil {
		return MergeReport{}, false, err
	}
	if report.Commits, err = strconv.Atoi(strings.TrimSpace(out)); err != nil {
		return MergeReport{}, false, fmt.Errorf("unexpected count of commits: %q", strings.TrimSpace(out))
	}
	if err := m.publish(ctx, tip); err != nil {
		return MergeReport{}, m.moving, err
	}
	m.finish(context.WithoutCancel(ctx), tip, &report)
	return report, true, nil
}

// isObjectName says whether s is the full name of an object, SHA-1 or
// SHA-256.
func isObjectName(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

func blocked(format string, a ...any) error {
	return &MergeError{Reason: MergeBlocked, Text: fmt.Sprintf(format, a...)}
}

// check looks whether the merge may go on: both heads are those of the
// request, on the branches the merge began with, both trees are clean and
// nothing is under way in them.
func (m *merge) check(ctx context.Context) error {
	main, err := stateOf(ctx, m.mainPath, m.mainGD, false)
	if err != nil {
		return err
	}
	work, err := stateOf(ctx, m.path, m.gitDir, !m.r.IgnoreUntracked)
	if err != nil {
		return err
	}
	mainName := filepath.Base(m.mainPath)
	switch {
	case main.operation:
		return blocked("a rebase, a merge or a cherry-pick is under way in the %s worktree", mainName)
	case work.operation:
		return blocked("a rebase, a merge or a cherry-pick is under way in the worktree")
	case main.branch == "":
		return blocked("%s worktree is on a detached HEAD; check out its branch before merging", mainName)
	case work.branch == "":
		return blocked("the worktree is on a detached HEAD; check out its branch before merging")
	}
	if m.branch == "" {
		m.branch, m.mainBranch = work.branch, main.branch
	}
	switch {
	case main.branch != m.mainBranch || main.head != m.r.Main:
		return &MergeError{Reason: MergeMoved, Text: moved(m.mainBranch, m.r.Main, main)}
	case work.branch != m.branch || work.head != m.r.Head:
		return &MergeError{Reason: MergeMoved, Text: moved(m.branch, m.r.Head, work)}
	case work.changes > 0:
		return blocked("worktree has uncommitted changes; commit or stash them before merging")
	case main.changes > 0:
		return blocked("main worktree has uncommitted changes; commit or stash them before merging")
	}
	return nil
}

func moved(branch, head string, now treeState) string {
	if now.branch != branch {
		return fmt.Sprintf("the worktree of %s is on %q now", branch, now.branch)
	}
	return fmt.Sprintf("%s has moved since, from %.10s to %.10s", branch, head, now.head)
}

// run is a git of the merge that may start hooks and signers.
func (m *merge) run(ctx context.Context, g watchedGit, args ...string) *gitFailure {
	m.traces++
	g.trace = filepath.Join(m.common, mergeDirName, strconv.Itoa(m.traces)+".trace")
	if err := os.MkdirAll(filepath.Dir(g.trace), 0o700); err != nil {
		return &gitFailure{err: err}
	}
	return g.run(ctx, slices.Concat(mergeConfig, args)...)
}

// publish moves main to tip. ctx is looked at until git is started and no
// longer: from then on main has either moved or not. An error means that it
// has not, and that its checkout is as it was.
func (m *merge) publish(ctx context.Context, tip string) error {
	if m.r.Busy != nil {
		// before the heads and the trees, since asking may take a while
		if word, err := m.r.Busy(ctx, m.mainPath, m.path); err != nil {
			return blocked("whether an agent works there cannot be known: %v", err)
		} else if word != "" {
			return blocked("%s", word)
		}
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	if tip == m.r.Main {
		return nil // main has all of it
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after := context.WithoutCancel(ctx)
	g := watchedGit{dir: m.mainPath, env: []string{"GIT_REFLOG_ACTION=merge " + m.branch}}
	if !m.r.Terminal {
		g.limits.hook = postHookWait
	}
	m.moving = true
	// a file main ignores may hold what is nowhere else, and git would
	// write over it by default
	failed := m.run(after, g, "merge", "--ff-only", "--no-overwrite-ignore", "--quiet", tip)
	now, err := revParseCommit(after, m.mainPath, "HEAD")
	if err == nil && now == tip || err != nil && failed == nil {
		return nil // whatever a hook said after it
	}
	if err != nil {
		return fmt.Errorf("whether %s was moved cannot be told: %w: %w", m.mainBranch, failed, err)
	}
	// git refuses as a whole, before it writes anything, but for one case:
	// the files are in place when the branch is moved, and that can fail (a
	// hook reference-transaction, a lock on the branch). The checkout was
	// clean and nothing but git has written since, so what differs is git's.
	if now == m.r.Main {
		if n, err := gitLines(after, m.mainPath, "status", "--porcelain", "--untracked-files=no"); err != nil || n > 0 {
			if _, err := gitSmall(after, m.mainPath, nil, "read-tree", "-m", "-u", tip, m.r.Main); err != nil {
				return fmt.Errorf("%s was not moved, but its files were, and could not be put back: %w", m.mainBranch, err)
			}
		}
	}
	if failed == nil {
		return fmt.Errorf("%s was not moved, though git says so", m.mainBranch)
	}
	if now != m.r.Main {
		return &MergeError{Reason: MergeMoved, Text: moved(m.mainBranch, m.r.Main, treeState{branch: m.mainBranch, head: now})}
	}
	if failed.culprit == nil {
		// git says what is in the way: a file it does not know and would
		// have to overwrite, a lock another git holds
		return &MergeError{Reason: MergeBlocked, Text: failed.Error(), err: failed.err}
	}
	return m.failure(failed)
}

// failure tells a git that failed as the reason of a merge that did not
// happen.
func (m *merge) failure(f *gitFailure) error {
	e := &MergeError{Reason: MergeFailed, Text: f.Error(), err: f.err}
	c := f.culprit
	switch {
	case c == nil:
		// a key that cannot be read, say: no signer ran
		if strings.Contains(f.said, "failed to write commit object") {
			e.Reason = MergeSign
		}
	case c.kind == kindSign:
		e.Reason = MergeSign
		if !c.ended {
			e.Text = join(fmt.Sprintf("the commit could not be signed: the signer gave no answer within %v, it may wait for somebody at the machine", signWait), f.said)
		}
	default:
		e.Reason = MergeHook
		if !c.ended {
			e.Text = join(fmt.Sprintf("the hook %s did not end in time", c.hook), f.said)
		} else if f.said == "" {
			e.Text = fmt.Sprintf("the hook %s failed with status %d", c.hook, c.code)
		}
	}
	return e
}

func join(a, b string) string {
	if b == "" {
		return a
	}
	return cutText(a+"\n"+b, saidBytes)
}

// finish brings the branch to tip, or removes its worktree. main is merged:
// nothing here is an error of the merge.
func (m *merge) finish(ctx context.Context, tip string, report *MergeReport) {
	ctx, cancel := context.WithTimeout(ctx, finishWait)
	defer cancel()
	unfinished := func(step string, err error) {
		report.Unfinished = append(report.Unfinished, MergeStep{Step: step, Text: err.Error()})
	}
	if m.r.Remove {
		removed, err := m.remove(ctx)
		report.Removed = removed
		if err != nil {
			unfinished("remove", err)
		}
		if removed {
			if err == nil {
				report.Branch = ""
			}
			return
		}
	}
	// a worktree that stays has its branch moved, also when it should have
	// been removed
	if err := m.reset(ctx, tip); err != nil {
		unfinished("reset", err)
		return
	}
	report.Branch = tip
}

// reset moves the branch, its index and its files to tip, unless somebody
// has changed something there in the meantime. Files git does not know stay;
// where one stands in the way, nothing is changed.
func (m *merge) reset(ctx context.Context, tip string) error {
	if tip == m.r.Head {
		return nil
	}
	if file, err := ignoredInTheWay(ctx, m.path, m.r.Head, tip); err != nil {
		return err
	} else if file != "" {
		return fmt.Errorf("%s has a file now that would write over %s, which git does not know in the worktree", m.mainBranch, file)
	}
	// last, since git reset takes what was added to the index out of it
	if err := m.stillThere(ctx); err != nil {
		return err
	}
	return m.moveBranch(ctx, tip)
}

// moveBranch is reset once the worktree was found where it should be.
func (m *merge) moveBranch(ctx context.Context, tip string) error {
	if _, err := gitSmall(ctx, m.path, nil, slices.Concat(mergeConfig, []string{"reset", "--keep", "--quiet", tip})...); err != nil {
		return err
	}
	// git reset takes the branch from wherever it is. A commit that was made
	// in the last instant is where ORIG_HEAD says, and gets its branch back.
	before, err := revParseCommit(ctx, m.path, "ORIG_HEAD")
	if err != nil || before == m.r.Head {
		return nil
	}
	if _, err := gitSmall(ctx, m.path, nil, slices.Concat(mergeConfig, []string{"reset", "--keep", "--quiet", before})...); err != nil {
		return fmt.Errorf("%s got the commit %s while it was moved, which is not in it any more: %w", m.branch, before, err)
	}
	return fmt.Errorf("%s got a new commit, %.10s, and was left there", m.branch, before)
}

// stillThere says whether the worktree is on its branch at the head that
// was merged, with no tracked file changed and nothing added to its index,
// as it was when main moved.
func (m *merge) stillThere(ctx context.Context) error {
	now, err := stateOf(ctx, m.path, m.gitDir, false)
	if err != nil {
		return err
	}
	if now.operation {
		return errors.New("a rebase, a merge or a cherry-pick is under way in the worktree")
	}
	if now.branch != m.branch || now.head != m.r.Head {
		return errors.New(moved(m.branch, m.r.Head, now))
	}
	if now.changes > 0 {
		return errors.New("files in the worktree were changed or added since")
	}
	return nil
}

// remove removes the worktree and then its branch, and never by force: a
// file that is not committed, an agent, a lock, a new commit, a submodule or
// another worktree inside keep it. removed says that the worktree is gone;
// err is then about the branch.
func (m *merge) remove(ctx context.Context) (removed bool, err error) {
	if m.r.Busy != nil {
		if word, err := m.r.Busy(ctx, m.path); err != nil {
			return false, fmt.Errorf("whether an agent works there cannot be known: %w", err)
		} else if word != "" {
			return false, errors.New(word)
		}
	}
	if err := m.stillThere(ctx); err != nil {
		return false, err
	}
	n, err := gitLines(ctx, m.path, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	if n > 0 {
		return false, errors.New("the worktree has files that are not committed")
	}
	admins := filepath.Join(m.common, "worktrees")
	if filepath.Dir(m.gitDir) != admins {
		return false, fmt.Errorf("%s is not a linked worktree", m.path)
	}
	if exists(filepath.Join(m.gitDir, "locked")) {
		return false, fmt.Errorf("%s is locked; unlock it with git worktree unlock first", m.path)
	}
	if holds, err := holdsSubmodule(ctx, m.path, m.gitDir); err != nil {
		return false, err
	} else if holds {
		return false, errors.New("the worktree has a submodule in it, whose commits and changes would be lost")
	}
	for _, path := range m.records() {
		if path != m.path && within(path, m.path) && exists(path) {
			return false, fmt.Errorf("the worktree holds another one, %s", path)
		}
	}
	// as RemoveWorktree does: into the trash, which is instant on the same
	// disk, and on another disk by git
	if os.Rename(m.path, trashPath(m.common, filepath.Base(m.path))) == nil {
		defer emptyTrash(m.common)
		if err := os.RemoveAll(m.gitDir); err != nil {
			return true, err
		}
	} else if _, err := gitSmall(ctx, m.mainPath, nil, "worktree", "remove", "--end-of-options", m.path); err != nil {
		return false, err
	}
	return true, deleteBranchAt(ctx, m.common, m.branch, m.r.Head)
}
