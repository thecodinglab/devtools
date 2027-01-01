package devgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/testkit"
)

// mergeWorld is a project with a feature branch: main and feature hold
// base.txt, and each its own commits on top.
type mergeWorld struct {
	t             *testing.T
	root          string
	main, feature string
	bare          string
	rewrites      bool // files may be written again, with what they held
}

const manyLines = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n"

func newMergeWorld(t *testing.T) *mergeWorld {
	t.Helper()
	root := t.TempDir()
	clone, err := Clone(root, createRemote(t, "main"), "widgets")
	if err != nil {
		t.Fatal(err)
	}
	w := &mergeWorld{t: t, root: root, main: clone.WorktreePath, bare: clone.BarePath}
	w.commit(w.main, "base", map[string]string{"base.txt": manyLines, ".gitignore": "*.log\n"})
	added, err := AddWorktreeContext(context.Background(), root, "widgets", "feature/x", "main")
	if err != nil {
		t.Fatal(err)
	}
	w.feature = added.WorktreePath
	return w
}

// parted is a world whose branch has two commits and whose main has moved
// on since, without a conflict.
func parted(t *testing.T) *mergeWorld {
	w := newMergeWorld(t)
	w.commit(w.feature, "first", map[string]string{"a.txt": "a\n"})
	w.commit(w.feature, "second", map[string]string{"b.txt": "b\n", "base.txt": strings.Replace(manyLines, "nine", "NINE", 1)})
	w.commit(w.main, "elsewhere", map[string]string{"c.txt": "c\n", "base.txt": strings.Replace(manyLines, "one", "ONE", 1)})
	return w
}

// content is what the files of a tree hold.
func content(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := treeFiles(t, dir)
	for path, all := range files {
		_, files[path], _ = strings.Cut(all, "\n")
	}
	return files
}

func (w *mergeWorld) commit(dir, message string, files map[string]string) {
	w.t.Helper()
	for name, content := range files {
		writeFile(w.t, filepath.Join(dir, name), content)
	}
	gitCmd(w.t, dir, "add", "-A")
	gitCmd(w.t, dir, "commit", "-q", "-m", message)
}

func (w *mergeWorld) config(key, value string) { gitCmd(w.t, w.main, "config", key, value) }

// hook installs a shell script as a hook of the repository.
func (w *mergeWorld) hook(name, script string) {
	w.t.Helper()
	path := filepath.Join(w.bare, "hooks", name)
	writeFile(w.t, path, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		w.t.Fatal(err)
	}
}

func (w *mergeWorld) request(style string) MergeRequest {
	r := MergeRequest{Root: w.root, Project: "widgets", Path: w.feature, Head: headOf(w.t, w.feature), Main: headOf(w.t, w.main), Style: style}
	if style == MergeSquash {
		r.Message = "All of it\n\n# with a line that is no comment\n"
	}
	return r
}

// written begins the entries of a picture that say when a file was written,
// and its mode.
const written = "written: "

// picture is everything of a project that somebody could see: the files of
// both trees, what git says of them, every ref, every worktree, and what
// lies in the git directory beside the objects.
func (w *mergeWorld) picture() map[string]string {
	w.t.Helper()
	p := map[string]string{}
	for name, dir := range map[string]string{"main": w.main, "feature": w.feature} {
		for path, all := range treeFiles(w.t, dir) {
			head, text, _ := strings.Cut(all, "\n")
			p[name+"/"+path] = text
			p[written+name+"/"+path] = head
		}
		p["status of "+name] = gitOut(w.t, dir, "status", "--porcelain=v2", "--branch", "--ignored")
		p["index of "+name] = gitOut(w.t, dir, "ls-files", "--stage")
	}
	p["refs"] = gitOut(w.t, w.main, "for-each-ref")
	p["worktrees"] = gitOut(w.t, w.main, "worktree", "list", "--porcelain")
	entries, err := os.ReadDir(w.bare)
	if err != nil {
		w.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		// the lock stays, the trash is emptied in the background, and git
		// rewrites its caches as it likes
		if e.Name() != mergeLockName && e.Name() != trashDirName {
			names = append(names, e.Name())
		}
	}
	p["git directory"] = strings.Join(names, " ")
	return p
}

func (w *mergeWorld) same(before map[string]string) {
	w.t.Helper()
	now := w.picture()
	for k, v := range before {
		if now[k] != v && !(w.rewrites && strings.HasPrefix(k, written)) {
			w.t.Errorf("%s changed from\n%s\nto\n%s", k, v, now[k])
		}
	}
	for k, v := range now {
		if _, ok := before[k]; !ok {
			w.t.Errorf("%s is new:\n%s", k, v)
		}
	}
}

func (w *mergeWorld) subjects(dir string) string {
	w.t.Helper()
	return strings.ReplaceAll(strings.TrimSpace(gitOut(w.t, dir, "log", "--format=%s")), "\n", ",")
}

// refused merges and wants it refused for reason, with nothing changed.
func (w *mergeWorld) refused(ctx context.Context, r MergeRequest, reason string) *MergeError {
	w.t.Helper()
	before := w.picture()
	report, err := MergeWorktree(ctx, r)
	var e *MergeError
	if !errors.As(err, &e) {
		w.t.Fatalf("the merge gave %+v, %v, want it refused as %s", report, err, reason)
	}
	if e.Reason != reason || e.Text == "" || len(e.Text) > saidBytes {
		w.t.Fatalf("refused as %s: %q, want %s", e.Reason, e.Text, reason)
	}
	w.same(before)
	return e
}

