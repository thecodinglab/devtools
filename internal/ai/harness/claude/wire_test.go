package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// wire is a harness.Pipe a test plays the harness through by hand: frame
// writes a line to the driver's stdout, next reads the next line the
// driver wrote, and end makes the process exit. Unlike a replay it lets a
// test see when a line is written, and that one is not.
type wire struct {
	t          *testing.T
	outR, errR *io.PipeReader
	outW, errW *io.PipeWriter
	lines      chan string

	mu        sync.Mutex
	partial   []byte
	stdinShut bool
	onEOF     *int // the exit code once stdin closes, if set
	exited    bool
	exit      chan error
	// heldOut and heldErr keep stdout and stderr open after the process
	// exits, as a process it started that outlives it does; closed says
	// whether the driver closed the pipes.
	heldOut, heldErr bool
	closed           bool
}

func newWire(t *testing.T) *wire {
	w := &wire{t: t, lines: make(chan string, 256), exit: make(chan error, 1)}
	w.outR, w.outW = io.Pipe()
	w.errR, w.errW = io.Pipe()
	t.Cleanup(func() {
		w.end(-1)
		w.outW.Close()
		w.errW.Close()
	})
	return w
}

// hold keeps stdout, stderr or both open after the process exits.
func (w *wire) hold(out, err bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.heldOut, w.heldErr = out, err
}

func (w *wire) Read(b []byte) (int, error) { return w.outR.Read(b) }

func (w *wire) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stdinShut || w.exited {
		return 0, io.ErrClosedPipe
	}
	w.partial = append(w.partial, b...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		w.lines <- string(w.partial[:i])
		w.partial = w.partial[i+1:]
	}
	return len(b), nil
}

func (w *wire) CloseWrite() error {
	w.mu.Lock()
	w.stdinShut = true
	code := w.onEOF
	w.mu.Unlock()
	if code != nil {
		go w.end(*code)
	}
	return nil
}

func (w *wire) Close() error {
	w.CloseWrite()
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.outR.Close()
	w.errR.Close()
	return nil
}

// isClosed reports whether the driver closed the pipes.
func (w *wire) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *wire) Stderr() io.Reader { return w.errR }
func (w *wire) Pid() int          { return 4242 }
func (w *wire) Wait() error       { return <-w.exit }
func (w *wire) Kill() error       { w.end(-1); return nil }

// exitOnEOF makes the process exit with code once stdin closes, as claude
// does.
func (w *wire) exitOnEOF(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onEOF = &code
}

// end ends the process with an exit code; -1 is a kill. Only the first
// end counts.
func (w *wire) end(code int) {
	w.mu.Lock()
	if w.exited {
		w.mu.Unlock()
		return
	}
	w.exited = true
	heldOut, heldErr := w.heldOut, w.heldErr
	w.mu.Unlock()
	if !heldOut {
		w.outW.Close()
	}
	if !heldErr {
		w.errW.Close()
	}
	switch code {
	case 0:
		w.exit <- nil
	case -1:
		w.exit <- &harness.ExitError{Code: -1, Signal: "killed"}
	default:
		w.exit <- &harness.ExitError{Code: code}
	}
}

// frame writes harness frames to the driver's stdout, one per line.
func (w *wire) frame(frames ...string) {
	w.t.Helper()
	for _, f := range frames {
		if _, err := io.WriteString(w.outW, f+"\n"); err != nil {
			w.t.Fatalf("writing a frame to the driver: %v", err)
		}
	}
}

// stderr writes to the driver's stderr.
func (w *wire) stderr(s string) {
	w.t.Helper()
	if _, err := io.WriteString(w.errW, s); err != nil {
		w.t.Fatalf("writing stderr: %v", err)
	}
}

