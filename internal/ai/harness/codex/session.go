package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

// Session is one running app-server with one thread: a harness.Session
// over its pipe.
//
// Four goroutines serve it, as they serve a claude session. The reader
// reads stdout through the bounded line reader and handles each message
// under mu, so the state of the turn and the order of the events follow
// the order of the messages; a response is handed to its call there too.
// The stderr drainer keeps stderr in a ring of harness.StderrRing bytes
// and shows each line as a debug notice while the event queue has room: it
// is where Codex reports the commands its exec policy refused, which reach
// the wire as nothing at all (P0). The writer is the only goroutine that
// writes stdin, one whole line at a time, in the order the lines were
// queued. The pump hands the queued events to the harness.Emitter.
//
// The methods queue their line and their events under mu and then wait
// for the response only, never for the consumer of Events: events go into
// a queue that only the reader waits on, when it holds more than
// eventQueue events.
type Session struct {
	pipe   harness.Pipe
	ids    harness.IDs
	em     *harness.Emitter
	frames *harness.Frames
	stderr *harness.Ring
	grace  time.Duration // exitGrace, or the driver's own for the tests

	// handled counts the stdout lines handled so far, for the codec tests
	// to know when the session has taken in what the replay wrote.
	handled atomic.Int64

	emu      sync.Mutex
	econd    *sync.Cond
	evq      []harness.Event
	evClosed bool // the reader has finished; the pump closes the Emitter once evq is empty
	stopping bool // Close is ending the session; the reader no longer waits on the queue
	skipped  int  // stderr lines not shown since the last shown one; the drainer's own

	wmu   sync.Mutex
	wcond *sync.Cond
	wq    []write
	werr  error // the first write error, or ErrClosed after stdin was closed

	mu         sync.Mutex
	info       harness.SessionInfo
	model      string // sent on every turn/start when set
	effort     string // sent on every turn/start when set
	nextID     int64
	calls      map[int64]*call
	cur        *turn
	starting   *starting // a turn/start is written and its turn has not begun
	held       []heldMsg // messages that wait for the running turn to end
	requests   map[string]*openRequest
	approvals  int
	serial     uint64 // of the last request (onServerRequest)
	status     harness.StatusState
	statusText string
	started    bool        // the Session event is out; a Status before it waits for it
	total      tokenCounts // the thread's token total as last reported
	// haveTotal is set once Codex has reported the thread's total. A
	// resumed thread's comes after the thread/resume answer; a fork's does
	// not come before its first turn's first request (0.174.0,
	// testdata/fork.ndjson), though the fork holds its parent's whole
	// total.
	haveTotal bool
	ctxUsed   int64 // the tokens the last request took of the context, 0 before any
	// compactAsks holds the Compacts whose compaction has no turn yet,
	// oldest first: sent, and not refused. Codex runs a compaction asked
	// for as a turn of its own and answers thread/compact/start with no
	// turn id, so the driver ties an ask to the first turn it did not
	// start itself that begins after it (beginTurn), whichever of that
	// turn and the answer comes first. An ask Codex accepted is dropped
	// once a turn of the driver's begins instead. While one waits, a
	// compaction in any other turn may be the user's or Codex's own, and
	// its trigger is left unknown (compactFacts).
	compactAsks []*compactAsk
	lastDiff    TurnDiff
	injected    map[string]bool // the names of the servers of Options.MCP
	// catchUp is the rendered catch-up block that goes before the text of
	// the first turn/start, "" once one is written or when there is none.
	// A turn/start Codex refuses gives it back, so the next message
	// carries it. The turn that message starts holds the block (carried)
	// for the user item Codex echoes it in.
	catchUp string
	// limits is the account's usage limit as account/rateLimits/updated
	// last told it, each sparse update merged in (onRateLimits).
	limits rateLimitSnapshot
	limit  *harness.Limit // the limit emitted last, nil before any
	// children holds what the driver knows of the child threads of the
	// session's agents, by thread id (agents.go).
	children map[string]*child
	ended    bool
	closing  bool // Close has half-closed stdin, so an exit is expected

	// late holds the ids of the read-only calls whose callers gave up
	// after their lines may have gone out (abandon), and their methods, so
	// that an answer that comes after all is dropped as theirs: at most
	// maxLate, the oldest forgotten first. mu guards it.
	late map[int64]string

	closeOnce  sync.Once
	killed     atomic.Bool // the driver killed the harness; its exit is no crash
	done       chan struct{}
	stderrDone chan struct{}
}

var (
	_ harness.Session  = (*Session)(nil)
	_ harness.Reviewer = (*Session)(nil)
	_ harness.Killer   = (*Session)(nil)
)

// eventQueue bounds the events the reader queues before it waits for the
// consumer.
const eventQueue = harness.EventBuffer

// noticeText bounds the text of a notice made from what Codex wrote.
const noticeText = 1 << 10

// The codes of the notices the driver adds to those of the harness
// package.
const (
	// NoticeExited is the error notice of an app-server that ended
	// unexpectedly: with an exit other than 0, or while a turn ran and the
	// driver had not closed its stdin.
	NoticeExited = "exited"
	// NoticeError carries an error notification of Codex's after which
	// the turn fails. One with willRetry is a harness.NoticeRetry instead.
	NoticeError = "error"
	// NoticeSystemError is a thread whose status became systemError.
	NoticeSystemError = "system_error"
	// NoticeHeldFailed is a held message whose turn/start Codex refused;
	// the message is dropped, the notice carries its ref, and the next one
	// is tried.
	NoticeHeldFailed = "held_failed"
	// NoticeReviewStarted, at level debug, is the enteredReviewMode item
	// of a review's turn: Text is what Codex says the review looks at.
	// The review's findings come as its exitedReviewMode item, the turn's
	// final agent message; this one has no place in the transcript.
	NoticeReviewStarted = "review_started"
)

