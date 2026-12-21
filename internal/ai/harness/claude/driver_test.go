package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

func TestTheArgvPassesBypassPermissionsExplicitly(t *testing.T) {
	got := Argv("claude", harness.Options{Cwd: "/w"}, Paths{})
	want := []string{
		"claude", "-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--permission-prompt-tool", "stdio",
		"--permission-mode", "bypassPermissions",
		"--replay-user-messages",
		"--chrome",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}
	// The mode is passed as a flag and its value, whatever the options say.
	for _, o := range []harness.Options{{}, {Model: "haiku"}, {Resume: "s"}, {Effort: "high", Fork: true}} {
		argv := Argv("claude", o, Paths{})
		i := slices.Index(argv, "--permission-mode")
		if i < 0 || i+1 >= len(argv) || argv[i+1] != "bypassPermissions" {
			t.Fatalf("argv of %+v lacks --permission-mode bypassPermissions: %q", o, argv)
		}
	}
}

func TestResumeAddsTheSessionToTheArgv(t *testing.T) {
	argv := Argv("/bin/claude", harness.Options{Resume: "00000000-0000-4000-8000-000000000004", Model: "haiku"}, Paths{})
	tail := argv[len(argv)-4:]
	if want := []string{"--resume", "00000000-0000-4000-8000-000000000004", "--model", "haiku"}; !slices.Equal(tail, want) {
		t.Fatalf("argv ends in %q, want %q", tail, want)
	}
	if argv[0] != "/bin/claude" {
		t.Fatalf("argv[0] = %q", argv[0])
	}
	if slices.Contains(Argv("claude", harness.Options{}, Paths{}), "--resume") {
		t.Fatal("a new session is started with --resume")
	}
}