// next returns the next line the driver wrote, decoded.
func (w *wire) next() map[string]any {
	w.t.Helper()
	select {
	case l := <-w.lines:
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			w.t.Fatalf("the driver wrote a line that is not JSON: %q", l)
		}
		return m
	case <-time.After(5 * time.Second):
		w.t.Fatal("the driver wrote nothing")
	}
	return nil
}

// quiet fails when the driver writes a line within d.
func (w *wire) quiet(d time.Duration, why string) {
	w.t.Helper()
	select {
	case l := <-w.lines:
		w.t.Fatalf("%s, but the driver wrote %s", why, l)
	case <-time.After(d):
	}
}

type spawnFunc func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error)

func (f spawnFunc) Start(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
	return f(ctx, argv, env, dir)
}

// testDriver returns a driver whose ids are the counted UUIDs from 1000,
// clear of the recordings' own, and whose events carry a fixed time.
func testDriver() *Driver {
	return &Driver{
		Program: Program,
		IDs:     harness.CountingIDs(1000),
		Now:     func() time.Time { return harness.FakeTime },
	}
}

// initFrame is claude's answer to initialize, cut to what the driver reads.
func initFrame(requestID, version string) string {
	return fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{`+
		`"commands":[{"name":"compact","description":"Clear history but keep a summary","argumentHint":"<instructions>"}],`+
		`"models":[{"value":"haiku","supportedEffortLevels":["low","high"]}],`+
		`"account":{"tokenSource":"apiKeyHelper"},"pid":4243,"claude_code_version":%q}}}`, requestID, version)
}

// session is a Session started over a wire, and the command line and
// environment it was started with.
type session struct {
	*Session
	w         *wire
	t         *testing.T
	argv, env []string
}

// startWire starts a session over a wire and answers its initialize.
func startWire(t *testing.T, d *Driver) *session {
	t.Helper()
	return startWireWith(t, d, harness.Options{Cwd: "/w"})
}

// startWireWith starts a session with options o over a wire and answers
// its initialize.
func startWireWith(t *testing.T, d *Driver, o harness.Options) *session {
	t.Helper()
	w := newWire(t)
	type started struct {
		s   harness.Session
		err error
	}
	ch := make(chan started, 1)
	var argv, env []string
	sp := spawnFunc(func(ctx context.Context, a, e []string, dir string) (harness.Pipe, error) {
		argv, env = a, e
		return w, nil
	})
	go func() {
		s, err := d.Start(context.Background(), sp, o)
		ch <- started{s, err}
	}()
	req := w.next()
	if req["type"] != "control_request" || sub(req, "request", "subtype") != "initialize" {
		t.Fatalf("the first line is not initialize: %v", req)
	}
	w.frame(initFrame(req["request_id"].(string), TestedVersion))
	st := <-ch
	if st.err != nil {
		t.Fatal(st.err)
	}
	s := &session{Session: st.s.(*Session), w: w, t: t, argv: argv, env: env}
	if ev := s.event(); ev.Session == nil {
		t.Fatalf("the first event is %+v, not the session", ev)
	}
	return s
}

// end closes the session with a harness that exits on stdin's EOF, as
// claude does, so that Close does not wait out its grace.
func (s *session) end() {
	s.w.exitOnEOF(0)
	s.Close()
}

// event returns the next event.
func (s *session) event() harness.Event {
	s.t.Helper()
	select {
	case ev, ok := <-s.Events():
		if !ok {
			s.t.Fatal("the events ended")
		}
		return ev
	case <-time.After(5 * time.Second):
		s.t.Fatal("no event")
	}
	return harness.Event{}
}

// until returns the events up to and including the first that ok accepts.
func (s *session) until(what string, ok func(harness.Event) bool) []harness.Event {
	s.t.Helper()
	var evs []harness.Event
	for {
		select {
		case ev, open := <-s.Events():
			if !open {
				s.t.Fatalf("the events ended before %s; got %s", what, eventsText(evs))
			}
			evs = append(evs, ev)
			if ok(ev) {
				return evs
			}
		case <-time.After(5 * time.Second):
			s.t.Fatalf("no %s; got %s", what, eventsText(evs))
		}
	}
}

// rest returns every event until the channel closes.
func (s *session) rest() []harness.Event {
	s.t.Helper()
	var evs []harness.Event
	for {
		select {
		case ev, open := <-s.Events():
			if !open {
				return evs
			}
			evs = append(evs, ev)
		case <-time.After(5 * time.Second):
			s.t.Fatalf("the events did not end; got %s", eventsText(evs))
		}
	}
}

// send sends a message and returns its ref and the line the driver wrote.
func (s *session) send(text string, d harness.Delivery) (harness.TurnRef, map[string]any) {
	s.t.Helper()
	ref, err := s.Send(context.Background(), harness.Input{Text: text, Delivery: d})
	if err != nil {
		s.t.Fatal(err)
	}
	line := s.w.next()
	if line["uuid"] != string(ref) || sub(line, "message", "content") != text {
		s.t.Fatalf("Send(%q) returned %s and wrote %v", text, ref, line)
	}
	return ref, line
}

func endedTurn(ev harness.Event) bool {
	return ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded
}

func eventsText(evs []harness.Event) string {
	var b strings.Builder
	for _, ev := range evs {
		ev.At = time.Time{}
		j, _ := json.Marshal(ev)
		b.WriteString("\n  ")
		b.Write(j)
	}
	return b.String()
}

// sub returns a nested string of a decoded frame, or "".
func sub(m map[string]any, keys ...string) string {
	var v any = m
	for _, k := range keys {
		o, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = o[k]
	}
	s, _ := v.(string)
	return s
}

// memFiles is a harness.Files in memory: the file of kind is at
// /state/ai/mcp/<kind>, as the host's files are under <state>/ai/mcp/
// (section 3, Injection). err, when set, fails every write.
type memFiles struct {
	mu    sync.Mutex
	files map[string][]byte
	err   error
}

func (m *memFiles) Write(kind string, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return "", m.err
	}
	if m.files == nil {
		m.files = map[string][]byte{}
	}
	path := "/state/ai/mcp/" + kind
	if _, ok := m.files[path]; ok {
		return "", fmt.Errorf("%s written twice", path)
	}
	m.files[path] = append([]byte(nil), data...)
	return path, nil
}

// file returns what was written to path, and whether it was.
func (m *memFiles) file(path string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[path]
	return b, ok
}

// The harness frames the unit tests send, cut to what the driver reads.

func resultOK(uuids ...string) string {
	return resultFrameText("success", "completed", uuids)
}

func resultFrameText(subtype, terminal string, uuids []string) string {
	list := "null"
	if uuids != nil {
		b, _ := json.Marshal(uuids)
		list = string(b)
	}
	return fmt.Sprintf(`{"type":"result","subtype":%q,"is_error":%v,"terminal_reason":%q,"user_message_uuids":%s,`+
		`"duration_ms":1200,"total_cost_usd":0.01,"usage":{"input_tokens":3,"output_tokens":5},"result":""}`,
		subtype, subtype != "success", terminal, list)
}

func lifecycle(ref harness.TurnRef, state string) string {
	return fmt.Sprintf(`{"type":"command_lifecycle","command_uuid":%q,"state":%q}`, ref, state)
}

func toolStart(msgID, toolID, name string) string {
	return fmt.Sprintf(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}},"api_message_id":%q,"parent_tool_use_id":null}`,
		toolID, name, msgID)
}

func toolUse(msgID, toolID, name, input string) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"id":%q,"content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]},"parent_tool_use_id":null}`,
		msgID, toolID, name, input)
}

func toolResultText(toolID, content string, isError bool, structured string) string {
	c, _ := json.Marshal(content)
	return fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":%q,"type":"tool_result","content":%s,"is_error":%v}]},"parent_tool_use_id":null,"tool_use_result":%s}`,
		toolID, c, isError, structured)
}