// turn is the running turn.
type turn struct {
	id  string // Codex's turn id, the TurnRef of a message that started it at once
	ref string // the ref Send returned for the message that started it, or ""
	// exec is the id turn/interrupt has to name: id for every turn but a
	// review's. review/start answers with the review's turn, which its
	// items, its turn/completed and a refused turn/steer name; turn/started
	// then announces another id, the execution, with the review's turn as
	// its rootTurnId, and turn/interrupt refuses the review's id ("expected
	// active turn id <execution> but found <review>") and takes the
	// execution's (recorded with 0.174.0, testdata/review*.ndjson). A
	// review's exec is "" until its turn/started; an interrupt asked for
	// meanwhile is left for it (interruptLater).
	exec           string
	interruptLater bool
	// review marks the turn of a Review. Codex refuses to steer it
	// ("cannot steer a review turn", 0.174.0), so Send holds a message
	// sent with Steer during it, as with Queue.
	review bool

	items  harness.Items
	covers []harness.TurnRef // refs of the messages steered into it
	base   tokenCounts       // the thread's token total when it began
	// noBase marks a turn that began before Codex had reported the
	// thread's total (Session.haveTotal): its base is taken from its first
	// thread/tokenUsage/updated instead (onTokenUsage).
	noBase       bool
	interrupting bool
	diff         string // the last turn/diff/updated
	// class is the class of the last error notification of the turn that
	// Codex placed (errorInfoClass) and that ended its request, and
	// retryClass that of the last one Codex retried after (willRetry). A
	// turn that fails takes the first as its Class, and the second only
	// when neither the first nor the words of its error place it: a retry
	// that went well tells nothing of a later failure (endTurn).
	class, retryClass harness.ErrClass
	// carried is the catch-up block the turn/start of this turn put
	// before the user's text, "" when it put none. The first userMessage
	// item that starts with it is the one that carried it: carriedItem
	// names it once seen, and only its snapshots show the user's text
	// without the block. Another message steered into the turn, or a later
	// turn, keeps its text whole even when the user pasted the block.
	carried, carriedItem string

	// A compaction comes as a contextCompaction item. 0.174.0 sends no
	// thread/compacted for it, but its schema still lists that deprecated
	// notification; should both come, the turn shows the compaction once.
	// compactItems and compactNotes count the two of them; a notification
	// that comes before its item makes the item itself, and orphans holds
	// the ids of such items, which the next new contextCompaction item
	// takes over: alias maps Codex's id of that item to the id it took.
	compactItems, compactNotes int
	orphans                    []string
	alias                      map[string]string
	// manual is set for the turn a Compact of the driver's runs as: its
	// compactions are the user's.
	manual bool
	// entered is the id of the enteredReviewMode item of the turn once its
	// notice is out, so that its item/started and item/completed tell it
	// once.
	entered string
	// blank holds the ids of the agentMessage items of a review's turn
	// that started without text: Codex starts one, phase final_answer,
	// before the review's findings and never completes it (0.174.0,
	// testdata/review.ndjson). The exitedReviewMode item ends those still
	// running and still without text (endBlank).
	blank []string
}

// compactAsk is one Compact whose compaction turn has not begun; accepted
// is set once Codex has answered it without an error. mu guards it.
type compactAsk struct{ accepted bool }

// starting is a turn/start or review/start the driver has written whose
// turn has not begun: ref is the ref Send returned for its message (""
// when Send or Review returns the turn's id), interrupt that an Interrupt
// came meanwhile, carried the catch-up block it put before the message's
// text, and review that it is a review/start.
type starting struct {
	ref       string
	interrupt bool
	carried   string
	review    bool
}

// is reports whether a turn id Codex names belongs to the turn t: its own
// id, or the id of its execution (exec).
func (t *turn) is(id string) bool {
	return id == t.id || (t.exec != "" && id == t.exec)
}

// heldMsg is a message the driver holds until the running turn ends.
type heldMsg struct {
	ref string
	in  harness.Input
}

// TurnDiff is the unified diff of a turn's changes, as the last
// turn/diff/updated of the turn gave it.
type TurnDiff struct {
	Turn string
	Diff string
}

func newSession(d *Driver, p harness.Pipe, o harness.Options) *Session {
	s := &Session{
		pipe:       p,
		ids:        d.ids(),
		em:         harness.NewEmitter(d.Now),
		frames:     harness.NewFrames(d.Debug),
		stderr:     harness.NewRing(harness.StderrRing),
		grace:      d.exitWait(),
		calls:      map[int64]*call{},
		requests:   map[string]*openRequest{},
		done:       make(chan struct{}),
		stderrDone: make(chan struct{}),
		model:      o.Model,
		effort:     o.Effort,
		catchUp:    strings.TrimRight(o.CatchUpText(), "\n"),
		info: harness.SessionInfo{
			Harness: harness.Codex, ID: resumedID(o), Cwd: o.Cwd, Model: o.Model, Effort: o.Effort, Pid: p.Pid(),
		},
		injected: map[string]bool{},
	}
	for _, m := range o.MCP {
		s.injected[m.Name] = true
	}
	s.econd = sync.NewCond(&s.emu)
	s.wcond = sync.NewCond(&s.wmu)
	go s.pump()
	go s.writer()
	go s.drainStderr()
	go s.read()
	return s
}

// resumedID is the thread id a session reports before thread/start,
// thread/resume or thread/fork has answered: the resumed thread's, or ""
// for a new thread and for a fork, whose thread Codex makes and names in
// the answer.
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

// Frames returns the counts of the messages read, by kind (the method of
// a request or notification, "response <method>" for a response), known
// and unknown. The notifications the driver ignores count as unknown.
func (s *Session) Frames() harness.FrameCounts { return s.frames.Counts() }

// UnknownFrames returns the unknown messages kept under
// DEVTOOLS_AI_DEBUG, one per line, or nil.
func (s *Session) UnknownFrames() []byte { return s.frames.Kept() }

// Stderr returns the newest bytes Codex wrote to stderr, at most
// harness.StderrRing.
func (s *Session) Stderr() []byte { return s.stderr.Bytes() }

// Approvals counts the approvals Codex asked for despite approvalPolicy
// never. P0 saw none; each one is shown, never answered by the driver, and
// counted here for the debug view.
func (s *Session) Approvals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.approvals
}

// Diff returns the diff of the running turn, or of the last one when none
// runs: section 4 keeps the diff of turn/diff/updated for the turn.
func (s *Session) Diff() TurnDiff {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.cur; t != nil {
		return TurnDiff{Turn: t.id, Diff: t.diff}
	}
	return s.lastDiff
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

// notice emits a notice whose text, from Codex, is cut to noticeText bytes
// at a rune boundary.
func (s *Session) notice(level harness.NoticeLevel, code, text string) {
	s.emit(harness.Event{Notice: &harness.Notice{Level: level, Code: code, Text: noticeCut(text)}})
}

// noticeCut cuts text to noticeText bytes at a rune boundary.
func noticeCut(text string) string { return cutText(text, noticeText) }

// cutText cuts text to at most max bytes at a rune boundary and marks the
// cut with an ellipsis, which the max bytes do not count.
func cutText(text string, max int) string {
	if len(text) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

// pump hands the queued events to the Emitter, which blocks while the
// consumer lags, and closes it once the reader has finished and every
// event is out.
func (s *Session) pump() {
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
		}
	}
}

// backpressure waits while the event queue is full, until Close.
func (s *Session) backpressure() {
	s.emu.Lock()
	defer s.emu.Unlock()
	for len(s.evq) >= eventQueue && !s.stopping {
		s.econd.Wait()
	}
}

