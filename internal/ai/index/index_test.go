package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/store"
	"devtools/internal/platform"
)

// The index's tests build a workspace under a temp directory: a root with
// one bare-layout project and two worktrees, a plain directory outside it,
// a state directory with devtools records, a home with Claude sessions,
// and an in-memory Codex (fakeCodex) that filters by cwd as Codex does.
// Codex's app-server itself is played from a transcript only where the
// calls it gets are the point (codex-list-deleted.ndjson).

// fakeCodex is a CodexOpener and CodexThreads in memory. Its thread/list
// compares the cwd as Codex 0.174.0 does (P0): a cwd that exists by its
// resolved path, one that does not only as written; searchTerm matches
// the title. Its thread/search matches the text given per thread. Every
// call is recorded.
type fakeCodex struct {
	mu       sync.Mutex
	threads  []codex.Thread
	texts    map[string]string
	items    map[string][]harness.Item
	openErr  error
	opens    int
	lists    []codex.ListQuery
	searches []codex.SearchQuery
	readCut  map[string]bool // the threads whose Read a bound of the lister cut
	// reads counts the calls that asked for turns of a thread (Read,
	// ReadNewest), threadReads those that asked for the thread alone.
	reads, threadReads int
	// searchErr, when set, is the error of every thread/search.
	searchErr error
}

func (f *fakeCodex) Open(ctx context.Context, cwd string) (CodexThreads, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	if f.openErr != nil {
		return nil, f.openErr
	}
	return f, nil
}

func (f *fakeCodex) add(id, cwd, title string, updated time.Time) {
	f.threads = append(f.threads, codex.Thread{ID: id, Cwd: cwd, Title: title, Created: updated, Updated: updated})
}

func (f *fakeCodex) sorted() []codex.Thread {
	ts := slices.Clone(f.threads)
	slices.SortStableFunc(ts, func(a, b codex.Thread) int { return b.Updated.Compare(a.Updated) })
	return ts
}

func (f *fakeCodex) List(ctx context.Context, q codex.ListQuery) ([]codex.Thread, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, q)
	var out []codex.Thread
	for _, t := range f.sorted() {
		if q.Cwd != "" {
			if _, err := os.Stat(q.Cwd); err == nil {
				if Canonical(q.Cwd) != Canonical(t.Cwd) {
					continue
				}
			} else if q.Cwd != t.Cwd {
				continue
			}
		}
		if q.SearchTerm != "" && !strings.Contains(strings.ToLower(t.Title), strings.ToLower(q.SearchTerm)) {
			continue
		}
		if len(out) == q.Limit {
			return out, "more", nil
		}
		out = append(out, t)
	}
	return out, "", nil
}

