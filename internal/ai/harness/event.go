package harness

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"
)

// Event is one normalized event of a Session. Seq numbers the events of a
// session from 1 without gaps; At is when the driver emitted it. Exactly
// one of the payloads is set, the one Kind names. The JSON form is what the
// event goldens hold (with At dropped) and what the host sends its views.
type Event struct {
	Seq  uint64    `json:"seq"`
	At   time.Time `json:"at,omitzero"`
	Kind Kind      `json:"kind"`

	Session  *SessionInfo `json:"session,omitempty"`
	Turn     *Turn        `json:"turn,omitempty"`
	Item     *Item        `json:"item,omitempty"`
	Delta    *Delta       `json:"delta,omitempty"`
	Request  *Request     `json:"request,omitempty"`
	Resolved *Resolved    `json:"resolved,omitempty"`
	Usage    *Usage       `json:"usage,omitempty"`
	Status   *Status      `json:"status,omitempty"`
	Notice   *Notice      `json:"notice,omitempty"`
}

// Kind names the payload of an Event.
type Kind string

const (
	KindSession  Kind = "session"
	KindTurn     Kind = "turn"
	KindItem     Kind = "item"
	KindDelta    Kind = "delta"
	KindRequest  Kind = "request"
	KindResolved Kind = "resolved"
	KindUsage    Kind = "usage"
	KindStatus   Kind = "status"
	KindNotice   Kind = "notice"
)

// payloads lists the kinds whose payload is set, in the order of Kind.
func (e Event) payloads() []Kind {
	var ks []Kind
	add := func(set bool, k Kind) {
		if set {
			ks = append(ks, k)
		}
	}
	add(e.Session != nil, KindSession)
	add(e.Turn != nil, KindTurn)
	add(e.Item != nil, KindItem)
	add(e.Delta != nil, KindDelta)
	add(e.Request != nil, KindRequest)
	add(e.Resolved != nil, KindResolved)
	add(e.Usage != nil, KindUsage)
	add(e.Status != nil, KindStatus)
	add(e.Notice != nil, KindNotice)
	return ks
}

// Check reports an event that does not carry exactly one payload, or whose
// Kind, when set, names another payload than the one it carries.
func (e Event) Check() error {
	ks := e.payloads()
	if len(ks) != 1 {
		return fmt.Errorf("harness: an event carries %d payloads %v, want exactly one", len(ks), ks)
	}
	if e.Kind != "" && e.Kind != ks[0] {
		return fmt.Errorf("harness: an event of kind %q carries a %s", e.Kind, ks[0])
	}
	return nil
}

// Turn is the start or the end of a turn.
type Turn struct {
	ID    string    `json:"id"`            // the harness's turn id; for claude the uuid of its first message
	Ref   TurnRef   `json:"ref,omitempty"` // the ref Send returned for the message that started it
	Phase TurnPhase `json:"phase"`

	// Covers lists the refs of the messages steered into this turn, which
	// end with it: one claude result can cover several messages.
	Covers []TurnRef `json:"covers,omitempty"`

	// Status, Err and Duration are set when Phase is ended.
	Status   TurnStatus    `json:"status,omitempty"`
	Err      string        `json:"err,omitempty"`
	Duration time.Duration `json:"duration,omitempty"`

	// Final is the harness's own text of the answer of a turn that ended
	// ok, when it reports one apart from the items (claude's
	// result.result), cut to TurnFinalMax bytes; "" otherwise.
	Final string `json:"final,omitempty"`

	// Exited is set on the end of a turn that the driver ended because the
	// harness's process ended before the turn did: the harness never
	// completed it, whatever Status says.
	Exited bool `json:"exited,omitempty"`
}

// TurnFinalMax bounds Turn.Final, in bytes. It is past the final message
// that ai.turn reports (wire.FinalMax, 16 KiB), so that the host still
// tells a text the driver cut from a whole one, and far below the size of
// a message of the wire.
const TurnFinalMax = 64 << 10

// CutUTF8 returns s cut to at most n bytes at a UTF-8 boundary.
func CutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// TurnPhase is where a turn is.
type TurnPhase string

const (
	TurnStarted TurnPhase = "started"
	TurnEnded   TurnPhase = "ended"
)

// TurnStatus is how a turn ended.
type TurnStatus string

const (
	TurnOK          TurnStatus = "ok"
	TurnInterrupted TurnStatus = "interrupted"
	TurnFailed      TurnStatus = "failed"
)

// Delta is a piece of streamed text appended to one field of an item; the
// next Item snapshot of that item supersedes every delta before it.
type Delta struct {
	Item  string     `json:"item"`
	Field DeltaField `json:"field"`
	Text  string     `json:"text"`
}

// DeltaField names the field a Delta appends to.
type DeltaField string

