package wire

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// Remote is the conv.Conversation of a host in another process, over its
// endpoint (section 2 of docs/ai-plan.md, "Host and views"): what
// `devtools ai resume <id>` shows when the conversation's host runs
// already. It looks to the view as the host's own conversation does.
//
// It keeps the snapshot itself: it takes ai.state once, subscribes with
// ai.watch, and folds every event in as it comes, so that Snapshot and
// Subscribe answer at once and never wait for the host. One goroutine,
// the pump, reads the events of the Client and passes them on, in order,
// to a bounded queue per subscriber (conv.Sub); it never waits for a view.
// The pump takes ai.state again, and tells every subscriber to resync,
// only when events were lost on the way to it: the host's queue of this
// connection or the Client's buffer overflowed (an event of kind resync).
// A subscriber whose own queue overflowed is told to resync by its Sub,
// and that alone: the snapshot it then takes is this Remote's own, which
// has every event folded in that the subscriber missed, so the others
// lose nothing. A switch of harness needs no resync either: the host
// follows its segment with the new session (a harness event of kind
// session), and the transcript a view holds stays as it is, its items
// whole as far as the events carried them, rather than cut as a snapshot
// cuts them.
//
// Events and the snapshot carry items cut to fit the wire as the host
// sends them (Event.Truncated, StateReply.Cut); they are kept cut, and
// Item reads an item whole.
//
// The conversation ends, for the view, when the connection does, or when
// the host says its status is ended: Snapshot then returns the last state,
// with the status ended, every Sub ends once it has given what it holds,
// Subscribe returns an ended Sub, and the other methods return
// conv.ErrEnded. Close ends the connection and only that: the host goes on.
// Lost tells an end the host never said, a connection that dropped, from
// one it did.
type Remote struct {
	c       *Client
	welcome Welcome
	ctx     context.Context // ends with the conversation: bounds the pump's calls
	cancel  context.CancelFunc
	done    chan struct{}
	items   chan struct{} // capacity 1: one ai.item read at a time
	endOnce sync.Once

	mu    sync.Mutex
	st    conv.State
	subs  map[*conv.Sub]struct{}
	ended bool
	// hostEnded is set once the host has said that the conversation
	// ended, closed once this view closed the connection itself while
	// the conversation went on: neither end is a lost connection.
	hostEnded, closed bool
}

var (
	_ conv.Conversation = (*Remote)(nil)
	_ conv.AgentReader  = (*Remote)(nil)
	_ conv.AgentStopper = (*Remote)(nil)
	_ conv.Unqueuer     = (*Remote)(nil)
)

// stateWait bounds an ai.state the pump sends to resync. A host answers
// it from its owner goroutine at once; one that does not within this time
// is stuck, and the conversation ends for the view rather than stay
// behind forever.
const stateWait = 30 * time.Second

// DialConversation connects to the endpoint at path and returns its
// conversation (OpenConversation). ctx bounds the connection and the
// opening requests, not the conversation.
func DialConversation(ctx context.Context, path string) (*Remote, error) {
	c, err := Dial(ctx, path)
	if err != nil {
		return nil, err
	}
	r, err := OpenConversation(ctx, c)
	if err != nil {
		c.Close()
		return nil, err
	}
	return r, nil
}

// OpenConversation says hello on c as a view, subscribes with ai.watch,
// then takes ai.state, and returns the conversation; ctx bounds those
// three requests. ai.watch comes first, so that no event falls between
// the snapshot and the stream: an event that came before the snapshot was
// taken is folded in already and skipped by its seq. A host that is
// stopping refuses the hello with conv.ErrEnded. The Remote owns c from
// then on.
func OpenConversation(ctx context.Context, c *Client) (*Remote, error) {
	w, err := c.Hello(ctx)
	if err != nil {
		return nil, convError(err)
	}
	if err := c.Watch(ctx); err != nil {
		return nil, convError(err)
	}
	sr, err := c.State(ctx)
	if err != nil {
		return nil, convError(err)
	}
	r := &Remote{
		c:       c,
		welcome: w,
		done:    make(chan struct{}),
		items:   make(chan struct{}, 1),
		st:      stateOf(sr),
		subs:    map[*conv.Sub]struct{}{},
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	if sr.State.Status == conv.Ended {
		r.hostEnded = true
		r.end()
		return r, nil
	}
	go r.pump()
	return r, nil
}

// Welcome returns the host's answer to the hello: the conversation's id,
// the generation of its host and the harness it ran on then.
func (r *Remote) Welcome() Welcome { return r.welcome }

// Done is closed once the conversation has ended for this view.
func (r *Remote) Done() <-chan struct{} { return r.done }

// Close ends the connection: the conversation ends for this view, and
// goes on in its host. It returns once the subscribers have been ended.
func (r *Remote) Close() error {
	r.mu.Lock()
	if !r.ended {
		r.closed = true
	}
	r.mu.Unlock()
	r.c.Close()
	r.end()
	return nil
}

// Lost reports whether the conversation has ended for this view without
// the host having ended it: the connection dropped, or the host did not
// answer a resync in time (stateWait), and the status Snapshot says is
// ended is this view's guess, while the conversation may well go on in
// its host. It is false while the conversation goes on, once the host has
// said that it ended, and once this view has closed it itself (Close).
func (r *Remote) Lost() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ended && !r.hostEnded && !r.closed
}