// wait waits for a queued write.
func (s *Session) wait(ctx context.Context, done chan error) error {
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("codex: writing to the harness: %w", err)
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
			s.mu.Lock()
			s.failReads(err)
			s.mu.Unlock()
			s.handled.Add(1)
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

// drainStderr keeps what Codex writes to stderr in the ring and shows each
// line as a debug notice while the event queue has room (emitStderr). A
// line longer than the ring is skipped and noted in it.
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

// finish runs once stdout has ended: it waits for stderr and the exit,
// ends what is still open, tells a crash from an expected exit, and lets
// the pump close the events. Codex exits with code 0 on stdin EOF, within
// about 40 ms even mid-turn, and records a turn cut that way as
// interrupted (P0); so after Close a running turn ends interrupted, and
// any other end of a running turn is a failure.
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
	running := s.cur != nil || s.starting != nil
	closing := s.closing
	if t := s.cur; t != nil {
		for _, it := range t.items.EndTurn() {
			s.emitItem(it)
		}
		status, errText := harness.TurnInterrupted, ""
		if !closing {
			status = harness.TurnFailed
			if exit != nil {
				errText = exit.Error()
			}
		}
		s.emit(harness.Event{Turn: &harness.Turn{
			ID: t.id, Ref: harness.TurnRef(t.ref), Phase: harness.TurnEnded, Covers: t.covers,
			Status: status, Err: errText, Exited: true,
		}})
		s.lastDiff = TurnDiff{Turn: t.id, Diff: t.diff}
		s.cur = nil
	}
	s.closeCards()
	s.starting = nil
	for _, id := range slices.Sorted(maps.Keys(s.requests)) {
		s.emit(harness.Event{Resolved: &harness.Resolved{ID: id}})
	}
	s.requests = map[string]*openRequest{}
	for id, c := range s.calls {
		r := callResult{err: harness.ErrClosed}
		if c.then != nil {
			c.then(nil, r.err)
		}
		c.done <- r
		delete(s.calls, id)
	}
	s.held = nil
	switch {
	case exit != nil && !s.killed.Load():
		s.notice(harness.NoticeError, NoticeExited, exit.Error())
	case exit == nil && running && !closing:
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

// kill ends the harness at once; its exit is then no crash.
func (s *Session) kill() {
	s.killed.Store(true)
	s.pipe.Kill()
}

// Kill ends the app-server at once on purpose (harness.Killer): its exit
// is no crash, and the turn that ran ends as one the exit cut short.
func (s *Session) Kill() error {
	s.kill()
	return nil
}

// handle handles one line of stdout. A message the driver does not know,
// or knows and leaves alone, is counted and, under DEVTOOLS_AI_DEBUG,
// kept; a line that is not the JSON it should be is shown as a notice.
// Neither ends the session.
func (s *Session) handle(line []byte) {
	if len(line) == 0 {
		return
	}
	var m rpcMessage
	if err := json.Unmarshal(line, &m); err != nil {
		s.badFrame(line, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case m.Method != "" && len(m.ID) > 0:
		s.onServerRequest(m, line)
	case m.Method != "":
		known, err := s.onNotification(m)
		switch {
		case err != nil:
			s.badFrame(line, err)
		case known:
			s.frames.Known(m.Method)
		default:
			s.frames.Unknown(m.Method, line)
		}
	case len(m.ID) > 0:
		s.onResponse(m, line)
	default:
		s.badFrame(line, errors.New("neither a request, a notification nor a response"))
	}
}

// badFrame reports a line that is not the message it claims to be.
func (s *Session) badFrame(line []byte, err error) {
	s.frames.Unknown("bad", line)
	text := string(line)
	if err != nil {
		text = err.Error() + ": " + text
	}
	s.notice(harness.NoticeWarn, harness.NoticeBadFrame, text)
}

// onNotification handles a notification under mu. It reports whether the
// driver knows it, and the error of one whose params do not decode. The
// notifications of ignoredNotes, like any other the driver does not know,
// are reported unknown.
//
// A notification of a child thread (foreign) is known, and never reaches
// the session's own turn, status, usage or items: the driver keeps what
// the spawn cards use of a child's thread/started, status and turns, and
// drops the rest (agents.go).
func (s *Session) onNotification(m rpcMessage) (bool, error) {
	decode := func(v any) error { return json.Unmarshal(m.Params, v) }
	switch m.Method {
	case noteThreadStarted:
		// thread/start and thread/resume answer with the session's own
		// thread; any other is a child's.
		var n threadStartedNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.Thread.ID) {
			s.onChildStarted(n.Thread)
		}
	case noteThreadStatus:
		var n statusNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			s.onChildStatus(n.ThreadID, n.Status)
			break
		}
		s.onStatus(n.Status)
	case noteTurnStarted:
		var n turnNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			s.onChildTurn(n.ThreadID, n.Turn, false)
			break
		}
		s.onTurnStarted(n.Turn)
	case noteTurnCompleted:
		var n turnNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			s.onChildTurn(n.ThreadID, n.Turn, true)
			break
		}
		s.onTurnCompleted(n.Turn)
	case noteTurnDiff:
		var n diffNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break
		}
		if t := s.cur; t != nil && t.is(n.TurnID) {
			t.diff = n.Diff
		} else if s.lastDiff.Turn == n.TurnID {
			s.lastDiff.Diff = n.Diff
		}
	case notePlanUpdated:
		var n planUpdatedNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break
		}
		s.resumed()
		s.onPlan(n)
	case noteCompacted:
		var n compactedNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break
		}
		s.onCompacted(n)
	case noteItemStarted, noteItemCompleted:
		var n itemNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break
		}
		s.resumed()
		s.onItem(n, m.Method == noteItemCompleted)
	case noteAgentDelta, notePlanDelta, noteCommandDelta, noteFileChangeDelta, noteReasoningDelta, noteSummaryDelta:
		var n deltaNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break
		}
		s.resumed()
		s.delta(n.ItemID, deltaField(m.Method), n.Delta)
	case noteTokenUsage:
		var n tokenUsageNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break
		}
		s.onTokenUsage(n.TokenUsage)
	case noteRequestResolved:
		var n resolvedNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if id := requestKey(n.RequestID); s.requests[id] != nil {
			delete(s.requests, id)
			s.emit(harness.Event{Resolved: &harness.Resolved{ID: id}})
		}
	case noteError:
		var n errorNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if s.foreign(n.ThreadID) {
			break // a child's error ends a child's turn, which is no part of the conversation
		}
		text := n.Error.Message
		if d := n.Error.AdditionalDetails; d != nil && *d != "" {
			text += ": " + *d
		}
		if t, c := s.cur, errorInfoClass(n.Error.CodexErrorInfo); c != harness.ErrOther && t != nil && t.is(n.TurnID) {
			if n.WillRetry {
				t.retryClass = c
			} else {
				t.class = c
			}
		}
		if n.WillRetry {
			s.setStatus(harness.StatusRetrying, noteError)
			attempt, of := retryNumbers(n.Error.Message)
			s.emit(harness.Event{Notice: &harness.Notice{
				Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: noticeCut(text),
				Attempt: attempt, MaxRetries: of,
			}})
		} else {
			s.notice(harness.NoticeError, NoticeError, text)
		}
	case noteMCPStatus:
		var n mcpStatusNote
		if err := decode(&n); err != nil {
			return true, err
		}
		if n.ThreadID != nil && s.foreign(*n.ThreadID) {
			break // a child thread starts servers of its own; their failures are not the conversation's
		}
		s.onMCPStatus(n)
	case noteRateLimits:
		var n rateLimitsNote
		if err := decode(&n); err != nil {
			return true, err
		}
		s.onRateLimits(n.RateLimits)
	default:
		return false, nil
	}
	return true, nil
}

