package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

// The scenarios in testdata/*.ndjson are cut from the P0 recordings in
// testdata/p0; each file's header says from where and what was changed.
// A scenario is played to a session as the user would drive it: the
// options of the session come from the thread/start, thread/resume or
// thread/fork line the transcript expects, and every later > line is
// produced by the Session call that writes it (turn/start by Send,
// turn/interrupt by Interrupt, review/start by Review, the answer to a
// question by Answer). A note "# act queue"
// sends the next user message with Delivery queue at that point, and
// thread/compact/start is written by Compact. The
// events go to testdata/<scenario>.events.golden, written by go test
// -update and reviewed by hand. The probe scenario and the lister's
// transcripts (thread-*) make no events; their own tests play them.
//
// Some scenarios are cut from recordings made with 0.174.0 after P0: the
// review scenarios (review.ndjson, review-interrupt.ndjson), and
// compact.ndjson, plan-updated.ndjson, steer.ndjson, resume.ndjson
// (excludeTurns), fork.ndjson, error-will-retry-offline.ndjson and
// read-only-start.ndjson (a thread started read-only so that Codex records
// no project trust, whose turn still writes a file), recorded on
// 2026-12-11. The thread/start of every other scenario passes read-only
// too, edited by hand, as each header says. One is still written by hand:
// error-will-retry.ndjson, whose header says so.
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
	evs, _ := playScenarioCalls(t, path)
	return evs
}

// scenarioCalls holds what the Session calls of a played scenario
// returned that are not events: the paths of every Complete, in the order
// of the transcript's fuzzyFileSearch lines, and the refs of every Review,
// in the order of its review/start lines. wg counts the calls act runs,
// so that the play waits for every one of them.
type scenarioCalls struct {
	wg          sync.WaitGroup
	mu          sync.Mutex
	completions [][]string
	reviews     []harness.TurnRef
}

func (c *scenarioCalls) reviewed(ref harness.TurnRef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reviews = append(c.reviews, ref)
}

func (c *scenarioCalls) completed(paths []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completions = append(c.completions, paths)
}

// playScenarioCalls plays a scenario as playScenario does, and returns
// what its calls returned as well.
func playScenarioCalls(t *testing.T, path string) ([]harness.Event, *scenarioCalls) {
	t.Helper()
	calls := &scenarioCalls{}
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
			act(t, ctx, s, l, block, calls)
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
	evs := stderrLast(<-got)
	calls.wg.Wait()
	return evs, calls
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

// scenarioOptions reads the options of the session from the thread/start,
// thread/resume or thread/fork line of a transcript: its cwd, model and
// thread (and Fork for thread/fork), the
// MCP servers of its dotted keys (with a stand-in value for every variable
// of env_vars), and the effort of its first turn/start; and the Cut of a
// fork from its thread/revert line, whose beforeTurnId is the Turn (the
// Item, which the driver does not read, is left "").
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
				Before   string                     `json:"beforeTurnId"`
				Config   map[string]json.RawMessage `json:"config"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(l.Text), &m); err != nil {
			t.Fatalf("line %d: %v", l.N, err)
		}
		switch m.Method {
		case methodThreadStart, methodThreadResume, methodThreadFork:
			o.Cwd, o.Model = m.Params.Cwd, m.Params.Model
			if m.Method != methodThreadStart {
				o.Resume, o.Fork = m.Params.ThreadID, m.Method == methodThreadFork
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
		case methodThreadRevert:
			o.Cut = &harness.Cut{Turn: m.Params.Before}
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
// The paths a fuzzyFileSearch's Complete returns go to calls.
func act(t *testing.T, ctx context.Context, s *Session, l aitest.Line, block string, calls *scenarioCalls) {
	t.Helper()
	var f struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Query  string       `json:"query"`
			Target reviewTarget `json:"target"`
		} `json:"params"`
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
	case f.Method == methodInitialize || f.Method == methodInitialized || f.Method == methodThreadStart ||
		f.Method == methodThreadResume || f.Method == methodThreadFork:
		// Start wrote it.
	case f.Method == methodTurnStart:
		text := lineText(t, l.Text)
		if block != "" {
			text = strings.TrimPrefix(text, block+"\n\n")
		}
		images := lineImages(t, l.Text)
		call = func() error { _, err := s.Send(ctx, harness.Input{Text: text, Images: images}); return err }
	case f.Method == methodTurnSteer:
		text := lineText(t, l.Text)
		call = func() error { _, err := s.Send(ctx, harness.Input{Text: text, Delivery: harness.Steer}); return err }
	case f.Method == methodTurnInterrupt:
		call = func() error { return s.Interrupt(ctx, false) }
	case f.Method == methodCompact:
		call = func() error { return s.Compact(ctx) }
	case f.Method == methodReviewStart:
		target := harness.ReviewTarget{Kind: harness.ReviewUncommitted}
		switch f.Params.Target.Type {
		case reviewBaseBranch:
			target = harness.ReviewTarget{Kind: harness.ReviewBase, Branch: f.Params.Target.Branch}
		case reviewCustom:
			target = harness.ReviewTarget{Kind: harness.ReviewCustom, Instructions: f.Params.Target.Instructions}
		}
		call = func() error {
			ref, err := s.Review(ctx, target)
			if err == nil {
				calls.reviewed(ref)
			}
			return err
		}
	case f.Method == methodFuzzySearch:
		query := f.Params.Query
		call = func() error {
			paths, err := s.Complete(ctx, query)
			calls.completed(paths)
			return err
		}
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
	calls.wg.Add(1)
	go func() {
		defer calls.wg.Done()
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

// lineImages returns the images of a turn/start line, by the paths of its
// localImage inputs; nil when it has none.
func lineImages(t *testing.T, line string) []harness.Image {
	t.Helper()
	var f struct {
		Params struct {
			Input []struct {
				Type string `json:"type"`
				Path string `json:"path"`
			} `json:"input"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &f); err != nil {
		t.Fatalf("no input in %s: %v", line, err)
	}
	var images []harness.Image
	for _, in := range f.Params.Input {
		if in.Type == inputLocalImage {
			images = append(images, harness.Image{Path: in.Path})
		}
	}
	return images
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

