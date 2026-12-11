package aitest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// The mcp directive (section 3 of docs/ai-plan.md, "What both harnesses
// expect of the server"): a fake harness calls a tool of the MCP server
// the host injected, as the real harness does when its model uses the
// tool, so that a scenario exercises the devtools tools end to end: the
// `devtools ai mcp` process, the host's endpoint and the tool itself.
//
//	# {"mcp":{"tool":"conversation_spawn","arguments":{"harness":"codex","prompt":"..."}},"as":"spawn","expect":{"depth":1}}
//	# {"mcp":{"tool":"conversation_wait","arguments":{"refs":["$spawn.ref"],"turn":"$spawn.turn","until":"done","timeout_s":60}},"as":"wait"}
//
// mcp names the tool, without claude's mcp__<server>__ prefix, its
// arguments (an object, {} when left out) and, as "server", the server of
// the config, devtools when left out. A string of the arguments of the
// form "$<as>" or "$<as>.<path>" is replaced, as a whole JSON value, by
// the result an earlier call bound with that "as", or by the value at the
// path in it: object keys and array indexes separated by dots
// ("$wait.conversations.0.final_message"). Such a string that names no
// earlier call, or a path that is not in its result, fails the fake. The
// result a call binds, and the one expect is held to, is the call's
// structuredContent, or its text as a JSON string when it has none;
// expect is matched with MatchSubset, so it names only what the scenario
// is about, and its "$<as>" strings are replaced first as those of the
// arguments are. A result marked isError, a JSON-RPC error and a result
// that does not match fail the fake, into its log, as every other surprise
// does. The one exception is a directive with "error" in place of as and
// expect: the call must then be refused, a result marked isError whose
// text holds that text, and anything else fails the fake.
//
//	# {"mcp":{"tool":"conversation_send","arguments":{"ref":{"source":"devtools","id":"c-x"},"text":"hi","delivery":"queue"}},"error":"is not one of them"}
//
// The results bound with as also reach the frames: in a > or < line of
// fake-claude, "${<as>}" or "${<as>.<path>}" inside a string is replaced
// by the value it refers to, a string as it is and any other value as its
// JSON (interpolate), before a > line is matched and before a < line is
// written, so that a scenario can expect a message that names an id a tool
// returned, and echo it as claude does. A reference to a name no call
// bound is left as it is, and a > line then fails to match with the
// reference in sight.
//
// Only fake-claude knows the directive: it finds the server in the
// --mcp-config files on its argv, as claude does, each read to at most
// maxMCPConfig bytes. The server is started at the first call, not with
// the fake: the host's endpoint, which the server dials for every call,
// may not answer before the harness has started. It is started as claude
// starts it, a direct child with the fake's directory, its command and
// args, and the fake's environment with the config's env over it; the
// fake speaks MCP to it over its stdin and stdout as claude 2.1.336 does
// (P0, mcp-server-side): server/discover first, which must be refused with
// method not found, initialize with protocol 2025-11-25,
// notifications/initialized and tools/list, then tools/call for each
// directive, one at a time. Each request of the handshake, its writing and
// the wait for its answer together, takes at most mcpHandshakeWait, a call
// at most the tool timeout claude would apply (MCP_TOOL_TIMEOUT in
// milliseconds, mcpCallWait without it): a server that stops reading its
// input fails the fake as one that stops answering does. When the
// fake ends, each server it started gets SIGINT, as claude ends its
// servers, and SIGKILL when it has not exited mcpStopWait later.

// The bounds of the mcp directive.
const (
	// maxMCPConfig bounds the read of a --mcp-config file; the host's
	// holds one server.
	maxMCPConfig = 1 << 20
	// mcpHandshakeWait bounds each answer of the handshake and of
	// tools/list.
	mcpHandshakeWait = 10 * time.Second
	// mcpCallWait bounds a tools/call when MCP_TOOL_TIMEOUT does not.
	mcpCallWait = 2 * time.Minute
	// mcpStopWait is how long a server has to exit after its SIGINT.
	mcpStopWait = 2 * time.Second
	// defaultMCPServer is the server a directive calls when it names
	// none: the one the host injects (host.MCPServerName).
	defaultMCPServer = "devtools"
	// mcpTimeoutVar is the variable claude reads its MCP tool timeout
	// from, in milliseconds.
	mcpTimeoutVar = "MCP_TOOL_TIMEOUT"
)

