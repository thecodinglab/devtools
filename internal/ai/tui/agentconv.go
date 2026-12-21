package tui

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// The transcript of an agent as a conversation of its own: what a view
// shows in place when the user enters a subagent's card or a workflow's
// (agentview.go). The transcript never enters the conversation's state, its
// item log, its search or its carried context; it is read on demand from
// the harness's own storage, through the conversation's conv.AgentReader,
// and read again every agentEvery while the agent runs. agentConv holds
// the last read as a conv.State, so that the nested Model of the view draws
// it with the transcript, the cards and the search of any conversation,
// and tells that Model of a change with a resync event, which makes it take
// the snapshot anew; a read that changed nothing tells nothing.
//
// It is read-only: every call that would act (Send, Answer, Interrupt,
// Switch, Rewind, Fork, SetTitle, SetModel, Compact, Command, Complete)
// returns errors.ErrUnsupported, and the view offers none of them. It is
// an io.Closer of its own, held in the top view's connSet like the
// conversation of an attached child, so that leaving the view closes it,
// and only it: the conversation it reads from is the parent view's, which
// goes on. Its reads stop when it is closed, once the agent has ended,
// after one more once the card it was opened from has ended (finish), and
// for good when the conversation cannot read agents at all or has ended
// itself (conv.ErrEnded); a read that
// fails is tried again later, every failure doubling the wait up to
// agentBackoff, while the agent may still write its transcript. Once they
// stopped, leaving the view of an agent the transcript still shows
// running, whose own reads saw it end, makes one more (refresh).
//
// The view of a workflow (Run.Kind AgentWorkflow) is its overview, not a
// transcript: one row for each phase (itemPhase), with the agents that
// ran in it under it as subagent items whose Run.ID is the agent's id, so
// that the cards, the line cursor and enter of every other view open
// them. A subagent's card in an agent's transcript opens the same way: the
// view of an agent below the item the chain of views started from, at any
// depth, reads that item of the top conversation again, with sub set to
// the agent's id (harness.AgentTranscripts), which the host reads only
// when its storage tells that the agent is below that item's.

// agentEvery is the interval of the reads of a running agent's transcript.
// A variable for the tests.
var agentEvery = time.Second

// agentBackoff bounds the wait before the next read after reads that
// failed.
const agentBackoff = 30 * time.Second

// agentWait bounds one read of a transcript.
const agentWait = attachWait

// itemPhase is the type of the row of a phase in a workflow's overview: an
// item only the view makes, never a harness. A name, never shown.
const itemPhase harness.ItemType = "devtools-phase"

// agentConv is the conversation of one agent's transcript: the agent of
// the subagent item item of the top conversation, or the agent sub below
// it (a workflow's agent, or an agent that an agent below item started).
type agentConv struct {
	r         conv.AgentReader
	item, sub string
	overview  bool   // a workflow's overview, not a transcript
	title     string // the title before a read names one: that of the card
	ctx       context.Context
	cancel    context.CancelFunc

	mu      sync.Mutex
	st      conv.State
	err     error // the last read's error; nil once a read worked
	read    bool  // a read worked
	polling bool  // the reads go on
	fails   int   // reads that failed since the last that worked
	reads   int   // reads made, for the tests
	subs    map[*conv.Sub]struct{}
	closed  bool
	// ended is how the agent ended as the last read that worked tells it,
	// "" while it runs or before a read worked.
	ended harness.ItemState
	// last says that the card the view was opened from has ended (finish),
	// or that the reads that had stopped take one more (refresh): the next
	// read that starts is the last, whatever the transcript says.
	last bool
	wake chan struct{} // cuts the wait before the next read short: the last one
}

var _ conv.Conversation = (*agentConv)(nil)

