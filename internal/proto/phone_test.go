package proto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/testkit/golden"
)

const phoneConversation = "3d4a6f1c-8b2e-4c7a-9f10-2b5e6d7c8a90"

// phoneExamples are the wire examples of phone.go: every message with the
// fields the phone and the hosts use, and the agent of a pane that names
// its conversation.
func phoneExamples() map[string]Msg {
	agent := Agent{Pane: "p52", Tab: "t17", Session: "s4", Kind: AgentAI, Status: StatusBlocked,
		Title: "Session expiry", Cwd: "/home/me/dev/orchard/session-expiry", Since: 1795000007000, Conversation: phoneConversation}
	return map[string]Msg{
		"ai.notice.json": Request(31, AIHostNotice{Conversation: phoneConversation, Event: NoticeQuestion,
			Notice: "q-6f0c1d2e3b4a59687786a5b4c3d2e1f0", Turn: "r3", At: 1795000007000,
			Title: "Session expiry", Cwd: "/home/me/dev/orchard/session-expiry", Harness: AIHarnessClaude}),
		"ai.notice-again.json": Request(32, AIHostNotice{Conversation: phoneConversation, Event: NoticeDone,
			Notice: "t-0a1b2c3d4e5f60718293a4b5c6d7e8f9", Turn: "r3", At: 1795000007000,
			Title: "Session expiry", Cwd: "/home/me/dev/orchard/session-expiry", Harness: AIHarnessCodex, Spawned: true, Again: true}),
		"ok-ai.notice.json":               OKReply(32, AIHostNoticeResult{Known: true}),
		"ai.open.json":                    Request(33, AIOpen{Conversation: phoneConversation, Cwd: "/home/me/dev/orchard/digest-twice", Name: "orchard-digest-twice"}),
		"ok-ai.open.json":                 OKReply(33, AIOpenResult{Pane: "p61", Tab: "t20", Session: "s9", Started: true}),
		"view.set-passive.json":           Request(34, ViewSet{Session: "s4", Tab: "t17", Pane: "p52", Passive: true}),
		"view.set-passive-clipboard.json": Request(35, ViewSet{Session: "s4", Pane: "p52", Passive: true, Clipboard: true}),
		"state.delta-conversation.json":   Request(0, Delta{Rev: 46, Changes: []Change{Put(agent)}}),
	}
}

// TestThePhoneExamplesAreWrittenFromTheirStructs: go test -update writes
// them; TestWireExamplesDecode round-trips them as every example.
func TestThePhoneExamplesAreWrittenFromTheirStructs(t *testing.T) {
	for name, m := range phoneExamples() {
		path := filepath.Join("testdata", "wire", name)
		got := string(m.Body) + "\n"
		if golden.Updating() {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run go test -update to write it); got:\n%s", err, got)
		}
		if string(want) != got {
			t.Errorf("%s holds\n  %s\nthe struct encodes as\n  %s", path, want, got)
		}
	}
}

func TestAiNoticeCheckRefusesEachBadField(t *testing.T) {
	good := AIHostNotice{Conversation: phoneConversation, Event: NoticeQuestion, Notice: "q-1", At: 1, Title: "t", Cwd: "/w", Harness: "claude"}
	if err := good.Check(); err != nil {
		t.Fatalf("a good notice: %v", err)
	}
	for name, change := range map[string]func(*AIHostNotice){
		"no conversation":   func(n *AIHostNotice) { n.Conversation = "" },
		"an unknown event":  func(n *AIHostNotice) { n.Event = "bored" },
		"no id":             func(n *AIHostNotice) { n.Notice = "" },
		"an id with a path": func(n *AIHostNotice) { n.Notice = "../x" },
		"a long id":         func(n *AIHostNotice) { n.Notice = strings.Repeat("a", MaxNoticeID+1) },
		"a long turn":       func(n *AIHostNotice) { n.Turn = strings.Repeat("a", MaxNoticeTurn+1) },
		"no time":           func(n *AIHostNotice) { n.At = 0 },
		"a relative cwd":    func(n *AIHostNotice) { n.Cwd = "w" },
		"a long title":      func(n *AIHostNotice) { n.Title = strings.Repeat("a", MaxAIHostTitle+1) },
	} {
		n := good
		change(&n)
		if n.Check() == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

func TestAiOpenCheckRefusesEachBadField(t *testing.T) {
	good := AIOpen{Conversation: phoneConversation, Cwd: "/w", Name: "w"}
	if err := good.Check(); err != nil {
		t.Fatalf("a good request: %v", err)
	}
	for name, change := range map[string]func(*AIOpen){
		"no conversation": func(q *AIOpen) { q.Conversation = "" },
		"a relative cwd":  func(q *AIOpen) { q.Cwd = "w" },
		"a NUL":           func(q *AIOpen) { q.Cwd = "/w\x00" },
		"a long cwd":      func(q *AIOpen) { q.Cwd = "/" + strings.Repeat("a", MaxAIPath) },
		"a long name":     func(q *AIOpen) { q.Name = strings.Repeat("a", MaxAIHostTitle+1) },
	} {
		q := good
		change(&q)
		if q.Check() == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

func TestAPushJobOfTheLongestFieldsFitsItsEnvironment(t *testing.T) {
	j := PushJob{Kind: PushNotice, Event: NoticeQuestion, Notice: strings.Repeat("a", MaxNoticeID), Conversation: phoneConversation,
		Turn: strings.Repeat("a", MaxNoticeTurn), Pane: "p1", Agent: AgentAI, Status: StatusBlocked, Since: 1, At: 1, Waits: 1,
		Title: strings.Repeat("\x01", MaxAIHostTitle), Cwd: "/" + strings.Repeat("a", MaxAIPath-1)}
	if s, ok := j.Encoded(); !ok {
		t.Fatalf("a job within the bounds of ai.host does not fit: %d", len(s))
	}
}
