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
