// Package wire is the message family of a devtools ai host's unix
// endpoint (section 2 of docs/ai-plan.md, "Host endpoint"): the ai.*
// messages on the framing of internal/proto (a big-endian length and one
// JSON object of at most proto.MaxMessage bytes), how the events of a
// conversation are cut to fit that limit, and a Client that speaks it.
//
// A connection begins with ai.hello, as a view, or as a tool with the
// credential the host gave the devtools MCP process of its harness
// (section 3 of the plan, "Credential"). Then the client sends requests,
// each with an id, answered by "ok" or "err" with the same id:
//
//	ai.hello      -> ok Welcome      first, once
//	ai.state      -> ok StateReply   the snapshot, items cut to fit
//	ai.watch      -> ok              then ai.event messages without an id
//	ai.send       -> ok SendReply
//	ai.answer     -> ok
//	ai.interrupt  -> ok
//	ai.item       -> ok ItemReply    a whole item, in chunks
//	ai.switch     -> ok              once the new harness runs (Switch)
//	ai.tool       -> ok ToolReply    a tool call, on a tool's connection only
//
// A view's connection takes every request but ai.tool; a tool's takes
// ai.tool only. A tool's hello is accepted only with the credential of the
// harness session the conversation runs on now: the credentials of earlier
// sessions, before a switch or a resume, are refused with an err of code
// credential, and so is every ai.tool of a connection whose session no
// longer runs the conversation, though its hello was accepted. The host runs every ai.tool on a goroutine of its own, so
// several calls of one connection run at once and a connection that
// closes cancels the calls it made: the MCP process dials one connection
// per call and closes it to cancel that call.
//
// Events carry item text cut to fit the wire; such an event is marked
// truncated, and the whole item is read by its id with ai.item, which
// returns the item's JSON in chunks well below the limit. A watcher that
// falls behind gets an ai.event of kind resync and sends ai.state again.
//
// ai.switch moves the conversation to another harness (section 5 of the
// plan, "Switching harness"). Its reply comes once the new harness runs,
// which may take as long as the running turn when the switch waits for
// it; a watcher sees an ai.event of kind segment at that point. The
// switches that cannot be made are answered with an err of code
// same-harness, no-harness or switching, and one that failed on the way
// with the code of its cause.
//
// No message has a member "id" of its own: the envelope's "id" is the
// request's.
//
// The package imports the standard library, internal/proto,
// internal/ai/harness and internal/ai/conv.
package wire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"syscall"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// Version is the version of the ai.* family a Hello names. A host refuses
// another.
const Version = 1

// The message types.
const (
	TypeHello     = "ai.hello"
	TypeState     = "ai.state"
	TypeWatch     = "ai.watch"
	TypeEvent     = "ai.event"
	TypeSend      = "ai.send"
	TypeAnswer    = "ai.answer"
	TypeInterrupt = "ai.interrupt"
	TypeItem      = "ai.item"
	TypeSwitch    = "ai.switch"
	TypeTool      = "ai.tool"
)

// Error codes of the family besides those of internal/proto
// (proto.CodeUnsupported, proto.CodeInvalid, proto.CodeInternal).
const (
	CodeEnded  = "ended"   // the conversation has ended, or its host is stopping
	CodeNoItem = "no-item" // ai.item for an id the host does not hold
	CodeHello  = "hello"   // a request before ai.hello, or a second ai.hello
	// CodeChanged answers ai.item for a later chunk of a snapshot the host
	// no longer holds, of an item that has changed since.
	CodeChanged = "changed"
	// The switches that cannot be made (conv.ErrSameHarness,
	// conv.ErrNoHarness, conv.ErrSwitching).
	CodeSameHarness = "same-harness"
	CodeNoHarness   = "no-harness"
	CodeSwitching   = "switching"
	// CodeCredential answers a tool's hello whose credential is not the
	// one of the harness session that runs now, and an ai.tool on a
	// connection whose session no longer runs the conversation.
	CodeCredential = "credential"
)

// The variables the host gives the devtools MCP process of each harness
// session (section 3, "Credential"), as the env of the server it injects:
// claude puts them into the server's environment from its --mcp-config
// file, codex passes them by name (env_vars) from the app-server's own
// environment, which it otherwise clears to an allowlist (P0), so every
// one of them is named there.
const (
	// EnvCred holds the credential: 32 bytes of crypto/rand, base64 (URL
	// alphabet, no padding), new on every start of a harness session.
	EnvCred = "DEVTOOLS_AI_CRED"
	// EnvEndpoint holds the path of the host's endpoint, "" when the
	// conversation has none (a socket path too long for the system).
	EnvEndpoint = "DEVTOOLS_AI_ENDPOINT"
	// EnvConversation holds the conversation's id.
	EnvConversation = "DEVTOOLS_AI_CONVERSATION"
)

