package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

// Session is one running claude: a harness.Session over its pipe.
//
// Four goroutines serve it. The reader reads stdout through the bounded
// line reader and handles each frame under mu, so the state of the turn
// and the order of the events follow the order of the frames. The stderr
// drainer keeps stderr in a ring of harness.StderrRing bytes and shows each
// line as a debug notice while the event queue has room. The writer is the only goroutine that writes to
// stdin, one whole line at a time, in the order the lines were queued. The
// pump hands the queued events to the harness.Emitter.
//
// The methods queue their line and their events under mu as well and then
// wait for the write only, never for the consumer of Events: events go
// into a queue that only the reader waits on, when it holds more than
// eventQueue events, so a consumer that lags slows the reading of the
// harness and not the caller of Send.
type Session struct {
	pipe   harness.Pipe
	ids    harness.IDs
	em     *harness.Emitter
	frames *harness.Frames
	stderr *harness.Ring
	initID string        // the request id of initialize
	grace  time.Duration // exitGrace, or the driver's own for the tests

	// handled counts the stdout lines handled so far, for the codec tests
	// to know when the session has taken in what the replay wrote.
	handled atomic.Int64

	emu      sync.Mutex
	econd    *sync.Cond
	evq      []harness.Event
	evClosed bool // the reader has finished; the pump closes the Emitter once evq is empty
	stopping bool // Close is ending the session; the reader no longer waits on the queue

	delivered atomic.Int64  // the events the pump has handed to the Emitter
	pumpDone  chan struct{} // closed when the pump has closed the Emitter
	skipped   int           // stderr lines not shown since the last shown one; the drainer's own

	wmu   sync.Mutex
	wcond *sync.Cond
	wq    []write
	werr  error // the first write error, or ErrClosed after stdin was closed

	mu         sync.Mutex
	info       harness.SessionInfo
	versionErr error
	cur        *turn
	pending    []pendingMsg // written messages no result has covered yet, in write order
	held       []heldMsg    // queued messages not written yet
	requests   map[string]*openRequest
	waiters    map[string]*waiter
	// interruptNext: an interrupt was sent while no turn ran but claude
	// had messages to run; the turn that starts next is interrupting.
	interruptNext bool
	lastStatus    harness.TurnStatus // how the last turn ended
	ended         bool
	approvals     int
	serial        uint64   // of the last request (ask)
	ctxUsed       int64    // the context the last message took
	lastTotal     *float64 // the last result's total_cost_usd
	// plan is claude's checklist as the plan tools' calls that succeeded
	// left it, over all the turns of the session, and planSet tells that
	// one has. A session that resumes starts without the list claude
	// carried over, so the calls on its tasks show nothing until they
	// make new ones.
	plan    []planEntry
	planSet bool
	// agents is the registry of the subagent items whose agents run on in
	// the background past their call, by the call's tool_use id, and
	// tasks maps the id of a task claude names in its task frames to that
	// tool_use id (agents.go). selfTurn is set once such an agent has
	// ended while the session holds it: claude takes the end in with a
	// turn of its own, which runs no message of the driver's (running),
	// and is cleared when any turn starts.
	agents   map[string]harness.Item
	tasks    map[string]string
	selfTurn bool
	// endedAgents holds the last snapshot of each subagent item of an
	// Agent call that has ended, by its agent's id, and resumes maps the
	// tool_use id of a call that resumed one of them and waits for it to
	// that item's id: claude runs an agent again when a SendMessage call
	// writes to it (agents.go).
	endedAgents map[string]harness.Item
	resumes     map[string]string
	// configDir is claude's configuration directory, under whose projects
	// directory it keeps the session's files (AgentTranscript).
	configDir string
	// injected names the MCP servers of Options.MCP, and mcpTold the state
	// of each that was last told in a NoticeMCPFailed, so that a server
	// that stays failed is told once, not at every turn's system/init.
	injected map[string]bool
	mcpTold  map[string]string
	// catchUp is the rendered catch-up block that goes before the text of
	// the first message written that is not a slash command, "" once it is
	// written or when there is none. It is cleared only when that message's
	// line is queued for the writer, so a Send that fails before keeps it
	// for the next message.
	catchUp string
	// limits is the last limit each rate_limit_event told, by its window
	// (rateLimitType), and limit the worst of them as last emitted
	// (onRateLimit); now is the clock that finds a window's reset passed.
	limits map[string]harness.Limit
	limit  *harness.Limit
	now    func() time.Time

	// setting holds one token, taken by a SetModel for the whole of its
	// set_model and apply_flag_settings, so that two switches never
	// interleave: the effort of one cannot land on the model of another.
	// It is a channel and not a mutex so that a caller waiting for it
	// gives up when its ctx ends.
	setting chan struct{}

	closeOnce sync.Once
	killed    atomic.Bool // the driver killed the harness; its exit is no crash
	// closing is set once Close has queued the closing of stdin: only
	// then is claude's exit code 1 after a turn that erred the EOF exit.
	closing    atomic.Bool
	done       chan struct{}
	stderrDone chan struct{}
}

