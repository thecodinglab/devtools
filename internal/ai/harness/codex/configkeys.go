package codex

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// Codex takes per-thread configuration as dotted keys in the config object
// of thread/start and thread/resume, and silently ignores a key it does not
// know (verified in P0), so a misspelt key fails without a trace. The
// driver therefore sends only the keys listed here, each seen to take
// effect with the version it names, and a test fails on any other.
// The nested form ({"mcp_servers": {...}}) is not used: it drops the
// servers given with -c (P0).

// ConfigKey is one dotted config key the driver sends. <name> stands for
// the name of an MCP server, a word of letters, digits, '_' and '-'.
type ConfigKey struct {
	Key  string
	Seen string // where it was seen to take effect
}

// SeenConfigKeys lists every dotted config key the driver sends.
var SeenConfigKeys = []ConfigKey{
	{Key: "mcp_servers.<name>.command", Seen: "Seen with Codex 0.174.0"},
	{Key: "mcp_servers.<name>.args", Seen: "Seen with Codex 0.174.0"},
	{Key: "mcp_servers.<name>.tool_timeout_sec", Seen: "Seen with Codex 0.174.0"},
	{Key: "mcp_servers.<name>.env_vars", Seen: "Seen with Codex 0.174.0"},
	// Provisional (section 11 of the plan): the feature is marked under
	// development, and Codex warns about it on every thread/start.
	{Key: featureUserInput, Seen: "Seen with Codex 0.174.0"},
	// Codex 0.174.0 offers the model no update_plan tool without it, so
	// no turn/plan/updated would ever come (a live recording got the answer
	// that update_plan is unavailable).
	{Key: toolUpdatePlan, Seen: "Seen with Codex 0.174.0"},
	// The session's effort for what starts no turn/start of the driver:
	// review/start takes no effort, and a review without the key ran at
	// low whatever the spawn asked (codex.turn.reasoning_effort in Codex's
	// log), with it at the effort given.
	{Key: modelReasoningEffort, Seen: "Seen with Codex 0.177.4"},
}

// serverName is the form of an MCP server name in a dotted key.
var serverName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// KnownConfigKey reports whether key is one of SeenConfigKeys.
func KnownConfigKey(key string) bool {
	for _, k := range SeenConfigKeys {
		prefix, suffix, templ := strings.Cut(k.Key, "<name>")
		if !templ {
			if key == k.Key {
				return true
			}
			continue
		}
		if name, ok := strings.CutPrefix(key, prefix); ok {
			if name, ok = strings.CutSuffix(name, suffix); ok && serverName.MatchString(name) {
				return true
			}
		}
	}
	return false
}

// threadConfig returns the config object of thread/start, thread/resume
// and thread/fork: the question feature and the update_plan tool, always,
// the effort when one is given, and for every MCP server its command,
// arguments, tool timeout in whole seconds (rounded up, as a timeout must
// not shrink) and the names of its environment variables.
// The values of those variables are passed in the app-server's own
// environment (serverEnv), never in the config, so a credential stays out
// of the thread's settings (section 9). The config does not persist in a
// thread (P0), so a resume sends it again.
//
// The effort goes on every turn/start as well (turnStartParams); in the
// config it is the one of a review (Session.Review), whose review/start
// takes none. Codex keeps the effort of a turn/start for the thread, so a
// review after a turn whose effort SetModel changed runs at the new one
// (seen with Codex 0.174.0 and 0.177.4).
func threadConfig(servers []harness.MCPServer, effort string) (map[string]any, error) {
	cfg := map[string]any{featureUserInput: true, toolUpdatePlan: true}
	if effort != "" {
		cfg[modelReasoningEffort] = effort
	}
	seen := map[string]bool{}
	for _, m := range servers {
		if !serverName.MatchString(m.Name) {
			return nil, fmt.Errorf("codex: %q cannot name an MCP server in a config key", m.Name)
		}
		if seen[m.Name] {
			return nil, fmt.Errorf("codex: the MCP server %q is given twice", m.Name)
		}
		seen[m.Name] = true
		key := "mcp_servers." + m.Name + "."
		cfg[key+"command"] = m.Command
		args := m.Args
		if args == nil {
			args = []string{}
		}
		cfg[key+"args"] = args
		if m.ToolTimeout > 0 {
			cfg[key+"tool_timeout_sec"] = secondsOf(m.ToolTimeout)
		}
		if len(m.Env) > 0 {
			names := make([]string, 0, len(m.Env))
			for k := range m.Env {
				names = append(names, k)
			}
			slices.Sort(names)
			cfg[key+"env_vars"] = names
		}
	}
	return cfg, nil
}

// envName is the form of an environment variable passed by name.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// serverEnv returns the environment of the app-server: base with the
// variables of every MCP server added, replacing those of base of the same
// name. Codex hands each server only the variables its env_vars names
// (P0), but takes their values from the one environment of the
// app-server, so two servers that give one variable different values are
// refused: one of them would get the other's value. The error names the
// variable and the servers, never a value, which may be a credential.
// base nil means the spawner's own environment, which the caller resolves.
func serverEnv(base []string, servers []harness.MCPServer) ([]string, error) {
	add := map[string]string{}
	from := map[string]string{} // the server that gave each variable
	for _, m := range servers {
		for _, k := range slices.Sorted(maps.Keys(m.Env)) {
			v := m.Env[k]
			if !envName.MatchString(k) {
				return nil, fmt.Errorf("codex: %q is not the name of an environment variable", k)
			}
			if old, ok := add[k]; ok && old != v {
				return nil, fmt.Errorf("codex: the MCP servers %q and %q set %s to different values, and codex would pass both the same one", from[k], m.Name, k)
			}
			add[k], from[k] = v, m.Name
		}
	}
	if len(add) == 0 {
		return base, nil
	}
	env := make([]string, 0, len(base)+len(add))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := add[k]; !ok {
			env = append(env, kv)
		}
	}
	names := make([]string, 0, len(add))
	for k := range add {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		env = append(env, k+"="+add[k])
	}
	return env, nil
}

// secondsOf is a tool timeout in whole seconds, rounded up.
func secondsOf(d time.Duration) int64 { return int64(math.Ceil(d.Seconds())) }