// TestAForkedClaudeSessionResumesWithForkSessionAndReportsItsNewID plays
// testdata/fork.ndjson, a fork recorded with claude 2.1.336: the driver
// runs --fork-session right after --resume and its id, and the new id
// comes in system/init's session_id, never the old one.
func TestAForkedClaudeSessionResumesWithForkSessionAndReportsItsNewID(t *testing.T) {
	const old, forked = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000004"
	tr, err := aitest.Load(filepath.Join("testdata", "fork.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	o := harness.Options{Cwd: tr.Cwd, Resume: old, Fork: true, Model: "haiku", StrictMCP: true}
	i := slices.Index(tr.Argv, "--resume")
	if i < 0 || i+2 >= len(tr.Argv) || tr.Argv[i+1] != old || tr.Argv[i+2] != "--fork-session" {
		t.Fatalf("the recording's argv %q has no --fork-session right after --resume %s", tr.Argv, old)
	}
	r := aitest.NewReplay(t, tr)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hs, err := testDriver().Start(ctx, r, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Last().Argv(); !slices.Equal(got, tr.Argv) {
		t.Fatalf("the driver ran\n %q\nnot\n %q", got, tr.Argv)
	}
	if id := hs.Info().ID; id != "" {
		t.Fatalf("before system/init the fork reports the id %q", id)
	}
	if _, ok := hs.(harness.Reviewer); ok {
		t.Fatal("a claude session claims to review; claude has no review/start")
	}
	// The message is the transcript's second client line, after the
	// initialize Start wrote.
	ref, err := hs.Send(ctx, harness.Input{Text: userText(t, nextClient(tr, firstClient(tr)).Text)})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for ev := range hs.Events() {
		if ev.Session != nil {
			ids = append(ids, ev.Session.ID)
		}
		if ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded {
			if ev.Turn.Ref != ref || ev.Turn.Status != harness.TurnOK {
				t.Fatalf("the turn ended as %+v", ev.Turn)
			}
			break
		}
	}
	// The first Session event, from initialize, has no id; system/init
	// gives the fork's.
	if !slices.Equal(ids, []string{"", forked}) {
		t.Fatalf("the Session events carry the ids %q", ids)
	}
	if id := hs.Info().ID; id != forked {
		t.Fatalf("the fork reports the id %q, not %q", id, forked)
	}
	hs.Close()

	if _, err := testDriver().Start(ctx, aitest.NewReplay(t), harness.Options{Cwd: "/w", Fork: true}); !errors.Is(err, harness.ErrForkWithoutResume) {
		t.Fatalf("a fork of nothing: %v", err)
	}
	if slices.Contains(Argv("claude", harness.Options{Fork: true}, Paths{}), "--fork-session") {
		t.Fatal("--fork-session without --resume")
	}
}

func TestProbeReadsVersionModelsAndPidFromInitialize(t *testing.T) {
	tr, err := aitest.Load("testdata/probe.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	r := aitest.NewReplay(t, tr, tr)
	d := testDriver()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := d.Probe(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "2.1.336" || !info.LoggedIn || info.Provisional {
		t.Fatalf("Probe = %+v", info)
	}
	i := slices.IndexFunc(info.Models, func(m harness.Model) bool { return m.ID == "haiku" })
	if i < 0 || !slices.Equal(info.Models[i].Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("the models of the probe: %+v", info.Models)
	}
	if argv := r.Last().Argv(); !slices.Contains(argv, "bypassPermissions") || slices.Contains(argv, "--resume") {
		t.Fatalf("the probe ran %q", argv)
	}

	// A session takes the same answer for its info: the pid is claude's
	// own, from initialize.
	s, err := d.Start(ctx, r, harness.Options{Cwd: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := s.Info()
	if got.Version != "2.1.336" || got.Pid != 4000 || got.Harness != harness.Claude || got.Cwd != "/w" {
		t.Fatalf("Info = %+v", got)
	}
	if !slices.ContainsFunc(got.Commands, func(c harness.Command) bool { return c.Name == "compact" && c.Args != "" }) {
		t.Fatalf("the commands of the session: %+v", got.Commands)
	}
}

// versionTranscript is a claude that answers initialize with a version.
func versionTranscript(t *testing.T, version string) *aitest.Transcript {
	t.Helper()
	text := strings.Join([]string{
		`> {"type":"control_request","request_id":"req_0001","request":{"subtype":"initialize"}}`,
		fmt.Sprintf(`< {"type":"control_response","response":{"subtype":"success","request_id":"req_0001","response":{"commands":[],"models":[],"pid":4000,"claude_code_version":%q}}}`, version),
		`# {"eof":true}`,
		`# {"exit":0}`,
	}, "\n")
	tr, err := aitest.Parse(version+".ndjson", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestProbeRefusesAVersionBelowTheMinimumAndMarksANewerOneProvisional(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := testDriver()

	old := versionTranscript(t, "2.1.335")
	_, err := d.Probe(ctx, aitest.NewReplay(t, old))
	var verr *harness.VersionError
	if !errors.As(err, &verr) || verr.Got.String() != "2.1.335" || verr.Min.String() != MinVersion {
		t.Fatalf("Probe of 2.1.335 = %v, want a VersionError", err)
	}
	// Start refuses it too, and ends the harness.
	r := aitest.NewReplay(t, old)
	if _, err := d.Start(ctx, r, harness.Options{}); !errors.As(err, &verr) {
		t.Fatalf("Start of 2.1.335 = %v, want a VersionError", err)
	}

	info, err := d.Probe(ctx, aitest.NewReplay(t, versionTranscript(t, "2.2.0")))
	if err != nil || !info.Provisional || info.Version != "2.2.0" {
		t.Fatalf("Probe of 2.2.0 = %+v, %v; want it provisional", info, err)
	}
	if info, err := d.Probe(ctx, aitest.NewReplay(t, versionTranscript(t, TestedVersion))); err != nil || info.Provisional {
		t.Fatalf("Probe of the tested version = %+v, %v", info, err)
	}

	// A session of a newer claude says so in a notice.
	s, err := d.Start(ctx, aitest.NewReplay(t, versionTranscript(t, "2.2.0")), harness.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	evs := aitest.Collect(t, s.Events(), 5*time.Second)
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool {
		return ev.Notice != nil && ev.Notice.Code == harness.NoticeProvisional && ev.Notice.Text == "2.2.0"
	}) {
		t.Fatalf("no provisional notice in %s", eventsText(evs))
	}
}

// devtoolsServer is the devtools MCP server as the host injects it, with a
// credential that must reach the server only.
func devtoolsServer(timeout time.Duration) harness.MCPServer {
	return harness.MCPServer{
		Name: "devtools", Command: "/bin/devtools", Args: []string{"ai", "mcp"},
		Env: map[string]string{"DEVTOOLS_AI_CRED": "c2VjcmV0LWNyZWRlbnRpYWw"}, ToolTimeout: timeout,
	}
}

// flagValue returns the value after flag in argv, and whether it is there.
func flagValue(argv []string, flag string) (string, bool) {
	i := slices.Index(argv, flag)
	if i < 0 || i+1 >= len(argv) {
		return "", false
	}
	return argv[i+1], true
}

func TestArgvPassesTheInstructionsAndTheMCPConfigAsFilesNeverInline(t *testing.T) {
	files := &memFiles{}
	o := harness.Options{
		Cwd:          "/w",
		Instructions: "Use the devtools tools to read other panes.",
		Preamble:     []harness.Item{{Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "My cat is called Tofu."}},
		From:         harness.Codex,
		MCP:          []harness.MCPServer{devtoolsServer(15 * time.Minute)},
		Files:        files,
	}
	s := startWireWith(t, testDriver(), o)
	defer s.end()
	prompt, ok := flagValue(s.argv, "--append-system-prompt-file")
	if !ok || prompt != "/state/ai/mcp/"+harness.FileInstructions {
		t.Fatalf("argv %q: no --append-system-prompt-file of the instructions file", s.argv)
	}
	config, ok := flagValue(s.argv, "--mcp-config")
	if !ok || config != "/state/ai/mcp/"+harness.FileMCPConfig {
		t.Fatalf("argv %q: no --mcp-config of the config file", s.argv)
	}
	if slices.Contains(s.argv, "--strict-mcp-config") {
		t.Errorf("a session the user started keeps out the user's MCP servers: %q", s.argv)
	}
	for _, a := range s.argv {
		if strings.ContainsAny(a, "{}") || strings.Contains(a, "c2VjcmV0") || strings.Contains(a, "Tofu") || strings.Contains(a, "devtools tools") {
			t.Errorf("argv carries JSON, the credential or the instructions inline: %q", a)
		}
	}
	text, _ := files.file(prompt)
	want := "Use the devtools tools to read other panes.\n\n" + harness.RenderPreamble(o.Preamble, harness.Codex, 0)
	if string(text) != want {
		t.Errorf("the instructions file holds\n%s\nwant\n%s", text, want)
	}
	for _, kv := range s.env {
		if strings.Contains(kv, "c2VjcmV0") {
			t.Errorf("claude's environment carries the credential: %q", kv)
		}
	}

	// A resume passes the MCP config again but no instructions, which
	// claude would ignore; a spawned conversation keeps the user's servers
	// out.
	files = &memFiles{}
	o.Resume, o.Files, o.StrictMCP = "00000000-0000-4000-8000-000000000004", files, true
	r := startWireWith(t, testDriver(), o)
	defer r.end()
	if _, ok := flagValue(r.argv, "--append-system-prompt-file"); ok {
		t.Errorf("a resume passes instructions: %q", r.argv)
	}
	if _, ok := files.file("/state/ai/mcp/" + harness.FileInstructions); ok {
		t.Error("a resume writes an instructions file")
	}
	if c, ok := flagValue(r.argv, "--mcp-config"); !ok || c != "/state/ai/mcp/"+harness.FileMCPConfig || !slices.Contains(r.argv, "--strict-mcp-config") {
		t.Errorf("a resume does not pass the MCP config again, strictly: %q", r.argv)
	}

	// Without Files, or when a file cannot be written, nothing starts.
	spawned := false
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
		spawned = true
		return nil, errors.New("not reached")
	})
	for _, c := range []struct {
		name string
		o    harness.Options
	}{
		{"instructions without files", harness.Options{Instructions: "x"}},
		{"a preamble without files", harness.Options{Preamble: o.Preamble}},
		{"MCP without files", harness.Options{MCP: o.MCP, Resume: "s"}},
		{"a file that cannot be written", harness.Options{MCP: o.MCP, Files: &memFiles{err: errors.New("disk full")}}},
		{"a server without a command", harness.Options{MCP: []harness.MCPServer{{Name: "devtools"}}, Files: &memFiles{}}},
	} {
		if _, err := testDriver().Start(context.Background(), sp, c.o); err == nil || spawned {
			t.Errorf("%s: Start = %v, spawned %v; want an error before claude starts", c.name, err, spawned)
		}
	}
	// A session with none of them needs no files.
	if argv := Argv("claude", harness.Options{}, Paths{}); slices.Contains(argv, "--mcp-config") || slices.Contains(argv, "--append-system-prompt-file") {
		t.Errorf("a plain session's argv: %q", argv)
	}
}

func TestTheMCPConfigFileGivesTheServerItsEnvironment(t *testing.T) {
	files := &memFiles{}
	servers := []harness.MCPServer{devtoolsServer(0), {Name: "plain", Command: "srv"}}
	s := startWireWith(t, testDriver(), harness.Options{Cwd: "/w", MCP: servers, Files: files})
	defer s.end()
	path, _ := flagValue(s.argv, "--mcp-config")
	raw, ok := files.file(path)
	if !ok {
		t.Fatalf("no config file at %q", path)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("the config file is not JSON: %v\n%s", err, raw)
	}
	d := cfg.MCPServers["devtools"]
	if len(cfg.MCPServers) != 2 || d.Type != "stdio" || d.Command != "/bin/devtools" || !slices.Equal(d.Args, []string{"ai", "mcp"}) ||
		d.Env["DEVTOOLS_AI_CRED"] != "c2VjcmV0LWNyZWRlbnRpYWw" {
		t.Fatalf("the config file:\n%s", raw)
	}
	if p := cfg.MCPServers["plain"]; p.Type != "stdio" || p.Command != "srv" || p.Args == nil || p.Env == nil {
		t.Errorf("a server without args or env: %+v in\n%s", p, raw)
	}
	if _, err := MCPConfig([]harness.MCPServer{{Name: "a", Command: "x"}, {Name: "a", Command: "y"}}); err == nil {
		t.Error("two servers of one name make a config")
	}
}

func TestMCPToolTimeoutIsSetInClaudesEnvironmentInMilliseconds(t *testing.T) {
	d := testDriver()
	d.Env = []string{"HOME=/h", "MCP_TOOL_TIMEOUT=5", "PATH=/bin"}
	servers := []harness.MCPServer{devtoolsServer(20 * time.Second), {Name: "slow", Command: "srv", ToolTimeout: 15 * time.Minute}}
	s := startWireWith(t, d, harness.Options{Cwd: "/w", MCP: servers, Files: &memFiles{}})
	defer s.end()
	want := []string{"HOME=/h", "PATH=/bin", "CLAUDE_CODE_ENABLE_TODO_TOOLS=true", "MCP_TOOL_TIMEOUT=900000"}
	if !slices.Equal(s.env, want) {
		t.Fatalf("claude's environment is %q, want %q", s.env, want)
	}
	if d.Env[1] != "MCP_TOOL_TIMEOUT=5" || len(d.Env) != 3 {
		t.Error("the driver's own environment was changed")
	}

	// Without a timeout the environment is the driver's, the todo tools
	// aside.
	s = startWireWith(t, d, harness.Options{Cwd: "/w", MCP: []harness.MCPServer{devtoolsServer(0)}, Files: &memFiles{}})
	defer s.end()
	if want := append(slices.Clone(d.Env), "CLAUDE_CODE_ENABLE_TODO_TOOLS=true"); !slices.Equal(s.env, want) {
		t.Errorf("without a timeout claude's environment is %q, want %q", s.env, want)
	}
	if got := Env(nil, servers[:1]); !slices.Equal(got, []string{"CLAUDE_CODE_ENABLE_TODO_TOOLS=true", "MCP_TOOL_TIMEOUT=20000"}) {
		t.Errorf("Env = %q", got)
	}
}

// Claude 2.1.336 offers neither TodoWrite nor the task tools to a current
// model (haiku 5.5) unless CLAUDE_CODE_ENABLE_TODO_TOOLS is true, so a
// session started without it never shows a plan item. Recorded live
// without it, system/init listed neither and the model said the tools were
// unavailable; todo-write.ndjson and task-tools.ndjson were recorded with
// it.
func TestClaudeIsStartedWithTheTodoToolsOnUnlessTheEnvironmentSaysOtherwise(t *testing.T) {
	// A nil Env is this process's environment, with the variable added.
	t.Setenv("CLAUDE_CODE_ENABLE_TODO_TOOLS", "")
	os.Unsetenv("CLAUDE_CODE_ENABLE_TODO_TOOLS")
	s := startWireWith(t, testDriver(), harness.Options{Cwd: "/w"})
	defer s.end()
	if len(s.env) < 2 || !slices.Contains(s.env, "CLAUDE_CODE_ENABLE_TODO_TOOLS=true") || !slices.Contains(s.env, "PATH="+os.Getenv("PATH")) {
		t.Fatalf("a session without servers starts claude with %d variables, no todo tools or not this process's: %q", len(s.env), s.env)
	}

	// A value the user set is kept, false included.
	d := testDriver()
	d.Env = []string{"PATH=/bin", "CLAUDE_CODE_ENABLE_TODO_TOOLS=false"}
	s = startWireWith(t, d, harness.Options{Cwd: "/w"})
	defer s.end()
	if !slices.Equal(s.env, d.Env) {
		t.Errorf("claude's environment is %q, want the user's %q", s.env, d.Env)
	}
	if got := Env([]string{"CLAUDE_CODE_ENABLE_TODO_TOOLS=1"}, nil); !slices.Equal(got, []string{"CLAUDE_CODE_ENABLE_TODO_TOOLS=1"}) {
		t.Errorf("Env = %q", got)
	}
}

// firstClient returns the number of the first client line of tr.
func firstClient(tr *aitest.Transcript) int {
	for _, l := range tr.Lines {
		if l.Kind == aitest.Client {
			return l.N
		}
	}
	return 0
}

func TestAClaudeAILoginWithoutAKeySourceCountsAsLoggedIn(t *testing.T) {
	for _, c := range []struct {
		account string
		want    bool
	}{
		// the proxy's key, as P0 recorded it
		{`{"tokenSource":"apiKeyHelper","apiKeySource":"apiKeyHelper","apiProvider":"firstParty"}`, true},
		// a claude.ai login, as Claude Code 2.1.348 answers (values made up)
		{`{"email":"user@example.com","organization":"Org","subscriptionType":"Claude Max","apiProvider":"firstParty"}`, true},
		{`{"subscriptionType":"Claude Pro"}`, true},
		{`{"tokenSource":"none","apiKeySource":"none","apiProvider":"firstParty"}`, false},
		{`{"apiProvider":"firstParty"}`, false},
		{`null`, false},
	} {
		var r initResponse
		if err := json.Unmarshal([]byte(`{"account":`+c.account+`}`), &r); err != nil {
			t.Fatal(err)
		}
		if got := r.loggedIn(); got != c.want {
			t.Errorf("loggedIn with the account %s = %v, want %v", c.account, got, c.want)
		}
	}
}
