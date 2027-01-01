package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
)

// example is one message of the family as it goes over the wire: msg is
// what the code builds, into a fresh value of the type it decodes as.
type example struct {
	name string
	msg  proto.Msg
	into any
}

var at = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// itemSum is the sum of a snapshot in the examples of ai.item.
const itemSum = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

func examples() []example {
	exit := 0
	cost := 0.0033
	state := conv.State{
		ID: "0f8e6a3c-2b1d-4c5e-9f70-1a2b3c4d5e6f", Seq: 12, Status: conv.Working, Title: "Fix the flaky test",
		Harness: harness.Claude,
		Session: harness.SessionInfo{Harness: harness.Claude, ID: "5d1c", Version: "2.1.336", Model: "claude-haiku-5-5"},
		Turn:    "t2",
		Items: []harness.Item{
			{ID: "u1", Turn: "t2", Type: harness.ItemUser, State: harness.ItemDone, Text: "Run the tests"},
			{ID: "c1", Turn: "t2", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...", Output: "ok", ExitCode: &exit},
		},
		History:  1,
		Queue:    []conv.Queued{{Ref: "r3", Text: "then commit"}},
		Segments: []conv.Segment{{Harness: harness.Claude, Model: "claude-haiku-5-5"}},
	}
	return append([]example{
		{"ai.hello", proto.Request(1, Hello{Version: Version, Role: RoleView}), &Hello{}},
		{"ai.hello-credential", proto.Request(1, Hello{Version: Version, Role: RoleTool, Credential: "c2VjcmV0"}), &Hello{}},
		{"ai.hello-reply", proto.OKReply(1, Welcome{Version: Version, Conversation: state.ID, Gen: 3, Harness: harness.Claude}), &Welcome{}},
		{"ai.hello-reply-spawned", proto.OKReply(1, Welcome{Version: Version, Conversation: state.ID, Gen: 1, Harness: harness.Codex, SpawnTurn: "r1"}), &Welcome{}},
		{"ai.state", proto.Request(2, State{}), &State{}},
		{"ai.state-reply", proto.OKReply(2, StateReply{State: state, Cut: []string{"c1"}}), &StateReply{}},
		{"ai.watch", proto.Request(3, Watch{}), &Watch{}},
		{"ai.event", proto.Encode(Event{Event: conv.Event{Seq: 13, Kind: conv.KindHarness, Harness: &harness.Event{
			Seq: 40, At: at, Kind: harness.KindDelta, Delta: &harness.Delta{Item: "a1", Field: harness.FieldText, Text: "Done."}}}}), &Event{}},
		{"ai.event-truncated", proto.Encode(Event{Event: conv.Event{Seq: 14, Kind: conv.KindHarness, Truncated: true, Harness: &harness.Event{
			Seq: 41, At: at, Kind: harness.KindItem, Item: &harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Output: "the first megabytes"}}}}), &Event{}},
		{"ai.event-status", proto.Encode(Event{Event: conv.Event{Seq: 15, Kind: conv.KindStatus, Status: conv.Idle}}), &Event{}},
		{"ai.event-resync", proto.Encode(Event{Event: conv.Event{Kind: conv.KindResync}}), &Event{}},
		{"ai.send", proto.Request(4, Send{Text: "then commit", Delivery: harness.Queue}), &Send{}},
		{"ai.send-reply", proto.OKReply(4, SendReply{Ref: "r3"}), &SendReply{}},
		{"ai.answer", proto.Request(5, Answer{Request: "q1", Answers: map[string][]string{"Which file?": {"main.go"}}}), &Answer{}},
		{"ai.interrupt", proto.Request(6, Interrupt{CancelQueued: true}), &Interrupt{}},
		{"ai.item", proto.Request(7, Item{ID: "c1", Offset: 2097152, Sum: itemSum}), &Item{}},
		{"ai.item-reply", proto.OKReply(7, ItemReply{ID: "c1", Offset: 0, Total: 9, Sum: itemSum, Data: []byte(`{"id":"c`)}), &ItemReply{}},
		{"ai.switch", proto.Request(8, Switch{Harness: harness.Codex, Model: "gpt-6-luna", Interrupt: true}), &Switch{}},
		{"ai.switch-reply", proto.OKReply(8, nil), &struct{}{}},
		{"ai.cancel", proto.Request(14, Cancel{Request: 8}), &Cancel{}},
		{"ai.event-segment", proto.Encode(Event{Event: conv.Event{Seq: 16, Kind: conv.KindSegment,
			Segment: &conv.Segment{Harness: harness.Codex, Model: "gpt-6-luna", AtItem: 12}}}), &Event{}},
		{"ai.tool", proto.Request(9, Tool{Name: "conversations_search", Arguments: json.RawMessage(`{"query":"parser","scope":"project"}`),
			Meta: json.RawMessage(`{"claudecode/toolUseId":"toolu_01"}`)}), &Tool{}},
		{"ai.tool-reply", proto.OKReply(9, ToolReply{Text: "One conversation matches.", Result: json.RawMessage(`{"machine":"box","scope":"project","conversations":[]}`)}), &ToolReply{}},
		{"ai.tool-failed", proto.OKReply(10, ToolReply{Text: "the index could not be read", IsError: true}), &ToolReply{}},
		{"ai.turn", proto.Request(11, Turn{Turn: "r3"}), &Turn{}},
		{"ai.turn-latest", proto.Request(12, Turn{}), &Turn{}},
		{"ai.turn-reply", proto.OKReply(11, TurnReply{Status: TurnIdle, Turn: "r3", TurnStatus: harness.TurnOK,
			FinalMessage: "Committed as 1f2e3d4.", Usage: &harness.Usage{In: 26571, CachedIn: 20480, Out: 42, ContextUsed: 26613, ContextMax: 1000000, CostUSD: &cost}}), &TurnReply{}},
		{"ai.turn-needs-you", proto.OKReply(13, TurnReply{Status: TurnNeedsYou, Turn: "r4", PendingQuestion: &Pending{
			Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "indentation", Header: "Indentation", Text: "Tabs or spaces?",
				Options: []harness.Option{{Label: "Tabs"}, {Label: "Spaces", Description: "Use spaces for indentation."}}, Other: true}}}}), &TurnReply{}},
		{"ai.turn-no-turn", proto.ErrReply(14, CodeNoTurn, "host: no turn of the ref r9"), &struct {
			Code string `json:"code"`
			Text string `json:"text"`
		}{}},
		{"ai.notify", proto.Request(20, Notify{Child: "7c4f2a9e-1d3b-4e5f-8a6b-9c0d1e2f3a4b", Turn: "r3"}), &Notify{}},
		{"ai.notify-reply", proto.OKReply(20, NotifyReply{Queued: false, Reason: NotifyBusy}), &NotifyReply{}},
		{"ai.err", proto.ErrReply(8, CodeSameHarness, "conv: the conversation runs on that harness already"), &struct {
			Code string `json:"code"`
			Text string `json:"text"`
		}{}},
	}, slices.Concat(controlExamples(), agentExamples(), featureExamples())...)
}