// newAgentConv returns the conversation of the agent of card: an item of
// the conversation r reads from (item its id, sub "" for the card's own
// agent), or a card of a view below it, whose agent sub is read through
// the item item the chain of views started from. It has read nothing yet
// (load); its reads end with ctx.
func newAgentConv(ctx context.Context, r conv.AgentReader, item, sub string, card harness.Item) *agentConv {
	a := &agentConv{r: r, item: item, sub: sub, title: agentTitle(card), subs: map[*conv.Sub]struct{}{}, wake: make(chan struct{}, 1)}
	a.overview = card.Run.Kind == harness.AgentWorkflow
	a.ctx, a.cancel = context.WithCancel(ctx)
	a.polling = card.State == harness.ItemRunning
	a.st = conv.State{ID: a.id(), Title: a.title, Status: conv.Idle}
	if a.polling {
		a.st.Status = conv.Working
	}
	return a
}

// id is the id of the conversation's state: the item's, and the agent's
// of a workflow after it.
func (a *agentConv) id() string {
	if a.sub == "" {
		return a.item
	}
	return a.item + "/" + a.sub
}

// load makes the first read, bounded by ctx, before a view takes the
// snapshot; a failure is the view's to show (status).
func (a *agentConv) load(ctx context.Context) {
	doc, err := a.r.Agent(ctx, a.item, a.sub)
	a.take(doc, err)
}

// start reads again every agentEvery while the agent runs, on a goroutine
// of the group bg, which the top view's end waits for. It does nothing
// when the reads are over already. Once the card has ended (finish) the
// wait is cut short and the read that starts then is the last.
func (a *agentConv) start(bg *searchGroup) {
	a.mu.Lock()
	more := a.polling && !a.closed
	a.mu.Unlock()
	if !more || !bg.enter() {
		return
	}
	go func() {
		defer bg.leave()
		for {
			t := time.NewTimer(a.delay())
			select {
			case <-t.C:
			case <-a.wake:
			case <-a.ctx.Done():
			}
			t.Stop()
			if a.ctx.Err() != nil {
				return
			}
			a.mu.Lock()
			last := a.last
			a.mu.Unlock()
			rctx, cancel := context.WithTimeout(a.ctx, agentWait)
			doc, err := a.r.Agent(rctx, a.item, a.sub)
			cancel()
			if a.ctx.Err() != nil || !a.take(doc, err) || last {
				a.mu.Lock()
				a.polling = false
				a.mu.Unlock()
				return
			}
		}
	}()
}

// finish says that the card the view was opened from has ended, as the
// conversation it is read from says: the agent writes no more, even when
// its storage still says that it runs (a transcript whose end was never
// written, a workflow's journal left running). The reads then end after
// one more, which takes what the agent wrote last; the view keeps the last
// read that worked. It does nothing once the reads are over.
func (a *agentConv) finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last || !a.polling || a.closed {
		return
	}
	a.last = true
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// refresh makes one more read, on a goroutine of the group bg, once the
// reads have stopped: the view of an agent of the transcript that still
// runs there (one launched in the background, which the last read saw
// running) has read that agent's end, which a read of this transcript
// takes too (the harness settles such an agent from its storage). It does
// nothing while the reads go on, nor once closed.
func (a *agentConv) refresh(bg *searchGroup) {
	a.mu.Lock()
	if a.polling || a.closed {
		a.mu.Unlock()
		return
	}
	a.polling, a.last = true, true
	select {
	case a.wake <- struct{}{}:
	default:
	}
	a.mu.Unlock()
	a.start(bg)
}

// endedState is how the agent ended as the last read that worked tells
// it, "" while it runs or before a read worked.
func (a *agentConv) endedState() harness.ItemState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ended
}

// delay is the wait before the next read: agentEvery, doubled with every
// read after the first that failed since the last that worked, up to
// agentBackoff.
func (a *agentConv) delay() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := agentEvery
	for range min(max(a.fails-1, 0), 8) {
		d *= 2
	}
	return min(d, max(agentBackoff, agentEvery))
}

