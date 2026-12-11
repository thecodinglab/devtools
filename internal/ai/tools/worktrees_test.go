package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"devtools/internal/ai/index"
	"devtools/internal/ai/store"
	"devtools/internal/testkit"
)

// gitWorld is a machine with real git worktrees: a workspace root holding
// the bare-layout project proj, cloned from a repository of one commit A
// (a.txt), with the worktrees main (at A, clean) and feat. feat committed
// B (b.txt) and C (c.txt); its upstream is the local branch pushed, at a
// commit P on top of B, so that feat is one ahead and one behind; and it
// has a.txt changed and the untracked file u.txt. Beside proj the root
// holds the plain repository other. plain is a directory outside the
// root. Every directory is canonical.
type gitWorld struct {
	t                                  *testing.T
	root, proj, main, feat, other      string
	plain                              string
	state                              store.Dir
	tools                              *Tools
	commitA, commitB, commitC, commitP string
}

func newGitWorld(t *testing.T) *gitWorld {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &gitWorld{t: t, root: filepath.Join(base, "ws"), plain: filepath.Join(base, "plain")}
	w.proj = filepath.Join(w.root, "proj")
	w.main, w.feat, w.other = filepath.Join(w.proj, "main"), filepath.Join(w.proj, "feat"), filepath.Join(w.root, "other")
	src := filepath.Join(base, "src")
	for _, d := range []string{src, w.proj, w.plain, w.other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, src, "init", "-q", "-b", "main")
	write(t, filepath.Join(src, "a.txt"), "one\n")
	gitT(t, src, "add", "a.txt")
	gitT(t, src, "commit", "-q", "-m", "A")
	w.commitA = gitT(t, src, "rev-parse", "HEAD")
	gitT(t, w.proj, "clone", "-q", "--bare", src, ".bare")
	gitT(t, w.proj, "--git-dir", ".bare", "worktree", "add", "-q", w.main, "main")
	gitT(t, w.proj, "--git-dir", ".bare", "worktree", "add", "-q", "-b", "feat", w.feat, "main")
	write(t, filepath.Join(w.feat, "b.txt"), "bee\n")
	gitT(t, w.feat, "add", "b.txt")
	gitT(t, w.feat, "commit", "-q", "-m", "B")
	w.commitB = gitT(t, w.feat, "rev-parse", "HEAD")
	w.commitP = gitT(t, w.feat, "commit-tree", "-p", w.commitB, "-m", "P", w.commitB+"^{tree}")
	gitT(t, w.feat, "update-ref", "refs/heads/pushed", w.commitP)
	gitT(t, w.feat, "branch", "-q", "--set-upstream-to=pushed")
	write(t, filepath.Join(w.feat, "c.txt"), "sea\n")
	gitT(t, w.feat, "add", "c.txt")
	gitT(t, w.feat, "commit", "-q", "-m", "C")
	w.commitC = gitT(t, w.feat, "rev-parse", "HEAD")
	write(t, filepath.Join(w.feat, "a.txt"), "one\ntwo\n")
	write(t, filepath.Join(w.feat, "u.txt"), "untracked\n")

	gitT(t, w.other, "init", "-q", "-b", "main")
	gitT(t, w.other, "commit", "-q", "--allow-empty", "-m", "init")

	w.state = store.At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	if err := w.state.Make(); err != nil {
		t.Fatal(err)
	}
	w.tools = &Tools{Index: &index.Index{Dir: w.state, Roots: []string{w.root}, Codex: noCodex{}, Machine: "box-1"}}
	return w
}

// gitT runs git in dir and returns its output without the trailing line
// end, failing the test when git fails.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// run runs a tool for c with the arguments, a JSON text.
func (w *gitWorld) run(c Caller, name, args string) (Result, error) {
	return w.tools.Run(context.Background(), c, name, json.RawMessage(args))
}

// list runs worktrees_list for a caller in cwd and returns its value.
func (w *gitWorld) list(cwd, args string) (worktreesOutput, Result) {
	w.t.Helper()
	res, err := w.run(Caller{Cwd: cwd}, NameWorktrees, args)
	if err != nil {
		w.t.Fatalf("worktrees_list %s from %s: %v", args, cwd, err)
	}
	return res.Value.(worktreesOutput), res
}

// labels are the project/worktree of each listed worktree.
func labels(out worktreesOutput) []string {
	var l []string
	for _, wt := range out.Worktrees {
		l = append(l, wt.Project+"/"+wt.Worktree)
	}
	return l
}

