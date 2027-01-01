package wire

import (
	"testing"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// The ids of the examples: a token as a host makes one and a client id
// whose time is 2026-12-29T09:41:00Z.
const (
	exampleToken  = "6f0c1d2e3b4a59687786a5b4c3d2e1f0"
	exampleClient = "01a2c12c-abe0-7a4b-8c1d-2e3f4a5b6c7d"
)

// featureExamples are the examples of the members behind Welcome.Features,
// of the errors they bring and of what else a phone reads and no other
// example shows: a question, an approval and a form in the events, the
// status, title and queue, and the calls of a conversation's menu.
func featureExamples() []example {
	question := harness.Request{ID: "q1", Kind: harness.RequestQuestion, Item: "toolu_ask1", Token: exampleToken,
		Questions: []harness.Question{{ID: "How should existing sessions be handled?", Header: "Sessions", Text: "How should existing sessions be handled?",
			Options: []harness.Option{{Label: "Convert on the next request", Description: "Nobody is logged out."}, {Label: "Sign everyone out once"}}, Other: true, Blocking: true}}}
	approval := harness.Request{ID: "q2", Kind: harness.RequestApproval, Title: "Bash", Text: "cd ../main && git stash list", Token: "00112233445566778899aabbccddeeff",
		Reason: "This command changes directory before running a version-control command.", Decisions: []string{"allow", "deny"}}
	form := harness.Request{ID: "7", Kind: harness.RequestElicitation, Title: "tiles", Text: "The tool server needs a region", Token: "ffeeddccbbaa99887766554433221100",
		Decisions: []string{"accept", "decline", "cancel"}, Schema: `{"type":"object","properties":{"region":{"type":"string"}},"required":["region"]}`}
	request := func(seq uint64, r harness.Request) proto.Msg {
		return proto.Encode(Event{Event: conv.Event{Seq: seq, Kind: conv.KindHarness, Harness: &harness.Event{Seq: seq + 30, At: at, Kind: harness.KindRequest, Request: &r}}})
	}
	errBody := func() any {
		return &struct {
			Code string `json:"code"`
			Text string `json:"text"`
		}{}
	}
	return []example{
		{"ai.hello-reply-features", proto.OKReply(1, Welcome{Version: Version, Conversation: "0f8e6a3c-2b1d-4c5e-9f70-1a2b3c4d5e6f", Gen: 3,
			Harness: harness.Claude, Images: true, Features: []string{FeatureStateLimit, FeatureClientID, FeatureRequestToken}}), &Welcome{}},
		{"ai.state-limit", proto.Request(2, State{Limit: 60, Bytes: 256 << 10}), &State{}},
		{"ai.state-reply-limit", proto.OKReply(2, StateReply{State: conv.State{ID: "0f8e6a3c-2b1d-4c5e-9f70-1a2b3c4d5e6f", Seq: 212, Status: conv.Blocked, Title: "Session expiry",
			Harness: harness.Claude, Session: harness.SessionInfo{Harness: harness.Claude, ID: "5d1c", Model: "claude-opus-5-5"}, Turn: "t9",
			Items:    []harness.Item{{ID: "a9", Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "The new lifetime is in and tested."}},
			Omitted:  318,
			Requests: []harness.Request{question}, Segments: []conv.Segment{{Harness: harness.Claude, Model: "claude-opus-5-5", Reported: true}}}}), &StateReply{}},
		{"ai.send-client", proto.Request(4, Send{Text: "then commit", Delivery: harness.Steer, Images: []string{"/home/me/.local/state/devtools/ai/images/0011223344556677/photo.jpeg"}, Client: exampleClient}), &Send{}},
		{"ai.err-uncertain", proto.ErrReply(4, CodeUncertain, "the host ended while it handed the message to the harness"), errBody()},
		{"ai.err-client-too-old", proto.ErrReply(4, CodeClientTooOld, "the conversation no longer keeps ids of that time"), errBody()},
		{"ai.err-no-image", proto.ErrReply(4, CodeNoImage, "the image \"photo.jpeg\" is gone"), errBody()},
		{"ai.answer-token", proto.Request(5, Answer{Request: "q1", Answers: map[string][]string{"How should existing sessions be handled?": {"Convert on the next request"}}, Token: exampleToken}), &Answer{}},
		{"ai.answer-decline", proto.Request(5, Answer{Request: "q2", Decision: "deny", Message: "use the benchmark of this tree", Token: "00112233445566778899aabbccddeeff"}), &Answer{}},
		{"ai.answer-form", proto.Request(5, Answer{Request: "7", Decision: "accept", Content: []byte(`{"region":"Tyrol"}`), Token: "ffeeddccbbaa99887766554433221100"}), &Answer{}},
		{"ai.err-superseded", proto.ErrReply(5, CodeSuperseded, "the question is no longer open"), errBody()},
		{"ai.turn-needs-you-token", proto.OKReply(13, TurnReply{Status: TurnNeedsYou, Turn: "r4", PendingQuestion: &Pending{Kind: harness.RequestQuestion,
			Questions: question.Questions, Request: "q1", Token: exampleToken}}), &TurnReply{}},
		{"ai.event-question", request(18, question), &Event{}},
		{"ai.event-approval", request(19, approval), &Event{}},
		{"ai.event-form", request(20, form), &Event{}},
		{"ai.event-resolved", proto.Encode(Event{Event: conv.Event{Seq: 21, Kind: conv.KindHarness, Harness: &harness.Event{Seq: 51, At: at, Kind: harness.KindResolved, Resolved: &harness.Resolved{ID: "q1"}}}}), &Event{}},
		{"ai.event-title", proto.Encode(Event{Event: conv.Event{Seq: 22, Kind: conv.KindTitle, Title: "Session expiry"}}), &Event{}},
		{"ai.event-queue", proto.Encode(Event{Event: conv.Event{Seq: 23, Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "r5", Text: "Then update the changelog."}}}}), &Event{}},
		{"ai.event-rewind", proto.Encode(Event{Event: conv.Event{Seq: 24, Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: "u4"}}}), &Event{}},
		{"ai.rewind", proto.Request(24, Rewind{Item: "u4", Interrupt: true}), &Rewind{}},
		{"ai.fork", proto.Request(25, Fork{Item: "u4"}), &Fork{}},
		{"ai.fork-reply", proto.OKReply(25, ForkReply{Conversation: "9c0d1e2f-3a4b-4c5d-8e6f-7a8b9c0d1e2f"}), &ForkReply{}},
		{"ai.title", proto.Request(26, Title{Title: "Session expiry"}), &Title{}},
		{"ai.unqueue", proto.Request(27, Unqueue{Ref: "r5"}), &Unqueue{}},
		{"ai.unqueue-reply", proto.OKReply(27, UnqueueReply{Text: "Then update the changelog."}), &UnqueueReply{}},
		{"ai.stopagent", proto.Request(28, StopAgent{Item: "toolu_task1"}), &StopAgent{}},
	}
}

func TestTheTimeOfAClientIdIsReadFromAVersionSevenUUID(t *testing.T) {
	if got, ok := ClientTime(exampleClient); !ok || got.UnixMilli() != 0x01a2c12cabe0 {
		t.Fatalf("the time of %s is %v %v", exampleClient, got.UnixMilli(), ok)
	}
	for _, id := range []string{"", "0f8e6a3c-2b1d-4c5e-9f70-1a2b3c4d5e6f", "01A2C12C-ABE0-7A4B-8C1D-2E3F4A5B6C7D", "01a2c12cabe07a4b8c1d2e3f4a5b6c7d", "01a2c12c-abe0-7a4b-0c1d-2e3f4a5b6c7d", "01a2c12c-abe0-7a4b-8c1d-2e3f4a5b6c7g"} {
		if _, ok := ClientTime(id); ok {
			t.Errorf("%q is taken for the id of a client", id)
		}
	}
}
