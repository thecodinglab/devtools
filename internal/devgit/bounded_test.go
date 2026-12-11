package devgit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/testkit"
)

// newRepo is a plain repository in a temporary directory on branch main,
// with one commit holding files, a map of name to content.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	gitCmd(t, repo, "init", "-q", "-b", "main")
	for name, content := range files {
		writeFile(t, filepath.Join(repo, name), content)
		gitCmd(t, repo, "add", name)
	}
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	return repo
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func headOf(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD"))
}

// treeFiles is every file below dir but the objects git keeps, which a
// snapshot is allowed to add to, with its mode and content.
func treeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if d.IsDir() {
			if rel == filepath.Join(".git", "objects") {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = info.Mode().String() + " " + info.ModTime().String() + "\n" + string(content)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestASnapshotHoldsUntrackedFilesButNotIgnoredOnes(t *testing.T) {
	repo := newRepo(t, map[string]string{".gitignore": "ignored.txt\n", "tracked.txt": "one\n"})
	writeFile(t, filepath.Join(repo, "tracked.txt"), "one\ntwo\n")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "new\n")
	writeFile(t, filepath.Join(repo, "ignored.txt"), "secret\n")
	ctx := context.Background()

	tree, err := Snapshot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Diff(ctx, repo, "HEAD", tree, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tracked.txt", "untracked.txt"} {
		if !strings.Contains(d.Stat, name) || !strings.Contains(d.Patch, name) {
			t.Errorf("the diff does not name %s:\n%s\n%s", name, d.Stat, d.Patch)
		}
	}
	if strings.Contains(d.Stat, "ignored.txt") || strings.Contains(d.Patch, "ignored.txt") {
		t.Errorf("the diff names the ignored file:\n%s\n%s", d.Stat, d.Patch)
	}
	if d.Files != 2 || d.Insertions != 2 || d.Deletions != 0 || d.Truncated {
		t.Errorf("totals = %d files +%d -%d truncated %v, want 2 files +2 -0 whole", d.Files, d.Insertions, d.Deletions, d.Truncated)
	}
}

func TestASnapshotChangesNeitherTheIndexNorHEADNorAnyFile(t *testing.T) {
	repo := newRepo(t, map[string]string{".gitignore": "ignored.txt\n", "a.txt": "a\n", "b.txt": "b\n"})
	// a staged change that the worktree then changes again, a deletion, an
	// untracked and an ignored file: the index differs from both HEAD and
	// the files
	writeFile(t, filepath.Join(repo, "a.txt"), "a staged\n")
	gitCmd(t, repo, "add", "a.txt")
	writeFile(t, filepath.Join(repo, "a.txt"), "a staged and changed\n")
	if err := os.Remove(filepath.Join(repo, "b.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "c.txt"), "c\n")
	writeFile(t, filepath.Join(repo, "ignored.txt"), "ignored\n")

	status := func() string { return gitOut(t, repo, "--no-optional-locks", "status", "--porcelain=v2") }
	index := func() []byte {
		b, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	statusBefore, indexBefore, headBefore, filesBefore := status(), index(), headOf(t, repo), treeFiles(t, repo)

	if _, err := Snapshot(context.Background(), repo); err != nil {
		t.Fatal(err)
	}

	if after := index(); !bytes.Equal(after, indexBefore) {
		t.Error("the index changed")
	}
	if after := headOf(t, repo); after != headBefore {
		t.Errorf("HEAD went from %s to %s", headBefore, after)
	}
	filesAfter := treeFiles(t, repo)
	for name, before := range filesBefore {
		if filesAfter[name] != before {
			t.Errorf("%s changed", name)
		}
	}
	for name := range filesAfter {
		if _, ok := filesBefore[name]; !ok {
			t.Errorf("%s appeared", name)
		}
	}
	if after := status(); after != statusBefore {
		t.Errorf("status went from\n%s\nto\n%s", statusBefore, after)
	}
}

func TestASnapshotOfARepositoryWithoutAnIndexStartsFromNone(t *testing.T) {
	repo := t.TempDir()
	gitCmd(t, repo, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repo, "first.txt"), "first\n")

	tree, err := Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gitOut(t, repo, "ls-tree", "--name-only", tree)); got != "first.txt" {
		t.Errorf("the tree holds %q, want first.txt", got)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "index")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the repository has an index now: %v", err)
	}
}

func TestADiffLongerThanItsBoundIsCutAndMarkedTruncated(t *testing.T) {
	repo := newRepo(t, map[string]string{"big.txt": "small\n"})
	const lines = 16 << 10
	line := strings.Repeat("x", 63) + "\n"
	writeFile(t, filepath.Join(repo, "big.txt"), strings.Repeat(line, lines)) // 1 MiB
	ctx := context.Background()
	tree, err := Snapshot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}

	d, err := Diff(ctx, repo, "HEAD", tree, 32<<10)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Patch) > 32<<10 || len(d.Patch) < 16<<10 {
		t.Errorf("the patch is %d bytes, want at most 32 KiB and most of it", len(d.Patch))
	}
	if !strings.HasSuffix(d.Patch, "\n") {
		t.Error("the patch was cut inside a line")
	}
	if !d.Truncated || !d.PatchTruncated || d.StatTruncated {
		t.Errorf("truncated %v, the patch %v, the stat %v; want the patch alone cut", d.Truncated, d.PatchTruncated, d.StatTruncated)
	}
	if d.Files != 1 || d.Insertions != lines || d.Deletions != 1 {
		t.Errorf("totals = %d files +%d -%d, want 1 file +%d -1", d.Files, d.Insertions, d.Deletions, lines)
	}
	if !strings.Contains(d.Stat, "big.txt") {
		t.Errorf("the stat does not name big.txt:\n%s", d.Stat)
	}
}