// pump reads the events of the connection until it ends, folds each in
// and passes it on, and takes the snapshot again when events were lost on
// the way to it, and after a rewind: the host's cut may differ from what
// State.Rewind makes of the items this view holds, which may not even
// hold the item cut at, so the host's state, which holds the cut exactly,
// replaces them.
func (r *Remote) pump() {
	defer r.end()
	for ev := range r.c.Events() {
		if ev.Kind == conv.KindResync || ev.Kind == conv.KindRewind {
			if !r.resync() {
				return
			}
			continue
		}
		if r.apply(ev) {
			return
		}
	}
}

// apply folds ev into the snapshot and pushes it to every subscriber, and
// reports whether ev ends the conversation. An event the snapshot has
// folded in already (its seq is not above the snapshot's, after a resync)
// is dropped: every subscriber that holds the snapshot has it. A
// subscriber whose queue is full drops what it held and resyncs from the
// snapshot, which has ev folded in already. The pushes never wait, so the
// lock never waits for a view.
func (r *Remote) apply(ev conv.Event) (ended bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended || ev.Seq != 0 && ev.Seq <= r.st.Seq {
		return false
	}
	fold(&r.st, ev)
	for sub := range r.subs {
		sub.Push(ev)
	}
	if ev.Kind == conv.KindStatus && ev.Status == conv.Ended {
		r.hostEnded = true
	}
	return r.hostEnded
}

// stateOf is the snapshot of the reply to ai.state, with the items the
// host cut to fit marked as cut (State.Cut).
func stateOf(sr StateReply) conv.State {
	s := sr.State
	s.Cut = nil
	for _, id := range sr.Cut {
		if s.Cut == nil {
			s.Cut = map[string]bool{}
		}
		s.Cut[id] = true
	}
	return s
}

// fold folds one event into s, as the host folds it into its own state:
// the harness's events through State.Apply, and the host's status, title,
// queue, segments and rewinds as they come; the items an event carries
// cut are marked as cut (State.NoteCut).
func fold(s *conv.State, ev conv.Event) {
	if ev.Seq != 0 {
		s.Seq = ev.Seq
	}
	switch ev.Kind {
	case conv.KindHarness:
		if ev.Harness != nil {
			s.Apply(*ev.Harness)
			s.NoteCut(ev)
		}
	case conv.KindStatus:
		s.Status = ev.Status
	case conv.KindTitle:
		s.Title = ev.Title
	case conv.KindQueue:
		s.Queue = slices.Clone(ev.Queue)
	case conv.KindRewind:
		if ev.Rewind != nil {
			s.Rewind(ev.Rewind.Item)
		}
	case conv.KindSegment:
		if ev.Segment != nil {
			// Until the session event that follows says what the new
			// session is, it is the segment's harness and model, as a view
			// draws it.
			s.AddSegment(*ev.Segment)
			s.Session = harness.SessionInfo{Harness: ev.Segment.Harness, Model: ev.Segment.Model, Cwd: s.Session.Cwd}
		}
	}
}

// resync takes ai.state, makes it the snapshot, and tells every
// subscriber to resync. It reports false when the state could not be
// taken: the connection has ended, or the host did not answer within
// stateWait, the wait to write the request included; then it closes the
// connection, and the conversation ends for the view. Events that arrive meanwhile wait in the
// Client's buffer; those the new snapshot holds already are dropped by
// their seq.
func (r *Remote) resync() bool {
	ctx, cancel := context.WithTimeout(r.ctx, stateWait)
	sr, err := r.c.State(ctx)
	cancel()
	if err != nil {
		r.c.Close()
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return false
	}
	r.st = stateOf(sr)
	for sub := range r.subs {
		// A full queue drops what it holds and resyncs all the same.
		sub.Push(conv.Event{Kind: conv.KindResync})
	}
	r.hostEnded = sr.State.Status == conv.Ended
	return !r.hostEnded
}