func (w *mergeWorld) merged(r MergeRequest) MergeReport {
	w.t.Helper()
	report, err := MergeWorktree(context.Background(), r)
	if err != nil {
		w.t.Fatal(err)
	}
	if got := headOf(w.t, w.main); got != report.Main {
		w.t.Fatalf("main is at %s, the report says %s", got, report.Main)
	}
	if out := gitOut(w.t, w.main, "status", "--porcelain", "--untracked-files=no"); out != "" {
		w.t.Fatalf("main is not clean:\n%s", out)
	}
	return report
}

func shorten(t *testing.T, d *time.Duration, to time.Duration) {
	old := *d
	*d = to
	t.Cleanup(func() { *d = old })
}

func TestARebasedMergeMovesMainAndTheBranchToTheSameCommits(t *testing.T) {
	w := parted(t)
	w.commit(w.feature, "third", map[string]string{"d.txt": "d\n"})
	writeFile(t, filepath.Join(w.feature, "build.log"), "ignored\n")
	// a branch in the middle of the commits, which rebase.updateRefs would
	// take along
	gitCmd(t, w.main, "branch", "stacked", "feature/x~1")
	stacked := gitOut(t, w.main, "rev-parse", "stacked")
	w.config("rebase.updateRefs", "true")
	r := w.request(MergeRebase)
	report := w.merged(r)
	if report.Commits != 3 || report.MainBranch != "main" || report.Branch != report.Main || report.Removed || report.Unfinished != nil {
		t.Fatalf("the report is %+v", report)
	}
	if got := w.subjects(w.main); got != "third,second,first,elsewhere,base,init" {
		t.Fatalf("main holds %s", got)
	}
	if got := headOf(t, w.feature); got != report.Main {
		t.Fatalf("the branch is at %s, want %s", got, report.Main)
	}
	if out := gitOut(t, w.feature, "status", "--porcelain", "--branch"); out != "## feature/x\n" {
		t.Fatalf("the worktree is %q", out)
	}
	if want := strings.NewReplacer("one", "ONE", "nine", "NINE").Replace(manyLines); content(t, w.feature)["base.txt"] != want {
		t.Fatal("the worktree does not hold what both sides changed")
	}
	if got := gitOut(t, w.main, "rev-parse", "stacked"); got != stacked {
		t.Fatal("another branch was moved")
	}
	if got := w.picture()["git directory"]; strings.Contains(got, mergeDirName) {
		t.Fatalf("the git directory holds %s", got)
	}
	if n := strings.Count(gitOut(t, w.main, "worktree", "list"), "\n"); n != 3 {
		t.Fatalf("git knows %d worktrees, want 3 with the bare one", n)
	}
}

func TestABranchOnTopOfMainIsMergedAsItIsWithoutSigning(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "first", map[string]string{"a.txt": "a\n"})
	w.config("commit.gpgsign", "true")
	w.config("gpg.program", "false")
	w.hook("pre-rebase", "exit 1")
	r := w.request(MergeRebase)
	report := w.merged(r)
	if report.Main != r.Head || report.Branch != r.Head || report.Commits != 1 || report.Unfinished != nil {
		t.Fatalf("the report is %+v, want the branch's own head %s", report, r.Head)
	}
}

func TestASquashIsOneCommitWithTheMessageAsItWasWritten(t *testing.T) {
	w := parted(t)
	w.config("commit.verbose", "true")
	r := w.request(MergeSquash)
	report := w.merged(r)
	if report.Commits != 1 || report.Unfinished != nil || headOf(t, w.feature) != report.Main {
		t.Fatalf("the report is %+v", report)
	}
	if got := gitOut(t, w.main, "log", "-1", "--format=%B"); got != r.Message+"\n" {
		t.Fatalf("the message is %q", got)
	}
	if got := w.subjects(w.main); got != "All of it,elsewhere,base,init" {
		t.Fatalf("main holds %s", got)
	}
}

func TestAMergeRemovesTheWorktreeAndItsBranchWhenAsked(t *testing.T) {
	for _, style := range []string{MergeRebase, MergeSquash} {
		t.Run(style, func(t *testing.T) {
			w := parted(t)
			w.config("branch.feature/x.description", "gone with it")
			writeFile(t, filepath.Join(w.feature, "build.log"), "ignored\n")
			r := w.request(style)
			r.Remove = true
			report := w.merged(r)
			if !report.Removed || report.Branch != "" || report.Unfinished != nil {
				t.Fatalf("the report is %+v", report)
			}
			if exists(w.feature) {
				t.Fatal("the worktree is still there")
			}
			if out := gitOut(t, w.main, "branch", "--list", "feature/x"); out != "" {
				t.Fatalf("the branch is still there: %s", out)
			}
			if out := gitOut(t, w.main, "worktree", "list"); strings.Contains(out, "feature") {
				t.Fatalf("git still knows the worktree:\n%s", out)
			}
			if out := gitOut(t, w.main, "config", "--list"); strings.Contains(out, "feature/x") {
				t.Fatal("the settings of the branch are still there")
			}
		})
	}
}

