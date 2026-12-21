package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
)

// The fake image of ai.search: the test binary, linked as devtools into a
// directory of the test and run by the server as its own image, becomes
// the helper searchAnswerHelper through testkit's variable, which the
// server's environment carries to it. The variables below tell it what
// to expect and where to say that it ran.
const (
	searchHelper   = "ai-search-answer"
	searchStateVar = "DEVTOOLS_TEST_AI_SEARCH_STATE" // the DEVTOOLS_AI_STATE it must get
	searchRunsVar  = "DEVTOOLS_TEST_AI_SEARCH_RUNS"  // a directory where each run writes a file named by its pid
	searchCredVar  = "DEVTOOLS_AI_CRED"              // in the server's environment, never in the search's
)

// The texts of a query that make the fake do something else than answer.
const (
	searchHang     = "hang"      // never answer
	searchWait     = "wait"      // answer once the file release is in the runs directory
	searchHuge     = "huge"      // print more than MaxAISearchResult bytes
	searchLong     = "long"      // a title longer than MaxAITitle
	searchTooMany  = "too many"  // one conversation more than the limit
	searchFail     = "fail"      // exit 2 with a line on standard error
	searchReleased = "release"   // the file of searchWait
	searchRef      = "devtools:" // the prefix of the refs of its answers
)

func init() { testkit.RegisterHelper(searchHelper, searchAnswerHelper) }

// searchAnswerHelper is the fake `devtools ai search-answer`. It checks
// its arguments and its environment, says that it ran, and answers as
// the text of the query asks; a check that fails exits 3 with the reason
// on standard error, which the server's error carries.
func searchAnswerHelper(args []string) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
		return 3
	}
	if !slices.Equal(args, []string{"ai", "search-answer"}) {
		return fail("arguments %q", args)
	}
	if want, got := os.Getenv(searchStateVar), os.Getenv(proto.EnvAIState); want == "" || got != want {
		return fail("%s=%q, want %q", proto.EnvAIState, got, want)
	}
	for _, name := range []string{proto.EnvPane, searchCredVar} {
		if v, ok := os.LookupEnv(name); ok {
			return fail("%s=%q reached the search", name, v)
		}
	}
	raw := os.Getenv(proto.AISearchEnv)
	var q proto.AISearch
	if err := json.Unmarshal([]byte(raw), &q); err != nil || q.Check() != nil {
		return fail("%s=%q is no query", proto.AISearchEnv, raw)
	}
	runs := os.Getenv(searchRunsVar)
	if err := os.WriteFile(filepath.Join(runs, strconv.Itoa(os.Getpid())), nil, 0o600); err != nil {
		return fail("%v", err)
	}

	conv := func(i int, title string) proto.AIConversation {
		return proto.AIConversation{
			Ref:       searchRef + fmt.Sprintf("%026d", i),
			Harnesses: []string{proto.AIHarnessClaude},
			Title:     title,
			Snippet:   raw,
			Cwd:       "/work",
			Worktree:  "/work",
			Updated:   "2026-12-11T09:00:00.123456789Z",
		}
	}
	res := proto.AISearchResult{
		Machine:       "elsewhere",
		Conversations: []proto.AIConversation{conv(1, q.Text)},
		Next:          "next-cursor",
		Notices:       []proto.AINotice{{Source: "codex", Kind: "skipped", Detail: "not on another machine"}},
	}
	switch q.Text {
	case searchHang:
		time.Sleep(time.Minute)
		return fail("still running after a minute")
	case searchWait:
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(runs, searchReleased)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				return fail("not released within 30 s")
			}
		}
	case searchHuge:
		os.Stdout.WriteString(`{"machine":"` + strings.Repeat("x", proto.MaxAISearchResult) + `"}` + "\n")
		return 0
	case searchLong:
		res.Conversations[0].Title = strings.Repeat("t", proto.MaxAITitle+1)
	case searchTooMany:
		res.Conversations = nil
		for i := range q.PageLimit() + 1 {
			res.Conversations = append(res.Conversations, conv(i, "one too many"))
		}
	case searchFail:
		fmt.Fprintln(os.Stderr, "bad search: the fake refuses")
		return 2
	}
	b, err := json.Marshal(res)
	if err != nil {
		return fail("%v", err)
	}
	os.Stdout.Write(append(b, '\n'))
	return 0
}