// The protocol versions fake-claude asks for, as claude 2.1.336 does:
// server/discover's first, initialize's after its refusal.
const (
	discoverVersion = "2026-07-28"
	claudeMCP       = "2025-11-25"
)

// codeMethodNotFound is the JSON-RPC error server/discover must get.
const codeMethodNotFound = -32601

// ToolCall is the call of an mcp directive.
type ToolCall struct {
	// Server names the server of the --mcp-config file.
	Server string
	// Tool is the tool's name as the server lists it.
	Tool string
	// Arguments is the arguments object, with its "$<as>.<path>" strings
	// not yet replaced.
	Arguments json.RawMessage
	// As names the result for the calls after it; "" binds nothing.
	As string
	// Expect is what the result must hold (MatchSubset); nil checks
	// nothing.
	Expect json.RawMessage
	// Error, when it is not "", is a text the call's refusal must hold:
	// the call must fail with a result marked isError. It never goes with
	// As or Expect.
	Error string
}

// asForm is the form of the name a result is bound to.
var asForm = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// parseToolCall reads the keys of an mcp directive.
func parseToolCall(m map[string]json.RawMessage) (*ToolCall, error) {
	var in struct {
		Server    string          `json:"server"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	d := json.NewDecoder(bytes.NewReader(m["mcp"]))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return nil, fmt.Errorf("mcp is not an object of server, tool and arguments: %v", err)
	}
	if in.Tool == "" {
		return nil, errors.New("mcp names no tool")
	}
	c := &ToolCall{Server: in.Server, Tool: in.Tool, Arguments: json.RawMessage("{}")}
	if c.Server == "" {
		c.Server = defaultMCPServer
	}
	if args := bytes.TrimSpace(in.Arguments); len(args) > 0 && !bytes.Equal(args, []byte("null")) {
		if args[0] != '{' {
			return nil, errors.New("the arguments are not an object")
		}
		c.Arguments = args
	}
	if raw, ok := m["as"]; ok {
		if err := json.Unmarshal(raw, &c.As); err != nil || !asForm.MatchString(c.As) {
			return nil, fmt.Errorf("as is not a name of lower-case letters, digits and _: %s", raw)
		}
	}
	if raw, ok := m["expect"]; ok {
		c.Expect = raw
	}
	if raw, ok := m["error"]; ok {
		if err := json.Unmarshal(raw, &c.Error); err != nil || c.Error == "" {
			return nil, fmt.Errorf("error is not the non-empty text the refusal must hold: %s", raw)
		}
		if c.As != "" || c.Expect != nil {
			return nil, errors.New("error goes with neither as nor expect: a refused call has no result")
		}
	}
	return c, nil
}

// refForm is a string of the arguments that refers to a bound result:
// "$<as>", or "$<as>.<path>".
var refForm = regexp.MustCompile(`^\$([a-z][a-z0-9_]*)((?:\.[^.]+)*)$`)

// substitute returns the arguments with every string of refForm replaced
// by the value it refers to among bound.
func substitute(args json.RawMessage, bound map[string]json.RawMessage) (json.RawMessage, error) {
	v, err := decodeAny(args)
	if err != nil {
		return nil, err
	}
	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				x[k] = r
			}
		case []any:
			for i, e := range x {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				x[i] = r
			}
		case string:
			sm := refForm.FindStringSubmatch(x)
			if sm == nil {
				return x, nil
			}
			return lookupBound(x, sm[1], sm[2], bound)
		}
		return v, nil
	}
	out, err := walk(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// lookupBound returns the value the reference ref names: the result bound
// as name, or the value at path (".<key or index>..." or "") in it.
func lookupBound(ref, name, path string, bound map[string]json.RawMessage) (any, error) {
	raw, ok := bound[name]
	if !ok {
		return nil, fmt.Errorf("%s: no call before it is bound as %q", ref, name)
	}
	r, err := decodeAny(raw)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return r, nil
	}
	for _, step := range strings.Split(path[1:], ".") {
		switch c := r.(type) {
		case map[string]any:
			e, ok := c[step]
			if !ok {
				return nil, fmt.Errorf("%s: the result of %s has no key %q", ref, name, step)
			}
			r = e
		case []any:
			i, err := strconv.Atoi(step)
			if err != nil || i < 0 || i >= len(c) {
				return nil, fmt.Errorf("%s: the result of %s has no element %q", ref, name, step)
			}
			r = c[i]
		default:
			return nil, fmt.Errorf("%s: the result of %s has nothing under %q", ref, name, step)
		}
	}
	return r, nil
}

// inlineForm is a reference to a bound result inside a string of a client
// line: "${<as>}" or "${<as>.<path>}", the path without a closing brace.
var inlineForm = regexp.MustCompile(`\$\{([a-z][a-z0-9_]*)((?:\.[^.{}]+)*)\}`)

// interpolate returns the client line line with every reference of
// inlineForm inside its strings replaced by the value it names among
// bound: a string as it is, any other value as its JSON. A reference to a
// name bound to nothing, or to a path its result does not have, is left
// as it is. A line without a reference, or before any call was bound, is
// returned unchanged.
func interpolate(line string, bound map[string]json.RawMessage) (string, error) {
	if len(bound) == 0 || !inlineForm.MatchString(line) {
		return line, nil
	}
	v, err := decodeAny([]byte(line))
	if err != nil {
		return "", err
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				x[k] = walk(e)
			}
		case []any:
			for i, e := range x {
				x[i] = walk(e)
			}
		case string:
			return inlineForm.ReplaceAllStringFunc(x, func(ref string) string {
				sm := inlineForm.FindStringSubmatch(ref)
				r, err := lookupBound(ref, sm[1], sm[2], bound)
				if err != nil {
					return ref
				}
				if s, ok := r.(string); ok {
					return s
				}
				b, err := json.Marshal(r)
				if err != nil {
					return ref
				}
				return string(b)
			})
		}
		return v
	}
	b, err := json.Marshal(walk(v))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodeAny decodes one JSON value, its numbers kept as they are written.
func decodeAny(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// callTool runs the mcp directive of l, and reports the failure's exit
// code when it fails.
func (f *fake) callTool(tr *Transcript, l Line) (int, bool) {
	c := l.Call
	if f.name != harness.Claude {
		return f.fail("%s:%d: the mcp directive is fake-claude's; fake-%s has no --mcp-config", tr.Name, l.N, f.name), true
	}
	args, err := substitute(c.Arguments, f.bound)
	if err != nil {
		return f.fail("%s:%d: the arguments of %s: %v", tr.Name, l.N, c.Tool, err), true
	}
	s, err := f.mcpServer(c.Server)
	if err != nil {
		return f.fail("%s:%d: the MCP server %s: %v", tr.Name, l.N, c.Server, err), true
	}
	res, err := s.call(c.Tool, args, mcpCallTimeout())
	if err != nil {
		return f.fail("%s:%d: calling %s of %s: %v", tr.Name, l.N, c.Tool, c.Server, err), true
	}
	switch {
	case c.Error != "" && !res.isError:
		return f.fail("%s:%d: the tool %s was not refused, which the directive expects (%q): %s",
			tr.Name, l.N, c.Tool, c.Error, res.value), true
	case c.Error != "" && !strings.Contains(res.text, c.Error):
		return f.fail("%s:%d: the refusal of %s does not say %q: %s", tr.Name, l.N, c.Tool, c.Error, res.text), true
	case c.Error != "":
		return 0, false
	case res.isError:
		return f.fail("%s:%d: the tool %s failed: %s", tr.Name, l.N, c.Tool, res.text), true
	}
	if c.Expect != nil {
		expect, err := substitute(c.Expect, f.bound)
		if err != nil {
			return f.fail("%s:%d: the expect of %s: %v", tr.Name, l.N, c.Tool, err), true
		}
		if err := NewBinder().MatchSubset(expect, res.value); err != nil {
			return f.fail("%s:%d: the result of %s does not match expect: %v\n  want %s\n  got  %s",
				tr.Name, l.N, c.Tool, err, expect, res.value), true
		}
	}
	if c.As != "" {
		f.bound[c.As] = res.value
	}
	return 0, false
}

// mcpCallTimeout is the bound of a tools/call: MCP_TOOL_TIMEOUT when it
// is a positive number of milliseconds, as claude takes it, else
// mcpCallWait.
func mcpCallTimeout() time.Duration {
	if ms, err := strconv.ParseInt(os.Getenv(mcpTimeoutVar), 10, 64); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return mcpCallWait
}

// mcpServer returns the running server of this name, started and
// initialized at its first use.
func (f *fake) mcpServer(name string) (*mcpClient, error) {
	if s := f.servers[name]; s != nil {
		return s, nil
	}
	cfg, err := findMCPServer(f.args, name)
	if err != nil {
		return nil, err
	}
	s, err := startMCP(name, cfg, f.stderr)
	if err != nil {
		return nil, err
	}
	if f.servers == nil {
		f.servers = map[string]*mcpClient{}
	}
	f.servers[name] = s
	if err := s.handshake(); err != nil {
		return nil, err
	}
	return s, nil
}

// endMCP ends every server the fake started, as claude ends its servers.
func (f *fake) endMCP() {
	for _, s := range f.servers {
		s.stop()
	}
	f.servers = nil
}

// mcpServerConfig is one server of a --mcp-config file.
type mcpServerConfig struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// findMCPServer reads the --mcp-config files args name, in their order,
// and returns the server name of the first that has it.
func findMCPServer(args []string, name string) (mcpServerConfig, error) {
	var paths []string
	for i := 0; i < len(args); i++ {
		if p, ok := strings.CutPrefix(args[i], "--mcp-config="); ok {
			paths = append(paths, p)
		} else if args[i] == "--mcp-config" && i+1 < len(args) {
			paths = append(paths, args[i+1])
			i++
		}
	}
	if len(paths) == 0 {
		return mcpServerConfig{}, errors.New("no --mcp-config on the argv")
	}
	for _, p := range paths {
		b, err := readBounded(p, maxMCPConfig)
		if err != nil {
			return mcpServerConfig{}, err
		}
		var cfg struct {
			MCPServers map[string]mcpServerConfig `json:"mcpServers"`
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			return mcpServerConfig{}, fmt.Errorf("%s: %v", p, err)
		}
		if s, ok := cfg.MCPServers[name]; ok {
			if s.Type != "" && s.Type != "stdio" {
				return mcpServerConfig{}, fmt.Errorf("%s: the server %s is of the type %q, not stdio", p, name, s.Type)
			}
			if s.Command == "" {
				return mcpServerConfig{}, fmt.Errorf("%s: the server %s has no command", p, name)
			}
			return s, nil
		}
	}
	return mcpServerConfig{}, fmt.Errorf("no server %s in %s", name, strings.Join(paths, ", "))
}

// readBounded reads the file at path, refusing one longer than max
// bytes.
func readBounded(path string, max int64) ([]byte, error) {
	fl, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fl.Close()
	b, err := io.ReadAll(io.LimitReader(fl, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s: longer than %d bytes", path, max)
	}
	return b, nil
}

// mcpClient is one MCP server fake-claude started, and its end of the
// conversation with it. It is used by the fake's one goroutine; only the
// reader of the server's output runs beside it.
type mcpClient struct {
	name   string
	cmd    *exec.Cmd
	stdin  *os.File
	lines  chan []byte   // the server's output, a line each; closed at its end
	exited chan struct{} // closed once the process has been waited for
	tools  map[string]bool
	next   int
	stderr io.Writer
}

// startMCP starts the server of cfg with the fake's environment and the
// config's env over it, its stderr on the fake's.
func startMCP(name string, cfg mcpServerConfig, stderr io.Writer) (*mcpClient, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = os.Environ()
	for k, v := range cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, stderr
	err = cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, err
	}
	c := &mcpClient{
		name: name, cmd: cmd, stdin: inW, stderr: stderr,
		lines: make(chan []byte, 16), exited: make(chan struct{}),
	}
	go func() {
		defer outR.Close()
		defer close(c.lines)
		lr := harness.NewLineReader(outR, harness.MaxLine)
		for {
			raw, err := lr.Next()
			if err != nil {
				return
			}
			c.lines <- append([]byte(nil), raw...)
		}
	}()
	go func() {
		cmd.Wait()
		close(c.exited)
	}()
	return c, nil
}

// rpcReply is a JSON-RPC response of the server.
type rpcReply struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// send writes one message to the server, failing when the write has not
// ended by deadline: the server's stdin is a pipe, which a server that
// stops reading fills.
func (c *mcpClient) send(msg map[string]any, deadline time.Time) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if err := c.stdin.SetWriteDeadline(deadline); err != nil {
		return err
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// request sends a request with id and waits for its response, passing
// over the notifications and requests of the server; writing the request
// and waiting for the response take at most wait together.
func (c *mcpClient) request(id any, method string, params any, wait time.Duration) (rpcReply, error) {
	deadline := time.Now().Add(wait)
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.send(msg, deadline); errors.Is(err, os.ErrDeadlineExceeded) {
		return rpcReply{}, fmt.Errorf("%s: the server did not take the request within %v", method, wait)
	} else if err != nil {
		return rpcReply{}, fmt.Errorf("%s: writing to the server: %v", method, err)
	}
	want, _ := json.Marshal(id)
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	for {
		select {
		case raw, ok := <-c.lines:
			if !ok {
				return rpcReply{}, fmt.Errorf("%s: the server ended its output before it answered", method)
			}
			var r rpcReply
			if err := json.Unmarshal(raw, &r); err != nil {
				return rpcReply{}, fmt.Errorf("%s: the server wrote a line that is no JSON-RPC message: %.200s", method, raw)
			}
			if r.Method != "" || !bytes.Equal(bytes.TrimSpace(r.ID), want) {
				continue
			}
			return r, nil
		case <-t.C:
			return rpcReply{}, fmt.Errorf("%s: no answer within %v", method, wait)
		}
	}
}

// handshake opens the session as claude does and lists the tools.
func (c *mcpClient) handshake() error {
	r, err := c.request("server-discover-probe-1", "server/discover", map[string]any{
		"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": discoverVersion},
	}, mcpHandshakeWait)
	if err != nil {
		return err
	}
	if r.Error == nil || r.Error.Code != codeMethodNotFound {
		return fmt.Errorf("server/discover was answered with %s%v, not refused with %d", r.Result, r.Error, codeMethodNotFound)
	}
	r, err = c.request(0, "initialize", map[string]any{
		"protocolVersion": claudeMCP,
		"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
		"clientInfo":      map[string]any{"name": "claude-code", "title": "Claude Code", "version": "2.1.336"},
	}, mcpHandshakeWait)
	if err != nil {
		return err
	}
	if r.Error != nil {
		return fmt.Errorf("initialize: %d %s", r.Error.Code, r.Error.Message)
	}
	if err := c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, time.Now().Add(mcpHandshakeWait)); err != nil {
		return err
	}
	r, err = c.request(1, "tools/list", nil, mcpHandshakeWait)
	if err != nil {
		return err
	}
	if r.Error != nil {
		return fmt.Errorf("tools/list: %d %s", r.Error.Code, r.Error.Message)
	}
	var list struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(r.Result, &list); err != nil {
		return fmt.Errorf("tools/list: %v", err)
	}
	c.tools = map[string]bool{}
	for _, t := range list.Tools {
		c.tools[t.Name] = true
	}
	c.next = 2
	return nil
}

// toolResult is what a tools/call returned: value is its
// structuredContent, or its text as a JSON string without one.
type toolResult struct {
	value   json.RawMessage
	text    string
	isError bool
}

// call calls the tool with the arguments and waits at most wait.
func (c *mcpClient) call(tool string, args json.RawMessage, wait time.Duration) (toolResult, error) {
	if !c.tools[tool] {
		return toolResult{}, fmt.Errorf("tools/list does not list %s", tool)
	}
	id := c.next
	c.next++
	r, err := c.request(id, "tools/call", map[string]any{
		"name": tool, "arguments": args,
		"_meta": map[string]any{"claudecode/toolUseId": fmt.Sprintf("toolu_fake_%d", id), "progressToken": id},
	}, wait)
	if err != nil {
		return toolResult{}, err
	}
	if r.Error != nil {
		return toolResult{}, fmt.Errorf("tools/call: %d %s", r.Error.Code, r.Error.Message)
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil {
		return toolResult{}, fmt.Errorf("tools/call: %v", err)
	}
	out := toolResult{isError: res.IsError}
	for _, ct := range res.Content {
		if ct.Type == "text" {
			out.text += ct.Text
		}
	}
	out.value = res.StructuredContent
	if len(bytes.TrimSpace(out.value)) == 0 || bytes.Equal(bytes.TrimSpace(out.value), []byte("null")) {
		out.value, _ = json.Marshal(out.text)
	}
	return out, nil
}

// stop ends the server as claude does: SIGINT, then SIGKILL after
// mcpStopWait. Its stdin stays open until then, so that it is the signal
// that ends it, not the end of its input.
func (c *mcpClient) stop() {
	c.cmd.Process.Signal(os.Interrupt)
	select {
	case <-c.exited:
	case <-time.After(mcpStopWait):
		fmt.Fprintf(c.stderr, "fake-claude: the MCP server %s did not exit within %v of its SIGINT; killed\n", c.name, mcpStopWait)
		c.cmd.Process.Kill()
		<-c.exited
	}
	c.stdin.Close()
}