func TestAConflictNamesTheFilesAndTheirLinesAndChangesNothing(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "mine", map[string]string{
		"base.txt": "zero\n" + strings.NewReplacer("five", "FIVE", "six", "SIX", "ten\n", "ten\neleven\n").Replace(manyLines),
		"new.txt":  "mine\n",
	})
	gitCmd(t, w.feature, "rm", "-q", "README.md")
	w.commit(w.feature, "without a readme", nil)
	w.commit(w.main, "theirs", map[string]string{
		"base.txt":  strings.NewReplacer("two\n", "", "five", "cinq", "eight", "8\n8\n8").Replace(manyLines),
		"new.txt":   "theirs\n",
		"README.md": "changed\n",
	})
	plan, err := PlanMerge(context.Background(), w.root, "widgets", w.feature)
	if err != nil {
		t.Fatal(err)
	}
	want := []MergeConflict{
		{File: "README.md", Kind: "delete"},
		// FIVE and SIX, in the lines of the worktree's file, which begins
		// with zero
		{File: "base.txt", Kind: "content", Lines: [][2]int{{6, 7}}},
		{File: "new.txt", Kind: "add", Lines: [][2]int{{1, 1}}},
	}
	if !reflect.DeepEqual(plan.Conflicts, want) {
		t.Fatalf("the plan tells %+v, want %+v", plan.Conflicts, want)
	}
	for _, style := range []string{MergeRebase, MergeSquash} {
		e := w.refused(context.Background(), w.request(style), MergeConflicts)
		if !reflect.DeepEqual(e.Conflicts, want) {
			t.Errorf("%s tells %+v, want %+v", style, e.Conflicts, want)
		}
		if !strings.Contains(e.Text, "base.txt") {
			t.Errorf("%s says %q", style, e.Text)
		}
	}
}

// The branch as a whole merges, but its first commit does not.
func TestAConflictOfACommitInBetweenNamesItsFile(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "there", map[string]string{"base.txt": strings.Replace(manyLines, "five", "FIVE", 1)})
	w.commit(w.feature, "and back", map[string]string{"base.txt": manyLines})
	w.commit(w.main, "theirs", map[string]string{"base.txt": strings.Replace(manyLines, "five", "cinq", 1)})
	e := w.refused(context.Background(), w.request(MergeRebase), MergeConflicts)
	if want := []MergeConflict{{File: "base.txt", Kind: "content"}}; !reflect.DeepEqual(e.Conflicts, want) {
		t.Fatalf("it tells %+v, want %+v", e.Conflicts, want)
	}
}

func TestAHookThatRefusesChangesNothing(t *testing.T) {
	for _, c := range []struct{ hook, style string }{
		{"pre-rebase", MergeRebase}, {"pre-commit", MergeSquash}, {"commit-msg", MergeSquash}, {"prepare-commit-msg", MergeSquash},
	} {
		t.Run(c.hook, func(t *testing.T) {
			w := parted(t)
			w.hook(c.hook, "printf '\\033[31mno %s\\033[0m today\\n' "+c.hook+"; exit 3")
			e := w.refused(context.Background(), w.request(c.style), MergeHook)
			if !strings.Contains(e.Text, "no "+c.hook+" today") {
				t.Fatalf("it says %q", e.Text)
			}
		})
	}
	t.Run("without a word", func(t *testing.T) {
		w := parted(t)
		w.hook("pre-commit", "exit 3")
		e := w.refused(context.Background(), w.request(MergeSquash), MergeHook)
		if e.Text != "the hook pre-commit failed with status 3" {
			t.Fatalf("it says %q", e.Text)
		}
	})
	t.Run("at the end of a long output", func(t *testing.T) {
		w := parted(t)
		w.hook("pre-commit", "i=0; while [ $i -lt 3000 ]; do echo \"line $i\"; i=$((i+1)); done; echo the reason; exit 1")
		e := w.refused(context.Background(), w.request(MergeSquash), MergeHook)
		if !strings.HasSuffix(e.Text, "the reason") {
			t.Fatalf("it says %q", e.Text)
		}
	})
}

// Hooks that a tool generates into a relative core.hooksPath are not
// committed, so the temporary worktree lacks them.
func TestAHookThatIsNotCommittedStillRuns(t *testing.T) {
	w := parted(t)
	w.config("core.hooksPath", "made.log")
	path := filepath.Join(w.main, "made.log", "pre-commit")
	writeFile(t, path, "#!/bin/sh\necho made; exit 1\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if e := w.refused(context.Background(), w.request(MergeSquash), MergeHook); e.Text != "made" {
		t.Fatalf("it says %q", e.Text)
	}
}

