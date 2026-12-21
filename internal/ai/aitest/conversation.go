package aitest

import (
	"context"
	"slices"
	"strconv"
	"sync"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// Conversation is a scriptable conv.Conversation for the tests of a view
// (internal/ai/tui), standing in for a remote one: no host and no harness
// behind it. A test pushes events, which every subscriber receives and the
// snapshot folds in the way a host would (numbered from 1 without gaps,
// harness events applied with conv.State.Apply), and reads back every call
// the view made. A test scripts what Complete returns with SetComplete,
// and makes any call fail with FailNext. It is safe for concurrent use.
type Conversation struct {
	// ForkID is the id Fork returns; set it before the view runs.
	ForkID string

	mu       sync.Mutex
	st       conv.State
	subs     map[*conv.Sub]struct{}
	calls    []ConvCall
	fail     map[string]error
	complete func(prefix string) []string
	ended    bool
	refs     int
}

// ConvCall is one recorded call of a Conversation: the method's name and
// the arguments it set.
type ConvCall struct {
	Method       string
	Input        harness.Input   // Send
	RequestID    string          // Answer
	Answer       harness.Answer  // Answer
	CancelQueued bool            // Interrupt
	Switch       conv.SwitchTo   // Switch
	Rewind       conv.RewindTo   // Rewind
	Fork         conv.ForkAt     // Fork
	ItemID       string          // Item, StopAgent
	Model        string          // SetModel
	Effort       string          // SetModel
	Name, Args   string          // Command
	Title        string          // SetTitle
	Prefix       string          // Complete
	Ref          harness.TurnRef // Unqueue
}

// The names of the methods of a Conversation, as ConvCall.Method and
// FailNext spell them.
const (
	ConvSend      = "Send"
	ConvAnswer    = "Answer"
	ConvInterrupt = "Interrupt"
	ConvSwitch    = "Switch"
	ConvItem      = "Item"
	ConvSetModel  = "SetModel"
	ConvCompact   = "Compact"
	ConvCommand   = "Command"
	ConvComplete  = "Complete"
	ConvRewind    = "Rewind"
	ConvFork      = "Fork"
	ConvSetTitle  = "SetTitle"
	ConvUnqueue   = "Unqueue"
	ConvStopAgent = "StopAgent"
)

var (
	_ conv.Conversation = (*Conversation)(nil)
	_ conv.Unqueuer     = (*Conversation)(nil)
	_ conv.AgentStopper = (*Conversation)(nil)
)

// NewConversation returns a Conversation whose snapshot starts as st; its
// Seq is where the numbering of pushed events goes on from.
func NewConversation(st conv.State) *Conversation {
	return &Conversation{st: st.Clone(), subs: map[*conv.Sub]struct{}{}, fail: map[string]error{}}
}

// Push numbers ev, folds it into the snapshot and hands it to every
// subscriber. A harness event is applied with State.Apply; a status, title
// or queue event sets that part of the snapshot, a segment event is
// folded in with State.AddSegment, and a rewind with State.Rewind.
func (c *Conversation) Push(ev conv.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	if ev.Kind != conv.KindResync {
		c.st.Seq++
		ev.Seq = c.st.Seq
	}
	switch ev.Kind {
	case conv.KindHarness:
		c.st.Apply(*ev.Harness)
	case conv.KindStatus:
		c.st.Status = ev.Status
	case conv.KindTitle:
		c.st.Title = ev.Title
	case conv.KindQueue:
		c.st.Queue = slices.Clone(ev.Queue)
	case conv.KindRewind:
		c.st.Rewind(ev.Rewind.Item)
	case conv.KindSegment:
		c.st.AddSegment(*ev.Segment)
	}
	for sub := range c.subs {
		sub.Push(ev)
	}
}

// PushHarness pushes the harness event ev; Kind is filled from its payload.
func (c *Conversation) PushHarness(ev harness.Event) {
	if ev.Kind == "" {
		ev.Kind = kindOf(ev)
	}
	c.Push(conv.Event{Kind: conv.KindHarness, Harness: &ev})
}

// kindOf is the kind of the payload ev carries.
func kindOf(ev harness.Event) harness.Kind {
	switch {
	case ev.Session != nil:
		return harness.KindSession
	case ev.Turn != nil:
		return harness.KindTurn
	case ev.Item != nil:
		return harness.KindItem
	case ev.Delta != nil:
		return harness.KindDelta
	case ev.Request != nil:
		return harness.KindRequest
	case ev.Resolved != nil:
		return harness.KindResolved
	case ev.Usage != nil:
		return harness.KindUsage
	case ev.Status != nil:
		return harness.KindStatus
	case ev.Limit != nil:
		return harness.KindLimit
	}
	return harness.KindNotice
}

// End ends the conversation as a host that stops does: every subscriber is
// ended, and the methods return conv.ErrEnded.
func (c *Conversation) End() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	c.st.Status = conv.Ended
	for sub := range c.subs {
		sub.End()
	}
}