// errorInfoClass places a failure by the codexErrorInfo of Codex's error
// (notedError): its code, and the HTTP status a connection failure
// carries, which tells a refused request (429, 401) from a network that
// failed. The codes are those of the 0.174.0 schema; a code it does not
// know, or none, is ErrOther, and the caller falls back to the words of
// the error.
func errorInfoClass(raw json.RawMessage) harness.ErrClass {
	var code string
	status := 0
	if json.Unmarshal(raw, &code) != nil {
		var obj map[string]struct {
			HTTPStatusCode *int `json:"httpStatusCode"`
		}
		if json.Unmarshal(raw, &obj) != nil || len(obj) != 1 {
			return harness.ErrOther
		}
		for k, v := range obj {
			code = k
			if v.HTTPStatusCode != nil {
				status = *v.HTTPStatusCode
			}
		}
	}
	switch code {
	case "unauthorized":
		return harness.ErrAuth
	case "usageLimitExceeded", "rateLimitExceeded", "sessionBudgetExceeded", "apiKeySpendLimitExceeded",
		"projectSpendLimitExceeded", "organizationSpendLimitExceeded", "gatewaySpendLimitExceeded":
		return harness.ErrLimit
	case "serverOverloaded":
		return harness.ErrOverloaded
	case "contextWindowExceeded":
		return harness.ErrContext
	case "httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts":
		if c := harness.ClassifyStatus(status); c != harness.ErrOther {
			return c
		}
		return harness.ErrNetwork
	}
	return harness.ErrOther
}

// onRateLimits merges a sparse account/rateLimits/updated into the limit
// the session knows (a window left null keeps the one before) and emits
// the normalized limit: the window of the two that is used most, reached
// when Codex names a limit reached or the window is used whole. An update
// that leaves the session knowing no window, or one that changes nothing
// of the limit emitted last (Codex repeats it after every request),
// emits nothing. mu is held.
func (s *Session) onRateLimits(r rateLimitSnapshot) {
	if r.LimitID != nil {
		s.limits.LimitID = r.LimitID
	}
	if r.Primary != nil {
		s.limits.Primary = r.Primary
	}
	if r.Secondary != nil {
		s.limits.Secondary = r.Secondary
	}
	// rateLimitReachedType null is taken as no limit reached, though the
	// schema lets a sparse update leave it out: kept, a limit that passed
	// would stay reached on every later update, with the next window's
	// reset, while an update that leaves out a limit still reached is
	// unlikely, since nothing runs that would make one.
	s.limits.RateLimitReachedType = r.RateLimitReachedType
	w := s.limits.Primary
	if sec := s.limits.Secondary; w == nil || sec != nil && sec.UsedPercent > w.UsedPercent {
		w = sec
	}
	if w == nil {
		return
	}
	l := harness.Limit{UsedPercent: max(w.UsedPercent, 0), Reached: s.limits.RateLimitReachedType != nil || w.UsedPercent >= 100}
	if m := w.WindowDurationMins; m != nil && *m > 0 && *m < 1<<30 {
		l.Window = time.Duration(*m) * time.Minute
	}
	if at := w.ResetsAt; at != nil && *at > 0 && *at < 1<<40 {
		l.ResetsAt = time.Unix(*at, 0).UTC()
	}
	if id := s.limits.LimitID; id != nil {
		l.Name = *id
	}
	if s.limit != nil && *s.limit == l {
		return
	}
	last := l
	s.limit = &last
	s.emit(harness.Event{Limit: &l})
}

// retryNumbers reads the numbers of a retry from the message of an error
// notification with willRetry, which carries no numbers of its own. Codex
// 0.174.0 has two wordings. A stream that disconnects is "Reconnecting...
// <retry>/<max>" (its binary holds "Reconnecting... "; not yet recorded,
// so provisional). A provider it cannot reach at all is "Reconnecting...
// waiting for network" (recorded, error-will-retry-offline.ndjson): Codex
// then retries with a growing delay for as long as the network is down,
// past stream_max_retries and request_max_retries, so there is no max.
// The wording is not part of the schema: a message without two positive
// numbers around a / after "Reconnecting..." gives 0, 0, and the notice
// goes out without them.
func retryNumbers(msg string) (attempt, of int) {
	_, rest, ok := strings.Cut(msg, "Reconnecting...")
	if !ok {
		return 0, 0
	}
	rest = strings.TrimSpace(rest)
	if i := strings.IndexFunc(rest, func(r rune) bool { return r != '/' && (r < '0' || r > '9') }); i >= 0 {
		rest = rest[:i]
	}
	a, b, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, 0
	}
	n, err1 := strconv.Atoi(a)
	m, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || n <= 0 || m <= 0 {
		return 0, 0
	}
	return n, m
}

// onMCPStatus emits a warning notice of code NoticeMCPFailed when a server
// of Options.MCP failed to start, with Codex's error as its Text (its
// status when it gave none). Codex reports each start of a server once, so
// every failure is told. The user's own servers are not told. mu is held.
func (s *Session) onMCPStatus(n mcpStatusNote) {
	if !s.injected[n.Name] || n.Status != "failed" {
		return
	}
	text := n.Status
	if n.Error != nil && *n.Error != "" {
		text = *n.Error
	}
	s.notice(harness.NoticeWarn, harness.NoticeMCPFailed, text)
}

// delta passes a piece of an item's text or output on, and takes it into
// the item's snapshot as the consumer does, so that the interrupted
// snapshot the turn's end makes of a running item keeps what the stream
// showed. A later item/completed still replaces the snapshot whole. mu is
// held.
func (s *Session) delta(id string, field harness.DeltaField, text string) {
	if t := s.cur; t != nil {
		if it, ok := t.items.Get(id); ok {
			switch field {
			case harness.FieldText, harness.FieldThinking:
				it.Text += text
			case harness.FieldOutput:
				it.Output += text
			}
			t.items.Put(it)
		}
	}
	s.emit(harness.Event{Delta: &harness.Delta{Item: id, Field: field, Text: text}})
}

// deltaField is the field a delta notification appends to.
func deltaField(method string) harness.DeltaField {
	switch method {
	case noteCommandDelta, noteFileChangeDelta:
		return harness.FieldOutput
	case noteReasoningDelta, noteSummaryDelta:
		return harness.FieldThinking
	}
	return harness.FieldText
}

// onStatus turns the thread's status into a Status event when the
// normalized state changes: idle, working, or waiting on the user while a
// question or an approval is open.
func (s *Session) onStatus(st threadStatus) {
	switch st.Type {
	case "idle":
		s.setStatus(harness.StatusIdle, st.Type)
	case "active":
		for _, f := range st.ActiveFlags {
			if f == "waitingOnUserInput" || f == "waitingOnApproval" {
				s.setStatus(harness.StatusWaiting, f)
				return
			}
		}
		s.setStatus(harness.StatusWorking, st.Type)
	case "systemError":
		s.setStatus(harness.StatusIdle, st.Type)
		s.notice(harness.NoticeError, NoticeSystemError, "")
	}
}

// resumed takes the status from retrying back to working once Codex
// streams the turn again after a retry it announced: the thread stays
// active throughout, so no thread/status/changed is to be expected for it
// (provisional, as no retry that succeeded was recorded). A retry that
// waits for the network may never succeed: the status then stays retrying
// until the user interrupts, and the turn/completed of the interrupt
// comes after a thread/status/changed to idle, as recorded. mu is held.
func (s *Session) resumed() {
	if s.status == harness.StatusRetrying {
		s.setStatus(harness.StatusWorking, "active")
	}
}

// setStatus emits a Status when the state changes. Before the Session
// event, which a resume's first thread/status/changed precedes, the state
// is only kept, and emitted after the Session event.
func (s *Session) setStatus(state harness.StatusState, text string) {
	if state == s.status {
		return
	}
	s.status, s.statusText = state, text
	if s.started {
		s.emit(harness.Event{Status: &harness.Status{State: state, Text: text}})
	}
}