// end ends the conversation for the view, once: the status of the last
// snapshot becomes ended (the host may have gone without saying so), every
// subscriber is ended, and the connection is closed. A second call waits
// for the first to have done all that.
func (r *Remote) end() {
	r.endOnce.Do(func() {
		r.mu.Lock()
		r.ended = true
		r.st.Status = conv.Ended
		subs := r.subs
		r.subs = nil
		r.mu.Unlock()
		for sub := range subs {
			sub.End()
		}
		r.cancel()
		r.c.Close()
		close(r.done)
	})
}

// Subscribe returns a bounded queue of the events from now on; an ended
// one once the conversation has ended.
func (r *Remote) Subscribe() *conv.Sub {
	var sub *conv.Sub
	sub = conv.NewSub(conv.QueueSize, func() {
		r.mu.Lock()
		delete(r.subs, sub)
		r.mu.Unlock()
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		sub.End()
		return sub
	}
	r.subs[sub] = struct{}{}
	return sub
}

// Snapshot returns the state with every event up to State.Seq folded in,
// as this view holds it; it never asks the host.
func (r *Remote) Snapshot() conv.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st.Clone()
}

// isEnded reports whether the conversation has ended for this view.
func (r *Remote) isEnded() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// Send sends a user message. Its images go by path only (Send, the
// request), and the host reads them; an image without a path, or more of
// them than a Send carries, is refused with ErrImagePaths rather than sent
// without them, and images to a host whose welcome does not say that it
// reads them with ErrImagesUnsupported.
func (r *Remote) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	if r.isEnded() {
		return "", conv.ErrEnded
	}
	if len(in.Images) > 0 && !r.welcome.Images {
		return "", ErrImagesUnsupported
	}
	ref, err := r.c.Send(ctx, in)
	return ref, convError(err)
}

// Answer answers the request with this id.
func (r *Remote) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.Answer(ctx, requestID, a))
}

// Interrupt ends the running turn; cancelQueued also drops the queue.
func (r *Remote) Interrupt(ctx context.Context, cancelQueued bool) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.Interrupt(ctx, cancelQueued))
}

// Switch moves the conversation to another harness and returns once the
// new harness runs; ctx bounds the host's wait for a running turn, its
// deadline as WaitMS and its end by ai.cancel (Client.Switch), and the
// view goes on after a switch given up.
func (r *Remote) Switch(ctx context.Context, to conv.SwitchTo) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.Switch(ctx, to))
}

// Rewind takes the conversation back to before a user message
// (Client.Rewind).
func (r *Remote) Rewind(ctx context.Context, to conv.RewindTo) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.Rewind(ctx, to))
}

// Fork makes a new conversation of this one and returns its id
// (Client.Fork).
func (r *Remote) Fork(ctx context.Context, at conv.ForkAt) (string, error) {
	if r.isEnded() {
		return "", conv.ErrEnded
	}
	id, err := r.c.Fork(ctx, at)
	return id, convError(err)
}

// SetTitle renames the conversation (Client.SetTitle); the title event
// that follows comes as every event does.
func (r *Remote) SetTitle(ctx context.Context, title string) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.SetTitle(ctx, title))
}

// Unqueue takes the queued message of ref back from the harness
// (conv.Unqueuer, Client.Unqueue).
func (r *Remote) Unqueue(ctx context.Context, ref harness.TurnRef) (harness.Input, error) {
	if r.isEnded() {
		return harness.Input{}, conv.ErrEnded
	}
	in, err := r.c.Unqueue(ctx, ref)
	return in, convError(err)
}

// StopAgent stops the agent of a running subagent item
// (conv.AgentStopper, Client.StopAgent).
func (r *Remote) StopAgent(ctx context.Context, item string) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.StopAgent(ctx, item))
}

// Item reads the whole item with this id from the host, in chunks of one
// snapshot of it, starting over when the item changed between two chunks
// (Client.Item). The reads of one Remote run one at a time: the host keeps
// one snapshot per connection, and two reads at once would make each
// other start over.
func (r *Remote) Item(ctx context.Context, id string) (harness.Item, error) {
	select {
	case r.items <- struct{}{}:
	case <-ctx.Done():
		return harness.Item{}, ctx.Err()
	case <-r.done:
		return harness.Item{}, conv.ErrEnded
	}
	defer func() { <-r.items }()
	if r.isEnded() {
		return harness.Item{}, conv.ErrEnded
	}
	it, err := r.c.Item(ctx, id)
	return it, convError(err)
}

