package index

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// scopeFixture is a workspace with one conversation on each harness in
// each place: the worktree main, its subdirectory sub, the worktree feat,
// the plain directory, and plainx beside it (workspace.everywhere): the
// first of each place ran on claude, the second on codex.
type scopeFixture struct {
	*workspace
	main, sub, feat, plain, plainx []Ref
}

func newScopeFixture(t *testing.T) *scopeFixture {
	w := newWorkspace(t)
	return &scopeFixture{
		workspace: w,
		main:      w.everywhere(w.main, "in main"),
		sub:       w.everywhere(filepath.Join(w.main, "sub"), "in main/sub"),
		feat:      w.everywhere(w.feat, "in feat"),
		plain:     w.everywhere(w.plain, "in plain"),
		plainx:    w.everywhere(w.plain+"x", "in plainx"),
	}
}

// expect checks that the query lists exactly the refs, and no notice.
func (f *scopeFixture) expect(q Query, want ...[]Ref) {
	f.t.Helper()
	res := list(f.t, f.index(), q)
	if got, w := refs(res.Items), refStrings(want...); !slices.Equal(got, w) {
		f.t.Fatalf("List(%+v) =\n%v\nwant\n%v", q, got, w)
	}
	if len(res.Notices) != 0 {
		f.t.Fatalf("List(%+v) gave notices %+v", q, res.Notices)
	}
}

func TestTheWorktreeScopeMatchesOnlyConversationsInsideTheWorktree(t *testing.T) {
	f := newScopeFixture(t)
	for _, cwd := range []string{f.workspace.main, filepath.Join(f.workspace.main, "sub")} {
		f.expect(Query{Cwd: cwd, Scope: Scope{Kind: ScopeWorktree}}, f.main, f.sub)
		// Inside a worktree the worktree is the default scope.
		f.expect(Query{Cwd: cwd}, f.main, f.sub)
	}
	f.expect(Query{Cwd: f.workspace.feat, Scope: Scope{Kind: ScopeWorktree}}, f.feat)
	// A text that only their sessions hold finds the conversations of the
	// worktree by them, and those of no other place.
	f.expect(Query{Cwd: f.workspace.main, Text: "codex thread in main"}, []Ref{f.main[1], f.sub[1]})
	f.expect(Query{Cwd: f.workspace.main, Text: "claude session in main"}, []Ref{f.main[0], f.sub[0]})
	f.expect(Query{Cwd: f.workspace.feat, Text: "session in main"})

	r, err := ResolveScope([]string{f.root}, filepath.Join(f.workspace.main, "sub"), ScopeDefault, "")
	if err != nil || r.Kind != ScopeWorktree || !slices.Equal(r.Prefixes, []string{Canonical(f.workspace.main)}) {
		t.Fatalf("the default scope in main/sub = %+v, %v; want the worktree %s", r, err, Canonical(f.workspace.main))
	}
	if _, err := f.index().List(testCtx(t), Query{Cwd: f.workspace.plain, Scope: Scope{Kind: ScopeWorktree}}); !errors.Is(err, ErrNoProject) {
		t.Fatalf("the worktree scope outside a project = %v, want ErrNoProject", err)
	}
}

func TestTheProjectScopeMatchesEveryWorktreeOfTheProject(t *testing.T) {
	f := newScopeFixture(t)
	for _, cwd := range []string{f.workspace.main, f.workspace.feat, filepath.Join(f.workspace.main, "sub")} {
		f.expect(Query{Cwd: cwd, Scope: Scope{Kind: ScopeProject}}, f.main, f.sub, f.feat)
	}
	r, err := ResolveScope([]string{f.root}, f.workspace.feat, ScopeProject, "")
	want := []string{Canonical(f.workspace.feat), Canonical(f.workspace.main)}
	if err != nil || !slices.Equal(r.Prefixes, want) || r.Exact != nil {
		t.Fatalf("the project scope = %+v, %v; want the worktrees %v as discovery lists them", r, err, want)
	}
	if _, err := f.index().List(testCtx(t), Query{Cwd: f.workspace.plain, Scope: Scope{Kind: ScopeProject}}); !errors.Is(err, ErrNoProject) {
		t.Fatalf("the project scope outside a project = %v, want ErrNoProject", err)
	}
}

