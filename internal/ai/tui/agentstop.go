package tui

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// Stopping one agent (section 2 of docs/ai-plan.md, "Agent views"). x on a
// running agent's row of the list over the composer (agentstrip.go) or of
// the agents' list (ctrl+t, sidebar.go), or in the view of an agent the
// conversation started (agentview.go), pressed twice within stopWindow on
// the same agent, asks the harness to stop that agent alone
// (conv.AgentStopper): the turn, the queue and the other agents go on,
// and the agent's card ends interrupted once the harness reports its end.
// The first x says what the second does, as r does before a rewind; from
// the second on the agent's row says stopping, until it has ended or the
// stop failed.
// Claude Code stops it with its stop_task control request; Codex has no
// request that stops one of its threads, so on Codex, and for a Codex
// thread's card, x says that it cannot. An agent of an agent's transcript,
// below the conversation's own, is no agent the host knows, and x in its
// view says so. Nothing else stops one agent: ctrl+c interrupts the turn
// as ever.

// stopWindow is how long after a first x on an agent a second one stops it.
const stopWindow = 2 * time.Second

// stopAgentKey is x on the running agent of the item id of the
// conversation: the first arms the stop, a second within stopWindow on the
// same agent asks for it.
func (m *Model) stopAgentKey(id string) tea.Cmd {
	it, ok := m.st.Find(id)
	if !ok || it.Type != harness.ItemSubagent || it.State != harness.ItemRunning {
		m.toast(ui.AI("agent-not-running"), toastNotice)
		return nil
	}
	as, ok := m.conv.(conv.AgentStopper)
	if !ok || it.Run.Kind == harness.AgentThread {
		m.toast(ui.AI("agent-stop-unsupported", string(m.st.Harness)), toastNotice)
		return nil
	}
	if m.stopArm.id != id || m.now().Sub(m.stopArm.at) > stopWindow {
		m.stopArm.id, m.stopArm.at = id, m.now()
		m.toast(ui.AI("agent-stop-confirm", agentTitle(it)), toastNotice)
		return nil
	}
	m.stopArm.id = ""
	if m.agentsStopping == nil {
		m.agentsStopping = map[string]time.Time{}
	}
	m.agentsStopping[id], m.dirty = it.Started, true
	title := agentTitle(it)
	return m.call(opStopAgent, func(ctx context.Context) doneMsg {
		return doneMsg{op: opStopAgent, id: id, text: title, err: as.StopAgent(ctx, id)}
	})
}

// agentStops reports whether the agent of item it was asked to stop and
// still runs. One that runs again under its item (Claude Code resumes an
// agent) began at another time.
func (m *Model) agentStops(it harness.Item) bool {
	began, ok := m.agentsStopping[it.ID]
	return ok && it.State == harness.ItemRunning && began.Equal(it.Started)
}

// agentStopped takes the outcome of a stop: a notice that the harness took
// it, or why it did not.
func (m *Model) agentStopped(msg doneMsg) {
	if msg.err != nil {
		delete(m.agentsStopping, msg.id)
	}
	switch {
	case errors.Is(msg.err, errors.ErrUnsupported):
		m.toast(ui.AI("agent-stop-unsupported", string(m.st.Harness)), toastNotice)
	case errors.Is(msg.err, harness.ErrNoAgent):
		m.toast(ui.AI("agent-not-running"), toastNotice)
	case msg.err != nil:
		m.toast(ui.AI("not-stopped", msg.err.Error()), toastError)
	default:
		m.toast(ui.AI("agent-stopping", string(m.st.Harness), msg.text), toastNotice)
	}
}
