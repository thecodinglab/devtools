package fleet

import (
	"testing"

	"devtools/internal/proto"
)

// The conversation of an agent comes from another machine like the rest of
// its record: only the id of a conversation is kept.
func TestTheConversationOfAnAgentIsKeptOnlyWhenItIsAnId(t *testing.T) {
	const id = "0b9bd2a5-6d2f-4a8c-9e57-1c64b1b6f5a1"
	for in, want := range map[string]string{"": "", id: id, "../" + id: "", "\x1b[31m": ""} {
		a, ok := cleanAgent(proto.Agent{Pane: "p1", Tab: "t1", Session: "s1", Kind: proto.AgentAI, Conversation: in})
		if !ok || a.Conversation != want {
			t.Errorf("%q became %q, %t; want %q", in, a.Conversation, ok, want)
		}
	}
}