// SetModel sets the model and the effort of the next turns.
func (r *Remote) SetModel(ctx context.Context, model, effort string) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.SetModel(ctx, model, effort))
}

// Compact asks the harness to compact its context.
func (r *Remote) Compact(ctx context.Context) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.Compact(ctx))
}

// Command runs one of the harness's slash commands.
func (r *Remote) Command(ctx context.Context, name, args string) error {
	if r.isEnded() {
		return conv.ErrEnded
	}
	return convError(r.c.Command(ctx, name, args))
}

// Complete returns the files an @ mention may complete prefix to. The host
// cut them to their bounds; they are cut again here, which changes nothing
// a host of this build sent, so that a view gets them bounded whatever
// answered.
func (r *Remote) Complete(ctx context.Context, prefix string) ([]string, error) {
	if r.isEnded() {
		return nil, conv.ErrEnded
	}
	paths, err := r.c.Complete(ctx, prefix)
	if err != nil {
		return nil, convError(err)
	}
	return conv.CutCompletions(paths), nil
}

// Agent reads the transcript of the agent of a subagent item from the
// host (ai.agent), which asks its harness: it is never part of the
// snapshot this view keeps. The doc comes cut to fit the wire; it is
// bounded again here (conv.CutAgent), which changes nothing a host of
// this build sent. A harness that keeps no transcripts, and a host older
// than ai.agent, give an error that is errors.ErrUnsupported; an item
// without one an error that is harness.ErrNoTranscript.
func (r *Remote) Agent(ctx context.Context, item, sub string) (harness.AgentDoc, error) {
	if r.isEnded() {
		return harness.AgentDoc{}, conv.ErrEnded
	}
	doc, err := r.c.Agent(ctx, item, sub)
	if err != nil {
		return harness.AgentDoc{}, convError(err)
	}
	return conv.CutAgent(doc), nil
}

// hostErr is an err of the host that is one of the errors a caller tells
// apart with errors.Is, and still the host's *Error, whose text says more:
// errors.ErrUnsupported for a call that is not offered, by the harness the
// conversation runs on (CodeNotOffered) or by a host that does not know
// the request (proto.CodeUnsupported), and harness.ErrNoTranscript for an
// agent that has no transcript (CodeNoTranscript).
type hostErr struct {
	is  error
	err *Error
}

func (e hostErr) Error() string   { return e.err.Error() }
func (e hostErr) Unwrap() []error { return []error{e.is, e.err} }

// convError is err as a conv.Conversation returns it: the end of the
// connection and an err of code ended are conv.ErrEnded, the codes of
// the conversation's own errors their conv errors, and the codes
// not-offered and unsupported errors.ErrUnsupported, the code
// no-transcript harness.ErrNoTranscript, and the codes not-installed and
// too-old harness.ErrNotInstalled and harness.ErrTooOld. Anything else is
// returned as it is.
func convError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrClosed) {
		return conv.ErrEnded
	}
	var we *Error
	if !errors.As(err, &we) {
		return err
	}
	switch we.Code {
	case CodeEnded:
		return conv.ErrEnded
	case CodeNoItem:
		return conv.ErrNoItem
	case CodeSameHarness:
		return conv.ErrSameHarness
	case CodeNoHarness:
		return conv.ErrNoHarness
	case CodeSwitching:
		return conv.ErrSwitching
	case CodeBusy:
		return conv.ErrBusy
	case CodeNotPrompt:
		return conv.ErrNotPrompt
	case CodeNoTitle:
		return conv.ErrNoTitle
	case CodeNotQueued:
		return conv.ErrNotQueued
	case CodeSuperseded:
		return conv.ErrSuperseded
	case CodeUncertain:
		return hostErr{conv.ErrUncertain, we}
	case CodeClientTooOld:
		return conv.ErrClientTooOld
	case CodeNoImage:
		return hostErr{conv.ErrNoImage, we}
	case CodeNoAgent:
		return hostErr{harness.ErrNoAgent, we}
	case CodeNotOffered, proto.CodeUnsupported:
		return hostErr{errors.ErrUnsupported, we}
	case CodeNoTranscript:
		return hostErr{harness.ErrNoTranscript, we}
	case CodeNotInstalled:
		return hostErr{harness.ErrNotInstalled, we}
	case CodeTooOld:
		return hostErr{harness.ErrTooOld, we}
	}
	return err
}
