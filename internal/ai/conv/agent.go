package conv

import (
	"context"

	"devtools/internal/ai/harness"
)

// AgentReader is offered by a Conversation whose host can read the
// transcript of a subagent or a workflow its harness ran: the agent of a
// subagent item (harness.Item.Run). The transcript never enters the
// conversation's state; a view reads it on demand, and again while the
// agent runs. A view finds out with a type assertion. A Conversation whose
// harness keeps no such transcripts (harness.AgentTranscripts) returns an
// error that is errors.ErrUnsupported, over the wire too.
type AgentReader interface {
	// Agent reads what an agent did. item is the id of a subagent item of
	// this conversation, which the host looks up in its own state for the
	// agent's harness.AgentRun: a view names the item, never the agent's
	// storage. sub is "" for that item's own agent, else an agent below
	// it (harness.AgentTranscripts): a workflow's agent, or a subagent item's
	// Run.ID in an AgentDoc read below that item, at any depth. It returns an
	// error wrapping harness.ErrNoTranscript when the item is no subagent,
	// has no agent id yet, or its transcript is not (or no longer) there.
	Agent(ctx context.Context, item, sub string) (harness.AgentDoc, error)
}

// AgentStopper is offered by a Conversation whose host can ask the harness
// to stop one agent it runs (harness.AgentStopper): the running turn, the
// queue and the other agents go on. A view finds out with a type
// assertion.
type AgentStopper interface {
	// StopAgent stops the agent of the running subagent item with this
	// id. It returns once the harness has taken the request; the agent's
	// end comes as its item does, interrupted. A harness that cannot stop
	// one agent returns an error that is errors.ErrUnsupported, over the
	// wire too; an item that is no running agent of the harness that runs
	// now one that wraps harness.ErrNoAgent.
	StopAgent(ctx context.Context, item string) error
}

// Unqueuer is offered by a Conversation whose host can take a queued
// message back from the harness before its turn starts, as a switch of
// harness takes the queue (harness.Session.Withdraw): a view pulls a
// message back into its composer to edit it, or drops it. A view finds
// out with a type assertion.
type Unqueuer interface {
	// Unqueue takes the queued message of ref, as Send returned it, back
	// from the harness, which then never runs it, and returns it as it was
	// sent: its text, and its images by their paths, without their bytes.
	// It leaves the queue the views see, and its turn ends as one that
	// never ran. A ref that is not queued (its turn has started, it was
	// steered, it is unknown) is ErrNotQueued; while a switch of harness
	// runs, which holds the queue, it is ErrSwitching.
	Unqueue(ctx context.Context, ref harness.TurnRef) (harness.Input, error)
}