// onTokenUsage reports the usage of the running turn: the growth of the
// thread's total since the turn began, the context the last request took
// of the model's window, and no cost, which Codex does not report. An
// update while no turn runs (after a resume) reports the context only;
// one before the Session event only sets the total.
//
// A turn that began before any total was reported (turn.noBase), the first
// after a fork, takes its base from its first update: the total less the
// request it reports in last, which is the turn's first. Its own s.total
// would be zero, and the turn would count the tokens the fork took over
// from its parent as its own.
func (s *Session) onTokenUsage(u tokenUsage) {
	if t := s.cur; t != nil && t.noBase {
		t.base = tokenCounts{
			Input:     max(u.Total.Input-u.Last.Input, 0),
			Cached:    max(u.Total.Cached-u.Last.Cached, 0),
			Output:    max(u.Total.Output-u.Last.Output, 0),
			Reasoning: max(u.Total.Reasoning-u.Last.Reasoning, 0),
		}
		t.noBase = false
	}
	s.total, s.haveTotal = u.Total, true
	s.ctxUsed = u.Last.Total
	if !s.started {
		return
	}
	usage := harness.Usage{ContextUsed: u.Last.Total}
	if u.ContextWindow != nil {
		usage.ContextMax = *u.ContextWindow
	}
	if t := s.cur; t != nil {
		usage.In = max(u.Total.Input-t.base.Input, 0)
		usage.CachedIn = max(u.Total.Cached-t.base.Cached, 0)
		usage.Out = max(u.Total.Output-t.base.Output, 0)
		usage.ReasoningOut = max(u.Total.Reasoning-t.base.Reasoning, 0)
	}
	s.emit(harness.Event{Usage: &usage})
}

// beginTurn makes a turn the running one and emits its start, once: the
// turn/start or review/start answer, turn/started and the turn's first
// item all begin it, whichever comes first. A turn the driver did not
// start gets no ref. The turn of a review/start does not know its
// execution yet (turn.exec); every other turn is its own. mu is held.
func (s *Session) beginTurn(id string) *turn {
	if t := s.cur; t != nil {
		if t.is(id) {
			return t
		}
		// Codex runs one turn of a thread at a time; a new one ends the
		// old, which can only have been cut.
		s.endTurn(t, harness.TurnInterrupted, "", 0)
	}
	ref, interrupt, carried, review := "", false, "", false
	started := s.starting != nil
	if st := s.starting; st != nil {
		ref, interrupt, carried, review = st.ref, st.interrupt, st.carried, st.review
		if ref == "" {
			ref = id
		}
		s.starting = nil
	}
	t := &turn{id: id, ref: ref, base: s.total, noBase: !s.haveTotal, carried: carried, review: review}
	if !review {
		t.exec = id
	}
	s.claimCompact(t, started)
	s.cur = t
	s.emit(harness.Event{Turn: &harness.Turn{ID: id, Ref: harness.TurnRef(ref), Phase: harness.TurnStarted}})
	if interrupt {
		t.interrupting = true
		s.interruptTurn(t, nil)
	}
	return t
}

// onTurnStarted takes turn/started. For a review it names the execution
// of the review's turn: its rootTurnId is the turn review/start answered
// with, and its id the one turn/interrupt takes (turn.exec), so it neither
// ends that turn nor begins another. One that comes before the answer
// begins the review's turn under its root, as the answer would. Any other
// begins its turn, once. mu is held.
func (s *Session) onTurnStarted(e turnEntry) {
	t := s.cur
	switch {
	case t != nil && t.review && (e.ID == t.id || e.RootTurnID == t.id):
		s.setExec(t, e.ID)
	case t == nil && s.starting != nil && s.starting.review && e.RootTurnID != "" && e.RootTurnID != e.ID:
		s.setExec(s.beginTurn(e.RootTurnID), e.ID)
	default:
		s.beginTurn(e.ID)
	}
}

// setExec records the execution of the turn t, and writes the interrupt
// that waited for it. mu is held.
func (s *Session) setExec(t *turn, exec string) {
	t.exec = exec
	if t.interruptLater {
		t.interruptLater = false
		s.interruptTurn(t, func(_ json.RawMessage, err error) {
			if err != nil && s.cur == t {
				t.interrupting = false // a refused interrupt leaves the turn running
			}
		})
	}
}

// interruptTurn writes turn/interrupt for the running turn t, naming its
// execution, with then as the answer's handler. A review's turn whose
// turn/started has not come yet cannot be named: the interrupt waits for
// it (setExec), and interruptTurn returns no call. mu is held.
func (s *Session) interruptTurn(t *turn, then func(json.RawMessage, error)) (*call, error) {
	if t.exec == "" {
		t.interruptLater = true
		return nil, nil
	}
	return s.startCall(methodTurnInterrupt, turnInterruptParams{ThreadID: s.info.ID, TurnID: t.exec}, then)
}

// onTurnCompleted ends the running turn with the status Codex gives it,
// and starts the next held message. A completion of a turn other than the
// running one is stale and dropped. mu is held.
func (s *Session) onTurnCompleted(e turnEntry) {
	t := s.cur
	switch {
	case t == nil:
		t = s.beginTurn(e.ID)
	case !t.is(e.ID):
		return
	}
	var status harness.TurnStatus
	errText := ""
	switch e.Status {
	case turnCompleted:
		status = harness.TurnOK
	case turnInterrupted:
		status = harness.TurnInterrupted
	default:
		status = harness.TurnFailed
		errText = e.Status
		if e.Error != nil {
			errText = e.Error.Message
			if d := e.Error.AdditionalDetails; d != nil && *d != "" {
				errText += ": " + *d
			}
		}
	}
	var d time.Duration
	if e.DurationMs != nil {
		d = time.Duration(*e.DurationMs) * time.Millisecond
	}
	s.endTurn(t, status, errText, d)
	s.advance()
}

// endTurn closes the items the turn left running, which an interrupt
// leaves without item/completed (P0), and the requests of the turn, and
// emits its end. A turn that failed takes the class of its error
// notification (turn.class), else the class the words of its error give
// (harness.ClassifyText), else that of the error Codex last retried after
// (turn.retryClass): the final error tells the failure better than a
// retry before it, which may have had another cause. mu is held.
func (s *Session) endTurn(t *turn, status harness.TurnStatus, errText string, d time.Duration) {
	class := harness.ErrOther
	if status == harness.TurnFailed {
		if class = t.class; class == harness.ErrOther {
			class = harness.ClassifyText(errText)
		}
		if class == harness.ErrOther {
			class = t.retryClass
		}
	}
	// The plan of turn/plan/updated has no end of its own: it is done
	// with a turn that ended well, and interrupted with any other.
	if it, ok := t.items.Get(planID(t.id)); ok && status == harness.TurnOK && it.State == harness.ItemRunning {
		it.State = harness.ItemDone
		t.items.Put(it)
		s.emitItem(it)
	}
	for _, it := range t.items.EndTurn() {
		s.emitItem(it)
	}
	s.closeRequests(t)
	s.emit(harness.Event{Turn: &harness.Turn{
		ID: t.id, Ref: harness.TurnRef(t.ref), Phase: harness.TurnEnded, Covers: t.covers,
		Status: status, Err: errText, Class: class, Duration: d,
	}})
	s.lastDiff = TurnDiff{Turn: t.id, Diff: t.diff}
	if s.cur == t {
		s.cur = nil
	}
}