// Roles of a Hello.
const (
	RoleView = "view" // a TUI, or a tool reading the conversation
	RoleTool = "tool" // the devtools MCP process of the harness, with a credential
)

// Hello opens a connection. A view sends Role view and no credential; the
// devtools MCP process sends Role tool and the credential the host gave it
// in its environment (EnvCred).
type Hello struct {
	Version    int    `json:"version"`
	Role       string `json:"role"`
	Credential string `json:"credential,omitempty"`
}

func (Hello) Type() string { return TypeHello }

// Welcome is the ok reply to Hello.
type Welcome struct {
	Version      int          `json:"version"`
	Conversation string       `json:"conversation"`
	Gen          uint64       `json:"gen"`
	Harness      harness.Name `json:"harness"`
}

// State asks for the snapshot.
type State struct{}

func (State) Type() string { return TypeState }

// StateReply is the ok reply to State. Cut lists the items whose text was
// cut to fit; read them whole with Item. State.Omitted counts, beyond the
// host's own bound, the oldest items left out to fit. QueueCut says that
// the texts of the queued messages were cut, or the last of them left out
// (fitQueue).
type StateReply struct {
	State    conv.State `json:"state"`
	Cut      []string   `json:"cut,omitempty"`
	QueueCut bool       `json:"queue_cut,omitempty"`
}

// Watch subscribes the connection to the events from now on.
type Watch struct{}

func (Watch) Type() string { return TypeWatch }

// Event is one event of the conversation, sent without an id after Watch.
type Event struct {
	Event conv.Event `json:"event"`
}

func (Event) Type() string { return TypeEvent }

// Send is a user message (conv.Conversation.Send). Images do not go over
// the wire in P1.
type Send struct {
	Text     string           `json:"text"`
	Delivery harness.Delivery `json:"delivery,omitempty"`
}

func (Send) Type() string { return TypeSend }

// SendReply is the ok reply to Send.
type SendReply struct {
	Ref harness.TurnRef `json:"ref"`
}

// Answer answers a request of the harness.
type Answer struct {
	Request  string              `json:"request"`
	Answers  map[string][]string `json:"answers,omitempty"`
	Decision string              `json:"decision,omitempty"`
	Content  json.RawMessage     `json:"content,omitempty"`
}

func (Answer) Type() string { return TypeAnswer }

// Interrupt ends the running turn; CancelQueued also drops the queue.
type Interrupt struct {
	CancelQueued bool `json:"cancel_queued,omitempty"`
}

func (Interrupt) Type() string { return TypeInterrupt }

// Item asks for the JSON of a whole item from Offset on. The item's id
// goes in "item": "id" is the envelope's, the request's own id.
//
// An item can change between two chunks (a command that ends while its
// output is read), and chunks of two snapshots do not make an item. So
// the first chunk, at offset 0, takes the item as it is and its reply
// carries Sum; every later chunk names that Sum, and the host answers it
// from the same snapshot or, when it no longer holds that snapshot and the
// item has changed, with an err of code changed, after which the reader
// starts again from offset 0.
type Item struct {
	ID     string `json:"item"`
	Offset int64  `json:"offset,omitempty"`
	Sum    string `json:"sum,omitempty"`
}

func (Item) Type() string { return TypeItem }

// ItemReply is the ok reply to Item: Data holds the bytes of the item's
// JSON from Offset on, at most ItemChunk of them (base64 on the wire);
// Total is the length of the whole JSON and Sum its SHA-256, in hex.
type ItemReply struct {
	ID     string `json:"item"`
	Offset int64  `json:"offset"`
	Total  int64  `json:"total"`
	Sum    string `json:"sum"`
	Data   []byte `json:"data"`
}

// ItemChunk bounds the data of one ItemReply: two MiB, which base64 makes
// 2.7 MiB, below proto.MaxMessage.
const ItemChunk = 2 << 20