const (
	FieldText     DeltaField = "text"     // the text of a user, agent or plan item
	FieldThinking DeltaField = "thinking" // the text of a reasoning item
	FieldOutput   DeltaField = "output"   // the output of a command, mcp or tool item
)

// Request is something the harness waits on the user for. Under bypass
// (section 4, Permissions) only questions and MCP elicitations are
// expected; an approval that arrives anyway is shown with exactly the
// decisions the harness offers, never answered by the host itself.
type Request struct {
	ID    string      `json:"id"`
	Kind  RequestKind `json:"kind"`
	Item  string      `json:"item,omitempty"` // the item the request belongs to, if any
	Title string      `json:"title,omitempty"`
	Text  string      `json:"text,omitempty"` // what an approval or an elicitation asks

	// Reason is why the harness asks for an approval, in its own words,
	// when it says: under bypass it tells which check would not let the
	// call through ("This command changes directory before running a
	// version-control command ..."). Untrusted, for display only.
	Reason string `json:"reason,omitempty"`

	// Subagent is true when one of the session's agents asks, not its
	// own turn; Agent is then the id of the subagent item (the Agent or
	// Workflow call) whose agent asks, when the driver can tell which.
	Subagent bool   `json:"subagent,omitempty"`
	Agent    string `json:"agent,omitempty"`

	Questions []Question `json:"questions,omitempty"` // KindQuestion

	// Decisions are the answers an approval or an elicitation accepts,
	// spelled as the harness spells them ("allow", "deny", "accept",
	// "acceptForSession", "decline", "cancel" ...).
	Decisions []string `json:"decisions,omitempty"`

	// Schema is the JSON schema of the content an elicitation asks for,
	// as the MCP server sent it.
	Schema string `json:"schema,omitempty"`
}

// RequestKind is the kind of a Request.
type RequestKind string

const (
	RequestQuestion    RequestKind = "question"
	RequestApproval    RequestKind = "approval"
	RequestElicitation RequestKind = "elicitation"
)

// Question is one question of a question Request. Text is the question,
// Header its short label. Multi allows several options, Other a free-text
// answer, Secret hides what is typed. Blocking is false for a codex
// question that does not stop the turn (isBlocking false); it is shown the
// same way.
type Question struct {
	ID       string   `json:"id"`
	Header   string   `json:"header,omitempty"`
	Text     string   `json:"text"`
	Options  []Option `json:"options,omitempty"`
	Multi    bool     `json:"multi,omitempty"`
	Other    bool     `json:"other,omitempty"`
	Secret   bool     `json:"secret,omitempty"`
	Blocking bool     `json:"blocking,omitempty"`
}

// Option is one choice of a Question.
type Option struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Resolved closes the Request with this id, answered from here or not.
type Resolved struct {
	ID string `json:"id"`
}

// Usage is the token count of a turn, or of the session so far, as the
// harness reports it. ContextUsed of ContextMax gives the context gauge.
// CostUSD is nil when the harness reports no cost (codex).
type Usage struct {
	In           int64    `json:"in"`
	CachedIn     int64    `json:"cached_in,omitempty"`
	Out          int64    `json:"out"`
	ReasoningOut int64    `json:"reasoning_out,omitempty"`
	ContextUsed  int64    `json:"context_used,omitempty"`
	ContextMax   int64    `json:"context_max,omitempty"`
	CostUSD      *float64 `json:"cost_usd,omitempty"`
}

// Status is what the harness says it is doing between items: State is
// normalized, Text is the harness's own word for it ("requesting",
// "compacting", "waitingOnUserInput"), shown only in debug views.
type Status struct {
	State StatusState `json:"state"`
	Text  string      `json:"text,omitempty"`
}

// StatusState is the normalized state of a Status.
type StatusState string

const (
	StatusIdle       StatusState = "idle"
	StatusWorking    StatusState = "working"
	StatusCompacting StatusState = "compacting"
	StatusRetrying   StatusState = "retrying"
	StatusWaiting    StatusState = "waiting" // on the user: a request is open
)

// Notice is something to tell the user outside the transcript: a toast,
// or a debug notice. Code says what it is, so the TUI can take its words
// from internal/ui; Text is the detail the harness gave, untrusted.
type Notice struct {
	Level NoticeLevel `json:"level"`
	Code  string      `json:"code"`
	Text  string      `json:"text,omitempty"`
	// Ref is set on a notice that the driver dropped a message it held:
	// a queued message whose turn the harness refused, or one that an
	// Interrupt cancelling the queue dropped (NoticeDropped). It is the
	// ref Send returned for it, whose turn will never start. The host
	// takes the message out of its queue by it, and ends its turn in the
	// ledger.
	Ref TurnRef `json:"ref,omitempty"`
	// Attempt and MaxRetries are set on a NoticeRetry when the harness
	// numbers its retries: Attempt is the retry about to be made, from 1,
	// and MaxRetries the most it will make before the turn fails. Either
	// is 0 when the harness did not say.
	Attempt    int `json:"attempt,omitempty"`
	MaxRetries int `json:"max_retries,omitempty"`
}