func (f *fakeCodex) Search(ctx context.Context, q codex.SearchQuery) ([]codex.SearchHit, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches = append(f.searches, q)
	if f.searchErr != nil {
		return nil, "", f.searchErr
	}
	var out []codex.SearchHit
	skip, _ := strconv.Atoi(q.Cursor)
	for _, t := range f.sorted() {
		text := f.texts[t.ID]
		if i := strings.Index(strings.ToLower(text), strings.ToLower(q.Term)); i < 0 {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		if len(out) == q.Limit {
			n, _ := strconv.Atoi(q.Cursor)
			return out, strconv.Itoa(n + len(out)), nil
		}
		out = append(out, codex.SearchHit{Thread: t, Snippet: text})
	}
	return out, "", nil
}

func (f *fakeCodex) Read(ctx context.Context, id string) (codex.Thread, []harness.Item, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	for _, t := range f.threads {
		if t.ID == id {
			return t, f.items[id], f.readCut[id], nil
		}
	}
	return codex.Thread{}, nil, false, errors.New("fake codex: no thread " + id)
}

// ReadNewest gives the items of the thread one turn a page, the newest
// first, as long as enough asks for more, and returns those it gave in the
// order of the conversation, cut when they do not reach its first turn.
func (f *fakeCodex) ReadNewest(ctx context.Context, id string, enough func([]harness.Item) bool) (codex.Thread, []harness.Item, bool, error) {
	f.mu.Lock()
	f.reads++
	var thread *codex.Thread
	for _, t := range f.threads {
		if t.ID == id {
			thread = &t
		}
	}
	items := f.items[id]
	f.mu.Unlock()
	if thread == nil {
		return codex.Thread{}, nil, false, errors.New("fake codex: no thread " + id)
	}
	from := len(items)
	for from > 0 {
		start := from - 1
		for start > 0 && items[start-1].Turn == items[from-1].Turn {
			start--
		}
		page := items[start:from]
		from = start
		if enough(page) {
			break
		}
	}
	return *thread, items[from:], from > 0, nil
}

func (f *fakeCodex) Thread(ctx context.Context, id string) (codex.Thread, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.threadReads++
	for _, t := range f.threads {
		if t.ID == id {
			return t, nil
		}
	}
	return codex.Thread{}, errors.New("fake codex: no thread " + id)
}

func (f *fakeCodex) Close() error { return nil }

// workspace is the temp workspace of a test.
type workspace struct {
	t     *testing.T
	base  string // the temp directory everything is in, as t.TempDir spells it
	root  string // the workspace root, holding the project proj
	main  string // the worktree proj/main
	feat  string // the worktree proj/feat
	plain string // a plain directory outside the root
	state store.Dir
	home  string
	codex *fakeCodex
	clock time.Time
}

// newWorkspace makes the workspace: proj is a bare-layout project, as
// discovery.Scan and devgit.InferProject recognize one (.bare with HEAD and
// objects; each worktree with a .git file), main has a subdirectory sub,
// and plainx is a sibling of plain whose name starts with plain's.
func newWorkspace(t *testing.T) *workspace {
	t.Helper()
	base := t.TempDir()
	w := &workspace{
		t: t, base: base,
		root:  filepath.Join(base, "ws"),
		plain: filepath.Join(base, "plain"),
		home:  filepath.Join(base, "home"),
		state: store.At(filepath.Join(base, "state", "ai")),
		codex: &fakeCodex{texts: map[string]string{}, items: map[string][]harness.Item{}, readCut: map[string]bool{}},
		clock: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}
	w.main = filepath.Join(w.root, "proj", "main")
	w.feat = filepath.Join(w.root, "proj", "feat")
	for _, d := range []string{
		filepath.Join(w.root, "proj", ".bare", "objects"),
		filepath.Join(w.main, "sub"), w.feat, w.plain, w.plain + "x", w.home,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(w.root, "proj", ".bare", "HEAD"), "ref: refs/heads/main\n")
	for _, wt := range []string{w.main, w.feat} {
		write(t, filepath.Join(wt, ".git"), "gitdir: ../.bare/worktrees/"+filepath.Base(wt)+"\n")
	}
	if err := w.state.Make(); err != nil {
		t.Fatal(err)
	}
	return w
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// index returns the Index of the workspace.
func (w *workspace) index() *Index {
	return &Index{Dir: w.state, Home: w.home, Codex: w.codex, Roots: []string{w.root}, Machine: "testbox"}
}

// tick returns the next time of the workspace's clock: every conversation
// made is newer than the one before.
func (w *workspace) tick() time.Time {
	w.clock = w.clock.Add(time.Minute)
	return w.clock
}

// record writes a devtools conversation in cwd with the segments and
// returns its id.
func (w *workspace) record(cwd, title string, segs ...store.Segment) string {
	w.t.Helper()
	id := store.NewID()
	if len(segs) == 0 {
		segs = []store.Segment{{Harness: harness.Claude}}
	}
	now := w.tick()
	r := &store.Record{ID: id, Machine: "recorded-box", Cwd: cwd, Title: title, Origin: store.OriginTUI,
		Created: now, Updated: now, StatusLast: "idle", Segments: segs}
	if err := w.state.WriteRecord(r); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// claudeSession writes a Claude session in cwd with the prompt and an
// answer, its mtime the next tick, and returns its id.
func (w *workspace) claudeSession(cwd, prompt string) string {
	w.t.Helper()
	id := store.NewID()
	return w.claudeSessionID(id, cwd, prompt)
}

func (w *workspace) claudeSessionID(id, cwd, prompt string) string {
	w.t.Helper()
	project := ProjectName(cwd)
	path := writeSession(w.t, w.home, project, id,
		userLine(w.t, cwd, "main", prompt),
		assistantLine(w.t, cwd, "main", map[string]any{"type": "text", "text": "done: " + prompt}),
	)
	at := w.tick()
	if err := os.Chtimes(path, at, at); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// codexThread adds a Codex thread in cwd and returns its id.
func (w *workspace) codexThread(cwd, title string) string {
	id := store.NewID()
	w.codex.add(id, cwd, title, w.tick())
	return id
}

// everywhere makes one conversation of each source in cwd, titled by
// label, and returns their refs.
func (w *workspace) everywhere(cwd, label string) []Ref {
	return []Ref{
		{SourceDevtools, w.record(cwd, label)},
		{SourceClaude, w.claudeSession(cwd, label)},
		{SourceCodex, w.codexThread(cwd, label)},
	}
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// list runs a List that must succeed.
func list(t *testing.T, ix *Index, q Query) Results {
	t.Helper()
	res, err := ix.List(testCtx(t), q)
	if err != nil {
		t.Fatalf("List(%+v): %v", q, err)
	}
	return res
}

// refs returns the refs of results, sorted by their text.
func refs(rs []Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Ref.String())
	}
	slices.Sort(out)
	return out
}

func refStrings(groups ...[]Ref) []string {
	var out []string
	for _, g := range groups {
		for _, r := range g {
			out = append(out, r.String())
		}
	}
	slices.Sort(out)
	return out
}

func TestARefParsesAndFormatsEverySource(t *testing.T) {
	id := store.NewID()
	for _, c := range []struct {
		in   string
		want Ref
	}{
		{id, Ref{SourceDevtools, id}},
		{"devtools:" + id, Ref{SourceDevtools, id}},
		{"claude:" + id, Ref{SourceClaude, id}},
		{"codex:019b-thread_1", Ref{SourceCodex, "019b-thread_1"}},
	} {
		got, err := ParseRef(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseRef(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
		if back, err := ParseRef(got.String()); err != nil || back != got {
			t.Errorf("ParseRef(%q) = %+v, %v; want it back", got.String(), back, err)
		}
	}
	for _, bad := range []string{
		"", "x", "devtools:nope", "claude:../../etc/passwd", "claude:a/b", "claude:.x",
		"codex:", "codex:a b", "codex:" + strings.Repeat("a", 300), "gemini:" + id,
	} {
		if r, err := ParseRef(bad); err == nil {
			t.Errorf("ParseRef(%q) = %+v, want an error", bad, r)
		}
	}
}

func TestAClaudeSessionOfADevtoolsConversationIsListedOnceUnderIt(t *testing.T) {
	w := newWorkspace(t)
	session, thread := store.NewID(), store.NewID()
	w.claudeSessionID(session, w.main, "the parser is broken, find out why")
	w.codex.add(thread, w.main, "the second half", w.tick())
	w.codex.texts[thread] = "the lexer drops the last token"
	to := 1
	id := w.record(w.main, "Fix the parser",
		store.Segment{Harness: harness.Claude, HarnessSession: session, ToTurn: &to},
		store.Segment{Harness: harness.Codex, HarnessSession: thread, FromTurn: 1})
	other := w.claudeSession(w.main, "something else")
	ix := w.index()

	res := list(t, ix, Query{Cwd: w.main})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, id}, {SourceClaude, other}}); !slices.Equal(got, want) {
		t.Fatalf("the listing = %v, want %v: the sessions of the conversation under it", got, want)
	}
	for _, r := range res.Items {
		if r.Ref.ID == id && !slices.Equal(r.Harnesses, []harness.Name{harness.Claude, harness.Codex}) {
			t.Fatalf("the conversation's harnesses = %v, want claude and codex", r.Harnesses)
		}
	}

	// A text that only the Claude session holds finds the conversation,
	// with the session's snippet; one only the Codex thread holds, too.
	for _, text := range []string{"BROKEN", "lexer drops"} {
		res = list(t, ix, Query{Cwd: w.main, Text: text})
		if len(res.Items) != 1 || res.Items[0].Ref != (Ref{SourceDevtools, id}) ||
			!strings.Contains(strings.ToLower(res.Items[0].Snippet), strings.ToLower(text)) {
			t.Fatalf("a search for %q = %+v, want the conversation once with a snippet of it", text, res.Items)
		}
	}
}

func TestACodexThatIsNotInstalledLeavesTheOtherSourcesWithANotice(t *testing.T) {
	w := newWorkspace(t)
	own := w.record(w.plain, "mine")
	session := w.claudeSession(w.plain, "theirs")
	ix := w.index()
	// The real app-server, looked up in a PATH that holds no codex.
	ix.Codex = CodexApp{Env: []string{"PATH=" + t.TempDir(), "HOME=" + w.home}}

	res := list(t, ix, Query{Cwd: w.plain})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, own}, {SourceClaude, session}}); !slices.Equal(got, want) {
		t.Fatalf("the listing = %v, want %v", got, want)
	}
	if len(res.Notices) != 1 || res.Notices[0].Source != SourceCodex || res.Notices[0].Kind != NoticeFailed || res.Notices[0].Detail == "" {
		t.Fatalf("the notices = %+v, want one that codex failed", res.Notices)
	}
	if _, err := ix.Read(testCtx(t), Ref{SourceCodex, "t1"}, ReadOptions{}); err == nil {
		t.Fatal("reading a thread without codex succeeded")
	}
}

