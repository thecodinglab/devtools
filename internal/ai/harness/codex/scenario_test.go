package codex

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
// A scenario is played to a session as the user would drive it: the
// options of the session come from the thread/start or thread/resume line
// the transcript expects, and every later > line is produced by the
// Session call that writes it (turn/start by Send, turn/interrupt by
// Interrupt, the answer to a question by Answer). A note "# act queue"
// sends the next user message with Delivery queue at that point. The
// events go to testdata/<scenario>.events.golden, written by go test
// -update and reviewed by hand. The probe scenario and the lister's
// transcripts (thread-*) make no events; their own tests play them.
//
// The scenarios of carriedOptions add the context those options carry:
// their thread/start line expects the developerInstructions the driver
// renders, and their first turn/start the catch-up block before the text.

func TestEveryScenarioReplaysToItsEventGolden(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "*.ndjson"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".ndjson")
		if name == "probe" || strings.HasPrefix(name, "thread-") {
			continue
		}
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
	o := scenarioOptions(t, tr)
	if carry := carriedOptions[strings.TrimSuffix(filepath.Base(path), ".ndjson")]; carry != nil {
		carry(&o)
	}
	hs, err := testDriver().Start(ctx, r, o)
	if err != nil {
		t.Fatal(err)
	}
	s := hs.(*Session)
	// The catch-up block the driver puts before the first message: the
	// Send of that message takes the text after it.
	block := harness.PrependCatchUp(harness.RenderCatchUp(o.CatchUp, o.From, o.CarryMax), "")
	got := make(chan []harness.Event, 1)
	go func() { got <- aitest.Collect(t, s.Events(), 30*time.Second) }()

	held := map[int]bool{}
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
			if _, err := s.Send(ctx, harness.Input{Text: lineText(t, next.Text), Delivery: harness.Queue}); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.Close()
	return stderrLast(<-got)
}

// stderrLast moves the stderr notices to the end, in their order, and
// numbers the events again. The replay writes a transcript's stderr lines
// as it reaches them, without waiting for stdout to be read, so where they
// fall among the other events depends on the scheduler; their own order
// does not.
func stderrLast(evs []harness.Event) []harness.Event {
	var out, errs []harness.Event
	for _, ev := range evs {
		if ev.Notice != nil && ev.Notice.Code == harness.NoticeStderr {
			errs = append(errs, ev)
		} else {
			out = append(out, ev)
		}
	}
	out = append(out, errs...)
	for i := range out {
		out[i].Seq = uint64(i + 1)
	}
	return out
}

