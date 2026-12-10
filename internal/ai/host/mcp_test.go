package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// spawned is what a harness session's process was started with, as the
// recorder saw it when the process had just started: its argv and its
// environment, the --mcp-config file it names (path, modes, content), and
// the host's run file at that moment.
type spawned struct {
	name       harness.Name
	argv, env  []string
	config     string
	configData []byte
	configMode os.FileMode
	dirMode    os.FileMode
	runFile    []byte
}

// recorder wraps the real drivers so that it sees what they hand the
// spawner of the host.
type recorder struct {
	dir store.Dir

	mu     sync.Mutex
	starts []spawned
}

// drivers are the real drivers of both harnesses, recording.
func (r *recorder) drivers() map[harness.Name]func([]string) harness.Driver {
	return map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func(env []string) harness.Driver {
			d := claude.New()
			d.Env = env
			return &recordingDriver{Driver: d, r: r}
		},
		harness.Codex: func(env []string) harness.Driver {
			d := codex.New()
			d.Env = env
			return &recordingDriver{Driver: d, r: r}
		},
	}
}

// all returns what was recorded so far.
func (r *recorder) all() []spawned {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.starts)
}

// only returns the one start recorded, failing the test on another count.
func (r *recorder) only(t *testing.T) spawned {
	t.Helper()
	all := r.all()
	if len(all) != 1 {
		t.Fatalf("%d harness processes were started, want 1", len(all))
	}
	return all[0]
}

type recordingDriver struct {
	harness.Driver
	r *recorder
}

func (d *recordingDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	return d.Driver.Start(ctx, &recordingSpawner{sp: sp, d: d}, o)
}

type recordingSpawner struct {
	sp harness.Spawner
	d  *recordingDriver
}

func (s *recordingSpawner) Start(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
	p, err := s.sp.Start(ctx, argv, env, dir)
	if err != nil {
		return p, err
	}
	rec := spawned{name: s.d.Name(), argv: slices.Clone(argv), env: slices.Clone(env)}
	if i := slices.Index(argv, "--mcp-config"); i >= 0 && i+1 < len(argv) {
		rec.config = argv[i+1]
		rec.configData, _ = os.ReadFile(rec.config)
		if fi, err := os.Lstat(rec.config); err == nil {
			rec.configMode = fi.Mode()
		}
		if fi, err := os.Lstat(filepath.Dir(rec.config)); err == nil {
			rec.dirMode = fi.Mode()
		}
	}
	// The host's spawner wrote the run file once the process existed.
	rec.runFile, _ = os.ReadFile(s.d.r.dir.RunPath(os.Getpid()))
	s.d.r.mu.Lock()
	s.d.r.starts = append(s.d.r.starts, rec)
	s.d.r.mu.Unlock()
	return p, nil
}

// recording is the hook of runFakeTurn that makes the host's drivers
// record into r.
func recording(r *recorder, more func(*Options)) func(*Options) {
	return func(o *Options) {
		r.dir = o.Dir
		o.Drivers = r.drivers()
		if more != nil {
			more(o)
		}
	}
}

// envOf returns the value of name in env, and whether it is there.
func envOf(env []string, name string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v, true
		}
	}
	return "", false
}

// claudeConfig is the --mcp-config file as claude reads it.
type claudeConfig struct {
	MCPServers map[string]struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env"`
	} `json:"mcpServers"`
}

// checkCredential fails the test unless cred is a credential: 32 bytes,
// base64 with the URL alphabet and no padding.
func checkCredential(t *testing.T, cred string) {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(cred)
	if err != nil || len(b) != credentialBytes {
		t.Fatalf("the credential %q is not %d bytes of base64 (%v)", cred, credentialBytes, err)
	}
}

