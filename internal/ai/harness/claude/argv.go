package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"devtools/internal/ai/harness"
)

// Paths names what Driver.Start finds or writes for a claude session's
// command line before claude starts. SystemPrompt and MCPConfig are the
// files the session reads by path, both written by the host through
// harness.Options.Files: SystemPrompt the text appended to claude's
// system prompt, MCPConfig the MCP servers. ResumeAt is the uuid of the
// record of the forked session's file that a fork cut before a message
// resumes at (harness.Options.Cut, cutAt). "" leaves the flag out.
type Paths struct {
	SystemPrompt string
	MCPConfig    string
	ResumeAt     string
}

// Argv returns the command line of a claude session (section 1 of the
// plan):
//
//	claude -p --input-format stream-json --output-format stream-json --verbose
//	  --include-partial-messages --permission-prompt-tool stdio
//	  --permission-mode bypassPermissions --replay-user-messages --chrome
//	  [--resume <id> [--fork-session [--resume-session-at <uuid>]]]
//	  [--model <model>] [--effort <level>]
//	  [--append-system-prompt-file <path>] [--mcp-config <path>] [--strict-mcp-config]
//
// The permission mode is always passed, so the user's own default mode
// changes nothing (section 4, Permissions); --permission-prompt-tool stdio
// routes any request that still arrives (AskUserQuestion, an approval
// despite bypass) to the driver as can_use_tool. --replay-user-messages
// makes claude echo each user message, with the driver's uuid, when it
// takes the message into a request; the P0 recordings of command_lifecycle
// all ran with it, so it is kept, and the driver ignores the echoes.
// --chrome turns on Claude in Chrome, which claude -p leaves off without it
// and /chrome cannot turn on there. It is passed on every start, since a
// resume does not keep it, and --strict-mcp-config does not keep its
// server out (both seen with 2.1.353).
// --effort, set by o.Effort, is the effort of the session's turns, one of
// the levels claude's initialize lists for a model (low, medium, high,
// xhigh, max in 2.1.336, whose --help lists the flag); claude warns of a
// level it does not know and goes on with its default, so Driver.Start
// refuses such a level before Argv is made. A later effort goes through
// SetModel.
//
// The appended system prompt and the MCP config go by path only, never as
// inline text or JSON: argv is visible to every process of the user, and
// the config holds the credential (section 3, Injection). Files writes
// them; Argv only names them. --append-system-prompt-file is left out on
// a resume even when p names a file, since claude keeps the system prompt
// of the session's first request and silently ignores another (P0).
// --strict-mcp-config, set by o.StrictMCP, keeps the user's own MCP
// servers out (section 11), though not Claude in Chrome's.
//
// --fork-session, set by o.Fork, follows --resume: claude loads the
// session o.Resume names and continues it under a new session id, leaving
// the old one as it was (section 5, Forking). It is left out without
// o.Resume, which Driver.Start refuses before Argv is made. Claude Code
// 2.1.336's --help lists the flag; a fork was not recorded in P0, so what
// follows on the wire is provisional: the new id is expected in the
// session_id of the first system/init, as on a resume.
//
// --resume-session-at, set by p.ResumeAt, follows --fork-session: the fork
// loads the session's history only up to and including the record of
// that uuid, which Driver.Start finds for o.Cut (cutAt), and holds nothing
// after it. It is left out without o.Fork, since claude would otherwise
// cut the session o.Resume names itself, and without p.ResumeAt. Claude
// Code 2.1.348 took it so live: the fork answered from the history up to
// the kept assistant message, under a new id its system/init reported as
// a plain fork's does.
func Argv(program string, o harness.Options, p Paths) []string {
	argv := []string{
		program, "-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--permission-prompt-tool", "stdio",
		"--permission-mode", "bypassPermissions",
		"--replay-user-messages",
		"--chrome",
	}
	if o.Resume != "" {
		argv = append(argv, "--resume", o.Resume)
		if o.Fork {
			argv = append(argv, "--fork-session")
			if p.ResumeAt != "" {
				argv = append(argv, "--resume-session-at", p.ResumeAt)
			}
		}
	}
	if o.Model != "" {
		argv = append(argv, "--model", o.Model)
	}
	if o.Effort != "" {
		argv = append(argv, "--effort", o.Effort)
	}
	if p.SystemPrompt != "" && o.Resume == "" {
		argv = append(argv, "--append-system-prompt-file", p.SystemPrompt)
	}
	if p.MCPConfig != "" {
		argv = append(argv, "--mcp-config", p.MCPConfig)
	}
	if o.StrictMCP {
		argv = append(argv, "--strict-mcp-config")
	}
	return argv
}

