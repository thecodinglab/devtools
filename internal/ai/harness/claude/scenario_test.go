package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

// The scenarios in testdata/*.ndjson are cut from the P0 recordings in
// testdata/p0; each file's header says from where and what was changed.
// A scenario is played to a session as the user would drive it: every >
// line the transcript expects from the client is produced by the Session
// call that writes it (a user message by Send, an interrupt by Interrupt,
// the answer to can_use_tool by Answer), and a note "# act queue" sends
// the next user message with Delivery queue at that point, which the
// driver must hold until the running turn's result. The events go to
// testdata/<scenario>.events.golden, written by go test -update and
// reviewed by hand.
//
// The scenarios of carriedOptions start their session with those options
// instead of the cwd alone. Their argv directive is the driver's own
// command line for the options, not the recording's, and the test holds
// the driver to it; the files the options make are checked as well.

func TestEveryScenarioReplaysToItsEventGolden(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "*.ndjson"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".ndjson")
		t.Run(name, func(t *testing.T) {
			events := playScenario(t, path)
			aitest.AssertEvents(t, filepath.Join("testdata", name+".events.golden"), events)
		})
	}
}

// playScenario plays a scenario to a session of the test driver and
// returns its events.
func playScenario(t *testing.T, path string) []harness.Event {
	t.Helper()
	tr, err := aitest.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := aitest.NewReplay(t, tr)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	o := harness.Options{Cwd: tr.Cwd}
	carried := carriedOptions[strings.TrimSuffix(filepath.Base(path), ".ndjson")]
	if carried != nil {
		o = carried()
		o.Cwd = tr.Cwd
	}
	hs, err := testDriver().Start(ctx, r, o)
	if err != nil {
		t.Fatal(err)
	}
	s := hs.(*Session)
	if carried != nil {
		checkCarried(t, o, tr.Argv, r.Last().Argv())
	}
	// The catch-up block the driver puts before the first message: the
	// Send of that message takes the text after it.
	block := harness.PrependCatchUp(harness.RenderCatchUp(o.CatchUp, o.From, o.CarryMax), "")
	got := make(chan []harness.Event, 1)
	go func() { got <- aitest.Collect(t, s.Events(), 30*time.Second) }()

	held := map[int]bool{} // the > lines sent early with Delivery queue
	done := map[int]bool{}
	for {
		l, err := r.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if done[l.N] {
			// Written by the driver later, or already: wait for it.
			time.Sleep(time.Millisecond)
			continue
		}
		done[l.N] = true
		settle(t, s, tr, l.N)
		if !held[l.N] {
			act(t, ctx, s, l, block)
		}
		for _, n := range notesAfter(tr, l.N) {
			if n.Text != "act queue" {
				continue
			}
			next := nextClient(tr, n.N)
			if next == nil {
				t.Fatalf("%s:%d: no > line after the act", path, n.N)
			}
			held[next.N] = true
			if _, err := s.Send(ctx, harness.Input{Text: userText(t, next.Text), Delivery: harness.Queue}); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.Close()
	return <-got
}

// settle waits until the session has handled every harness line before
// the line numbered n, so that a call the test makes next lands after
// their events, as it would in a session where the user acts after
// seeing them.
func settle(t *testing.T, s *Session, tr *aitest.Transcript, n int) {
	t.Helper()
	want := int64(0)
	for _, l := range tr.Lines {
		if l.N >= n {
			break
		}
		if l.Kind == aitest.Harness {
			want++
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.handled.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("the session handled %d harness lines, want %d before line %d", s.handled.Load(), want, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// act makes the Session call that writes the client line l. A user
// message that starts with the catch-up block is sent as the text after it.
func act(t *testing.T, ctx context.Context, s *Session, l aitest.Line, block string) {
	t.Helper()
	var f struct {
		Type     string `json:"type"`
		Priority string `json:"priority"`
		Request  struct {
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
		} `json:"request"`
		Response struct {
			RequestID string `json:"request_id"`
			Response  struct {
				UpdatedInput struct {
					Answers map[string]string `json:"answers"`
				} `json:"updatedInput"`
			} `json:"response"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(l.Text), &f); err != nil {
		t.Fatalf("line %d: %v", l.N, err)
	}
	var err error
	switch {
	case f.Type == "user":
		d := harness.Steer // written at once, whether a turn runs or not
		if f.Priority == "now" {
			d = harness.Now
		}
		text := userText(t, l.Text)
		if block != "" {
			text = strings.TrimPrefix(text, block+"\n\n")
		}
		_, err = s.Send(ctx, harness.Input{Text: text, Delivery: d})
	case f.Type == "control_request" && f.Request.Subtype == "initialize":
		// Start wrote it.
	case f.Type == "control_request" && f.Request.Subtype == "interrupt":
		err = s.Interrupt(ctx, false)
	case f.Type == "control_request" && f.Request.Subtype == "set_model":
		err = s.SetModel(ctx, f.Request.Model, "")
	case f.Type == "control_response":
		a := harness.Answer{Answers: map[string][]string{}}
		for q, label := range f.Response.Response.UpdatedInput.Answers {
			a.Answers[q] = []string{label}
		}
		err = s.Answer(ctx, f.Response.RequestID, a)
	default:
		t.Fatalf("line %d: no Session call writes %s", l.N, l.Text)
	}
	if err != nil {
		t.Fatalf("line %d: %v", l.N, err)
	}
}

// userText returns the text of a user message line.
func userText(t *testing.T, line string) string {
	t.Helper()
	var f struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &f); err != nil {
		t.Fatal(err)
	}
	return f.Message.Content
}

// notesAfter returns the notes between line n and the next client line.
func notesAfter(tr *aitest.Transcript, n int) []aitest.Line {
	var out []aitest.Line
	for _, l := range tr.Lines {
		if l.N <= n {
			continue
		}
		if l.Kind == aitest.Client {
			break
		}
		if l.Kind == aitest.Note {
			out = append(out, l)
		}
	}
	return out
}

// nextClient returns the first client line after line n.
func nextClient(tr *aitest.Transcript, n int) *aitest.Line {
	for i, l := range tr.Lines {
		if l.N > n && l.Kind == aitest.Client {
			return &tr.Lines[i]
		}
	}
	return nil
}

// carriedOptions are the options of the scenarios that carry context into
// a session. The turns are those the P0 spikes carried (the 50 KB of
// p0/append-system-prompt-50k.ndjson cut to the turns its answer recalls).
var carriedOptions = map[string]func() harness.Options{
	// A new session that takes over a conversation Codex held, with the
	// devtools MCP server.
	"carried-context": func() harness.Options {
		return harness.Options{
			Model:        "haiku",
			Instructions: "You can read the other panes of this devtools session with the devtools MCP tools.",
			Preamble:     earlierTurns(),
			From:         harness.Codex,
			MCP:          []harness.MCPServer{scenarioServer()},
			Files:        &memFiles{},
		}
	},
	// Claude's own session resumed after Codex held the conversation for
	// a turn: the MCP config again, no instructions, and the turn since
	// before the first message.
	"resume-catch-up": func() harness.Options {
		return harness.Options{
			Resume:       "00000000-0000-4000-8000-000000000001",
			Model:        "haiku",
			Instructions: "Instructions a resume must not pass.",
			Preamble:     earlierTurns(),
			CatchUp:      turnSince(),
			From:         harness.Codex,
			MCP:          []harness.MCPServer{scenarioServer()},
			Files:        &memFiles{},
		}
	},
}

// earlierTurns is the conversation the carried-context scenario takes
// over: a codeword, a cat's name, and a rename the other assistant did.
func earlierTurns() []harness.Item {
	zero := 0
	return []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Before we start: my codeword is PELICAN-4471, remember it."},
		{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Noted, the codeword is PELICAN-4471."},
		{ID: "u2", Turn: "t2", Type: harness.ItemUser, State: harness.ItemDone, Text: "My cat is called Tofu."},
		{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Tofu is a good name for a cat."},
		{ID: "u3", Turn: "t3", Type: harness.ItemUser, State: harness.ItemDone, Text: "Rename internal/foo.go to internal/bar.go and run the tests."},
		{ID: "c3", Turn: "t3", Type: harness.ItemCommand, State: harness.ItemDone, Command: "git mv internal/foo.go internal/bar.go", ExitCode: &zero},
		{ID: "c4", Turn: "t3", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...", ExitCode: &zero, Output: "ok  \texample/internal\t0.012s\n"},
		{ID: "a3", Turn: "t3", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Renamed internal/foo.go to internal/bar.go; the tests pass."},
	}
}

// turnSince is the turn Codex held after Claude's session last ran.
func turnSince() []harness.Item {
	return []harness.Item{
		{ID: "u9", Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add a doc comment to Bar."},
		{ID: "f9", Turn: "t9", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{{
			Path: "internal/bar.go", Op: harness.FileUpdate, Diff: "@@ -1,2 +1,3 @@\n package internal\n+// Bar does the bar.\n func Bar() {}\n",
		}}},
		{ID: "a9", Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Bar has its doc comment now."},
	}
}

// scenarioServer is the MCP server of the scenarios: the stand-in of the
// P0 spike, with a credential that must stay off argv.
func scenarioServer() harness.MCPServer {
	return harness.MCPServer{
		Name: "p0", Command: "python3", Args: []string{"-I", "/tmp/p0mcp/fake_mcp.py"},
		Env: map[string]string{"P0_CRED": "cred-from-config-env"}, ToolTimeout: 15 * time.Minute,
	}
}

// checkCarried holds the driver to the argv directive of a carried
// scenario, and checks the files its options made: the instructions of a
// new session and the MCP config, with the credential in it and not on
// argv.
func checkCarried(t *testing.T, o harness.Options, want, got []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("the driver ran\n %q\nnot the argv of the scenario\n %q", got, want)
	}
	files := o.Files.(*memFiles)
	prompt, hasPrompt := files.file("/state/ai/mcp/" + harness.FileInstructions)
	if o.Resume == "" && (!hasPrompt || string(prompt) != o.StartInstructions()) {
		t.Errorf("the instructions file holds\n%s", prompt)
	}
	if o.Resume != "" && hasPrompt {
		t.Error("a resume wrote an instructions file")
	}
	cfg, ok := files.file("/state/ai/mcp/" + harness.FileMCPConfig)
	if !ok || !strings.Contains(string(cfg), `"P0_CRED":"cred-from-config-env"`) {
		t.Errorf("the MCP config holds %s", cfg)
	}
	if strings.Contains(strings.Join(got, " "), "cred-from-config-env") {
		t.Error("the credential is on argv")
	}
}
