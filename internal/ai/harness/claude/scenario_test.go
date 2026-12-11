package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

// The scenarios in testdata/*.ndjson are cut from the P0 recordings in
// testdata/p0, recorded live later, or, where no recording exists yet,
// built by hand; each file's header says which, and what was changed.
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
	evs, _ := playScenarioCalls(t, path)
	return evs
}

// playScenarioCalls plays a scenario as playScenario does, and returns
// the paths of every Complete as well, in the order of the transcript's
// file_suggestions lines. The calls of act return before it goes on.
func playScenarioCalls(t *testing.T, path string) ([]harness.Event, [][]string) {
	t.Helper()
	var completions [][]string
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
	// Every recording was played to a claude that offered the checklist
	// tools only because the driver asked for them.
	if env := r.Last().Env(); !slices.Contains(env, "CLAUDE_CODE_ENABLE_TODO_TOOLS=true") && os.Getenv("CLAUDE_CODE_ENABLE_TODO_TOOLS") == "" {
		t.Errorf("%s: claude starts without CLAUDE_CODE_ENABLE_TODO_TOOLS=true", path)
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
			if paths, ok := act(t, ctx, s, tr, l, block); ok {
				completions = append(completions, paths)
			}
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
	return <-got, completions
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
// A set_model whose next client line is an apply_flag_settings of an
// effortLevel is one SetModel with that effort, which writes both. The paths of a Complete are returned, with ok set.
func act(t *testing.T, ctx context.Context, s *Session, tr *aitest.Transcript, l aitest.Line, block string) (paths []string, ok bool) {
	t.Helper()
	var f struct {
		Type     string `json:"type"`
		Priority string `json:"priority"`
		Request  struct {
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
			Query   string `json:"query"`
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
		text, images := userInput(t, l.Text)
		if block != "" {
			text = strings.TrimPrefix(text, block+"\n\n")
		}
		_, err = s.Send(ctx, harness.Input{Text: text, Images: images, Delivery: d})
	case f.Type == "control_request" && f.Request.Subtype == "initialize":
		// Start wrote it.
	case f.Type == "control_request" && f.Request.Subtype == "interrupt":
		err = s.Interrupt(ctx, false)
	case f.Type == "control_request" && f.Request.Subtype == "set_model":
		effort := ""
		if next := nextClient(tr, l.N); next != nil {
			effort = effortOf(t, next.Text)
		}
		err = s.SetModel(ctx, f.Request.Model, effort)
	case f.Type == "control_request" && f.Request.Subtype == "apply_flag_settings" && effortOf(t, l.Text) != "":
		err = s.SetModel(ctx, "", effortOf(t, l.Text))
	case f.Type == "control_request" && f.Request.Subtype == "file_suggestions":
		paths, err = s.Complete(ctx, f.Request.Query)
		ok = true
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
	return paths, ok
}

// effortOf returns the effortLevel an apply_flag_settings line sends, ""
// for a line that is not one.
func effortOf(t *testing.T, line string) string {
	t.Helper()
	var f struct {
		Request struct {
			Subtype  string `json:"subtype"`
			Settings struct {
				EffortLevel string `json:"effortLevel"`
			} `json:"settings"`
		} `json:"request"`
	}
	if json.Unmarshal([]byte(line), &f) != nil || f.Request.Subtype != "apply_flag_settings" {
		return ""
	}
	return f.Request.Settings.EffortLevel
}

// userText returns the text of a user message line.
func userText(t *testing.T, line string) string {
	t.Helper()
	text, _ := userInput(t, line)
	return text
}

// scenarioImageDir is where the images of a scenario's user messages are
// said to come from: claude gets their bytes and never a path, so the
// driver's user item has the path the Send gave, image-<n>.<ext> here.
const scenarioImageDir = "/tmp/p0claude-w1"

// userInput returns the text of a user message line and its images: a
// string content is the text alone; blocks give the text of their text
// blocks and an image for each base64 image block, named under
// scenarioImageDir in the order they come.
func userInput(t *testing.T, line string) (string, []harness.Image) {
	t.Helper()
	var f struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &f); err != nil {
		t.Fatal(err)
	}
	var text string
	if json.Unmarshal(f.Message.Content, &text) == nil {
		return text, nil
	}
	var blocks []struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Source struct {
			MediaType string `json:"media_type"`
			Data      []byte `json:"data"`
		} `json:"source"`
	}
	if err := json.Unmarshal(f.Message.Content, &blocks); err != nil {
		t.Fatalf("the content of %s: %v", line, err)
	}
	var images []harness.Image
	for _, b := range blocks {
		switch b.Type {
		case "text":
			text += b.Text
		case "image":
			_, ext, _ := strings.Cut(b.Source.MediaType, "/")
			path := fmt.Sprintf("%s/image-%d.%s", scenarioImageDir, len(images)+1, ext)
			images = append(images, harness.Image{Path: path, MediaType: b.Source.MediaType, Data: b.Source.Data})
		}
	}
	return text, images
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

func TestClaudeCompletesFilesWithFileSuggestions(t *testing.T) {
	// The transcript, recorded, expects file_suggestions{query: "ma"} and
	// nothing else of the line; another request fails the replay. Its
	// answers name claude's spelling of the cwd, /private/tmp, which is
	// not the session's, /tmp: the relative paths stay relative to the
	// session's cwd all the same.
	_, completions := playScenarioCalls(t, filepath.Join("testdata", "file-suggestions.ndjson"))
	want := [][]string{{}, {"cmd/main.go", "internal/main/", "internal/main/x.go"}}
	if !slices.EqualFunc(completions, want, slices.Equal) {
		t.Fatalf("Complete returned %q, want %q: nothing while the index is built, then the paths relative to the cwd in claude's order, a directory marked", completions, want)
	}

	// Absolute paths, as claude gives them for files outside its index:
	// one under the session's cwd is made relative, one under claude's
	// config directory is left out, and so is one that climbs out. One
	// under claude's own spelling of the cwd is kept only when that
	// spelling names the session's directory on disk, which needs real
	// directories:
	// TestACompletionTrustsTheCwdOfTheAnswerOnlyWhenItIsTheSessionsDirectory.
	s := startWireWith(t, testDriver(), harness.Options{Cwd: "/tmp/w"})
	done := make(chan []string, 1)
	go func() {
		paths, err := s.Complete(context.Background(), "")
		if err != nil {
			t.Error(err)
		}
		done <- paths
	}()
	req := s.w.next()
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{"suggestions":[` +
		`{"path":"README.md"},{"path":"/Users/user/.claude/CLAUDE.md"},{"path":"../other/x.go"},{"path":"/tmp/w/a.go"}],"cwd":"/private/tmp/w"}}}`)
	if got, want := <-done, []string{"README.md", "a.go"}; !slices.Equal(got, want) {
		t.Fatalf("Complete = %q, want %q", got, want)
	}
}

func TestClaudeSetModelWithAnEffortAppliesTheEffortLevel(t *testing.T) {
	// The live recording expects set_model sonnet, then apply_flag_settings
	// with the effortLevel low, each after the answer to the one before,
	// and later apply_flag_settings high alone: set_max_thinking_tokens,
	// which the driver once sent, leaves claude's applied effort as it was.
	// set_model's answer names the id claude resolved the alias to, so the
	// session's model is that id from the answer on, not the alias until
	// the next system/init.
	evs := playScenario(t, filepath.Join("testdata", "set-model-effort.ndjson"))
	var got [][2]string
	for _, ev := range evs {
		if ev.Session != nil {
			got = append(got, [2]string{ev.Session.Model, ev.Session.Effort})
		}
	}
	want := [][2]string{
		{"", ""},                      // the start, whose options name no model
		{"claude-haiku-5-5", ""},      // the first turn's system/init
		{"claude-sonnet-5-5", ""},     // set_model sonnet
		{"claude-sonnet-5-5", "low"},  // apply_flag_settings low
		{"claude-sonnet-5-5", "high"}, // apply_flag_settings high
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the Session events are (model, effort)\n %q\nwant\n %q", got, want)
	}
}

// TestARetryOfEitherHarnessBecomesARetryNotice is the claude half; the
// codex package has the other. Each system/api_retry is a warning notice of
// code harness.NoticeRetry with its attempt and max_retries, and the turn
// goes on and ends ok.
func TestARetryOfEitherHarnessBecomesARetryNotice(t *testing.T) {
	golden := filepath.Join("testdata", "api-retry.events.golden")
	aitest.AssertEvents(t, golden, playScenario(t, filepath.Join("testdata", "api-retry.ndjson")))
	b, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	var retries []harness.Notice
	var end *harness.Turn
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var ev harness.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("%s: %v", golden, err)
		}
		if ev.Notice != nil && ev.Notice.Code == harness.NoticeRetry {
			retries = append(retries, *ev.Notice)
		}
		if ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded {
			end = ev.Turn
		}
	}
	want := []harness.Notice{
		{Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: "overloaded, HTTP 529", Attempt: 1, MaxRetries: 10},
		{Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: "unknown", Attempt: 2, MaxRetries: 10},
	}
	if !slices.Equal(retries, want) {
		t.Errorf("the retry notices of the golden:\n got %+v\nwant %+v", retries, want)
	}
	if end == nil || end.Status != harness.TurnOK {
		t.Errorf("the turn ended %+v", end)
	}
}

// TestAnAPIErrorFailsTheTurnAndItsExitIsNoCrash plays a live recording:
// claude retries a 529 until its retries run out, ends the turn with
// result{is_error: true, subtype: success, terminal_reason: api_error},
// and exits with code 1 on stdin EOF. The turn fails with claude's error
// text, and that exit is no crash: no exited notice follows. The agent
// item of the synthetic message with the error ends failed as the turn
// does, not interrupted, and is no final answer.
func TestAnAPIErrorFailsTheTurnAndItsExitIsNoCrash(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "api-error.ndjson"))
	aitest.AssertEvents(t, filepath.Join("testdata", "api-error.events.golden"), evs)
	if n := noticeOf(evs, NoticeExited); n != nil {
		t.Errorf("the exit after an API error is reported: %+v", n)
	}
	i := slices.IndexFunc(evs, endedTurn)
	if i < 0 || evs[i].Turn.Status != harness.TurnFailed || evs[i].Turn.Exited || !strings.HasPrefix(evs[i].Turn.Err, "API Error: 529") {
		t.Errorf("the turn did not fail with the API error: %s", eventsText(evs))
	}
	var agent []harness.Item
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.Type == harness.ItemAgent {
			agent = append(agent, *ev.Item)
		}
	}
	if len(agent) == 0 {
		t.Fatalf("no agent item: %s", eventsText(evs))
	}
	if last := agent[len(agent)-1]; last.State != harness.ItemFailed || last.Phase != "" || !strings.HasPrefix(last.Text, "API Error: 529") {
		t.Errorf("the API error's agent item ended %+v, want failed with the error and no phase", last)
	}
}

func TestAUserItemKeepsItsImagePaths(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "image-turn.ndjson"))
	var users []harness.Item
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.Type == harness.ItemUser {
			users = append(users, *ev.Item)
		}
	}
	if len(users) == 0 {
		t.Fatal("no user item")
	}
	for _, it := range users {
		if it.Images != 1 || !slices.Equal(it.ImagePaths, []string{scenarioImageDir + "/image-1.png"}) || it.Text != "Reply with exactly the word pong and nothing else." {
			t.Fatalf("the user item is %+v", it)
		}
	}
}