var (
	_ harness.Session = (*Session)(nil)
	_ harness.Killer  = (*Session)(nil)
)

// eventQueue bounds the events the reader queues before it waits for the
// consumer.
const eventQueue = harness.EventBuffer

// noticeText bounds the text of a notice made from what claude wrote.
const noticeText = 1 << 10

// NoticeExited is the code of the error notice of a harness that ended
// unexpectedly: an exit with an error, but for code 1 after a turn that
// was interrupted or failed once the driver closed stdin, or any exit
// while a turn ran (crashed).
const NoticeExited = "exited"

// write is one line for the writer, or the closing of stdin.
type write struct {
	line       []byte
	closeWrite bool
	done       chan error // buffered; nil when nobody waits
}

// pendingMsg is a written user message no result has covered yet. item is
// its user item, emitted again with the turn it runs in when it starts one.
// ran is set when a turn of its own ended without a result listing it, so
// that the turn it runs in later gets an id of its own.
type pendingMsg struct {
	ref  string
	item harness.Item
	ran  bool
}

// waiter is a control_request of the driver's that waits for its answer.
// apply, when set, takes a success into the session's state under mu as
// the reader handles it, so that answers apply in the order claude gave
// them.
type waiter struct {
	ch    chan controlResponse
	apply func(json.RawMessage)
}

// heldMsg is a queued message the driver has not written yet. command
// and args are set on a slash command of Command (harness.Held.Command).
type heldMsg struct {
	ref     string
	in      harness.Input
	command string
	args    string
}

// openRequest is a request of claude's that waits for Answer.
type openRequest struct {
	kind      harness.RequestKind
	serial    uint64          // harness.Request.Serial
	input     json.RawMessage // can_use_tool: the tool's input
	questions []harness.Question
	decisions []string
}

func newSession(d *Driver, p harness.Pipe, o harness.Options, configDir string) *Session {
	s := &Session{
		pipe:        p,
		grace:       d.exitWait(),
		ids:         d.ids(),
		em:          harness.NewEmitter(d.Now),
		frames:      harness.NewFrames(d.Debug),
		stderr:      harness.NewRing(harness.StderrRing),
		requests:    map[string]*openRequest{},
		waiters:     map[string]*waiter{},
		pumpDone:    make(chan struct{}),
		done:        make(chan struct{}),
		stderrDone:  make(chan struct{}),
		info:        harness.SessionInfo{Harness: harness.Claude, ID: resumedID(o), Cwd: o.Cwd, Model: o.Model, Effort: o.Effort, Pid: p.Pid()},
		catchUp:     o.CatchUpText(),
		injected:    map[string]bool{},
		mcpTold:     map[string]string{},
		agents:      map[string]harness.Item{},
		tasks:       map[string]string{},
		endedAgents: map[string]harness.Item{},
		resumes:     map[string]string{},
		configDir:   configDir,
		setting:     make(chan struct{}, 1),
		now:         d.Now,
	}
	if s.now == nil {
		s.now = time.Now
	}
	for _, m := range o.MCP {
		s.injected[m.Name] = true
	}
	s.econd = sync.NewCond(&s.emu)
	s.wcond = sync.NewCond(&s.wmu)
	s.initID = s.ids()
	go s.pump()
	go s.writer()
	go s.drainStderr()
	go s.read()
	return s
}

// resumedID is the session id a session reports before its first
// system/init: the resumed session's, or "" for a new session and for a
// fork, whose id claude makes and tells only in system/init.
func resumedID(o harness.Options) string {
	if o.Fork {
		return ""
	}
	return o.Resume
}

// Events returns the session's events; the channel is closed after the
// harness has ended and every event has been delivered.
func (s *Session) Events() <-chan harness.Event { return s.em.Events() }

// Info returns what is known of the session so far.
func (s *Session) Info() harness.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// Frames returns the counts of the frames read, by kind, known and
// unknown.
func (s *Session) Frames() harness.FrameCounts { return s.frames.Counts() }

// UnknownFrames returns the unknown frames kept under DEVTOOLS_AI_DEBUG,
// one per line, or nil.
func (s *Session) UnknownFrames() []byte { return s.frames.Kept() }

