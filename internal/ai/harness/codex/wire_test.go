package codex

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

// wire is a harness.Pipe a test plays the app-server through by hand:
// frame writes a line to the driver's stdout, next reads the next line the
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
	exitOnEOF bool
	exited    bool
	exit      chan error
	// heldOut and heldErr make a process the harness started keep stdout
	// or stderr open after the harness exits, until Close.
	heldOut, heldErr bool
	closed           bool // Close was called
}

func newWire(t *testing.T) *wire {
	w := &wire{t: t, lines: make(chan string, 256), exit: make(chan error, 1), exitOnEOF: true}
	w.outR, w.outW = io.Pipe()
	w.errR, w.errW = io.Pipe()
	t.Cleanup(func() {
		w.end(-1)
		w.outW.Close()
		w.errW.Close()
	})
	return w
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

// CloseWrite closes stdin; Codex then exits with code 0 (P0).
func (w *wire) CloseWrite() error {
	w.mu.Lock()
	w.stdinShut = true
	exit := w.exitOnEOF
	w.mu.Unlock()
	if exit {
		go w.end(0)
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

func (w *wire) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *wire) Stderr() io.Reader { return w.errR }
func (w *wire) Pid() int          { return 4242 }
func (w *wire) Wait() error       { return <-w.exit }
func (w *wire) Kill() error       { w.end(-1); return nil }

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

// frame writes messages to the driver's stdout, one per line.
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

// message is a line the driver wrote, decoded.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params map[string]any  `json:"params"`
	Result map[string]any  `json:"result"`
	Error  map[string]any  `json:"error"`
	raw    string
}

// next returns the next line the driver wrote, decoded.
func (w *wire) next() message {
	w.t.Helper()
	select {
	case l := <-w.lines:
		var m message
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			w.t.Fatalf("the driver wrote a line that is not JSON: %q", l)
		}
		m.raw = l
		return m
	case <-time.After(5 * time.Second):
		w.t.Fatal("the driver wrote nothing")
	}
	return message{}
}

// expect returns the next line, which must be a request of method.
func (w *wire) expect(method string) message {
	w.t.Helper()
	m := w.next()
	if m.Method != method || len(m.ID) == 0 {
		w.t.Fatalf("the driver wrote %s, want a request %s", m.raw, method)
	}
	return m
}

// answer writes the response to a request of the driver's.
func (w *wire) answer(m message, result string) {
	w.t.Helper()
	w.frame(fmt.Sprintf(`{"id":%s,"result":%s}`, m.ID, result))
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

// The ids of the thread and the first turn the wire tests use.
const (
	threadID = "thread-1"
	turnOne  = "turn-1"
	turnTwo  = "turn-2"
)

// session is a Session started over a wire.
type session struct {
	*Session
	w *wire
	t *testing.T
}

// startWire starts a session over a wire: it answers initialize with
// version, takes initialized and answers the thread/start, thread/resume
// or thread/fork with threadID. It returns the session and the thread line the driver
// wrote.
func startWire(t *testing.T, d *Driver, o harness.Options) (*session, message) {
	t.Helper()
	w := newWire(t)
	type started struct {
		s   harness.Session
		err error
	}
	ch := make(chan started, 1)
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		s, err := d.Start(context.Background(), sp, o)
		ch <- started{s, err}
	}()
	w.answer(w.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	if m := w.next(); m.Method != methodInitialized || len(m.ID) != 0 {
		t.Fatalf("after initialize the driver wrote %s, want the notification initialized", m.raw)
	}
	method := methodThreadStart
	switch {
	case o.Fork:
		method = methodThreadFork
	case o.Resume != "":
		method = methodThreadResume
	}
	thread := w.expect(method)
	w.answer(thread, `{"thread":{"id":"`+threadID+`"},"model":"gpt-6-luna","reasoningEffort":null,"cwd":"/w"}`)
	st := <-ch
	if st.err != nil {
		t.Fatal(st.err)
	}
	s := &session{Session: st.s.(*Session), w: w, t: t}
	if ev := s.event(); ev.Session == nil {
		t.Fatalf("the first event is %+v, not the session", ev)
	}
	return s, thread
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

// start sends a message while no turn runs, answers its turn/start with
// turn and checks the ref Send returns. It returns the turn/start line.
func (s *session) start(text, turn string) message {
	s.t.Helper()
	type sent struct {
		ref harness.TurnRef
		err error
	}
	ch := make(chan sent, 1)
	go func() {
		ref, err := s.Send(context.Background(), harness.Input{Text: text})
		ch <- sent{ref, err}
	}()
	m := s.w.expect(methodTurnStart)
	s.w.answer(m, `{"turn":{"id":"`+turn+`","status":"inProgress","error":null,"durationMs":null}}`)
	r := <-ch
	if r.err != nil || string(r.ref) != turn {
		s.t.Fatalf("Send(%q) = %q, %v; want the turn %s", text, r.ref, r.err, turn)
	}
	return m
}

// The notifications the unit tests send, cut to what the driver reads.

func turnStarted(turn string) string {
	return fmt.Sprintf(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"status":"inProgress","error":null}}}`, threadID, turn)
}

func turnCompletedNote(turn, status string) string {
	return fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":%q,"error":null,"durationMs":1500}}}`, threadID, turn, status)
}

func itemNotification(method, turn, item string) string {
	return fmt.Sprintf(`{"method":%q,"params":{"threadId":%q,"turnId":%q,"item":%s}}`, method, threadID, turn, item)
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

// sub returns a nested value of a decoded message.
func sub(m map[string]any, keys ...string) any {
	var v any = m
	for _, k := range keys {
		o, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = o[k]
	}
	return v
}
