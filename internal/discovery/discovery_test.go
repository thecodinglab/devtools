package discovery

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestScanFindsNormalReposAndBareWorktrees(t *testing.T) {
	root := t.TempDir()
	normal := filepath.Join(root, "small")
	makeRepo(t, normal)

	bareProject := filepath.Join(root, "widgets")
	main := filepath.Join(bareProject, "main")
	if err := os.MkdirAll(bareProject, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, bareProject, "init", "--bare", ".bare")
	makeRepo(t, main)
	t.Setenv("PATH", filepath.Join(root, "missing-bin"))

	targets, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	got := labels(targets)
	want := "small,widgets/main"
	if got != want {
		t.Fatalf("labels = %q, want %q", got, want)
	}
}

func TestScanFindsLinkedWorktreeGitFiles(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "widgets")
	bare := filepath.Join(project, ".bare")
	feature := filepath.Join(project, "feature")
	if err := os.MkdirAll(filepath.Join(bare, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(feature, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(feature, ".git"), []byte("gitdir: ../.bare/worktrees/feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	targets, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	got := labels(targets)
	want := "widgets/feature"
	if got != want {
		t.Fatalf("labels = %q, want %q", got, want)
	}
}

// bareProject makes <root>/<name> a bare-layout project (.bare with HEAD
// and objects) and returns its directory.
func bareProject(t *testing.T, root, name string) string {
	t.Helper()
	project := filepath.Join(root, name)
	bare := filepath.Join(project, ".bare")
	if err := os.MkdirAll(filepath.Join(bare, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return project
}

func TestAGitFileThatIsAFifoIsNoWorktreeAndDoesNotBlockTheScan(t *testing.T) {
	root := t.TempDir()
	project := bareProject(t, root, "widgets")
	for _, wt := range []string{"fifo", "good"} {
		if err := os.MkdirAll(filepath.Join(project, wt), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(project, "fifo", ".git"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "good", ".git"), []byte("gitdir: ../.bare/worktrees/good\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		targets, err := Scan(root)
		if err != nil {
			done <- "error: " + err.Error()
			return
		}
		done <- labels(targets)
	}()
	select {
	case got := <-done:
		if got != "widgets/good" {
			t.Fatalf("labels = %q, want only widgets/good", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Scan blocked on a .git that is a fifo")
	}
}

func TestALargeGitFileIsReadOnlyAsFarAsItsGitdirLine(t *testing.T) {
	root := t.TempDir()
	project := bareProject(t, root, "widgets")
	big := filepath.Join(project, "big")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatal(err)
	}
	// A .git file of 32 MiB whose first line is a gitdir line: a worktree,
	// read no further than maxGitFile.
	body := "gitdir: ../.bare/worktrees/big\n" + strings.Repeat("x", 32<<20)
	if err := os.WriteFile(filepath.Join(big, ".git"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	body = ""
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ok := isWorktree(big)
	runtime.ReadMemStats(&after)
	if !ok {
		t.Fatal("a .git file that begins with a gitdir line is no worktree")
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Fatalf("isWorktree allocated %d bytes for a .git file of 32 MiB, want less than 1 MiB", n)
	}
}

func TestResolveRejectsAmbiguousQueries(t *testing.T) {
	targets := []Target{
		{Label: "alpha/main", Path: "/tmp/alpha/main"},
		{Label: "alpha/feature", Path: "/tmp/alpha/feature"},
	}
	if _, err := Resolve(targets, "alpha"); err == nil {
		t.Fatal("expected ambiguous query error")
	}
}

func TestResolveMatchesReturnsAmbiguousMatches(t *testing.T) {
	targets := []Target{
		{Label: "alpha/main", Path: "/tmp/alpha/main"},
		{Label: "alpha/feature", Path: "/tmp/alpha/feature"},
		{Label: "beta/main", Path: "/tmp/beta/main"},
	}
	matches, err := ResolveMatches(targets, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	got := labels(matches)
	want := "alpha/main,alpha/feature"
	if got != want {
		t.Fatalf("matches = %q, want %q", got, want)
	}
}

func labels(targets []Target) string {
	parts := make([]string, len(targets))
	for i, target := range targets {
		parts[i] = target.Label
	}
	return strings.Join(parts, ",")
}

func makeRepo(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init")
	cmd.Dir = path
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}
}

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func TestScanProjectLooksAtItsProjectAlone(t *testing.T) {
	root := t.TempDir()
	proj := bareProject(t, root, "proj")
	for _, wt := range []string{"main", "feat"} {
		if err := os.MkdirAll(filepath.Join(proj, wt), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proj, wt, ".git"), []byte("gitdir: ../.bare/worktrees/"+wt+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	makeRepo(t, filepath.Join(root, "plain"))
	// A bare-layout project that can be entered but not listed fails a
	// Scan of the root, not a look at another project.
	locked := bareProject(t, root, "locked")
	if err := os.Chmod(locked, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("the directory can be listed all the same (running as root?)")
	}
	if _, err := Scan(root); err == nil {
		t.Fatal("Scan read a root with a project it cannot list")
	}
	for project, want := range map[string]string{"proj": "proj/feat,proj/main", "plain": "plain", "nothing": ""} {
		if got, err := ScanProject(root, project); err != nil || labels(got) != want {
			t.Errorf("ScanProject(%s) = %s, %v; want %s", project, labels(got), err, want)
		}
	}
	if _, err := ScanProject(root, "locked"); err == nil {
		t.Error("ScanProject read the project it cannot list")
	}
}

// linkWorktree records the directory wt as the linked worktree name of the
// repository gitDir, as git worktree add does: <gitDir>/worktrees/<name>/
// gitdir names wt's .git file, absolute or relative to that directory, and
// the .git file of wt points back.
func linkWorktree(t *testing.T, gitDir, name, wt string, relative bool) {
	t.Helper()
	admin := filepath.Join(gitDir, "worktrees", name)
	if err := os.MkdirAll(admin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	dotGit := filepath.Join(wt, ".git")
	if relative {
		rel, err := filepath.Rel(admin, dotGit)
		if err != nil {
			t.Fatal(err)
		}
		dotGit = rel
	}
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(dotGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+admin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProjectWorktreesListsTheWorktreesGitRecordsElsewhere(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "dev")
	proj := bareProject(t, root, "proj")
	bare := filepath.Join(proj, ".bare")
	linkWorktree(t, bare, "main", filepath.Join(proj, "main"), false)
	linkWorktree(t, bare, "feat", filepath.Join(proj, "feat"), true)
	// elsewhere: absolute, relative, one named like a worktree inside the
	// project (git names it feat1), and one nested in a worktree
	linkWorktree(t, bare, "spike", filepath.Join(base, "elsewhere", "spike"), false)
	linkWorktree(t, bare, "rel", filepath.Join(base, "other", "rel"), true)
	linkWorktree(t, bare, "feat1", filepath.Join(base, "wt", "feat"), false)
	linkWorktree(t, bare, "agent", filepath.Join(proj, "main", ".claude", "worktrees", "agent"), false)
	// the one a merge prepares its commits in, which is nobody's
	linkWorktree(t, bare, "0011aabb", filepath.Join(bare, "devtools-merge", "0011aabb"), false)
	// one deleted since, which git would prune, and one whose record is
	// broken
	linkWorktree(t, bare, "gone", filepath.Join(base, "gone"), false)
	if err := os.RemoveAll(filepath.Join(base, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bare, "worktrees", "broken"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := ProjectWorktrees(root, "proj")
	if err != nil {
		t.Fatal(err)
	}
	want := []Target{
		{Label: "proj/agent", Project: "proj", Worktree: "agent", Path: filepath.Join(proj, "main", ".claude", "worktrees", "agent"), Kind: "worktree"},
		{Label: "proj/feat", Project: "proj", Worktree: "feat", Path: filepath.Join(proj, "feat"), Kind: "worktree"},
		{Label: "proj/feat1", Project: "proj", Worktree: "feat1", Path: filepath.Join(base, "wt", "feat"), Kind: "worktree"},
		{Label: "proj/main", Project: "proj", Worktree: "main", Path: filepath.Join(proj, "main"), Kind: "worktree"},
		{Label: "proj/rel", Project: "proj", Worktree: "rel", Path: filepath.Join(base, "other", "rel"), Kind: "worktree"},
		{Label: "proj/spike", Project: "proj", Worktree: "spike", Path: filepath.Join(base, "elsewhere", "spike"), Kind: "worktree"},
	}
	if len(got) != len(want) {
		t.Fatalf("ProjectWorktrees = %s, want %d targets", labels(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("target %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// ScanProject and Scan still list what lies inside the project alone.
	if inside, _ := ScanProject(root, "proj"); labels(inside) != "proj/feat,proj/main" {
		t.Errorf("ScanProject = %s", labels(inside))
	}
}

func TestProjectWorktreesGroupsAPlainRepositoryWithItsLinkedWorktrees(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "dev")
	makeRepo(t, filepath.Join(root, "systems"))
	makeRepo(t, filepath.Join(root, "alone"))
	gitDir := filepath.Join(root, "systems", ".git")
	linkWorktree(t, gitDir, "desktop", filepath.Join(base, "systems-wt", "desktop"), false)

	got, err := ProjectWorktrees(root, "systems")
	if err != nil {
		t.Fatal(err)
	}
	want := []Target{
		{Label: "systems/desktop", Project: "systems", Worktree: "desktop", Path: filepath.Join(base, "systems-wt", "desktop"), Kind: "worktree"},
		{Label: "systems/main", Project: "systems", Worktree: "main", Path: filepath.Join(root, "systems"), Kind: "worktree"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ProjectWorktrees = %+v, want %+v", got, want)
	}
	// a plain repository without linked worktrees stays a repo
	alone, err := ProjectWorktrees(root, "alone")
	if err != nil || len(alone) != 1 || alone[0].Kind != "repo" {
		t.Fatalf("ProjectWorktrees(alone) = %+v, %v", alone, err)
	}
	for _, project := range []string{"nothing", "a-file"} {
		if got, err := ProjectWorktrees(root, project); err != nil || got != nil {
			t.Errorf("ProjectWorktrees(%s) = %+v, %v", project, got, err)
		}
	}
}

func TestProjectWorktreesListsAWorktreeSpeltThroughASymlinkOnce(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	proj := bareProject(t, real, "proj")
	if err := os.Symlink(real, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	// git was given the root through the link
	linkWorktree(t, filepath.Join(proj, ".bare"), "main", filepath.Join(base, "link", "proj", "main"), false)

	got, err := ProjectWorktrees(real, "proj")
	if err != nil {
		t.Fatal(err)
	}
	if labels(got) != "proj/main" || got[0].Path != filepath.Join(proj, "main") {
		t.Fatalf("ProjectWorktrees = %+v", got)
	}
}

func TestProjectWorktreesFindsWhatGitWorktreeAddMade(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "dev")
	repo := filepath.Join(root, "repo")
	makeRepo(t, repo)
	gitCmd(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x")
	gitCmd(t, repo, "worktree", "add", "-q", "-b", "side", filepath.Join(base, "repo-wt", "side"))

	got, err := ProjectWorktrees(root, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if labels(got) != "repo/main,repo/side" {
		t.Fatalf("ProjectWorktrees = %+v", got)
	}
	if side, err := filepath.EvalSymlinks(filepath.Join(base, "repo-wt", "side")); err != nil || canonical(t, got[1].Path) != side {
		t.Fatalf("side worktree at %s, want %s (%v)", got[1].Path, side, err)
	}
}

func canonical(t *testing.T, path string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProjectsListsTheDirectoriesOfARoot(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"b", "a"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	got, err := Projects(root)
	if err != nil || strings.Join(got, ",") != "a,b" {
		t.Fatalf("Projects = %v, %v", got, err)
	}
	if got, err := Projects(filepath.Join(root, "missing")); err != nil || got != nil {
		t.Fatalf("Projects(missing) = %v, %v", got, err)
	}
}

func TestProjectWorktreesLeavesOutARecordWhoseDirectoryIsAnotherCheckout(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "dev")
	proj := bareProject(t, root, "proj")
	bare := filepath.Join(proj, ".bare")
	linkWorktree(t, bare, "main", filepath.Join(proj, "main"), false)
	// git recorded a worktree at reused; it was deleted, and an unrelated
	// repository was made there before git pruned the record
	linkWorktree(t, bare, "reused", filepath.Join(base, "reused"), false)
	if err := os.RemoveAll(filepath.Join(base, "reused")); err != nil {
		t.Fatal(err)
	}
	makeRepo(t, filepath.Join(base, "reused"))
	other := bareProject(t, base, "other")
	linkWorktree(t, filepath.Join(other, ".bare"), "theirs", filepath.Join(base, "theirs"), false)
	// a record of proj naming a worktree whose .git points at other's record
	if err := os.MkdirAll(filepath.Join(bare, "worktrees", "theirs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "worktrees", "theirs", "gitdir"), []byte(filepath.Join(base, "theirs", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := ProjectWorktrees(root, "proj")
	if err != nil || labels(got) != "proj/main" {
		t.Fatalf("ProjectWorktrees = %s, %v; want proj/main alone", labels(got), err)
	}
}

func TestProjectWorktreesNamesEveryWorktreeApart(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "dev")
	makeRepo(t, filepath.Join(root, "proj"))
	// directory and git's name are both main, which the checkout of the
	// repository itself is called
	linkWorktree(t, filepath.Join(root, "proj", ".git"), "main", filepath.Join(base, "x", "main"), false)
	got, err := ProjectWorktrees(root, "proj")
	if err != nil || labels(got) != "proj/main,proj/main-2" {
		t.Fatalf("ProjectWorktrees = %s, %v", labels(got), err)
	}
}

func TestProjectWorktreesFollowsASymlinkedBare(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "dev")
	store := bareProject(t, base, "store")
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(store, ".bare"), filepath.Join(proj, ".bare")); err != nil {
		t.Fatal(err)
	}
	linkWorktree(t, filepath.Join(proj, ".bare"), "spike", filepath.Join(base, "spike"), false)
	got, err := ProjectWorktrees(root, "proj")
	if err != nil || labels(got) != "proj/spike" {
		t.Fatalf("ProjectWorktrees = %s, %v", labels(got), err)
	}
}