// Stderr returns the newest bytes claude wrote to stderr, at most
// harness.StderrRing.
func (s *Session) Stderr() []byte { return s.stderr.Bytes() }

// Approvals counts the approvals claude asked for despite
// bypassPermissions. P0 saw none; each one is shown, never answered by the
// driver, and counted here for the debug view.
func (s *Session) Approvals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.approvals
}

// emit queues an event for the pump. It never blocks.
func (s *Session) emit(ev harness.Event) {
	s.emu.Lock()
	defer s.emu.Unlock()
	if s.evClosed {
		return
	}
	s.evq = append(s.evq, ev)
	s.econd.Broadcast()
}

func (s *Session) emitItem(it harness.Item) { s.emit(harness.Event{Item: &it}) }

// notice emits a notice whose text, from claude, is cut to noticeText bytes
// at a rune boundary.
func (s *Session) notice(level harness.NoticeLevel, code, text string) {
	if len(text) > noticeText {
		cut := noticeText
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	s.emit(harness.Event{Notice: &harness.Notice{Level: level, Code: code, Text: text}})
}

// pump hands the queued events to the Emitter, which blocks while the
// consumer lags, and closes it once the reader has finished and every
// event is out.
func (s *Session) pump() {
	defer close(s.pumpDone)
	for {
		s.emu.Lock()
		for len(s.evq) == 0 && !s.evClosed {
			s.econd.Wait()
		}
		if len(s.evq) == 0 {
			s.emu.Unlock()
			s.em.Close()
			return
		}
		batch := s.evq
		s.evq = nil
		s.econd.Broadcast()
		s.emu.Unlock()
		for _, ev := range batch {
			s.em.Emit(ev)
			s.delivered.Add(1)
		}
	}
}

// release lets go of a consumer that has gone away after Close: while the
// pump hands events out it waits, and once a whole exitGrace passes
// without one taken, it closes the Emitter, which drops the events still
// queued and ends the pump. A consumer that keeps reading gets every
// event.
func (s *Session) release() {
	last := s.delivered.Load()
	for {
		select {
		case <-s.pumpDone:
			return
		case <-time.After(s.grace):
		}
		n := s.delivered.Load()
		if n == last {
			s.em.Close()
			<-s.pumpDone
			return
		}
		last = n
	}
}

// emitStderr queues the debug notice of a line of stderr while the event
// queue has room, and drops it otherwise: stderr has no backpressure, so
// that a noisy harness cannot block on it, and the ring keeps every line.
// The first notice after dropped ones says how many were not shown.
func (s *Session) emitStderr(line string) {
	need := 1
	if s.skipped > 0 {
		need = 2
	}
	s.emu.Lock()
	room := !s.evClosed && len(s.evq)+need <= eventQueue
	s.emu.Unlock()
	if !room {
		s.skipped++
		return
	}
	if s.skipped > 0 {
		s.emit(harness.Event{Notice: &harness.Notice{
			Level: harness.NoticeDebug, Code: harness.NoticeStderr,
			Text: fmt.Sprintf("[%d lines of stderr not shown]", s.skipped),
		}})
		s.skipped = 0
	}
	s.notice(harness.NoticeDebug, harness.NoticeStderr, line)
}

// backpressure waits while the event queue is full, until Close.
func (s *Session) backpressure() {
	s.emu.Lock()
	defer s.emu.Unlock()
	for len(s.evq) >= eventQueue && !s.stopping {
		s.econd.Wait()
	}
}

// enqueue queues a line for the writer and returns the channel its write
// error arrives on. It never blocks, so it may be called under mu.
func (s *Session) enqueue(line []byte) chan error {
	return s.enqueueWrite(write{line: line, done: make(chan error, 1)})
}

func (s *Session) enqueueWrite(w write) chan error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.wq = append(s.wq, w)
	s.wcond.Broadcast()
	return w.done
}

// writer writes the queued lines to stdin, in order. After a write error,
// or once stdin is closed, every later line fails with that error.
func (s *Session) writer() {
	for {
		s.wmu.Lock()
		for len(s.wq) == 0 {
			s.wcond.Wait()
		}
		w := s.wq[0]
		s.wq = s.wq[1:]
		err := s.werr
		s.wmu.Unlock()
		if w.line == nil && !w.closeWrite {
			return // the stop marker of finish
		}
		if err == nil {
			if w.closeWrite {
				err = s.pipe.CloseWrite()
			} else {
				_, err = s.pipe.Write(w.line)
			}
			s.wmu.Lock()
			switch {
			case err != nil && s.werr == nil:
				s.werr = err
			case w.closeWrite && s.werr == nil:
				s.werr = harness.ErrClosed
			}
			s.wmu.Unlock()
		}
		if w.done != nil {
			w.done <- err
		}
	}
}

