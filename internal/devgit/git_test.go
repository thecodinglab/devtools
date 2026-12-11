package devgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProjectNameFromURL(t *testing.T) {
	tests := map[string]string{
		"https://github.com/acme/widgets.git": "widgets",
		"git@github.com:acme/widgets.git":     "widgets",
		"ssh://git@example.com/acme/tool":     "tool",
		"/tmp/local/repo.git":                 "repo",
	}
	for input, want := range tests {
		if got := ProjectNameFromURL(input); got != want {
			t.Fatalf("ProjectNameFromURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestWorktreeName(t *testing.T) {
	tests := map[string]string{
		"main":                    "main",
		"origin/main":             "main",
		"refs/heads/feature/test": "feature-test",
		"feature/nested/branch":   "feature-nested-branch",
	}
	for input, want := range tests {
		if got := WorktreeName(input); got != want {
			t.Fatalf("WorktreeName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCloneCreatesBareRepoAndMainWorktree(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")

	result, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}
	if result.Worktree != "main" {
		t.Fatalf("worktree = %q, want main", result.Worktree)
	}
	assertExists(t, filepath.Join(root, "widgets", ".bare", "HEAD"))
	assertExists(t, filepath.Join(root, "widgets", "main", "README.md"))

	fetch := gitOut(t, filepath.Join(root, "widgets"), "--git-dir", filepath.Join(root, "widgets", ".bare"), "config", "--get-all", "remote.origin.fetch")
	if strings.TrimSpace(fetch) != "+refs/heads/*:refs/remotes/origin/*" {
		t.Fatalf("unexpected fetch refspec: %q", fetch)
	}
}

func TestMigratePreservesCheckoutAsDefaultWorktree(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	repo := filepath.Join(root, "widgets")
	gitCmd(t, root, "clone", remote, repo)
	gitCmd(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := Migrate(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	wantWorktree, err := filepath.EvalSymlinks(filepath.Join(repo, "main"))
	if err != nil {
		t.Fatal(err)
	}
	if result.WorktreePath != wantWorktree {
		t.Fatalf("worktree path = %q", result.WorktreePath)
	}
	assertExists(t, filepath.Join(repo, ".bare", "HEAD"))
	assertExists(t, filepath.Join(repo, "main", "README.md"))
	if _, err := os.Stat(filepath.Join(repo, ".git")); !os.IsNotExist(err) {
		t.Fatalf("expected original .git path to be gone, err=%v", err)
	}
	status := gitOut(t, filepath.Join(repo, "main"), "status", "--porcelain", "--untracked-files=no")
	if strings.TrimSpace(status) != "" {
		t.Fatalf("migrated worktree is dirty:\n%s", status)
	}
	assertExists(t, filepath.Join(repo, "main", "scratch.txt"))
	list := gitOut(t, repo, "--git-dir", filepath.Join(repo, ".bare"), "worktree", "list", "--porcelain")
	if !strings.Contains(list, "worktree "+result.WorktreePath) {
		t.Fatalf("worktree list missing preserved checkout:\n%s", list)
	}
}

func TestAddWorktreeCreatesBranchDirectory(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	result, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	if result.Worktree != "feature-test" {
		t.Fatalf("worktree = %q, want feature-test", result.Worktree)
	}
	assertExists(t, filepath.Join(root, "widgets", "feature-test", "README.md"))
}

func TestAddWorktreeChecksOutExistingLocalBranch(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "work")
	want := strings.TrimSpace(gitOut(t, added.WorktreePath, "rev-parse", "HEAD"))
	if _, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}

	// The branch still exists locally; a fresh `work` should check it out at its tip
	// rather than failing or branching from the start point.
	readded, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatalf("expected existing local branch to be checked out: %v", err)
	}
	got := strings.TrimSpace(gitOut(t, readded.WorktreePath, "rev-parse", "HEAD"))
	if got != want {
		t.Fatalf("HEAD = %q, want existing branch tip %q", got, want)
	}
}

func TestAddWorktreeChecksOutExistingRemoteBranch(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "work")
	gitCmd(t, added.WorktreePath, "push", "-u", "origin", "feature/test")
	want := strings.TrimSpace(gitOut(t, added.WorktreePath, "rev-parse", "HEAD"))
	if _, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}

	// Only the remote branch remains; `work` should create a tracking branch from
	// origin/feature/test instead of branching from the start point.
	readded, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatalf("expected existing remote branch to be checked out: %v", err)
	}
	got := strings.TrimSpace(gitOut(t, readded.WorktreePath, "rev-parse", "HEAD"))
	if got != want {
		t.Fatalf("HEAD = %q, want remote branch tip %q", got, want)
	}
	upstream := strings.TrimSpace(gitOut(t, readded.WorktreePath, "rev-parse", "--abbrev-ref", "feature/test@{upstream}"))
	if upstream != "origin/feature/test" {
		t.Fatalf("upstream = %q, want origin/feature/test", upstream)
	}
}

