package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/mcp"
	"devtools/internal/ai/store"
	"devtools/internal/cli"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
)

// The test binary is devtools too, and fake-claude and fake-codex: the
// conformance tests start `devtools ai mcp` as this binary linked under the
// name devtools, as a harness starts it, and its harnesses_list probes the
// fakes linked beside it.
func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	if name == "devtools" {
		os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	if run, ok := aitest.Fakes()[name]; ok {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// rpc is a message the server wrote.
type rpc struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// client talks to a server over two pipes, as a harness does: it writes
// lines and reads the server's, one JSON message each.
type client struct {
	t     *testing.T
	in    io.WriteCloser
	lines chan string
}

func newClient(t *testing.T, in io.WriteCloser, out io.Reader) *client {
	c := &client{t: t, in: in, lines: make(chan string, 64)}
	go func() {
		defer close(c.lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			c.lines <- sc.Text()
		}
	}()
	return c
}

func (c *client) send(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatalf("writing %q: %v", line, err)
	}
}

// next returns the next message the server wrote, failing the test when
// none comes within the timeout or the line is not one JSON message.
func (c *client) next(timeout time.Duration) rpc {
	c.t.Helper()
	select {
	case l, ok := <-c.lines:
		if !ok {
			c.t.Fatal("the server's output ended")
		}
		var r rpc
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			c.t.Fatalf("the server wrote %q, not one JSON message: %v", l, err)
		}
		return r
	case <-time.After(timeout):
		c.t.Fatalf("no message from the server within %v", timeout)
	}
	return rpc{}
}

// serve runs s on pipes and returns the client of it and a channel that
// gets Serve's error.
func serve(t *testing.T, ctx context.Context, s *mcp.Server) (*client, <-chan error) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := s.Serve(ctx, inR, outW)
		outW.Close()
		done <- err
	}()
	t.Cleanup(func() { inW.Close() })
	return newClient(t, inW, outR), done
}

func echoServer(handle func(ctx context.Context, c mcp.Call) (mcp.Result, error)) *mcp.Server {
	return &mcp.Server{
		Name: "test", Version: "1",
		Tools: []mcp.Tool{
			{Name: "echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Name: "slow", Description: "slow", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		Handle: handle,
	}
}

func TestAnUnknownRequestGetsMethodNotFoundAndANotificationNothing(t *testing.T) {
	c, _ := serve(t, context.Background(), echoServer(func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
		return mcp.Result{Text: "x"}, nil
	}))
	c.send(`{"jsonrpc":"2.0","id":"server-discover-probe-1","method":"server/discover","params":{}}`)
	c.send(`{"id":0,"method":"server/discover"}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/whatever","params":{}}`)
	c.send(`{"jsonrpc":"2.0","method":"server/discover"}`)
	c.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	for _, want := range []string{`"server-discover-probe-1"`, `0`} {
		r := c.next(5 * time.Second)
		if string(r.ID) != want || r.Error == nil || r.Error.Code != mcp.CodeMethodNotFound {
			t.Fatalf("server/discover with the id %s was answered %+v, want -32601 with its id", want, r)
		}
	}
	// The two notifications were not answered: the next message is the
	// answer to ping.
	if r := c.next(5 * time.Second); string(r.ID) != "7" || r.Error != nil || string(r.Result) != "{}" {
		t.Fatalf("after the notifications came %+v, want the answer to ping", r)
	}
}

func TestACancelledCallIsCancelledAndNeverAnswered(t *testing.T) {
	started := make(chan struct{})
	ended := make(chan error, 1)
	c, done := serve(t, context.Background(), echoServer(func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
		if call.Name == "slow" {
			close(started)
			<-ctx.Done()
			ended <- ctx.Err()
			return mcp.Result{Text: "too late"}, nil
		}
		return mcp.Result{Text: "echo"}, nil
	}))
	c.send(`{"jsonrpc":"2.0","id":"a-1","method":"tools/call","params":{"name":"slow","arguments":{}}}`)
	<-started
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"a-1","reason":"SdkError: Request timed out"}}`)
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the call's ctx ended without an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled call's ctx did not end")
	}
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo"}}`)
	if r := c.next(5 * time.Second); string(r.ID) != "2" {
		t.Fatalf("after the cancellation came %+v, want the answer to the call 2", r)
	}
	c.in.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve at EOF: %v", err)
	}
	for l := range c.lines {
		t.Errorf("the server wrote %s after the cancelled call ended", l)
	}
}