func TestLiveConversationsAreMarkedLiveAndLiveOnlyFiltersTheRest(t *testing.T) {
	w := newWorkspace(t)
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Skipf("the start time of this process cannot be read: %v", err)
	}
	live := w.record(w.plain, "live")
	r, _ := w.state.ReadRecord(live)
	r.StatusLast = "working"
	w.state.WriteRecord(r)
	// This test process plays the host: it has the pid and the start time
	// the run file names.
	if err := w.state.WriteRunFile(os.Getpid(), store.RunFile{ID: live, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	// A run file left by a killed host whose pid another process has now:
	// the start time differs.
	killed := w.record(w.plain, "killed")
	if err := w.state.WriteRunFile(os.Getppid(), store.RunFile{ID: killed, HostStart: 1}); err != nil {
		t.Fatal(err)
	}
	// A conversation without a run file has ended.
	w.record(w.plain, "ended")
	w.claudeSession(w.plain, "claude")
	w.codexThread(w.plain, "codex")
	ix := w.index()

	res := list(t, ix, Query{Cwd: w.plain})
	if len(res.Items) != 5 {
		t.Fatalf("the listing = %v, want five conversations", refs(res.Items))
	}
	for _, it := range res.Items {
		wantLive, wantStatus := it.Ref.ID == live, ""
		switch {
		case wantLive:
			wantStatus = "working"
		case it.Ref.Source == SourceDevtools:
			wantStatus = "ended"
		}
		if it.Live != wantLive || it.Status != wantStatus {
			t.Errorf("%s (%s): live %v, status %q; want %v, %q", it.Ref, it.Title, it.Live, it.Status, wantLive, wantStatus)
		}
	}

	opens := w.codex.opens
	res = list(t, ix, Query{Cwd: w.plain, LiveOnly: true})
	if got := refs(res.Items); !slices.Equal(got, []string{"devtools:" + live}) {
		t.Fatalf("the live listing = %v, want only %s", got, live)
	}
	if w.codex.opens != opens {
		t.Fatal("a live listing asked codex, which has no live conversations")
	}
}

func TestTheCursorPagesWithoutRepeatsOrGaps(t *testing.T) {
	w := newWorkspace(t)
	for i := range 7 {
		w.everywhere(w.plain, fmt.Sprint("conversation ", i))
	}
	// Two conversations of the same time: the order is total by ref.
	same := w.tick()
	a, b := store.NewID(), store.NewID()
	w.codex.add(a, w.plain, "tie a", same)
	w.codex.add(b, w.plain, "tie b", same)
	ix := w.index()

	whole := list(t, ix, Query{Cwd: w.plain, Limit: MaxLimit})
	if len(whole.Items) != 23 || whole.Next != "" {
		t.Fatalf("the whole listing has %d results and the cursor %q, want 23 and none", len(whole.Items), whole.Next)
	}
	for i := 1; i < len(whole.Items); i++ {
		if whole.Items[i].Updated.After(whole.Items[i-1].Updated) {
			t.Fatalf("result %d is newer than the one before it", i)
		}
	}

	var paged []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the cursor does not end")
		}
		res := list(t, ix, Query{Cwd: w.plain, Limit: 4, Cursor: cursor})
		if len(res.Items) > 4 {
			t.Fatalf("a page of %d results, more than its limit", len(res.Items))
		}
		for _, r := range res.Items {
			paged = append(paged, r.Ref.String())
		}
		if pages == 1 {
			// A conversation that comes in between pages is newer than
			// every one listed: it shows on a first page, not on the
			// later ones, and moves nothing.
			w.everywhere(w.plain, "newcomer")
		}
		if res.Next == "" {
			break
		}
		cursor = res.Next
	}
	var want []string
	for _, r := range whole.Items {
		want = append(want, r.Ref.String())
	}
	if !slices.Equal(paged, want) {
		t.Fatalf("the pages give\n%v\nwant\n%v", paged, want)
	}

	if _, err := ix.List(testCtx(t), Query{Cwd: w.plain, Cursor: "not-a-cursor"}); !errors.Is(err, ErrBadQuery) {
		t.Fatalf("a cursor the index did not give = %v, want ErrBadQuery", err)
	}
	if _, err := ix.List(testCtx(t), Query{Cwd: w.plain, Limit: MaxLimit + 1}); !errors.Is(err, ErrBadQuery) {
		t.Fatalf("a limit over %d = %v, want ErrBadQuery", MaxLimit, err)
	}
}