// searchServer is a server whose running image is the fake, reached
// through a link named devtools, with DEVTOOLS_PANE and a credential of a
// conversation in its environment, which the search must not get. It
// returns the directory the runs of the fake are recorded in.
func searchServer(t *testing.T, opts ...func(*Options)) (*testServer, string) {
	t.Helper()
	tmp := testkit.ShortTempDir(t)
	argv, helperEnv := testkit.HelperCommand(searchHelper)
	link := filepath.Join(mkdir(t, filepath.Join(tmp, "store", "x-devtools", "bin")), "devtools")
	if err := os.Symlink(argv[0], link); err != nil {
		t.Fatal(err)
	}
	runs := mkdir(t, filepath.Join(tmp, "runs"))
	state := filepath.Join(tmp, "ai-state")
	ts := newTestServer(t, func(o *Options) {
		o.Self = platform.Identity{Path: link}
		o.Env = append(o.Env, helperEnv...)
		o.Env = append(o.Env,
			proto.EnvAIState+"="+state,
			searchStateVar+"="+state,
			searchRunsVar+"="+runs,
			proto.EnvPane+"=p7",
			searchCredVar+"=0123456789abcdef",
		)
		for _, f := range opts {
			f(o)
		}
	})
	return ts, runs
}

// searchRuns are the pids of the runs of the fake so far.
func searchRuns(t *testing.T, runs string) []int {
	t.Helper()
	entries, err := os.ReadDir(runs)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// waitStarted waits until n runs of the fake have started and returns
// their pids.
func waitStarted(t *testing.T, runs string, n int) []int {
	t.Helper()
	var pids []int
	testkit.Eventually(t, 10*time.Second, fmt.Sprintf("%d searches running", n), func() bool {
		pids = searchRuns(t, runs)
		return len(pids) >= n
	})
	return pids
}

// waitGone waits until no process has pid: the server killed and reaped
// the program.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	testkit.Eventually(t, 10*time.Second, fmt.Sprintf("the search %d ends", pid), func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

// pendingSearch is an ai.search on a connection of its own whose reply
// is read on a goroutine, so that the test can do other things while the
// search runs.
type pendingSearch struct {
	nc    net.Conn
	reply chan proto.Reply
}

// searchLater sends q from a new one-shot connection and returns at once.
func searchLater(t *testing.T, ts *testServer, q proto.AISearch) *pendingSearch {
	t.Helper()
	nc, m := rawHello(t, ts.socket, prototest.Oneshot(""))
	if m.T != proto.TypeWelcome {
		t.Fatalf("the hello was answered %s", m.T)
	}
	nc.SetDeadline(time.Time{})
	const id = 1
	if err := proto.WriteMsg(nc, proto.Request(id, q)); err != nil {
		t.Fatal(err)
	}
	p := &pendingSearch{nc: nc, reply: make(chan proto.Reply, 1)}
	go func() {
		for {
			m, err := proto.ReadMsg(nc)
			if err != nil {
				close(p.reply)
				return
			}
			if m.T == proto.TypePing {
				proto.WriteMsg(nc, proto.Encode(proto.Pong{}))
				continue
			}
			if r, ok := proto.AsReply(m); ok && m.ID == id {
				p.reply <- r
				return
			}
		}
	}()
	return p
}

// wait returns the reply of the search.
func (p *pendingSearch) wait(t *testing.T) proto.Reply {
	t.Helper()
	select {
	case r, ok := <-p.reply:
		if !ok {
			t.Fatal("the connection ended before the reply to ai.search")
		}
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("no reply to ai.search within 20 s")
	}
	return proto.Reply{}
}

// searchResult decodes the ok of an ai.search, failing the test on an err.
func searchResult(t *testing.T, r proto.Reply) proto.AISearchResult {
	t.Helper()
	if !r.OK {
		t.Fatalf("ai.search answered %s: %s", r.Code, r.Text)
	}
	var res proto.AISearchResult
	if err := r.Msg.Decode(&res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestAnAiSearchIsAnsweredWithTheResultOfTheServersOwnImage(t *testing.T) {
	ts, runs := searchServer(t)
	q := proto.AISearch{Text: "quokka fixture", Harness: proto.AIHarnessClaude, LiveOnly: true, Limit: 5, Cursor: "c1"}
	want, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	// A local one-shot and a bridged window alike.
	bridged := bridgeHello()
	for _, c := range []*prototest.Client{ts.oneshot(), prototest.Dial(t, ts.socket, bridged)} {
		res := searchResult(t, c.Request(q))
		if res.Machine != "testhost" {
			t.Fatalf("the answer is of machine %q, want the server's host testhost", res.Machine)
		}
		if len(res.Conversations) != 1 || res.Next != "next-cursor" || len(res.Notices) != 1 {
			t.Fatalf("the answer is %+v, want the fake's page", res)
		}
		got := res.Conversations[0]
		if got.Title != q.Text || got.Snippet != string(want) || got.Ref != searchRef+fmt.Sprintf("%026d", 1) {
			t.Fatalf("the fake got the query %q (title %q), want %s", got.Snippet, got.Title, want)
		}
	}
	if n := len(searchRuns(t, runs)); n != 2 {
		t.Fatalf("the image ran %d times for two searches", n)
	}

	// A failing program is an internal error with the line it wrote.
	r := ts.oneshot().Request(proto.AISearch{Text: searchFail})
	if r.OK || r.Code != proto.CodeInternal || !strings.Contains(r.Text, "bad search: the fake refuses") {
		t.Fatalf("a failing search answered %s %s (%s), want internal with its error", r.Msg.T, r.Code, r.Text)
	}
}

func TestAThirdConcurrentAiSearchIsBusyAndTheLoopKeepsAnsweringStateGetMeanwhile(t *testing.T) {
	ts, runs := searchServer(t)
	first := searchLater(t, ts, proto.AISearch{Text: searchWait})
	second := searchLater(t, ts, proto.AISearch{Text: searchWait})
	waitStarted(t, runs, 2)

	c := ts.oneshot()
	r := c.Request(proto.AISearch{Text: "a third"})
	if r.OK || r.Code != proto.CodeBusy || r.Text == "" {
		t.Fatalf("a third search answered %s %s (%s), want busy", r.Msg.T, r.Code, r.Text)
	}
	if n := len(searchRuns(t, runs)); n != 2 {
		t.Fatalf("%d searches started, want the 2 that were not busy", n)
	}
	// The loop is not waiting for the two that run.
	for range 3 {
		start := time.Now()
		ts.stateGet(c)
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("state.get took %v while two searches ran", d)
		}
	}
	ts.open(c)

	if err := os.WriteFile(filepath.Join(runs, searchReleased), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*pendingSearch{first, second} {
		if res := searchResult(t, p.wait(t)); len(res.Conversations) != 1 || res.Conversations[0].Title != searchWait {
			t.Fatalf("a released search answered %+v", res)
		}
	}
	// Both are done: a new search runs again.
	if res := searchResult(t, c.Request(proto.AISearch{Text: "after"})); res.Conversations[0].Title != "after" {
		t.Fatalf("the search after answered %+v", res)
	}
}

func TestASlowAiSearchIsKilledAtItsDeadlineAndAnsweredInternal(t *testing.T) {
	timeout := aiSearchTimeout
	t.Cleanup(func() { aiSearchTimeout = timeout })
	aiSearchTimeout = 300 * time.Millisecond
	ts, runs := searchServer(t)
	start := time.Now()
	r := ts.oneshot().Request(proto.AISearch{Text: searchHang})
	if r.OK || r.Code != proto.CodeInternal || !strings.Contains(r.Text, "did not answer within 300ms") {
		t.Fatalf("a search past its deadline answered %s %s (%s), want internal", r.Msg.T, r.Code, r.Text)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the search past its deadline of 300 ms was answered after %v", d)
	}
	pids := searchRuns(t, runs)
	if len(pids) != 1 {
		t.Fatalf("%d runs of the image, want 1", len(pids))
	}
	waitGone(t, pids[0])
}

func TestAnAiSearchWhoseConnectionEndsKillsItsProgram(t *testing.T) {
	ts, runs := searchServer(t)
	p := searchLater(t, ts, proto.AISearch{Text: searchHang})
	pid := waitStarted(t, runs, 1)[0]
	p.nc.Close()
	waitGone(t, pid)
	// Its slot is free again once the loop had the end of its run.
	testkit.Eventually(t, 10*time.Second, "no search running", func() bool {
		n := -1
		ts.do(func(c *core) { n = len(c.searches.running) })
		return n == 0
	})
}

func TestALiveUpgradeIsBusyWhileAnAiSearchRuns(t *testing.T) {
	// The program of a search is a child of the server that only the
	// goroutine of its search waits for and kills at its deadline; the
	// exec ends that goroutine and the new image adopts the programs of
	// panes alone, so a search that ran through the exec would run past
	// its deadline and stay a zombie after it ends.
	var execs atomic.Int32
	ts, runs := searchServer(t, func(o *Options) {
		o.Program = o.Self.Path
		o.UpgradeForce = true
		o.Check = fakeUpgradeCheck
		o.Exec = func(h *Handover) error {
			execs.Add(1)
			h.Accept()
			return errors.New("the test does not exec")
		}
	})
	upgrade := func() proto.Reply {
		t.Helper()
		return ts.oneshot().Request(proto.ServerUpgrade{Force: true})
	}

	p := searchLater(t, ts, proto.AISearch{Text: searchHang})
	pid := waitStarted(t, runs, 1)[0]
	if r := upgrade(); r.OK || r.Code != proto.CodeBusy || !strings.Contains(r.Text, "search") {
		t.Fatalf("server.upgrade while a search runs answered %s %s (%s), want busy", r.Msg.T, r.Code, r.Text)
	}
	if n := execs.Load(); n != 0 {
		t.Fatalf("the server exec'd %d times while the search %d ran", n, pid)
	}
	// The search was left alone: it runs on, and its slot is still taken.
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the search %d after the refused upgrade: %v", pid, err)
	}

	// Once the search ended and its reply was on the loop, the upgrade
	// goes ahead (to the exec of the test, which fails and rolls back).
	p.nc.Close()
	waitGone(t, pid)
	testkit.Eventually(t, 10*time.Second, "no search running", func() bool {
		n := -1
		ts.do(func(c *core) { n = len(c.searches.running) })
		return n == 0
	})
	if r := upgrade(); !r.OK {
		t.Fatalf("server.upgrade without a search answered %s %s (%s)", r.Msg.T, r.Code, r.Text)
	}
	if n := execs.Load(); n != 1 {
		t.Fatalf("the server exec'd %d times without a search, want 1", n)
	}
}

// fakeUpgradeCheck is upgrade-check of a build that is this one: its
// check, and the sample read in this process.
func fakeUpgradeCheck(ctx context.Context, path string, args []string) ([]byte, error) {
	if i := slices.Index(args, "--sample"); i >= 0 && i+3 < len(args) {
		data, err := os.ReadFile(args[i+1])
		if err != nil {
			return nil, err
		}
		got, err := ReadSample(args[i+3], data)
		if err != nil {
			return nil, err
		}
		return json.Marshal(got)
	}
	return json.Marshal(LocalCheck("0.0.0-test"))
}

func TestAnAiSearchOutOfBoundsIsRefusedBeforeAnythingRuns(t *testing.T) {
	ts, runs := searchServer(t)
	run := aiSearchRun
	t.Cleanup(func() { aiSearchRun = run })
	ran := 0
	aiSearchRun = func(ctx context.Context, path string, args, env []string, limit int) ([]byte, error) {
		ran++
		return run(ctx, path, args, env, limit)
	}
	c := ts.oneshot()
	long := strings.Repeat("x", proto.MaxAISearchText+1)
	for _, q := range []any{
		proto.AISearch{Text: long},
		proto.AISearch{Cursor: long},
		proto.AISearch{Limit: proto.MaxAISearchLimit + 1},
		proto.AISearch{Limit: -1},
		proto.AISearch{Harness: "gemini"},
		proto.AISearch{Text: "a\x00b"},
		`{"t":"ai.search","id":1,"limit":"many"}`,
	} {
		var r proto.Reply
		if body, ok := q.(string); ok {
			// A request that does not decode: sent as it is.
			r = requestRaw(t, ts, body)
		} else {
			r = c.Request(q)
		}
		if r.OK || r.Code != proto.CodeInvalid || r.Text == "" {
			t.Fatalf("ai.search %+v answered %s %s (%s), want invalid", q, r.Msg.T, r.Code, r.Text)
		}
	}
	ts.do(func(*core) {}) // anything the loop started is started by now
	if ran != 0 || len(searchRuns(t, runs)) != 0 {
		t.Fatalf("refused searches ran the image %d times (%v)", ran, searchRuns(t, runs))
	}
}

// requestRaw sends body, a request of id 1, as it is on a new one-shot
// connection and returns its reply: a body that is not the message's
// struct, which prototest.Client does not send as a request.
func requestRaw(t *testing.T, ts *testServer, body string) proto.Reply {
	t.Helper()
	nc, w := rawHello(t, ts.socket, prototest.Oneshot(""))
	if w.T != proto.TypeWelcome {
		t.Fatalf("the hello was answered %s", w.T)
	}
	m := proto.Msg{T: proto.TypeAISearch, ID: 1, Body: json.RawMessage(body)}
	if err := proto.WriteMsg(nc, m); err != nil {
		t.Fatal(err)
	}
	for {
		got, err := proto.ReadMsg(nc)
		if err != nil {
			t.Fatalf("no reply to %s: %v", body, err)
		}
		if r, ok := proto.AsReply(got); ok && got.ID == 1 {
			return r
		}
	}
}

func TestAnAnswerOverTheBoundIsRefused(t *testing.T) {
	ts, _ := searchServer(t)
	c := ts.oneshot()
	for _, tc := range []struct {
		q    proto.AISearch
		text string
	}{
		{proto.AISearch{Text: searchHuge}, fmt.Sprintf("more than %d bytes", proto.MaxAISearchResult+1)},
		{proto.AISearch{Text: searchLong}, "a title is 513 bytes"},
		{proto.AISearch{Text: searchTooMany, Limit: 3}, "4 conversations, more than the 3 asked for"},
	} {
		r := c.Request(tc.q)
		if r.OK || r.Code != proto.CodeInternal || !strings.Contains(r.Text, tc.text) {
			t.Fatalf("an answer %q answered %s %s (%s), want internal with %q", tc.q.Text, r.Msg.T, r.Code, r.Text, tc.text)
		}
	}
	// The answer at its bound is relayed.
	if res := searchResult(t, c.Request(proto.AISearch{Text: "fits"})); len(res.Conversations) != 1 {
		t.Fatalf("an answer within its bounds was %+v", res)
	}
}

func TestAnAiSearchAnswerIsCheckedAgainstEveryBound(t *testing.T) {
	conv := proto.AIConversation{Ref: "devtools:x", Harnesses: []string{"claude"}, Updated: "2026-12-11T09:00:00Z"}
	ok := proto.AISearchResult{Conversations: []proto.AIConversation{conv}}
	for _, tc := range []struct {
		name string
		edit func(r *proto.AISearchResult)
	}{
		{"a ref", func(r *proto.AISearchResult) { r.Conversations[0].Ref = strings.Repeat("r", proto.MaxAIRef+1) }},
		{"a snippet", func(r *proto.AISearchResult) { r.Conversations[0].Snippet = strings.Repeat("s", proto.MaxAISnippet+1) }},
		{"a cwd", func(r *proto.AISearchResult) { r.Conversations[0].Cwd = strings.Repeat("c", proto.MaxAIPath+1) }},
		{"a worktree", func(r *proto.AISearchResult) { r.Conversations[0].Worktree = strings.Repeat("w", proto.MaxAIPath+1) }},
		{"a time", func(r *proto.AISearchResult) { r.Conversations[0].Updated = strings.Repeat("9", maxAIUpdated+1) }},
		{"a parent", func(r *proto.AISearchResult) { r.Conversations[0].Parent = strings.Repeat("p", proto.MaxAIRef+1) }},
		{"a status", func(r *proto.AISearchResult) { r.Conversations[0].Status = strings.Repeat("s", proto.MaxAIStatus+1) }},
		{"a harness", func(r *proto.AISearchResult) {
			r.Conversations[0].Harnesses = []string{strings.Repeat("h", proto.MaxAIStatus+1)}
		}},
		{"harnesses", func(r *proto.AISearchResult) {
			r.Conversations[0].Harnesses = slices.Repeat([]string{"claude"}, proto.MaxAIHarnesses+1)
		}},
		{"the next cursor", func(r *proto.AISearchResult) { r.Next = strings.Repeat("n", proto.MaxAISearchCursor+1) }},
		{"notices", func(r *proto.AISearchResult) { r.Notices = make([]proto.AINotice, proto.MaxAINotices+1) }},
		{"a notice's detail", func(r *proto.AISearchResult) {
			r.Notices = []proto.AINotice{{Source: "claude", Kind: "failed", Detail: strings.Repeat("d", proto.MaxAIDetail+1)}}
		}},
	} {
		r := ok
		r.Conversations = []proto.AIConversation{conv}
		tc.edit(&r)
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := aiSearchAnswer(b, nil, nil, "testhost", 20); err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Fatalf("an answer with %s over its bound gave %v", tc.name, err)
		}
	}
	b, _ := json.Marshal(ok)
	res, err := aiSearchAnswer(append(b, '\n'), nil, nil, "testhost", 20)
	if err != nil || res.Machine != "testhost" {
		t.Fatalf("an answer within its bounds gave %+v, %v", res, err)
	}
	// No conversations is an empty list on the wire, not null.
	res, err = aiSearchAnswer([]byte(`{"machine":"elsewhere"}`), nil, nil, "testhost", 20)
	if err != nil || res.Conversations == nil {
		t.Fatalf("an empty page gave %+v, %v", res, err)
	}
}

func TestTheEnvironmentOfAnAiSearchHasNoPaneNoCredentialAndTheServersStateDirectory(t *testing.T) {
	server := []string{"HOME=/home/me", proto.EnvPane + "=p3", searchCredVar + "=secret", proto.EnvAIState + "=/elsewhere",
		proto.AISearchEnv + "={}", "PATH=/usr/bin:/bin", searchCredVar + "=again"}
	got := aiSearchEnv(server, "/state/ai", `{"text":"q"}`)
	want := []string{"HOME=/home/me", "PATH=/usr/bin:/bin", proto.EnvAIState + "=/state/ai", proto.AISearchEnv + `={"text":"q"}`}
	if !slices.Equal(got, want) {
		t.Fatalf("the environment of the search is %q, want %q", got, want)
	}
}

// fakeImage writes an executable file under dir that stands for the
// running image of a server (a fake pane never runs it) and returns its
// identity, as boot takes Options.Self.
func fakeImage(t *testing.T, dir string) platform.Identity {
	t.Helper()
	exe := filepath.Join(mkdir(t, filepath.Join(dir, "store", "x-devtools", "bin")), "devtools")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := platform.FileIdentity(exe)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// imageServer is a server that knows its running image and was started
// through a profile's link that points nowhere by now.
func imageServer(t *testing.T) *testServer {
	t.Helper()
	tmp := testkit.ShortTempDir(t)
	self := fakeImage(t, tmp)
	return newTestServer(t, func(o *Options) {
		o.Self = self
		o.Program = filepath.Join(tmp, "profile", "bin", "devtools")
	})
}

func TestAServerWhoseRunningImageIsGoneOrReplacedAnswersNoAiSearch(t *testing.T) {
	// The profile's link still points at another build, which may lack the
	// command: only the running image is ever run.
	tmp := testkit.ShortTempDir(t)
	self := fakeImage(t, filepath.Join(tmp, "running"))
	other := fakeImage(t, filepath.Join(tmp, "installed"))
	ts := newTestServer(t, func(o *Options) { o.Self, o.Program = self, other.Path })
	if caps := ts.oneshot().Welcome().Caps; !slices.Contains(caps, proto.CapAIIndex) {
		t.Fatalf("welcome.caps %v lacks ai-index", caps)
	}
	refused := func(what string) {
		t.Helper()
		c := ts.oneshot()
		if slices.Contains(c.Welcome().Caps, proto.CapAIIndex) {
			t.Fatalf("a server whose image was %s announces %v", what, c.Welcome().Caps)
		}
		if r := c.Request(proto.AISearch{Text: "q"}); r.OK || r.Code != proto.CodeUnsupported {
			t.Fatalf("ai.search with the image %s answered %s %s (%s), want unsupported", what, r.Msg.T, r.Code, r.Text)
		}
	}
	if err := os.Remove(self.Path); err != nil {
		t.Fatal(err)
	}
	refused("removed")
	if err := os.WriteFile(self.Path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused("replaced")
}
