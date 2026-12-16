package e2e

// A search of devtools ai across machines (P6a-6 of docs/ai-plan.md;
// section 2, "Machines"; section 5, "Search scopes"): devtools ai search
// --machines on the desktop dials the devtools server of every machine of
// its config through the fake ssh, which runs `devtools bridge` against
// that machine's state directory, and the server there answers ai.search
// by running its own image's `devtools ai search-answer` with its own
// environment: the conversations found are those of the other machine's
// state, by the Claude Code sessions of its HOME, which the desktop never
// reads. A machine whose link is blocked as no-server is skipped, and
// says so, while the others are still listed.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/ui"
)

// writeClaudeSession writes a Claude Code session of id in cwd under the
// HOME home, one question and its answer, as Claude Code 2.1.336 stores
// them in ~/.claude/projects/<cwd with / and . as ->/<id>.jsonl.
func writeClaudeSession(t *testing.T, home, cwd, id, question string) {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := func(v map[string]any) string {
		v["timestamp"], v["cwd"], v["sessionId"], v["gitBranch"] = "2026-12-01T09:00:00.000Z", cwd, id, "main"
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	text := line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": question}}) +
		line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
			"content": []map[string]any{{"type": "text", "text": "Looked into it."}}}})
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeConversation writes the record of a devtools ai conversation of id
// into the state directory of m, titled title, that worked in cwd and ran
// the Claude Code session session: one turn, and no item log, so that
// only the session holds what was said.
func writeConversation(t *testing.T, m *Machine, id, cwd, title, session string) {
	t.Helper()
	host, _ := os.Hostname()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	b, err := json.Marshal(map[string]any{
		"id": id, "machine": host, "cwd": cwd, "title": title, "origin": "tui",
		"created": at, "updated": at, "status_last": "idle", "endpoint_gen": 0, "turns": 1,
		"segments": []map[string]any{{"harness": "claude", "harness_session": session, "from_turn": 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(m.StateDir, "ai", "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAiSearchMachinesFindsAConversationOfAnotherMachineByAWordOfItsSession(t *testing.T) {
	t.Parallel()
	a, b := StartMachine(t, "desktop"), StartMachine(t, "macmini")
	Connect(t, a, b, "macmini", false)
	// The macbook has devtools but no server: its link fails as no-server.
	c := newMachine(t, "macbook")
	Connect(t, a, c, "macbook", false).Block("no-server")

	// A word no other file of either machine holds, in one Claude Code
	// session of each HOME, each in a directory of its own machine, that
	// a conversation of that machine ran.
	word := "quokkawords" + strconv.Itoa(os.Getpid()) + strconv.FormatInt(time.Now().UnixNano()%1e6, 10)
	const there, here = "7b1c9e2a-4f3d-4e8a-9c1b-2d3e4f5a6b7c", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	const thereConv, hereConv = "3c4d5e6f-7a8b-4c9d-8e0f-1a2b3c4d5e6f", "5e6f7a8b-9c0d-4e1f-a2b3-c4d5e6f7a8b9"
	parser, notes := filepath.Join(b.Home, "dev", "parser"), filepath.Join(a.Home, "dev", "notes")
	writeClaudeSession(t, b.Home, parser, there, "Why does the "+word+" test fail on the mini?")
	writeConversation(t, b, thereConv, parser, "The parser test", there)
	writeClaudeSession(t, a.Home, notes, here, "Write down the "+word+" plan.")
	writeConversation(t, a, hereConv, notes, "The plan", here)
	// The sessions Claude Code keeps itself are not conversations: one
	// of the macmini with the word, that no conversation ran, stays out.
	writeClaudeSession(t, b.Home, parser, "9f8e7d6c-5b4a-4392-8170-6f5e4d3c2b1a", "The "+word+" once more.")

	r := a.RunWith(RunOptions{Timeout: 90 * time.Second}, "ai", "search", word, "--machines", "--json")
	if r.Exit != 0 {
		t.Fatalf("ai search --machines = %d, stderr %q; the server of the macmini:\n%s", r.Exit, r.Stderr, b.ServerLog())
	}
	var doc struct {
		Scope         string `json:"scope"`
		Conversations []struct {
			Ref     string `json:"ref"`
			Snippet string `json:"snippet"`
			Cwd     string `json:"cwd"`
			Machine string `json:"machine"`
		} `json:"conversations"`
		Machines []struct {
			Name     string `json:"name"`
			Searched bool   `json:"searched"`
			Reason   string `json:"reason"`
		} `json:"machines"`
	}
	if err := json.Unmarshal([]byte(r.Stdout), &doc); err != nil {
		t.Fatalf("the document %q: %v", r.Stdout, err)
	}
	host, _ := os.Hostname()
	var got []string
	for _, cv := range doc.Conversations {
		got = append(got, cv.Machine+" "+cv.Ref)
	}
	slices.Sort(got)
	want := []string{host + " devtools:" + hereConv, "macmini devtools:" + thereConv}
	slices.Sort(want)
	if !slices.Equal(got, want) || doc.Scope != "all" {
		t.Fatalf("the search across machines found %v in the scope %s, want %v; stderr %q; the server of the macmini:\n%s",
			got, doc.Scope, want, r.Stderr, b.ServerLog())
	}
	// The macmini's conversation is the one of its state, in its
	// directory, found by its session in its HOME.
	for _, cv := range doc.Conversations {
		if cv.Machine == "macmini" && (cv.Cwd != parser || !strings.Contains(cv.Snippet, word)) {
			t.Errorf("the macmini's conversation is %+v", cv)
		}
	}
	var machines []string
	for _, m := range doc.Machines {
		machines = append(machines, m.Name+" "+strconv.FormatBool(m.Searched)+" "+m.Reason)
	}
	if want := []string{host + " true ", "macmini true ", "macbook false no-server"}; !slices.Equal(machines, want) {
		t.Errorf("the machines are %v, want %v", machines, want)
	}
	if skipped := ui.AI("machine-skipped", "macbook", "no-server", ""); !strings.Contains(r.Stderr, skipped+"\n") {
		t.Errorf("standard error does not say %q: %q", skipped, r.Stderr)
	}
}