// wait waits for a queued write.
func (s *Session) wait(ctx context.Context, done chan error) error {
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("claude: writing to the harness: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// read handles every line of stdout, then finishes the session.
func (s *Session) read() {
	defer close(s.done)
	lr := harness.NewLineReader(s.pipe, 0)
	for {
		line, err := lr.Next()
		var long *harness.LineTooLongError
		if errors.As(err, &long) {
			s.notice(harness.NoticeWarn, harness.NoticeLineTooLong, err.Error())
			s.handled.Add(1)
			s.backpressure()
			continue
		}
		if err != nil {
			break
		}
		s.handle(line)
		s.handled.Add(1)
		s.backpressure()
	}
	s.finish()
}

// drainStderr keeps what claude writes to stderr in the ring and shows
// each line as a debug notice while the event queue has room (emitStderr).
// A line longer than the ring is skipped and noted in it.
func (s *Session) drainStderr() {
	defer close(s.stderrDone)
	r := s.pipe.Stderr()
	if r == nil {
		return
	}
	lr := harness.NewLineReader(r, harness.StderrRing)
	for {
		line, err := lr.Next()
		var long *harness.LineTooLongError
		if errors.As(err, &long) {
			fmt.Fprintf(s.stderr, "[%s]\n", err)
			continue
		}
		if err != nil {
			return
		}
		s.stderr.Write(line)
		s.stderr.Write([]byte{'\n'})
		s.emitStderr(string(line))
	}
}

// finish runs once stdout has ended: it waits for stderr and the exit,
// ends what is still open, tells a crash from an expected exit, and lets
// the pump close the events.
//
// Stderr and the exit are waited for in bounded steps (endWithin): a
// harness that does not close stderr and exit within exitGrace is killed,
// and the pipes are closed when a process it started still holds stderr
// exitGrace after that. The pipes are closed in the end in every case.
func (s *Session) finish() {
	var exit error
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		<-s.stderrDone
		exit = s.pipe.Wait()
	}()
	endWithin(exited, s.grace, s.kill, s.pipe)
	s.pipe.Close()

	s.mu.Lock()
	s.ended = true
	lastStatus := s.lastStatus
	if s.cur == nil && len(s.pending) > 0 {
		s.promote(0) // claude was to run it next
	}
	running := s.cur != nil
	if t := s.cur; t != nil {
		s.endCompaction(t)
		s.fold(t)
		for _, it := range t.items.EndTurn() {
			s.emitItem(it)
		}
		// The messages claude did not run end with it.
		var covers []harness.TurnRef
		for _, p := range s.pending {
			if p.ref != t.ref {
				covers = append(covers, harness.TurnRef(p.ref))
			}
		}
		// The turn fails; its error is the exit's, and NoticeExited
		// below says what happened.
		errText := ""
		if exit != nil {
			errText = exit.Error()
		}
		s.emit(harness.Event{Turn: &harness.Turn{
			ID: t.id, Ref: harness.TurnRef(t.ref), Phase: harness.TurnEnded, Covers: covers,
			Status: harness.TurnFailed, Err: errText, Exited: true,
		}})
		s.cur = nil
	}
	s.closeAgents()
	for _, id := range slices.Sorted(maps.Keys(s.requests)) {
		s.emit(harness.Event{Resolved: &harness.Resolved{ID: id}})
	}
	s.requests = map[string]*openRequest{}
	for id, w := range s.waiters {
		close(w.ch)
		delete(s.waiters, id)
	}
	s.pending, s.held = nil, nil
	switch {
	case crashed(exit, running, lastStatus, s.closing.Load(), s.killed.Load()):
		s.notice(harness.NoticeError, NoticeExited, exit.Error())
	case exit == nil && running:
		s.notice(harness.NoticeError, NoticeExited, "")
	}
	s.mu.Unlock()

	s.wmu.Lock()
	if s.werr == nil {
		s.werr = harness.ErrClosed
	}
	s.wmu.Unlock()
	s.enqueueWrite(write{}) // stops the writer after the lines before it

	s.emu.Lock()
	s.evClosed = true
	s.econd.Broadcast()
	s.emu.Unlock()
}

// crashed tells whether an exit is a crash. A harness the driver killed
// did not crash. Claude exits with code 1 on stdin EOF when its last
// result was an error: a turn that was interrupted (P0), or one that
// failed, such as an API error after the retries ran out or without a
// credential (result is_error true, terminal_reason api_error). That exit
// is expected too once the driver closed stdin (closing), unless a turn
// was still running; the failed turn already carries the error. Claude
// exiting by itself while stdin is open is a crash, whatever its last
// turn was.
func crashed(exit error, running bool, last harness.TurnStatus, closing, killed bool) bool {
	if exit == nil || killed {
		return false
	}
	var ee *harness.ExitError
	lastErred := last == harness.TurnInterrupted || last == harness.TurnFailed
	if closing && !running && lastErred && errors.As(exit, &ee) && ee.Code == 1 {
		return false
	}
	return true
}

// kill ends the harness at once; its exit is then no crash.
func (s *Session) kill() {
	s.killed.Store(true)
	s.pipe.Kill()
}

// Kill ends claude at once on purpose (harness.Killer): its exit is no
// crash, and the turn that ran ends as one the exit cut short.
func (s *Session) Kill() error {
	s.kill()
	return nil
}

// control sends a control_request and waits for its answer: the body of a
// success, or the error claude gave. apply, which may be nil, takes a
// success into the session's state as the reader handles it.
func (s *Session) control(ctx context.Context, id, subtype string, fields map[string]any, apply func(json.RawMessage)) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil, harness.ErrClosed
	}
	w, done, err := s.request(id, subtype, fields, apply)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.await(ctx, id, subtype, w, done)
}