// advance starts the first held message once no turn runs or starts.
// mu is held.
func (s *Session) advance() {
	if s.cur != nil || s.starting != nil || len(s.held) == 0 || s.ended {
		return
	}
	h := s.held[0]
	s.held = s.held[1:]
	if _, err := s.startTurn(h.ref, h.in); err != nil {
		s.heldFailed(h.ref, err)
		s.advance()
	}
}

// heldFailed tells that the held message with this ref was dropped: the
// notice carries the ref, so that the host takes the message out of its
// queue. mu is held.
func (s *Session) heldFailed(ref string, err error) {
	s.emit(harness.Event{Notice: &harness.Notice{
		Level: harness.NoticeError, Code: NoticeHeldFailed, Text: noticeCut(err.Error()), Ref: harness.TurnRef(ref),
	}})
}

// startTurn writes a turn/start for a message: approvalPolicy never and
// the sandboxPolicy dangerFullAccess on every one (section 4,
// Permissions), the model and effort when set, and the pending catch-up
// block before the message's text (section 5, step 4). ref is the ref
// Send returned for the message, "" when Send returns the turn's id. When
// Codex refuses the turn/start, or answers it without a turn and begins
// none, a held message is dropped with a notice and the next one is
// tried, and the catch-up block it carried is pending again. mu is held.
func (s *Session) startTurn(ref string, in harness.Input) (*call, error) {
	block := s.catchUp
	wire := in
	wire.Text = harness.PrependCatchUp(block, in.Text)
	params := turnStartParams{
		ThreadID: s.info.ID, Input: userInputs(wire), Model: s.model, Effort: s.effort,
		ApprovalPolicy: approvalNever, SandboxPolicy: sandboxPolicy{Type: sandboxPolicyFull},
	}
	st := &starting{ref: ref, carried: block}
	s.starting = st
	c, err := s.startCall(methodTurnStart, params, func(result json.RawMessage, err error) {
		if err == nil {
			var r turnResponse
			if json.Unmarshal(result, &r) == nil && r.Turn.ID != "" {
				s.beginTurn(r.Turn.ID)
				return
			}
			if s.starting != st {
				return // a notification has begun the turn
			}
			err = noTurn(methodTurnStart, result)
		}
		if s.starting == st {
			s.starting = nil
		}
		if block != "" && s.catchUp == "" {
			s.catchUp = block
		}
		if ref != "" && !s.ended {
			s.heldFailed(ref, err)
		}
		s.advance()
	})
	if err != nil {
		s.starting = nil
	} else if block != "" {
		s.catchUp = ""
	}
	return c, err
}

// userText returns the text of the userMessage item id of turn t as the
// user wrote it: without the catch-up block the driver put before it, when
// it is the item that carried it. mu is held.
func (t *turn) userText(id, text string) string {
	if t.carried == "" || (t.carriedItem != "" && t.carriedItem != id) {
		return text
	}
	rest, ok := strings.CutPrefix(text, t.carried)
	if !ok {
		return text
	}
	t.carriedItem = id
	return strings.TrimPrefix(rest, "\n\n")
}

// userInputs is the input of a user message: its text, then its images,
// which Codex reads by path.
func userInputs(in harness.Input) []userInput {
	var out []userInput
	if in.Text != "" {
		out = append(out, userInput{Type: inputText, Text: in.Text, TextElements: &[]textElement{}})
	}
	for _, im := range in.Images {
		out = append(out, userInput{Type: inputLocalImage, Path: im.Path})
	}
	return out
}

// Send delivers a user message (section 4, "What every driver does"):
//
//   - with no turn running or starting, it writes turn/start, waits for
//     the answer and returns the new turn's id, whatever the delivery;
//   - Queue during a turn holds the message; the driver starts it as the
//     next turn once turn/completed has ended the running one, one held
//     message per turn. Send returns at once with a ref the driver makes,
//     which the Turn events of that turn carry;
//   - Steer during a turn writes turn/steer, whose answer names the
//     running turn, and returns that turn's id; the steered text comes
//     back as a user item of the same turn (recorded with 0.174.0 after
//     P0, testdata/steer.ndjson). The turn's end lists it in Covers when
//     that turn started with another ref. A review's turn cannot be
//     steered, so Steer during it holds the message as Queue does;
//   - Now during a turn holds the message first in line and interrupts the
//     running turn, so it runs next: "interrupt and send". An error means
//     that the message will not run (interruptAndSend).
//
// A message sent while a turn/start is in flight is held, whatever its
// delivery. A ctx that has ended already sends nothing. A message written
// and neither answered nor refused is harness.ErrMaybeSent (unanswered).
func (s *Session) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !in.Delivery.Valid() {
		return "", fmt.Errorf("codex: unknown delivery %q", in.Delivery)
	}
	if in.Text == "" && len(in.Images) == 0 {
		return "", errors.New("codex: an empty message")
	}
	for _, im := range in.Images {
		if im.Path == "" {
			return "", errors.New("codex: an image without a path; codex reads images by path")
		}
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return "", harness.ErrClosed
	}
	switch t := s.cur; {
	case t == nil && s.starting == nil:
		c, err := s.startTurn("", in)
		s.mu.Unlock()
		if err != nil {
			return "", err
		}
		raw, err := s.await(ctx, c)
		if err != nil {
			return "", unanswered(err)
		}
		var r turnResponse
		if err := json.Unmarshal(raw, &r); err != nil || r.Turn.ID == "" {
			return "", harness.MaybeSent(fmt.Errorf("codex: turn/start answered without a turn: %s", raw))
		}
		return harness.TurnRef(r.Turn.ID), nil
	case t != nil && in.Delivery == harness.Steer && !t.review:
		// The steered turn's Covers take the ref as the reader handles the
		// answer, before the notification after it can end the turn.
		c, err := s.startCall(methodTurnSteer, turnSteerParams{ThreadID: s.info.ID, ExpectedTurnID: t.id, Input: userInputs(in)},
			func(result json.RawMessage, err error) {
				var r turnSteerResponse
				if err != nil || json.Unmarshal(result, &r) != nil || r.TurnID == "" {
					return
				}
				ref := harness.TurnRef(r.TurnID)
				if s.cur == t && string(ref) != t.ref && !slices.Contains(t.covers, ref) {
					t.covers = append(t.covers, ref)
				}
			})
		s.mu.Unlock()
		if err != nil {
			return "", err
		}
		raw, err := s.await(ctx, c)
		if err != nil {
			return "", unanswered(err)
		}
		var r turnSteerResponse
		if err := json.Unmarshal(raw, &r); err != nil || r.TurnID == "" {
			return "", harness.MaybeSent(fmt.Errorf("codex: turn/steer answered without a turn: %s", raw))
		}
		return harness.TurnRef(r.TurnID), nil
	case t != nil && in.Delivery == harness.Now:
		return s.interruptAndSend(ctx, t, in)
	default:
		ref := s.ids()
		s.held = append(s.held, heldMsg{ref: ref, in: in})
		s.mu.Unlock()
		return harness.TurnRef(ref), nil
	}
}

