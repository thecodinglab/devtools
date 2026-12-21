package codex

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// everyOption is a session's options that make the driver send every key
// it can: two MCP servers with arguments, a tool timeout and variables.
var everyOption = harness.Options{
	Cwd: "/w", Model: "gpt-6-luna", Effort: "low",
	MCP: []harness.MCPServer{
		{
			Name: "devtools", Command: "/bin/devtools", Args: []string{"ai", "mcp"},
			Env: map[string]string{"DEVTOOLS_AI_CRED": "secret-1", "DEVTOOLS_AI_HOST": "h"}, ToolTimeout: 899500 * time.Millisecond,
		},
		{Name: "other_1", Command: "srv"},
	},
}

func TestEveryConfigKeyWeSendWasSeenWithCodex(t *testing.T) {
	for _, k := range SeenConfigKeys {
		if k.Seen != "Seen with Codex 0.174.0" && k.Seen != "Seen with Codex 0.177.4" {
			t.Errorf("the key %s is not marked as seen with Codex 0.174.0 or 0.177.4: %q", k.Key, k.Seen)
		}
	}
	fork := withResume(everyOption)
	fork.Fork = true
	for _, o := range []harness.Options{everyOption, withResume(everyOption), fork, {}} {
		_, thread := startWire(t, testDriver(), o)
		cfg, ok := thread.Params["config"].(map[string]any)
		if !ok {
			t.Fatalf("%s sends no config: %s", thread.Method, thread.raw)
		}
		for key := range cfg {
			if !KnownConfigKey(key) {
				t.Errorf("%s sends the config key %q, which is not in SeenConfigKeys", thread.Method, key)
			}
		}
		// Both are sent with or without MCP servers: without the second,
		// Codex 0.174.0 offers no update_plan tool and sends no
		// turn/plan/updated (plan-updated.ndjson).
		for _, key := range []string{featureUserInput, toolUpdatePlan} {
			if cfg[key] != true {
				t.Errorf("%s does not send %s: %s", thread.Method, key, thread.raw)
			}
		}
		// The effort goes in only when there is one, as it is given.
		if got, ok := cfg[modelReasoningEffort]; o.Effort == "" && ok {
			t.Errorf("%s without an effort sends %s = %v", thread.Method, modelReasoningEffort, got)
		} else if o.Effort != "" && got != o.Effort {
			t.Errorf("%s sends %s = %v, want %q", thread.Method, modelReasoningEffort, got, o.Effort)
		}
		if len(o.MCP) == 0 {
			continue
		}
		// Every key of the list is sent by the options that ask for it,
		// so the list holds no key the driver no longer sends.
		for _, k := range SeenConfigKeys {
			key := strings.Replace(k.Key, "<name>", "devtools", 1)
			if _, ok := cfg[key]; !ok {
				t.Errorf("%s with every option does not send %s", thread.Method, key)
			}
		}
		if got := cfg["mcp_servers.devtools.tool_timeout_sec"]; got != float64(900) {
			t.Errorf("a tool timeout of 899.5 s is sent as %v, want 900, rounded up", got)
		}
		if got := cfg["mcp_servers.devtools.env_vars"]; !slices.Equal(anyStrings(got), []string{"DEVTOOLS_AI_CRED", "DEVTOOLS_AI_HOST"}) {
			t.Errorf("env_vars = %v", got)
		}
		if _, ok := cfg["mcp_servers.other_1.tool_timeout_sec"]; ok {
			t.Errorf("a server without a timeout gets one: %s", thread.raw)
		}
		if strings.Contains(thread.raw, "secret-1") {
			t.Errorf("the value of a variable is in the thread's config: %s", thread.raw)
		}
	}
}

func withResume(o harness.Options) harness.Options {
	o.Resume = "thread-0"
	return o
}

func anyStrings(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func TestOnlyTheListedKeysAreKnown(t *testing.T) {
	for key, want := range map[string]bool{
		"mcp_servers.devtools.command":             true,
		"mcp_servers.dev-tools_2.env_vars":         true,
		"features.default_mode_request_user_input": true,
		"tools.update_plan.enabled":                true,
		"tools.update_plan":                        false,
		"mcp_servers.devtools.env.DEVTOOLS_X":      false, // the env map would put the value into the config
		"mcp_servers..command":                     false,
		"mcp_servers.a.b.command":                  false,
		"mcp_servers.devtools":                     false,
		"model_reasoning_effort":                   true,
		"model_reasoning_summary":                  false,
		"features.other":                           false,
	} {
		if got := KnownConfigKey(key); got != want {
			t.Errorf("KnownConfigKey(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestTheVariablesOfAServerGoIntoTheAppServersEnvironment(t *testing.T) {
	d := testDriver()
	d.Env = []string{"PATH=/bin", "DEVTOOLS_AI_CRED=old"}
	var env []string
	w := newWire(t)
	sp := spawnFunc(func(ctx context.Context, argv, e []string, dir string) (harness.Pipe, error) {
		env = e
		w.Close()
		return w, nil
	})
	d.Start(context.Background(), sp, everyOption)
	want := []string{"PATH=/bin", "DEVTOOLS_AI_CRED=secret-1", "DEVTOOLS_AI_HOST=h"}
	if !slices.Equal(env, want) {
		t.Fatalf("the app-server's environment = %q, want %q", env, want)
	}

	// A server name that cannot stand in a dotted key, and a variable
	// name that is no name, are refused before anything starts.
	for _, m := range []harness.MCPServer{{Name: "a.b", Command: "x"}, {Name: "a", Command: "x", Env: map[string]string{"A=B": "c"}}} {
		started := false
		sp := spawnFunc(func(ctx context.Context, argv, e []string, dir string) (harness.Pipe, error) {
			started = true
			return nil, context.Canceled
		})
		if _, err := d.Start(context.Background(), sp, harness.Options{MCP: []harness.MCPServer{m}}); err == nil || started {
			t.Errorf("Start with %+v = %v, started %v; want it refused", m, err, started)
		}
	}
}