// signer makes a program that git signs with, and sets it up.
func (w *mergeWorld) signer(script string) {
	w.t.Helper()
	path := filepath.Join(w.t.TempDir(), "signer")
	writeFile(w.t, path, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.config("commit.gpgsign", "true")
	w.config("gpg.program", path)
}

func TestASignatureThatFailsChangesNothing(t *testing.T) {
	for _, style := range []string{MergeRebase, MergeSquash} {
		t.Run(style, func(t *testing.T) {
			w := parted(t)
			w.signer("echo 'the agent refused' >&2; exit 2")
			e := w.refused(context.Background(), w.request(style), MergeSign)
			if !strings.Contains(e.Text, "the agent refused") {
				t.Fatalf("it says %q", e.Text)
			}
		})
	}
	t.Run("without a key", func(t *testing.T) {
		w := parted(t)
		w.config("commit.gpgsign", "true")
		w.config("gpg.format", "ssh")
		w.config("user.signingkey", filepath.Join(t.TempDir(), "none.pub"))
		w.refused(context.Background(), w.request(MergeSquash), MergeSign)
	})
}

func TestASignerThatWaitsForNobodyIsStopped(t *testing.T) {
	shorten(t, &signWait, 300*time.Millisecond)
	w := parted(t)
	pid := filepath.Join(t.TempDir(), "pid")
	w.signer("echo $$ > " + pid + "; sleep 600")
	start := time.Now()
	e := w.refused(context.Background(), w.request(MergeRebase), MergeSign)
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("it took %v", d)
	}
	if !strings.Contains(e.Text, "no answer within 300ms") {
		t.Fatalf("it says %q", e.Text)
	}
	b, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	fmt.Sscan(string(b), &n)
	if n == 0 || syscall.Kill(n, 0) == nil {
		t.Fatalf("the signer %d still runs", n)
	}
}

// A slow hook is no waiting signer, and every signature has its own time.
func TestTheTimeOfASignatureIsNotThatOfTheMerge(t *testing.T) {
	shorten(t, &signWait, 700*time.Millisecond)
	w := parted(t)
	w.commit(w.feature, "third", map[string]string{"d.txt": "d\n"})
	w.hook("prepare-commit-msg", "sleep 1")
	w.signer("sleep 0.3; cat > /dev/null; echo '[GNUPG:] SIG_CREATED D' >&2; printf -- '-----BEGIN PGP SIGNATURE-----\\n\\nx\\n-----END PGP SIGNATURE-----\\n'")
	report := w.merged(w.request(MergeRebase))
	if report.Commits != 3 {
		t.Fatalf("the report is %+v", report)
	}
	if out := gitOut(t, w.main, "cat-file", "commit", "HEAD"); !strings.Contains(out, "gpgsig ") {
		t.Fatalf("the commit is not signed:\n%s", out)
	}
}

func TestAMergeOfOtherHeadsThanTheUserSawIsRefused(t *testing.T) {
	w := parted(t)
	r := w.request(MergeRebase)
	w.commit(w.main, "later", map[string]string{"later.txt": "x\n"})
	w.refused(context.Background(), r, MergeMoved)
	r = w.request(MergeRebase)
	w.commit(w.feature, "later", map[string]string{"later2.txt": "x\n"})
	w.refused(context.Background(), r, MergeMoved)
}

// What happens while the commits are prepared is noticed before main is
// moved; a hook does it here.
func TestWhatChangesDuringThePreparationStopsTheMerge(t *testing.T) {
	clear := "unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_PREFIX; "
	for _, c := range []struct {
		name, script, reason string
	}{
		{"main moves", "git commit -q --allow-empty -m moved", MergeMoved},
		{"main is written in", "echo x >> base.txt", MergeBlocked},
		{"main leaves its branch", "git checkout -q --detach", MergeBlocked},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := parted(t)
			w.hook("prepare-commit-msg", clear+"[ -e "+w.root+"/once ] && exit 0; touch "+w.root+"/once; cd "+w.main+" && "+c.script)
			r := w.request(MergeSquash)
			feature, main := headOf(t, w.feature), headOf(t, w.main)
			_, err := MergeWorktree(context.Background(), r)
			var e *MergeError
			if !errors.As(err, &e) || e.Reason != c.reason {
				t.Fatalf("it gave %v, want %s", err, c.reason)
			}
			if headOf(t, w.feature) != feature {
				t.Fatal("the branch was moved")
			}
			if c.name != "main moves" && headOf(t, w.main) != main {
				t.Fatal("main was moved")
			}
			if w.subjects(w.main) != "elsewhere,base,init" && c.name != "main moves" {
				t.Fatalf("main holds %s", w.subjects(w.main))
			}
			if exists(filepath.Join(w.bare, mergeDirName)) {
				t.Fatal("the temporary worktree is still there")
			}
		})
	}
}