func TestEveryHarnessStartGetsANewCredential(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	type started struct {
		what   string
		opts   harness.Options
		host   *Host
		socket string
	}
	var starts []started
	took := func(what string, d *harness.FakeDriver, h *Host) {
		starts = append(starts, started{what, lastOptions(t, d), h, h.Socket()})
	}

	// The start, a switch to codex and a switch back to claude.
	took("the start", f.claude, h)
	lastFake(t, f.claude).Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "claude-1"}})
	fakeTurn(t, c, sub, lastFake(t, f.claude), 1, "one", "1")
	switchTo(t, h, conv.SwitchTo{Harness: harness.Codex})
	took("the switch to codex", f.codex, h)
	lastFake(t, f.codex).Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "codex-1"}})
	fakeTurn(t, c, sub, lastFake(t, f.codex), 2, "two", "2")
	switchTo(t, h, conv.SwitchTo{Harness: harness.Claude})
	took("the switch back to claude", f.claude, h)
	stop(t, h)

	// A resume of the conversation, by a host of its own.
	r := o
	r.ID, r.Resume, r.Cwd = h.ID(), true, ""
	resumed := start(t, r)
	took("the resume", f.claude, resumed)
	stop(t, resumed)

	// A new conversation that adopts a codex thread.
	a := options(t, f)
	a.Adopt = &Adopt{Harness: harness.Codex, Session: "codex-thread"}
	adopted := start(t, a)
	took("the adoption", f.codex, adopted)
	stop(t, adopted)

	seen := map[string]string{}
	for _, s := range starts {
		if len(s.opts.MCP) != 1 {
			t.Fatalf("%s injected %d MCP servers: %+v", s.what, len(s.opts.MCP), s.opts.MCP)
		}
		m := s.opts.MCP[0]
		if m.Name != "devtools" || m.Command != testMCPCommand || !slices.Equal(m.Args, []string{"ai", "mcp"}) || m.ToolTimeout != MCPToolTimeout {
			t.Fatalf("%s injected %+v", s.what, m)
		}
		cred := m.Env[wire.EnvCred]
		checkCredential(t, cred)
		if other, dup := seen[cred]; dup {
			t.Fatalf("%s got the credential of %s", s.what, other)
		}
		seen[cred] = s.what
		want := map[string]string{
			wire.EnvCred: cred, wire.EnvEndpoint: s.socket, wire.EnvConversation: s.host.ID(), store.EnvState: s.host.dir.Root(),
		}
		if s.socket == "" || !mapsEqual(m.Env, want) {
			t.Fatalf("%s gave the server the variables %v, want %v", s.what, m.Env, want)
		}
	}
	if len(seen) != 5 {
		t.Fatalf("%d credentials for 5 starts", len(seen))
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func TestTheCredentialIsNeitherOnArgvNorInTheThreadConfig(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		r := &recorder{}
		runFakeTurn(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), recording(r, nil), "pong")
		s := r.only(t)
		var cfg claudeConfig
		if err := json.Unmarshal(s.configData, &cfg); err != nil {
			t.Fatalf("the --mcp-config file %s: %v", s.config, err)
		}
		cred := cfg.MCPServers["devtools"].Env[wire.EnvCred]
		checkCredential(t, cred)
		for _, a := range s.argv {
			if strings.Contains(a, cred) {
				t.Fatalf("claude's argv holds the credential: %q", s.argv)
			}
		}
		// The config file's env is the only place: not claude's own
		// environment, which every command the model runs inherits.
		for _, kv := range s.env {
			if strings.Contains(kv, cred) {
				t.Fatalf("claude's environment holds the credential in %s", strings.SplitN(kv, "=", 2)[0])
			}
		}
		if len(s.runFile) == 0 || bytes.Contains(s.runFile, []byte(cred)) {
			t.Fatalf("the run file holds the credential, or was not written: %s", s.runFile)
		}
	})

	// The transcripts hold the whole thread config of thread/start and of
	// thread/resume: the fake fails on any other, so a credential in it
	// would fail the test.
	t.Run("codex thread/start", func(t *testing.T) {
		r := &recorder{}
		runFakeTurn(t, harness.Codex, filepath.Join("testdata", "mcp", "codex-start.ndjson"),
			recording(r, func(o *Options) { o.Model, o.Effort = "gpt-6-luna", "low" }), "BLUEHERON-42")
		s := r.only(t)
		cred, ok := envOf(s.env, wire.EnvCred)
		if !ok {
			t.Fatal("the app-server's environment has no credential")
		}
		checkCredential(t, cred)
		if slices.ContainsFunc(s.argv, func(a string) bool { return strings.Contains(a, cred) }) || bytes.Contains(s.runFile, []byte(cred)) {
			t.Fatalf("the credential is on codex's argv %q or in the run file", s.argv)
		}
	})
	t.Run("codex thread/resume", func(t *testing.T) {
		const thread = "019a7c2e-4b1d-7f00-9e3a-2c5d8b6f1a90"
		r := &recorder{}
		o, _, _ := fakeHarness(t, harness.Codex, filepath.Join("testdata", "adopt", "codex.ndjson"), "")
		recording(r, nil)(&o)
		cwd := o.Cwd
		o.Harness, o.Cwd = "", ""
		o.Adopt = &Adopt{Harness: harness.Codex, Session: thread, Cwd: cwd}
		h := start(t, o)
		stop(t, h)
		if err := h.Exit(); err != nil {
			t.Fatalf("the resumed codex ended with %v", err)
		}
		if _, ok := envOf(r.only(t).env, wire.EnvCred); !ok {
			t.Fatal("the app-server of the resume has no credential")
		}
	})
}

