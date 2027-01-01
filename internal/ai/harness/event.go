package harness

import (
	"errors"
	"fmt"
	"strings"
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
	Limit    *Limit       `json:"limit,omitempty"`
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
	KindLimit    Kind = "limit"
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
	add(e.Limit != nil, KindLimit)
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

	// Class says why a turn that failed did, as far as the driver can
	// tell from what the harness reports of the failure (its category, an
	// HTTP status, its own error code), and from Err's words only when it
	// reports none (ClassifyText). It is ErrOther, the zero value, on a
	// failure the driver cannot place and on every turn that did not fail.
	Class ErrClass `json:"class,omitempty"`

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

// ErrClass is why a turn failed, in the few kinds a view has advice for
// (Turn.Class): what the user can do about it differs by kind, not by the
// harness's words.
type ErrClass string

const (
	// ErrOther is a failure the driver cannot place; a view tells the
	// harness's own words alone, as it always did.
	ErrOther ErrClass = ""
	// ErrAuth: the harness has no valid credential, or the API refused it
	// (claude's authentication_failed, HTTP 401 or 403, codex's
	// unauthorized). Logging in again fixes it.
	ErrAuth ErrClass = "auth"
	// ErrLimit: the account's usage limit, a rate limit or the credits
	// ran out (claude's rate_limit and billing_error, HTTP 429, codex's
	// usageLimitExceeded and the spend limits). It passes with time, or
	// with the account's plan; the Limit event tells when, if the harness
	// says.
	ErrLimit ErrClass = "limit"
	// ErrOverloaded: the API is overloaded (HTTP 529 or 503, codex's
	// serverOverloaded). Trying again later fixes it.
	ErrOverloaded ErrClass = "overloaded"
	// ErrContext: the conversation no longer fits the model's context
	// window (codex's contextWindowExceeded, claude's "prompt is too
	// long"). A compaction or a rewind fixes it.
	ErrContext ErrClass = "context"
	// ErrNetwork: the API could not be reached, or the connection broke
	// before the answer was whole, after the harness's own retries.
	ErrNetwork ErrClass = "network"
)

// ClassifyText places a failure by its words alone: the fallback of a
// driver whose harness reported no category, status or code for it. The
// words are the harness's and may change with any version, so it is
// provisional, and it answers ErrOther for anything it does not know
// rather than guess. The kinds are tried from the most particular: a
// "429 Too Many Requests" names a limit, not a network failure.
func ClassifyText(text string) ErrClass {
	t := strings.ToLower(text)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(t, w) {
				return true
			}
		}
		return false
	}
	switch {
	case t == "":
		return ErrOther
	case has("prompt is too long", "context window", "context length", "maximum context", "context_length_exceeded"):
		return ErrContext
	case has("usage limit", "rate limit", "rate_limit", "too many requests", "credit balance", "spend limit", "quota") || hasCode(t, "429"):
		return ErrLimit
	case has("overloaded", "service unavailable") || hasCode(t, "529") || hasCode(t, "503"):
		return ErrOverloaded
	case has("not logged in", "please run /login", "unauthorized", "authentication", "invalid api key", "invalid x-api-key",
		"oauth token") || hasCode(t, "401") || hasCode(t, "403"):
		return ErrAuth
	case has("connection error", "connection refused", "connection reset", "connection failed", "could not resolve",
		"network", "stream disconnected", "error sending request", "timed out", "timeout"):
		return ErrNetwork
	}
	return ErrOther
}

// hasCode reports whether t holds the number code on its own: not as a
// part of a longer number ("port 4013" holds no 401).
func hasCode(t, code string) bool {
	digit := func(i int) bool { return i >= 0 && i < len(t) && t[i] >= '0' && t[i] <= '9' }
	for i := 0; ; {
		j := strings.Index(t[i:], code)
		if j < 0 {
			return false
		}
		j += i
		if !digit(j-1) && !digit(j+len(code)) {
			return true
		}
		i = j + 1
	}
}

// ClassifyStatus places a failure by the HTTP status the API answered,
// ErrOther for one that tells nothing of the kind (0 for none).
func ClassifyStatus(code int) ErrClass {
	switch code {
	case 401, 403:
		return ErrAuth
	case 429:
		return ErrLimit
	case 503, 529:
		return ErrOverloaded
	}
	return ErrOther
}

// Limit is how much of the account's usage limit is used, as the harness
// last reported it: claude's rate_limit_event, codex's
// account/rateLimits/updated. Each event carries the whole state, which
// replaces the one before.
//
//   - UsedPercent is the share of the limit's window used, 0 to 100 (more
//     when the harness lets usage run past the limit); 0 also when the
//     harness did not say.
//   - Window is the length of the limit's window (five hours, a week), 0
//     when not known.
//   - ResetsAt is when the window starts again and the usage with it; the
//     zero time when not known. A view takes a Limit whose ResetsAt has
//     passed as gone (Expired), since no harness says so by itself.
//   - Reached is set when the limit is reached: the next turns fail until
//     ResetsAt.
//   - Warning is set when the harness says the usage is past a warning
//     threshold of its own, whatever UsedPercent says.
//   - Name is the harness's word for which limit it is (claude's
//     five_hour or seven_day, codex's limit id), for debug views only.
type Limit struct {
	UsedPercent int           `json:"used_percent,omitempty"`
	Window      time.Duration `json:"window,omitempty"`
	ResetsAt    time.Time     `json:"resets_at,omitzero"`
	Reached     bool          `json:"reached,omitempty"`
	Warning     bool          `json:"warning,omitempty"`
	Name        string        `json:"name,omitempty"`
}

