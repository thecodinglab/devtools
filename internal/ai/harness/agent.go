package harness

import (
	"context"
	"errors"
	"time"
)

// AgentTranscripts is offered by a Session whose harness keeps the
// transcripts of the agents it ran (the agent of a subagent item,
// Item.Run): claude writes them to files under its session's directory,
// codex keeps child threads it can read back. A host reads one on demand
// for a view; it never enters the conversation's state.
type AgentTranscripts interface {
	// AgentTranscript reads what the agent of run did. sub is "" for the
	// agent itself. Otherwise it names an agent below run's, to read that
	// agent's transcript instead: one of a workflow's agents
	// (AgentDoc.Agents[i].ID), or an agent that an agent below run started
	// (the Run.ID of a subagent item in that agent's AgentDoc.Items), at any
	// depth. The session reads it only when it can tell from its storage
	// that the agent is below run's (claude: the nested agent's parent
	// chain leads to run.ID); else ErrNoTranscript. The session finds the
	// transcript from run.ID and sub alone,
	// under its harness's own storage of this session: it rejects an id
	// that is not one (a path, a separator, a dot-dot) and never reads a
	// path a harness or a view handed it, nor follows a symlink out of
	// that storage. It returns an error wrapping ErrNoTranscript when there
	// is none (yet, or any more), and reads at most what AgentDoc's bounds
	// allow, skipping what is no part of a transcript.
	AgentTranscript(ctx context.Context, run AgentRun, sub string) (AgentDoc, error)
}

// AgentStopper is offered by a Session whose harness can stop one agent it
// runs without ending the turn or the other agents: claude's stop_task
// control request, which takes an agent's task id. A host stops one for a
// view that asks (conv.AgentStopper); codex's app-server offers no such
// request for its child threads, and its session does not offer it.
//
// StopAgent asks the harness to stop the agent of the running subagent
// item with this id, the session's own id of the item, and returns once
// the harness has taken the request. The agent's end comes as its item
// does, interrupted, in the events, as for an agent that ends by itself;
// StopAgent itself changes no item. An item that is no running agent of
// the session, or whose agent the harness has not named yet, is an error
// that wraps ErrNoAgent.
type AgentStopper interface {
	StopAgent(ctx context.Context, item string) error
}

// ErrNoAgent is wrapped by AgentStopper.StopAgent for an item that is no
// running agent the session can stop.
var ErrNoAgent = errors.New("no running agent to stop")

// ErrNoTranscript is wrapped by AgentTranscripts.AgentTranscript for an
// agent whose transcript cannot be found.
var ErrNoTranscript = noTranscript{}

type noTranscript struct{}

func (noTranscript) Error() string { return "no transcript for this agent" }

// AgentDoc is the transcript of one agent as items, and for a workflow the
// overview of its agents.
type AgentDoc struct {
	// Title names the agent: its description, or the workflow's name.
	Title string `json:"title,omitempty"`
	// State is the agent's state as its transcript tells it: running
	// while the harness still writes to it, else done, failed or
	// interrupted.
	State ItemState `json:"state"`
	// Items is the agent's transcript, oldest first, as the items a live
	// conversation would have had: its prompt as a user item, its
	// messages (agent items, all PhaseCommentary but the last answer,
	// PhaseFinal: for an agent that returned a structured answer, an agent
	// item of that answer, in place of the call that gave it), reasoning
	// and tool calls. At most MaxAgentItems, the newest kept; Omitted
	// counts those left out before them.
	Items   []Item `json:"items,omitempty"`
	Omitted int    `json:"omitted,omitempty"`
	// Phases and Agents are set for a workflow: its phase titles in
	// order, and one entry per agent it ran or queued, in the order they
	// started, at most MaxWorkflowAgents.
	Phases []string        `json:"phases,omitempty"`
	Agents []WorkflowAgent `json:"agents,omitempty"`
}

// WorkflowAgent is one agent of a workflow run.
type WorkflowAgent struct {
	// ID is the agent's id, for AgentTranscript's sub.
	ID string `json:"id"`
	// Label is what the workflow called the agent; Phase the title of the
	// phase it ran in, "" when the workflow had none.
	Label string `json:"label,omitempty"`
	Phase string `json:"phase,omitempty"`
	// Type is the agent's type, Model its model, when known.
	Type  string `json:"type,omitempty"`
	Model string `json:"model,omitempty"`
	// State is running while it runs, done or failed once it ended.
	State ItemState `json:"state"`
	// Tokens, Tools and Duration are 0 when unknown.
	Tokens   int64         `json:"tokens,omitempty"`
	Tools    int           `json:"tools,omitempty"`
	Duration time.Duration `json:"duration,omitempty"`
	// Result is a preview of what it returned (at most MaxAgentLast
	// bytes), Err how it failed.
	Result string `json:"result,omitempty"`
	Err    string `json:"err,omitempty"`
}

// The bounds of an AgentDoc.
const (
	MaxAgentItems     = 2000
	MaxWorkflowAgents = 1000
)