func TestADiffBoundAboveTheMostIsTheMost(t *testing.T) {
	repo := newRepo(t, map[string]string{"big.txt": ""})
	writeFile(t, filepath.Join(repo, "big.txt"), strings.Repeat(strings.Repeat("y", 63)+"\n", 16<<10))
	ctx := context.Background()
	tree, err := Snapshot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Diff(ctx, repo, "HEAD", tree, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Patch) > DiffMaxBytes || !d.Truncated {
		t.Errorf("the patch is %d bytes, truncated %v; want at most %d and truncated", len(d.Patch), d.Truncated, DiffMaxBytes)
	}
}

func TestAStatLongerThanItsBoundIsCutAndMarkedAloneOfTheTwo(t *testing.T) {
	repo := newRepo(t, nil)
	for i := range 400 {
		writeFile(t, filepath.Join(repo, fmt.Sprintf("a-file-with-a-rather-long-name-to-fill-the-stat-%03d.txt", i)), "x\n")
	}
	ctx := context.Background()
	tree, err := Snapshot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Diff(ctx, repo, "HEAD", tree, DiffMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Stat) > 16<<10 || !d.Truncated || !d.StatTruncated || d.PatchTruncated || d.Files != 400 {
		t.Errorf("a stat of %d bytes, truncated %v, the stat %v, the patch %v, %d files; want the stat alone cut, of 400 files",
			len(d.Stat), d.Truncated, d.StatTruncated, d.PatchTruncated, d.Files)
	}
}

func TestADiffRefusesARevisionThatLooksLikeAnOption(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	for _, rev := range []string{"--output=/tmp/x", "-p"} {
		if _, err := Diff(context.Background(), repo, rev, "HEAD", 0); err == nil {
			t.Errorf("Diff from %q was not refused", rev)
		}
		if _, err := Diff(context.Background(), repo, "HEAD", rev, 0); err == nil {
			t.Errorf("Diff to %q was not refused", rev)
		}
	}
}

func TestTheMainBaseIsTheMergeBaseWithTheDefaultBranch(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(root, "widgets", "main")
	fork := headOf(t, mainPath)
	added, err := AddWorktreeContext(context.Background(), root, "widgets", "feature", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, added.WorktreePath, "commit", "-q", "--allow-empty", "-m", "feature work")
	gitCmd(t, mainPath, "commit", "-q", "--allow-empty", "-m", "main moves on")

	base, err := ResolveBase(context.Background(), added.WorktreePath, BaseMain)
	if err != nil {
		t.Fatal(err)
	}
	if base != fork {
		t.Errorf("main base = %s, want the fork point %s (main is now %s, HEAD %s)", base, fork, headOf(t, mainPath), headOf(t, added.WorktreePath))
	}

	uncommitted, err := ResolveBase(context.Background(), added.WorktreePath, BaseUncommitted)
	if err != nil {
		t.Fatal(err)
	}
	if want := headOf(t, added.WorktreePath); uncommitted != want {
		t.Errorf("uncommitted base = %s, want HEAD %s", uncommitted, want)
	}
}

