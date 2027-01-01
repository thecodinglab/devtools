package devgit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A file that main ignores may hold what is nowhere else, a .env say; a
// branch that tracks one of its name must not write over it.
func TestAnIgnoredFileInMainIsNotWrittenOver(t *testing.T) {
	for _, c := range []struct{ name, incoming, there string }{
		{"a file", "local.env", "local.env"},
		{"a file where a directory comes", "local.env/x", "local.env"},
		{"a directory where a file comes", "local.env", "local.env/x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.commit(w.main, "ignore", map[string]string{".gitignore": "*.env\n*.log\n"})
			writeFile(t, filepath.Join(w.feature, c.incoming), "tracked\n")
			gitCmd(t, w.feature, "add", "-f", c.incoming)
			gitCmd(t, w.feature, "commit", "-q", "-m", "track it")
			writeFile(t, filepath.Join(w.main, c.there), "a secret\n")
			for _, style := range []string{MergeRebase, MergeSquash} {
				if e := w.refused(context.Background(), w.request(style), MergeBlocked); !strings.Contains(e.Text, "local.env") {
					t.Fatalf("it says %q", e.Text)
				}
			}
			// devtools merge says the same
			before := w.picture()
			if _, err := MergeWorktreeToMain(context.Background(), w.root, "widgets", "feature-x", MergeOptions{Terminal: true}); err == nil {
				t.Fatal("devtools merge wrote over it")
			}
			w.same(before)
		})
	}
}

func TestAnUpdateDoesNotWriteOverAnIgnoredFileInMain(t *testing.T) {
	root := t.TempDir()
	remote := createRemote(t, "main")
	clone, err := Clone(root, remote, "widgets")
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	gitCmd(t, root, "clone", "-q", remote, other)
	writeFile(t, filepath.Join(other, "local.env"), "tracked\n")
	gitCmd(t, other, "add", "-A")
	gitCmd(t, other, "commit", "-q", "-m", "track it")
	gitCmd(t, other, "push", "-q", "origin", "main")
	writeFile(t, filepath.Join(clone.BarePath, "info", "exclude"), "*.env\n")
	secret := filepath.Join(clone.WorktreePath, "local.env")
	writeFile(t, secret, "a secret\n")
	_, err = UpdateMainWorktree(root, "widgets")
	if b, _ := os.ReadFile(secret); string(b) != "a secret\n" {
		t.Fatalf("the file holds %q", b)
	}
	if err == nil || !strings.Contains(err.Error(), "local.env") {
		t.Fatalf("it gave %v", err)
	}
}

// The branch follows main into its worktree, where the same can happen.
func TestAnIgnoredFileInTheWorktreeIsNotWrittenOver(t *testing.T) {
	for _, c := range []struct{ name, incoming, there string }{
		{"a file", "local.env", "local.env"},
		{"a file where a directory comes", "local.env/x", "local.env"},
		{"a directory where a file comes", "local.env", "local.env/x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n", ".gitignore": "*.env\n*.log\n"})
			w.commit(w.main, "theirs", map[string]string{c.incoming: "tracked\n"})
			writeFile(t, filepath.Join(w.feature, c.there), "a secret\n")
			r := w.request(MergeRebase)
			report := w.merged(r)
			if len(report.Unfinished) != 1 || report.Unfinished[0].Step != "reset" || !strings.Contains(report.Unfinished[0].Text, "local.env") || report.Branch != r.Head {
				t.Fatalf("the report is %+v", report)
			}
			if headOf(t, w.feature) != r.Head || content(t, w.feature)[c.there] != "a secret\n" {
				t.Fatal("the branch was moved or the file is lost")
			}
		})
	}
	t.Run("a tracked file that becomes a directory", func(t *testing.T) {
		w := newMergeWorld(t)
		w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n"})
		if err := os.Remove(filepath.Join(w.main, "README.md")); err != nil {
			t.Fatal(err)
		}
		w.commit(w.main, "theirs", map[string]string{"README.md/x": "x\n"})
		if report := w.merged(w.request(MergeRebase)); report.Unfinished != nil || headOf(t, w.feature) != report.Main {
			t.Fatalf("the report is %+v", report)
		}
	})
}

// main took a commit of the branch and took it back, so its change is not
// in main, though git finds the same patch there and would pass over it.
func TestACommitThatMainTookBackIsMergedAgain(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "first", map[string]string{"a.txt": "a\n"})
	w.commit(w.feature, "second", map[string]string{"b.txt": "b\n"})
	w.commit(w.main, "elsewhere", map[string]string{"c.txt": "c\n"})
	gitCmd(t, w.main, "cherry-pick", "feature/x~1")
	gitCmd(t, w.main, "revert", "--no-edit", "HEAD")
	report := w.merged(w.request(MergeRebase))
	if files := content(t, w.main); files["a.txt"] != "a\n" || files["b.txt"] != "b\n" || report.Commits != 2 {
		t.Fatalf("the report is %+v, main holds %v", report, files)
	}
}