func TestTheDirectoryScopeMatchesInsideTheGivenDirectoryAndIsTheDefaultOutsideAProject(t *testing.T) {
	f := newScopeFixture(t)
	// plainx starts with plain's name, and is not inside it.
	f.expect(Query{Cwd: f.workspace.main, Scope: Scope{Kind: ScopeDirectory, Dir: f.workspace.plain}}, f.plain)
	f.expect(Query{Cwd: f.workspace.plain}, f.plain)
	f.expect(Query{Cwd: f.workspace.plain + "x"}, f.plainx)
	f.expect(Query{Cwd: f.workspace.plain, Text: "thread in plain"}, []Ref{f.plain[1]})
	f.expect(Query{Cwd: f.workspace.plain, Text: "session in plain"}, []Ref{f.plain[0]})
	// A relative directory is taken against the cwd; the directory of a
	// worktree holds all of it.
	f.expect(Query{Cwd: f.workspace.main, Scope: Scope{Kind: ScopeDirectory, Dir: "sub"}}, f.sub)
	f.expect(Query{Cwd: f.workspace.plain, Scope: Scope{Kind: ScopeDirectory, Dir: f.root}}, f.main, f.sub, f.feat)

	r, err := ResolveScope([]string{f.root}, f.workspace.plain, ScopeDefault, "")
	if err != nil || r.Kind != ScopeDirectory || !slices.Equal(r.Prefixes, []string{Canonical(f.workspace.plain)}) {
		t.Fatalf("the default scope outside a project = %+v, %v; want the directory %s", r, err, f.workspace.plain)
	}
}

func TestTheAllScopeMatchesEverywhere(t *testing.T) {
	f := newScopeFixture(t)
	for _, cwd := range []string{f.workspace.main, f.workspace.plain} {
		f.expect(Query{Cwd: cwd, Scope: Scope{Kind: ScopeAll}}, f.main, f.sub, f.feat, f.plain, f.plainx)
	}
	// A text narrows every scope to what holds it.
	f.expect(Query{Cwd: f.workspace.plain, Scope: Scope{Kind: ScopeAll}, Text: "IN FEAT"}, f.feat)
	f.expect(Query{Cwd: f.workspace.main, Scope: Scope{Kind: ScopeAll}, Text: "THREAD IN PLAIN"}, []Ref{f.plain[1], f.plainx[1]})
	f.expect(Query{Cwd: f.workspace.main, Scope: Scope{Kind: ScopeAll}, Text: "session in plain"}, []Ref{f.plain[0], f.plainx[0]})
	if _, err := f.index().List(testCtx(t), Query{Cwd: f.workspace.plain, Scope: Scope{Kind: "everywhere"}}); err == nil {
		t.Fatal("a scope of an unknown kind was taken")
	}
}

func TestTheMachinesScopeResolvesLocallyAsAll(t *testing.T) {
	f := newScopeFixture(t)
	// This machine's part of a search across machines is all of it, from
	// inside a worktree as from outside every project.
	for _, cwd := range []string{f.workspace.main, f.workspace.plain} {
		f.expect(Query{Cwd: cwd, Scope: Scope{Kind: ScopeMachines}}, f.main, f.sub, f.feat, f.plain, f.plainx)
		r, err := ResolveScope([]string{f.root}, cwd, ScopeMachines, "")
		if err != nil || r.Kind != ScopeAll || r.Prefixes != nil || r.Exact != nil {
			t.Fatalf("the machines scope in %s = %+v, %v; want the all scope", cwd, r, err)
		}
	}
	f.expect(Query{Cwd: f.workspace.plain, Scope: Scope{Kind: ScopeMachines}, Text: "IN FEAT"}, f.feat)
}