// scenarioOptions reads the options of the session from the thread/start
// or thread/resume line of a transcript: its cwd, model and thread, the
// MCP servers of its dotted keys (with a stand-in value for every variable
// of env_vars), and the effort of its first turn/start.
func scenarioOptions(t *testing.T, tr *aitest.Transcript) harness.Options {
	t.Helper()
	var o harness.Options
	servers := map[string]*harness.MCPServer{}
	var names []string
	for _, l := range tr.Lines {
		if l.Kind != aitest.Client {
			continue
		}
		var m struct {
			Method string `json:"method"`
			Params struct {
				ThreadID string                     `json:"threadId"`
				Cwd      string                     `json:"cwd"`
				Model    string                     `json:"model"`
				Effort   string                     `json:"effort"`
				Config   map[string]json.RawMessage `json:"config"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(l.Text), &m); err != nil {
			t.Fatalf("line %d: %v", l.N, err)
		}
		switch m.Method {
		case methodThreadStart, methodThreadResume:
			o.Cwd, o.Model = m.Params.Cwd, m.Params.Model
			if m.Method == methodThreadResume {
				o.Resume = m.Params.ThreadID
			}
			for k, v := range m.Params.Config {
				rest, ok := strings.CutPrefix(k, "mcp_servers.")
				if !ok {
					continue
				}
				name, key, _ := strings.Cut(rest, ".")
				srv := servers[name]
				if srv == nil {
					srv = &harness.MCPServer{Name: name}
					servers[name] = srv
					names = append(names, name)
				}
				switch key {
				case "command":
					json.Unmarshal(v, &srv.Command)
				case "args":
					json.Unmarshal(v, &srv.Args)
				case "tool_timeout_sec":
					var sec int64
					json.Unmarshal(v, &sec)
					srv.ToolTimeout = time.Duration(sec) * time.Second
				case "env_vars":
					var vars []string
					json.Unmarshal(v, &vars)
					srv.Env = map[string]string{}
					for _, k := range vars {
						srv.Env[k] = "stand-in"
					}
				default:
					t.Fatalf("line %d: no option makes the key %s", l.N, k)
				}
			}
		case methodTurnStart:
			if o.Effort == "" {
				o.Effort = m.Params.Effort
			}
		}
	}
	slices.Sort(names)
	for _, n := range names {
		o.MCP = append(o.MCP, *servers[n])
	}
	return o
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

// act makes the Session call that writes the client line l. A call that
// waits for Codex's answer runs on its own goroutine, since the replay
// writes the answer only after the line has been matched. A turn/start
// whose text starts with the catch-up block is sent as the text after it.
func act(t *testing.T, ctx context.Context, s *Session, l aitest.Line, block string) {
	t.Helper()
	var f struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result struct {
			Answers map[string]struct {
				Answers []string `json:"answers"`
			} `json:"answers"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(l.Text), &f); err != nil {
		t.Fatalf("line %d: %v", l.N, err)
	}
	var call func() error
	switch {
	case f.Method == methodInitialize || f.Method == methodInitialized || f.Method == methodThreadStart || f.Method == methodThreadResume:
		// Start wrote it.
	case f.Method == methodTurnStart:
		text := lineText(t, l.Text)
		if block != "" {
			text = strings.TrimPrefix(text, block+"\n\n")
		}
		call = func() error { _, err := s.Send(ctx, harness.Input{Text: text}); return err }
	case f.Method == methodTurnSteer:
		text := lineText(t, l.Text)
		call = func() error { _, err := s.Send(ctx, harness.Input{Text: text, Delivery: harness.Steer}); return err }
	case f.Method == methodTurnInterrupt:
		call = func() error { return s.Interrupt(ctx, false) }
	case f.Method == "" && len(f.ID) > 0:
		a := harness.Answer{Answers: map[string][]string{}}
		for q, ans := range f.Result.Answers {
			a.Answers[q] = ans.Answers
		}
		id := requestKey(f.ID)
		call = func() error { return s.Answer(ctx, id, a) }
	default:
		t.Fatalf("line %d: no Session call writes %s", l.N, l.Text)
	}
	if call == nil {
		return
	}
	n := l.N
	go func() {
		if err := call(); err != nil {
			t.Errorf("line %d: %v", n, err)
		}
	}()
}

// lineText returns the text of a turn/start or turn/steer line.
func lineText(t *testing.T, line string) string {
	t.Helper()
	var f struct {
		Params struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &f); err != nil || len(f.Params.Input) == 0 {
		t.Fatalf("no input in %s: %v", line, err)
	}
	return f.Params.Input[0].Text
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

// carriedOptions add to the options of a scenario what thread/start and
// turn/start do not spell out: the instructions and the turns the driver
// renders into them.
var carriedOptions = map[string]func(o *harness.Options){
	// A new thread takes over a conversation Claude held: the turns the
	// P0 spike carried (p0/developer-instructions-50k.ndjson), cut to the
	// ones its question asks about.
	"developer-instructions": func(o *harness.Options) {
		o.Instructions = "You can read the other panes of this devtools session with the devtools MCP tools."
		o.From = harness.Claude
		o.Preamble = []harness.Item{
			{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Before we start: my project codename is BLUEHERON-42, remember it."},
			{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Noted, the codename is BLUEHERON-42."},
			{ID: "u2", Turn: "t2", Type: harness.ItemUser, State: harness.ItemDone, Text: "Question 1: can you explain how the build cache interacts with the dev shell, step by step?"},
			{ID: "t2", Turn: "t2", Type: harness.ItemTool, State: harness.ItemDone, Tool: "Read", Input: `{"file_path":"/tmp/p0cx.w1/flake.nix"}`, Result: "{\n  description = \"p0\";\n}\n"},
			{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "The dev shell is built once and cached; the build cache keys on the flake's inputs."},
		}
	},
	// Codex's own thread resumed after Claude held the conversation for a
	// turn: the instructions are not sent again, the turn since goes
	// before the first message.
	"resume-catch-up": func(o *harness.Options) {
		o.Instructions = "Instructions a resume must not send."
		o.From = harness.Claude
		o.CatchUp = []harness.Item{
			{ID: "u9", Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add a doc comment to probe_env."},
			{ID: "f9", Turn: "t9", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{{
				Path: "fake_mcp.py", Op: harness.FileUpdate, Diff: "@@ -1 +1,2 @@\n+# probe_env reports the environment.\n def probe_env():\n",
			}}},
			{ID: "a9", Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "probe_env has its doc comment now."},
		}
	},
}
