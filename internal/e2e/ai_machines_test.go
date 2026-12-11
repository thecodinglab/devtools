package e2e

// A search of devtools ai across machines (P6a-6 of docs/ai-plan.md;
// section 2, "Machines"; section 5, "Search scopes"): devtools ai search
// --machines on the desktop dials the devtools server of every machine of
// its config through the fake ssh, which runs `devtools bridge` against
// that machine's state directory, and the server there answers ai.search
// by running its own image's `devtools ai search-answer` with its own
// environment: the Claude Code sessions found are those of the other
// machine's HOME, which the desktop never reads. A machine whose link is
// blocked as no-server is skipped, and says so, while the others are
// still listed.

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

func TestAiSearchMachinesFindsAClaudeSessionOfAnotherMachineByItsWord(t *testing.T) {
	t.Parallel()
	a, b := StartMachine(t, "desktop"), StartMachine(t, "macmini")
	Connect(t, a, b, "macmini", false)
	// The macbook has devtools but no server: its link fails as no-server.
	c := newMachine(t, "macbook")
	Connect(t, a, c, "macbook", false).Block("no-server")

	// A word no other file of either machine holds, in one session of
	// each HOME, each in a directory of its own machine.
	word := "quokkawords" + strconv.Itoa(os.Getpid()) + strconv.FormatInt(time.Now().UnixNano()%1e6, 10)
	const there, here = "7b1c9e2a-4f3d-4e8a-9c1b-2d3e4f5a6b7c", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	writeClaudeSession(t, b.Home, filepath.Join(b.Home, "dev", "parser"), there, "Why does the "+word+" test fail on the mini?")
	writeClaudeSession(t, a.Home, filepath.Join(a.Home, "dev", "notes"), here, "Write down the "+word+" plan.")
	// A session of the macmini without the word stays out.
	writeClaudeSession(t, b.Home, filepath.Join(b.Home, "dev", "parser"), "9f8e7d6c-5b4a-4392-8170-6f5e4d3c2b1a", "Something else entirely.")

	r := a.RunWith(RunOptions{Timeout: 90 * time.Second}, "ai", "search", word, "--machines", "--json")
	if r.Exit != 0 {
		t.Fatalf("ai search --machines = %d, stderr %q; the server of the macmini:\n%s", r.Exit, r.Stderr, b.ServerLog())
	}
	var doc struct {
		Scope         string `json:"scope"`
		Conversations []struct {
			Ref     string `json:"ref"`
			Title   string `json:"title"`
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
	want := []string{host + " claude:" + here, "macmini claude:" + there}
	slices.Sort(want)
	if !slices.Equal(got, want) || doc.Scope != "all" {
		t.Fatalf("the search across machines found %v in the scope %s, want %v; stderr %q; the server of the macmini:\n%s",
			got, doc.Scope, want, r.Stderr, b.ServerLog())
	}
	// The macmini's session is the one of its HOME, in its directory.
	for _, cv := range doc.Conversations {
		if cv.Machine == "macmini" && (cv.Cwd != filepath.Join(b.Home, "dev", "parser") || !strings.Contains(cv.Title, word)) {
			t.Errorf("the macmini's session is %+v", cv)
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