func TestTheMainBaseFallsBackToOriginsMaster(t *testing.T) {
	remote := createRemote(t, "master")
	repo := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, filepath.Dir(repo), "clone", "-q", remote, repo)
	fork := headOf(t, repo)
	gitCmd(t, repo, "switch", "-q", "-c", "feature")
	gitCmd(t, repo, "branch", "-q", "-D", "master")
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "feature work")

	base, err := ResolveBase(context.Background(), repo, BaseMain)
	if err != nil {
		t.Fatal(err)
	}
	if base != fork {
		t.Errorf("main base = %s, want origin/master %s", base, fork)
	}
}

func TestAnUpstreamBaseWithoutAnUpstreamIsAnError(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	_, err := ResolveBase(context.Background(), repo, BaseUpstream)
	if err == nil || !strings.Contains(err.Error(), "no upstream") {
		t.Fatalf("err = %v, want one that says there is no upstream", err)
	}
}

func TestAnUpstreamBaseIsTheMergeBaseWithTheUpstream(t *testing.T) {
	remote := createRemote(t, "main")
	repo := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, filepath.Dir(repo), "clone", "-q", remote, repo)
	pushed := headOf(t, repo)
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "not pushed")

	base, err := ResolveBase(context.Background(), repo, BaseUpstream)
	if err != nil {
		t.Fatal(err)
	}
	if base != pushed {
		t.Errorf("upstream base = %s, want %s", base, pushed)
	}
}

func TestACancelledContextStopsGit(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	writeFile(t, filepath.Join(repo, "a.txt"), "b\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if tree, err := Snapshot(ctx, repo); !errors.Is(err, context.Canceled) || tree != "" {
		t.Errorf("Snapshot = %q, %v; want nothing and the context's error", tree, err)
	}
	if d, err := Diff(ctx, repo, "HEAD", "HEAD", 0); !errors.Is(err, context.Canceled) || d != (DiffResult{}) {
		t.Errorf("Diff = %+v, %v; want nothing and the context's error", d, err)
	}
	if base, err := ResolveBase(ctx, repo, BaseMain); !errors.Is(err, context.Canceled) || base != "" {
		t.Errorf("ResolveBase = %q, %v; want nothing and the context's error", base, err)
	}
	if s, err := StatusContext(ctx, repo); !errors.Is(err, context.Canceled) || s != (WorktreeStatus{}) {
		t.Errorf("StatusContext = %+v, %v; want nothing and the context's error", s, err)
	}
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	if r, err := AddWorktreeContext(ctx, root, "widgets", "feature", "main"); !errors.Is(err, context.Canceled) || r != (Result{}) {
		t.Errorf("AddWorktreeContext = %+v, %v; want nothing and the context's error", r, err)
	}
	if _, err := os.Stat(filepath.Join(root, "widgets", "feature")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a worktree was added under a cancelled context: %v", err)
	}
}

func TestAContextThatEndsWhileGitRunsKillsIt(t *testing.T) {
	// a shell alias that sleeps stands in for a slow git: only the kill of
	// the context's end, which goes to git's whole process group, ends it
	// and its sleep long before their 30 s
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	gitCmd(t, repo, "config", "alias.sleep", "!sleep 30")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	out, err := gitSmall(ctx, repo, nil, "sleep")
	if !errors.Is(err, context.DeadlineExceeded) || out != "" {
		t.Fatalf("gitSmall = %q, %v; want nothing and the context's error", out, err)
	}
	if took := time.Since(start); took > waitDelay {
		t.Errorf("git took %v to stop, more than the %v a child may hold its pipes", took, waitDelay)
	}
}

func TestTheBoundedStatusAgreesWithStatus(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	if _, err := Clone(root, remote, "widgets"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "widgets", "main")
	gitCmd(t, path, "commit", "-q", "--allow-empty", "-m", "ahead")
	writeFile(t, filepath.Join(path, "README.md"), "changed\n")

	want, err := Status(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := StatusContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("StatusContext = %+v, Status = %+v", got, want)
	}
	if !got.Dirty || got.Changes != 1 || got.Ahead != 1 || !got.HasUpstream {
		t.Errorf("status = %+v, want one change and one commit ahead of origin/main", got)
	}
}