// request registers a control_request and queues its line. mu is held.
func (s *Session) request(id, subtype string, fields map[string]any, apply func(json.RawMessage)) (*waiter, chan error, error) {
	line, err := controlRequestLine(id, subtype, fields)
	if err != nil {
		return nil, nil, err
	}
	w := &waiter{ch: make(chan controlResponse, 1), apply: apply}
	s.waiters[id] = w
	return w, s.enqueue(line), nil
}

// await waits for the write of a control_request and then for its answer.
func (s *Session) await(ctx context.Context, id, subtype string, w *waiter, done chan error) (json.RawMessage, error) {
	// A caller that gives up forgets its request, unless claude's answer
	// still changes the session's state: claude acts on the request
	// whether or not anyone waits.
	forget := func() {
		if w.apply != nil {
			return
		}
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
	}
	if err := s.wait(ctx, done); err != nil {
		forget()
		return nil, err
	}
	select {
	case r, ok := <-w.ch:
		if !ok {
			return nil, harness.ErrClosed
		}
		if r.Subtype != "success" {
			return nil, fmt.Errorf("claude: %s failed: %s", subtype, r.Error)
		}
		return r.Response, nil
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}

// Send writes a user message, or holds it (section 4, "What every driver
// does"):
//
//   - with no turn running and none to come, the message is written and
//     starts a turn, whatever its delivery;
//   - Queue during a turn holds it; the driver writes it after the result
//     that ends the running turn, one held message per turn;
//   - Steer during a turn writes it as a plain message, which claude takes
//     in after the next tool result, or runs as the next turn;
//   - Now during a turn writes it with priority "now": claude ends the
//     running turn at its next safe point and runs the message as a new
//     turn.
//
// The TurnRef is the uuid the driver sets on the message. Send returns
// once the message is written, or at once when it is held. A ctx that has
// ended already sends nothing. An error of the write, or the end of ctx
// while the line waits for the writer, is harness.ErrMaybeSent.
func (s *Session) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	return s.send(ctx, in, "", "")
}