func TestTheHarnessFilterKeepsTheConversationsThatRanOnIt(t *testing.T) {
	w := newWorkspace(t)
	both := w.record(w.plain, "both", store.Segment{Harness: harness.Claude}, store.Segment{Harness: harness.Codex})
	claudeOnly := w.record(w.plain, "claude only")
	session := w.claudeSession(w.plain, "a claude session")
	thread := w.codexThread(w.plain, "a codex thread")
	ix := w.index()

	res := list(t, ix, Query{Cwd: w.plain, Harness: harness.Codex})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, both}, {SourceCodex, thread}}); !slices.Equal(got, want) {
		t.Fatalf("the codex listing = %v, want %v", got, want)
	}
	res = list(t, ix, Query{Cwd: w.plain, Harness: harness.Claude})
	if got, want := refs(res.Items), refStrings([]Ref{{SourceDevtools, both}, {SourceDevtools, claudeOnly}, {SourceClaude, session}}); !slices.Equal(got, want) {
		t.Fatalf("the claude listing = %v, want %v", got, want)
	}
}

func TestATextSearchFindsTheCodexThreadsOfTheScopeBehindThoseOfOtherCwds(t *testing.T) {
	w := newWorkspace(t)
	// thread/search searches every cwd: the one thread of the worktree
	// that holds the text is older than codexWide threads elsewhere that
	// hold it too.
	mine := store.NewID()
	w.codex.add(mine, w.main, "mine", w.tick())
	w.codex.texts[mine] = "the lexer drops the last token"
	for i := range codexWide + 50 {
		id := fmt.Sprintf("other-%d", i)
		w.codex.add(id, w.plain, "other", w.tick())
		w.codex.texts[id] = "a lexer elsewhere"
	}
	ix := w.index()
	res := list(t, ix, Query{Cwd: w.main, Text: "lexer"})
	if got := refs(res.Items); !slices.Equal(got, refStrings([]Ref{{SourceCodex, mine}})) {
		t.Fatalf("a search in the worktree = %v, want its one thread", got)
	}
	if len(res.Notices) != 0 {
		t.Fatalf("the notices = %+v, want none: the search went on to the end", res.Notices)
	}
	if n := len(w.codex.searches); n != 2 || w.codex.searches[1].Cursor == "" {
		t.Fatalf("thread/search was asked %+v, want twice, the second from the cursor of the first", w.codex.searches)
	}

	// Past codexScan hits the search stops, with a cut.
	for i := range codexScan {
		id := fmt.Sprintf("more-%d", i)
		w.codex.add(id, w.plain, "other", w.tick())
		w.codex.texts[id] = "a lexer elsewhere"
	}
	w.codex.searches = nil
	res = list(t, ix, Query{Cwd: w.main, Text: "lexer"})
	if len(res.Items) != 0 || len(res.Notices) != 1 || res.Notices[0].Source != SourceCodex || res.Notices[0].Kind != NoticeCut {
		t.Fatalf("a search past the bound = %v, notices %+v; want nothing and a cut", refs(res.Items), res.Notices)
	}
	read := 0
	for _, q := range w.codex.searches {
		read += q.Limit
	}
	if read != codexScan {
		t.Fatalf("thread/search was asked for %d hits in all, want codexScan, %d", read, codexScan)
	}
}