// One that main still has is not merged twice.
func TestACommitThatMainHasIsPassedOver(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "first", map[string]string{"a.txt": "a\n"})
	w.commit(w.feature, "second", map[string]string{"b.txt": "b\n"})
	w.commit(w.main, "elsewhere", map[string]string{"c.txt": "c\n"})
	gitCmd(t, w.main, "cherry-pick", "feature/x~1")
	report := w.merged(w.request(MergeRebase))
	if got := w.subjects(w.main); report.Commits != 1 || got != "second,first,elsewhere,base,init" {
		t.Fatalf("the report is %+v, main holds %s", report, got)
	}
}

// git worktree remove refuses a worktree with a submodule in it, whose own
// repository lies in the git directory of the worktree: commits there are
// nowhere else.
func TestAWorktreeWithASubmoduleIsNotRemoved(t *testing.T) {
	for _, c := range []struct {
		name string
		work func(w *mergeWorld, sub string)
	}{
		{"with a changed file that is not told", func(w *mergeWorld, sub string) {
			gitCmd(w.t, w.feature, "config", "submodule.lib.ignore", "all")
			writeFile(w.t, filepath.Join(sub, "README.md"), "mine\n")
		}},
		{"with an ignored file", func(w *mergeWorld, sub string) {
			writeFile(w.t, strings.TrimSpace(gitOut(w.t, sub, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")), "*.log\n")
			writeFile(w.t, filepath.Join(sub, "x.log"), "mine\n")
		}},
		{"with a commit on a branch of its own", func(w *mergeWorld, sub string) {
			gitCmd(w.t, sub, "checkout", "-q", "-b", "side")
			gitCmd(w.t, sub, "commit", "-q", "--allow-empty", "-m", "mine")
			gitCmd(w.t, sub, "checkout", "-q", "--detach", "side~1")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			gitCmd(t, w.main, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", createRemote(t, "main"), "lib")
			w.commit(w.main, "with a submodule", nil)
			gitCmd(t, w.feature, "merge", "-q", "--ff-only", "main")
			w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n"})
			gitCmd(t, w.feature, "-c", "protocol.file.allow=always", "submodule", "--quiet", "update", "--init")
			sub := filepath.Join(w.feature, "lib")
			c.work(w, sub)
			before := treeFiles(t, sub)
			r := w.request(MergeRebase)
			r.Remove = true
			report := w.merged(r)
			if report.Removed || len(report.Unfinished) != 1 || report.Unfinished[0].Step != "remove" || !strings.Contains(report.Unfinished[0].Text, "submodule") {
				t.Fatalf("the report is %+v", report)
			}
			after := treeFiles(t, sub)
			for name, was := range before {
				if after[name] != was {
					t.Errorf("%s was changed", name)
				}
			}
			gitCmd(t, sub, "status")
		})
	}
	t.Run("that is not checked out", func(t *testing.T) {
		w := newMergeWorld(t)
		gitCmd(t, w.main, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", createRemote(t, "main"), "lib")
		w.commit(w.main, "with a submodule", nil)
		gitCmd(t, w.feature, "merge", "-q", "--ff-only", "main")
		w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n"})
		r := w.request(MergeRebase)
		r.Remove = true
		if report := w.merged(r); !report.Removed || report.Unfinished != nil {
			t.Fatalf("the report is %+v", report)
		}
	})
}

// The end of ctx no longer decides once main is about to move: what is told
// is what became of it.
func TestAMergeWhoseTimeEndsWhileMainMovesTellsWhatBecameOfIt(t *testing.T) {
	for _, c := range []struct{ name, ends string }{{"main moves", "exit 0"}, {"main stays", "echo main is closed; exit 1"}} {
		t.Run(c.name, func(t *testing.T) {
			w := parted(t)
			w.rewrites = true
			in, on := filepath.Join(w.root, "in"), filepath.Join(w.root, "on")
			w.hook("reference-transaction", `[ "$1" = prepared ] && grep -q "refs/heads/main" && { touch `+in+`; while [ ! -e `+on+` ]; do sleep 0.05; done; `+c.ends+`; }; exit 0`)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				for until := time.Now().Add(30 * time.Second); !exists(in) && time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
				}
				cancel()
				_ = os.WriteFile(on, nil, 0o600)
			}()
			r := w.request(MergeRebase)
			report, err := MergeWorktree(ctx, r)
			if ctx.Err() == nil {
				t.Fatal("the hook did not run")
			}
			if c.name == "main moves" {
				if err != nil || report.Main != headOf(t, w.main) || report.Branch != report.Main {
					t.Fatalf("it gave %+v, %v", report, err)
				}
				return
			}
			var e *MergeError
			if !errors.As(err, &e) || e.Reason != MergeHook || !strings.Contains(e.Text, "main is closed") || headOf(t, w.main) != r.Main {
				t.Fatalf("it gave %v", err)
			}
		})
	}
}

// A commit made while the worktree is being removed is on the branch, which
// then stays.
func TestABranchThatMovedIsNotDeletedWithItsWorktree(t *testing.T) {
	w := parted(t)
	old := headOf(t, w.feature)
	w.commit(w.feature, "late", map[string]string{"late.txt": "x\n"})
	late := headOf(t, w.feature)
	if err := deleteBranchAt(context.Background(), w.bare, "feature/x", old); err == nil || !strings.Contains(err.Error(), "feature/x") {
		t.Fatalf("it gave %v", err)
	}
	if got := headOf(t, w.feature); got != late {
		t.Fatalf("the branch is at %s, want %s", got, late)
	}
}

// foldsNames says whether the disk of the tests takes two spellings of a
// name for one file.
func foldsNames(t *testing.T, a, b string) bool {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, a), "x")
	return exists(filepath.Join(dir, b))
}

// commitPath commits a file under exactly this name on top of main, as a
// disk that tells names apart does.
func (w *mergeWorld) commitPath(name string) {
	w.t.Helper()
	other := filepath.Join(w.t.TempDir(), "object")
	writeFile(w.t, other, "tracked\n")
	blob := strings.TrimSpace(gitOut(w.t, w.main, "hash-object", "-w", other))
	gitCmd(w.t, w.main, "-c", "core.precomposeunicode=false", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
	gitCmd(w.t, w.main, "commit", "-q", "-m", "theirs")
	gitCmd(w.t, w.main, "-c", "core.precomposeunicode=false", "reset", "-q", "--hard")
}

// A disk that folds case, or the two ways to write an accent, has the file
// under another spelling than the one that comes.
func TestAnIgnoredFileOfAnotherSpellingIsNotWrittenOver(t *testing.T) {
	const nfc, nfd = "caf\u00e9", "cafe\u0301"
	for _, c := range []struct{ name, there, incoming string }{
		{"case of a file", "local.env", "LOCAL.env"},
		{"case of a directory", "local.env/x", "LOCAL.env/x"},
		{"case of a file where a directory comes", "local.env", "LOCAL.env/x"},
		{"case of a directory where a file comes", "local.env/x", "LOCAL.env"},
		{"composed", nfd + ".env", nfc + ".env"},
		{"decomposed", nfc + ".env", nfd + ".env"},
		{"composed directory", nfd + "/x.env", nfc + "/x.env"},
		{"decomposed directory", nfc + "/x.env", nfd + "/x.env"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !foldsNames(t, strings.Split(c.there, "/")[0], strings.Split(c.incoming, "/")[0]) {
				t.Skip("this disk tells the names apart")
			}
			setup := func() *mergeWorld {
				w := newMergeWorld(t)
				writeFile(t, filepath.Join(w.bare, "info", "exclude"), "*.env\n*.ENV\n")
				w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n"})
				return w
			}
			t.Run("in the worktree", func(t *testing.T) {
				w := setup()
				w.commitPath(c.incoming)
				secret := filepath.Join(w.feature, c.there)
				writeFile(t, secret, "a secret\n")
				r := w.request(MergeRebase)
				report, err := MergeWorktree(context.Background(), r)
				if err != nil {
					t.Fatal(err)
				}
				if b, _ := os.ReadFile(secret); string(b) != "a secret\n" {
					t.Fatalf("the file holds %q", b)
				}
				if len(report.Unfinished) != 1 || report.Unfinished[0].Step != "reset" || headOf(t, w.feature) != r.Head {
					t.Fatalf("the report is %+v", report)
				}
			})
			t.Run("in main", func(t *testing.T) {
				w := setup()
				w.commitPath(c.incoming)
				theirs := headOf(t, w.main)
				gitCmd(t, w.main, "reset", "-q", "--hard", "main~1")
				gitCmd(t, w.feature, "reset", "-q", "--hard", theirs)
				secret := filepath.Join(w.main, c.there)
				writeFile(t, secret, "a secret\n")
				before := headOf(t, w.main)
				_, err := MergeWorktree(context.Background(), w.request(MergeRebase))
				if b, _ := os.ReadFile(secret); string(b) != "a secret\n" {
					t.Fatalf("the file holds %q", b)
				}
				var e *MergeError
				if !errors.As(err, &e) || e.Reason != MergeBlocked || headOf(t, w.main) != before {
					t.Fatalf("it gave %v", err)
				}
			})
		})
	}
}

// A file that is only renamed to another spelling is git's own.
func TestATrackedFileOfAnotherSpellingIsNoneInTheWay(t *testing.T) {
	w := newMergeWorld(t)
	w.commit(w.feature, "mine", map[string]string{"a.txt": "a\n"})
	gitCmd(t, w.main, "mv", "README.md", "readme.md")
	w.commit(w.main, "theirs", nil)
	if report := w.merged(w.request(MergeRebase)); report.Unfinished != nil || headOf(t, w.feature) != report.Main {
		t.Fatalf("the report is %+v", report)
	}
}

// What is added to the index while main moves is unstaged by a reset, and
// would then look like a file git never knew, which devtools merge removes.
func TestAFileAddedDuringTheMergeIsNotLost(t *testing.T) {
	setup := func(t *testing.T, onTop bool) *mergeWorld {
		w := parted(t)
		if onTop {
			w = newMergeWorld(t)
			w.commit(w.feature, "first", map[string]string{"a.txt": "a\n"})
		}
		writeFile(t, filepath.Join(w.feature, "late.txt"), "mine\n")
		w.hook("post-merge", "unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_PREFIX; cd "+w.feature+" && git add late.txt")
		return w
	}
	for name, onTop := range map[string]bool{"a rebase": false, "a branch on top of main": true} {
		t.Run(name, func(t *testing.T) {
			w := setup(t, onTop)
			merged, err := MergeWorktreeToMain(context.Background(), w.root, "widgets", "feature-x", MergeOptions{Terminal: true})
			if err == nil {
				_, err = RemoveWorktree(w.root, "widgets", "feature-x", RemoveOptions{Force: true, DeleteBranch: true, Merged: &merged})
			}
			if err == nil || !strings.Contains(err.Error(), "merged into main") {
				t.Errorf("it gave %v", err)
			}
			if !exists(w.feature) {
				t.Fatal("the worktree is gone")
			}
			if got := gitOut(t, w.feature, "status", "--porcelain"); got != "A  late.txt\n" {
				t.Fatalf("the worktree is\n%s", got)
			}
		})
	}
	for _, remove := range []bool{false, true} {
		t.Run("from afar", func(t *testing.T) {
			w := setup(t, false)
			r := w.request(MergeRebase)
			r.IgnoreUntracked, r.Remove = true, remove
			report := w.merged(r)
			if report.Removed || len(report.Unfinished) == 0 || report.Branch != r.Head || headOf(t, w.feature) != r.Head {
				t.Fatalf("the report is %+v", report)
			}
			if got := gitOut(t, w.feature, "status", "--porcelain"); got != "A  late.txt\n" {
				t.Fatalf("the worktree is\n%s", got)
			}
		})
	}
}

// git branch -D refuses a branch that another worktree uses.
func TestABranchThatAnotherWorktreeUsesIsNotDeleted(t *testing.T) {
	for _, c := range []struct {
		name string
		use  func(w *mergeWorld, other string)
	}{
		{"checked out", func(w *mergeWorld, other string) {}},
		{"in a rebase", func(w *mergeWorld, other string) {
			w.hook("post-checkout", "exit 0")
			gitCmd(w.t, other, "-c", "sequence.editor=echo break >", "rebase", "-q", "-i", "--force-rebase", "HEAD~1")
		}},
		{"in a bisect", func(w *mergeWorld, other string) {
			gitCmd(w.t, other, "bisect", "start", "HEAD", "HEAD~2")
		}},
	} {
		for _, afar := range []bool{false, true} {
			t.Run(c.name, func(t *testing.T) {
				w := newMergeWorld(t)
				for _, name := range []string{"a", "b", "c"} {
					w.commit(w.feature, name, map[string]string{name + ".txt": name})
				}
				other := filepath.Join(w.root, "other")
				gitCmd(t, w.main, "worktree", "add", "-q", "-f", other, "feature/x")
				c.use(w, other)
				head := headOf(t, w.feature)
				var said string
				if afar {
					r := w.request(MergeRebase)
					r.Remove = true
					report := w.merged(r)
					if len(report.Unfinished) == 0 {
						t.Fatalf("the report is %+v", report)
					}
					said = report.Unfinished[0].Text
				} else {
					merged, err := MergeWorktreeToMain(context.Background(), w.root, "widgets", "feature-x", MergeOptions{Terminal: true})
					if err != nil {
						t.Fatal(err)
					}
					if _, err = RemoveWorktree(w.root, "widgets", "feature-x", RemoveOptions{Force: true, DeleteBranch: true, Merged: &merged}); err == nil {
						t.Fatal("it says that all is done")
					}
					said = err.Error()
				}
				if !strings.Contains(said, other) {
					t.Errorf("it says %q", said)
				}
				if got := strings.TrimSpace(gitOut(t, w.main, "rev-parse", "refs/heads/feature/x")); got != head {
					t.Fatalf("the branch is at %s, want %s", got, head)
				}
			})
		}
	}
}