// send is Send; command and args name the slash command of a Command, kept
// with the message while it is held (heldMsg).
func (s *Session) send(ctx context.Context, in harness.Input, command, args string) (harness.TurnRef, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !in.Delivery.Valid() {
		return "", fmt.Errorf("claude: unknown delivery %q", in.Delivery)
	}
	if in.Text == "" && len(in.Images) == 0 {
		return "", errors.New("claude: an empty message")
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return "", harness.ErrClosed
	}
	ref := s.ids()
	var done chan error
	var err error
	switch {
	case !s.busy():
		done, err = s.writeUser(ref, in)
	case in.Delivery == harness.Queue:
		s.held = append(s.held, heldMsg{ref: ref, in: in, command: command, args: args})
	default:
		priority := ""
		if in.Delivery == harness.Now {
			priority = "now"
		}
		var line []byte
		var carried bool
		line, carried, err = s.messageLine(ref, in, priority)
		if err == nil {
			it := userItem(ref, s.turnID(), in)
			s.emitItem(it)
			s.pending = append(s.pending, pendingMsg{ref: ref, item: it})
			done = s.enqueue(line)
			if carried {
				s.catchUp = ""
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if done == nil {
		return harness.TurnRef(ref), nil
	}
	return harness.TurnRef(ref), harness.MaybeSent(s.wait(ctx, done))
}

// writeUser writes a message while no turn runs: it starts the message's
// turn and emits its user item. mu is held.
func (s *Session) writeUser(ref string, in harness.Input) (chan error, error) {
	line, carried, err := s.messageLine(ref, in, "")
	if err != nil {
		return nil, err
	}
	s.startTurn(ref, ref)
	it := userItem(ref, ref, in)
	s.emitItem(it)
	s.pending = append(s.pending, pendingMsg{ref: ref, item: it})
	done := s.enqueue(line)
	if carried {
		s.catchUp = ""
	}
	return done, nil
}

// messageLine returns the line of a user message as claude gets it: with
// the pending catch-up block before its text (section 5, step 4), and
// whether it carries the block. The user item keeps the user's own text;
// the block is shown from the devtools transcript. A slash command, a
// message whose text starts with "/" (Command, or one the user typed),
// goes without the block: claude reads a command only at the start of
// the text, so the block would make it a prompt, and the block stays
// pending for the next message. The caller clears the block once a line
// that carries it is queued. mu is held.
func (s *Session) messageLine(ref string, in harness.Input, priority string) (line []byte, carried bool, err error) {
	if s.catchUp != "" && !IsCommand(in.Text) {
		in.Text = harness.PrependCatchUp(s.catchUp, in.Text)
		carried = true
	}
	line, err = encodeUser(ref, in, priority)
	return line, carried, err
}

// IsCommand reports whether claude reads the text of a user message as
// one of its slash commands: whether it begins with "/". Command's
// messages do, and so does one the user typed as a message.
func IsCommand(text string) bool { return strings.HasPrefix(text, "/") }

func userItem(ref, turnID string, in harness.Input) harness.Item {
	return harness.Item{
		ID: ref, Turn: turnID, Type: harness.ItemUser, State: harness.ItemDone,
		Text: in.Text, Images: len(in.Images), ImagePaths: harness.ImagePaths(in.Images),
	}
}

// Interrupt asks claude to end the running turn, or the turn of the
// message it runs next. cancelQueued also drops the messages the driver
// holds; without it the first of them is written once the interrupted
// turn's result has arrived. With no turn running and none to come
// nothing is sent.
//
// The turn is chosen and the interrupt queued under one lock, so that the
// interrupt is written before any held message the end of that turn lets
// go: it cannot reach a message written after it.
func (s *Session) Interrupt(ctx context.Context, cancelQueued bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return harness.ErrClosed
	}
	if cancelQueued {
		s.dropHeld()
	}
	if !s.busy() {
		s.mu.Unlock()
		return nil
	}
	if s.cur != nil {
		s.cur.interrupting = true
	} else {
		s.interruptNext = true
	}
	id := s.ids()
	w, done, err := s.request(id, "interrupt", nil, nil)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	_, err = s.await(ctx, id, "interrupt", w, done)
	return err
}

// dropHeld drops the held messages, each with a notice of code
// harness.NoticeDropped that names it, so that the host ends exactly
// those turns. mu is held.
func (s *Session) dropHeld() {
	for _, h := range s.held {
		s.emit(harness.Event{Notice: &harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeDropped, Ref: harness.TurnRef(h.ref)}})
	}
	s.held = nil
}

// Withdraw takes back the held messages, which claude has not seen, or
// those of refs alone: the result that ends the running turn finds none
// of them to write (advance), since both take mu.
func (s *Session) Withdraw(refs ...harness.TurnRef) ([]harness.Held, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return nil, harness.ErrClosed
	}
	var out []harness.Held
	kept := s.held[:0]
	for _, h := range s.held {
		if len(refs) > 0 && !slices.Contains(refs, harness.TurnRef(h.ref)) {
			kept = append(kept, h)
			continue
		}
		out = append(out, harness.Held{Ref: harness.TurnRef(h.ref), Input: h.in, Command: h.command, Args: h.args})
	}
	clear(s.held[len(kept):])
	s.held = kept
	if len(s.held) == 0 {
		s.held = nil
	}
	return out, nil
}

// The answers to a can_use_tool that are not an allow. The message goes
// to the model, which is told to stop and wait.
const (
	denyApproval = "The user denied this tool call."
	denyQuestion = "The user declined to answer."
)

// maxDenyReason bounds the reason a user gives with a decline, in bytes.
const maxDenyReason = 1 << 10

// denyMessage is the message of a deny: base, and the user's reason after
// it when they gave one, on one line and cut to maxDenyReason.
func denyMessage(base, reason string) string {
	reason = strings.Join(strings.Fields(harness.CutUTF8(reason, maxDenyReason)), " ")
	if reason == "" {
		return base
	}
	return base + " Their reason: " + reason
}

