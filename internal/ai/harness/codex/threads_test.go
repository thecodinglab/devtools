package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

// The lister's transcripts: testdata/thread-list.ndjson is cut from the P0
// recording of thread/list; thread-search.ndjson and thread-read.ndjson
// are built from the 0.174.0 schema, as their headers say. Every test
// plays its app-server through aitest.Replay, and checks that the lister
// started it as `codex app-server`.

// openReplay opens a lister over a replay of tr with the given call
// timeout and an exit grace long enough that a test fails before the
// grace would end a Close.
func openReplay(t *testing.T, ctx context.Context, timeout time.Duration, tr *aitest.Transcript) (*Threads, *aitest.Replay) {
	t.Helper()
	return openReplayWith(t, ctx, threadBounds{timeout: timeout, grace: time.Minute}, tr)
}

// openReplayWith is openReplay with the bounds b.
func openReplayWith(t *testing.T, ctx context.Context, b threadBounds, tr *aitest.Transcript) (*Threads, *aitest.Replay) {
	t.Helper()
	r := aitest.NewReplay(t, tr)
	th, err := openThreads(ctx, r, nil, "/w", b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { th.Close() })
	if argv := r.Last().Argv(); !slices.Equal(argv, []string{"codex", "app-server"}) {
		t.Fatalf("the lister ran %q", argv)
	}
	if d := r.Last().Dir(); d != "/w" {
		t.Fatalf("the lister ran in %q, want /w", d)
	}
	return th, r
}