func TestATreeThatIsNotCleanBlocksTheMerge(t *testing.T) {
	ctx := context.Background()
	w := parted(t)
	writeFile(t, filepath.Join(w.main, "base.txt"), "written\n")
	w.refused(ctx, w.request(MergeRebase), MergeBlocked)
	gitCmd(t, w.main, "checkout", "-q", "base.txt")

	writeFile(t, filepath.Join(w.feature, "base.txt"), "written\n")
	w.refused(ctx, w.request(MergeRebase), MergeBlocked)
	gitCmd(t, w.feature, "checkout", "-q", "base.txt")

	// a file that git does not know: in the worktree somebody may have
	// forgotten it, in main it is only in the way when it has the name of a
	// new one, which git itself finds
	writeFile(t, filepath.Join(w.feature, "forgotten.txt"), "x\n")
	w.refused(ctx, w.request(MergeRebase), MergeBlocked)
	if err := os.Remove(filepath.Join(w.feature, "forgotten.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.main, "a.txt"), "not git's\n")
	if e := w.refused(ctx, w.request(MergeRebase), MergeBlocked); !strings.Contains(e.Text, "a.txt") {
		t.Fatalf("it says %q", e.Text)
	}
	if err := os.Rename(filepath.Join(w.main, "a.txt"), filepath.Join(w.main, "other.txt")); err != nil {
		t.Fatal(err)
	}

	gitCmd(t, w.feature, "checkout", "-q", "--detach")
	w.refused(ctx, w.request(MergeRebase), MergeBlocked)
	gitCmd(t, w.feature, "checkout", "-q", "feature/x")
	writeFile(t, filepath.Join(w.bare, "worktrees", "main", "CHERRY_PICK_HEAD"), headOf(t, w.main)+"\n")
	w.refused(ctx, w.request(MergeRebase), MergeBlocked)
	if err := os.Remove(filepath.Join(w.bare, "worktrees", "main", "CHERRY_PICK_HEAD")); err != nil {
		t.Fatal(err)
	}
	r := w.request(MergeRebase)
	r.Path, r.Head = w.main, r.Main
	w.refused(ctx, r, MergeBlocked)
	if report, err := MergeWorktree(ctx, w.request(MergeRebase)); err != nil || report.Unfinished != nil {
		t.Fatalf("with nothing in the way: %+v, %v", report, err)
	}
}

func TestAnAgentAtWorkBlocksTheMerge(t *testing.T) {
	w := parted(t)
	r := w.request(MergeRebase)
	var asked []string
	r.Busy = func(_ context.Context, dirs ...string) (string, error) {
		asked = dirs
		return "an agent works in feature-x", nil
	}
	if e := w.refused(context.Background(), r, MergeBlocked); e.Text != "an agent works in feature-x" {
		t.Fatalf("it says %q", e.Text)
	}
	if want := []string{canonicalPath(w.main), canonicalPath(w.feature)}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("asked about %v, want %v", asked, want)
	}
	r.Busy = func(context.Context, ...string) (string, error) { return "", errors.New("no server") }
	w.refused(context.Background(), r, MergeBlocked)
}

func TestARebaseRefusesMergeCommitsAndASquashTakesThem(t *testing.T) {
	w := parted(t)
	gitCmd(t, w.feature, "merge", "-q", "--no-edit", "main")
	w.refused(context.Background(), w.request(MergeRebase), MergeBlocked)
	if report := w.merged(w.request(MergeSquash)); report.Commits != 1 || report.Unfinished != nil {
		t.Fatalf("the report is %+v", report)
	}
}

func TestABranchThatMainHasIsNothingToMerge(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.main, "later", map[string]string{"c.txt": "c\n"})
	w.refused(context.Background(), w.request(MergeSquash), MergeBlocked)
	report := w.merged(w.request(MergeRebase))
	if report.Commits != 0 || report.Branch != headOf(t, w.main) {
		t.Fatalf("the report is %+v", report)
	}
	// the same change in another commit
	w.commit(w.feature, "same", map[string]string{"d.txt": "d\n"})
	w.commit(w.main, "same here", map[string]string{"d.txt": "d\n"})
	w.refused(context.Background(), w.request(MergeSquash), MergeBlocked)
}

func TestAProjectTakesOneMergeAtATime(t *testing.T) {
	shorten(t, &mergeLockWait, 100*time.Millisecond)
	w := parted(t)
	place, err := findMergePlace(context.Background(), w.root, "widgets", w.feature)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := place.lock(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	w.refused(context.Background(), w.request(MergeRebase), MergeBusy)
	unlock()
	w.merged(w.request(MergeRebase))
}

func TestAContextThatEndsDuringThePreparationChangesNothing(t *testing.T) {
	w := parted(t)
	w.hook("pre-commit", "sleep 600")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	e := w.refused(ctx, w.request(MergeSquash), MergeFailed)
	if !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("it gave %v", e)
	}
}

// git has the files in place before it moves the branch, so a hook that
// refuses the move leaves them behind; they are put back.
func TestMainThatCannotBeMovedGetsItsFilesBack(t *testing.T) {
	w := parted(t)
	w.rewrites = true
	writeFile(t, filepath.Join(w.main, "mine.txt"), "not git's\n")
	w.hook("reference-transaction", `[ "$1" = prepared ] && grep -q "refs/heads/main" && { echo main is closed; exit 1; }; exit 0`)
	e := w.refused(context.Background(), w.request(MergeRebase), MergeHook)
	if !strings.Contains(e.Text, "main is closed") {
		t.Fatalf("it says %q", e.Text)
	}
	if err := os.Remove(filepath.Join(w.bare, "hooks", "reference-transaction")); err != nil {
		t.Fatal(err)
	}
	// a git that holds main's index
	lock := filepath.Join(w.bare, "worktrees", "main", "index.lock")
	writeFile(t, lock, "")
	w.refused(context.Background(), w.request(MergeRebase), MergeBlocked)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	// and one that holds the branch, which git finds out last
	lock = filepath.Join(w.bare, "refs", "heads", "main.lock")
	writeFile(t, lock, "")
	w.refused(context.Background(), w.request(MergeRebase), MergeBlocked)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	w.merged(w.request(MergeRebase))
}

func TestAHookAfterTheMergeHoldsNobodyForLong(t *testing.T) {
	shorten(t, &postHookWait, 300*time.Millisecond)
	w := parted(t)
	w.hook("post-merge", "sleep 600")
	report := w.merged(w.request(MergeRebase))
	if report.Commits != 2 || report.Unfinished != nil {
		t.Fatalf("the report is %+v", report)
	}
}