// mcpConfig is the JSON of a --mcp-config file.
type mcpConfig struct {
	MCPServers map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// MCPConfig returns the --mcp-config file of servers:
//
//	{"mcpServers":{"<name>":{"type":"stdio","command":"...","args":[...],"env":{...}}}}
//
// env holds the server's variables, the credential among them, so that
// only the server sees them and not the commands claude runs (section 3,
// Credential). A server without a name or a command, and two servers of
// one name, are errors. A tool timeout has no place in the file; claude
// takes it from MCP_TOOL_TIMEOUT (Env).
func MCPConfig(servers []harness.MCPServer) ([]byte, error) {
	cfg := mcpConfig{MCPServers: map[string]mcpServer{}}
	for _, m := range servers {
		if m.Name == "" || m.Command == "" {
			return nil, fmt.Errorf("claude: the MCP server %q has no name or no command", m.Name)
		}
		if _, dup := cfg.MCPServers[m.Name]; dup {
			return nil, fmt.Errorf("claude: two MCP servers are named %q", m.Name)
		}
		s := mcpServer{Type: "stdio", Command: m.Command, Args: m.Args, Env: m.Env}
		if s.Args == nil {
			s.Args = []string{}
		}
		if s.Env == nil {
			s.Env = map[string]string{}
		}
		cfg.MCPServers[m.Name] = s
	}
	return json.Marshal(cfg)
}

// mcpTimeoutVar is the variable claude reads its MCP tool timeout from, in
// milliseconds, for every server alike.
const mcpTimeoutVar = "MCP_TOOL_TIMEOUT"

// todoToolsVar is the variable that makes claude offer its checklist tools
// to every model. Claude 2.1.336 offers TodoWrite and the task tools
// (TaskCreate, TaskUpdate and the rest, in place of TodoWrite unless
// CLAUDE_CODE_ENABLE_TASKS is false) only to older models, an unknown
// model, or with this variable true; a current model (haiku 5.5) gets
// neither without it, and a session would never show a plan item.
const todoToolsVar = "CLAUDE_CODE_ENABLE_TODO_TOOLS"

// Env returns claude's environment for servers: a copy of base with
// CLAUDE_CODE_ENABLE_TODO_TOOLS=true added when base does not set it, so
// that the model can keep the checklist the plan item shows, and a value
// the user set is kept. MCP_TOOL_TIMEOUT is set to the largest ToolTimeout
// of the servers in milliseconds, replacing any the base has, since claude
// has one timeout for every server and the devtools tools that wait must
// not be cut by a shorter one (section 7, Timeouts); with no timeout among
// the servers the base's is kept. The credential is not added: it is in
// the config file's env only.
func Env(base []string, servers []harness.MCPServer) []string {
	env := slices.Clone(base)
	if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, todoToolsVar+"=") }) {
		env = append(env, todoToolsVar+"=true")
	}
	var longest int64
	for _, m := range servers {
		longest = max(longest, m.ToolTimeout.Milliseconds())
	}
	if longest <= 0 {
		return env
	}
	env = slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, mcpTimeoutVar+"=")
	})
	return append(env, mcpTimeoutVar+"="+strconv.FormatInt(longest, 10))
}

// errNoFiles is the error of a session that needs files and has no
// harness.Options.Files to write them.
var errNoFiles = errors.New("claude: the session needs files for its instructions or MCP servers, and Options.Files is nil")

// writeFiles writes the files of a session through o.Files and returns
// their paths: the appended system prompt of a new session with
// Instructions or a Preamble, and the MCP config of a session with
// servers.
func writeFiles(o harness.Options) (Paths, error) {
	var p Paths
	prompt := o.StartInstructions()
	if prompt == "" && len(o.MCP) == 0 {
		return p, nil
	}
	if o.Files == nil {
		return p, errNoFiles
	}
	var cfg []byte
	if len(o.MCP) > 0 {
		var err error
		if cfg, err = MCPConfig(o.MCP); err != nil { // before any file is written
			return p, err
		}
	}
	if prompt != "" {
		path, err := o.Files.Write(harness.FileInstructions, []byte(prompt))
		if err != nil {
			return p, fmt.Errorf("claude: writing the instructions: %w", err)
		}
		p.SystemPrompt = path
	}
	if cfg != nil {
		path, err := o.Files.Write(harness.FileMCPConfig, cfg)
		if err != nil {
			return p, fmt.Errorf("claude: writing the MCP config: %w", err)
		}
		p.MCPConfig = path
	}
	return p, nil
}