// chunkWriter writes what it gets in small pieces, yielding between them,
// as a pipe whose reader is slow may take a large write: two writes that
// are not serialized interleave in it.
type chunkWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	for i := 0; i < len(p); i += 512 {
		w.mu.Lock()
		w.buf.Write(p[i:min(i+512, len(p))])
		w.mu.Unlock()
		runtime.Gosched()
	}
	return len(p), nil
}

func TestCallsRunConcurrentlyAndAnswersAreNotInterleaved(t *testing.T) {
	const n = 8
	var inside atomic.Int32
	all := make(chan struct{})
	s := echoServer(func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
		// Every call waits until all n are inside Handle at once, which
		// only calls that run concurrently can be.
		if inside.Add(1) == n {
			close(all)
		}
		select {
		case <-all:
		case <-time.After(10 * time.Second):
			return mcp.Result{}, fmt.Errorf("the calls did not run at once")
		}
		return mcp.Result{Text: strings.Repeat(call.ID, 20000)}, nil
	})
	var in strings.Builder
	for i := range n {
		fmt.Fprintf(&in, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"slow","arguments":{}}}`+"\n", i)
	}
	w := &chunkWriter{}
	if err := s.Serve(context.Background(), strings.NewReader(in.String()), w); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(w.buf.String(), "\n"), "\n")
	if len(lines) != n {
		t.Fatalf("%d lines for %d calls", len(lines), n)
	}
	seen := map[string]bool{}
	for _, l := range lines {
		var r struct {
			ID     json.RawMessage `json:"id"`
			Result struct {
				Content []struct{ Text string } `json:"content"`
				IsError bool                    `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("a line of the answers is not one message (interleaved?): %v", err)
		}
		if r.Result.IsError || len(r.Result.Content) != 1 || r.Result.Content[0].Text != strings.Repeat(string(r.ID), 20000) {
			t.Fatalf("the answer to %s is not its own: error %v", r.ID, r.Result.IsError)
		}
		seen[string(r.ID)] = true
	}
	if len(seen) != n {
		t.Fatalf("answered %d of %d calls", len(seen), n)
	}
}

func TestAnOverlongLineIsRefusedAndTheServerGoesOn(t *testing.T) {
	s := echoServer(nil)
	s.MaxLine = 1024
	c, _ := serve(t, context.Background(), s)
	c.send(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", 5000) + `"}}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	r := c.next(5 * time.Second)
	if string(r.ID) != "null" || r.Error == nil || (r.Error.Code != mcp.CodeInvalidRequest && r.Error.Code != mcp.CodeParse) {
		t.Fatalf("the overlong line was answered %+v, want -32600 with a null id", r)
	}
	if r := c.next(5 * time.Second); string(r.ID) != "2" || r.Error != nil {
		t.Fatalf("the line after it was answered %+v", r)
	}
	// A line of exactly the bound is taken.
	pad := `{"jsonrpc":"2.0","id":3,"method":"ping","params":{"pad":"` + `"}}`
	c.send(strings.Replace(pad, `"pad":"`, `"pad":"`+strings.Repeat("y", 1024-len(pad)), 1))
	if r := c.next(5 * time.Second); string(r.ID) != "3" || r.Error != nil {
		t.Fatalf("a line of the bound was answered %+v", r)
	}
}