// take folds in a read and reports whether the reads go on: while the
// agent runs, as the transcript says, or, when the read failed, as the
// view knew before; never once the conversation cannot read agents, nor
// once it has ended (conv.ErrEnded: its host stopped, or the connection
// to it broke), which leaves the view the last read that worked. A
// change, the read's error included, is a resync event to every
// subscriber.
func (a *agentConv) take(doc harness.AgentDoc, err error) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	if a.closed {
		return false
	}
	if err != nil {
		changed := a.err == nil || a.err.Error() != err.Error()
		a.err = err
		a.fails++
		if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, conv.ErrEnded) {
			a.polling = false
		}
		if changed {
			a.changed()
		}
		return a.polling
	}
	a.fails = 0
	a.polling = doc.State == harness.ItemRunning
	a.ended = ""
	if doc.State != "" && !a.polling {
		a.ended = doc.State
	}
	st := a.state(doc)
	if a.err != nil || !a.read || !sameState(&a.st, &st) {
		st.Seq = a.st.Seq + 1
		a.st = st
		a.changed()
	}
	a.err, a.read = nil, true
	return a.polling
}

// changed tells every subscriber to take the snapshot anew. mu is held.
func (a *agentConv) changed() {
	for sub := range a.subs {
		sub.Push(conv.Event{Kind: conv.KindResync})
	}
}

// state is the conversation's state after a read of doc.
func (a *agentConv) state(doc harness.AgentDoc) conv.State {
	st := conv.State{ID: a.id(), Title: doc.Title, Status: conv.Idle}
	if st.Title == "" {
		st.Title = a.title
	}
	if doc.State == harness.ItemRunning {
		st.Status = conv.Working
	}
	if a.overview {
		st.Items = overviewItems(doc)
		return st
	}
	st.Items, st.Omitted = doc.Items, doc.Omitted
	return st
}

// sameState reports whether two states of the conversation show the same.
func sameState(a, b *conv.State) bool {
	if a.Title != b.Title || a.Status != b.Status || a.Omitted != b.Omitted || len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		x, y := a.Items[i], b.Items[i]
		if x.ID != y.ID || x.Type != y.Type || x.Phase != y.Phase || !sameItem(x, y) {
			return false
		}
	}
	return true
}

// status is what the view shows of the reads: the last one's error, nil
// once one worked, and whether one ever did.
func (a *agentConv) status() (err error, read bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err, a.read
}

// readCount is the number of reads made.
func (a *agentConv) readCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reads
}

// Close ends the reads and every subscription. The conversation the
// transcript is read from goes on.
func (a *agentConv) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	a.cancel()
	for sub := range a.subs {
		sub.End()
	}
	return nil
}

func (a *agentConv) Subscribe() *conv.Sub {
	a.mu.Lock()
	defer a.mu.Unlock()
	var sub *conv.Sub
	sub = conv.NewSub(conv.QueueSize, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.subs, sub)
	})
	if a.closed {
		sub.End()
		return sub
	}
	a.subs[sub] = struct{}{}
	return sub
}

func (a *agentConv) Snapshot() conv.State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.st.Clone()
}

// Item returns an item of the last read.
func (a *agentConv) Item(_ context.Context, id string) (harness.Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if it, ok := a.st.Find(id); ok {
		return it, nil
	}
	return harness.Item{}, harness.ErrNoTranscript
}

func (a *agentConv) Send(context.Context, harness.Input) (harness.TurnRef, error) {
	return "", errors.ErrUnsupported
}

func (a *agentConv) Answer(context.Context, string, harness.Answer) error {
	return errors.ErrUnsupported
}

func (a *agentConv) Interrupt(context.Context, bool) error { return errors.ErrUnsupported }

func (a *agentConv) Switch(context.Context, conv.SwitchTo) error { return errors.ErrUnsupported }

func (a *agentConv) Rewind(context.Context, conv.RewindTo) error { return errors.ErrUnsupported }

func (a *agentConv) SetTitle(context.Context, string) error { return errors.ErrUnsupported }

func (a *agentConv) Fork(context.Context, conv.ForkAt) (string, error) {
	return "", errors.ErrUnsupported
}