// Switch moves the conversation to another harness
// (conv.Conversation.Switch); Interrupt ends a running turn first instead
// of waiting for its end. WaitMS, when positive, bounds in milliseconds
// how long the host waits for the running turn before it gives the switch
// up, as the context of a Switch in process does; the end of the
// connection gives it up too. The host answers it once the new harness
// runs, and goes on reading the connection meanwhile, so that an answer
// or an interrupt the running turn waits for reaches it.
type Switch struct {
	Harness   harness.Name `json:"harness"`
	Model     string       `json:"model,omitempty"`
	Interrupt bool         `json:"interrupt,omitempty"`
	WaitMS    int64        `json:"wait_ms,omitempty"`
}

func (Switch) Type() string { return TypeSwitch }

// Tool is a call of a devtools tool by the MCP process of the harness:
// the tool's name, its arguments as the harness sent them (a JSON object;
// nil is {}), and the _meta the harness added to its tools/call, which the
// host logs and never takes as an identity: the caller is the
// conversation whose credential opened the connection.
type Tool struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
}

func (Tool) Type() string { return TypeTool }

// ToolReply is the ok reply to Tool: Text is what the model reads, Result
// the same result as a JSON object (the MCP structuredContent), and
// IsError marks a tool that failed, its reason in Text, which the model
// reads as the call's result. Arguments that do not fit the tool, and a
// name that is no tool, are an err of code invalid instead: the caller's
// error, not the tool's. A reply fits the wire: a tool's output is bounded
// far below proto.MaxMessage (section 9, "Bounded reads").
type ToolReply struct {
	Text    string          `json:"text"`
	Result  json.RawMessage `json:"result,omitempty"`
	IsError bool            `json:"isError,omitempty"`
}

// envelopeRoom is what the envelope of a message takes besides its
// payload, with room to spare: {"t":"ai.event","event":{...}} and the
// members of conv.Event.
const envelopeRoom = 4 << 10

// StateItemMax bounds every item of a StateReply before the oldest are
// dropped: a snapshot is for drawing, and the view reads a cut item whole
// when it shows it.
const StateItemMax = 64 << 10

// QueueTextMax bounds the text of every queued message in an event or a
// snapshot: a view draws a queued message as a line or two, and the
// harness gets the whole text from the host, never from the wire.
const QueueTextMax = 64 << 10

// fitQueue returns q with every text cut, at a UTF-8 boundary, to
// QueueTextMax and to an equal share of budget, so that the JSON of what
// it returns takes at most budget bytes, and whether it cut anything. JSON
// spells a control byte in six, so a share that is still too much is
// halved until it is nothing; messages so many that their refs alone do
// not fit lose their last half, again until they fit. q itself is not
// changed.
func fitQueue(q []conv.Queued, budget int) ([]conv.Queued, bool) {
	out := slices.Clone(q)
	cut := false
	share := QueueTextMax
	if n := len(out); n > 0 {
		share = min(share, budget/(2*n))
	}
	for {
		for i := range out {
			if len(out[i].Text) > share {
				out[i].Text = conv.CutText(out[i].Text, share)
				cut = true
			}
		}
		if len(out) == 0 || jsonLen(out) <= budget {
			return out, cut
		}
		if share > 0 {
			share /= 2
		} else {
			out, cut = out[:len(out)/2], true
		}
	}
}