// agentExamples are the examples of ai.agent, its reply, the err of an
// item without a transcript, and an event of a subagent item with what
// its harness reports of the agent. The transcripts are made up.
func agentExamples() []example {
	sub := harness.Item{ID: "toolu_task1", Turn: "t2", Type: harness.ItemSubagent, State: harness.ItemRunning,
		Text: "Find where the parser is", Agent: "Explore",
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a3f9c2e1", Model: "claude-haiku-5-5", Background: true, Tokens: 5200, Tools: 4, Last: "Grep"}}
	return []example{
		{"ai.agent", proto.Request(21, Agent{Item: "toolu_task1"}), &Agent{}},
		{"ai.agent-sub", proto.Request(22, Agent{Item: "toolu_wf1", Sub: "w2"}), &Agent{}},
		{"ai.agent-reply", proto.OKReply(21, AgentReply{Doc: harness.AgentDoc{Title: "Find where the parser is", State: harness.ItemDone, Omitted: 3,
			Items: []harness.Item{
				{ID: "c4", Type: harness.ItemCommand, State: harness.ItemDone, Command: "rg -l parse", Output: "parse/parse.go\n"},
				{ID: "m5", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "It is in parse/parse.go."},
			}}}), &AgentReply{}},
		{"ai.agent-reply-workflow", proto.OKReply(22, AgentReply{Doc: harness.AgentDoc{Title: "review", State: harness.ItemRunning,
			Phases: []string{"Find", "Check"},
			Agents: []harness.WorkflowAgent{
				{ID: "w1", Label: "find", Phase: "Find", Type: "Explore", Model: "claude-haiku-5-5", State: harness.ItemDone,
					Tokens: 9100, Tools: 6, Duration: 42 * time.Second, Result: "Three call sites."},
				{ID: "w2", Label: "check", Phase: "Check", State: harness.ItemRunning},
			}}}), &AgentReply{}},
		{"ai.agent-no-transcript", proto.ErrReply(23, CodeNoTranscript, "host: the item \"msg1\" is no subagent: no transcript for this agent"), &struct {
			Code string `json:"code"`
			Text string `json:"text"`
		}{}},
		{"ai.event-subagent", proto.Encode(Event{Event: conv.Event{Seq: 17, Kind: conv.KindHarness, Harness: &harness.Event{
			Seq: 42, At: at, Kind: harness.KindItem, Item: &sub}}}), &Event{}},
	}
}

// controlExamples are the examples of the control calls: ai.model,
// ai.compact, ai.command and ai.complete, the reply of ai.complete, and
// the err of a call the harness does not offer.
func controlExamples() []example {
	return []example{
		{"ai.model", proto.Request(15, Model{Model: "claude-opus-5-5", Effort: "high"}), &Model{}},
		{"ai.compact", proto.Request(16, Compact{}), &Compact{}},
		{"ai.command", proto.Request(17, Command{Name: "review", Args: "main"}), &Command{}},
		{"ai.complete", proto.Request(18, Complete{Prefix: "internal/ai/"}), &Complete{}},
		{"ai.complete-reply", proto.OKReply(18, CompleteReply{Paths: []string{"internal/ai/conv/", "internal/ai/conv/conv.go"}}), &CompleteReply{}},
		{"ai.err-not-offered", proto.ErrReply(19, CodeNotOffered, "codex: running /review: unsupported operation"), &struct {
			Code string `json:"code"`
			Text string `json:"text"`
		}{}},
	}
}

// TestEveryMessageHasAGoldenExampleThatDecodesBackToIt: one JSON example
// per message under testdata, written by go test -update.
func TestEveryMessageHasAGoldenExampleThatDecodesBackToIt(t *testing.T) {
	for _, ex := range examples() {
		t.Run(ex.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := json.Indent(&buf, ex.msg.Body, "", "  "); err != nil {
				t.Fatal(err)
			}
			buf.WriteByte('\n')
			path := filepath.Join("testdata", ex.name+".golden")
			if golden.Updating() {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run go test -update to write it); got:\n%s", err, buf.String())
			}
			if msg, ok := golden.Diff(string(want), buf.String()); !ok {
				t.Fatalf("%s: %s", path, msg)
			}

			// The example reads back as a message of the family, with no
			// member its struct lacks, and encodes the same again.
			m, err := proto.ReadMsg(framed(t, want))
			if err != nil {
				t.Fatal(err)
			}
			if m.T != ex.msg.T || m.ID != ex.msg.ID {
				t.Fatalf("the example reads as %s %d", m.T, m.ID)
			}
			var fields map[string]json.RawMessage
			json.Unmarshal(m.Body, &fields)
			delete(fields, "t")
			delete(fields, "id")
			rest, _ := json.Marshal(fields)
			dec := json.NewDecoder(bytes.NewReader(rest))
			dec.DisallowUnknownFields()
			if err := dec.Decode(ex.into); err != nil {
				t.Fatalf("the example has a member its struct lacks: %v", err)
			}
			again, _ := json.Marshal(ex.into)
			if !sameJSON(t, again, rest) {
				t.Fatalf("decoded and encoded again:\n%s\nwant\n%s", again, rest)
			}
		})
	}
}

