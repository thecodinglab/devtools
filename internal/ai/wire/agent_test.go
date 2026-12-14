package wire

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// decodeAgent decodes the reply AgentReplyMsg made, which must fit.
func decodeAgent(t *testing.T, m proto.Msg) harness.AgentDoc {
	t.Helper()
	if len(m.Body) > proto.MaxMessage {
		t.Fatalf("the reply takes %d bytes, more than a message", len(m.Body))
	}
	var r AgentReply
	if err := m.Decode(&r); err != nil {
		t.Fatal(err)
	}
	return r.Doc
}

func TestAnAgentReplyCutsItemsThenDropsTheOldestToFit(t *testing.T) {
	// 300 items of 100 KiB, 30 MiB: each is cut to AgentItemMax, and the
	// oldest go until the rest fits.
	doc := harness.AgentDoc{Title: "a long one", State: harness.ItemRunning, Omitted: 5}
	for i := range 300 {
		doc.Items = append(doc.Items, harness.Item{ID: fmt.Sprintf("c%d", i), Type: harness.ItemCommand, State: harness.ItemDone,
			Command: "make", Output: strings.Repeat("é", 50<<10)})
	}
	got := decodeAgent(t, AgentReplyMsg(1, doc))
	n := len(got.Items)
	if n == 0 || n == len(doc.Items) || got.Omitted != doc.Omitted+len(doc.Items)-n {
		t.Fatalf("the reply holds %d of %d items, omitted %d", n, len(doc.Items), got.Omitted)
	}
	if got.Items[n-1].ID != "c299" || got.Title != doc.Title || got.State != doc.State {
		t.Fatalf("the reply holds %s last, title %q, state %s", got.Items[n-1].ID, got.Title, got.State)
	}
	for _, it := range got.Items {
		if len(it.Output) > AgentItemMax || !strings.HasPrefix(doc.Items[0].Output, it.Output) {
			t.Fatalf("the item %s holds %d bytes of output, not a prefix of its own within %d", it.ID, len(it.Output), AgentItemMax)
		}
	}
	// No more than needed went: one more item would not have fit.
	more := got
	more.Items = append([]harness.Item{got.Items[0]}, got.Items...)
	if len(proto.OKReply(1, AgentReply{Doc: more}).Body) <= proto.MaxMessage-AgentItemMax {
		t.Fatalf("the reply dropped more items than it had to: %d left", n)
	}
	if len(doc.Items) != 300 || len(doc.Items[0].Output) != 100<<10 {
		t.Fatal("AgentReplyMsg changed the doc it was given")
	}

	// A doc beyond MaxAgentItems keeps the newest of them, whole when they
	// fit.
	doc = harness.AgentDoc{}
	for i := range harness.MaxAgentItems + 500 {
		doc.Items = append(doc.Items, harness.Item{ID: fmt.Sprint(i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "ok"})
	}
	got = decodeAgent(t, AgentReplyMsg(2, doc))
	if len(got.Items) != harness.MaxAgentItems || got.Omitted != 500 || got.Items[0].ID != "500" {
		t.Fatalf("the reply holds %d items from %s, omitted %d", len(got.Items), got.Items[0].ID, got.Omitted)
	}
}

func TestAnAgentReplyOfAWorkflowFitsWhateverItsAgentsSay(t *testing.T) {
	// A thousand agents whose strings are all control characters, which
	// JSON spells in six bytes each, at and beyond their bounds: they do
	// not fit as they are, even with no item, and are cut shorter.
	ctl := strings.Repeat("\x01", 4<<10)
	doc := harness.AgentDoc{Title: ctl, Phases: []string{ctl}}
	for i := range harness.MaxWorkflowAgents + 10 {
		doc.Agents = append(doc.Agents, harness.WorkflowAgent{ID: fmt.Sprintf("w%d", i), Label: ctl, Phase: ctl, Type: ctl, Model: ctl,
			State: harness.ItemDone, Result: ctl, Err: ctl})
	}
	doc.Agents[3].ID = strings.Repeat("x", conv.MaxAgentField+1)
	doc.Items = []harness.Item{{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "hi"}}
	got := decodeAgent(t, AgentReplyMsg(1, doc))
	if len(got.Items) != 0 || got.Omitted != 1 {
		t.Fatalf("the reply holds %d items, omitted %d", len(got.Items), got.Omitted)
	}
	if len(got.Agents) != harness.MaxWorkflowAgents {
		t.Fatalf("the reply holds %d agents", len(got.Agents))
	}
	for i, a := range got.Agents {
		want := fmt.Sprintf("w%d", i)
		if i == 3 {
			want = "" // too long to name anything once cut
		}
		if a.ID != want || len(a.Label) >= conv.MaxAgentField || len(a.Result) > harness.MaxAgentLast {
			t.Fatalf("the agent %d came as %q with a label of %d bytes and a result of %d", i, a.ID, len(a.Label), len(a.Result))
		}
	}

	// A workflow as it comes fits whole.
	small := harness.AgentDoc{Title: "review", Phases: []string{"Find"}, Agents: []harness.WorkflowAgent{
		{ID: "w1", Label: "find", Phase: "Find", State: harness.ItemDone, Duration: time.Second, Result: "Three call sites."}}}
	if got := decodeAgent(t, AgentReplyMsg(2, small)); !reflect.DeepEqual(got, small) {
		t.Fatalf("a small workflow came as %+v", got)
	}
}

func TestTheErrorsOfAiAgentAreTheConversationsOwnOnTheClientSide(t *testing.T) {
	conn, host := net.Pipe()
	defer host.Close()
	c := NewClient(conn)
	defer c.Close()
	doc := harness.AgentDoc{Title: "t", State: harness.ItemDone, Items: []harness.Item{{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "hi"}}}
	go func() {
		for {
			m, err := proto.ReadMsg(host)
			if err != nil {
				return
			}
			var r Agent
			m.Decode(&r)
			reply := AgentReplyMsg(m.ID, doc)
			switch r.Item {
			case "none":
				reply = proto.ErrReply(m.ID, CodeNoTranscript, "host: no item \"none\": no transcript for this agent")
			case "plain":
				reply = proto.ErrReply(m.ID, CodeNotOffered, "host: codex keeps no transcripts of its agents")
			case "old":
				reply = proto.ErrReply(m.ID, proto.CodeUnsupported, "no request ai.agent")
			case "gone":
				reply = proto.ErrReply(m.ID, CodeEnded, "conv: the conversation has ended")
			}
			if r.Sub != "" && r.Sub != "w1" {
				reply = proto.ErrReply(m.ID, proto.CodeInvalid, "sub "+r.Sub)
			}
			if proto.WriteMsg(host, reply) != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := c.Agent(ctx, "toolu_task1", "w1")
	if err != nil || !reflect.DeepEqual(got, doc) {
		t.Fatalf("Agent = %+v, %v", got, err)
	}
	for item, want := range map[string]error{
		"none":  harness.ErrNoTranscript,
		"plain": errors.ErrUnsupported,
		"old":   errors.ErrUnsupported,
		"gone":  conv.ErrEnded,
	} {
		_, err := c.Agent(ctx, item, "")
		if err = convError(err); !errors.Is(err, want) {
			t.Errorf("the agent of %s = %v, want %v", item, err, want)
		}
		var we *Error
		if want != conv.ErrEnded && !errors.As(err, &we) {
			t.Errorf("the agent of %s = %v, which is not the host's *Error any more", item, err)
		}
	}
}

// What conv.Fit does not cut, the names of a change's files, its cwd, its
// server and tool, can make an item longer than AgentItemMax: the reply
// cuts them too, then drops the last files of a change of too many, and
// leaves out only an item that is still too long, never the items before
// it. Every item of the reply fits AgentItemMax.
func TestAnAgentReplyFitsEveryItemWithoutSacrificingTheOthers(t *testing.T) {
	ok := func(i int) harness.Item {
		return harness.Item{ID: fmt.Sprintf("m%d", i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "fine"}
	}
	long := strings.Repeat("\x01", 1<<20) // 6 MiB of JSON, past a message
	for _, tc := range []struct {
		name string
		last harness.Item
		kept bool
	}{
		{"a long path", harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone,
			Files: []harness.File{{Path: long, Op: harness.FileAdd, MovePath: long, Diff: "+x\n"}}}, true},
		{"a long cwd, server and tool", harness.Item{ID: "f2", Type: harness.ItemMCP, State: harness.ItemDone,
			Cwd: long, Server: long, Tool: long}, true},
		{"many files", harness.Item{ID: "f3", Type: harness.ItemFileChange, State: harness.ItemDone,
			Files: slices.Repeat([]harness.File{{Path: strings.Repeat("p", 200), Op: harness.FileUpdate}}, 20000)}, true},
		{"a long id", harness.Item{ID: long, Type: harness.ItemAgent, State: harness.ItemDone, Text: "x"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := harness.AgentDoc{State: harness.ItemDone, Items: []harness.Item{ok(1), ok(2), ok(3), tc.last}}
			got := decodeAgent(t, AgentReplyMsg(1, doc))
			want := 4
			if !tc.kept {
				want = 3
			}
			if len(got.Items) != want || len(got.Items) > 0 && got.Items[0].ID != "m1" || got.Omitted != 4-want {
				t.Fatalf("the reply holds %d items, omitted %d; want %d from m1", len(got.Items), got.Omitted, want)
			}
			for _, it := range got.Items {
				if n := jsonLen(it); n > AgentItemMax {
					t.Fatalf("the item %.20q takes %d bytes, more than %d", it.ID, n, AgentItemMax)
				}
			}
			if tc.kept {
				if it := got.Items[3]; it.ID != tc.last.ID || it.Type != tc.last.Type || len(it.Files) == 0 && len(tc.last.Files) > 0 {
					t.Fatalf("the long item came as %.80q, %s, %d files", it.ID, it.Type, len(it.Files))
				}
			}
		})
	}
}