func jsonLen(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// EncodeEvent builds the ai.event message of ev, cut to fit
// proto.MaxMessage, and marks a cut event Truncated:
//
//   - of a harness event, an item, a delta's text or a request's text and
//     schema is cut; one that still does not fit is replaced by a notice
//     of code too_large, which cannot happen for the events the drivers
//     emit;
//   - of a queue event, the texts of the messages are cut (fitQueue);
//   - any other event that does not fit becomes one of kind resync, after
//     which the view takes the snapshot, which FitState makes fit.
//
// So every event the host streams reaches the view in one form or another,
// and the event pump never meets a message it cannot write.
func EncodeEvent(ev conv.Event) proto.Msg {
	m := proto.Encode(Event{Event: ev})
	if len(m.Body) <= proto.MaxMessage {
		return m
	}
	budget := proto.MaxMessage - envelopeRoom
	switch {
	case ev.Harness != nil:
		// Cut below.
	case ev.Kind == conv.KindQueue:
		ev.Queue, _ = fitQueue(ev.Queue, budget)
		ev.Truncated = true
		if m = proto.Encode(Event{Event: ev}); len(m.Body) <= proto.MaxMessage {
			return m
		}
		fallthrough
	default:
		return proto.Encode(Event{Event: conv.Event{Kind: conv.KindResync}})
	}
	he := *ev.Harness
	switch {
	case he.Item != nil:
		it, _ := conv.Fit(*he.Item, budget)
		he.Item = &it
	case he.Delta != nil:
		d := *he.Delta
		d.Text = conv.CutText(d.Text, budget/6)
		he.Delta = &d
	case he.Request != nil:
		r := *he.Request
		r.Text = conv.CutText(r.Text, budget/12)
		r.Schema = conv.CutText(r.Schema, budget/12)
		he.Request = &r
	}
	ev.Harness = &he
	ev.Truncated = true
	if m = proto.Encode(Event{Event: ev}); len(m.Body) <= proto.MaxMessage {
		return m
	}
	he = harness.Event{Seq: he.Seq, At: he.At, Kind: harness.KindNotice,
		Notice: &harness.Notice{Level: harness.NoticeWarn, Code: "too_large"}}
	ev.Harness = &he
	return proto.Encode(Event{Event: ev})
}

// FitState returns the reply to State for s: the queue fitted to a
// quarter of proto.MaxMessage (fitQueue), every item cut to StateItemMax,
// then the oldest items dropped, and counted in Omitted, until the reply
// fits proto.MaxMessage with id.
func FitState(id uint64, s conv.State) proto.Msg {
	s = s.Clone()
	var queueCut bool
	s.Queue, queueCut = fitQueue(s.Queue, proto.MaxMessage/4)
	var cut []string
	for i, it := range s.Items {
		if c, ok := conv.Fit(it, StateItemMax); ok {
			s.Items[i] = c
			cut = append(cut, it.ID)
		}
	}
	for {
		m := proto.OKReply(id, StateReply{State: s, Cut: cut, QueueCut: queueCut})
		if len(m.Body) <= proto.MaxMessage || len(s.Items) == 0 {
			return m
		}
		drop := max(1, len(s.Items)/8)
		gone := map[string]bool{}
		for _, it := range s.Items[:drop] {
			gone[it.ID] = true
		}
		s.Items = s.Items[drop:]
		s.Omitted += drop
		s.History = max(0, s.History-drop)
		kept := cut[:0]
		for _, c := range cut {
			if !gone[c] {
				kept = append(kept, c)
			}
		}
		cut = kept
	}
}

// ItemJSON is one snapshot of an item as ai.item sends it: its JSON and
// the SHA-256 of that JSON, which names the snapshot.
type ItemJSON struct {
	ID   string
	Data []byte
	Sum  string
}

// EncodeItem returns the snapshot of it that ai.item sends.
func EncodeItem(it harness.Item) (ItemJSON, error) {
	b, err := json.Marshal(it)
	if err != nil {
		return ItemJSON{}, err
	}
	sum := sha256.Sum256(b)
	return ItemJSON{ID: it.ID, Data: b, Sum: hex.EncodeToString(sum[:])}, nil
}

// Chunk returns the reply to Item for this snapshot, from offset on.
func (j ItemJSON) Chunk(offset int64) (ItemReply, error) {
	if offset < 0 || offset > int64(len(j.Data)) {
		return ItemReply{}, fmt.Errorf("wire: offset %d outside the item's %d bytes", offset, len(j.Data))
	}
	end := min(offset+ItemChunk, int64(len(j.Data)))
	return ItemReply{ID: j.ID, Offset: offset, Total: int64(len(j.Data)), Sum: j.Sum, Data: j.Data[offset:end]}, nil
}

// Last reports whether r, a reply of this snapshot, holds its end.
func (j ItemJSON) Last(r ItemReply) bool { return r.Offset+int64(len(r.Data)) == int64(len(j.Data)) }

// ItemChunkOf returns the reply to Item for the JSON of it, from offset
// on.
func ItemChunkOf(it harness.Item, offset int64) (ItemReply, error) {
	j, err := EncodeItem(it)
	if err != nil {
		return ItemReply{}, err
	}
	return j.Chunk(offset)
}

// Error is an err reply of the host.
type Error struct {
	Code, Text string
}

func (e *Error) Error() string { return "wire: " + e.Code + ": " + e.Text }

// ErrClosed is what the calls of a Client return once its connection has
// ended.
var ErrClosed = errors.New("wire: the connection has ended")

// EventBuffer is the buffer of a Client's events. One goroutine reads the
// connection in order, events and replies alike, and it never waits for
// the reader of Events: when an event finds the buffer full, the events
// buffered are dropped and one event of kind resync takes their place, as
// the host's own queue does (conv.Sub). So a caller that stops reading
// Events still gets its replies, and Close still ends the connection.
const EventBuffer = 256

// Client is a connection to a host's endpoint. Its calls are safe for
// concurrent use; the events after Watch arrive on Events.
type Client struct {
	conn net.Conn

	wmu sync.Mutex // one message at a time

	mu      sync.Mutex
	next    uint64
	pending map[uint64]chan proto.Msg
	err     error // why the connection ended; set before done is closed

	events chan conv.Event
	done   chan struct{}
}

// Dial connects to the endpoint at path. It does not say hello.
func Dial(ctx context.Context, path string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return NewClient(conn), nil
}

// NewClient speaks the family over conn and starts reading it.
func NewClient(conn net.Conn) *Client {
	c := &Client{
		conn:    conn,
		pending: map[uint64]chan proto.Msg{},
		events:  make(chan conv.Event, EventBuffer),
		done:    make(chan struct{}),
	}
	go c.read()
	return c
}

// Events returns the events the host streams after Watch. It is closed
// when the connection ends.
func (c *Client) Events() <-chan conv.Event { return c.events }

// Done is closed when the connection has ended; Err then says why.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, nil while it lasts.
func (c *Client) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close ends the connection.
func (c *Client) Close() error { return c.conn.Close() }

// read reads the connection until it ends. Every way the host can end it
// is ErrClosed: an orderly close is EOF, a close by Close is
// net.ErrClosed, and a host that closes with a request of the client
// still unread (a refused peer, an endpoint that stops while a request is
// in flight) is EOF on macOS but ECONNRESET on Linux, whose unix sockets
// reset the peer when unread data is dropped (seen in P1 on Linux 6.18).
func (c *Client) read() {
	var err error
	defer func() {
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) ||
			errors.Is(err, syscall.ECONNRESET) {
			err = ErrClosed
		}
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.events)
		close(c.done)
	}()
	for {
		var m proto.Msg
		if m, err = proto.ReadMsg(c.conn); err != nil {
			return
		}
		if m.T == TypeEvent && m.ID == 0 {
			var ev Event
			if err = m.Decode(&ev); err != nil {
				return
			}
			c.deliver(ev.Event)
			continue
		}
		if _, ok := proto.AsReply(m); !ok || m.ID == 0 {
			continue // a message of a later version
		}
		c.mu.Lock()
		ch := c.pending[m.ID]
		delete(c.pending, m.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

// deliver puts ev in the buffer of Events without waiting. A full buffer
// is emptied and given one event of kind resync instead, ev included in
// what is dropped: the snapshot the reader takes on the resync has it. Only
// the goroutine of read sends on events, so once it has emptied the buffer
// the send of the resync finds room.
func (c *Client) deliver(ev conv.Event) {
	select {
	case c.events <- ev:
		return
	default:
	}
	for len(c.events) > 0 {
		select {
		case <-c.events:
		default: // the caller took the last one meanwhile
		}
	}
	c.events <- conv.Event{Kind: conv.KindResync}
}

// Call sends req with a new id and waits for its reply, which it decodes
// into reply when reply is not nil. An err reply is an *Error.
func (c *Client) Call(ctx context.Context, req proto.Typed, reply any) error {
	ch := make(chan proto.Msg, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	c.wmu.Lock()
	err := proto.WriteMsg(c.conn, proto.Request(id, req))
	c.wmu.Unlock()
	if err != nil {
		// A connection that cannot be written to is over, whether its
		// reader has seen the end yet or not.
		forget()
		return fmt.Errorf("%w: %v", ErrClosed, err)
	}
	select {
	case m := <-ch:
		r, _ := proto.AsReply(m)
		if !r.OK {
			return &Error{Code: r.Code, Text: r.Text}
		}
		if reply != nil {
			return m.Decode(reply)
		}
		return nil
	case <-c.done:
		forget()
		return c.Err()
	case <-ctx.Done():
		forget()
		return ctx.Err()
	}
}

// Hello says hello as a view and returns the host's welcome.
func (c *Client) Hello(ctx context.Context) (Welcome, error) {
	var w Welcome
	err := c.Call(ctx, Hello{Version: Version, Role: RoleView}, &w)
	return w, err
}

// HelloTool says hello as the devtools MCP process with its credential and
// returns the host's welcome. A credential the host does not take now is
// an *Error of code CodeCredential.
func (c *Client) HelloTool(ctx context.Context, credential string) (Welcome, error) {
	var w Welcome
	err := c.Call(ctx, Hello{Version: Version, Role: RoleTool, Credential: credential}, &w)
	return w, err
}

// Tool runs a tool in the host. The end of ctx returns at once; the caller
// then closes the connection, which cancels the call in the host.
func (c *Client) Tool(ctx context.Context, t Tool) (ToolReply, error) {
	var r ToolReply
	err := c.Call(ctx, t, &r)
	return r, err
}

// State returns the snapshot.
func (c *Client) State(ctx context.Context) (StateReply, error) {
	var r StateReply
	err := c.Call(ctx, State{}, &r)
	return r, err
}

// Watch subscribes to the events, which then arrive on Events.
func (c *Client) Watch(ctx context.Context) error { return c.Call(ctx, Watch{}, nil) }

// Send sends a user message.
func (c *Client) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	var r SendReply
	err := c.Call(ctx, Send{Text: in.Text, Delivery: in.Delivery}, &r)
	return r.Ref, err
}

// Answer answers the request with this id.
func (c *Client) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	return c.Call(ctx, Answer{Request: requestID, Answers: a.Answers, Decision: a.Decision, Content: a.Content}, nil)
}

// Interrupt ends the running turn.
func (c *Client) Interrupt(ctx context.Context, cancelQueued bool) error {
	return c.Call(ctx, Interrupt{CancelQueued: cancelQueued}, nil)
}

// Switch moves the conversation to another harness and returns once the
// new harness runs. ctx bounds the wait; its deadline goes to the host as
// WaitMS and bounds the host's wait for a running turn there, and closing
// the client gives up a switch that still waits for one.
func (c *Client) Switch(ctx context.Context, to conv.SwitchTo) error {
	r := Switch{Harness: to.Harness, Model: to.Model, Interrupt: to.Interrupt}
	if d, ok := ctx.Deadline(); ok {
		r.WaitMS = max(1, time.Until(d).Milliseconds())
	}
	return c.Call(ctx, r, nil)
}

// MaxItem bounds the whole item Item reads: the item log cuts items to a
// megabyte, the host holds them whole, and one tool output of more than
// 64 MiB (the longest line a driver reads) cannot be.
const MaxItem = 64 << 20

// itemTries bounds how often Item starts a read over because the item
// changed under it: the host keeps the snapshot of a read in progress, so
// only two reads of the same connection at once can make it start over.
const itemTries = 4

// Item reads the whole item with this id, chunk by chunk, every chunk of
// the same snapshot (see Item, the request).
func (c *Client) Item(ctx context.Context, id string) (harness.Item, error) {
	for try := 1; ; try++ {
		it, err := c.item(ctx, id)
		var we *Error
		if errors.As(err, &we) && we.Code == CodeChanged && try < itemTries {
			continue
		}
		return it, err
	}
}

func (c *Client) item(ctx context.Context, id string) (harness.Item, error) {
	var buf []byte
	sum := ""
	for {
		var r ItemReply
		if err := c.Call(ctx, Item{ID: id, Offset: int64(len(buf)), Sum: sum}, &r); err != nil {
			return harness.Item{}, err
		}
		if r.Offset != int64(len(buf)) || r.Total > MaxItem || r.Total < r.Offset+int64(len(r.Data)) || sum != "" && r.Sum != sum {
			return harness.Item{}, fmt.Errorf("wire: a chunk of the item %s at %d of %d", id, r.Offset, r.Total)
		}
		sum = r.Sum
		buf = append(buf, r.Data...)
		if int64(len(buf)) == r.Total {
			break
		}
		if len(r.Data) == 0 {
			return harness.Item{}, fmt.Errorf("wire: an empty chunk of the item %s at %d", id, r.Offset)
		}
	}
	if got := sha256.Sum256(buf); hex.EncodeToString(got[:]) != sum {
		return harness.Item{}, fmt.Errorf("wire: the chunks of the item %s do not make its snapshot", id)
	}
	var it harness.Item
	if err := json.Unmarshal(buf, &it); err != nil {
		return harness.Item{}, fmt.Errorf("wire: the item %s: %w", id, err)
	}
	return it, nil
}
