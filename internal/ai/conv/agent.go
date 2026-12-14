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