// unanswered is the error of a message whose turn/start or turn/steer was
// written, or was about to be: Codex's own refusal is certain, and any
// other error (the end of the process, of the write or of the wait) leaves
// open whether Codex has the message (harness.ErrMaybeSent).
func unanswered(err error) error {
	var refused *RPCError
	if errors.As(err, &refused) {
		return err
	}
	return harness.MaybeSent(err)
}

// interruptAndSend holds a message first in line and interrupts the
// running turn t, so that the message runs next. mu is held on entry and
// released.
//
// Send reports an error only when the message will not run: when Codex
// refuses the interrupt, the message is taken back out of the queue as the
// reader handles the refusal, before a turn/completed after it can start
// it, and the turn may be interrupted again. A message that the end of the
// turn has started meanwhile counts as sent. A ctx that ends before the
// answer takes the message back too, unless it has started.
func (s *Session) interruptAndSend(ctx context.Context, t *turn, in harness.Input) (harness.TurnRef, error) {
	ref := s.ids()
	s.held = append([]heldMsg{{ref: ref, in: in}}, s.held...)
	if t.interrupting {
		s.mu.Unlock()
		return harness.TurnRef(ref), nil // the interrupt in flight lets it run next
	}
	t.interrupting = true
	var withdrawn bool // set under mu by the reader when the refusal took the message back
	c, err := s.interruptTurn(t, func(_ json.RawMessage, err error) {
		if err == nil {
			return
		}
		if s.cur == t {
			t.interrupting = false
		}
		withdrawn = s.withdraw(ref)
	})
	if c == nil && err == nil {
		s.mu.Unlock()
		return harness.TurnRef(ref), nil // the interrupt waits for the review's execution
	}
	if err != nil {
		t.interrupting = false
		s.withdraw(ref)
		s.mu.Unlock()
		return "", err
	}
	s.mu.Unlock()
	_, err = s.await(ctx, c)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err == nil:
		return harness.TurnRef(ref), nil
	case withdrawn || s.withdraw(ref):
		return "", err
	}
	return harness.TurnRef(ref), nil // the message has started; only the interrupt failed
}

// withdraw takes a held message out of the queue and reports whether it
// was still there. mu is held.
func (s *Session) withdraw(ref string) bool {
	i := slices.IndexFunc(s.held, func(h heldMsg) bool { return h.ref == ref })
	if i < 0 {
		return false
	}
	s.held = slices.Delete(s.held, i, i+1)
	return true
}

// Interrupt asks Codex to end the running turn with turn/interrupt and
// waits for the answer; the turn then ends with turn/completed{status:
// interrupted}, and its running items end interrupted. cancelQueued also
// drops the held messages; without it the first of them starts once the
// interrupted turn has completed. A turn/start still in flight is
// interrupted as soon as its turn begins, and a review's turn as soon as
// turn/started names its execution (turn.exec); Interrupt returns without
// waiting then. With no turn nothing is sent.
func (s *Session) Interrupt(ctx context.Context, cancelQueued bool) error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return harness.ErrClosed
	}
	if cancelQueued {
		// Each message dropped is named by a notice, under mu, so that the
		// host ends exactly those turns: a message sent while a turn/start
		// is in flight is held whatever its delivery.
		for _, h := range s.held {
			s.emit(harness.Event{Notice: &harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeDropped, Ref: harness.TurnRef(h.ref)}})
		}
		s.held = nil
	}
	t := s.cur
	if t == nil {
		if s.starting != nil {
			s.starting.interrupt = true
		}
		s.mu.Unlock()
		return nil
	}
	t.interrupting = true
	c, err := s.interruptTurn(t, func(_ json.RawMessage, err error) {
		if err != nil && s.cur == t {
			t.interrupting = false // a refused interrupt leaves the turn running
		}
	})
	if err != nil {
		t.interrupting = false
	}
	s.mu.Unlock()
	if err != nil || c == nil {
		return err
	}
	_, err = s.await(ctx, c)
	return err
}

// Withdraw takes back the held messages, which Codex has not seen, or
// those of refs alone: the turn/completed that ends the running turn
// finds none of them to start (advance), since both take mu. A message of
// a Send with Now whose interrupt is still in flight is among them; the
// caller withdraws with no Send in progress.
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
		out = append(out, harness.Held{Ref: harness.TurnRef(h.ref), Input: h.in})
	}
	clear(s.held[len(kept):])
	s.held = kept
	if len(s.held) == 0 {
		s.held = nil
	}
	return out, nil
}

// Answer answers one of Codex's open requests (items.go has the forms).
// The request stays open until Codex sends serverRequest/resolved for it,
// or its turn ends; answering it twice is an error.
func (s *Session) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return harness.ErrClosed
	}
	req := s.requests[requestID]
	if req == nil || a.Serial != 0 && a.Serial != req.serial {
		s.mu.Unlock()
		return fmt.Errorf("codex: %w %q", harness.ErrNoRequest, requestID)
	}
	if req.answered {
		s.mu.Unlock()
		return fmt.Errorf("codex: %w %q: it is answered already", harness.ErrNoRequest, requestID)
	}
	result, err := req.answer(a)
	var line []byte
	if err == nil {
		line, err = resultLine(req.rawID, result)
	}
	if err != nil {
		s.mu.Unlock()
		return err
	}
	req.answered = true
	done := s.enqueue(line)
	s.mu.Unlock()
	return s.wait(ctx, done)
}

// SetModel sets the model and the effort of the next turns: turn/start
// carries both, and Codex keeps them for the turns after (schema of
// 0.174.0), so nothing is written now. "" keeps the current value. A ctx
// that has ended already changes nothing.
func (s *Session) SetModel(ctx context.Context, model, effort string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return harness.ErrClosed
	}
	info := s.info
	if model != "" {
		s.model, info.Model = model, model
	}
	if effort != "" {
		s.effort, info.Effort = effort, effort
	}
	if info.Model != s.info.Model || info.Effort != s.info.Effort {
		s.info = info
		s.emit(harness.Event{Session: &info})
	}
	return nil
}

// Compact asks Codex to compact the thread with thread/compact/start; the
// compaction arrives as a contextCompaction item, and no thread/compacted
// comes with it (testdata/compact.ndjson, recorded with 0.174.0).
//
// The compaction of the turn Codex runs for it is the user's: its item
// has the trigger manual (claimCompact). Codex 0.174.0 answers {} at once
// and runs the compaction as a turn of its own. Codex's answer,
// which runs with mu held, refuses or accepts the ask even after a caller
// that gave up.
func (s *Session) Compact(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ask := &compactAsk{}
	s.mu.Lock()
	thread := s.info.ID
	s.compactAsks = append(s.compactAsks, ask)
	s.mu.Unlock()
	_, err := s.callWait(ctx, methodCompact, compactParams{ThreadID: thread}, func(_ json.RawMessage, err error) {
		if err != nil {
			s.dropCompact(ask)
		} else {
			ask.accepted = true
		}
	})
	// A caller that gave up leaves the ask to Codex's answer; a call that
	// was never written, or failed to be, has none to wait for.
	if err != nil && (ctx.Err() == nil || !errors.Is(err, ctx.Err())) {
		s.mu.Lock()
		s.dropCompact(ask)
		s.mu.Unlock()
	}
	return err
}

// dropCompact forgets an ask, if it still waits. mu is held.
func (s *Session) dropCompact(ask *compactAsk) {
	s.compactAsks = slices.DeleteFunc(s.compactAsks, func(a *compactAsk) bool { return a == ask })
}

