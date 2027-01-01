package devgit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func review(t *testing.T, dir, file string, max int) Review {
	t.Helper()
	r, err := WorktreeReview(context.Background(), dir, BaseMain, file, max)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// withoutPatch are the files as a test compares them.
func withoutPatch(files []ReviewFile) []ReviewFile {
	out := slices.Clone(files)
	for i := range out {
		out[i].Patch = ""
	}
	return out
}

func TestAReviewHoldsEveryKindOfChange(t *testing.T) {
	dir := newRepo(t, map[string]string{
		"edit.txt": manyLines, "gone.txt": "x\ny\n", "old name.txt": manyLines, "pic.bin": "a\x00b", "becomes": "text\n", "same.txt": "s\n",
	})
	// settings that change how the user reads diffs, and must not change
	// what is read here
	for _, kv := range []string{"diff.noprefix=true", "diff.mnemonicPrefix=true", "diff.context=0", "diff.suppressBlankEmpty=true", "diff.renames=false", "color.ui=always", "diff.external=false"} {
		k, v, _ := strings.Cut(kv, "=")
		gitCmd(t, dir, "config", k, v)
	}
	gitCmd(t, dir, "checkout", "-q", "-b", "side")
	writeFile(t, filepath.Join(dir, "edit.txt"), strings.Replace(manyLines, "five", "FIVE", 1))
	gitCmd(t, dir, "commit", "-q", "-am", "committed")
	gitCmd(t, dir, "rm", "-q", "gone.txt")
	gitCmd(t, dir, "mv", "old name.txt", "néw \"name\".txt")
	writeFile(t, filepath.Join(dir, "pic.bin"), "a\x00c")
	if err := os.Remove(filepath.Join(dir, "becomes")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("edit.txt", filepath.Join(dir, "becomes")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "untracked.txt"), "u\nv\n")
	before := gitOut(t, dir, "status", "--porcelain")

	r := review(t, dir, "", DiffMaxBytes)
	want := []ReviewFile{
		{Path: "becomes", Op: 'M', Additions: 1, Deletions: 1, typeChange: true},
		{Path: "edit.txt", Op: 'M', Additions: 1, Deletions: 1},
		{Path: "gone.txt", Op: 'D', Deletions: 2},
		{Path: "néw \"name\".txt", OldPath: "old name.txt", Op: 'R'},
		{Path: "pic.bin", Op: 'M', Binary: true},
		{Path: "untracked.txt", Op: 'A', Additions: 2},
	}
	if got := withoutPatch(r.Files); !reflect.DeepEqual(got, want) {
		t.Fatalf("the files are\n%+v, want\n%+v", got, want)
	}
	if r.Ref != "main" || r.Commit != strings.TrimSpace(gitOut(t, dir, "rev-parse", "main")) || r.Omitted != 0 || r.Additions != 4 || r.Deletions != 4 {
		t.Fatalf("the review is %s at %s, +%d -%d", r.Ref, r.Commit, r.Additions, r.Deletions)
	}
	all := ""
	for _, f := range r.Files {
		n := 1
		if f.Path == "becomes" {
			n = 2
		}
		if !strings.HasPrefix(f.Patch, "diff --git ") || strings.Count(f.Patch, "diff --git ") != n {
			t.Errorf("the part of %s is\n%s", f.Path, f.Patch)
		}
		all += f.Patch
	}
	if all != r.Patch {
		t.Error("the parts are not the patch")
	}
	edit := r.Files[1].Patch
	if !strings.Contains(edit, "--- a/edit.txt\n+++ b/edit.txt\n@@ -2,7 +2,7 @@") || !strings.Contains(edit, "\n-five\n+FIVE\n six\n") {
		t.Errorf("the part of edit.txt is\n%s", edit)
	}
	if after := gitOut(t, dir, "status", "--porcelain"); after != before {
		t.Errorf("the worktree changed from\n%s\nto\n%s", before, after)
	}

	// each file alone is what it is among the others
	for _, f := range r.Files {
		one := review(t, dir, f.Path, DiffMaxBytes)
		if len(one.Files) != 1 || !reflect.DeepEqual(one.Files[0], f) || one.Patch != f.Patch {
			t.Errorf("%s alone is\n%+v, want\n%+v", f.Path, one.Files, f)
		}
		if one.Additions != 4 || one.Deletions != 4 || one.Omitted != 0 {
			t.Errorf("%s alone has the totals +%d -%d", f.Path, one.Additions, one.Deletions)
		}
	}
	for _, path := range []string{"same.txt", "*.txt", "nothing", "-x"} {
		if one := review(t, dir, path, DiffMaxBytes); len(one.Files) != 0 || one.Patch != "" {
			t.Errorf("%q has %+v", path, one.Files)
		}
	}
}

func TestAReviewKeepsWholeFilesOfAPatchThatIsTooLong(t *testing.T) {
	dir := newRepo(t, map[string]string{"x": "x\n"})
	gitCmd(t, dir, "checkout", "-q", "-b", "side")
	writeFile(t, filepath.Join(dir, "a"), "small\n")
	writeFile(t, filepath.Join(dir, "b"), strings.Repeat("a line of it\n", 1000))
	writeFile(t, filepath.Join(dir, "c"), "small too\n")
	r := review(t, dir, "", 4096)
	if len(r.Files) != 3 || r.Files[0].Truncated || !r.Files[1].Truncated || r.Files[2].Truncated {
		t.Fatalf("the files are %+v", withoutPatch(r.Files))
	}
	if r.Files[1].Patch != "" || r.Files[1].Additions != 1000 || r.Additions != 1002 || r.Patch != r.Files[0].Patch+r.Files[2].Patch || len(r.Patch) > 4096 {
		t.Fatalf("the patch is\n%s", r.Patch)
	}
	one := review(t, dir, "b", 4096)
	if f := one.Files[0]; !f.Truncated || len(f.Patch) > 4096 || len(f.Patch) < 4096-20 || !strings.HasSuffix(f.Patch, "\n+a line of it\n") || one.Patch != f.Patch {
		t.Fatalf("b alone is %+v", f)
	}
}

func TestAReviewNamesTwoThousandFilesAndCountsTheRest(t *testing.T) {
	dir := newRepo(t, map[string]string{"x": "x\n"})
	gitCmd(t, dir, "checkout", "-q", "-b", "side")
	for i := range reviewMaxFiles + 5 {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("f%05d", i)), "1\n")
	}
	r := review(t, dir, "", DiffMaxBytes)
	if len(r.Files) != reviewMaxFiles || r.Omitted != 5 || r.Additions != reviewMaxFiles+5 {
		t.Fatalf("%d files, %d omitted, +%d", len(r.Files), r.Omitted, r.Additions)
	}
	last := fmt.Sprintf("f%05d", reviewMaxFiles+4)
	if one := review(t, dir, last, DiffMaxBytes); len(one.Files) != 1 || one.Files[0].Path != last || one.Patch == "" {
		t.Fatalf("the last file alone is %+v", one.Files)
	}
}