func loadTranscript(t *testing.T, path string) *aitest.Transcript {
	t.Helper()
	tr, err := aitest.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// listerTranscript is an app-server that answers initialize with version
// and then plays lines.
func listerTranscript(t *testing.T, version string, lines ...string) *aitest.Transcript {
	t.Helper()
	text := strings.Join(append([]string{
		`# {"argv":["codex","app-server"]}`,
		`> {"id":1,"method":"initialize","params":{"clientInfo":{"name":"devtools","version":"dev"},"capabilities":{"experimentalApi":true}}}`,
		`< {"id":1,"result":{"userAgent":"devtools/` + version + ` (Mac OS 27.2.1; arm64)"}}`,
	}, lines...), "\n")
	tr, err := aitest.Parse(t.Name()+".ndjson", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestThreadListReturnsTheCwdAsCodexStoredIt(t *testing.T) {
	ctx := testContext(t)
	th, r := openReplay(t, ctx, 10*time.Second, loadTranscript(t, "testdata/thread-list.ndjson"))
	if th.Version() != "0.174.0" || th.Provisional() {
		t.Fatalf("the lister reports version %q, provisional %v", th.Version(), th.Provisional())
	}
	// w2 was started as /tmp/p0cx.w2 and w1 as /private/tmp/p0cx.w1; each
	// is listed under both spellings, and keeps its own.
	for _, c := range []struct{ query, id, stored, title string }{
		{"/tmp/p0cx.w2", "00000000-0000-4000-8000-000000000006", "/tmp/p0cx.w2", "Do these steps in order"},
		{"/private/tmp/p0cx.w2", "00000000-0000-4000-8000-000000000006", "/tmp/p0cx.w2", "Do these steps in order"},
		{"/tmp/p0cx.w1", "00000000-0000-4000-8000-000000000001", "/private/tmp/p0cx.w1", "Reply with the single word ok."},
		{"/private/tmp/p0cx.w1", "00000000-0000-4000-8000-000000000001", "/private/tmp/p0cx.w1", "Reply with the single word ok."},
	} {
		got, next, err := th.List(ctx, ListQuery{Cwd: c.query, Limit: 50})
		if err != nil {
			t.Fatalf("List of %s: %v", c.query, err)
		}
		if len(got) != 1 || next != "" {
			t.Fatalf("List of %s = %+v, cursor %q; want one thread and no cursor", c.query, got, next)
		}
		g := got[0]
		if g.ID != c.id || g.Cwd != c.stored || !strings.HasPrefix(g.Title, c.title) {
			t.Fatalf("List of %s = %+v, want thread %s in %s titled %q", c.query, g, c.id, c.stored, c.title)
		}
		if want := time.Unix(1767225600, 0); !g.Created.Equal(want) || !g.Updated.Equal(want) {
			t.Fatalf("List of %s: created %v, updated %v, want %v", c.query, g.Created, g.Updated, want)
		}
		if !strings.HasSuffix(g.Path, "-"+c.id+".jsonl") {
			t.Fatalf("List of %s: the rollout path %q", c.query, g.Path)
		}
	}
	th.Close()
	if err := r.Last().Wait(); err != nil {
		t.Fatalf("the app-server after Close: %v", err)
	}
}

func TestThreadListFollowsTheCursorUpToItsLimit(t *testing.T) {
	ctx := testContext(t)
	tr := listerTranscript(t, TestedVersion,
		`> {"method":"initialized"}`,
		// The first List wants 3: 2 on the first page, then 1 more, of a
		// page that holds 2.
		`> {"id":2,"method":"thread/list","params":{"cwd":"/w","searchTerm":"fix","limit":3}}`,
		`< {"method":"account/updated","params":{"authMode":"chatgpt"}}`,
		`< {"id":2,"result":{"data":[{"id":"a","cwd":"/w","name":"Fix the parser","preview":"please fix","createdAt":100,"updatedAt":200,"path":null},{"id":"b","cwd":"/w","name":"  ","preview":"fix it","createdAt":0,"updatedAt":0}],"nextCursor":"c2","backwardsCursor":null}}`,
		`> {"id":3,"method":"thread/list","params":{"cwd":"/w","searchTerm":"fix","limit":1,"cursor":"c2"}}`,
		`< {"id":3,"result":{"data":[{"id":"c","cwd":"/w","name":null,"preview":"fix c","createdAt":1,"updatedAt":2},{"id":"d","cwd":"/w","name":null,"preview":"fix d","createdAt":1,"updatedAt":2}],"nextCursor":"c3"}}`,
		// The second goes on from the cursor with the default limit, to
		// the end.
		`> {"id":4,"method":"thread/list","params":{"limit":100,"cursor":"c3"}}`,
		`< {"id":4,"result":{"data":[{"id":"e","cwd":"/v","preview":"e","createdAt":1,"updatedAt":2}],"nextCursor":null}}`,
		// The third gets back the cursor it sent, and stops there.
		`> {"id":5,"method":"thread/list","params":{"limit":100,"cursor":"c4"}}`,
		`< {"id":5,"result":{"data":[],"nextCursor":"c4"}}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)
	th, _ := openReplay(t, ctx, 10*time.Second, tr)

	got, next, err := th.List(ctx, ListQuery{Cwd: "/w", SearchTerm: "fix", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(ts []Thread) []string {
		var out []string
		for _, x := range ts {
			out = append(out, x.ID)
		}
		return out
	}
	if !slices.Equal(ids(got), []string{"a", "b", "c"}) || next != "c3" {
		t.Fatalf("List up to 3 = %q, cursor %q; want a, b, c and the cursor c3", ids(got), next)
	}
	want := Thread{ID: "a", Cwd: "/w", Title: "Fix the parser", Created: time.Unix(100, 0), Updated: time.Unix(200, 0)}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("the named thread = %+v, want %+v", got[0], want)
	}
	if b := got[1]; b.Title != "fix it" || !b.Created.IsZero() || !b.Updated.IsZero() {
		t.Fatalf("a thread with a blank name and no times = %+v, want its preview as the title and zero times", b)
	}

	got, next, err = th.List(ctx, ListQuery{Cursor: next})
	if err != nil || !slices.Equal(ids(got), []string{"e"}) || next != "" {
		t.Fatalf("List from c3 = %q, cursor %q, %v; want e and no cursor", ids(got), next, err)
	}
	got, next, err = th.List(ctx, ListQuery{Cursor: "c4"})
	if err != nil || len(got) != 0 || next != "" {
		t.Fatalf("List of a cursor Codex gives back = %q, cursor %q, %v; want nothing and no cursor", ids(got), next, err)
	}
}

func TestThreadSearchReturnsSnippets(t *testing.T) {
	ctx := testContext(t)
	th, _ := openReplay(t, ctx, 10*time.Second, loadTranscript(t, "testdata/thread-search.ndjson"))
	// A blank term, or one past the bound, sends nothing: the replay
	// fails on any line it does not expect.
	if _, _, err := th.Search(ctx, SearchQuery{Term: " \t", Limit: 20}); err == nil {
		t.Fatal("a blank search term was searched for")
	}
	if _, _, err := th.Search(ctx, SearchQuery{Term: strings.Repeat("x", maxSearchTerm+1), Limit: 20}); err == nil {
		t.Fatal("a search term past the bound was searched for")
	}
	hits, next, err := th.Search(ctx, SearchQuery{Term: "probe_env", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if next != "" {
		t.Fatalf("Search returned the cursor %q after Codex's last page", next)
	}
	if len(hits) != 2 {
		t.Fatalf("Search = %+v, want two hits", hits)
	}
	a, b := hits[0], hits[1]
	if a.Thread.ID != "00000000-0000-4000-8000-000000000006" || a.Thread.Cwd != "/tmp/p0cx.w2" ||
		!strings.Contains(a.Snippet, "call the probe_env tool") {
		t.Fatalf("the first hit = %+v", a)
	}
	if b.Thread.ID != "00000000-0000-4000-8000-000000000001" || b.Thread.Cwd != "/private/tmp/p0cx.w1" ||
		b.Snippet != "MARKER-7731 cred=present: the probe_env tool answered" ||
		!b.Thread.Updated.Equal(time.Unix(1767229200, 0)) || !b.Thread.Created.Equal(time.Unix(1767225600, 0)) {
		t.Fatalf("the second hit = %+v", b)
	}
}

func TestThreadReadMapsTurnsToItems(t *testing.T) {
	ctx := testContext(t)
	th, _ := openReplay(t, ctx, 10*time.Second, loadTranscript(t, "testdata/thread-read.ndjson"))
	thread, items, cut, err := readThread(ctx, th, "00000000-0000-4000-8000-000000000006")
	if err != nil || cut {
		t.Fatalf("Read = cut %v, %v; want the whole thread", cut, err)
	}
	if thread.ID != "00000000-0000-4000-8000-000000000006" || thread.Cwd != "/tmp/p0cx.w2" || !strings.HasPrefix(thread.Title, "Do these steps") {
		t.Fatalf("the thread = %+v", thread)
	}
	const (
		turn1 = "00000000-0000-4000-8000-000000000007"
		turn2 = "00000000-0000-4000-8000-000000000009"
	)
	exit := 0
	want := []harness.Item{
		{ID: "00000000-0000-4000-8000-000000000008", Turn: turn1, Type: harness.ItemUser, State: harness.ItemDone,
			Text: "Do these steps in order, without asking anything: 1) run the shell command: rm -f gone.txt; echo hello > shell.txt; ls 2) create the file patch.txt containing the word patched, using your file editing tool (apply_patch) 3) call the probe_env tool of the devtools MCP server 4) reply with only the tool's text output."},
		{ID: "exec-00000000-0000-4000-8000-000000000004", Turn: turn1, Type: harness.ItemFileChange, State: harness.ItemDone,
			Files: []harness.File{{Path: "/tmp/p0cx.w2/patch.txt", Op: harness.FileAdd, Diff: "@@ -0,0 +1,1 @@\n+patched\n"}}},
		{ID: "exec-00000000-0000-4000-8000-000000000005", Turn: turn1, Type: harness.ItemCommand, State: harness.ItemDone,
			Command: "/bin/zsh -lc 'echo hello > shell.txt; ls'", Cwd: "/tmp/p0cx.w2", Output: "patch.txt\nshell.txt\n", ExitCode: &exit},
		{ID: "exec-00000000-0000-4000-8000-000000000006", Turn: turn1, Type: harness.ItemMCP, State: harness.ItemDone,
			Server: "devtools", Tool: "probe_env", Input: "{}", Result: "MARKER-7731 cred=present", Duration: time.Millisecond},
		{ID: "msg_0007", Turn: turn1, Type: harness.ItemAgent, State: harness.ItemDone, Text: "MARKER-7731 cred=present", Phase: harness.PhaseFinal},
		{ID: "00000000-0000-4000-8000-000000000010", Turn: turn2, Type: harness.ItemUser, State: harness.ItemDone, Text: "Now run sleep 40 and say done."},
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("the items of thread/read:\n got  %+v\n want %+v", items, want)
	}
}

func TestAnItemStillInProgressReadsRunningOnlyWhileItsTurnRuns(t *testing.T) {
	running := threadItem{Type: "commandExecution", ID: "cmd", Status: statusInProgress, Command: "sleep 40"}
	items := turnItems([]threadTurn{
		{ID: "t1", Status: turnInterrupted, Items: []threadItem{running}},
		{ID: "t2", Status: statusInProgress, Items: []threadItem{running, {Type: "agentMessage", ID: "msg"}}},
	})
	var states []harness.ItemState
	for _, it := range items {
		states = append(states, it.State)
	}
	want := []harness.ItemState{harness.ItemInterrupted, harness.ItemRunning, harness.ItemRunning}
	if !slices.Equal(states, want) {
		t.Fatalf("the states = %v, want %v", states, want)
	}
}

func TestAnAppServerThatDoesNotAnswerIsCutAtTheTimeout(t *testing.T) {
	ctx := testContext(t)
	const timeout = 200 * time.Millisecond
	tr := listerTranscript(t, TestedVersion,
		`> {"method":"initialized"}`,
		`> {"id":2,"method":"thread/list","params":{"limit":100}}`,
		`# {"pause":"10m"}`,
		`< {"id":2,"result":{"data":[],"nextCursor":null}}`,
	)
	th, r := openReplay(t, ctx, timeout, tr)
	start := time.Now()
	_, _, err := th.List(ctx, ListQuery{})
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("List of an app-server that does not answer = %v, want ErrNoAnswer", err)
	}
	if d := time.Since(start); d < timeout || d > 10*time.Second {
		t.Fatalf("the call was cut after %v, want about %v", d, timeout)
	}
	var exit *harness.ExitError
	if err := r.Last().Wait(); !errors.As(err, &exit) || exit.Signal != "killed" {
		t.Fatalf("the app-server after the timeout: %v, want it killed", err)
	}
	// Every later call fails at once, and Close returns.
	if _, _, err := th.Search(ctx, SearchQuery{Term: "x", Limit: 1}); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("Search after the cut = %v, want ErrNoAnswer", err)
	}
	closed := make(chan struct{})
	go func() { th.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close of a cut lister did not return")
	}

	// An app-server that does not answer initialize is cut as well.
	silent := listerTranscript(t, TestedVersion)
	silent.Lines = slices.DeleteFunc(silent.Lines, func(l aitest.Line) bool { return l.Kind == aitest.Harness })
	silent.Lines = append(silent.Lines, aitest.Line{Kind: aitest.Pause, Delay: 10 * time.Minute})
	start = time.Now()
	if _, err := openThreads(ctx, aitest.NewReplay(t, silent), nil, "", threadBounds{timeout: timeout, grace: time.Minute}); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("OpenThreads of an app-server that does not answer = %v, want ErrNoAnswer", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("OpenThreads was cut after %v, want about %v", d, timeout)
	}
}

func TestTheListerEndsTheAppServerOnClose(t *testing.T) {
	ctx := testContext(t)
	tr := listerTranscript(t, TestedVersion,
		`> {"method":"initialized"}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)
	th, r := openReplay(t, ctx, 10*time.Second, tr)
	start := time.Now()
	th.Close()
	// The grace is a minute: a Close that had to kill would take it.
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Close took %v", d)
	}
	if err := r.Last().Wait(); err != nil {
		t.Fatalf("the app-server after Close: %v, want exit 0 on stdin EOF", err)
	}
	// Calls after Close write nothing: the replay fails on any line.
	if _, _, err := th.List(ctx, ListQuery{}); !errors.Is(err, harness.ErrClosed) {
		t.Fatalf("List after Close = %v, want ErrClosed", err)
	}
	if err := th.Close(); err != nil {
		t.Fatalf("a second Close: %v", err)
	}
}

func TestOpenThreadsRefusesAVersionBelowTheMinimum(t *testing.T) {
	ctx := testContext(t)
	tr := listerTranscript(t, "0.173.9", `# {"eof":true}`)
	_, err := openThreads(ctx, aitest.NewReplay(t, tr), nil, "", threadBounds{timeout: 10 * time.Second, grace: time.Minute})
	var verr *harness.VersionError
	if !errors.As(err, &verr) || verr.Got.String() != "0.173.9" || verr.Min.String() != MinVersion {
		t.Fatalf("OpenThreads of 0.173.9 = %v, want a VersionError", err)
	}
}

func TestTheListerRefusesARequestOfCodexAndSkipsWhatItCannotRead(t *testing.T) {
	ctx := testContext(t)
	w := newWire(t)
	opened := make(chan error, 1)
	var th *Threads
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		var err error
		th, err = openThreads(ctx, sp, nil, "", threadBounds{timeout: 10 * time.Second, grace: time.Minute})
		opened <- err
	}()
	w.answer(w.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	if m := w.next(); m.Method != methodInitialized {
		t.Fatalf("after initialize the lister wrote %s", m.raw)
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	defer th.Close()

	type listed struct {
		ts  []Thread
		err error
	}
	got := make(chan listed, 1)
	go func() {
		ts, _, err := th.List(ctx, ListQuery{})
		got <- listed{ts, err}
	}()
	list := w.expect(methodThreadList)
	w.frame(`not json`)
	w.frame(`{"id":99,"result":{}}`)
	w.frame(`{"id":0,"method":"item/tool/requestUserInput","params":{}}`)
	if m := w.next(); string(m.ID) != "0" || m.Method != "" || !strings.Contains(m.raw, `"code":-32601`) {
		t.Fatalf("the lister answered a request of Codex's with %s, want a method-not-found error", m.raw)
	}
	w.frame(`{"id":` + string(list.ID) + `,"error":{"code":-32600,"message":"bad cwd"}}`)
	l := <-got
	var rpc *RPCError
	if !errors.As(l.err, &rpc) || rpc.Method != methodThreadList || rpc.Message != "bad cwd" {
		t.Fatalf("List answered with an error = %+v, %v; want the RPCError of thread/list", l.ts, l.err)
	}
}

func TestSearchFollowsAndReturnsCodexsCursor(t *testing.T) {
	ctx := testContext(t)
	hit := func(id, cwd string) string {
		return `{"snippet":"the lexer","thread":{"id":"` + id + `","cwd":"` + cwd + `","preview":"p","createdAt":1,"updatedAt":2}}`
	}
	tr := listerTranscript(t, TestedVersion,
		`> {"method":"initialized"}`,
		// A Search for 3 takes two pages and returns the cursor after the
		// second, which Codex gave although it has more.
		`> {"id":2,"method":"thread/search","params":{"searchTerm":"lexer","limit":3}}`,
		`< {"id":2,"result":{"data":[`+hit("a", "/v")+`,`+hit("b", "/v")+`],"nextCursor":"s1"}}`,
		`> {"id":3,"method":"thread/search","params":{"searchTerm":"lexer","limit":1,"cursor":"s1"}}`,
		`< {"id":3,"result":{"data":[`+hit("c", "/v")+`],"nextCursor":"s2"}}`,
		// A Search from that cursor goes on there, to the end.
		`> {"id":4,"method":"thread/search","params":{"searchTerm":"lexer","limit":100,"cursor":"s2"}}`,
		`< {"id":4,"result":{"data":[`+hit("d", "/w")+`],"nextCursor":null}}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)
	th, _ := openReplay(t, ctx, 10*time.Second, tr)
	ids := func(hs []SearchHit) []string {
		var out []string
		for _, h := range hs {
			out = append(out, h.Thread.ID)
		}
		return out
	}
	hits, next, err := th.Search(ctx, SearchQuery{Term: "lexer", Limit: 3})
	if err != nil || !slices.Equal(ids(hits), []string{"a", "b", "c"}) || next != "s2" {
		t.Fatalf("Search up to 3 = %q, cursor %q, %v; want a, b, c and the cursor s2", ids(hits), next, err)
	}
	hits, next, err = th.Search(ctx, SearchQuery{Term: "lexer", Cursor: next})
	if err != nil || !slices.Equal(ids(hits), []string{"d"}) || next != "" {
		t.Fatalf("Search from s2 = %q, cursor %q, %v; want d and no cursor", ids(hits), next, err)
	}
}

// turnLine is a turn of thread/turns/list whose user message is user and
// whose answer is answer.
func turnLine(id, user, answer string) string {
	return fmt.Sprintf(`{"id":%q,"status":"completed","itemsView":"full","items":[`+
		`{"type":"userMessage","id":"u-%s","content":[{"type":"text","text":%q,"text_elements":[]}]},`+
		`{"type":"agentMessage","id":"a-%s","text":%q,"phase":"final_answer"}]}`, id, id, user, id, answer)
}

// readHead is the start of a Read of thread t: thread/read without its
// turns.
var readHead = []string{
	`> {"method":"initialized"}`,
	`> {"id":2,"method":"thread/read","params":{"threadId":"t","includeTurns":false}}`,
	`< {"id":2,"result":{"thread":{"id":"t","cwd":"/w","name":null,"preview":"one","createdAt":1,"updatedAt":2,"path":null,"turns":[]}}}`,
}

// texts are the turn ids and texts of items.
func texts(items []harness.Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Turn+":"+it.Text)
	}
	return out
}

func TestReadPagesTheTurnsInsteadOfAskingForTheWholeHistory(t *testing.T) {
	ctx := testContext(t)
	// thread/read with includeTurns answers with one line for the whole
	// thread: 75.6 MB for 144 turns of 512 KiB on 0.174.0. Read asks for
	// the thread alone and then for pages of turns, and the replay fails
	// on any other line.
	tr := listerTranscript(t, TestedVersion, append(slices.Clone(readHead),
		`> {"id":3,"method":"thread/turns/list","params":{"threadId":"t","limit":16,"sortDirection":"asc","itemsView":"full"}}`,
		`< {"id":3,"result":{"data":[`+turnLine("a", "one", "1")+`,`+turnLine("b", "two", "2")+`],"nextCursor":"c1"}}`,
		`> {"id":4,"method":"thread/turns/list","params":{"threadId":"t","limit":16,"sortDirection":"asc","itemsView":"full","cursor":"c1"}}`,
		`< {"id":4,"result":{"data":[`+turnLine("c", "three", "3")+`],"nextCursor":null}}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)...)
	th, _ := openReplay(t, ctx, 10*time.Second, tr)
	thread, items, cut, err := readThread(ctx, th, "t")
	if err != nil || cut {
		t.Fatalf("Read = cut %v, %v; want the whole thread", cut, err)
	}
	if thread.ID != "t" || thread.Title != "one" {
		t.Fatalf("the thread = %+v", thread)
	}
	want := []string{"a:one", "a:1", "b:two", "b:2", "c:three", "c:3"}
	if got := texts(items); !slices.Equal(got, want) {
		t.Fatalf("the items = %q, want %q", got, want)
	}
}

func TestAPageOfTurnsPastTheLineBoundIsReadOneTurnAtATime(t *testing.T) {
	ctx := testContext(t)
	const maxLine = 4 << 10
	big := strings.Repeat("x", maxLine)
	tr := listerTranscript(t, TestedVersion, append(slices.Clone(readHead),
		// The first page is longer than the bound: it is asked again for
		// one turn.
		`> {"id":3,"method":"thread/turns/list","params":{"threadId":"t","limit":16,"sortDirection":"asc","itemsView":"full"}}`,
		`< {"id":3,"result":{"data":[`+turnLine("a", "one", "1")+`,`+turnLine("b", "two", big)+`],"nextCursor":"c2"}}`,
		`> {"id":4,"method":"thread/turns/list","params":{"threadId":"t","limit":1,"sortDirection":"asc","itemsView":"full"}}`,
		`< {"id":4,"result":{"data":[`+turnLine("a", "one", "1")+`],"nextCursor":"c1"}}`,
		// Turn b alone is longer than the bound: it is taken without its
		// items, and the read goes on after it.
		`> {"id":5,"method":"thread/turns/list","params":{"threadId":"t","limit":1,"sortDirection":"asc","itemsView":"full","cursor":"c1"}}`,
		`< {"id":5,"result":{"data":[`+turnLine("b", "two", big)+`],"nextCursor":"c2"}}`,
		`> {"id":6,"method":"thread/turns/list","params":{"threadId":"t","limit":1,"sortDirection":"asc","itemsView":"notLoaded","cursor":"c1"}}`,
		`< {"id":6,"result":{"data":[{"id":"b","status":"completed","itemsView":"notLoaded","items":[]}],"nextCursor":"c2"}}`,
		`> {"id":7,"method":"thread/turns/list","params":{"threadId":"t","limit":1,"sortDirection":"asc","itemsView":"full","cursor":"c2"}}`,
		`< {"id":7,"result":{"data":[`+turnLine("c", "three", "3")+`],"nextCursor":null}}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)...)
	th, _ := openReplayWith(t, ctx, threadBounds{timeout: 10 * time.Second, grace: time.Minute, maxLine: maxLine}, tr)
	_, items, cut, err := readThread(ctx, th, "t")
	if err != nil || !cut {
		t.Fatalf("Read = cut %v, %v; want the thread, cut", cut, err)
	}
	want := []string{"a:one", "a:1", "c:three", "c:3"}
	if got := texts(items); !slices.Equal(got, want) {
		t.Fatalf("the items = %q, want %q: every turn but the one past the bound", got, want)
	}
}

// stallingWire is a wire whose stdin, once stall is called, stops being
// read as a full pipe does: a write blocks until resume, or until the
// process is killed or its pipes are closed.
type stallingWire struct {
	*wire
	mu      sync.Mutex
	gate    chan struct{} // nil while writes go through
	gone    chan struct{} // closed on Kill or Close
	once    sync.Once
	killed  chan struct{} // closed on Kill
	kill    sync.Once
	blocked atomic.Int32 // the writes that found stdin full
}

func newStallingWire(t *testing.T) *stallingWire {
	return &stallingWire{wire: newWire(t), gone: make(chan struct{}), killed: make(chan struct{})}
}

func (s *stallingWire) stall() {
	s.mu.Lock()
	s.gate = make(chan struct{})
	s.mu.Unlock()
}

func (s *stallingWire) resume() {
	s.mu.Lock()
	close(s.gate)
	s.gate = nil
	s.mu.Unlock()
}

func (s *stallingWire) Write(b []byte) (int, error) {
	s.mu.Lock()
	gate := s.gate
	s.mu.Unlock()
	if gate != nil {
		s.blocked.Add(1)
		select {
		case <-gate:
		case <-s.gone:
			return 0, io.ErrClosedPipe
		}
	}
	return s.wire.Write(b)
}

func (s *stallingWire) Kill() error {
	s.kill.Do(func() { close(s.killed) })
	s.once.Do(func() { close(s.gone) })
	return s.wire.Kill()
}

func (s *stallingWire) Close() error { s.once.Do(func() { close(s.gone) }); return s.wire.Close() }

// openStalling opens a lister over a stalling wire with the call timeout.
func openStalling(t *testing.T, ctx context.Context, timeout time.Duration) (*Threads, *stallingWire) {
	t.Helper()
	s := newStallingWire(t)
	opened := make(chan error, 1)
	var th *Threads
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return s, nil })
	go func() {
		var err error
		th, err = openThreads(ctx, sp, nil, "", threadBounds{timeout: timeout, grace: time.Minute})
		opened <- err
	}()
	s.answer(s.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	if m := s.next(); m.Method != methodInitialized {
		t.Fatalf("after initialize the lister wrote %s", m.raw)
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { th.Close() })
	return th, s
}

// listShort calls List with a deadline of a few milliseconds, which must
// end it.
func listShort(t *testing.T, ctx context.Context, th *Threads) {
	t.Helper()
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, _, err := th.List(short, ListQuery{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a List whose deadline passed = %v, want DeadlineExceeded", err)
	}
}

func TestAWriteCodexDoesNotReadCutsTheAppServerThoughItsCallsGaveUp(t *testing.T) {
	ctx := testContext(t)
	const timeout = 300 * time.Millisecond
	th, s := openStalling(t, ctx, timeout)
	s.stall()
	// Each call gives up before the timeout; the first write still waits
	// on the full pipe, and the others behind it.
	for range 3 {
		listShort(t, ctx, th)
	}
	select {
	case <-s.killed:
	case <-time.After(10 * time.Second):
		t.Fatalf("the app-server that does not read its stdin was not cut, %v after the write began", 10*time.Second)
	}
	if n := s.blocked.Load(); n != 1 {
		t.Fatalf("%d writes reached the full pipe, want 1: the requests queued behind it were given up", n)
	}
	if _, _, err := th.List(ctx, ListQuery{}); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("List after the cut = %v, want ErrNoAnswer", err)
	}
}

func TestARequestGivenUpBeforeItIsWrittenIsNeverSent(t *testing.T) {
	ctx := testContext(t)
	th, s := openStalling(t, ctx, 10*time.Second)
	s.stall()
	listShort(t, ctx, th) // id 2, its write waits on the full pipe
	listShort(t, ctx, th) // id 3, queued behind it
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := th.List(canceled, ListQuery{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a List whose ctx had ended = %v, want Canceled", err)
	}
	s.resume()
	// The write in progress cannot be taken back; the queued one is
	// dropped, and a call that had ended sent nothing.
	if m := s.expect(methodThreadList); string(m.ID) != "2" {
		t.Fatalf("after the pipe drained the lister wrote %s first, want the request 2 already in the pipe", m.raw)
	}
	type listed struct {
		ts  []Thread
		err error
	}
	got := make(chan listed, 1)
	go func() {
		ts, _, err := th.List(ctx, ListQuery{})
		got <- listed{ts, err}
	}()
	m := s.expect(methodThreadList)
	if string(m.ID) != "4" {
		t.Fatalf("the next request is %s, want the new List as id 4: a request given up on was sent", m.raw)
	}
	s.answer(m, `{"data":[{"id":"a","cwd":"/w","preview":"a","createdAt":1,"updatedAt":2}],"nextCursor":null}`)
	if l := <-got; l.err != nil || len(l.ts) != 1 {
		t.Fatalf("the List after the pipe drained = %+v, %v", l.ts, l.err)
	}
	s.quiet(100*time.Millisecond, "nothing else was asked")
}

func TestReadNewestPagesTheTurnsNewestFirstAndStopsOnceItHasEnough(t *testing.T) {
	ctx := testContext(t)
	// A thread of four turns, two to a page in this replay: a view of an
	// agent's transcript wants its newest turns, so the pages go
	// newest first, and the read stops once the caller has enough. The
	// items come back in the order of the conversation.
	tr := listerTranscript(t, TestedVersion, append(slices.Clone(readHead),
		`> {"id":3,"method":"thread/turns/list","params":{"threadId":"t","limit":16,"sortDirection":"desc","itemsView":"full"}}`,
		`< {"id":3,"result":{"data":[`+turnLine("d", "four", "4")+`,`+turnLine("c", "three", "3")+`],"nextCursor":"c1"}}`,
		`> {"id":4,"method":"thread/turns/list","params":{"threadId":"t","limit":16,"sortDirection":"desc","itemsView":"full","cursor":"c1"}}`,
		`< {"id":4,"result":{"data":[`+turnLine("b", "two", "2")+`],"nextCursor":"c2"}}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)...)
	th, _ := openReplay(t, ctx, 10*time.Second, tr)
	var given [][]string
	thread, items, cut, err := readNewest(ctx, th, "t", func(page []harness.Item) bool {
		given = append(given, texts(page))
		return len(given) == 2
	})
	if err != nil || !cut {
		t.Fatalf("ReadNewest = cut %v, %v; want the newest turns, cut", cut, err)
	}
	if thread.ID != "t" || thread.Cwd != "/w" {
		t.Fatalf("the thread = %+v", thread)
	}
	want := []string{"b:two", "b:2", "c:three", "c:3", "d:four", "d:4"}
	if got := texts(items); !slices.Equal(got, want) {
		t.Fatalf("the items = %q, want %q", got, want)
	}
	if fmt.Sprint(given) != fmt.Sprint([][]string{{"c:three", "c:3", "d:four", "d:4"}, {"b:two", "b:2"}}) {
		t.Fatalf("the pages given = %q, want each in the order of the conversation, the newest first", given)
	}
}

func TestReadNewestOfAThreadReadToItsFirstTurnIsNotCut(t *testing.T) {
	ctx := testContext(t)
	tr := listerTranscript(t, TestedVersion, append(slices.Clone(readHead),
		`> {"id":3,"method":"thread/turns/list","params":{"threadId":"t","limit":16,"sortDirection":"desc","itemsView":"full"}}`,
		`< {"id":3,"result":{"data":[`+turnLine("b", "two", "2")+`,`+turnLine("a", "one", "1")+`],"nextCursor":null}}`,
		`# {"eof":true}`,
		`# {"exit":0}`,
	)...)
	th, _ := openReplay(t, ctx, 10*time.Second, tr)
	_, items, cut, err := readNewest(ctx, th, "t", func([]harness.Item) bool { return true })
	if err != nil || cut {
		t.Fatalf("ReadNewest = cut %v, %v; want the whole thread", cut, err)
	}
	if got, want := texts(items), []string{"a:one", "a:1", "b:two", "b:2"}; !slices.Equal(got, want) {
		t.Fatalf("the items = %q, want %q", got, want)
	}
}

// readThread reads the thread as a view of a Codex agent's transcript
// pages its turns (pageTurns), oldest first, after thread/read: the
// thread, and its items in the order of the conversation.
func readThread(ctx context.Context, th *Threads, id string) (Thread, []harness.Item, bool, error) {
	var r threadReadResponse
	if err := th.call(ctx, methodThreadRead, threadReadParams{ThreadID: id}, &r); err != nil {
		return Thread{}, nil, false, err
	}
	var turns []threadTurn
	cut, err := pageTurns(ctx, th.call, id, sortAscending, func(page []threadTurn) bool {
		turns = append(turns, page...)
		return false
	})
	if err != nil {
		return Thread{}, nil, false, err
	}
	return r.Thread.thread(), turnItems(turns), cut, nil
}

// readNewest reads the thread as readThread does, but pages its turns
// newest first, as a Codex agent's transcript is read, until enough says
// it has had enough; the items come in the order of the conversation.
func readNewest(ctx context.Context, th *Threads, id string, enough func([]harness.Item) bool) (Thread, []harness.Item, bool, error) {
	var r threadReadResponse
	if err := th.call(ctx, methodThreadRead, threadReadParams{ThreadID: id}, &r); err != nil {
		return Thread{}, nil, false, err
	}
	var pages [][]threadTurn
	cut, err := pageTurns(ctx, th.call, id, sortDescending, func(page []threadTurn) bool {
		page = slices.Clone(page)
		slices.Reverse(page)
		pages = append(pages, page)
		return enough(turnItems(page))
	})
	if err != nil {
		return Thread{}, nil, false, err
	}
	var turns []threadTurn
	for _, p := range slices.Backward(pages) {
		turns = append(turns, p...)
	}
	return r.Thread.thread(), turnItems(turns), cut, nil
}