func TestATextSearchOfADirectoryWarnsOfNoCutOfClaudeSessionsElsewhere(t *testing.T) {
	w := newWorkspace(t)
	mine := w.claudeSession(w.plain, "the heron is grey")
	// A newer session of plainx, longer than the per-file bound, holds the
	// term past it.
	project := ProjectName(w.plain + "x")
	big := writeSession(t, w.home, project, "big",
		userLine(t, w.plain+"x", "main", "a heron"),
		paddedLine(t, "attachment", searchPerFile+1024),
	)
	at := w.tick()
	if err := os.Chtimes(big, at, at); err != nil {
		t.Fatal(err)
	}
	ix := w.index()
	res := list(t, ix, Query{Cwd: w.plain, Text: "heron", Harness: harness.Claude})
	if got := refs(res.Items); !slices.Equal(got, refStrings([]Ref{{SourceClaude, mine}})) || len(res.Notices) != 0 {
		t.Fatalf("a search of the directory = %v, notices %+v; want its session and no notice", got, res.Notices)
	}
	// Every scope holds the cut file, and says so.
	res = list(t, ix, Query{Cwd: w.plain, Text: "heron", Harness: harness.Claude, Scope: Scope{Kind: ScopeAll}})
	if len(res.Items) != 2 || len(res.Notices) != 1 || res.Notices[0].Source != SourceClaude || res.Notices[0].Kind != NoticeCut {
		t.Fatalf("a search of every scope = %v, notices %+v; want both and a cut of claude", refs(res.Items), res.Notices)
	}
}