// In all of these main is merged, the branch keeps what it had, and the
// report says which step is missing.
func TestAStepAfterTheMergeThatFailsIsToldAndLosesNothing(t *testing.T) {
	// afterMain runs script in the worktree once main has moved.
	afterMain := func(w *mergeWorld, script string) {
		w.hook("post-merge", "unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_PREFIX; cd "+w.feature+" && "+script)
	}
	t.Run("the worktree is written in where the reset would", func(t *testing.T) {
		w := parted(t)
		afterMain(w, "echo mine > base.txt")
		r := w.request(MergeRebase)
		report := w.merged(r)
		if len(report.Unfinished) != 1 || report.Unfinished[0].Step != "reset" || report.Unfinished[0].Text == "" || report.Branch != r.Head {
			t.Fatalf("the report is %+v", report)
		}
		if headOf(t, w.feature) != r.Head || content(t, w.feature)["base.txt"] != "mine\n" {
			t.Fatal("the branch or what was written is lost")
		}
	})
	t.Run("a new file has the name of one that comes", func(t *testing.T) {
		w := parted(t)
		afterMain(w, "echo mine > c.txt")
		r := w.request(MergeRebase)
		report := w.merged(r)
		if len(report.Unfinished) != 1 || report.Unfinished[0].Step != "reset" || headOf(t, w.feature) != r.Head {
			t.Fatalf("the report is %+v", report)
		}
		if content(t, w.feature)["c.txt"] != "mine\n" {
			t.Fatal("the new file is lost")
		}
	})
	t.Run("a new file elsewhere stays through the reset", func(t *testing.T) {
		w := parted(t)
		afterMain(w, "echo new > new.txt")
		report := w.merged(w.request(MergeRebase))
		if report.Unfinished != nil || headOf(t, w.feature) != report.Main || content(t, w.feature)["new.txt"] != "new\n" {
			t.Fatalf("the report is %+v", report)
		}
	})
	t.Run("a tracked file is written elsewhere", func(t *testing.T) {
		w := parted(t)
		afterMain(w, "echo mine > a.txt; echo new > new.txt")
		r := w.request(MergeRebase)
		report := w.merged(r)
		files := content(t, w.feature)
		if len(report.Unfinished) != 1 || report.Unfinished[0].Step != "reset" || report.Branch != r.Head || headOf(t, w.feature) != r.Head {
			t.Fatalf("the report is %+v", report)
		}
		if files["a.txt"] != "mine\n" || files["new.txt"] != "new\n" {
			t.Fatalf("the files are %v", files)
		}
	})
	t.Run("the branch gets another commit", func(t *testing.T) {
		w := parted(t)
		afterMain(w, "git commit -q --allow-empty -m late")
		for _, remove := range []bool{false, true} {
			r := w.request(MergeRebase)
			r.Remove = remove
			report := w.merged(r)
			steps := []string{"reset"}
			if remove {
				steps = []string{"remove", "reset"}
			}
			if len(report.Unfinished) != len(steps) || report.Unfinished[0].Step != steps[0] || report.Removed {
				t.Fatalf("the report is %+v", report)
			}
			if !strings.HasPrefix(w.subjects(w.feature), "late,") {
				t.Fatalf("the branch holds %s", w.subjects(w.feature))
			}
			w.commit(w.main, "again", map[string]string{"again.txt": fmt.Sprint(remove)})
			gitCmd(t, w.feature, "reset", "-q", "--hard", "main~1")
			w.commit(w.feature, "more", map[string]string{"more.txt": fmt.Sprint(remove)})
		}
	})
}

func TestACommitInTheLastInstantIsNotLostToTheReset(t *testing.T) {
	w := parted(t)
	place, err := findMergePlace(context.Background(), w.root, "widgets", w.feature)
	if err != nil {
		t.Fatal(err)
	}
	m := &merge{mergePlace: place, r: w.request(MergeRebase), branch: "feature/x", mainBranch: "main"}
	w.commit(w.feature, "late", map[string]string{"late.txt": "x\n"})
	late := headOf(t, w.feature)
	if err := m.moveBranch(context.Background(), m.r.Main); err == nil || !strings.Contains(err.Error(), late[:10]) {
		t.Fatalf("it says %v", err)
	}
	if headOf(t, w.feature) != late || content(t, w.feature)["late.txt"] != "x\n" {
		t.Fatal("the commit is lost")
	}
}