func TestAnOutputPastItsBoundIsCutAndGitKilled(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	// an alias that writes without end: only the kill stops it
	gitCmd(t, repo, "config", "alias.flood", "!yes")
	out, truncated, err := gitBounded(context.Background(), repo, nil, 1000, "flood")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1000 || !truncated {
		t.Errorf("kept %d bytes, truncated %v; want 1000 and truncated", len(out), truncated)
	}
	if _, err := gitSmall(context.Background(), repo, nil, "flood"); err == nil {
		t.Error("a short answer past its bound was not an error")
	}
}

func TestTheEnvironmentOfABoundedGitPointsAtNoOtherRepository(t *testing.T) {
	t.Setenv("GIT_DIR", "/nonexistent")
	t.Setenv("GIT_INDEX_FILE", "/nonexistent/index")
	env := boundedEnv([]string{"GIT_INDEX_FILE=/tmp/i"})
	var seen []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_INDEX_FILE=") || strings.HasPrefix(kv, "GIT_OPTIONAL_LOCKS=") {
			seen = append(seen, kv)
		}
	}
	want := []string{"GIT_OPTIONAL_LOCKS=0", "GIT_INDEX_FILE=/tmp/i"}
	if strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Errorf("env holds %v, want %v", seen, want)
	}
}

func TestAShortstatIsReadWithAndWithoutItsParts(t *testing.T) {
	cases := map[string][3]int{
		"":                                  {0, 0, 0},
		" 1 file changed, 1 insertion(+)\n": {1, 1, 0},
		" 2 files changed, 3 deletions(-)":  {2, 0, 3},
		" 3 files changed, 10 insertions(+), 2 deletions(-)": {3, 10, 2},
	}
	for in, want := range cases {
		f, i, d, err := parseShortstat(in)
		if err != nil || [3]int{f, i, d} != want {
			t.Errorf("parseShortstat(%q) = %d %d %d %v, want %v", in, f, i, d, err, want)
		}
	}
	if _, _, _, err := parseShortstat("nonsense"); err == nil {
		t.Error("nonsense was read")
	}
}

func TestABaseRefNamesTheBranchTheBaseWasFoundFrom(t *testing.T) {
	ctx := context.Background()
	// A clone whose local master is gone: the default branch is found on
	// origin, and named so.
	remote := createRemote(t, "master")
	repo := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, filepath.Dir(repo), "clone", "-q", remote, repo)
	pushed := headOf(t, repo)
	gitCmd(t, repo, "switch", "-q", "-c", "feature", "--track", "origin/master")
	gitCmd(t, repo, "branch", "-q", "-D", "master")
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "feature work")
	for _, c := range []struct {
		kind        BaseKind
		ref, commit string
	}{
		{BaseMain, "origin/master", pushed},
		{BaseUpstream, "origin/master", pushed},
		{BaseUncommitted, "HEAD", headOf(t, repo)},
	} {
		ref, commit, err := ResolveBaseRef(ctx, repo, c.kind)
		if err != nil || ref != c.ref || commit != c.commit {
			t.Errorf("ResolveBaseRef(%s) = %q, %q, %v; want %q, %q", c.kind, ref, commit, err, c.ref, c.commit)
		}
	}
	// With a local main the local branch is the base.
	local := newRepo(t, map[string]string{"a.txt": "a\n"})
	if ref, _, err := ResolveBaseRef(ctx, local, BaseMain); err != nil || ref != "main" {
		t.Errorf("the base ref of a repository with a local default branch = %q, %v", ref, err)
	}
}

func TestASnapshotSeesAnEditInTheSameInstantAsTheIndexWrite(t *testing.T) {
	// An edit that keeps the size and the modification time of a file is
	// only seen because the entry is as new as the index (racily clean),
	// which git then hashes again. With ctime and the inode not trusted the
	// stat cache cannot tell otherwise; a copy of the index that were newer
	// than the original would make the entry look safely older.
	repo := newRepo(t, map[string]string{"a.txt": "aaaa\n"})
	gitCmd(t, repo, "config", "core.trustctime", "false")
	gitCmd(t, repo, "config", "core.checkStat", "minimal")
	file, index := filepath.Join(repo, "a.txt"), filepath.Join(repo, ".git", "index")
	instant := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(file, instant, instant); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "update-index", "--refresh")
	if err := os.Chtimes(index, instant, instant); err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, "bbbb\n")
	if err := os.Chtimes(file, instant, instant); err != nil {
		t.Fatal(err)
	}
	if st := gitOut(t, repo, "--no-optional-locks", "status", "--porcelain"); !strings.Contains(st, "a.txt") {
		t.Fatalf("git status does not see the edit either: %q", st)
	}

	tree, err := Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, repo, "cat-file", "-p", tree+":a.txt"); got != "bbbb\n" {
		t.Errorf("the snapshot holds a.txt as %q, want the edit", got)
	}
}