func framed(t *testing.T, body []byte) *bytes.Buffer {
	t.Helper()
	var compact, out bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteMsg(&out, proto.Msg{Body: compact.Bytes()}); err != nil {
		t.Fatal(err)
	}
	return &out
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var va, vb any
	if json.Unmarshal(a, &va) != nil || json.Unmarshal(b, &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func TestAnEventLargerThanTheWireLimitIsCutAndMarked(t *testing.T) {
	big := strings.Repeat("o", proto.MaxMessage+(1<<20))
	for _, he := range []harness.Event{
		{Seq: 1, Kind: harness.KindItem, Item: &harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Output: big}},
		{Seq: 2, Kind: harness.KindDelta, Delta: &harness.Delta{Item: "c1", Field: harness.FieldOutput, Text: big}},
		{Seq: 3, Kind: harness.KindRequest, Request: &harness.Request{ID: "r", Kind: harness.RequestElicitation, Text: big, Schema: big}},
	} {
		m := EncodeEvent(conv.Event{Seq: 9, Kind: conv.KindHarness, Harness: &he})
		if len(m.Body) > proto.MaxMessage {
			t.Fatalf("%s: %d bytes", he.Kind, len(m.Body))
		}
		var ev Event
		if err := m.Decode(&ev); err != nil {
			t.Fatal(err)
		}
		if !ev.Event.Truncated || ev.Event.Seq != 9 || ev.Event.Harness.Kind != he.Kind {
			t.Fatalf("%s: the cut event is %+v", he.Kind, ev.Event)
		}
	}
	if len(big) != proto.MaxMessage+(1<<20) {
		t.Fatal("EncodeEvent changed the event it was given")
	}
	small := EncodeEvent(conv.Event{Seq: 1, Kind: conv.KindStatus, Status: conv.Idle})
	var ev Event
	small.Decode(&ev)
	if ev.Event.Truncated {
		t.Fatal("a small event is marked truncated")
	}
}

func TestTheStateReplyCutsItemsThenDropsTheOldestToFit(t *testing.T) {
	s := conv.State{ID: "x", Items: make([]harness.Item, 0, 200)}
	for i := range 200 {
		s.Items = append(s.Items, harness.Item{ID: fmt.Sprintf("i%d", i), Text: strings.Repeat("t", 100<<10)})
	}
	s.History = 150
	m := FitState(5, s)
	if len(m.Body) > proto.MaxMessage {
		t.Fatalf("the reply takes %d bytes", len(m.Body))
	}
	var r StateReply
	if err := m.Decode(&r); err != nil {
		t.Fatal(err)
	}
	n := len(r.State.Items)
	if n == 0 || n == 200 || r.State.Omitted != 200-n || r.State.History != max(0, 150-(200-n)) {
		t.Fatalf("%d items, %d omitted, history %d", n, r.State.Omitted, r.State.History)
	}
	if r.State.Items[n-1].ID != s.Items[199].ID || len(r.Cut) != n || len(r.State.Items[0].Text) >= 100<<10 {
		t.Fatalf("the reply keeps the wrong items or does not list the cut ones: %d cut", len(r.Cut))
	}
	if len(s.Items[0].Text) != 100<<10 {
		t.Fatal("FitState changed the state it was given")
	}
}

func TestTheStateReplyKeepsTheNewestItemsWithinTheBoundsAskedFor(t *testing.T) {
	s := conv.State{ID: "x", Omitted: 3, History: 90, Segments: []conv.Segment{{AtItem: 0}, {AtItem: 80}},
		Requests: []harness.Request{{ID: "q", Text: strings.Repeat("?", 300<<10)}}}
	for i := range 100 {
		it := harness.Item{ID: fmt.Sprintf("i%d", i), Text: strings.Repeat("t", 10<<10)}
		if i%10 == 5 {
			it.Text = strings.Repeat("t", 100<<10)
		}
		s.Items = append(s.Items, it)
	}
	for _, c := range []struct {
		ask  State
		n    int
		cuts int
	}{
		{State{}, 100, 10},
		{State{Limit: 200}, 100, 10},
		{State{Limit: 6}, 6, 1},
		{State{Bytes: 200 << 10}, 14, 1}, // one cut to 64 KiB, 13 of 10 KiB
		{State{Limit: 20, Bytes: 200 << 10}, 14, 1},
		{State{Limit: 1, Bytes: 1}, 1, 0},
		{State{Bytes: 1}, 7, 1}, // MinStateBytes: 64 KiB and six of 10 KiB
	} {
		r := decodeState(t, FitStateWithin(1, s, c.ask))
		n := len(r.State.Items)
		size, _ := json.Marshal(r.State.Items)
		if c.ask.Bytes > 0 && len(size) > max(c.ask.Bytes, MinStateBytes) {
			t.Errorf("%+v: the items take %d bytes", c.ask, len(size))
		}
		if c.ask.Limit > 0 && n > c.ask.Limit || c.ask == (State{}) && n != 100 && r.State.Omitted == 3 {
			t.Errorf("%+v: %d items", c.ask, n)
		}
		if c.ask != (State{}) && c.ask.Limit != 200 && (n != c.n || len(r.Cut) != c.cuts) {
			t.Errorf("%+v: %d items, %d cut; want %d, %d", c.ask, n, len(r.Cut), c.n, c.cuts)
		}
		if r.State.Omitted != 103-n || r.State.History != max(0, 90-(100-n)) || r.State.Items[n-1].ID != "i99" {
			t.Errorf("%+v: %d omitted, history %d, the last item %s", c.ask, r.State.Omitted, r.State.History, r.State.Items[n-1].ID)
		}
		if len(r.State.Requests) != 1 || len(r.State.Requests[0].Text) != 300<<10 || len(r.State.Segments) != 2 || r.State.Segments[1].AtItem != 80 {
			t.Errorf("%+v: the requests or the segments changed", c.ask)
		}
	}
	if len(s.Items) != 100 || s.Omitted != 3 || len(s.Items[5].Text) != 100<<10 {
		t.Fatal("the state given was changed")
	}
}

func TestAnItemIsReadInChunksThatFitTheWire(t *testing.T) {
	it := harness.Item{ID: "c1", Type: harness.ItemCommand, Output: strings.Repeat("\x00é", 3<<20)}
	var all []byte
	for {
		r, err := ItemChunkOf(it, int64(len(all)))
		if err != nil {
			t.Fatal(err)
		}
		m := proto.OKReply(1, r)
		if len(m.Body) > proto.MaxMessage {
			t.Fatalf("a chunk takes %d bytes", len(m.Body))
		}
		all = append(all, r.Data...)
		if int64(len(all)) == r.Total {
			break
		}
	}
	var got harness.Item
	if err := json.Unmarshal(all, &got); err != nil || got.Output != it.Output {
		t.Fatalf("the chunks do not make the item: %v", err)
	}
	if _, err := ItemChunkOf(it, -1); err == nil {
		t.Fatal("a negative offset is taken")
	}
}

func TestAQueueLargerThanTheWireLimitIsCutToFitInTheEventAndTheSnapshot(t *testing.T) {
	// Two messages of just over 2 MiB each, each of which ai.send takes.
	text := strings.Repeat("q", 2<<20+100)
	queue := []conv.Queued{{Ref: "r1", Text: text}, {Ref: "r2", Text: "\x01" + text}}
	m := EncodeEvent(conv.Event{Seq: 7, Kind: conv.KindQueue, Queue: queue})
	if len(m.Body) > proto.MaxMessage {
		t.Fatalf("the queue event takes %d bytes", len(m.Body))
	}
	var ev Event
	if err := m.Decode(&ev); err != nil {
		t.Fatal(err)
	}
	if ev.Event.Kind != conv.KindQueue || !ev.Event.Truncated || ev.Event.Seq != 7 || len(ev.Event.Queue) != 2 ||
		ev.Event.Queue[1].Ref != "r2" || !strings.HasPrefix(text, ev.Event.Queue[0].Text) || len(ev.Event.Queue[0].Text) > QueueTextMax {
		t.Fatalf("the queue event is %s, truncated %v, %d messages", ev.Event.Kind, ev.Event.Truncated, len(ev.Event.Queue))
	}
	if len(queue[0].Text) != len(text) {
		t.Fatal("EncodeEvent changed the queue it was given")
	}

	r := decodeState(t, FitState(3, conv.State{ID: "x", Queue: queue}))
	if !r.QueueCut || len(r.State.Queue) != 2 || len(r.State.Queue[1].Text) > QueueTextMax {
		t.Fatalf("the snapshot holds %d queued messages, cut %v", len(r.State.Queue), r.QueueCut)
	}

	// So many messages that their refs alone do not fit: the last are
	// left out of both.
	many := make([]conv.Queued, 200_000)
	for i := range many {
		many[i] = conv.Queued{Ref: harness.TurnRef(fmt.Sprintf("00000000-0000-4000-8000-%012d", i)), Text: "x"}
	}
	if m := EncodeEvent(conv.Event{Seq: 8, Kind: conv.KindQueue, Queue: many}); len(m.Body) > proto.MaxMessage {
		t.Fatalf("a queue event of %d messages takes %d bytes", len(many), len(m.Body))
	}
	if r := decodeState(t, FitState(4, conv.State{ID: "x", Queue: many})); !r.QueueCut || len(r.State.Queue) == 0 || r.State.Queue[0].Ref != many[0].Ref {
		t.Fatalf("the snapshot of %d queued messages keeps %d", len(many), len(r.State.Queue))
	}

	// Any other event that cannot be cut becomes a resync.
	m = EncodeEvent(conv.Event{Seq: 9, Kind: conv.KindTitle, Title: strings.Repeat("t", proto.MaxMessage)})
	if err := m.Decode(&ev); err != nil || ev.Event.Kind != conv.KindResync || len(m.Body) > proto.MaxMessage {
		t.Fatalf("a title too long for the wire became %s (%v)", ev.Event.Kind, err)
	}
}

func TestTheSnapshotOfASessionWithTheMostCommandsADriverKeepsFits(t *testing.T) {
	if harness.MaxCommandsJSON > proto.MaxMessage/2 {
		t.Fatalf("the commands a driver keeps may take %d bytes of JSON, more than half a message", harness.MaxCommandsJSON)
	}
	// The worst list a driver keeps: every field at its bound, every byte
	// one that JSON spells in six; with a queue and items far too large.
	var cs []harness.Command
	for i := range 3 * harness.MaxCommands {
		cs = append(cs, harness.Command{
			Name:        fmt.Sprintf("c%d", i) + strings.Repeat("\x01", 2*harness.MaxCommandName),
			Description: strings.Repeat("<", 2*harness.MaxCommandDesc),
			Args:        strings.Repeat("\x01", 2*harness.MaxCommandArgs),
		})
	}
	s := conv.State{ID: "x", Session: harness.SessionInfo{Harness: harness.Claude, Commands: harness.CutCommands(cs)}}
	if j, _ := json.Marshal(s.Session.Commands); len(j) > harness.MaxCommandsJSON {
		t.Fatalf("the commands take %d bytes of JSON, more than the bound of %d", len(j), harness.MaxCommandsJSON)
	}
	for i := range 64 {
		s.Queue = append(s.Queue, conv.Queued{Ref: harness.TurnRef(fmt.Sprintf("q%d", i)), Text: strings.Repeat("q", 256<<10)})
		s.Items = append(s.Items, harness.Item{ID: fmt.Sprintf("i%d", i), Text: strings.Repeat("t", 256<<10)})
	}
	r := decodeState(t, FitState(6, s))
	if !reflect.DeepEqual(r.State.Session.Commands, s.Session.Commands) || len(r.State.Items) == 0 {
		t.Fatalf("the snapshot keeps %d commands and %d items", len(r.State.Session.Commands), len(r.State.Items))
	}
}

// decodeState decodes a reply of FitState and checks that it fits.
func decodeState(t *testing.T, m proto.Msg) StateReply {
	t.Helper()
	if len(m.Body) > proto.MaxMessage {
		t.Fatalf("the state reply takes %d bytes", len(m.Body))
	}
	var r StateReply
	if err := m.Decode(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAClientThatStopsReadingItsEventsStillGetsItsRepliesAndCloses(t *testing.T) {
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	burst := func() bool {
		for i := range 3 * EventBuffer {
			if proto.WriteMsg(host, EncodeEvent(conv.Event{Seq: uint64(i + 1), Kind: conv.KindStatus, Status: conv.Working})) != nil {
				return false
			}
		}
		return true
	}
	read, sent := make(chan struct{}), make(chan struct{})
	go func() {
		// The host answers ai.watch after a burst of events far larger
		// than the client's buffer, which nobody reads, and sends another
		// once the test has taken the first event. Sent at once, the
		// second burst could overflow the buffer while the test takes its
		// first event, and hand it an event the overflow was dropping
		// instead of the resync (about one run in thirteen on macOS).
		m, err := proto.ReadMsg(host)
		if err != nil || !burst() || proto.WriteMsg(host, proto.OKReply(m.ID, nil)) != nil {
			return
		}
		select {
		case <-read:
		case <-time.After(10 * time.Second):
			return
		}
		if burst() {
			close(sent)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Watch(ctx); err != nil {
		t.Fatalf("the reply did not come past the unread events: %v", err)
	}
	if first := <-c.Events(); first.Kind != conv.KindResync {
		t.Fatalf("the first event after the overflow is %s, want a resync", first.Kind)
	}
	close(read)

	// The second burst overflows the buffer again; Close still ends the
	// connection.
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Error("the client stopped reading the connection")
	}
	c.Close()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end a client whose events are not read")
	}
	if !errors.Is(c.Err(), ErrClosed) {
		t.Fatalf("the client ended with %v", c.Err())
	}
}

func TestAHostThatClosesWithTheRequestUnreadEndsTheClientWithErrClosed(t *testing.T) {
	// A host that refuses a peer closes the connection without reading
	// its hello. On Linux the unix socket then resets the client
	// (ECONNRESET) instead of ending it with EOF as on macOS; either way
	// the call ends with ErrClosed.
	path := filepath.Join(testkit.ShortTempDir(t), "h.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		// One byte read: the request has arrived, and the rest of it is
		// still unread when the connection closes.
		conn.Read(make([]byte, 1))
		conn.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Hello(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("Hello to a host that closed with it unread = %v, want ErrClosed", err)
	}
	if !errors.Is(c.Err(), ErrClosed) {
		t.Fatalf("the client ended with %v, want ErrClosed", c.Err())
	}
}

func TestASwitchCarriesWhatTheUserChoseAndItsRefusalComesBackAsItsCode(t *testing.T) {
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()
	got := make(chan Switch, 2)
	go func() {
		for i := range 2 {
			m, err := proto.ReadMsg(host)
			if err != nil {
				return
			}
			var s Switch
			m.Decode(&s)
			got <- s
			reply := proto.OKReply(m.ID, nil)
			if i == 1 {
				reply = proto.ErrReply(m.ID, CodeSameHarness, "conv: the conversation runs on that harness already")
			}
			if proto.WriteMsg(host, reply) != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	to := conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-luna", Interrupt: true}
	if err := c.Switch(ctx, to); err != nil {
		t.Fatal(err)
	}
	if s := <-got; s.Harness != to.Harness || s.Model != to.Model || !s.Interrupt {
		t.Fatalf("the host got %+v for %+v", s, to)
	}
	err := c.Switch(ctx, conv.SwitchTo{Harness: harness.Codex})
	var we *Error
	if !errors.As(err, &we) || we.Code != CodeSameHarness {
		t.Fatalf("a refused switch = %v, want an err of code %s", err, CodeSameHarness)
	}
	<-got
}

func TestATurnReplyAndItsRequestRoundTripThroughTheClient(t *testing.T) {
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()
	cost := 0.25
	want := TurnReply{Status: TurnIdle, Turn: "r1", TurnStatus: harness.TurnInterrupted, Err: "cut", FinalMessage: "done",
		FinalTruncated: true, Usage: &harness.Usage{In: 3, Out: 4, CostUSD: &cost},
		PendingQuestion: &Pending{Kind: harness.RequestQuestion, Title: "t", Questions: []harness.Question{{ID: "q", Text: "?"}}}}
	asked := make(chan Turn, 3)
	go func() {
		for i := range 3 {
			m, err := proto.ReadMsg(host)
			if err != nil {
				return
			}
			var r Turn
			if m.T != TypeTurn || m.Decode(&r) != nil {
				return
			}
			asked <- r
			reply := proto.OKReply(m.ID, want)
			switch i {
			case 1:
				reply = proto.ErrReply(m.ID, CodeNoTurn, "host: no turn of the ref r9")
			case 2:
				reply = proto.ErrReply(m.ID, proto.CodeUnsupported, "no request ai.turn")
			}
			if proto.WriteMsg(host, reply) != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := c.Turn(ctx, "r1")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Turn = %+v, %v; want %+v", got, err, want)
	}
	if r := <-asked; r.Turn != "r1" {
		t.Fatalf("the host was asked for %q", r.Turn)
	}
	_, err = c.Turn(ctx, "r9")
	var we *Error
	if !errors.As(err, &we) || we.Code != CodeNoTurn || errors.Is(err, ErrTurnUnsupported) {
		t.Fatalf("Turn of an unknown ref = %v, want an err of code %s", err, CodeNoTurn)
	}
	<-asked
	// A host older than ai.turn: the caller can tell it from an unknown
	// turn, and still sees the host's own error.
	_, err = c.Turn(ctx, "")
	if !errors.Is(err, ErrTurnUnsupported) || !errors.As(err, &we) || we.Code != proto.CodeUnsupported {
		t.Fatalf("Turn of an older host = %v, want ErrTurnUnsupported", err)
	}
	if r := <-asked; r.Turn != "" {
		t.Fatalf("the latest turn was asked for as %q", r.Turn)
	}
}

func TestAFinalMessageAndAPendingQuestionAreCutToTheirBounds(t *testing.T) {
	long := strings.Repeat("é", FinalMax) // two bytes a rune
	cut, ok := CutFinal(long)
	if !ok || len(cut) > FinalMax || !utf8.ValidString(cut) || !strings.HasPrefix(long, cut) {
		t.Fatalf("CutFinal kept %d bytes, cut %v", len(cut), ok)
	}
	if s, ok := CutFinal("short"); ok || s != "short" {
		t.Fatalf("CutFinal of a short message = %q, %v", s, ok)
	}

	huge := strings.Repeat("\x01", 1<<20)
	r := harness.Request{ID: "q", Kind: harness.RequestQuestion, Title: huge, Text: huge}
	for i := range 100 {
		q := harness.Question{ID: huge, Header: huge, Text: huge}
		for range 100 {
			q.Options = append(q.Options, harness.Option{Label: huge, Description: huge})
		}
		q.ID = fmt.Sprintf("q%d", i)
		r.Questions = append(r.Questions, q)
	}
	p := CutPending(r)
	if !p.Truncated || len(p.Questions) == 0 || len(p.Questions) >= 100 || p.Questions[0].ID != "q0" {
		t.Fatalf("the cut request has %d questions, truncated %v", len(p.Questions), p.Truncated)
	}
	m := proto.OKReply(1, TurnReply{Status: TurnNeedsYou, Turn: "r", FinalMessage: cut, PendingQuestion: &p})
	if len(m.Body) > proto.MaxMessage/8 {
		t.Fatalf("a reply with the longest final message and request takes %d bytes", len(m.Body))
	}
	if len(r.Title) != len(huge) || len(r.Questions) != 100 || len(r.Questions[0].Options) != 100 {
		t.Fatal("CutPending changed the request it was given")
	}
	small := CutPending(harness.Request{Kind: harness.RequestApproval, Title: "Run it?"})
	if small.Truncated || small.Title != "Run it?" {
		t.Fatalf("a small request became %+v", small)
	}
}

func TestAWriteToAHostThatDoesNotReadEndsWithItsContext(t *testing.T) {
	// net.Pipe has no buffer: a host that does not read blocks every write.
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	sent := make(chan error, 1)
	go func() {
		_, err := c.Send(ctx, harness.Input{Text: "a prompt the host never reads"})
		sent <- err
	}()
	// A second call waits for the writer, bounded by its own context.
	sctx, scancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer scancel()
	began := time.Now()
	if _, err := c.State(sctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a call waiting for a blocked writer = %v, want its deadline", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("a call waiting for a blocked writer returned after %v", took)
	}
	select {
	case err := <-sent:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a blocked write = %v, want its deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a blocked write outlived its context")
	}
	// Nothing of either frame went out, so the connection goes on.
	select {
	case <-c.Done():
		t.Fatalf("the connection ended with %v though no frame was cut", c.Err())
	default:
	}
	go func() {
		m, err := proto.ReadMsg(host)
		if err == nil {
			proto.WriteMsg(host, FitState(m.ID, conv.State{ID: "c"}))
		}
	}()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if st, err := c.State(ctx2); err != nil || st.State.ID != "c" {
		t.Fatalf("a call after the blocked ones = %+v, %v", st, err)
	}
}

func TestAWriteCutShortInTheMiddleOfAFrameEndsTheConnection(t *testing.T) {
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()
	// The host reads the length of the frame and then stops reading.
	go io.ReadFull(host, make([]byte, 4))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Send(ctx, harness.Input{Text: "half of it"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a write cut short = %v, want its deadline", err)
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a connection left in the middle of a frame goes on")
	}
}

func TestTheEndOfTheContextOfACallThatMayWaitInTheHostSendsAiCancelForIt(t *testing.T) {
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()
	msgs := make(chan proto.Msg, 16)
	go func() {
		for {
			m, err := proto.ReadMsg(host)
			if err != nil {
				return
			}
			msgs <- m
		}
	}()
	read := func() proto.Msg {
		t.Helper()
		select {
		case m := <-msgs:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("the host got nothing within 5s")
		}
		return proto.Msg{}
	}
	for _, call := range []func(ctx context.Context) error{
		func(ctx context.Context) error { return c.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) },
		func(ctx context.Context) error { _, err := c.Send(ctx, harness.Input{Text: "x"}); return err },
		func(ctx context.Context) error { return c.SetModel(ctx, "m", "") },
		func(ctx context.Context) error { return c.Compact(ctx) },
		func(ctx context.Context) error { return c.Command(ctx, "review", "") },
		func(ctx context.Context) error { _, err := c.Complete(ctx, "x"); return err },
		func(ctx context.Context) error { _, err := c.Agent(ctx, "toolu_task1", ""); return err },
	} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- call(ctx) }()
		req := read()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("%s cancelled = %v", req.T, err)
		}
		m := read()
		var cn Cancel
		if m.T != TypeCancel || m.Decode(&cn) != nil || cn.Request != req.ID || m.ID == req.ID {
			t.Fatalf("after %s %d was cancelled the host got %s %s", req.T, req.ID, m.T, m.Body)
		}
	}
	// A call that is not waited for in the host is not cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.State(ctx); done <- err }()
	read()
	cancel()
	<-done
	select {
	case m := <-msgs:
		t.Fatalf("after ai.state was given up the host got %s", m.Body)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestTheFourNewMessagesRoundTripOverTheWire: what the Client writes for
// SetModel, Compact, Command and Complete is the golden example of its
// request (controlExamples), id aside, and the golden replies come back as
// the calls' results: ok, the paths of ai.complete, and an err of code
// not-offered as the host's *Error.
func TestTheFourNewMessagesRoundTripOverTheWire(t *testing.T) {
	golden := map[string]proto.Msg{}
	for _, ex := range controlExamples() {
		b, err := os.ReadFile(filepath.Join("testdata", ex.name+".golden"))
		if err != nil {
			t.Fatalf("%v (run go test -update to write it)", err)
		}
		if golden[ex.name], err = proto.ReadMsg(framed(t, b)); err != nil {
			t.Fatal(err)
		}
	}
	// withID is a golden message with the id of the request it answers.
	withID := func(m proto.Msg, id uint64) proto.Msg {
		var fields map[string]json.RawMessage
		json.Unmarshal(m.Body, &fields)
		fields["id"], _ = json.Marshal(id)
		b, _ := json.Marshal(fields)
		return proto.Msg{T: m.T, ID: id, Body: b}
	}
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()
	go func() {
		for {
			m, err := proto.ReadMsg(host)
			if err != nil {
				return
			}
			name := m.T
			want, ok := golden[name]
			reply := proto.OKReply(m.ID, nil)
			switch {
			case !ok:
				reply = proto.ErrReply(m.ID, proto.CodeInvalid, "no golden example of "+m.T)
			case !sameJSON(t, withID(want, m.ID).Body, m.Body):
				reply = proto.ErrReply(m.ID, proto.CodeInvalid, "the request "+string(m.Body)+" is not its golden example "+string(want.Body))
			case name == TypeComplete:
				reply = withID(golden["ai.complete-reply"], m.ID)
			case name == TypeCommand:
				reply = withID(golden["ai.err-not-offered"], m.ID)
			}
			if proto.WriteMsg(host, reply) != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SetModel(ctx, "claude-opus-5-5", "high"); err != nil {
		t.Fatalf("SetModel = %v", err)
	}
	if err := c.Compact(ctx); err != nil {
		t.Fatalf("Compact = %v", err)
	}
	paths, err := c.Complete(ctx, "internal/ai/")
	if err != nil || !reflect.DeepEqual(paths, []string{"internal/ai/conv/", "internal/ai/conv/conv.go"}) {
		t.Fatalf("Complete = %q, %v", paths, err)
	}
	err = c.Command(ctx, "review", "main")
	var we *Error
	if !errors.As(err, &we) || we.Code != CodeNotOffered {
		t.Fatalf("Command = %v, want an err of code %s", err, CodeNotOffered)
	}
}

func TestACompleteReplyAlwaysFitsTheWire(t *testing.T) {
	// Paths at their bounds of nothing but a character JSON spells in six
	// bytes take more than a message: the last half goes until the rest
	// fits.
	paths := make([]string, 300)
	for i := range paths {
		paths[i] = strings.Repeat("<", 5000)
	}
	m := CompleteReplyMsg(1, paths)
	if len(m.Body) > proto.MaxMessage {
		t.Fatalf("the reply takes %d bytes", len(m.Body))
	}
	var r CompleteReply
	if err := m.Decode(&r); err != nil {
		t.Fatal(err)
	}
	if n := len(r.Paths); n != conv.MaxCompletions/2 || len(r.Paths[0]) != conv.MaxCompletionPath {
		t.Fatalf("the reply holds %d paths of %d bytes", n, len(r.Paths[0]))
	}
	// Paths as a harness returns them fit whole, up to the bound.
	m = CompleteReplyMsg(2, []string{"a.go", "b\x00.go"})
	if err := m.Decode(&r); err != nil || !reflect.DeepEqual(r.Paths, []string{"a.go", "b.go"}) {
		t.Fatalf("the reply holds %q, %v", r.Paths, err)
	}
}

func TestAPlanLargerThanTheWireLimitReachesTheViewAsItsFirstSteps(t *testing.T) {
	var steps []harness.Step
	for i := range 3000 {
		steps = append(steps, harness.Step{Text: fmt.Sprint(i, strings.Repeat(" step", 400)), Status: harness.StepPending, Active: strings.Repeat("doing ", 400)})
	}
	plan := harness.Item{ID: "t/plan", Turn: "t", Type: harness.ItemPlan, State: harness.ItemRunning, Steps: steps}
	if b, _ := json.Marshal(plan); len(b) <= proto.MaxMessage {
		t.Fatalf("the plan takes only %d bytes", len(b))
	}
	m := EncodeEvent(conv.Event{Seq: 3, Kind: conv.KindHarness, Harness: &harness.Event{Seq: 1, Kind: harness.KindItem, Item: &plan}})
	if len(m.Body) > proto.MaxMessage {
		t.Fatalf("the event takes %d bytes", len(m.Body))
	}
	var ev Event
	if err := m.Decode(&ev); err != nil {
		t.Fatal(err)
	}
	he := ev.Event.Harness
	if !ev.Event.Truncated || he.Kind != harness.KindItem || he.Item == nil || he.Item.ID != plan.ID || len(he.Item.Steps) == 0 {
		t.Fatalf("the plan reached the view as %+v", he)
	}
	if !strings.HasPrefix(steps[0].Text, he.Item.Steps[0].Text) {
		t.Fatalf("the first step is %q", he.Item.Steps[0].Text)
	}

	r := FitState(1, conv.State{ID: "x", Items: []harness.Item{plan}})
	var sr StateReply
	if err := r.Decode(&sr); err != nil {
		t.Fatal(err)
	}
	if len(sr.State.Items) != 1 || len(sr.Cut) != 1 || len(sr.State.Items[0].Steps) == 0 {
		t.Fatalf("the snapshot holds %d items, %d cut", len(sr.State.Items), len(sr.Cut))
	}
	if b, _ := json.Marshal(sr.State.Items[0]); len(b) > StateItemMax {
		t.Fatalf("the plan of the snapshot takes %d bytes", len(b))
	}
}