func TestAWorktreeInUseIsNotRemovedButItsBranchFollows(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(w *mergeWorld, r *MergeRequest)
	}{
		{"a file that is not committed", func(w *mergeWorld, r *MergeRequest) {
			r.IgnoreUntracked = true
			writeFile(w.t, filepath.Join(w.feature, "notes.txt"), "mine\n")
		}},
		{"an agent", func(w *mergeWorld, r *MergeRequest) {
			r.Busy = func(_ context.Context, dirs ...string) (string, error) {
				if len(dirs) == 1 {
					return "an agent works there", nil
				}
				return "", nil
			}
		}},
		{"a lock", func(w *mergeWorld, r *MergeRequest) { gitCmd(w.t, w.main, "worktree", "lock", w.feature) }},
		{"a worktree inside", func(w *mergeWorld, r *MergeRequest) {
			gitCmd(w.t, w.feature, "worktree", "add", "-q", "-b", "inner", filepath.Join(w.feature, "inner.log"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := parted(t)
			r := w.request(MergeRebase)
			r.Remove = true
			c.setup(w, &r)
			report := w.merged(r)
			if report.Removed || len(report.Unfinished) != 1 || report.Unfinished[0].Step != "remove" || report.Branch != report.Main {
				t.Fatalf("the report is %+v", report)
			}
			if headOf(t, w.feature) != report.Main {
				t.Fatal("the branch did not follow")
			}
		})
	}
}

// mergeKilledHelper merges as its arguments say; its test kills it.
const mergeKilledHelper = "mergekilled"

func helperMergeKilled(args []string) int {
	_, err := MergeWorktree(context.Background(), MergeRequest{
		Root: args[0], Project: "widgets", Path: args[1], Head: args[2], Main: args[3], Style: MergeSquash, Message: "x",
	})
	fmt.Println(err)
	return 0
}

// The git of a merge that is killed is not in its group and lives on, here
// in a hook: it must neither keep what is left from being removed nor
// change anything when it goes on.
func TestWhatAKilledMergeLeftIsRemovedByTheNextPlanOrMerge(t *testing.T) {
	for _, next := range []string{"plan", "merge"} {
		t.Run(next, func(t *testing.T) {
			w := parted(t)
			before := w.picture()
			in, on := filepath.Join(w.root, "in-the-hook"), filepath.Join(w.root, "go-on")
			w.hook("pre-commit", "echo $$ > "+in+"; while [ ! -e "+on+" ]; do sleep 0.05; done")
			r := w.request(MergeSquash)
			cmd := exec.Command(os.Args[0])
			argv, env := testkit.HelperCommand(mergeKilledHelper, r.Root, r.Path, r.Head, r.Main)
			cmd.Path, cmd.Args, cmd.Env = argv[0], argv, append(os.Environ(), env...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var hook int
			for until := time.Now().Add(30 * time.Second); hook == 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("the hook did not run")
				}
				b, _ := os.ReadFile(in)
				fmt.Sscan(string(b), &hook)
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
			group, err := syscall.Getpgid(hook)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
			if !exists(filepath.Join(w.bare, mergeDirName)) {
				t.Fatal("nothing was left, so this tests nothing")
			}
			// a new file: the shell still reads the old one
			if err := os.Remove(filepath.Join(w.bare, "hooks", "pre-commit")); err != nil {
				t.Fatal(err)
			}
			w.hook("pre-commit", "exit 0")
			if next == "plan" {
				if _, err := PlanMerge(context.Background(), w.root, "widgets", w.feature); err != nil {
					t.Fatal(err)
				}
				w.same(before)
			} else {
				w.merged(r)
				before = w.picture()
			}
			if err := syscall.Kill(-group, 0); err != nil {
				t.Fatalf("the git of the killed merge is gone, so this tests nothing: %v", err)
			}
			writeFile(t, on, "")
			for until := time.Now().Add(30 * time.Second); syscall.Kill(-group, 0) == nil; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("the git of the killed merge does not end")
				}
			}
			w.same(before)
			if n := strings.Count(gitOut(t, w.main, "worktree", "list"), "\n"); n != 3 || exists(filepath.Join(w.bare, mergeDirName)) {
				t.Fatalf("git knows %d worktrees, want 3", n)
			}
		})
	}
}

func TestAPlanTellsWhatAMergeWouldDo(t *testing.T) {
	w := parted(t)
	before := w.picture()
	plan, err := PlanMerge(context.Background(), w.root, "widgets", w.feature)
	if err != nil {
		t.Fatal(err)
	}
	w.same(before)
	if len(plan.Commits) != 2 || plan.Commits[0].Subject != "second" || plan.Commits[1].Subject != "first" ||
		plan.Commits[0].Commit != plan.Head || plan.Commits[0].Author == "" || time.Since(time.UnixMilli(plan.Commits[0].At)).Abs() > time.Hour {
		t.Fatalf("the commits are %+v", plan.Commits)
	}
	plan.Commits = nil
	want := MergePlan{
		Branch: "feature/x", Head: headOf(t, w.feature), MainBranch: "main", MainPath: canonicalPath(w.main), Main: headOf(t, w.main),
		Base: strings.TrimSpace(gitOut(t, w.main, "rev-parse", "main~1")), Count: 2, Behind: 1, Files: 3, Additions: 3, Deletions: 1,
		SuggestedMessage: "feature/x\n\n* first\n* second",
	}
	if !reflect.DeepEqual(plan, want) {
		t.Fatalf("the plan is\n%+v, want\n%+v", plan, want)
	}

	writeFile(t, filepath.Join(w.main, "base.txt"), "x\n")
	writeFile(t, filepath.Join(w.main, "untracked.txt"), "x\n")
	writeFile(t, filepath.Join(w.feature, "base.txt"), "x\n")
	writeFile(t, filepath.Join(w.feature, "untracked.txt"), "x\n")
	gitCmd(t, w.main, "checkout", "-q", "--detach")
	plan, err = PlanMerge(context.Background(), w.root, "widgets", w.feature)
	if err != nil || plan.MainChanges != 1 || plan.Changes != 2 || !plan.MainDetached || plan.MainBranch != "" {
		t.Fatalf("the plan is %+v, %v", plan, err)
	}
	if plan, err = PlanMerge(context.Background(), w.root, "widgets", w.main); err != nil || !plan.IsMain || plan.Count != 0 {
		t.Fatalf("the plan of main is %+v, %v", plan, err)
	}
}