func TestInitializeAnswersTheClientsVersionOrTheNewest(t *testing.T) {
	c, _ := serve(t, context.Background(), echoServer(nil))
	for _, v := range []struct{ asked, want string }{
		{"2025-11-25", "2025-11-25"}, {"2025-06-18", "2025-06-18"}, {"2024-11-05", "2025-11-25"}, {"", "2025-11-25"},
	} {
		c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + v.asked + `"}}`)
		var res struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Capabilities    map[string]any `json:"capabilities"`
			ServerInfo      struct{ Name string }
		}
		r := c.next(5 * time.Second)
		if err := json.Unmarshal(r.Result, &res); err != nil || res.ProtocolVersion != v.want || res.Capabilities["tools"] == nil || res.ServerInfo.Name != "test" {
			t.Errorf("initialize asking %q = %s, want %s with tools", v.asked, r.Result, v.want)
		}
	}
}

func TestBadCallsGetInvalidParamsAndToolErrorsAResult(t *testing.T) {
	c, _ := serve(t, context.Background(), echoServer(func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
		if call.Name == "slow" {
			return mcp.Result{}, fmt.Errorf("%w: no field %q", mcp.ErrInvalidParams, "x")
		}
		return mcp.Result{}, fmt.Errorf("the index is gone")
	}))
	for _, l := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nothing"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":[1]}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slow","arguments":{"x":1}}}`,
	} {
		c.send(l)
		if r := c.next(5 * time.Second); r.Error == nil || r.Error.Code != mcp.CodeInvalidParams {
			t.Errorf("%s was answered %+v, want -32602", l, r)
		}
	}
	c.send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	r := c.next(5 * time.Second)
	var res struct {
		Content []struct{ Text string } `json:"content"`
		IsError bool                    `json:"isError"`
	}
	if json.Unmarshal(r.Result, &res); r.Error != nil || !res.IsError || len(res.Content) != 1 || res.Content[0].Text != "the index is gone" {
		t.Errorf("a failing tool was answered %+v %s, want a result with isError", r.Error, r.Result)
	}
}