func TestASnapshotRefusesAnIndexThatIsNotARegularFile(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	index := filepath.Join(repo, ".git", "index")
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(index, 0o600); err != nil {
		t.Fatal(err)
	}
	// should the open block on the FIFO after all, a writer releases it
	t.Cleanup(func() {
		if f, err := os.OpenFile(index, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type result struct {
		tree string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		tree, err := Snapshot(ctx, repo)
		done <- result{tree, err}
	}()
	select {
	case r := <-done:
		if r.err == nil || !strings.Contains(r.err.Error(), "not a regular file") || r.tree != "" {
			t.Errorf("Snapshot = %q, %v; want an error that says the index is not a regular file", r.tree, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Snapshot is still blocked on the FIFO 8 s after its context ended")
	}
}

func TestAnIndexLargerThanItsBoundIsAnErrorRatherThanAnEmptyStart(t *testing.T) {
	// keep.log is tracked and matches an ignore rule added later: git add -A
	// keeps it only because the index names it, so a snapshot that started
	// from no index would leave it out, a deletion that never happened
	repo := newRepo(t, map[string]string{"keep.log": "kept\n", "a.txt": "a\n"})
	writeFile(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	gitCmd(t, repo, "add", ".gitignore")
	gitCmd(t, repo, "commit", "-q", "-m", "ignore logs")
	ctx := context.Background()

	tree, err := Snapshot(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, repo, "ls-tree", "--name-only", tree); !strings.Contains(got, "keep.log") {
		t.Fatalf("the snapshot leaves out the tracked keep.log:\n%s", got)
	}

	info, err := os.Stat(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	tree, _, err = snapshot(ctx, repo, info.Size()-1)
	if err == nil || !strings.Contains(err.Error(), "larger than") || tree != "" {
		t.Errorf("snapshot with an index past its bound = %q, %v; want an error that says it is too large", tree, err)
	}
}

func TestASnapshotOfASplitIndexChangesOnlyWhatAnyReadOfItChanges(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	gitCmd(t, repo, "config", "core.splitIndex", "true")
	writeFile(t, filepath.Join(repo, "b.txt"), "b\n")
	gitCmd(t, repo, "add", "b.txt")
	gitCmd(t, repo, "commit", "-q", "-m", "b")
	writeFile(t, filepath.Join(repo, "c.txt"), "c\n")
	gitCmd(t, repo, "add", "c.txt")
	writeFile(t, filepath.Join(repo, "a.txt"), "a changed\n")
	if shared, _ := filepath.Glob(filepath.Join(repo, ".git", "sharedindex.*")); len(shared) == 0 {
		t.Fatal("git wrote no shared index")
	}
	// the modification time of a shared index is git's to set on every
	// read of the index; everything else, its content included, must stay,
	// and no shared index may be added or expired
	withoutSharedTimes := func() map[string]string {
		files := treeFiles(t, repo)
		for name, v := range files {
			if strings.HasPrefix(name, filepath.Join(".git", "sharedindex.")) {
				_, content, _ := strings.Cut(v, "\n")
				files[name] = content
			}
		}
		return files
	}
	before := withoutSharedTimes()
	tree, err := Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	after := withoutSharedTimes()
	for name, v := range before {
		if after[name] != v {
			t.Errorf("%s changed", name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("%s appeared", name)
		}
	}
	if got := gitOut(t, repo, "cat-file", "-p", tree+":a.txt"); got != "a changed\n" {
		t.Errorf("the snapshot holds a.txt as %q", got)
	}
	if got := gitOut(t, repo, "ls-tree", "--name-only", tree); got != "a.txt\nb.txt\nc.txt\n" {
		t.Errorf("the snapshot holds %q", got)
	}
}

func TestADiffDescribesOneDiffWhileItsBranchMoves(t *testing.T) {
	repo := newRepo(t, map[string]string{"base.txt": "base\n"})
	gitCmd(t, repo, "switch", "-q", "-c", "moving")
	writeFile(t, filepath.Join(repo, "one.txt"), "one\n")
	gitCmd(t, repo, "add", "one.txt")
	gitCmd(t, repo, "commit", "-q", "-m", "one")
	one := headOf(t, repo)
	writeFile(t, filepath.Join(repo, "two.txt"), "two\n")
	gitCmd(t, repo, "add", "two.txt")
	gitCmd(t, repo, "commit", "-q", "-m", "two")
	two := headOf(t, repo)
	gitCmd(t, repo, "switch", "-q", "main")
	gitCmd(t, repo, "update-ref", "refs/heads/moving", one)

	// git is now a git that moves the branch from one to two when it is
	// asked for the --stat, between the patch and the totals
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	fake := t.TempDir()
	argv, env := testkit.HelperCommand(movingGitHelper)
	if err := os.Symlink(argv[0], filepath.Join(fake, "git")); err != nil {
		t.Fatal(err)
	}
	name, value, _ := strings.Cut(env[0], "=")
	t.Setenv(name, value)
	t.Setenv(realGitVar, real)
	t.Setenv(moveVar, repo+"\nrefs/heads/moving\n"+two)
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))

	d, err := Diff(context.Background(), repo, "main", "moving", 0)
	if err != nil {
		t.Fatal(err)
	}
	if moved := strings.TrimSpace(gitOut(t, repo, "rev-parse", "refs/heads/moving")); moved != two {
		t.Fatalf("the branch did not move: it is at %s", moved)
	}
	if strings.Contains(d.Patch, "two.txt") || strings.Contains(d.Stat, "two.txt") || d.Files != 1 || d.Insertions != 1 {
		t.Errorf("the diff mixes the branch before and after its move: %d files +%d, stat\n%s\npatch\n%s", d.Files, d.Insertions, d.Stat, d.Patch)
	}
	if !strings.Contains(d.Patch, "one.txt") || !strings.Contains(d.Stat, "one.txt") {
		t.Errorf("the diff does not name one.txt: stat\n%s\npatch\n%s", d.Stat, d.Patch)
	}
}

func TestADiffOfARevisionThatNamesNoTreeIsAnError(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	if _, err := Diff(context.Background(), repo, "HEAD", "no-such-branch", 0); err == nil || !strings.Contains(err.Error(), "names no tree") {
		t.Errorf("err = %v, want one that says the revision names no tree", err)
	}
}

func TestTheMainBaseIsTheBranchOriginsHeadNames(t *testing.T) {
	ctx := context.Background()
	remote := createRemote(t, "release")
	repo := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, filepath.Dir(repo), "clone", "-q", remote, repo)
	if head := strings.TrimSpace(gitOut(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD")); head != "refs/remotes/origin/release" {
		t.Fatalf("origin/HEAD = %q, want refs/remotes/origin/release", head)
	}
	released := headOf(t, repo)
	gitCmd(t, repo, "switch", "-q", "-c", "feature")
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "feature work")
	// an unrelated main, on the feature's own history, is not the default
	// branch
	gitCmd(t, repo, "branch", "main")
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "more feature work")

	ref, commit, err := ResolveBaseRef(ctx, repo, BaseMain)
	if err != nil || ref != "release" || commit != released {
		t.Errorf("ResolveBaseRef = %q, %q, %v; want release at %s", ref, commit, err, released)
	}

	// without a local release, origin's is the base
	gitCmd(t, repo, "branch", "-q", "-D", "release", "main")
	ref, commit, err = ResolveBaseRef(ctx, repo, BaseMain)
	if err != nil || ref != "origin/release" || commit != released {
		t.Errorf("ResolveBaseRef = %q, %q, %v; want origin/release at %s", ref, commit, err, released)
	}
}

func TestWhatGitLeavesInItsGroupEndsWithTheCall(t *testing.T) {
	// an alias whose shell leaves a sleep behind and exits at once: the
	// sleep holds git's pipes and is in git's process group
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	pidFile := filepath.Join(t.TempDir(), "pid")
	gitCmd(t, repo, "config", "alias.leave", "!sleep 30 & echo $! > '"+pidFile+"'; true")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := gitSmall(ctx, repo, nil, "leave"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= waitDelay {
		t.Errorf("git took %v to return, the %v its pipes may be held", took, waitDelay)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, 5*time.Second, "the sleep git left behind to end", func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
}

func TestACancelledWorktreeAddLeavesNothingItMadeBehind(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "widgets", ".bare")
	marker := filepath.Join(t.TempDir(), "hook-ran")
	// a post-checkout hook that blocks: git has made the branch, registered
	// the worktree and checked it out when the context ends
	hook := filepath.Join(bare, "hooks", "post-checkout")
	writeFile(t, hook, "#!/bin/sh\ntouch '"+marker+"'\nexec sleep 30\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	worktrees := func() string { return gitOut(t, root, "--git-dir", bare, "worktree", "list", "--porcelain") }
	before := worktrees()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	r, err := AddWorktreeContext(ctx, root, "widgets", "feature", "main")
	if !errors.Is(err, context.Canceled) || r != (Result{}) {
		t.Fatalf("AddWorktreeContext = %+v, %v; want nothing and the context's error", r, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the hook never ran, so the add was not cut short in it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "widgets", "feature")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the checkout is left behind: %v", err)
	}
	if after := worktrees(); after != before {
		t.Errorf("the worktrees went from\n%s\nto\n%s", before, after)
	}
	if out := gitOut(t, root, "--git-dir", bare, "for-each-ref", "refs/heads/feature"); strings.TrimSpace(out) != "" {
		t.Errorf("the branch is left behind: %q", out)
	}
	if entries, _ := os.ReadDir(filepath.Join(bare, "worktrees")); len(entries) != 1 {
		t.Errorf("the registrations are %v, want only main's", entries)
	}

	// without the hook the same add succeeds, and leaves its worktree
	// unlocked
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	added, err := AddWorktreeContext(context.Background(), root, "widgets", "feature", "main")
	if err != nil {
		t.Fatal(err)
	}
	if locked, err := worktreeLocked(bare, added.WorktreePath); err != nil || locked {
		t.Errorf("the added worktree is locked %v, %v; want unlocked", locked, err)
	}
}

func TestARollbackKeepsWhatItsTokenDoesNotName(t *testing.T) {
	root := t.TempDir()
	if _, err := Clone(root, createRemote(t, "main"), "widgets"); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "widgets", ".bare")
	added, err := AddWorktreeContext(context.Background(), root, "widgets", "other", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, root, "--git-dir", bare, "worktree", "lock", "--reason", "someone else's", added.WorktreePath)
	start := headOf(t, added.WorktreePath)
	before := gitOut(t, root, "--git-dir", bare, "worktree", "list", "--porcelain")

	rollbackAdd(context.Background(), bare, added.WorktreePath, "devtools is adding this worktree (not this one)", "other", start)

	if _, err := os.Stat(added.WorktreePath); err != nil {
		t.Errorf("the worktree is gone: %v", err)
	}
	if after := gitOut(t, root, "--git-dir", bare, "worktree", "list", "--porcelain"); after != before {
		t.Errorf("the worktrees went from\n%s\nto\n%s", before, after)
	}
	if out := gitOut(t, root, "--git-dir", bare, "for-each-ref", "refs/heads/other"); strings.TrimSpace(out) == "" {
		t.Error("the branch is gone")
	}
}

func TestASnapshotRunsNoHookAndNoFilesystemMonitor(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	writeFile(t, filepath.Join(repo, "a.txt"), "a changed\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "new\n")
	// every hook git may run while it writes an index, and a filesystem
	// monitor, would each leave a file in the worktree and one outside it
	marks := t.TempDir()
	script := func(name string) string {
		return "#!/bin/sh\ntouch '" + filepath.Join(marks, name) + "' '" + filepath.Join(repo, name+".ran") + "'\nexit 1\n"
	}
	for _, name := range []string{"post-index-change", "pre-commit", "post-commit", "reference-transaction"} {
		hook := filepath.Join(repo, ".git", "hooks", name)
		writeFile(t, hook, script(name))
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	monitor := filepath.Join(t.TempDir(), "fsmonitor")
	writeFile(t, monitor, script("fsmonitor"))
	if err := os.Chmod(monitor, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "config", "core.fsmonitor", monitor)
	before := treeFiles(t, repo)

	tree, err := Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if ran, _ := os.ReadDir(marks); len(ran) > 0 {
		var names []string
		for _, e := range ran {
			names = append(names, e.Name())
		}
		t.Errorf("the snapshot ran %v", names)
	}
	after := treeFiles(t, repo)
	for name, v := range before {
		if after[name] != v {
			t.Errorf("%s changed", name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("%s appeared", name)
		}
	}
	if got := gitOut(t, repo, "ls-tree", "--name-only", tree); got != "a.txt\nnew.txt\n" {
		t.Errorf("the snapshot holds %q", got)
	}
}

func TestAnUpstreamBaseWithoutTrackingIsOriginsBranchOfTheSameName(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n"})
	pushed := headOf(t, repo)
	gitCmd(t, repo, "update-ref", "refs/remotes/origin/main", pushed)
	gitCmd(t, repo, "commit", "-q", "--allow-empty", "-m", "not pushed")
	ref, base, err := ResolveBaseRef(context.Background(), repo, BaseUpstream)
	if err != nil || ref != "origin/main" || base != pushed {
		t.Fatalf("upstream base = %s of %q (%v), want %s of origin/main", base, ref, err, pushed)
	}
	st, err := StatusContext(context.Background(), repo)
	if err != nil || st.Upstream != ref || st.Ahead != 1 {
		t.Fatalf("the status is %+v (%v), want one ahead of the same upstream", st, err)
	}
	// Detached, there is no branch to take a name from.
	gitCmd(t, repo, "checkout", "-q", "--detach")
	if _, err := ResolveBase(context.Background(), repo, BaseUpstream); err == nil || !strings.Contains(err.Error(), "no upstream") {
		t.Fatalf("detached: err = %v, want one that says there is no upstream", err)
	}
}

func TestASnapshotTakesTheEditsOfFilesMarkedAssumeUnchanged(t *testing.T) {
	repo := newRepo(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "sub/c.txt": "c\n"})
	writeFile(t, filepath.Join(repo, "-dash.txt"), "d\n")
	gitCmd(t, repo, "add", "--", "-dash.txt")
	gitCmd(t, repo, "commit", "-q", "-m", "dash")
	gitCmd(t, repo, "update-index", "--assume-unchanged", "a.txt", "--", "-dash.txt", "sub/c.txt")
	writeFile(t, filepath.Join(repo, "a.txt"), "a edited\n")
	writeFile(t, filepath.Join(repo, "-dash.txt"), "d edited\n")
	writeFile(t, filepath.Join(repo, "sub", "c.txt"), "c edited\n")
	before := gitOut(t, repo, "ls-files", "-v")
	// From a subdirectory, as a conversation may work in one.
	tree, top, err := SnapshotTop(context.Background(), filepath.Join(repo, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a.txt": "a edited\n", "-dash.txt": "d edited\n", "sub/c.txt": "c edited\n", "b.txt": "b\n"} {
		if got := gitOut(t, repo, "cat-file", "-p", tree+":"+name); got != want {
			t.Errorf("the snapshot holds %s as %q, want %q", name, got, want)
		}
	}
	if real, _ := filepath.EvalSymlinks(repo); top != real {
		t.Errorf("the top level is %q, want %q", top, real)
	}
	if after := gitOut(t, repo, "ls-files", "-v"); after != before {
		t.Errorf("the index lists\n%s\nafter the snapshot, want the flags as they were:\n%s", after, before)
	}
}

func TestTheTopLevelOfANestedRepositoryIsItsOwn(t *testing.T) {
	outer := newRepo(t, map[string]string{"a.txt": "a\n"})
	inner := filepath.Join(outer, "inner")
	writeFile(t, filepath.Join(inner, "b.txt"), "b\n")
	gitCmd(t, inner, "init", "-q", "-b", "main")
	// A directory whose .git holds a HEAD alone is no repository to git,
	// which takes the one above it.
	broken := filepath.Join(outer, "broken")
	writeFile(t, filepath.Join(broken, ".git", "HEAD"), "ref: refs/heads/main\n")
	realOuter, _ := filepath.EvalSymlinks(outer)
	for dir, want := range map[string]string{inner: filepath.Join(realOuter, "inner"), broken: realOuter, filepath.Join(outer): realOuter} {
		if got, err := TopLevel(context.Background(), dir); err != nil || got != want {
			t.Errorf("TopLevel(%s) = %q, %v; want %q", dir, got, err, want)
		}
	}
	if _, top, err := SnapshotTop(context.Background(), inner); err != nil || top != filepath.Join(realOuter, "inner") {
		t.Errorf("the snapshot of the nested repository has the top level %q (%v)", top, err)
	}
}