func TestThePlanOfOneCommitOffersItsMessage(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "Subject\n\nBody of it.", map[string]string{"a.txt": "a\n"})
	plan, err := PlanMerge(context.Background(), w.root, "widgets", w.feature)
	if err != nil || plan.SuggestedMessage != "Subject\n\nBody of it." {
		t.Fatalf("it offers %q, %v", plan.SuggestedMessage, err)
	}
}

func TestAPlainRepositoryMergesItsLinkedWorktree(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "plain")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "init", "-q", "-b", "trunk")
	w := &mergeWorld{t: t, root: root, main: repo, feature: filepath.Join(t.TempDir(), "side"), bare: filepath.Join(repo, ".git")}
	w.commit(repo, "base", map[string]string{"base.txt": manyLines})
	gitCmd(t, repo, "worktree", "add", "-q", "-b", "side", w.feature)
	w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n"})
	w.commit(repo, "theirs", map[string]string{"b.txt": "b\n"})
	r := w.request(MergeRebase)
	r.Project, r.Remove = "plain", true
	report := w.merged(r)
	if report.MainBranch != "trunk" || !report.Removed || exists(w.feature) {
		t.Fatalf("the report is %+v", report)
	}
}

func TestAPathThatIsNoWorktreeOfTheProjectIsRefused(t *testing.T) {
	w, other := parted(t), parted(t)
	if err := os.Mkdir(filepath.Join(w.feature, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other.feature, filepath.Join(w.feature, "sub"), w.root, filepath.Join(w.root, "none")} {
		r := w.request(MergeRebase)
		r.Path = path
		if _, err := MergeWorktree(context.Background(), r); err == nil {
			t.Errorf("merged %s", path)
		}
		if _, err := PlanMerge(context.Background(), w.root, "widgets", path); err == nil {
			t.Errorf("planned %s", path)
		}
	}
}

// The editor is that of the user, who sits at the terminal; the bounds of a
// merge from afar do not hold there.
func TestAtTheTerminalASquashOpensTheEditor(t *testing.T) {
	shorten(t, &signWait, 100*time.Millisecond)
	w := parted(t)
	seen := filepath.Join(t.TempDir(), "seen")
	editor := filepath.Join(t.TempDir(), "editor")
	writeFile(t, editor, "#!/bin/sh\ncp \"$1\" "+seen+"\necho written by hand > \"$1\"\n")
	if err := os.Chmod(editor, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_EDITOR", editor)
	w.signer("sleep 0.5; cat > /dev/null; echo '[GNUPG:] SIG_CREATED D' >&2; printf -- '-----BEGIN PGP SIGNATURE-----\\n\\nx\\n-----END PGP SIGNATURE-----\\n'")
	if _, err := MergeWorktreeToMain(context.Background(), w.root, "widgets", "feature-x", MergeOptions{Squash: true, Terminal: true}); err != nil {
		t.Fatal(err)
	}
	if got := w.subjects(w.main); got != "written by hand,elsewhere,base,init" {
		t.Fatalf("main holds %s", got)
	}
	if b, _ := os.ReadFile(seen); !strings.Contains(string(b), "Squashed commit of the following") {
		t.Fatalf("the editor began with %q", b)
	}
	// an editor that is left without a message
	writeFile(t, editor, "#!/bin/sh\n: > \"$1\"\n")
	w.commit(w.feature, "more", map[string]string{"more.txt": "x\n"})
	before := w.picture()
	if _, err := MergeWorktreeToMain(context.Background(), w.root, "widgets", "feature-x", MergeOptions{Squash: true, Terminal: true}); err == nil {
		t.Fatal("merged without a message")
	}
	w.same(before)
}

func TestTheMergeCommandsWordsOfAConflict(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "mine", map[string]string{"base.txt": "mine\n"})
	w.commit(w.main, "theirs", map[string]string{"base.txt": "theirs\n"})
	before := w.picture()
	for _, squash := range []bool{false, true} {
		_, err := MergeWorktreeToMain(context.Background(), w.root, "widgets", "feature-x", MergeOptions{Squash: squash, Terminal: true})
		if err == nil || !strings.Contains(err.Error(), "cleanly onto main; run devtools rebase in "+w.feature) {
			t.Fatalf("squash %v gave %v", squash, err)
		}
		w.same(before)
	}
}

func TestTheLinesOfAConflictAreThoseOfTheBranch(t *testing.T) {
	const m, h = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	merged := "a\n<<<<<<< " + m + "\nx\n=======\ny\nz\n>>>>>>> " + h + "\nb\n<<<<<<< not a marker\n<<<<<<< " + m + "\nq\n=======\n>>>>>>> " + h + "\nc\n"
	side, places := branchSide(merged, m, h)
	if side != "a\ny\nz\nb\n<<<<<<< not a marker\nc\n" || !reflect.DeepEqual(places, [][2]int{{2, 3}, {6, 5}}) {
		t.Fatalf("branchSide = %q, %v", side, places)
	}
	moves := readMoves("@@ -0,0 +1,2 @@\n+n\n+m\n@@ -4 +5,0 @@\n-x\n@@ -6,2 +6,3 @@ f\n")
	for n, want := range map[int]int{1: 3, 3: 5, 5: 6, 6: 6, 8: 9} {
		if got := moves.line(n, false); got != want {
			t.Errorf("line %d is at %d, want %d", n, got, want)
		}
	}
	if got := moves.line(7, true); got != 8 {
		t.Errorf("the end of the last hunk is at %d, want 8", got)
	}
}
