// Package mcp is the stdio MCP server of devtools ai (section 3 of
// docs/ai-plan.md, "How the harness reaches the devtools tools"): JSON-RPC
// 2.0 over newline-delimited JSON on a reader and a writer, the process's
// standard input and output. It knows the protocol and nothing of the
// tools: Server.Tools lists them and Server.Handle runs one call. It
// imports the standard library only (import rule 17).
//
// What both harnesses expect of it was recorded in P0 (docs/ai-p0-results.md,
// "Stdio MCP injection"):
//
//   - Both first send server/discover (protocol 2026-07-28) and fall back to
//     initialize only after a JSON-RPC error. Every request whose method the
//     server does not know, server/discover among them, is answered with
//     -32601 and its own id, whether that id is a string (Claude Code) or an
//     integer (Codex); silence would stall the harness. A notification is
//     never answered.
//   - initialize is answered with the client's protocolVersion when it is
//     one of Versions (Claude Code asks for 2025-11-25, Codex for
//     2025-06-18), else with the newest of them.
//   - A call that timed out or was interrupted is cancelled with
//     notifications/cancelled{requestId}: its ctx ends, and no response is
//     sent for it, however it ends.
//   - Both add _meta to tools/call (Codex its thread and turn, Claude Code
//     its tool use id). It is handed to Handle for logging and is never
//     taken as the caller's identity.
//   - Codex's requests carry no "jsonrpc" member; a message without one is
//     taken as 2.0, and only one that names another version is refused.
//
// The bounds and the order of things:
//
//   - A line is at most Server.MaxLine bytes (MaxLine, 4 MiB, by default).
//     A longer one is read to its end and dropped without being parsed, it
//     is answered with -32600 and a null id, since its id was never read,
//     and the server goes on with the next line. Memory is bounded by the
//     longest line taken, whatever the client writes.
//   - A line that is not JSON is answered with -32700; JSON that is no
//     request, notification or response (not an object, no method and no
//     result or error, a method or jsonrpc that is not a string, an id
//     that is neither a string, a number nor null) with -32600, with its
//     id when it has a valid one and null otherwise. Only a notification
//     and a response go unanswered: the server sends no request, so a
//     response matches nothing and is dropped.
//   - tools/call runs on a goroutine of its own, with a ctx of its own, so
//     calls run concurrently and a slow one holds up nothing; at most
//     maxCalls handlers run at once, a cancelled one counted until it has
//     returned, and one more call is refused with -32603. Every other
//     request is answered in the order read.
//   - Each response is one line, written whole by one writer goroutine, so
//     the answers of concurrent calls never interleave. No lock is held
//     while a response is written, and nothing waits for a write that does
//     not end (a client that stopped reading) longer than the bounds
//     below: the write is left behind, blocked, until the process exits.
//     The one exception is the read loop's own answers: while one waits
//     for a client that reads nothing, the lines after it, and the end of
//     the input, are not read, as reading on would hold every line in
//     memory; the end of ctx still ends Serve, and a client that exits
//     closes its end of the output, which fails the write.
//   - Serve returns at the end of its reader (EOF), once the calls in
//     flight have answered or, after EOFGrace, been cancelled, and their
//     answers have been written, at most stopWait more for each of the two;
//     and when its ctx ends, at once, with every call cancelled, nothing
//     written after, and at most stopWait for the calls to return. The
//     caller turns SIGINT and SIGTERM into the end of ctx (Claude Code ends
//     its servers with SIGINT, not EOF).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// Versions are the protocol versions the server speaks, newest first.
var Versions = []string{"2025-11-25", "2025-06-18"}

// The JSON-RPC error codes the server answers with.
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
)

// The bounds of a Server.
const (
	// MaxLine is the longest line read when Server.MaxLine is 0.
	MaxLine = 4 << 20
	// EOFGrace is how long the calls in flight at the end of the input
	// may still run when Server.EOFGrace is 0.
	EOFGrace = 5 * time.Second
	// maxCalls bounds the tools/call requests in flight at once.
	maxCalls = 64
	// maxMetaLog bounds how much of a call's _meta goes to the log.
	maxMetaLog = 512
	// stopWait bounds how long Serve waits, once its ctx has ended or the
	// calls left at EOF have been cancelled, for them to return, and at
	// EOF for the last answers to be written; a call that does not keep to
	// its ctx is left behind, and nothing it answers is written, and so is
	// a write the client does not read.
	stopWait = 2 * time.Second
)