func TestATextSearchOfADirectoryListsItsClaudeSessionsBeforeThoseOfOtherProjects(t *testing.T) {
	w := newWorkspace(t)
	mine := w.claudeSession(w.plain, "the osprey dives")
	// Another project, whose directory sorts first, has sessions slow to
	// open on a cold cache: listing them all would take longer than the
	// search's time bound.
	const other = "-aaa-other"
	for i := range 10 {
		writeSession(t, w.home, other, fmt.Sprintf("o%d", i), userLine(t, "/aaa/other", "main", "an osprey"))
	}
	ix := w.index()
	ix.init()
	slow := filepath.Join(w.home, ".claude", "projects", other)
	ix.claude.opened = func(path string) {
		if filepath.Dir(path) == slow {
			time.Sleep(searchTime / 4)
		}
	}
	res := list(t, ix, Query{Cwd: w.plain, Text: "osprey", Harness: harness.Claude})
	if got := refs(res.Items); !slices.Equal(got, refStrings([]Ref{{SourceClaude, mine}})) {
		t.Fatalf("a search of the directory = %v, notices %+v; want its session", got, res.Notices)
	}
	if len(res.Notices) != 1 || res.Notices[0].Kind != NoticeCut || !strings.Contains(res.Notices[0].Detail, "other project directories") {
		t.Fatalf("the notices %+v; want one that tells of the sessions of other projects left unlisted", res.Notices)
	}
}

func TestASearchThatReadOnlyTheEndOfALongLogSaysSo(t *testing.T) {
	w := newWorkspace(t)
	id := w.record(w.plain, "a long conversation")
	// The phrase is in the first turn, before the last ownLogRead bytes.
	entries := turnEntries(0, 0, "where is the zebra crossing", "here")
	for n := 1; n <= 6; n++ {
		entries = append(entries, turnEntries(0, n, "more", strings.Repeat("a", 960<<10))...)
	}
	w.logItems(id, entries...)
	short := w.record(w.plain, "a short conversation")
	w.logItems(short, turnEntries(0, 0, "nothing", "here")...)
	res := list(t, w.index(), Query{Cwd: w.plain, Text: "zebra"})
	cut := false
	for _, n := range res.Notices {
		cut = cut || n.Source == SourceDevtools && n.Kind == NoticeCut
	}
	if len(res.Items) != 0 || !cut {
		t.Fatalf("a search past the window of a log = %v, notices %+v; want nothing and a cut of devtools", refs(res.Items), res.Notices)
	}
	// A log the window holds whole is searched whole.
	res = list(t, w.index(), Query{Cwd: w.plain, Text: "nothing"})
	if got := refs(res.Items); !slices.Equal(got, []string{"devtools:" + short}) {
		t.Fatalf("a search of a short log = %v, want it", got)
	}
}

