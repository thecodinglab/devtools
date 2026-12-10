package host

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
	"devtools/internal/ai/wire"
)

// The devtools tools of a conversation (section 3 of docs/ai-plan.md, "How
// the harness reaches the devtools tools"). Every harness session the host
// starts, new, resumed, switched to or adopted, gets the stdio MCP server
// `devtools ai mcp` injected (startLive): claude in a 0600 --mcp-config
// file under <state>/ai/mcp (store.SessionFiles), removed when that session
// ends, codex as dotted mcp_servers keys on thread/start and thread/resume
// that name the server's variables (env_vars), whose values are in the
// app-server's environment. The server's variables (wire.EnvCred,
// wire.EnvEndpoint, wire.EnvConversation, store.EnvState) let the MCP
// process find this host: each tools/call dials the endpoint, says hello
// as a tool with the credential, and sends ai.tool, which the host runs
// with tools.Run for the conversation (runTool).
//
// The credential is 32 bytes of crypto/rand, new for every harness
// session, and the endpoint takes only the one of the session the
// conversation runs on now (credentialOK), compared in constant time: the
// MCP process of a session that a switch or a resume ended, which may
// still run for the stop sequence's budget, is refused. It never goes onto
// argv or into codex's thread config (section 9, "Secrets"): claude has it
// only in the config file's env, which claude gives the server alone;
// codex has it in the app-server's environment, which the commands codex
// runs inherit too, and they already run with every permission.

// The devtools MCP server as the host injects it.
const (
	// MCPServerName names the server in both harnesses: claude's tools are
	// mcp__devtools__<tool>, codex's server devtools.
	MCPServerName = "devtools"
	// MCPToolTimeout bounds one tools/call in the harness: claude takes it
	// as MCP_TOOL_TIMEOUT=900000, codex as tool_timeout_sec 900 (section 7,
	// "Timeouts"). It is long enough for the conversation_wait of P3; the
	// read-only tools end far sooner (tools.callTimeout).
	MCPToolTimeout = 15 * time.Minute
)

// ToolRunner runs the devtools tools for a caller; *tools.Tools is the
// one a host uses, tests give their own.
type ToolRunner interface {
	Run(ctx context.Context, c tools.Caller, name string, args json.RawMessage) (tools.Result, error)
}

// credentialBytes is the length of a credential before its encoding.
const credentialBytes = 32

// mcpArgs are the arguments of the server's command.
var mcpArgs = []string{"ai", "mcp"}

// newCredential returns a new credential: credentialBytes of crypto/rand,
// in base64 with the URL alphabet and no padding, so that it is a plain
// word in an environment variable and in JSON.
func newCredential() string {
	var b [credentialBytes]byte
	rand.Read(b[:]) // never fails (crypto/rand)
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// mcpCommand resolves the program of the MCP server once, at Start:
// Options.MCPCommand, or this process's executable. "" means none could be
// found; the harnesses then start without the devtools tools, and the log
// says why.
func (h *Host) mcpCommand() string {
	if h.o.MCPCommand != "" {
		return h.o.MCPCommand
	}
	exe, err := os.Executable()
	if err != nil {
		h.logf("no devtools tools for %s: %v", h.id, err)
		return ""
	}
	return exe
}

// mcpServers returns what o.MCP of a harness session with this credential
// holds: the devtools server, its variables in Env, so that claude writes
// them into the config file's env and codex names every one in env_vars
// (codex passes the MCP process nothing else of the app-server's
// environment, P0). The endpoint is "" when the conversation has none;
// the MCP process then runs the read-only tools itself.
func (h *Host) mcpServers(cred string) []harness.MCPServer {
	if h.mcpCmd == "" {
		return nil
	}
	return []harness.MCPServer{{
		Name:    MCPServerName,
		Command: h.mcpCmd,
		Args:    append([]string(nil), mcpArgs...),
		Env: map[string]string{
			wire.EnvCred:         cred,
			wire.EnvEndpoint:     h.socket,
			wire.EnvConversation: h.id,
			store.EnvState:       h.dir.Root(),
		},
		ToolTimeout: MCPToolTimeout,
	}}
}

// credentialOK reports whether cred is the credential of the harness
// session the conversation runs on now, compared in constant time. A
// session without the devtools tools has none, and nothing matches it.
func (h *Host) credentialOK(cred string) bool {
	h.mu.Lock()
	l := h.curLive
	h.mu.Unlock()
	if l == nil || l.cred == "" || cred == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cred), []byte(l.cred)) == 1
}

// defaultTools are the tools of a host whose Options.Tools is nil: an index
// of the host's state directory and the user's home, without workspace
// roots, so that a search's default scope is the caller's directory, and
// codex's threads listed by a codex of the harness's environment; a spawn
// tries Options.Launchers before the headless launcher, which starts this
// executable with the harness's environment, under Options.Limits.
func (h *Host) defaultTools() ToolRunner {
	home, err := os.UserHomeDir()
	if err != nil {
		h.logf("the devtools tools of %s find no home directory: %v", h.id, err)
	}
	launchers := h.launchers
	return &tools.Tools{
		Index:     &index.Index{Dir: h.dir, Home: home, Codex: index.CodexApp{Spawner: proc.Spawner{}, Env: h.env}},
		Env:       h.env,
		Dir:       h.dir,
		Limits:    h.o.Limits,
		Launchers: func() []spawn.Launcher { return launchers },
	}
}

// runTool runs one ai.tool for the MCP process of the harness: the
// caller is this conversation, in its directory and at its depth, so that
// a spawn records it as the parent and counts its depth and children. Arguments that do not fit
// and a name that is no tool come back as the error of tools.Run
// (tools.ErrBadArguments, tools.ErrUnknownTool); a tool that failed is a
// reply with IsError set, its error the text the model reads. ctx is the
// connection's: it ends when the MCP process closes the connection, which
// it does when the harness cancels the call.
func (h *Host) runTool(ctx context.Context, t wire.Tool) (wire.ToolReply, error) {
	caller := tools.Caller{Conversation: h.id, Cwd: h.cwd, Depth: h.depth}
	res, err := h.tools.Run(ctx, caller, t.Name, t.Arguments)
	switch {
	case errors.Is(err, tools.ErrBadArguments), errors.Is(err, tools.ErrUnknownTool):
		return wire.ToolReply{}, err
	case err != nil:
		return wire.ToolReply{Text: err.Error(), IsError: true}, nil
	}
	reply := wire.ToolReply{Text: res.Text}
	if res.Value != nil {
		b, err := json.Marshal(res.Value)
		if err != nil {
			return wire.ToolReply{}, fmt.Errorf("host: the result of %s: %w", t.Name, err)
		}
		reply.Result = b
	}
	return reply, nil
}