// ErrInvalidParams marks an error of Handle that is the caller's: the
// arguments do not fit the tool's input. Such an error is answered with
// -32602 and its text; every other error of Handle is a result with
// isError set, which the model reads.
var ErrInvalidParams = errors.New("invalid params")

// Tool is one tool as tools/list lists it.
type Tool struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema json.RawMessage  `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolAnnotations are the hints of a tool. They are hints only: a client
// may show them, never rely on them.
type ToolAnnotations struct {
	Title          string `json:"title,omitempty"`
	ReadOnlyHint   bool   `json:"readOnlyHint,omitempty"`
	IdempotentHint bool   `json:"idempotentHint,omitempty"`
	// OpenWorldHint is false for a tool that reaches nothing outside this
	// machine; nil leaves it out.
	OpenWorldHint *bool `json:"openWorldHint,omitempty"`
}

// Call is one tools/call as Handle gets it.
type Call struct {
	// ID is the JSON text of the request's id, for the log.
	ID   string
	Name string
	// Arguments is the arguments object as the client sent it; {} when
	// it sent none.
	Arguments json.RawMessage
	// Meta is the _meta the client added, nil without one. It attributes
	// a call in the log; it is the client's word and never an identity.
	Meta json.RawMessage
}

// Result is what a call returns: Text is the text content the model reads,
// Structured, when not nil, the structuredContent, which must marshal to
// a JSON object. IsError marks the failure of a tool, which the model reads
// as its result.
type Result struct {
	Text       string
	Structured any
	IsError    bool
}

// Server serves the tools over one reader and one writer. The zero value
// of each field but Tools and Handle has a default; a Server serves one
// Serve at a time.
type Server struct {
	// Name and Version are the serverInfo of initialize.
	Name, Version string
	// Instructions, when not "", go to the client with initialize.
	Instructions string
	// Tools are the tools listed; a call of a name not among them is
	// refused with -32602 before Handle is asked.
	Tools []Tool
	// Handle runs one call. ctx ends when the call is cancelled, or when
	// Serve stops; Handle is called concurrently.
	Handle func(ctx context.Context, c Call) (Result, error)
	// Log, when not nil, gets one line for each thing worth knowing
	// afterwards: a call with its _meta, a line refused, a write failed.
	Log func(format string, args ...any)
	// MaxLine bounds a line; 0 is MaxLine.
	MaxLine int
	// EOFGrace bounds the calls in flight after EOF; 0 is EOFGrace.
	EOFGrace time.Duration
}

// The JSON-RPC messages.
type (
	response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *rpcError       `json:"error,omitempty"`
	}
	rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	callResult struct {
		Content           []content `json:"content"`
		StructuredContent any       `json:"structuredContent,omitempty"`
		IsError           bool      `json:"isError"`
	}
)

var nullID = json.RawMessage("null")

// session is the state of one Serve.
type session struct {
	s     *Server
	ctx   context.Context
	stop  context.CancelFunc
	tools map[string]bool

	// out hands each response, one encoded line, to the writer goroutine,
	// the only one that writes Serve's writer, in the order handed over;
	// it is unbuffered, so a response handed over has been taken. finish
	// tells the writer that nothing more comes, and written is closed when
	// it has returned. A sender gives up when ctx ends, and the writer
	// writes nothing once it has.
	out     chan []byte
	finish  chan struct{}
	written chan struct{}

	// mu guards calls, the calls that may still be answered, by the JSON
	// text of their id, and running, the handlers that have not returned,
	// cancelled or not, which maxCalls bounds. It is never held across a
	// write or a call of Handle.
	mu      sync.Mutex
	calls   map[string]*inflight
	running int
	wg      sync.WaitGroup
}

// inflight is one call in flight; cancelled is set, under session.mu, by
// notifications/cancelled or the end of Serve, and from then on nothing is
// answered for it.
type inflight struct {
	cancel    context.CancelFunc
	cancelled bool
}

// line is one line the reader read: its bytes, or overlong when it was
// longer than the bound and dropped, or err at the end.
type line struct {
	b        []byte
	overlong bool
	err      error
}

// Serve reads requests from r and answers on w until r ends or ctx does.
// It returns nil at the end of r and ctx's error when ctx ended first; a
// read error other than EOF is returned too. Write errors are logged, not
// returned: a client that stopped reading still has its calls cancelled
// by EOF or by ctx.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ss := &session{s: s, ctx: ctx, stop: stop, tools: map[string]bool{}, calls: map[string]*inflight{},
		out: make(chan []byte), finish: make(chan struct{}), written: make(chan struct{})}
	for _, t := range s.Tools {
		ss.tools[t.Name] = true
	}
	go ss.writer(w)
	maxLine := s.MaxLine
	if maxLine <= 0 {
		maxLine = MaxLine
	}
	// The reader runs on its own, so that the end of ctx is seen while a
	// read blocks; it hands over one line at a time and stops at the first
	// error. It is left blocked in its read when ctx ends first, which
	// costs one goroutine until the process exits.
	lines := make(chan line)
	go func() {
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			l := readLine(br, maxLine)
			select {
			case lines <- l:
			case <-ctx.Done():
				return
			}
			if l.err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ss.shutdown()
		case l := <-lines:
			switch {
			case l.overlong:
				ss.logf("a line longer than %d bytes was dropped", maxLine)
				ss.reply(nullID, nil, &rpcError{CodeInvalidRequest, fmt.Sprintf("a message longer than %d bytes was dropped", maxLine)})
			case len(l.b) > 0:
				ss.handle(l.b)
			}
			if l.err != nil {
				ss.drain()
				ss.flush()
				if errors.Is(l.err, io.EOF) {
					return nil
				}
				return l.err
			}
		}
	}
}

// readLine reads one line of at most max bytes, its newline dropped. A
// longer line is read to its end and dropped, overlong set; a last line
// without a newline is returned with the read's error.
func readLine(br *bufio.Reader, max int) line {
	var buf []byte
	overlong := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !overlong {
			if len(buf)+len(chunk) > max+1 { // +1: the newline
				overlong, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if overlong {
			return line{overlong: true, err: err}
		}
		buf = bytes.TrimSuffix(buf, []byte("\n"))
		buf = bytes.TrimSuffix(buf, []byte("\r"))
		return line{b: buf, err: err}
	}
}

// drain waits, after EOF, for the calls in flight to answer, at most
// EOFGrace, or until ctx ends; then it cancels the rest and waits for them
// to return, at most stopWait.
func (ss *session) drain() {
	grace := ss.s.EOFGrace
	if grace <= 0 {
		grace = EOFGrace
	}
	done := make(chan struct{})
	go func() { ss.wg.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-time.After(grace):
	case <-ss.ctx.Done():
	}
	ss.logf("input ended; cancelling the calls still running")
	ss.cancelAll()
	select {
	case <-done:
	case <-time.After(stopWait):
	}
}

// flush, after drain, waits for the writer to write what it was handed,
// at most stopWait: every answer of a call that returned was handed over
// before the call counted as done. A write the client does not read is
// left behind.
func (ss *session) flush() {
	close(ss.finish)
	select {
	case <-ss.written:
	case <-time.After(stopWait):
		ss.logf("the client does not read the last answers; they are dropped")
	}
}

// cancelAll cancels every call that may still be answered; none of them
// is answered from now on.
func (ss *session) cancelAll() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	for _, c := range ss.calls {
		c.cancelled = true
		c.cancel()
	}
}

// shutdown is the end of Serve's ctx: nothing is written from now on (the
// writer and every sender see ctx's end), every call is cancelled, and the
// calls get stopWait to return.
func (ss *session) shutdown() error {
	ss.cancelAll()
	done := make(chan struct{})
	go func() { ss.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(stopWait):
	}
	return ss.ctx.Err()
}

func (ss *session) logf(format string, args ...any) {
	if ss.s.Log != nil {
		ss.s.Log(format, args...)
	}
}

// writer writes the lines handed to it on out, one Write each, until
// finish or the end of ctx. After a failed write it writes nothing more,
// but goes on taking lines, so that no sender waits for it.
func (ss *session) writer(w io.Writer) {
	defer close(ss.written)
	failed := false
	for {
		select {
		case <-ss.ctx.Done():
			return
		case <-ss.finish:
			return
		case b := <-ss.out:
			if ss.ctx.Err() != nil {
				return
			}
			if failed {
				continue
			}
			if _, err := w.Write(b); err != nil {
				failed = true
				ss.logf("writing a response failed, none is written from now on: %v", err)
			}
		}
	}
}

// write hands one message, as one line, to the writer. It waits for the
// writer to take it, which a write the client does not read holds up, or
// for the end of ctx, after which nothing is written.
func (ss *session) write(v any) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		ss.logf("a response could not be encoded: %v", err)
		return
	}
	select {
	case ss.out <- b.Bytes():
	case <-ss.ctx.Done():
	}
}

// reply answers the request id with a result or an error.
func (ss *session) reply(id json.RawMessage, result any, e *rpcError) {
	ss.write(response{JSONRPC: "2.0", ID: id, Result: result, Error: e})
}

// validID reports whether id is one JSON-RPC allows: a string, a number
// or null.
func validID(id json.RawMessage) bool {
	switch c := id[0]; {
	case c == '"', c == '-', c >= '0' && c <= '9':
		return true
	case bytes.Equal(id, nullID):
		return true
	}
	return false
}

// idKey is the key of a request id among the calls in flight: its JSON
// text without the spaces around it, the same for the id of a request and
// the requestId of its cancellation as both harnesses write them.
func idKey(id json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, id); err != nil {
		return string(id)
	}
	return b.String()
}

// handle acts on one line: first whether it is JSON at all (-32700), then
// whether it is a request, a notification or a response (-32600).
func (ss *session) handle(b []byte) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return
	}
	if err := json.Unmarshal(b, new(json.RawMessage)); err != nil {
		ss.logf("a line that is not JSON was refused: %v", err)
		ss.reply(nullID, nil, &rpcError{CodeParse, "parse error: " + err.Error()})
		return
	}
	invalid := func(id json.RawMessage, text string) {
		ss.logf("an invalid request was refused: %s", text)
		ss.reply(id, nil, &rpcError{CodeInvalidRequest, "invalid request: " + text})
	}
	switch b[0] {
	case '{':
	case '[':
		invalid(nullID, "batches are not supported")
		return
	default:
		invalid(nullID, "a message must be a JSON object")
		return
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil { // valid JSON, an object: never
		invalid(nullID, err.Error())
		return
	}
	id, hasID := m["id"]
	if hasID && !validID(id) {
		invalid(nullID, "an id must be a string, a number or null")
		return
	}
	replyID := nullID
	if hasID {
		replyID = id
	}
	rawMethod, hasMethod := m["method"]
	if !hasMethod {
		// A response to a request of the server's: it sends none, so
		// there is nothing to match it to, and it is dropped. Anything
		// else without a method is no message.
		_, hasResult := m["result"]
		_, hasError := m["error"]
		if hasID && (hasResult || hasError) {
			ss.logf("a response to no request was dropped: id %s", id)
			return
		}
		invalid(replyID, "a request needs a method")
		return
	}
	var method string
	if json.Unmarshal(rawMethod, &method) != nil {
		invalid(replyID, "the method must be a string")
		return
	}
	if v, ok := m["jsonrpc"]; ok {
		var version string
		if json.Unmarshal(v, &version) != nil || version != "2.0" {
			invalid(replyID, "jsonrpc must be 2.0")
			return
		}
	}
	if !hasID {
		ss.notification(method, m["params"])
		return
	}
	ss.request(id, method, m["params"])
}

// notification acts on a notification; none is ever answered.
func (ss *session) notification(method string, params json.RawMessage) {
	switch method {
	case "notifications/initialized":
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
			Reason    string          `json:"reason"`
		}
		if json.Unmarshal(params, &p) != nil || p.RequestID == nil {
			ss.logf("a cancellation without a requestId was dropped")
			return
		}
		// The call leaves calls, so that its id may come again, but it
		// stays among the running until its handler has returned.
		key := idKey(p.RequestID)
		ss.mu.Lock()
		c := ss.calls[key]
		if c != nil {
			c.cancelled = true
			c.cancel()
			delete(ss.calls, key)
		}
		ss.mu.Unlock()
		if c != nil {
			ss.logf("call %s cancelled by the client: %q", key, p.Reason)
		}
	default:
		ss.logf("notification %q ignored", method)
	}
}

// request answers a request, or starts the call it asks for.
func (ss *session) request(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(params) > 0 && json.Unmarshal(params, &p) != nil {
			ss.reply(id, nil, &rpcError{CodeInvalidParams, "initialize: params must be an object"})
			return
		}
		version := Versions[0]
		for _, v := range Versions {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		res := map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": ss.s.Name, "version": ss.s.Version},
		}
		if ss.s.Instructions != "" {
			res["instructions"] = ss.s.Instructions
		}
		ss.reply(id, res, nil)
	case "ping":
		ss.reply(id, struct{}{}, nil)
	case "tools/list":
		tools := ss.s.Tools
		if tools == nil {
			tools = []Tool{}
		}
		ss.reply(id, map[string]any{"tools": tools}, nil)
	case "tools/call":
		ss.call(id, params)
	default:
		ss.reply(id, nil, &rpcError{CodeMethodNotFound, "method not found: " + method})
	}
}

// call checks a tools/call and runs it on a goroutine of its own.
func (ss *session) call(id json.RawMessage, params json.RawMessage) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(params, &p); err != nil || params == nil {
		ss.reply(id, nil, &rpcError{CodeInvalidParams, "tools/call: params must be an object with a name"})
		return
	}
	if !ss.tools[p.Name] {
		ss.reply(id, nil, &rpcError{CodeInvalidParams, fmt.Sprintf("tools/call: no tool %q", p.Name)})
		return
	}
	args := bytes.TrimSpace(p.Arguments)
	switch {
	case len(args) == 0, bytes.Equal(args, nullID):
		args = json.RawMessage("{}")
	case args[0] != '{':
		ss.reply(id, nil, &rpcError{CodeInvalidParams, "tools/call: arguments must be an object"})
		return
	}
	key := idKey(id)
	ctx, cancel := context.WithCancel(ss.ctx)
	c := &inflight{cancel: cancel}
	ss.mu.Lock()
	switch {
	case ss.calls[key] != nil:
		ss.mu.Unlock()
		cancel()
		ss.reply(id, nil, &rpcError{CodeInvalidRequest, "a call with the id " + key + " is still running"})
		return
	case ss.running >= maxCalls:
		ss.mu.Unlock()
		cancel()
		ss.reply(id, nil, &rpcError{CodeInternal, fmt.Sprintf("more than %d calls at once", maxCalls)})
		return
	}
	ss.calls[key] = c
	ss.running++
	ss.wg.Add(1)
	ss.mu.Unlock()

	meta := p.Meta
	if len(meta) > maxMetaLog {
		meta = append(meta[:maxMetaLog:maxMetaLog], "…"...)
	}
	ss.logf("call %s: %s, _meta %s", key, p.Name, meta)
	go func() {
		defer ss.wg.Done()
		defer cancel()
		res, err := ss.handleCall(ctx, Call{ID: key, Name: p.Name, Arguments: args, Meta: p.Meta})
		var (
			out any
			e   *rpcError
		)
		switch {
		case errors.Is(err, ErrInvalidParams):
			e = &rpcError{CodeInvalidParams, err.Error()}
		case err != nil:
			out = callResult{Content: []content{{Type: "text", Text: err.Error()}}, IsError: true}
		default:
			out = callResult{Content: []content{{Type: "text", Text: res.Text}}, StructuredContent: res.Structured, IsError: res.IsError}
		}
		// The decision is one step under mu, the write after it: a
		// cancellation read before the decision means no response, one
		// read after it finds the call gone, as one that crosses the
		// response on the wire would.
		ss.mu.Lock()
		ss.running--
		if ss.calls[key] == c {
			delete(ss.calls, key)
		}
		answer := !c.cancelled
		ss.mu.Unlock()
		if !answer {
			ss.logf("call %s ended after its cancellation; not answered", key)
			return
		}
		ss.reply(id, out, e)
	}()
}

// handleCall runs Handle; a panic of it is the call's failure, logged,
// and not the end of the server and of every other call with it.
func (ss *session) handleCall(ctx context.Context, c Call) (res Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			ss.logf("call %s: %s panicked: %v", c.ID, c.Name, p)
			res, err = Result{}, fmt.Errorf("the tool %s failed inside devtools", c.Name)
		}
	}()
	return ss.s.Handle(ctx, c)
}
