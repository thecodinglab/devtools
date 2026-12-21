package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/hub"
)

// A worktree the hub lists from git's records, outside its project's
// directory, is not merged: devgit would find a worktree of that name
// inside the project, another one or none.
func TestMergeRefusesAWorktreeOutsideItsProject(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "proj", "spike")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, item := range []hub.Item{
		{Kind: hub.KindWorktree, Project: "proj", Worktree: "spike", Root: root, Path: filepath.Join(t.TempDir(), "spike")},
		{Kind: hub.KindWorktree, Project: "systems", Worktree: "main", Root: root, Path: filepath.Join(root, "systems")},
		{Kind: hub.KindWorktree, Project: "proj", Worktree: "spike", Path: inside},
		// a name devgit normalises to another worktree of the project
		{Kind: hub.KindWorktree, Project: "proj", Worktree: "spike ", Root: root, Path: filepath.Join(root, "proj", "spike ")},
	} {
		_, err := hubActions{}.Merge(item)
		if err == nil || !strings.Contains(err.Error(), "merge it with git") {
			t.Errorf("Merge(%s) = %v, want a refusal", item.Path, err)
		}
	}
}