func TestCodexCompletesFilesWithFuzzyFileSearchInTheCwd(t *testing.T) {
	// The transcript, recorded, expects roots ["/tmp/p0cx.w1"], the cwd of
	// its thread/start, and nothing else: a root of another directory
	// fails the replay.
	_, calls := playScenarioCalls(t, filepath.Join("testdata", "fuzzy-file-search.ndjson"))
	want := [][]string{{"cmd/main.go", "internal/main/", "internal/main/x.go"}}
	if !slices.EqualFunc(calls.completions, want, slices.Equal) {
		t.Fatalf("Complete returned %q, want %q: relative to the cwd, a directory marked, best score first", calls.completions, want)
	}

	// An answer out of score order is sorted, a tie keeps Codex's order,
	// and a match under a root the driver never passed is left out.
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	done := make(chan []string, 1)
	go func() {
		paths, err := s.Complete(context.Background(), "main")
		if err != nil {
			t.Error(err)
		}
		done <- paths
	}()
	m := s.w.expect(methodFuzzySearch)
	s.w.answer(m, `{"files":[`+
		`{"root":"/w","path":"cmd/main.go","file_name":"main.go","match_type":"file","score":88,"indices":[4,5,6,7]},`+
		`{"root":"/w","path":"internal/main","file_name":"main","match_type":"directory","score":120,"indices":null},`+
		`{"root":"/w","path":"main_test.go","file_name":"main_test.go","match_type":"file","score":88,"indices":[0,1,2,3]},`+
		`{"root":"/elsewhere","path":"main.go","file_name":"main.go","match_type":"file","score":200,"indices":null}]}`)
	if got, want := <-done, []string{"internal/main/", "cmd/main.go", "main_test.go"}; !slices.Equal(got, want) {
		t.Fatalf("Complete = %q, want %q", got, want)
	}
}