func TestACodexThatRefusesTheTextSearchStillListsTheThreadsWhoseTitleMatches(t *testing.T) {
	w := newWorkspace(t)
	titled := w.codexThread(w.plain, "Fix the zebra crossing")
	w.codexThread(w.plain, "something else")
	w.codex.searchErr = &codex.RPCError{Method: "thread/search", Code: -32601, Message: "method not found"}
	res := list(t, w.index(), Query{Cwd: w.plain, Text: "zebra"})
	if got := refs(res.Items); !slices.Equal(got, []string{"codex:" + titled}) {
		t.Fatalf("a search codex refused = %v, want the thread whose title holds the text", got)
	}
	if len(res.Notices) != 1 || res.Notices[0].Source != SourceCodex || res.Notices[0].Kind != NoticeFailed {
		t.Fatalf("the notices = %+v, want one that the text search of codex failed", res.Notices)
	}

	// An app-server that did not answer is not asked again.
	w.codex.searchErr = codex.ErrNoAnswer
	lists := len(w.codex.lists)
	res = list(t, w.index(), Query{Cwd: w.plain, Text: "zebra"})
	if len(res.Items) != 0 || len(w.codex.lists) != lists {
		t.Fatalf("after a search codex did not answer: %v, %d more lists; want nothing asked again", refs(res.Items), len(w.codex.lists)-lists)
	}
}