func TestASymlinkedCwdMatchesItsCanonicalScope(t *testing.T) {
	w := newWorkspace(t)
	link := filepath.Join(w.base, "link")
	if err := os.Symlink(w.root, link); err != nil {
		t.Fatal(err)
	}
	linkedFeat := filepath.Join(link, "proj", "feat")
	// Conversations recorded under the link's spelling, and under the
	// real one.
	viaLink := w.everywhere(linkedFeat, "via the link")
	direct := w.everywhere(w.feat, "direct")
	w.everywhere(w.main, "elsewhere")
	ix := w.index()
	for _, cwd := range []string{linkedFeat, w.feat} {
		for _, q := range []Query{
			{Cwd: cwd},
			{Cwd: cwd, Scope: Scope{Kind: ScopeDirectory}},
			{Cwd: w.plain, Scope: Scope{Kind: ScopeDirectory, Dir: cwd}},
		} {
			res := list(t, ix, q)
			if got, want := refs(res.Items), refStrings(viaLink, direct); !slices.Equal(got, want) {
				t.Fatalf("List(%+v) = %v, want %v", q, got, want)
			}
			// A text search finds them by the sessions and threads they
			// ran under either spelling.
			for i, text := range []string{"the claude session", "the codex thread"} {
				q.Text = text
				res := list(t, ix, q)
				if got, want := refs(res.Items), refStrings([]Ref{viaLink[i], direct[i]}); !slices.Equal(got, want) || len(res.Notices) != 0 {
					t.Fatalf("List(%+v) = %v, notices %+v; want %v", q, got, res.Notices, want)
				}
			}
		}
	}
	// Each result names the worktree that holds it, whatever the
	// spelling of its cwd.
	for _, r := range list(t, ix, Query{Cwd: linkedFeat}).Items {
		if r.Worktree != "proj/feat" {
			t.Fatalf("%s in %s names the worktree %q, want proj/feat", r.Ref, r.Cwd, r.Worktree)
		}
	}
}

func TestTheScopeOfADeletedDirectoryHoldsBothItsSpellings(t *testing.T) {
	w := newWorkspace(t)
	real := filepath.Join(w.base, "real")
	gone := filepath.Join(real, "proj", "gone")
	if err := os.MkdirAll(gone, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(w.base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	asWritten := filepath.Join(link, "proj", "gone")
	canon := filepath.Join(Canonical(real), "proj", "gone")

	// The directory as the caller wrote it, through the link: the real
	// spelling is found by resolving what still exists above it, and the
	// scope keeps both, so that Claude's project directories of both are
	// searched first.
	r, err := ResolveScope(nil, w.base, ScopeDirectory, asWritten)
	if err != nil || !slices.Equal(r.Prefixes, []string{canon}) || !slices.Equal(r.Exact, []string{canon, asWritten}) {
		t.Fatalf("the scope of the deleted directory = %+v, %v; want the prefix %s and both spellings", r, err, canon)
	}
	near := r.claudeNear()
	for _, d := range []string{canon, asWritten} {
		if !near(ProjectName(d)) {
			t.Errorf("the scope does not name the project directory of %s", d)
		}
	}

	// Conversations started under either spelling are in it, and a text
	// search finds them by their sessions there.
	viaLink := w.onClaude(asWritten, "via the link", "the session of the deleted directory")
	direct := w.onClaude(canon, "direct", "the session of the deleted directory")
	ix := w.index()
	for _, q := range []Query{
		{Cwd: w.base, Scope: Scope{Kind: ScopeDirectory, Dir: asWritten}},
		{Cwd: w.base, Scope: Scope{Kind: ScopeDirectory, Dir: asWritten}, Text: "deleted directory"},
	} {
		res := list(t, ix, q)
		if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, viaLink}, {SourceDevtools, direct}}); !slices.Equal(got, want) || len(res.Notices) != 0 {
			t.Fatalf("List(%+v) = %v, notices %+v; want %v", q, got, res.Notices, want)
		}
	}
}

