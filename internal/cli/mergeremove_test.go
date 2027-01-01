package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/backend"
	"devtools/internal/devgit"
	"devtools/internal/hub"
	"devtools/internal/mux"
)

// leavingMux does something when it is asked to leave the feature, which
// is between the merge and the removal.
type leavingMux struct {
	*recordingMux
	onLeave func()
}

func (m leavingMux) Leave(dir, fallbackDir, fallbackName string) (func() error, error) {
	m.onLeave()
	return m.recordingMux.Leave(dir, fallbackDir, fallbackName)
}

// mergedProject is a project with a feature branch of one commit.
func mergedProject(t *testing.T) (root, main, feature string) {
	t.Helper()
	t.Setenv("DEVTOOLS_MULTIPLEXER", "tmux")
	root = t.TempDir()
	t.Setenv("DEVTOOLS_ROOT", root)
	identity(t)
	clone, err := devgit.Clone(root, createRemote(t), "widgets")
	if err != nil {
		t.Fatal(err)
	}
	added, err := devgit.AddWorktree(root, "widgets", "feature/x", "main")
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, added.WorktreePath, "a.txt", "a\n", "a")
	return root, clone.WorktreePath, added.WorktreePath
}

// What is committed or written in the feature between the merge and the
// removal is in no other place: the worktree and its branch stay.
func TestMergeKeepsAWorktreeThatWasWrittenInSince(t *testing.T) {
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		since func(t *testing.T, feature string)
		check func(t *testing.T, main, feature string)
	}{
		{"a commit", func(t *testing.T, feature string) { commitFile(t, feature, "late.txt", "late\n", "late") },
			func(t *testing.T, main, feature string) {
				if got := strings.TrimSpace(gitOut(t, main, "log", "-1", "--format=%s", "feature/x")); got != "late" {
					t.Fatalf("the branch is at %q", got)
				}
			}},
		{"a tracked file", func(t *testing.T, feature string) { write(t, filepath.Join(feature, "a.txt"), "late\n") }, nil},
		{"another branch", func(t *testing.T, feature string) { gitCmd(t, feature, "checkout", "-q", "-b", "other") },
			func(t *testing.T, main, feature string) { gitOut(t, main, "rev-parse", "--verify", "refs/heads/other") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, main, feature := mergedProject(t)
			r := &recordingMux{name: mux.Tmux}
			useRecording(t, r)
			openBackend = func(mux.Backend, mux.Context, backend.Deps) (mux.Multiplexer, error) {
				return leavingMux{r, func() { c.since(t, feature) }}, nil
			}
			changeCwd(t, feature)
			var stderr strings.Builder
			if code := Run([]string{"merge"}, io.Discard, &stderr); code == 0 {
				t.Error("merge says that all is done")
			}
			if _, err := os.Stat(filepath.Join(main, "a.txt")); err != nil {
				t.Fatalf("main lacks the feature's commit: %v", err)
			}
			if _, err := os.Stat(feature); err != nil {
				t.Fatalf("the worktree is gone: %v", err)
			}
			if c.check != nil {
				c.check(t, main, feature)
			}
			if !strings.Contains(stderr.String(), "merged into main") {
				t.Errorf("it says %q", stderr.String())
			}
		})
	}
}

// The hub merges and removes by itself; a hook of the merge commits here.
func TestHubMergeKeepsAWorktreeWithALaterCommit(t *testing.T) {
	root, main, feature := mergedProject(t)
	hook := filepath.Join(root, "widgets", ".bare", "hooks", "post-merge")
	script := "#!/bin/sh\nunset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_PREFIX\ncd " + feature + " && git commit -q --allow-empty -m late\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	item := hub.Item{Kind: hub.KindWorktree, Root: root, Project: "widgets", Worktree: "feature-x", Path: feature}
	_, err := hubActions{}.Merge(item)
	if got := strings.TrimSpace(gitOut(t, main, "log", "-1", "--format=%s", "feature/x")); got != "late" {
		t.Fatalf("the branch is at %q", got)
	}
	if err == nil || !strings.Contains(err.Error(), "merged into main") {
		t.Fatalf("it gave %v", err)
	}
}