// LimitHigh is the share of a limit used from which a view warns of it.
const LimitHigh = 80

// High reports whether the limit is worth telling: reached, past the
// harness's warning threshold, or used to LimitHigh percent or more.
func (l Limit) High() bool {
	return l.Reached || l.Warning || l.UsedPercent >= LimitHigh
}

// Expired reports whether the limit's window has started again by now:
// ResetsAt is known and not after now.
func (l Limit) Expired(now time.Time) bool {
	return !l.ResetsAt.IsZero() && !now.Before(l.ResetsAt)
}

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

	// Token names this very request: 32 hex digits of crypto/rand that the
	// host sets when it first folds the request in, never a driver. ID is
	// the harness's and may come again for a later request, so an answer
	// that must not reach another one names the Token (wire.Answer).
	Token string `json:"token,omitempty"`

	// Serial numbers the requests of a session, from 1: the driver sets
	// it, and an Answer that carries it reaches that request alone, also
	// when the harness has used its ID again since. It stays in the host.
	Serial uint64 `json:"-"`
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
	// Exit is set on a NoticeResumed when the host knows how the harness
	// that exited ended: its exit code, or the signal that ended it.
	Exit *ExitError `json:"exit,omitempty"`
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

	// The notices below are made by the host about the harness it runs
	// (internal/ai/host, recover.go), not by a driver.

	// NoticeStalled, at level warn: a turn runs and the harness has sent
	// nothing at all, no frame of any kind, for the host's threshold, five
	// minutes by default, which Text holds as Go writes a duration
	// ("5m0s"). It stands until a NoticeStallCleared.
	NoticeStalled = "stalled"
	// NoticeRetryStalled, at level warn: the harness has retried a request
	// to the model's API (NoticeRetry, StatusRetrying) for longer than the
	// host's threshold, fifteen minutes by default, which Text holds as
	// NoticeStalled's does; such a retry may never succeed. It stands
	// until a NoticeStallCleared.
	NoticeRetryStalled = "retry_stalled"
	// NoticeStallCleared, at level debug: what a NoticeStalled or
	// NoticeRetryStalled said no longer holds: the harness sent something
	// again, stopped retrying, or the turn ended.
	NoticeStallCleared = "stall_cleared"
	// NoticeStuck, at level warn: an interrupt has not ended the turn
	// within the host's wait, five seconds by default, which Text holds as
	// NoticeStalled's does. The next interrupt ends the harness's process
	// instead of asking again, and the host resumes its session
	// (NoticeRestarted).
	NoticeStuck = "interrupt_stuck"
	// NoticeResumed, at level warn: the harness exited unexpectedly, and
	// the host started it again, resuming its session. Exit says how it
	// ended when the host knows; Text is the driver's words for the exit,
	// untrusted. The message whose turn the exit cut short is not sent
	// again: what it did may have happened already.
	NoticeResumed = "resumed"
	// NoticeRestarted, at level info: the host ended a harness that did
	// not stop after an interrupt, as the user asked with a second one
	// (NoticeStuck), and started it again, resuming its session.
	NoticeRestarted = "restarted"
	// NoticeSummarizing, at level info, made by a switch of harness
	// (internal/ai/host, switch.go): it asks the outgoing harness, in a
	// hidden turn, for a summary of the oldest turns that do not fit the
	// new harness's budget, which may take up to the host's summary wait
	// (90 s by default). Text is the number of turns to summarize, in
	// decimal. The switch's segment event, or its failure, ends it.
	NoticeSummarizing = "summarizing"
	// NoticeSummaryFailed, at level warn, made by a switch of harness:
	// that summary failed or did not come in time, so the switch carries
	// the newest turns alone and leaves the oldest out. Text is why.
	NoticeSummaryFailed = "summary_failed"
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

// ErrNoRequest is wrapped by Session.Answer for a request that is not open:
// the session does not know its id, or it was answered or withdrawn.
var ErrNoRequest = errors.New("no open request")

// ErrMaybeSent marks an error of Session.Send after which the harness may
// have the message all the same: it was handed over, and the harness ended
// or the wait did before it was known to be taken. Any other error of Send
// means that the harness never gets the message.
var ErrMaybeSent = errors.New("harness: the message may have reached the harness")

// MaybeSent returns err marked as ErrMaybeSent, with its text and all that
// errors.Is and errors.As find in it kept; nil for nil.
func MaybeSent(err error) error {
	if err == nil {
		return nil
	}
	return maybeSent{err}
}

type maybeSent struct{ error }

func (e maybeSent) Unwrap() error        { return e.error }
func (e maybeSent) Is(target error) bool { return target == ErrMaybeSent }
