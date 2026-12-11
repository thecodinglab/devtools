package aitest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/mcp"
	"devtools/internal/testkit"
)

// stubMCP is the helper that stands for `devtools ai mcp` in the tests of
// the mcp directive: the real MCP server of internal/ai/mcp, so that the
// fake is held to the protocol the harnesses speak, with three tools.
// spawn answers a ref and a turn, echo answers its arguments, fail fails.
// Every call, and how the server ended (on SIGINT or at the end of its
// input), is appended to the file stubLogVar names, a line each.
const (
	stubMCP    = "aitest-mcp-stub"
	stubLogVar = "AITEST_STUB_LOG"
)

// deafMCP is the helper that stands for a server that stops reading: it
// answers the handshake and tools/list as claude expects, listing the tool
// echo, writes its pid to the file stubLogVar names, and then reads nothing
// more, so that a request larger than the pipe's buffer blocks its writer.
// It never exits by itself; SIGINT ends it.
const deafMCP = "aitest-mcp-deaf"

func init() {
	testkit.RegisterHelper(stubMCP, runStubMCP)
	testkit.RegisterHelper(deafMCP, runDeafMCP)
}

func runDeafMCP(args []string) int {
	lr := harness.NewLineReader(os.Stdin, harness.MaxLine)
	for {
		raw, err := lr.Next()
		if err != nil {
			return 1
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(raw, &req) != nil {
			return 1
		}
		var reply string
		switch req.Method {
		case "server/discover":
			reply = `{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32601,"message":"no"}}`
		case "initialize":
			reply = `{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"deaf","version":"1"}}}`
		case "tools/list":
			reply = `{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}}`
		default:
			continue
		}
		fmt.Println(reply)
		if req.Method == "tools/list" {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			os.WriteFile(os.Getenv(stubLogVar), []byte(strconv.Itoa(os.Getpid())), 0o600)
			<-ctx.Done()
			return 0
		}
	}
}

func runStubMCP(args []string) int {
	logf := func(format string, a ...any) {
		f, err := os.OpenFile(os.Getenv(stubLogVar), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, format+"\n", a...)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	schema := json.RawMessage(`{"type":"object"}`)
	s := &mcp.Server{
		Name: "stub", Version: "1",
		Tools: []mcp.Tool{
			{Name: "spawn", Description: "spawn", InputSchema: schema},
			{Name: "echo", Description: "echo", InputSchema: schema},
			{Name: "fail", Description: "fail", InputSchema: schema},
		},
		Handle: func(ctx context.Context, c mcp.Call) (mcp.Result, error) {
			logf("call %s %s", c.Name, c.Arguments)
			switch c.Name {
			case "spawn":
				return mcp.Result{Text: "spawned", Structured: json.RawMessage(
					`{"ref":{"source":"devtools","id":"c-1"},"turn":"t-1","depth":1,"machine":"m"}`)}, nil
			case "echo":
				return mcp.Result{Text: "echoed", Structured: map[string]json.RawMessage{"arguments": c.Arguments}}, nil
			}
			return mcp.Result{}, errors.New("the stub fails")
		},
	}
	s.Serve(ctx, os.Stdin, os.Stdout)
	if ctx.Err() != nil {
		logf("end sigint")
	} else {
		logf("end eof")
	}
	return 0
}

// stubConfig writes a --mcp-config file whose devtools server is the stub,
// logging to log, and returns its path.
func stubConfig(t *testing.T, log string) string {
	t.Helper()
	return helperConfig(t, stubMCP, log)
}

// helperConfig writes a --mcp-config file whose devtools server is the
// helper of that name, logging to log, and returns its path.
func helperConfig(t *testing.T, helper, log string) string {
	t.Helper()
	argv, env := testkit.HelperCommand(helper)
	envMap := map[string]string{stubLogVar: log}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	cfg, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"devtools": map[string]any{"type": "stdio", "command": argv[0], "args": argv[1:], "env": envMap},
	}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// readStubLog returns the stub's log.
func readStubLog(t *testing.T, path string) string {
	t.Helper()
	b, err := readBounded(path, maxFakeLog)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func TestTheMcpDirectiveCallsTheToolThroughTheInjectedServerAndBindsItsResult(t *testing.T) {
	stubLog := filepath.Join(t.TempDir(), "stub.log")
	cfg := stubConfig(t, stubLog)
	const tr = `> {"type":"user","message":"go"}
# {"mcp":{"tool":"spawn","arguments":{"harness":"codex","prompt":"Answer."}},"as":"spawn","expect":{"ref":{"source":"devtools"},"depth":1}}
# {"mcp":{"tool":"echo","arguments":{"refs":["$spawn.ref"],"turn":"$spawn.turn","whole":"$spawn","n":7}},"as":"wait","expect":{"arguments":{"refs":[{"id":"c-1"}],"turn":"t-1"}}}
# {"mcp":{"tool":"echo","arguments":{"id":"$wait.arguments.refs.0.id"}},"expect":{"arguments":{"id":"c-1"}}}
< {"type":"result","result":"done"}
# {"eof":true}
# {"exit":0}
`
	f := startFakeArgs(t, harness.Claude, tr, []string{"claude", "-p", "--mcp-config", cfg, "--strict-mcp-config"})
	f.write(t, `{"type":"user","message":"go"}`)
	if got := f.line(t); got != `{"type":"result","result":"done"}` {
		t.Fatalf("the fake wrote %s", got)
	}
	f.p.CloseWrite()
	if code := f.exit(t); code != 0 {
		t.Fatalf("exit code %d, log %q", code, FakeLog(t, f.log))
	}
	if l := FakeLog(t, f.log); l != "" {
		t.Fatalf("the fake logged %q", l)
	}
	calls := strings.Split(strings.TrimSpace(readStubLog(t, stubLog)), "\n")
	want := []string{
		`call spawn {"harness":"codex","prompt":"Answer."}`,
		`call echo {"n":7,"refs":[{"id":"c-1","source":"devtools"}],"turn":"t-1","whole":{"depth":1,"machine":"m","ref":{"id":"c-1","source":"devtools"},"turn":"t-1"}}`,
		`call echo {"id":"c-1"}`,
		// claude ends its servers with SIGINT, not with the end of their
		// input.
		`end sigint`,
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the stub saw\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestAnMcpResultThatDoesNotMatchExpectIsLoggedAsAFakeFailure(t *testing.T) {
	for _, c := range []struct {
		name, directive, want string
		argv                  []string
		started               bool // the server was started, and must be ended
	}{
		{"a result that does not match", `{"mcp":{"tool":"spawn"},"expect":{"depth":2}}`,
			`t.ndjson:1: the result of spawn does not match expect: $.depth: want 2, got 1`, nil, true},
		{"a tool that fails", `{"mcp":{"tool":"fail"}}`, `t.ndjson:1: the tool fail failed: the stub fails`, nil, true},
		{"a tool the server does not list", `{"mcp":{"tool":"conversation_read"}}`,
			`tools/list does not list conversation_read`, nil, true},
		{"a result no call bound", `{"mcp":{"tool":"echo","arguments":{"ref":"$spawn.ref"}}}`,
			`$spawn.ref: no call before it is bound as "spawn"`, nil, false},
		{"no --mcp-config", `{"mcp":{"tool":"spawn"}}`, `no --mcp-config on the argv`, []string{"claude", "-p"}, false},
		{"a refusal that does not come", `{"mcp":{"tool":"spawn"},"error":"the stub fails"}`,
			`t.ndjson:1: the tool spawn was not refused, which the directive expects ("the stub fails")`, nil, true},
		{"a refusal that says something else", `{"mcp":{"tool":"fail"},"error":"not one of them"}`,
			`t.ndjson:1: the refusal of fail does not say "not one of them": the stub fails`, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubLog := filepath.Join(t.TempDir(), "stub.log")
			argv := c.argv
			if argv == nil {
				argv = []string{"claude", "-p", "--mcp-config", stubConfig(t, stubLog)}
			}
			f := startFakeArgs(t, harness.Claude, "# "+c.directive+"\n< {\"type\":\"result\"}\n", argv)
			if code := f.exit(t); code != FakeFailed {
				t.Fatalf("exit code %d, want %d", code, FakeFailed)
			}
			l := FakeLog(t, f.log)
			if !strings.HasPrefix(l, "fake-claude: ") || !strings.Contains(l, c.want) || strings.Count(l, "\n") != 1 {
				t.Fatalf("the log holds %q, want one line with %q", l, c.want)
			}
			if c.started && !strings.HasSuffix(readStubLog(t, stubLog), "end sigint\n") {
				t.Fatalf("the stub was not ended with SIGINT: %q", readStubLog(t, stubLog))
			}
		})
	}
}

func TestARefusedCallBoundResultsInExpectAndInClientLinesPlayThrough(t *testing.T) {
	stubLog := filepath.Join(t.TempDir(), "stub.log")
	cfg := stubConfig(t, stubLog)
	// The refusal is expected, the expect of the echo names the spawn's
	// ref by its binding, and the client's next message is expected to
	// name the spawned id and the whole ref inside its text.
	const tr = `> {"type":"user","message":"go"}
# {"mcp":{"tool":"spawn"},"as":"spawn"}
# {"mcp":{"tool":"fail"},"error":"the stub fails"}
# {"mcp":{"tool":"echo","arguments":{"ref":"$spawn.ref"}},"expect":{"arguments":{"ref":"$spawn.ref"}}}
< {"type":"result","result":"done"}
> {"type":"user","message":"${spawn.ref.id} ended its turn ${spawn.turn} of ${spawn.ref}; ${nobody.id} stays"}
< {"type":"result","result":"noted ${spawn.ref.id}"}
# {"eof":true}
# {"exit":0}
`
	f := startFakeArgs(t, harness.Claude, tr, []string{"claude", "-p", "--mcp-config", cfg})
	f.write(t, `{"type":"user","message":"go"}`)
	if got := f.line(t); got != `{"type":"result","result":"done"}` {
		t.Fatalf("the fake wrote %s; log %q", got, FakeLog(t, f.log))
	}
	f.write(t, `{"type":"user","message":"c-1 ended its turn t-1 of {\"id\":\"c-1\",\"source\":\"devtools\"}; ${nobody.id} stays"}`)
	if got := f.line(t); got != `{"result":"noted c-1","type":"result"}` {
		t.Fatalf("the fake wrote %s; log %q", got, FakeLog(t, f.log))
	}
	f.p.CloseWrite()
	if code := f.exit(t); code != 0 {
		t.Fatalf("exit code %d, log %q", code, FakeLog(t, f.log))
	}
	if l := FakeLog(t, f.log); l != "" {
		t.Fatalf("the fake logged %q", l)
	}
}

func TestAClientLineThatDoesNotNameTheBoundIdFailsTheFake(t *testing.T) {
	stubLog := filepath.Join(t.TempDir(), "stub.log")
	const tr = `# {"mcp":{"tool":"spawn"},"as":"spawn"}
> {"type":"user","message":"about ${spawn.ref.id}"}
# {"eof":true}
`
	f := startFakeArgs(t, harness.Claude, tr, []string{"claude", "-p", "--mcp-config", stubConfig(t, stubLog)})
	f.write(t, `{"type":"user","message":"about c-2"}`)
	if code := f.exit(t); code != FakeFailed {
		t.Fatalf("exit code %d, want %d", code, FakeFailed)
	}
	if l := FakeLog(t, f.log); !strings.Contains(l, `want {"message":"about c-1","type":"user"}`) {
		t.Fatalf("the log holds %q, want the line with the bound id in it", l)
	}
}

func TestInterpolateReplacesReferencesInsideStringsOnly(t *testing.T) {
	bound := map[string]json.RawMessage{"a": json.RawMessage(`{"id":"c-<1>","n":2,"list":[true]}`)}
	got, err := interpolate(`{"k":"${a.id}/${a.n}/${a.list}/${a.list.0}","${a.id}":1,"m":["${a.missing} ${b} $a.id"],"x":1.50}`, bound)
	if err != nil {
		t.Fatal(err)
	}
	var v, w any
	want := `{"k":"c-<1>/2/[true]/true","${a.id}":1,"m":["${a.missing} ${b} $a.id"],"x":1.50}`
	if json.Unmarshal([]byte(got), &v) != nil || json.Unmarshal([]byte(want), &w) != nil || fmt.Sprint(v) != fmt.Sprint(w) {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got, err := interpolate(`{"k":"${a.id}"}`, nil); err != nil || got != `{"k":"${a.id}"}` {
		t.Fatalf("with nothing bound: %s %v", got, err)
	}
}

func TestSubstituteReplacesWholeValuesAtTheirPath(t *testing.T) {
	bound := map[string]json.RawMessage{"a": json.RawMessage(`{"list":[{"x":1.50},"s"],"n":null}`)}
	got, err := substitute(json.RawMessage(`{"k":["$a.list.0.x","$a.list.1","$a.n","$a",{"in":"$a.list"}],"plain":"$ not a ref","x":"a$a"}`), bound)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"k":[1.50,"s",null,{"list":[{"x":1.50},"s"],"n":null},{"in":[{"x":1.50},"s"]}],"plain":"$ not a ref","x":"a$a"}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	for _, bad := range []string{`{"k":"$a.list.2"}`, `{"k":"$a.missing"}`, `{"k":"$a.n.deeper"}`, `{"k":"$b"}`} {
		if _, err := substitute(json.RawMessage(bad), bound); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

func TestMatchSubsetAllowsKeysTheExpectationLeavesOut(t *testing.T) {
	got := []byte(`{"conversations":[{"status":"idle","final_message":"Two.","usage":{"in":3}}],"machine":"m"}`)
	if err := NewBinder().MatchSubset([]byte(`{"conversations":[{"final_message":"Two."}]}`), got); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ want, err string }{
		{`{"conversations":[{"final_message":"One."}]}`, `$.conversations[0].final_message: want "One.", got "Two."`},
		{`{"conversations":[]}`, `$.conversations: want 0 elements, got 1`},
		{`{"timed_out":false}`, `$: the key "timed_out" is missing`},
	} {
		if err := NewBinder().MatchSubset([]byte(c.want), got); err == nil || err.Error() != c.err {
			t.Errorf("%s: %v, want %s", c.want, err, c.err)
		}
	}
}

func TestAToolCallToAServerThatStopsReadingFailsWithinTheToolTimeoutAndEndsTheServer(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "deaf.pid")
	cfg := helperConfig(t, deafMCP, pidFile)
	// Arguments of 4 MiB, more than any pipe buffer holds, so that the
	// request's write blocks on a server that reads nothing.
	big := strings.Repeat("x", 4<<20)
	tr := `# {"mcp":{"tool":"echo","arguments":{"blob":"` + big + `"}}}` + "\n< {\"type\":\"result\"}\n"
	f := startFakeEnv(t, harness.Claude, tr, []string{"claude", "-p", "--mcp-config", cfg}, []string{mcpTimeoutVar + "=500"})
	if code := f.exit(t); code != FakeFailed {
		t.Fatalf("exit code %d, want %d", code, FakeFailed)
	}
	if l := FakeLog(t, f.log); !strings.Contains(l, "tools/call") || !strings.Contains(l, "500ms") {
		t.Fatalf("the log holds %q, want the call's timeout", l)
	}
	raw, err := readBounded(pidFile, 64)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the server %d still runs after the fake ended (%v)", pid, err)
	}
}