// claimCompact ties the oldest waiting ask to t when t is a turn the
// driver did not start (started is false): Codex runs a compaction asked
// for as such a turn. A turn of the driver's instead drops the asks Codex
// has accepted, which evidently did not run as a turn before it; those not
// answered yet wait on. mu is held.
func (s *Session) claimCompact(t *turn, started bool) {
	if !started {
		if len(s.compactAsks) > 0 {
			t.manual = true
			s.compactAsks = s.compactAsks[1:]
		}
		return
	}
	s.compactAsks = slices.DeleteFunc(s.compactAsks, func(a *compactAsk) bool { return a.accepted })
}

// Review starts a review of target with review/start{threadId, target,
// delivery: inline} and returns the TurnRef of its turn, the turn's id as
// Send returns it for a message that starts a turn at once: the review
// runs as a turn of the session's own thread, and the Turn events of that
// turn carry the ref. That id is the one the review's items and its
// turn/completed name; its turn/started names the execution instead, with
// the id as its rootTurnId, and the turn stays one turn (onTurnStarted).
// The review's findings are its exitedReviewMode item, which ends the turn
// as the final agent message (items.go).
//
// It is refused with harness.ErrReviewBusy while a turn runs or a
// turn/start is in flight, since a review is not a message the driver
// could hold; a message sent while the review/start is in flight or the
// review runs is held, as behind a turn/start, and starts once the
// review's turn has ended. A Codex that does not know review/start
// answers -32601, which Review returns as errors.ErrUnsupported, the
// RPCError wrapped as well; after any refusal, or an answer that names no
// turn, no turn is starting and the held messages go on. The catch-up
// block of a resumed session is not carried by a review: it waits for the
// next message. A ctx that has ended already sends nothing; one that ends
// while the answer is awaited leaves the review to run, and its turn is
// followed all the same. review/start is in 0.174.0's schema, and a review
// and an interrupted one were recorded with 0.174.0 after P0
// (testdata/review.ndjson, testdata/review-interrupt.ndjson).
func (s *Session) Review(ctx context.Context, rt harness.ReviewTarget) (harness.TurnRef, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := rt.Check(); err != nil {
		return "", err
	}
	target := reviewTarget{Type: reviewUncommitted}
	switch rt.Kind {
	case harness.ReviewBase:
		target = reviewTarget{Type: reviewBaseBranch, Branch: rt.Branch}
	case harness.ReviewCustom:
		target = reviewTarget{Type: reviewCustom, Instructions: rt.Instructions}
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return "", harness.ErrClosed
	}
	if s.cur != nil || s.starting != nil {
		s.mu.Unlock()
		return "", harness.ErrReviewBusy
	}
	st := &starting{review: true}
	s.starting = st
	params := reviewStartParams{ThreadID: s.info.ID, Target: target, Delivery: reviewInline}
	c, err := s.startCall(methodReviewStart, params, func(result json.RawMessage, err error) {
		if err == nil {
			var r reviewStartResponse
			if json.Unmarshal(result, &r) == nil && r.Turn.ID != "" {
				s.beginTurn(r.Turn.ID)
				return
			}
		}
		// A refusal, or an answer that names no turn: unless a notification
		// has begun the review's turn, nothing runs, and the messages held
		// behind the review/start go on.
		if s.starting == st {
			s.starting = nil
			s.advance()
		}
	})
	if err != nil {
		s.starting = nil
	}
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	raw, err := s.await(ctx, c)
	if err != nil {
		var rerr *RPCError
		if errors.As(err, &rerr) && rerr.Code == codeMethodNotFound {
			return "", fmt.Errorf("%w: %w", errors.ErrUnsupported, err)
		}
		return "", err
	}
	var r reviewStartResponse
	if err := json.Unmarshal(raw, &r); err != nil || r.Turn.ID == "" {
		return "", noTurn(methodReviewStart, raw)
	}
	return harness.TurnRef(r.Turn.ID), nil
}

// noTurn is the error of a turn/start or review/start answered with
// success and without a turn id: no ref can follow such a turn.
func noTurn(method string, raw json.RawMessage) error {
	return fmt.Errorf("codex: %s answered without a turn: %.200s", method, raw)
}

// Command is not served: the app-server has no slash commands; what the
// TUI offers as commands (/model, /compact) maps onto SetModel and
// Compact.
func (s *Session) Command(ctx context.Context, name, args string) error {
	return fmt.Errorf("codex: running /%s: %w", name, errors.ErrUnsupported)
}

// Complete asks Codex for the files an @ mention of prefix may complete to,
// with fuzzyFileSearch{query, roots: [cwd], cancellationToken: null}, and
// returns them relative to the cwd (harness.CompletionPath), a directory
// ending in /, best score first and in Codex's order among equal scores.
// The one root is always the session's cwd, the thread's as thread/start
// or thread/resume answered it, else Options.Cwd, and never another
// directory; a session without a cwd completes nothing and says so. A
// match outside the cwd is left out. A JSON-RPC error is Complete's error,
// an *RPCError. fuzzyFileSearch belongs to the experimental API, which
// initialize opts into; it is in 0.174.0's schema and was recorded with
// 0.174.0 after P0 (testdata/fuzzy-file-search.ndjson).
//
// No search carries a cancellation token. Codex answers a search still
// running when another with its token arrives with no files at all, a
// success; every view of a session calls Complete, so a token shared by
// the session's searches let one view's search empty another's. With
// 0.174.0, six searches sent at once with one token gave one answer with
// its matches and five empty ones; with no token, or one token each, all
// six had their matches. A search whose prefix is stale meanwhile runs to
// its end; its caller, which has stopped waiting, has taken the call back
// so that its answer is dropped (callRead). A ctx that has ended already
// sends nothing, and one that ends before the writer took the search
// leaves it unsent.
func (s *Session) Complete(ctx context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	cwd := s.info.Cwd
	s.mu.Unlock()
	if cwd == "" {
		return nil, errors.New("codex: completing files needs the session's cwd, and it has none")
	}
	raw, err := s.callRead(ctx, methodFuzzySearch, fuzzySearchParams{Query: prefix, Roots: []string{cwd}})
	if err != nil {
		return nil, err
	}
	var r fuzzySearchResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("codex: the answer to %s: %w", methodFuzzySearch, err)
	}
	slices.SortStableFunc(r.Files, func(a, b fuzzyMatch) int { return cmp.Compare(b.Score, a.Score) })
	paths := make([]string, 0, len(r.Files))
	for _, f := range r.Files {
		if p, ok := harness.CompletionPath(cwd, f.Root, f.Path, f.MatchType == "directory"); ok {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// Close ends the session: stdin is closed after the lines already queued,
// Codex ends by itself, and is killed when it has not within exitGrace;
// when the reader has still not finished exitGrace after the kill (a
// process Codex started holds its stdout), the pipes are closed. Close
// returns once the reader has finished; the events still queued are
// delivered while the consumer reads them. Close may be called more than
// once.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		if !s.ended {
			s.closing = true
			s.enqueueWrite(write{closeWrite: true})
		}
		s.mu.Unlock()
		s.emu.Lock()
		s.stopping = true
		s.econd.Broadcast()
		s.emu.Unlock()
		endWithin(s.done, s.grace, s.kill, s.pipe)
	})
	return nil
}