func TestAReviewOfAFileWhereADirectoryWas(t *testing.T) {
	dir := newRepo(t, map[string]string{"d/one": "1\n", "d/two": "2\n"})
	gitCmd(t, dir, "checkout", "-q", "-b", "side")
	if err := os.RemoveAll(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "d"), "a file\n")
	one := review(t, dir, "d", DiffMaxBytes)
	if len(one.Files) != 1 || one.Files[0].Path != "d" || !strings.Contains(one.Patch, "+a file\n") || strings.Count(one.Patch, "diff --git") != 1 {
		t.Fatalf("d alone is %+v", one.Files)
	}
}

// The readers take the output of git as it comes, cut anywhere.
func TestAReviewIsReadHoweverItIsCut(t *testing.T) {
	raw := ":100644 100644 1 2 M\x00a\x00:100644 100644 1 2 R090\x00b\x00c\x001\t2\ta\x003\t4\t\x00b\x00c\x00"
	patch := "diff --git a/a b/a\n@@ -1 +1 @@\n-d\n+diff --git x\ndiff --git a/b b/c\n@@ -1 +1 @@\n-1\n+2\n"
	for size := 1; size < 30; size++ {
		c := &changeReader{stop: func() { t.Fatal("stopped") }}
		for p := range slices.Chunk([]byte(raw), size) {
			c.Write(p)
		}
		want := []ReviewFile{{Path: "a", Op: 'M', Additions: 1, Deletions: 2}, {Path: "c", OldPath: "b", Op: 'R', Additions: 3, Deletions: 4}}
		if c.err != nil || !reflect.DeepEqual(c.list.files, want) || c.list.additions != 4 || c.list.deletions != 6 {
			t.Fatalf("in pieces of %d: %+v, %v", size, c.list, c.err)
		}
		files := slices.Clone(want)
		w := &patchReader{files: files, room: 1000, stop: func() {}}
		for p := range slices.Chunk([]byte(patch), size) {
			w.Write(p)
		}
		w.endFile()
		if files[0].Patch+files[1].Patch != patch || !strings.HasPrefix(files[1].Patch, "diff --git a/b") {
			t.Fatalf("in pieces of %d the parts are\n%s\nand\n%s", size, files[0].Patch, files[1].Patch)
		}
	}
}