func TestAnInvalidRequestGetsInvalidRequestAndOnlyBadJSONAParseError(t *testing.T) {
	c, _ := serve(t, context.Background(), echoServer(nil))
	for _, m := range []struct {
		line, id string
		code     int
	}{
		// Valid JSON, but no request: -32600, with the id when it is one.
		{`{}`, "null", mcp.CodeInvalidRequest},
		{`{"jsonrpc":"2.0"}`, "null", mcp.CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":1,"method":5}`, "1", mcp.CodeInvalidRequest},
		{`{"jsonrpc":"2.0","method":5}`, "null", mcp.CodeInvalidRequest},
		{`{"jsonrpc":2,"id":2,"method":"ping"}`, "2", mcp.CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":3}`, "3", mcp.CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, "null", mcp.CodeInvalidRequest},
		{`5`, "null", mcp.CodeInvalidRequest},
		{`"ping"`, "null", mcp.CodeInvalidRequest},
		{`[]`, "null", mcp.CodeInvalidRequest},
		// Not JSON: -32700.
		{`{"jsonrpc":"2.0","id":4,`, "null", mcp.CodeParse},
		{`{"id":5}}`, "null", mcp.CodeParse},
	} {
		c.send(m.line)
		r := c.next(5 * time.Second)
		if string(r.ID) != m.id || r.Error == nil || r.Error.Code != m.code {
			t.Errorf("%s was answered %+v %s, want %d with the id %s", m.line, r.Error, r.ID, m.code, m.id)
		}
	}
	// A response matches no request of the server's, which sends none: it
	// is dropped, as a notification is never answered. The next message is
	// the answer to ping.
	c.send(`{"jsonrpc":"2.0","id":9,"result":{}}`)
	c.send(`{"jsonrpc":"2.0","id":10,"error":{"code":-32601,"message":"no"}}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if r := c.next(5 * time.Second); string(r.ID) != "7" || r.Error != nil {
		t.Fatalf("after the responses and the notification came %+v, want the answer to ping", r)
	}
}

func TestCancelledCallsCountAgainstTheLimitUntilTheyReturn(t *testing.T) {
	// 64 calls (maxCalls) are cancelled but go on cleaning up: until they
	// return, a 65th is refused, or repeated cancellation and retries
	// would run any number of handlers at once.
	const limit = 64
	var observed atomic.Int32
	release := make(chan struct{})
	allObserved := make(chan struct{})
	c, _ := serve(t, context.Background(), echoServer(func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
		if call.Name == "echo" {
			return mcp.Result{Text: "echo"}, nil
		}
		<-ctx.Done()
		if observed.Add(1) == limit {
			close(allObserved)
		}
		<-release
		return mcp.Result{}, ctx.Err()
	}))
	for i := range limit {
		c.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"slow"}}`, i))
	}
	for i := range limit {
		c.send(fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`, i))
	}
	select {
	case <-allObserved:
	case <-time.After(10 * time.Second):
		t.Fatalf("%d of %d calls saw their cancellation", observed.Load(), limit)
	}
	c.send(`{"jsonrpc":"2.0","id":"more","method":"tools/call","params":{"name":"echo"}}`)
	if r := c.next(5 * time.Second); string(r.ID) != `"more"` || r.Error == nil || r.Error.Code != mcp.CodeInternal {
		t.Fatalf("a call beyond the limit of the cancelled ones still running was answered %+v %s", r.Error, r.Result)
	}
	// Once they have returned, a call runs again.
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for i := 0; ; i++ {
		c.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":"after-%d","method":"tools/call","params":{"name":"echo"}}`, i))
		r := c.next(5 * time.Second)
		if r.Error == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("calls are still refused after the cancelled ones returned: %+v", r.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stuckWriter is the output of a client that stopped reading: its Write
// blocks until the test ends.
type stuckWriter struct{ released chan struct{} }

func (w stuckWriter) Write(p []byte) (int, error) {
	<-w.released
	return 0, io.ErrClosedPipe
}

func TestAWriteBlockedOnTheClientHoldsUpNeitherCtxNorEOF(t *testing.T) {
	t.Run("ctx", func(t *testing.T) {
		// The answer to ping blocks the read loop itself in its write;
		// the end of ctx (SIGINT, SIGTERM) still ends Serve.
		w := stuckWriter{make(chan struct{})}
		defer close(w.released)
		inR, inW := io.Pipe()
		defer inW.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- echoServer(nil).Serve(ctx, inR, w) }()
		io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
		go io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n")
		time.Sleep(100 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Serve at the end of ctx = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not return at the end of ctx with its output blocked")
		}
	})
	t.Run("EOF", func(t *testing.T) {
		// The answer to one call blocks in its write while another call
		// still runs at EOF: after EOFGrace the other is cancelled, and
		// Serve returns, the blocked write left behind.
		w := stuckWriter{make(chan struct{})}
		defer close(w.released)
		s := echoServer(func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
			if call.Name == "slow" {
				<-ctx.Done()
				return mcp.Result{}, ctx.Err()
			}
			return mcp.Result{Text: strings.Repeat("x", 1<<20)}, nil
		})
		s.EOFGrace = 100 * time.Millisecond
		in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo"}}` + "\n"
		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), strings.NewReader(in), w) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve at EOF = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not return at EOF with its output blocked")
		}
	})
}

// --- devtools ai mcp, as a process ---

// mcpProcess is `devtools ai mcp` started as this test binary under the
// name devtools, in a temp HOME and state directory, with the fakes of
// claude and codex beside it playing their probe transcripts.
type mcpProcess struct {
	cmd    *exec.Cmd
	c      *client
	stderr *bytes.Buffer
	exited chan error
	log    string
}