// FailNext makes the next call of method (ConvSend, ConvAnswer ...) return
// err instead of being recorded: errors.ErrUnsupported, say, for a call
// the harness does not offer.
func (c *Conversation) FailNext(method string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail[method] = err
}

// SetComplete sets what Complete answers, before it is cut to the bounds
// of conv.CutCompletions as a host cuts it; without it Complete answers
// nothing. fn runs without the lock, so it may look at the Conversation.
func (c *Conversation) SetComplete(fn func(prefix string) []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.complete = fn
}

// Calls returns every recorded call, in order.
func (c *Conversation) Calls() []ConvCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// record checks the context, the end and a scripted failure, then records
// call. The lock is held.
func (c *Conversation) record(ctx context.Context, call ConvCall) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.ended {
		return conv.ErrEnded
	}
	if err, ok := c.fail[call.Method]; ok {
		delete(c.fail, call.Method)
		return err
	}
	c.calls = append(c.calls, call)
	return nil
}

func (c *Conversation) Subscribe() *conv.Sub {
	c.mu.Lock()
	defer c.mu.Unlock()
	var sub *conv.Sub
	sub = conv.NewSub(conv.QueueSize, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.subs, sub)
	})
	if c.ended {
		sub.End()
		return sub
	}
	c.subs[sub] = struct{}{}
	return sub
}

func (c *Conversation) Snapshot() conv.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.st.Clone()
}

// Send records the input and returns the refs "ref-1", "ref-2" and so on.
func (c *Conversation) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.record(ctx, ConvCall{Method: ConvSend, Input: in}); err != nil {
		return "", err
	}
	c.refs++
	return harness.TurnRef("ref-" + strconv.Itoa(c.refs)), nil
}

func (c *Conversation) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvAnswer, RequestID: requestID, Answer: a})
}

func (c *Conversation) Interrupt(ctx context.Context, cancelQueued bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvInterrupt, CancelQueued: cancelQueued})
}

// Switch records what the user chose. It switches nothing: a test pushes
// the segment event a host would send.
func (c *Conversation) Switch(ctx context.Context, to conv.SwitchTo) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvSwitch, Switch: to})
}

// Rewind records what the user chose. It rewinds nothing: a test pushes
// the rewind and segment events a host would send.
func (c *Conversation) Rewind(ctx context.Context, to conv.RewindTo) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvRewind, Rewind: to})
}

// Fork records where the user forked, and returns ForkID, "fork" when it
// was not set.
func (c *Conversation) Fork(ctx context.Context, at conv.ForkAt) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.record(ctx, ConvCall{Method: ConvFork, Fork: at}); err != nil {
		return "", err
	}
	if c.ForkID == "" {
		return "fork", nil
	}
	return c.ForkID, nil
}

func (c *Conversation) Item(ctx context.Context, id string) (harness.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.record(ctx, ConvCall{Method: ConvItem, ItemID: id}); err != nil {
		return harness.Item{}, err
	}
	it, ok := c.st.Find(id)
	if !ok {
		return harness.Item{}, conv.ErrNoItem
	}
	return it, nil
}

// SetModel records the model and the effort. It changes nothing in the
// snapshot: a test pushes the session event a harness would send.
func (c *Conversation) SetModel(ctx context.Context, model, effort string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvSetModel, Model: model, Effort: effort})
}

func (c *Conversation) Compact(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvCompact})
}

func (c *Conversation) Command(ctx context.Context, name, args string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvCommand, Name: name, Args: args})
}

// Complete records the prefix and returns what the function of
// SetComplete gives for it, cut as a host cuts it (conv.CutCompletions).
func (c *Conversation) Complete(ctx context.Context, prefix string) ([]string, error) {
	c.mu.Lock()
	err := c.record(ctx, ConvCall{Method: ConvComplete, Prefix: prefix})
	complete := c.complete
	c.mu.Unlock()
	if err != nil || complete == nil {
		return nil, err
	}
	return conv.CutCompletions(complete(prefix)), nil
}

// SetTitle records the title. It changes nothing in the snapshot: a test
// pushes the title event a host would send.
func (c *Conversation) SetTitle(ctx context.Context, title string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvSetTitle, Title: title})
}

// Unqueue records the ref and returns the text the snapshot's queue holds
// for it, conv.ErrNotQueued for a ref it does not hold. It changes nothing
// in the snapshot: a test pushes the queue event a host would send.
func (c *Conversation) Unqueue(ctx context.Context, ref harness.TurnRef) (harness.Input, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.record(ctx, ConvCall{Method: ConvUnqueue, Ref: ref}); err != nil {
		return harness.Input{}, err
	}
	i := slices.IndexFunc(c.st.Queue, func(q conv.Queued) bool { return q.Ref == ref })
	if i < 0 {
		return harness.Input{}, conv.ErrNotQueued
	}
	return harness.Input{Text: c.st.Queue[i].Text}, nil
}

// StopAgent records the item. It stops nothing: a test pushes the item's
// end a harness would send.
func (c *Conversation) StopAgent(ctx context.Context, item string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record(ctx, ConvCall{Method: ConvStopAgent, ItemID: item})
}