// Answer answers one of claude's open requests and resolves it:
//
//   - a question (AskUserQuestion) with allow and updatedInput: its
//     questions as claude sent them and answers, mapping each question's
//     text to the chosen label; an Answer without answers declines it;
//   - an approval with exactly one of the decisions it offered, allow
//     (with the tool's input unchanged) or deny;
//   - an elicitation with its action, accept, decline or cancel, and the
//     content an accept carries.
func (s *Session) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return harness.ErrClosed
	}
	req := s.requests[requestID]
	if req == nil || a.Serial != 0 && a.Serial != req.serial {
		s.mu.Unlock()
		return fmt.Errorf("claude: %w %q", harness.ErrNoRequest, requestID)
	}
	body, err := answerBody(req, a)
	var line []byte
	if err == nil {
		line, err = controlResponseLine(requestID, body)
	}
	if err != nil {
		s.mu.Unlock()
		return err
	}
	delete(s.requests, requestID)
	s.emit(harness.Event{Resolved: &harness.Resolved{ID: requestID}})
	done := s.enqueue(line)
	s.mu.Unlock()
	return s.wait(ctx, done)
}

func answerBody(req *openRequest, a harness.Answer) (any, error) {
	switch req.kind {
	case harness.RequestQuestion:
		if len(a.Answers) == 0 {
			return map[string]any{"behavior": "deny", "message": denyMessage(denyQuestion, a.Message)}, nil
		}
		updated, err := questionAnswer(req.input, req.questions, a)
		if err != nil {
			return nil, err
		}
		return map[string]any{"behavior": "allow", "updatedInput": updated}, nil
	case harness.RequestApproval:
		switch a.Decision {
		case "allow":
			input := req.input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			return map[string]any{"behavior": "allow", "updatedInput": input}, nil
		case "deny":
			return map[string]any{"behavior": "deny", "message": denyMessage(denyApproval, a.Message)}, nil
		}
	case harness.RequestElicitation:
		if slices.Contains(req.decisions, a.Decision) {
			body := map[string]any{"action": a.Decision}
			if a.Decision == "accept" && len(a.Content) > 0 {
				body["content"] = a.Content
			}
			return body, nil
		}
	}
	return nil, fmt.Errorf("claude: %q is not one of the decisions %q", a.Decision, req.decisions)
}

// efforts are the effort levels the driver sets, at the start (--effort)
// and later (SetModel): those claude's initialize lists for a model (low,
// medium, high, xhigh, max in 2.1.336). Claude takes another level on its
// command line with a warning, and in apply_flag_settings with a success,
// and goes on at the effort it had either way, so the driver refuses such
// a level before claude sees it.
var efforts = []string{"low", "medium", "high", "xhigh", "max"}

// checkEffort returns an error for an effort efforts does not list, nil
// for one it does and for "".
func checkEffort(effort string) error {
	if effort != "" && !slices.Contains(efforts, effort) {
		return fmt.Errorf("claude: no effort level %q", effort)
	}
	return nil
}

// SetModel switches the model with set_model, then the effort with
// apply_flag_settings{settings:{effortLevel}}, and reports each change in
// a Session event: one with the new model once set_model is answered, one
// with the model and the effort once apply_flag_settings is. The new model
// is the one set_model's answer names, which is the id claude resolves an
// alias to (2.1.336 answers "sonnet" with {"model":"claude-sonnet-5-5"},
// the id system/init then reports too), or the model asked for when the
// answer names none. "" leaves the
// model or the effort alone and sends nothing for it; an effort efforts
// does not list is an error before anything is sent. The second request
// goes only after claude has taken the first, so a model claude refuses
// leaves the effort alone too. Each value is taken in when the reader
// handles claude's answer, so that switches apply in the order claude made
// them. Recorded with 2.1.336, apply_flag_settings answers with a success
// without a body, and get_settings then reports the level as the applied
// effort; set_max_thinking_tokens, which takes a thinking budget, leaves
// the applied effort as it was, so it is not the request for the effort.
//
// Two SetModel calls at once, from two views of one session, run one
// after the other (setting): the second writes its set_model only once
// the first has had both its answers or has given up, so the session
// ends on the model and the effort of one call, the later, and never on
// the model of one and the effort of the other. A caller that gives up
// while it waits for its turn sends nothing.
func (s *Session) SetModel(ctx context.Context, model, effort string) error {
	if err := checkEffort(effort); err != nil {
		return err
	}
	select {
	case s.setting <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.setting }()
	if model != "" {
		_, err := s.control(ctx, s.ids(), "set_model", map[string]any{"model": model}, func(body json.RawMessage) {
			got := model
			var r struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(body, &r) == nil && r.Model != "" {
				got = r.Model
			}
			if s.info.Model != got {
				s.info.Model = got
				info := s.info
				s.emit(harness.Event{Session: &info})
			}
		})
		if err != nil {
			return err
		}
	}
	if effort == "" {
		return nil
	}
	_, err := s.control(ctx, s.ids(), "apply_flag_settings", map[string]any{"settings": map[string]any{"effortLevel": effort}}, func(json.RawMessage) {
		if s.info.Effort != effort {
			s.info.Effort = effort
			info := s.info
			s.emit(harness.Event{Session: &info})
		}
	})
	return err
}