// NoticeLevel orders notices; debug notices are shown only when
// DEVTOOLS_AI_DEBUG is set.
type NoticeLevel string

const (
	NoticeDebug NoticeLevel = "debug"
	NoticeInfo  NoticeLevel = "info"
	NoticeWarn  NoticeLevel = "warn"
	NoticeError NoticeLevel = "error"
)

// The codes of the notices the shared helpers produce; drivers add their
// own.
const (
	NoticeProvisional  = "provisional"   // the harness is newer than tested
	NoticeLineTooLong  = "line_too_long" // a frame longer than MaxLine was skipped
	NoticeBadFrame     = "bad_frame"     // a frame that is not the JSON the protocol says
	NoticeStderr       = "stderr"        // what the harness wrote to stderr
	NoticeInvalidEvent = "invalid_event" // a driver bug: an event without exactly one payload
	// NoticeMCPFailed: an MCP server of Options.MCP did not start, as
	// claude's system/init or codex's mcpServer/startupStatus/updated
	// reports it. Text is the harness's own word for why, untrusted; each
	// server's failure is told once per session.
	NoticeMCPFailed = "mcp_failed"
	// NoticeDropped, at level debug and with Ref: a message the driver
	// held that an Interrupt cancelling the queue dropped. The driver
	// emits it under the lock that drops the message, so that it names
	// exactly the messages that will never run.
	NoticeDropped = "dropped"
	// NoticeCommandDropped, at level warn, made by the host rather than a
	// driver: a slash command the outgoing driver held (Held.Command),
	// which a switch of harness did not hand to the harness taking over.
	// Text is the command's line as it would have gone in, "/compact" say.
	NoticeCommandDropped = "command_dropped"
	// NoticeRetry, at level warn: a request of the harness to the model's
	// API failed and the harness retries it by itself after a delay, as
	// claude's system/api_retry or a codex error notification with
	// willRetry reports it. The turn goes on; only a failure after the
	// last retry, or the user's interrupt, ends it: codex waiting for the
	// network retries without end. Attempt and MaxRetries carry the
	// numbers when the harness gives them, Text the harness's own words
	// for the failure, untrusted.
	NoticeRetry = "retry"
)

// Emitter numbers the events of one Session and hands them to the channel
// its Events returns. Emit blocks while the channel's buffer is full, so a
// consumer that falls behind slows the reader of the harness instead of
// losing events; the host drains it into bounded queues per view (section
// 2). Emit and Close are safe for concurrent use; after Close, Emit drops
// its event and returns false.
type Emitter struct {
	mu     sync.Mutex
	ch     chan Event
	done   chan struct{}
	once   sync.Once
	closed bool
	seq    uint64
	now    func() time.Time
}

// EventBuffer is the buffer of the channel of a session's events.
const EventBuffer = 256

// NewEmitter returns an Emitter with a buffer of EventBuffer events. now
// stamps At; nil means time.Now.
func NewEmitter(now func() time.Time) *Emitter {
	if now == nil {
		now = time.Now
	}
	return &Emitter{ch: make(chan Event, EventBuffer), done: make(chan struct{}), now: now}
}

// Events returns the channel of the emitted events. It is closed by Close.
func (e *Emitter) Events() <-chan Event { return e.ch }

// Emit numbers ev, stamps it unless At is set, fills Kind from its payload
// and sends it. An event that fails Check is replaced by an error notice of
// code NoticeInvalidEvent, so a driver bug shows instead of crashing the
// host.
func (e *Emitter) Emit(ev Event) bool {
	if err := ev.Check(); err != nil {
		ev = Event{Notice: &Notice{Level: NoticeError, Code: NoticeInvalidEvent, Text: err.Error()}}
	}
	ev.Kind = ev.payloads()[0]
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return false
	}
	e.seq++
	ev.Seq = e.seq
	if ev.At.IsZero() {
		ev.At = e.now()
	}
	select {
	case e.ch <- ev:
		return true
	case <-e.done:
		e.seq--
		return false
	}
}

// Close closes the channel after the events already in its buffer; an Emit
// blocked on a full buffer returns false. Close may be called more than
// once.
func (e *Emitter) Close() {
	e.once.Do(func() { close(e.done) })
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.closed = true
		close(e.ch)
	}
}

// ErrClosed is returned by the methods of a Session that has ended.
var ErrClosed = errors.New("harness: the session has ended")