func TestWorktreesListDefaultsToTheCallersProjectAndNamesBranchChangesAheadBehind(t *testing.T) {
	w := newGitWorld(t)
	out, res := w.list(w.feat, `{}`)
	if got := labels(out); !slices.Equal(got, []string{"proj/feat", "proj/main"}) {
		t.Fatalf("from feat the list is %v, want proj's two worktrees", got)
	}
	feat, main := out.Worktrees[0], out.Worktrees[1]
	if feat.Branch != "feat" || feat.Changed != 1 || feat.Ahead != 1 || feat.Behind != 1 || feat.Upstream != "pushed" ||
		feat.Path != w.feat || feat.Error != "" || feat.Detached {
		t.Errorf("feat is %+v, want branch feat, 1 changed, 1 ahead and behind pushed", feat)
	}
	if main.Branch != "main" || main.Changed != 0 || main.Ahead != 0 || main.Behind != 0 || main.Upstream != "" || main.Error != "" {
		t.Errorf("main is %+v, want clean on main without an upstream", main)
	}
	if out.Project != "proj" || out.Machine != "box-1" || !out.Untrusted || out.Truncated {
		t.Errorf("the list is %+v", out)
	}
	// The branch and the path are inside the fence, the machine before it.
	open := strings.Index(res.Text, "```")
	if open < 0 || !strings.Contains(res.Text[:open], "box-1") || !strings.Contains(res.Text[open:], `"branch": "feat"`) ||
		!strings.Contains(res.Text[open:], w.feat) || strings.Contains(res.Text[:open], w.feat) {
		t.Errorf("the text is not fenced as it should be:\n%s", res.Text)
	}

	// A spelling of the caller's directory through a symbolic link, as
	// macOS gives /tmp for /private/tmp, finds the same project.
	link := filepath.Join(filepath.Dir(w.root), "link")
	if err := os.Symlink(w.root, link); err != nil {
		t.Fatal(err)
	}
	if out, _ := w.list(filepath.Join(link, "proj", "main"), `{}`); !slices.Equal(labels(out), []string{"proj/feat", "proj/main"}) {
		t.Errorf("through a link the list is %v", labels(out))
	}
	// In the plain repository its one worktree; another project by name;
	// outside every project, every project of the root.
	if out, _ := w.list(w.other, `{}`); !slices.Equal(labels(out), []string{"other/main"}) || out.Worktrees[0].Branch != "main" {
		t.Errorf("from other the list is %+v", out.Worktrees)
	}
	if out, _ := w.list(w.feat, `{"project":"other"}`); !slices.Equal(labels(out), []string{"other/main"}) {
		t.Errorf("project other is %v", labels(out))
	}
	if out, _ := w.list(w.plain, `{}`); !slices.Equal(labels(out), []string{"other/main", "proj/feat", "proj/main"}) || out.Project != "" {
		t.Errorf("outside every project the list is %v (project %q)", labels(out), out.Project)
	}
}

func TestAWorktreeWhoseStatusFailsCarriesItsErrorAndTheRestAreListed(t *testing.T) {
	w := newGitWorld(t)
	// A checkout whose .git points nowhere: discovery lists it, git
	// cannot read it.
	broken := filepath.Join(w.proj, "broken")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(broken, ".git"), "gitdir: "+filepath.Join(w.proj, ".bare", "worktrees", "gone")+"\n")
	out, _ := w.list(w.main, `{}`)
	if got := labels(out); !slices.Equal(got, []string{"proj/broken", "proj/feat", "proj/main"}) {
		t.Fatalf("the list is %v", got)
	}
	if b := out.Worktrees[0]; b.Error == "" || b.Branch != "" {
		t.Errorf("the broken worktree is %+v, want its error", b)
	}
	for _, wt := range out.Worktrees[1:] {
		if wt.Error != "" || wt.Branch != wt.Worktree {
			t.Errorf("a worktree beside the broken one is %+v", wt)
		}
	}
}