// Compact runs claude's /compact.
func (s *Session) Compact(ctx context.Context) error { return s.Command(ctx, "compact", "") }

// Command runs one of claude's slash commands. Slash commands go in as
// plain user messages, queued like one; a held one is marked as the
// command it is (harness.Held.Command), so that a switch of harness never
// hands it to another harness as a prompt.
func (s *Session) Command(ctx context.Context, name, args string) error {
	text := "/" + name
	if args != "" {
		text += " " + args
	}
	_, err := s.send(ctx, harness.Input{Text: text}, name, args)
	return err
}

// Complete asks claude for the files an @ mention of prefix may complete
// to, with file_suggestions{query}, and returns them in claude's order,
// relative to the session's cwd (harness.CompletionPath). Claude gives each
// path relative to the cwd of its file index, or absolute, a directory
// ending in a separator. The index is built for claude's own cwd, which is
// the session's, so a relative path is taken as relative to the session's
// cwd, however claude spells that directory (a macOS /tmp is /private/tmp
// to claude). An absolute path is made relative to the session's cwd, or
// else to the cwd the answer names, claude's spelling of it, but only once
// that cwd is found to be the session's directory on disk (sameDir): an
// answer naming another directory gives no path under it, which would
// name a file of the session's cwd that is not the one claude offered. A
// path outside the cwd, such as a file under claude's config directory,
// is left out. A
// control error, file_suggestions unknown to this claude among them, is
// Complete's error. While claude still builds its file index, the first
// answers of a session are empty. The request and its answer were recorded
// with 2.1.336 after P0, without a model turn; absolute paths come from the
// bundle's schema only and are provisional.
func (s *Session) Complete(ctx context.Context, prefix string) ([]string, error) {
	body, err := s.control(ctx, s.ids(), "file_suggestions", map[string]any{"query": prefix}, nil)
	if err != nil {
		return nil, err
	}
	var r fileSuggestions
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("claude: the answer to file_suggestions: %w", err)
	}
	s.mu.Lock()
	cwd := s.info.Cwd
	s.mu.Unlock()
	paths := make([]string, 0, len(r.Suggestions))
	// alias is the answer's cwd once it is known to be the session's
	// directory; it is checked at most once per answer, at the first
	// absolute path outside the session's spelling of the cwd.
	alias, checked := "", false
	for _, sg := range r.Suggestions {
		dir := strings.HasSuffix(sg.Path, "/")
		p, ok := harness.CompletionPath(cwd, "", sg.Path, dir)
		if !ok && filepath.IsAbs(sg.Path) {
			if !checked {
				checked = true
				if sameDir(cwd, r.Cwd) {
					alias = r.Cwd
				}
			}
			if alias != "" {
				p, ok = harness.CompletionPath(alias, "", sg.Path, dir)
			}
		}
		if ok {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// sameDir reports whether the absolute paths a and b name one directory on
// disk, as the macOS /tmp and /private/tmp do. Each is only stat'ed,
// nothing is read; a path that is empty, relative or cannot be stat'ed
// names no directory, so the answer is false.
func sameDir(a, b string) bool {
	if !filepath.IsAbs(a) || !filepath.IsAbs(b) {
		return false
	}
	fa, err := os.Stat(a)
	if err != nil || !fa.IsDir() {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// Close ends the session: stdin is closed after the lines already queued,
// claude ends by itself, and is killed when it has not within exitGrace;
// when its output is still open exitGrace after that (a process it started
// holds it), the pipes are closed.
// Close returns once the reader has finished; the events still queued are
// delivered while the consumer reads them, and dropped once it has taken
// none for exitGrace (release). Close may be called more than once.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		if !s.ended {
			s.closing.Store(true)
			s.enqueueWrite(write{closeWrite: true})
		}
		s.mu.Unlock()
		s.emu.Lock()
		s.stopping = true
		s.econd.Broadcast()
		s.emu.Unlock()
		endWithin(s.done, s.grace, s.kill, s.pipe)
		go s.release()
	})
	return nil
}