func TestAFilteredSearchFindsAConversationByTheTextOfItsOtherHarnessSession(t *testing.T) {
	w := newWorkspace(t)
	session, thread := store.NewID(), store.NewID()
	w.claudeSessionID(session, w.plain, "the parser is broken, find out why")
	w.codex.add(thread, w.plain, "the second half", w.tick())
	to := 1
	id := w.record(w.plain, "Fix it",
		store.Segment{Harness: harness.Claude, HarnessSession: session, ToTurn: &to},
		store.Segment{Harness: harness.Codex, HarnessSession: thread, FromTurn: 1})
	// A claude session of no conversation that holds the text too: the
	// codex filter leaves it out.
	w.claudeSession(w.plain, "broken as well")
	ix := w.index()

	// The conversation ran on codex, and its text is in its claude
	// session alone.
	res := list(t, ix, Query{Cwd: w.plain, Text: "broken", Harness: harness.Codex})
	if got := refs(res.Items); !slices.Equal(got, []string{"devtools:" + id}) {
		t.Fatalf("a search on codex = %v, want the conversation alone", got)
	}

	// While a host runs it, a live search finds it by the same text.
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Skipf("the start time of this process cannot be read: %v", err)
	}
	if err := w.state.WriteRunFile(os.Getpid(), store.RunFile{ID: id, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	res = list(t, ix, Query{Cwd: w.plain, Text: "broken", LiveOnly: true})
	if got := refs(res.Items); !slices.Equal(got, []string{"devtools:" + id}) {
		t.Fatalf("a live search = %v, want the live conversation alone", got)
	}
	// Without a text, no foreign source is asked for a live listing.
	opens := w.codex.opens
	list(t, ix, Query{Cwd: w.plain, LiveOnly: true})
	if w.codex.opens != opens {
		t.Fatal("a live listing without a text asked codex")
	}
}

func TestASessionIDInTwoClaudeProjectsIsTheOneCopyReadWouldRead(t *testing.T) {
	w := newWorkspace(t)
	id := store.NewID()
	// Two copies of one session, the newer in plainx.
	w.claudeSessionID(id, w.plain, "the older copy")
	w.claudeSessionID(id, w.plain+"x", "the newer copy")
	ix := w.index()

	res := list(t, ix, Query{Cwd: w.plain, Scope: Scope{Kind: ScopeAll}})
	if len(res.Items) != 1 || res.Items[0].Ref != (Ref{SourceClaude, id}) || res.Items[0].Cwd != w.plain+"x" {
		t.Fatalf("the listing of every scope = %+v, want the newer copy once", res.Items)
	}
	tr := read(t, ix, Ref{SourceClaude, id}, ReadOptions{})
	if tr.Cwd != w.plain+"x" {
		t.Fatalf("Read gives the copy in %s, want the newer one", tr.Cwd)
	}
	// The older copy's directory does not list the session that Read
	// would give from another.
	if got := refs(list(t, ix, Query{Cwd: w.plain}).Items); len(got) != 0 {
		t.Fatalf("the directory of the older copy lists %v, want nothing", got)
	}
	res = list(t, ix, Query{Cwd: w.plain, Scope: Scope{Kind: ScopeAll}, Text: "copy"})
	if len(res.Items) != 1 || res.Items[0].Cwd != w.plain+"x" {
		t.Fatalf("a search of every scope = %+v, want the newer copy once", res.Items)
	}

	// Copies of the same time are one session too: the one Read reads.
	at := w.tick()
	for _, cwd := range []string{w.plain, w.plain + "x"} {
		project := ProjectName(cwd)
		if err := os.Chtimes(filepath.Join(w.home, ".claude", "projects", project, id+".jsonl"), at, at); err != nil {
			t.Fatal(err)
		}
	}
	res = list(t, ix, Query{Cwd: w.plain, Scope: Scope{Kind: ScopeAll}})
	tr = read(t, ix, Ref{SourceClaude, id}, ReadOptions{})
	if len(res.Items) != 1 || res.Items[0].Cwd != tr.Cwd {
		t.Fatalf("copies of one time list as %+v and read from %s, want one, the one read", res.Items, tr.Cwd)
	}
}

// forbiddenCodex is a CodexOpener that fails the test when it is opened.
type forbiddenCodex struct{ t *testing.T }

func (f forbiddenCodex) Open(ctx context.Context, cwd string) (CodexThreads, error) {
	f.t.Errorf("codex was opened in %s", cwd)
	return nil, errors.New("forbidden codex opened")
}

func TestAListThatSkipsCodexNeverOpensItAndSaysSo(t *testing.T) {
	w := newWorkspace(t)
	own := w.record(w.plain, "the quokka plan")
	session := w.claudeSession(w.plain, "a quokka session")
	thread := w.codexThread(w.plain, "a quokka thread")
	ix := w.index()
	ix.Codex, ix.SkipCodex = forbiddenCodex{t}, true

	skipped := []Notice{{Source: SourceCodex, Kind: NoticeSkipped}}
	for _, q := range []Query{
		{Cwd: w.plain},
		{Cwd: "/", Scope: Scope{Kind: ScopeAll}},
		{Cwd: w.plain, Text: "quokka"},
		{Cwd: w.plain, Harness: harness.Codex},
	} {
		res := list(t, ix, q)
		want := refStrings([]Ref{{SourceDevtools, own}, {SourceClaude, session}})
		if q.Harness == harness.Codex {
			want = nil
		}
		if got := refs(res.Items); !slices.Equal(got, want) {
			t.Errorf("List(%+v) = %v, want %v", q, got, want)
		}
		if !slices.Equal(res.Notices, skipped) {
			t.Errorf("List(%+v) notices %+v, want %+v", q, res.Notices, skipped)
		}
	}
	// A listing that would not ask Codex anyway says nothing of it.
	if res := list(t, ix, Query{Cwd: w.plain, Harness: harness.Claude}); len(res.Notices) != 0 {
		t.Errorf("a claude listing gives the notices %+v", res.Notices)
	}
	// Reading or carrying a thread needs Codex: it fails, and opens none.
	if _, err := ix.Read(testCtx(t), Ref{SourceCodex, thread}, ReadOptions{}); !errors.Is(err, ErrCodexSkipped) {
		t.Errorf("reading a thread without codex = %v, want ErrCodexSkipped", err)
	}
	if _, _, err := ix.Carry(testCtx(t), Ref{SourceCodex, thread}, 1<<10); err == nil {
		t.Error("carrying a thread without codex succeeded")
	}
	if w.codex.opens != 0 {
		t.Errorf("the workspace's codex was opened %d times", w.codex.opens)
	}
}