func TestRemoveWorktreeRequiresPushedBranchAndDeletesLocalBranch(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "push", "-u", "origin", "feature/test")

	removed, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{DeleteBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	if removed.WorktreePath != added.WorktreePath {
		t.Fatalf("removed path = %q, want %q", removed.WorktreePath, added.WorktreePath)
	}
	if _, err := os.Stat(added.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree to be removed, err=%v", err)
	}
	if _, err := gitOutputBare(filepath.Join(root, "widgets", ".bare"), "show-ref", "--verify", "--quiet", "refs/heads/feature/test"); err == nil {
		t.Fatal("expected local branch to be deleted")
	}
}

func TestRemoveWorktreeRejectsUnpushedBranch(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	if _, err := AddWorktree(root, "widgets", "feature/test", "main"); err != nil {
		t.Fatal(err)
	}
	_, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{DeleteBranch: true})
	if err == nil || !strings.Contains(err.Error(), "no upstream") {
		t.Fatalf("expected no upstream error, got %v", err)
	}
}

func TestStatusReportsDirtyAheadBehindAndUpstream(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	result, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}

	status, err := Status(result.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	if status.Branch != "main" || status.Upstream != "origin/main" || status.Ahead != 0 || status.Behind != 0 || status.Dirty {
		t.Fatalf("clean status = %#v", status)
	}

	if err := os.WriteFile(filepath.Join(result.WorktreePath, "local.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, err = Status(result.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	if status.Dirty || status.Changes != 0 {
		t.Fatalf("untracked status = %#v, want clean", status)
	}
	if err := os.WriteFile(filepath.Join(result.WorktreePath, "README.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, err = Status(result.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Dirty || status.Changes != 1 {
		t.Fatalf("dirty status = %#v, want one change", status)
	}
	gitCmd(t, result.WorktreePath, "checkout", "--", "README.md")
	gitCmd(t, result.WorktreePath, "add", "local.txt")
	gitCmd(t, result.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "local")

	clone := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, filepath.Dir(clone), "clone", remote, clone)
	if err := os.WriteFile(filepath.Join(clone, "remote.txt"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, clone, "add", "remote.txt")
	gitCmd(t, clone, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "remote")
	gitCmd(t, clone, "push", "origin", "main")
	gitCmd(t, result.WorktreePath, "fetch", "origin")

	status, err = Status(result.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	if status.Dirty || status.Ahead != 1 || status.Behind != 1 || !status.HasUpstream {
		t.Fatalf("diverged status = %#v, want clean ahead=1 behind=1", status)
	}
}

func TestUpdateMainWorktreeFetchesAndFastForwards(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	result, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}

	clone := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, filepath.Dir(clone), "clone", remote, clone)
	if err := os.WriteFile(filepath.Join(clone, "remote.txt"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, clone, "add", "remote.txt")
	gitCmd(t, clone, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "remote")
	gitCmd(t, clone, "push", "origin", "main")

	updated, err := UpdateMainWorktree(root, "widgets")
	if err != nil {
		t.Fatal(err)
	}
	if updated.WorktreePath != result.WorktreePath {
		t.Fatalf("updated path = %q, want %q", updated.WorktreePath, result.WorktreePath)
	}
	assertExists(t, filepath.Join(result.WorktreePath, "remote.txt"))
}

func TestPushCurrentSetsUpstreamWhenMissing(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(added.WorktreePath, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "add", "feature.txt")
	gitCmd(t, added.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "feature")

	result, err := PushCurrent(added.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	if result.Branch != "feature/test" || result.Upstream != "origin/feature/test" {
		t.Fatalf("push result = %#v", result)
	}
	upstream := gitOut(t, added.WorktreePath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if strings.TrimSpace(upstream) != "origin/feature/test" {
		t.Fatalf("upstream = %q, want origin/feature/test", strings.TrimSpace(upstream))
	}
}

func TestRebaseCurrentRebasesOntoTarget(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	cloned, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, "main.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, cloned.WorktreePath, "add", "main.txt")
	gitCmd(t, cloned.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "main")
	if err := os.WriteFile(filepath.Join(added.WorktreePath, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "add", "feature.txt")
	gitCmd(t, added.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "feature")

	if err := RebaseCurrent(added.WorktreePath, "main"); err != nil {
		t.Fatal(err)
	}
	mergeBase := strings.TrimSpace(gitOut(t, added.WorktreePath, "merge-base", "HEAD", "main"))
	mainHead := strings.TrimSpace(gitOut(t, cloned.WorktreePath, "rev-parse", "HEAD"))
	if mergeBase != mainHead {
		t.Fatalf("merge-base = %s, want main HEAD %s", mergeBase, mainHead)
	}
}

func TestNukeWorktreeDiscardsChangesAndUntrackedFiles(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	cloned, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, "README.md"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, "untracked.txt"), []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cloned.WorktreePath, "scratch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, ".gitignore"), []byte("ignored.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, "ignored.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := NukeWorktree(cloned.WorktreePath, false); err != nil {
		t.Fatal(err)
	}

	if got := gitOut(t, cloned.WorktreePath, "status", "--porcelain", "--untracked-files=no"); strings.TrimSpace(got) != "" {
		t.Fatalf("tracked changes remain: %q", got)
	}
	if _, err := os.Stat(filepath.Join(cloned.WorktreePath, "untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("untracked.txt should have been removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cloned.WorktreePath, "scratch")); !os.IsNotExist(err) {
		t.Fatalf("scratch dir should have been removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cloned.WorktreePath, "ignored.txt")); err != nil {
		t.Fatalf("ignored.txt should have been kept: %v", err)
	}
	if got := gitOut(t, cloned.WorktreePath, "show", "HEAD:README.md"); strings.TrimSpace(got) != "hello" {
		t.Fatalf("README.md not restored: %q", got)
	}
}

func TestNukeWorktreeIncludeIgnoredRemovesIgnoredFiles(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	cloned, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, ".gitignore"), []byte("ignored.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned.WorktreePath, "ignored.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := NukeWorktree(cloned.WorktreePath, true); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(cloned.WorktreePath, "ignored.txt")); !os.IsNotExist(err) {
		t.Fatalf("ignored.txt should have been removed: %v", err)
	}
}

func createRemote(t *testing.T, branch string) string {
	t.Helper()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	remote := filepath.Join(base, "remote.git")
	gitCmd(t, base, "init", "-b", branch, src)
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, src, "add", "README.md")
	gitCmd(t, src, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "init")
	gitCmd(t, base, "clone", "--bare", src, remote)
	return remote
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func TestRemoveWorktreeLeavesABigBuildToTheBackground(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	// an ignored build directory, like a cargo target
	if err := os.WriteFile(filepath.Join(added.WorktreePath, ".gitignore"), []byte("target/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build := filepath.Join(added.WorktreePath, "target", "debug")
	if err := os.MkdirAll(build, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		if err := os.WriteFile(filepath.Join(build, strconv.Itoa(i)+".o"), []byte("object"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	saved := trashWait
	trashWait = 0
	t.Cleanup(func() { trashWait = saved })

	start := time.Now()
	if _, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{Force: true, DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("removal took %s, want it to leave deleting the files to the background", took)
	}
	if _, err := os.Stat(added.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("worktree still there: %v", err)
	}
	barePath := filepath.Join(root, "widgets", ".bare")
	if list := gitOut(t, barePath, "worktree", "list"); strings.Contains(list, "feature-test") {
		t.Fatalf("git still lists the worktree:\n%s", list)
	}
	if _, err := gitOutputBare(barePath, "show-ref", "--verify", "--quiet", "refs/heads/feature/test"); err == nil {
		t.Fatal("expected local branch to be deleted")
	}
	// the background deletion empties the trash
	trash := filepath.Join(barePath, trashDirName)
	deadline := time.Now().Add(10 * time.Second)
	for exists(trash) {
		if time.Now().After(deadline) {
			t.Fatal("trash was never emptied")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRemoveWorktreeRefusesUntrackedFilesWithoutForce(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "push", "-u", "origin", "feature/test")
	if err := os.WriteFile(filepath.Join(added.WorktreePath, "notes.txt"), []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{DeleteBranch: true}); err == nil || !strings.Contains(err.Error(), "untracked") {
		t.Fatalf("err = %v, want a refusal over the untracked file", err)
	}
	if _, err := os.Stat(filepath.Join(added.WorktreePath, "notes.txt")); err != nil {
		t.Fatalf("untracked file lost: %v", err)
	}
}

func TestRemoveWorktreeRefusesALockedWorktree(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktree(root, "widgets", "feature/test", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, filepath.Join(root, "widgets", ".bare"), "worktree", "lock", added.WorktreePath)
	if _, err := RemoveWorktree(root, "widgets", "feature/test", RemoveOptions{Force: true, DeleteBranch: true}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v, want a refusal for the locked worktree", err)
	}
	if _, err := os.Stat(added.WorktreePath); err != nil {
		t.Fatalf("locked worktree removed: %v", err)
	}
}

func TestAStartPointThatLooksLikeAnOptionIsRefused(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "widgets", ".bare")
	before := gitOut(t, root, "--git-dir", bare, "worktree", "list", "--porcelain")
	for _, c := range []struct{ branch, from, dir string }{
		{"feature", "--orphan", "feature"},
		{"-x", "main", "-x"},
		{"-x", "", "-x"},
	} {
		if _, err := AddWorktreeContext(context.Background(), root, "widgets", c.branch, c.from); err == nil {
			t.Errorf("branch %q from %q was not refused", c.branch, c.from)
		}
		if _, err := os.Stat(filepath.Join(root, "widgets", c.dir)); !os.IsNotExist(err) {
			t.Errorf("branch %q from %q left a directory: %v", c.branch, c.from, err)
		}
	}
	if after := gitOut(t, root, "--git-dir", bare, "worktree", "list", "--porcelain"); after != before {
		t.Errorf("the worktrees changed from\n%s\nto\n%s", before, after)
	}
	if out := gitOut(t, root, "--git-dir", bare, "for-each-ref", "refs/heads/feature", "refs/heads/-x"); strings.TrimSpace(out) != "" {
		t.Errorf("a branch was created: %q", out)
	}
}

func TestAnExistingCommitIsAStartPointAndAMissingOneIsRefused(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(root, "widgets", "main")
	start := strings.TrimSpace(gitOut(t, mainPath, "rev-parse", "HEAD"))
	gitCmd(t, mainPath, "commit", "-q", "--allow-empty", "-m", "later")

	added, err := AddWorktreeContext(context.Background(), root, "widgets", "feature/from-commit", start)
	if err != nil {
		t.Fatal(err)
	}
	if added.Worktree != "feature-from-commit" {
		t.Errorf("worktree = %q, want feature-from-commit", added.Worktree)
	}
	if head := strings.TrimSpace(gitOut(t, added.WorktreePath, "rev-parse", "HEAD")); head != start {
		t.Errorf("HEAD = %s, want the start point %s", head, start)
	}
	if branch := strings.TrimSpace(gitOut(t, added.WorktreePath, "branch", "--show-current")); branch != "feature/from-commit" {
		t.Errorf("branch = %q", branch)
	}

	if _, err := AddWorktreeContext(context.Background(), root, "widgets", "missing", "no-such-commit"); err == nil || !strings.Contains(err.Error(), "not a commit") {
		t.Errorf("err = %v, want one that says the start point is not a commit", err)
	}
	if _, err := os.Stat(filepath.Join(root, "widgets", "missing")); !os.IsNotExist(err) {
		t.Errorf("a missing start point left a directory: %v", err)
	}
}

func TestAProjectInTwoRootsIsAmbiguous(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for _, dir := range []string{
		filepath.Join(first, "widgets", ".bare"),
		filepath.Join(second, "widgets", ".git"),
		filepath.Join(second, "gadgets", ".git"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ProjectRoot([]string{first, second}, "widgets"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("err = %v, want an ambiguous project", err)
	}
	if root, err := ProjectRoot([]string{first, second, first}, "gadgets"); err != nil || root != second {
		t.Errorf("gadgets = %q, %v; want %s", root, err, second)
	}
	if root, err := ProjectRoot([]string{first, first}, "widgets"); err != nil || root != first {
		t.Errorf("a root named twice = %q, %v; want %s once", root, err, first)
	}
	if _, err := ProjectRoot([]string{first, second}, "nothing"); err == nil {
		t.Error("a project no root holds was found")
	}
	if err := os.MkdirAll(filepath.Join(first, "plain-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ProjectRoot([]string{first}, "plain-dir"); err == nil {
		t.Error("a directory that is no repository was taken for a project")
	}
}

func TestAProjectNameWithASeparatorIsRefused(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/b", "", ".", ".."} {
		if _, err := ProjectRoot([]string{root}, name); err == nil {
			t.Errorf("project %q was not refused", name)
		}
	}
}

func TestOneRootSpelledInTwoCasesIsOneRoot(t *testing.T) {
	parent := t.TempDir()
	upper := filepath.Join(parent, "Workspace")
	if err := os.MkdirAll(filepath.Join(upper, "widgets", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	lower := filepath.Join(parent, "workspace")
	if _, err := os.Stat(lower); err != nil {
		t.Skipf("the file system of %s tells cases apart: %v", parent, err)
	}
	if root, err := ProjectRoot([]string{upper, lower}, "widgets"); err != nil || root != upper {
		t.Errorf("ProjectRoot = %q, %v; want %s, the first spelling", root, err, upper)
	}
}

func TestAStartPointIsRefusedForAnExistingBranchAndRequiredForANewOne(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "widgets", ".bare")
	mainPath := filepath.Join(root, "widgets", "main")
	first := strings.TrimSpace(gitOut(t, mainPath, "rev-parse", "HEAD"))
	gitCmd(t, mainPath, "commit", "-q", "--allow-empty", "-m", "later")
	// a local branch that no worktree has, at the first commit, and a
	// branch only on origin
	gitCmd(t, root, "--git-dir", bare, "branch", "local", first)
	gitCmd(t, mainPath, "push", "-q", "origin", "HEAD:refs/heads/remote")
	gitCmd(t, root, "--git-dir", bare, "fetch", "-q", "origin")
	before := gitOut(t, root, "--git-dir", bare, "for-each-ref", "--format=%(refname) %(objectname)")
	for _, branch := range []string{"local", "remote"} {
		_, err := AddWorktreeContext(context.Background(), root, "widgets", branch, "main")
		if !errors.Is(err, ErrExistingBranch) {
			t.Errorf("the existing branch %s with a start point = %v, want ErrExistingBranch", branch, err)
		}
		if _, err := os.Stat(filepath.Join(root, "widgets", branch)); !os.IsNotExist(err) {
			t.Errorf("the refused add of %s left a directory: %v", branch, err)
		}
	}

	// A tag named origin/<branch> is not the branch on origin: without
	// a start point a new branch is refused rather than made at it.
	gitCmd(t, root, "--git-dir", bare, "tag", "origin/tagged", first)
	before = gitOut(t, root, "--git-dir", bare, "for-each-ref", "--format=%(refname) %(objectname)")
	if _, err := AddWorktreeContext(context.Background(), root, "widgets", "tagged", ""); !errors.Is(err, ErrNoStartPoint) {
		t.Errorf("a new branch without a start point = %v, want ErrNoStartPoint", err)
	}
	if _, err := os.Stat(filepath.Join(root, "widgets", "tagged")); !os.IsNotExist(err) {
		t.Errorf("the refused add left a directory: %v", err)
	}
	if after := gitOut(t, root, "--git-dir", bare, "for-each-ref", "--format=%(refname) %(objectname)"); after != before {
		t.Errorf("the refs went from\n%s\nto\n%s", before, after)
	}

	// The local branch is checked out where it is without a start point.
	added, err := AddWorktreeContext(context.Background(), root, "widgets", "local", "")
	if err != nil {
		t.Fatal(err)
	}
	if head := strings.TrimSpace(gitOut(t, added.WorktreePath, "rev-parse", "HEAD")); head != first {
		t.Errorf("local's worktree is at %s, want its tip %s", head, first)
	}
}

func TestABranchOnOriginIsTrackedEvenWhenATagSharesItsName(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "widgets", ".bare")
	mainPath := filepath.Join(root, "widgets", "main")
	first := strings.TrimSpace(gitOut(t, mainPath, "rev-parse", "HEAD"))
	gitCmd(t, mainPath, "commit", "-q", "--allow-empty", "-m", "later")
	want := strings.TrimSpace(gitOut(t, mainPath, "rev-parse", "HEAD"))
	gitCmd(t, mainPath, "push", "-q", "origin", "HEAD:refs/heads/topic")
	gitCmd(t, root, "--git-dir", bare, "fetch", "-q", "origin")
	// git takes refs/tags/origin/topic before refs/remotes/origin/topic
	// for the revision origin/topic
	gitCmd(t, root, "--git-dir", bare, "tag", "origin/topic", first)

	added, err := AddWorktreeContext(context.Background(), root, "widgets", "topic", "")
	if err != nil {
		t.Fatal(err)
	}
	if head := strings.TrimSpace(gitOut(t, added.WorktreePath, "rev-parse", "HEAD")); head != want {
		t.Errorf("topic's worktree is at %s, want origin's topic %s, not the tag's %s", head, want, first)
	}
	if upstream := strings.TrimSpace(gitOut(t, added.WorktreePath, "rev-parse", "--symbolic-full-name", "topic@{upstream}")); upstream != "refs/remotes/origin/topic" {
		t.Errorf("topic tracks %q, want refs/remotes/origin/topic", upstream)
	}
}