func (a *agentConv) SetModel(context.Context, string, string) error { return errors.ErrUnsupported }

func (a *agentConv) Compact(context.Context) error { return errors.ErrUnsupported }

func (a *agentConv) Command(context.Context, string, string) error { return errors.ErrUnsupported }

func (a *agentConv) Complete(context.Context, string) ([]string, error) {
	return nil, errors.ErrUnsupported
}

// overviewItems are the rows of a workflow's overview: the agents of no
// phase first, then each phase in the order the workflow names them, and
// those only its agents name after them, each followed by its agents in
// the order they started.
func overviewItems(doc harness.AgentDoc) []harness.Item {
	var order []string
	seen := map[string]bool{"": true}
	for _, p := range doc.Phases {
		if !seen[p] {
			seen[p] = true
			order = append(order, p)
		}
	}
	by := map[string][]int{}
	for i, ag := range doc.Agents {
		if !seen[ag.Phase] {
			seen[ag.Phase] = true
			order = append(order, ag.Phase)
		}
		by[ag.Phase] = append(by[ag.Phase], i)
	}
	items := make([]harness.Item, 0, len(doc.Agents)+len(order))
	add := func(idx []int) {
		for _, i := range idx {
			items = append(items, workflowAgentItem(doc.Agents[i], i))
		}
	}
	add(by[""])
	for i, p := range order {
		items = append(items, phaseItem(i, p, doc.Agents, by[p]))
		add(by[p])
	}
	return items
}

// workflowAgentItem is the row of agent ag, the i-th of its workflow: a
// subagent item whose Run.ID names it.
func workflowAgentItem(ag harness.WorkflowAgent, i int) harness.Item {
	id := ag.ID
	if id == "" {
		id = keyWorkflowAgent + strconv.Itoa(i)
	}
	state := ag.State
	if state == "" {
		state = harness.ItemRunning
	}
	return harness.Item{ID: id, Type: harness.ItemSubagent, State: state, Text: ag.Label, Agent: ag.Type,
		Result: ag.Result, Err: ag.Err, Duration: ag.Duration,
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: ag.ID, Model: ag.Model, Tokens: ag.Tokens, Tools: ag.Tools}}
}

// phaseItem is the row of phase i, title, whose agents are idx of agents:
// running while one of them runs, then failed when one of them failed,
// done once all are done, interrupted when they ended otherwise. Its
// Result counts the agents that ended, of all. A phase none of whose
// agents started has neither a state nor a count.
func phaseItem(i int, title string, agents []harness.WorkflowAgent, idx []int) harness.Item {
	it := harness.Item{ID: keyPhase + strconv.Itoa(i), Type: itemPhase, Text: title}
	ended, failed, running, done := 0, false, false, 0
	for _, j := range idx {
		switch agents[j].State {
		case harness.ItemRunning, "":
			running = true
			continue
		case harness.ItemFailed:
			failed = true
		case harness.ItemDone:
			done++
		}
		ended++
	}
	switch {
	case len(idx) == 0:
		return it // a phase none of whose agents started: no state, no count
	case running:
		it.State = harness.ItemRunning
	case failed:
		it.State = harness.ItemFailed
	case done == len(idx):
		it.State = harness.ItemDone
	default:
		it.State = harness.ItemInterrupted
	}
	it.Result = ui.AI("phase-count", strconv.Itoa(ended), strconv.Itoa(len(idx)))
	return it
}

// agentTitle is the title of the agent of a subagent item: its type and
// its task, the workflow's name; the tool's word when it has neither.
func agentTitle(it harness.Item) string {
	if it.Run.Kind == harness.AgentWorkflow {
		if t := firstLine(it.Text); t != "" {
			return t
		}
		return ui.AI("tool-workflow")
	}
	if t := ui.AI("agent-title", it.Agent, firstLine(it.Text)); t != "" {
		return t
	}
	return ui.AI("tool-agent")
}