func TestWorktreesListStopsAtItsBound(t *testing.T) {
	// More worktrees than are listed: the first maxWorktrees, truncated,
	// without a status run for the rest. Each is a checkout git cannot
	// read, which costs one failing git.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "ws")
	big := filepath.Join(root, "big")
	if err := os.MkdirAll(filepath.Join(big, ".bare", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(big, ".bare", "HEAD"), "ref: refs/heads/main\n")
	for i := range maxWorktrees + 5 {
		dir := filepath.Join(big, fmt.Sprintf("w%03d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, ".git"), "gitdir: /nonexistent\n")
	}
	tl := &Tools{Index: &index.Index{Roots: []string{root}, Machine: "box-1"}}
	res, err := tl.Run(context.Background(), Caller{Cwd: base}, NameWorktrees, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := res.Value.(worktreesOutput)
	if len(out.Worktrees) != maxWorktrees || !out.Truncated || out.Worktrees[maxWorktrees-1].Worktree != "w199" {
		t.Fatalf("%d worktrees listed (truncated %v)", len(out.Worktrees), out.Truncated)
	}
	if !strings.Contains(res.Text, "more than 200") {
		t.Errorf("the text does not say the list is cut: %.200s", res.Text)
	}
}

func TestTheWorktreeToolsRefuseUnknownFieldsNullsAndAnAmbiguousProject(t *testing.T) {
	w := newGitWorld(t)
	for _, c := range []struct{ name, args string }{
		{NameWorktrees, `{"projekt":"proj"}`},
		{NameWorktrees, `{"Project":"proj"}`},
		{NameWorktrees, `{"project":null}`},
		{NameWorktrees, `{"project":""}`},
		{NameWorktrees, `{"project":"../ws"}`},
		{NameWorktrees, `{"project":"nothing"}`},
		{NameWorktrees, `{"project":"proj","project":"other"}`},
		{NameDiff, `{"project":"proj","base":"main","bse":"main"}`},
		{NameDiff, `{"project":"proj","Base":"main"}`},
		{NameDiff, `{"project":null,"base":"main"}`},
		{NameDiff, `{"project":"proj","base":null}`},
		{NameDiff, `{"project":"proj","base":"main","worktree":null}`},
		{NameDiff, `{"project":"proj","base":"main","max_bytes":null}`},
		{NameDiff, `{"project":"proj","base":"main","max_bytes":"5"}`},
		{NameDiff, `{"project":"proj"}`},
		{NameDiff, `{"base":"main"}`},
		{NameDiff, `{"project":"proj","base":"HEAD"}`},
		{NameDiff, `{"project":"proj","base":"main","worktree":"../other"}`},
		{NameDiff, `{"project":"proj","base":"main","worktree":".bare"}`},
		{NameDiff, `{"project":"proj","base":"main","worktree":"nothing"}`},
		{NameDiff, `{"project":"proj","base":"main","max_bytes":0}`},
	} {
		if _, err := w.run(Caller{Cwd: w.feat}, c.name, c.args); !errors.Is(err, ErrBadArguments) {
			t.Errorf("%s %s = %v, want ErrBadArguments", c.name, c.args, err)
		}
	}
	// A second root that holds a project of the same name makes it
	// ambiguous: neither tool guesses which is meant.
	second := filepath.Join(filepath.Dir(w.root), "ws2")
	if err := os.MkdirAll(filepath.Join(second, "proj", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.tools.Index.Roots = append(w.tools.Index.Roots, second)
	for _, c := range []struct{ name, args string }{
		{NameWorktrees, `{"project":"proj"}`},
		{NameDiff, `{"project":"proj","base":"uncommitted"}`},
	} {
		if _, err := w.run(Caller{Cwd: w.feat}, c.name, c.args); !errors.Is(err, ErrBadArguments) || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("%s %s with two roots holding proj = %v, want ErrBadArguments naming the ambiguity", c.name, c.args, err)
		}
	}
	// The same root twice, through a link, is one root.
	link := filepath.Join(filepath.Dir(w.root), "wslink")
	if err := os.Symlink(w.root, link); err != nil {
		t.Fatal(err)
	}
	w.tools.Index.Roots = []string{w.root, link}
	if _, err := w.run(Caller{Cwd: w.feat}, NameWorktrees, `{"project":"proj"}`); err != nil {
		t.Errorf("one root given twice: %v", err)
	}
}

func TestAStatusErrorIsCutAtACharacterWithinItsBound(t *testing.T) {
	long := strings.Repeat("é", maxStatusError)
	got := cutText(long, maxStatusError)
	if len(got) > maxStatusError || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("a long error is cut to %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if cutText("short", maxStatusError) != "short" {
		t.Fatal("a short error was cut")
	}
}

func TestAnUnreadableSiblingProjectDoesNotFailACallNamingAnother(t *testing.T) {
	w := newGitWorld(t)
	// A bare-layout project whose directory can be entered but not
	// listed: its .bare is found, its worktrees cannot be read.
	locked := filepath.Join(w.root, "locked")
	for _, d := range []string{filepath.Join(locked, ".bare", "objects"), filepath.Join(locked, "main")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(locked, ".bare", "HEAD"), "ref: refs/heads/main\n")
	if err := os.Chmod(locked, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("the directory can be listed all the same (running as root?)")
	}
	if out, _ := w.list(w.plain, `{"project":"proj"}`); !slices.Equal(labels(out), []string{"proj/feat", "proj/main"}) {
		t.Errorf("proj named is listed as %v", labels(out))
	}
	if out, _ := w.list(w.feat, `{}`); !slices.Equal(labels(out), []string{"proj/feat", "proj/main"}) {
		t.Errorf("proj from feat is listed as %v", labels(out))
	}
	if out, _ := w.diff(Caller{Cwd: w.feat}, `{"project":"proj","base":"uncommitted"}`); out.Worktree != "feat" {
		t.Errorf("the diff of proj is of %q", out.Worktree)
	}
}