// world is the machine of a process: its HOME with one Claude Code session
// about the parser in cwd, its bin with devtools and the fakes, and the
// environment.
type world struct {
	home, cwd, bin string
	env            []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{home: filepath.Join(base, "home"), cwd: filepath.Join(base, "work"), bin: filepath.Join(base, "bin")}
	for _, d := range []string{w.home, w.cwd, w.bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(w.bin, "devtools")); err != nil {
		t.Fatal(err)
	}
	aitest.Link(t, w.bin)
	abs := func(p string) string {
		a, err := filepath.Abs(p)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	state := filepath.Join(testkit.ShortTempDir(t), "ai")
	w.env = testkit.CleanEnv(w.home,
		"PATH="+w.bin+":/usr/bin:/bin",
		store.EnvState+"="+state,
		"DEVTOOLS_CONFIG="+filepath.Join(base, "config"),
		aitest.TranscriptVar(harness.Claude)+"="+abs("../harness/claude/testdata/probe.ndjson"),
		aitest.TranscriptVar(harness.Codex)+"="+abs("../harness/codex/testdata/probe.ndjson"),
		aitest.LogVar+"="+filepath.Join(base, "fake.log"),
	)
	// One Claude Code session about the parser, for conversations_search.
	dir := filepath.Join(w.home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(w.cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	session := `{"type":"user","message":{"role":"user","content":"Why does the parser test fail?"},"timestamp":"2026-12-01T09:00:00.000Z","cwd":"` + w.cwd + `","sessionId":"7f2c","gitBranch":"main"}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"The lexer drops the last token."}]},"timestamp":"2026-12-01T09:00:01.000Z","cwd":"` + w.cwd + `","sessionId":"7f2c","gitBranch":"main"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "7f2c.jsonl"), []byte(session), 0o600); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) start(t *testing.T) *mcpProcess {
	t.Helper()
	cmd := exec.Command(filepath.Join(w.bin, "devtools"), "ai", "mcp")
	cmd.Dir, cmd.Env = w.cwd, w.env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &mcpProcess{cmd: cmd, stderr: &bytes.Buffer{}, exited: make(chan error, 1)}
	cmd.Stderr = &lockedBuffer{b: p.stderr}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p.c = newClient(t, in, out)
	go func() { p.exited <- cmd.Wait() }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-p.exited
		if got := aitest.FakeLog(t, filepath.Join(filepath.Dir(w.bin), "fake.log")); got != "" {
			t.Errorf("a fake failed:\n%s", got)
		}
	})
	return p
}

type lockedBuffer struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// replayClient plays the > lines of the client's testdata file to the
// process and returns the answers by the text of their ids: each request
// is answered before the next line is sent, as the harnesses wait.
func replayClient(t *testing.T, p *mcpProcess, file string) (map[string]rpc, []string) {
	t.Helper()
	tr, err := aitest.Load(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	answers := map[string]rpc{}
	var order []string
	for _, l := range tr.Lines {
		if l.Kind != aitest.Client {
			continue
		}
		var m struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal([]byte(l.Text), &m); err != nil {
			t.Fatal(err)
		}
		p.c.send(l.Text)
		if m.ID == nil {
			continue
		}
		r := p.c.next(30 * time.Second)
		if string(r.ID) != string(m.ID) {
			t.Fatalf("the request %s was answered with the id %s", m.ID, r.ID)
		}
		answers[string(m.ID)] = r
		order = append(order, string(m.ID))
	}
	return answers, order
}

// checkConformance checks the answers of a replay: server/discover's id,
// the version initialize agreed, exactly the eight tools, and an answer to
// each call.
func checkConformance(t *testing.T, answers map[string]rpc, discover, initialize, list, harnesses, search, version string) {
	t.Helper()
	if r := answers[discover]; r.Error == nil || r.Error.Code != mcp.CodeMethodNotFound {
		t.Errorf("server/discover %s was answered %+v, want -32601", discover, r)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools map[string]any `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct{ Name string } `json:"serverInfo"`
	}
	if err := json.Unmarshal(answers[initialize].Result, &init); err != nil || init.ProtocolVersion != version ||
		init.Capabilities.Tools == nil || init.ServerInfo.Name != "devtools" {
		t.Errorf("initialize was answered %s, want protocol %s with tools", answers[initialize].Result, version)
	}
	var tools struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string `json:"type"`
				AdditionalProperties *bool  `json:"additionalProperties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(answers[list].Result, &tools); err != nil {
		t.Fatalf("tools/list: %v: %s", err, answers[list].Result)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" || tool.InputSchema.Type != "object" || tool.InputSchema.AdditionalProperties == nil || *tool.InputSchema.AdditionalProperties {
			t.Errorf("the tool %s has no description or a schema that takes any field", tool.Name)
		}
	}
	if strings.Join(names, " ") != "conversations_search conversation_read harnesses_list conversation_spawn conversation_status conversation_wait "+
		"worktrees_list worktree_diff conversation_send conversation_interrupt" {
		t.Errorf("tools/list lists %v", names)
	}

	var hl struct {
		IsError    bool `json:"isError"`
		Structured struct {
			Machine   string `json:"machine"`
			Harnesses []struct {
				Harness   string `json:"harness"`
				Available bool   `json:"available"`
				Version   string `json:"version"`
				Error     string `json:"error"`
			} `json:"harnesses"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(answers[harnesses].Result, &hl); err != nil || hl.IsError || hl.Structured.Machine == "" || len(hl.Structured.Harnesses) != 2 {
		t.Fatalf("harnesses_list was answered %+v %s", answers[harnesses].Error, answers[harnesses].Result)
	}
	for _, h := range hl.Structured.Harnesses {
		if !h.Available || h.Version == "" {
			t.Errorf("harnesses_list says %+v of the fake %s", h, h.Harness)
		}
	}

	var cs struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured struct {
			Machine       string `json:"machine"`
			Untrusted     bool   `json:"untrusted"`
			Conversations []struct {
				Ref struct{ Source, ID string } `json:"ref"`
			} `json:"conversations"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(answers[search].Result, &cs); err != nil || cs.IsError || !cs.Structured.Untrusted || cs.Structured.Machine == "" {
		t.Fatalf("conversations_search was answered %+v %s", answers[search].Error, answers[search].Result)
	}
	if len(cs.Structured.Conversations) != 1 || cs.Structured.Conversations[0].Ref.Source != "claude" || cs.Structured.Conversations[0].Ref.ID != "7f2c" {
		t.Errorf("conversations_search found %+v, want the claude session 7f2c", cs.Structured.Conversations)
	}
	if len(cs.Content) != 1 || !strings.Contains(cs.Content[0].Text, "untrusted") || !strings.Contains(cs.Content[0].Text, "```json") {
		t.Errorf("the search's text is not fenced and marked untrusted: %q", cs.Content)
	}
}

func TestTheClaudeClientOfP0IsServed(t *testing.T) {
	p := newWorld(t).start(t)
	answers, _ := replayClient(t, p, "claude-client.ndjson")
	checkConformance(t, answers, `"server-discover-probe-1"`, "0", "1", "2", "3", "2025-11-25")
	// Claude Code ends its servers with SIGINT, not EOF.
	p.cmd.Process.Signal(syscall.SIGINT)
	waitExit(t, p, "SIGINT")
}

// TestTheToolsListIsItsGolden compares the tools of devtools ai mcp, as
// tools/list gives them to Claude Code, with testdata/tools-list.golden:
// every name, description and input schema the model reads. Run
// go test ./internal/ai/mcp -update to write it anew, and read the diff.
func TestTheToolsListIsItsGolden(t *testing.T) {
	p := newWorld(t).start(t)
	answers, _ := replayClient(t, p, "claude-client.ndjson")
	var b bytes.Buffer
	if err := json.Indent(&b, answers["1"].Result, "", "  "); err != nil {
		t.Fatalf("tools/list: %v: %s", err, answers["1"].Result)
	}
	b.WriteByte('\n')
	got := b.String()
	path := filepath.Join("testdata", "tools-list.golden")
	if golden.Updating() {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/ai/mcp -update); got:\n%s", err, got)
	}
	if msg, ok := golden.Diff(string(want), got); !ok {
		t.Errorf("golden %s: %s", path, msg)
	}
}

func TestTheCodexClientOfP0IsServed(t *testing.T) {
	p := newWorld(t).start(t)
	answers, _ := replayClient(t, p, "codex-client.ndjson")
	checkConformance(t, answers, "0", "1", "2", "3", "4", "2025-06-18")
	p.c.in.Close()
	waitExit(t, p, "EOF")
	// Both calls were logged with the _meta codex added, which names its
	// thread; it is logged, not taken as an identity.
	if s := p.stderr.String(); !strings.Contains(s, "x-codex-turn-metadata") {
		t.Errorf("the calls' _meta is not in the log:\n%s", s)
	}
}

// waitExit waits for the process to exit with 0 after how.
func waitExit(t *testing.T, p *mcpProcess, how string) {
	t.Helper()
	select {
	case err := <-p.exited:
		p.exited <- err // for the cleanup
		if err != nil {
			t.Fatalf("devtools ai mcp after %s: %v\n%s", how, err, p.stderr)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("devtools ai mcp did not exit within 10 s of %s", how)
	}
}

func TestTheServerExitsOnEOFSIGINTAndSIGTERM(t *testing.T) {
	w := newWorld(t)
	for _, how := range []string{"EOF", "SIGINT", "SIGTERM"} {
		p := w.start(t)
		// Once ping is answered, the server reads its input and has its
		// signals registered.
		p.c.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		if r := p.c.next(30 * time.Second); string(r.ID) != "1" {
			t.Fatalf("ping was answered %+v", r)
		}
		switch how {
		case "EOF":
			p.c.in.Close()
		case "SIGINT":
			p.cmd.Process.Signal(syscall.SIGINT)
		case "SIGTERM":
			p.cmd.Process.Signal(syscall.SIGTERM)
		}
		waitExit(t, p, how)
	}
}

func TestTheServerExitsOnASignalWhileTheClientDoesNotRead(t *testing.T) {
	// A client that stopped reading its output: the answers fill the pipe
	// and the server's write blocks. SIGINT and SIGTERM still end it.
	w := newWorld(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		cmd := exec.Command(filepath.Join(w.bin, "devtools"), "ai", "mcp")
		cmd.Dir, cmd.Env = w.cwd, w.env
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe() // never read
		if err != nil {
			t.Fatal(err)
		}
		stderr := &bytes.Buffer{}
		cmd.Stderr = &lockedBuffer{b: stderr}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		// 20000 pings: about 800 KB of answers, far beyond a pipe's buffer,
		// so the flood cannot end while the server's output is unread.
		flooded := make(chan struct{})
		go func() {
			defer close(flooded)
			for i := range 20000 {
				if _, err := fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", i); err != nil {
					return
				}
			}
		}()
		time.Sleep(time.Second)
		select {
		case <-flooded:
			t.Fatal("the flood of pings ended: the server's output did not block")
		default:
		}
		cmd.Process.Signal(sig)
		select {
		case err := <-exited:
			if err != nil {
				t.Fatalf("devtools ai mcp after %v with its output blocked: %v\n%s", sig, err, stderr)
			}
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-exited
			t.Fatalf("devtools ai mcp did not exit within 10 s of %v with its output blocked", sig)
		}
		in.Close()
		out.Close()
		<-flooded
	}
}
