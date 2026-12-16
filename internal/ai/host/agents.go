package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// The agents of subagent items (section 2 of docs/ai-plan.md, "Agent
// views"). A subagent item carries what the harness reports of its agent
// (harness.Item.Run): its id, model, tokens and last step. The agent's
// own transcript never enters the conversation: not the state, the
// events, the item log, search nor the context a switch carries. A view
// reads it on demand (conv.AgentReader), here through the harness
// session that runs the conversation, which reads it from its own
// storage (harness.AgentTranscripts): the host never opens a file of it.
//
// An agent the harness runs in the background (AgentRun.Background)
// outlives the turn that started it: its item stays running past the
// turn's end, until the harness reports its end. It is no turn: it never
// reopens the turn's outcome in the ledger, nor makes the status working,
// so the pane, the hub and a parent see the conversation idle once its
// turns are. A headless host does not end for being idle while one runs,
// and the host's keep-awake lock is held for it (bgAgents), inside a
// pane too, whose server sees the status idle: its harness would
// end with the host, and the agent with it. When the harness session that
// runs them ends, at a switch or the host's end, every item of it still
// running is closed as interrupted (closeRunning): no event of it will
// ever come, and a view would spin on it for good.

// agentWait bounds a read of an agent's transcript, the wait for a switch
// that swaps the harness included: a view reads it again while the agent
// runs, and a harness that does not answer in time is reported rather
// than waited for. It is a variable for the tests only.
var agentWait = 5 * time.Second

var _ conv.AgentReader = local{}

// agentHarness is the harness whose sessions name agents of each kind; an
// agent of another kind than the session's own is not in its storage.
var agentHarness = map[harness.AgentKind]harness.Name{
	harness.AgentTask:     harness.Claude,
	harness.AgentWorkflow: harness.Claude,
	harness.AgentThread:   harness.Codex,
}

// Agent reads the transcript of the agent of the subagent item with this
// id, or of sub, an agent below it (conv.AgentReader), from the harness
// session that runs the conversation, within agentWait and ctx. The item
// is looked up in the host's state, in the same step of the owner that
// picks the session, so that a switch cannot come between: while a
// switch waits for its turn the outgoing session reads it, and once the
// switch has begun to swap the harness the read waits for its end and
// asks the new one, which does not hold an agent of the harness before
// (agentHarness) and says so with harness.ErrNoTranscript. A session that
// keeps no transcripts returns errors.ErrUnsupported, an ended
// conversation conv.ErrEnded. What the session returns is bounded with
// conv.CutAgent, so that a local view gets what the wire would give,
// whole items aside.
func (l local) Agent(ctx context.Context, item, sub string) (harness.AgentDoc, error) {
	ctx, cancel := context.WithTimeout(ctx, agentWait)
	defer cancel()
	h := l.h
	var run harness.AgentRun
	var none error
	var name harness.Name
	s, err := l.session(ctx, callOther, func() <-chan struct{} {
		name = h.cur.name
		run, none = h.agentRun(item, name)
		return nil
	})
	if err != nil {
		return harness.AgentDoc{}, err
	}
	at, ok := s.(harness.AgentTranscripts)
	switch {
	case !ok:
		return harness.AgentDoc{}, fmt.Errorf("host: %s keeps no transcripts of its agents: %w", name, errors.ErrUnsupported)
	case none != nil:
		return harness.AgentDoc{}, none
	}
	doc, err := at.AgentTranscript(ctx, run, sub)
	if err != nil {
		return harness.AgentDoc{}, err
	}
	return conv.CutAgent(doc), nil
}

// agentRun returns the AgentRun of the item with this id, for a read by
// the session of the harness name, or an error that wraps
// harness.ErrNoTranscript when it has no agent that session could read:
// there is no such item, it is no subagent, the harness has not named its
// agent yet, or the agent is of another harness. Owner goroutine.
func (h *Host) agentRun(id string, name harness.Name) (harness.AgentRun, error) {
	it, ok := h.st.Find(id)
	shown := conv.CutText(id, refShown)
	switch {
	case !ok:
		return harness.AgentRun{}, fmt.Errorf("host: no item %q: %w", shown, harness.ErrNoTranscript)
	case it.Type != harness.ItemSubagent:
		return harness.AgentRun{}, fmt.Errorf("host: the item %q is no subagent: %w", shown, harness.ErrNoTranscript)
	case it.Run.ID == "":
		return harness.AgentRun{}, fmt.Errorf("host: the harness has not named the agent of the item %q yet: %w", shown, harness.ErrNoTranscript)
	}
	if of, ok := agentHarness[it.Run.Kind]; ok && of != name {
		return harness.AgentRun{}, fmt.Errorf("host: the agent of the item %q ran on %s, and the conversation runs on %s now: %w", shown, of, name, harness.ErrNoTranscript)
	}
	return it.Run, nil
}

// noteAgent keeps bgAgents current with the snapshot it of an item: the
// ids of the background agents whose items run. It reports whether the
// count went from none to some or back, which changes what the idle exit
// and the keep-awake lock see. Owner goroutine.
func (h *Host) noteAgent(it harness.Item) bool {
	before := len(h.bgAgents)
	if it.Type == harness.ItemSubagent && it.Run.Background && it.State == harness.ItemRunning {
		h.bgAgents[it.ID] = true
	} else {
		delete(h.bgAgents, it.ID)
	}
	return (before == 0) != (len(h.bgAgents) == 0)
}

// sameFinal reports whether it, a final snapshot, is the one the state
// holds already (prev, found), final too: a harness that reports the end
// of an agent twice, or once more with nothing new, has its item logged
// once.
func sameFinal(prev harness.Item, found bool, it harness.Item) bool {
	return found && prev.State != harness.ItemRunning && reflect.DeepEqual(prev, it)
}

// closeRunning closes every item still running as the harness session of
// l ends, as interrupted: background agents, which outlive their turn,
// and whatever else a harness that ended without ending its turn left.
// Each goes through apply as the harness's own snapshot would, so the
// state, the views and the item log get it. Owner goroutine, before the
// segment that follows begins or the host ends.
func (h *Host) closeRunning(l *live) {
	if l == nil {
		return
	}
	var open []harness.Item
	for _, it := range h.st.Items {
		if it.State == harness.ItemRunning {
			open = append(open, it)
		}
	}
	for _, it := range harness.CloseRunningItems(open) {
		h.apply(l, harness.Event{Kind: harness.KindItem, Item: &it})
	}
	clear(h.bgAgents)
	h.keepAwake()
}