// TestARetryOfEitherHarnessBecomesARetryNotice is the codex half; the
// claude package has the other. Each error notification with willRetry is
// a warning notice of code harness.NoticeRetry with the numbers of its
// message, and the status goes from retrying back to working once Codex
// streams again; the turn ends ok.
func TestARetryOfEitherHarnessBecomesARetryNotice(t *testing.T) {
	golden := filepath.Join("testdata", "error-will-retry.events.golden")
	aitest.AssertEvents(t, golden, playScenario(t, filepath.Join("testdata", "error-will-retry.ndjson")))
	evs := readGolden(t, golden)
	var retries []harness.Notice
	var states []harness.StatusState
	for _, ev := range evs {
		if ev.Notice != nil {
			if ev.Notice.Code == NoticeError {
				t.Fatalf("a retry became an error notice: %+v", ev.Notice)
			}
			if ev.Notice.Code == harness.NoticeRetry {
				retries = append(retries, *ev.Notice)
			}
		}
		if ev.Status != nil {
			states = append(states, ev.Status.State)
		}
	}
	if len(retries) != 2 {
		t.Fatalf("the golden holds %d retry notices, want 2", len(retries))
	}
	for i, n := range retries {
		if n.Level != harness.NoticeWarn || n.Attempt != i+1 || n.MaxRetries != 5 || !strings.Contains(n.Text, "stream disconnected") {
			t.Errorf("retry %d: %+v", i+1, n)
		}
	}
	want := []harness.StatusState{harness.StatusWorking, harness.StatusRetrying, harness.StatusWorking, harness.StatusIdle}
	if !slices.Equal(states, want) {
		t.Errorf("the states went %v, want %v", states, want)
	}
	if end := evs[slices.IndexFunc(evs, func(ev harness.Event) bool {
		return ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded
	})]; end.Turn.Status != harness.TurnOK {
		t.Errorf("the turn ended %s", end.Turn.Status)
	}
}

// TestARetryWaitingForTheNetworkStaysRetryingUntilInterrupted replays a
// recording of Codex 0.174.0 with a model provider it cannot reach: each
// "Reconnecting... waiting for network" error notification with willRetry
// is a retry notice without numbers, as Codex gives none and retries
// without end; the status stays retrying, and the user's interrupt ends
// the turn interrupted with the thread idle.
func TestARetryWaitingForTheNetworkStaysRetryingUntilInterrupted(t *testing.T) {
	golden := filepath.Join("testdata", "error-will-retry-offline.events.golden")
	aitest.AssertEvents(t, golden, playScenario(t, filepath.Join("testdata", "error-will-retry-offline.ndjson")))
	evs := readGolden(t, golden)
	var retries []harness.Notice
	var states []harness.StatusState
	for _, ev := range evs {
		if ev.Notice != nil {
			if ev.Notice.Code == NoticeError {
				t.Fatalf("a retry became an error notice: %+v", ev.Notice)
			}
			if ev.Notice.Code == harness.NoticeRetry {
				retries = append(retries, *ev.Notice)
			}
		}
		if ev.Status != nil {
			states = append(states, ev.Status.State)
		}
	}
	if len(retries) != 2 {
		t.Fatalf("the golden holds %d retry notices, want 2", len(retries))
	}
	for i, n := range retries {
		if n.Level != harness.NoticeWarn || n.Attempt != 0 || n.MaxRetries != 0 || !strings.Contains(n.Text, "waiting for network") {
			t.Errorf("retry %d: %+v", i+1, n)
		}
	}
	want := []harness.StatusState{harness.StatusWorking, harness.StatusRetrying, harness.StatusIdle}
	if !slices.Equal(states, want) {
		t.Errorf("the states went %v, want %v", states, want)
	}
	i := slices.IndexFunc(evs, func(ev harness.Event) bool { return ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded })
	if i < 0 {
		t.Fatal("the turn never ended")
	}
	if evs[i].Turn.Status != harness.TurnInterrupted {
		t.Errorf("the turn ended %s, want interrupted", evs[i].Turn.Status)
	}
}

// readGolden reads an events golden, one event per line.
func readGolden(t *testing.T, path string) []harness.Event {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var evs []harness.Event
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var ev harness.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func TestAUserItemKeepsItsImagePaths(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "local-image.ndjson"))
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
		if it.Images != 1 || !slices.Equal(it.ImagePaths, []string{"/tmp/p0cx.w1/shot.png"}) || !strings.HasPrefix(it.Text, "Two short lines") {
			t.Fatalf("the user item is %+v", it)
		}
	}
}