func TestTheClaudeMCPConfigIs0600UnderA0700DirectoryAndRemovedWhenTheHarnessEnds(t *testing.T) {
	r := &recorder{}
	var dir store.Dir
	runFakeTurn(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"),
		recording(r, func(o *Options) { dir = o.Dir }), "pong")
	s := r.only(t)
	if s.config == "" || filepath.Dir(s.config) != dir.MCP() {
		t.Fatalf("claude's --mcp-config is %q, want a file in %s (argv %q)", s.config, dir.MCP(), s.argv)
	}
	if s.configMode != 0o600 || s.dirMode != os.ModeDir|0o700 {
		t.Fatalf("the config file is %v in a directory of %v", s.configMode, s.dirMode)
	}
	var cfg claudeConfig
	if err := json.Unmarshal(s.configData, &cfg); err != nil {
		t.Fatal(err)
	}
	m, ok := cfg.MCPServers["devtools"]
	if len(cfg.MCPServers) != 1 || !ok || m.Type != "stdio" || m.Command != testMCPCommand || !slices.Equal(m.Args, []string{"ai", "mcp"}) {
		t.Fatalf("the config holds %s", s.configData)
	}
	for _, k := range []string{wire.EnvCred, wire.EnvEndpoint, wire.EnvConversation, store.EnvState} {
		if m.Env[k] == "" {
			t.Fatalf("the server's env has no %s: %s", k, s.configData)
		}
	}
	// runFakeTurn has stopped the host, and with it the harness.
	if _, err := os.Lstat(s.config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the config file outlived its harness: %v", err)
	}
}

func TestClaudeGetsAnMCPToolTimeoutOf900000(t *testing.T) {
	r := &recorder{}
	runFakeTurn(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), recording(r, nil), "pong")
	s := r.only(t)
	var got []string
	for _, kv := range s.env {
		if strings.HasPrefix(kv, "MCP_TOOL_TIMEOUT=") {
			got = append(got, kv)
		}
	}
	if !slices.Equal(got, []string{"MCP_TOOL_TIMEOUT=900000"}) {
		t.Fatalf("claude's environment sets %q", got)
	}
}

func TestCodexGetsToolTimeoutSec900AndTheCredentialByName(t *testing.T) {
	// codex-start.ndjson holds the thread/start the fake takes: tool_timeout_sec
	// 900 and env_vars naming the four variables.
	r := &recorder{}
	var dir store.Dir
	runFakeTurn(t, harness.Codex, filepath.Join("testdata", "mcp", "codex-start.ndjson"),
		recording(r, func(o *Options) { o.Model, o.Effort, dir = "gpt-6-luna", "low", o.Dir }), "BLUEHERON-42")
	s := r.only(t)
	cred, _ := envOf(s.env, wire.EnvCred)
	checkCredential(t, cred)
	endpoint, _ := envOf(s.env, wire.EnvEndpoint)
	id, _ := envOf(s.env, wire.EnvConversation)
	state, _ := envOf(s.env, store.EnvState)
	if !strings.HasPrefix(filepath.Base(endpoint), store.Key(id)+".") || !store.Valid(id) || state != dir.Root() {
		t.Fatalf("the app-server's environment has the endpoint %q, the conversation %q and the state %q", endpoint, id, state)
	}
}

func TestAnMCPServerThatFailsToStartBecomesANotice(t *testing.T) {
	for _, c := range []struct {
		name harness.Name
		path string
		more func(*Options)
		text string
	}{
		{harness.Claude, "claude-failed.ndjson", nil, "failed"},
		{harness.Codex, "codex-failed.ndjson", func(o *Options) { o.Model, o.Effort = "gpt-6-luna", "low" },
			"MCP client for `devtools` failed to start: No such file or directory (os error 2)"},
	} {
		t.Run(string(c.name), func(t *testing.T) {
			o, tr, _ := fakeHarness(t, c.name, filepath.Join("testdata", "mcp", c.path), "")
			if c.more != nil {
				c.more(&o)
			}
			h := start(t, o)
			cv := h.Conversation()
			sub := cv.Subscribe()
			defer sub.Close()
			if _, err := cv.Send(context.Background(), harness.Input{Text: firstMessage(t, tr)}); err != nil {
				t.Fatal(err)
			}
			ev := next(t, sub, "the notice", func(ev conv.Event) bool {
				return ev.Harness != nil && ev.Harness.Notice != nil && ev.Harness.Notice.Code == harness.NoticeMCPFailed
			})
			if n := ev.Harness.Notice; n.Level != harness.NoticeWarn || n.Text != c.text {
				t.Fatalf("the notice is %+v, want a warning saying %q", n, c.text)
			}
			next(t, sub, "the turn's end", turnEnded)
			stop(t, h)
		})
	}
}

func TestAnMCPFailureWhileTheHarnessStartsReachesAViewThatSubscribesLater(t *testing.T) {
	// codex reports the failure right after thread/start, before any view
	// subscribes: the event reaches nobody, and the state keeps it for
	// every view that subscribes from then on.
	o, tr, _ := fakeHarness(t, harness.Codex, filepath.Join("testdata", "mcp", "codex-failed-at-start.ndjson"), "")
	o.Model, o.Effort = "gpt-6-luna", "low"
	h := start(t, o)
	cv := h.Conversation()
	sub := cv.Subscribe()
	defer sub.Close()
	if _, err := cv.Send(context.Background(), harness.Input{Text: firstMessage(t, tr)}); err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the turn's end", turnEnded)
	const text = "MCP client for `devtools` failed to start: No such file or directory (os error 2)"
	if got := cv.Snapshot().MCPFailed; got != text {
		t.Fatalf("the snapshot of a view that subscribes after the start holds the failure %q, want %q", got, text)
	}
	stop(t, h)
}