func TestAStandaloneRepositoryOfTheRootIsAProjectWithOneWorktree(t *testing.T) {
	w := newWorkspace(t)
	// A plain checkout under the root, as discovery.Scan lists it: a .git
	// directory with a HEAD.
	scratch := filepath.Join(w.root, "scratch")
	sub := filepath.Join(scratch, "sub")
	if err := os.MkdirAll(filepath.Join(scratch, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(scratch, ".git", "HEAD"), "ref: refs/heads/main\n")
	atRoot := w.everywhere(scratch, "at the root of scratch")
	inSub := w.everywhere(sub, "in scratch/sub")
	w.everywhere(w.main, "in proj/main")
	ix := w.index()
	for _, q := range []Query{
		{Cwd: sub},
		{Cwd: sub, Scope: Scope{Kind: ScopeWorktree}},
		{Cwd: sub, Scope: Scope{Kind: ScopeProject}},
		{Cwd: scratch, Scope: Scope{Kind: ScopeProject}},
	} {
		res := list(t, ix, q)
		if got, want := refs(res.Items), refStrings(atRoot, inSub); !slices.Equal(got, want) {
			t.Fatalf("List(%+v) = %v, want %v", q, got, want)
		}
		for _, r := range res.Items {
			if r.Worktree != "scratch/main" {
				t.Fatalf("%s in %s names the worktree %q, want scratch/main", r.Ref, r.Cwd, r.Worktree)
			}
		}
	}
	if r, err := ResolveScope([]string{w.root}, sub, ScopeDefault, ""); err != nil || r.Kind != ScopeWorktree {
		t.Fatalf("the default scope in scratch/sub = %+v, %v; want its worktree", r, err)
	}
	// A directory of the root that holds no checkout is no project.
	if _, err := ResolveScope([]string{w.root}, w.root, ScopeProject, ""); !errors.Is(err, ErrNoProject) {
		t.Fatalf("the project scope at the root = %v, want ErrNoProject", err)
	}
}

func TestADeletedWorktreeUnderASymlinkedRootHoldsTheCodexThreadsOfTheRootsSpelling(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	gone := filepath.Join(real, "proj", "gone")
	for _, d := range []string{filepath.Join(real, "proj", ".bare", "objects"), gone, filepath.Join(base, "elsewhere")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(real, "proj", ".bare", "HEAD"), "ref: refs/heads/main\n")
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCodex{texts: map[string]string{}}
	clock := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// The thread was started in the worktree through the configured root,
	// and is older than codexWide threads elsewhere that hold the text
	// too: thread/search finds it only past them.
	old := store.NewID()
	fc.add(old, filepath.Join(link, "proj", "gone"), "in the deleted worktree", clock)
	fc.texts[old] = "the lexer drops the last token"
	for i := range codexWide + 5 {
		id := fmt.Sprintf("other-%d", i)
		fc.add(id, filepath.Join(base, "elsewhere"), "other", clock.Add(time.Duration(i+1)*time.Minute))
		fc.texts[id] = "a lexer elsewhere"
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	// The conversation that ran it, recorded in the cwd it started in.
	state := store.At(filepath.Join(base, "state"))
	if err := state.Make(); err != nil {
		t.Fatal(err)
	}
	id := store.NewID()
	if err := state.WriteRecord(&store.Record{ID: id, Machine: "testbox", Cwd: filepath.Join(link, "proj", "gone"), Title: "in the deleted worktree",
		Origin: store.OriginTUI, Created: clock, Updated: clock, Segments: []store.Segment{{Harness: harness.Codex, HarnessSession: old}}}); err != nil {
		t.Fatal(err)
	}
	ix := &Index{Dir: state, Home: filepath.Join(base, "home"), Codex: fc, Roots: []string{link}, Machine: "testbox"}
	for _, cwd := range []string{filepath.Join(Canonical(real), "proj", "gone"), filepath.Join(link, "proj", "gone")} {
		for _, text := range []string{"", "lexer"} {
			res := list(t, ix, Query{Cwd: cwd, Scope: Scope{Kind: ScopeWorktree}, Text: text})
			if got := refs(res.Items); !slices.Equal(got, []string{"devtools:" + id}) || len(res.Notices) != 0 {
				t.Fatalf("the worktree scope of the deleted worktree from %s, searched for %q = %v, notices %+v; want its conversation", cwd, text, got, res.Notices)
			}
		}
	}
}

func TestAScopeNamesTheClaudeProjectDirectoriesOfItsDirectories(t *testing.T) {
	if ProjectName("/private/tmp/a_b.c/.bare") != "-private-tmp-a-b-c--bare" {
		t.Errorf("ProjectName = %q", ProjectName("/private/tmp/a_b.c/.bare"))
	}
	if (Resolved{Kind: ScopeAll}).claudeNear() != nil {
		t.Error("the all scope names project directories; its sessions are everywhere")
	}
	near := exactScope(ScopeDirectory, "/private/tmp/w", "/tmp/w").claudeNear()
	for project, want := range map[string]bool{
		"-private-tmp-w":     true,
		"-private-tmp-w-sub": true,
		"-tmp-w":             true,
		"-private-tmp-x":     false,
		"-Users-me-w":        false,
	} {
		if near(project) != want {
			t.Errorf("near(%q) = %v, want %v", project, !want, want)
		}
	}
}
