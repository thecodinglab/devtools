package proc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/harness/codex"
)

// The drivers against the fake binaries: real processes started through
// Start, found on the PATH of the harness's environment under the real
// names, playing the scenario transcripts of the drivers' codec tests. A
// scenario is driven the way the user drives a session, on the events the
// session emits: a message, the answer to the question once it is asked,
// the interrupt once the turn runs. Any line the driver writes that the
// transcript does not expect ends the fake and lands in its log, which
// fails the test.

func TestTheClaudeDriverRunsAgainstTheFakeBinary(t *testing.T) {
	dir := filepath.Join("..", "harness", "claude", "testdata")
	for _, c := range []fakeScenario{
		{name: "text-turn", want: harness.TurnOK},
		{name: "ask-user-question", want: harness.TurnOK, answer: claudeAnswer},
		{name: "interrupt-text", want: harness.TurnInterrupted, interrupt: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			runFakeScenario(t, harness.Claude, filepath.Join(dir, c.name+".ndjson"), c,
				func(env []string) harness.Driver { d := claude.New(); d.Env = env; return d },
				func(cwd string) harness.Options { return harness.Options{Cwd: cwd} },
				claudeText)
		})
	}
}

func TestTheCodexDriverRunsAgainstTheFakeBinary(t *testing.T) {
	dir := filepath.Join("..", "harness", "codex", "testdata")
	model := func(cwd string) harness.Options {
		return harness.Options{Cwd: cwd, Model: "gpt-6-luna", Effort: "low"}
	}
	for _, c := range []fakeScenario{
		{name: "text-turn", want: harness.TurnOK, options: model},
		{name: "request-user-input", want: harness.TurnOK, answer: codexAnswer, options: model},
		{name: "interrupt", want: harness.TurnInterrupted, interrupt: true, options: func(cwd string) harness.Options {
			o := model(cwd)
			o.MCP = []harness.MCPServer{{
				Name: "devtools", Command: "python3", ToolTimeout: 900 * time.Second,
				Args: []string{"-I", "/tmp/ai-impl/p0/codex/scripts/fake_mcp.py", "/tmp/ai-impl/p0/codex/samples/mcp_eof.log"},
			}}
			return o
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			runFakeScenario(t, harness.Codex, filepath.Join(dir, c.name+".ndjson"), c,
				func(env []string) harness.Driver { d := codex.New(); d.Env = env; return d },
				c.options, codexText)
		})
	}
}

// fakeScenario is one scenario played against a fake.
type fakeScenario struct {
	name      string
	want      harness.TurnStatus // how the one turn ends
	interrupt bool               // interrupt the turn once it runs
	// answer builds the answer to the question from the transcript's
	// answering line; nil for a scenario without a question.
	answer  func(t *testing.T, tr *aitest.Transcript) harness.Answer
	options func(cwd string) harness.Options
}

// recorder is a Spawner that keeps the processes it started.
type recorder struct {
	mu    sync.Mutex
	procs []*Process
}

func (r *recorder) Start(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
	p, err := Start(ctx, argv, env, dir)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.procs = append(r.procs, p)
	r.mu.Unlock()
	return p, nil
}

// recordedCwd is the working directory of the P0 recordings, which the
// codex transcripts carry in thread/start; it is moved into the test's
// own directory, where the fake runs.
const recordedCwd = "/tmp/p0cx.w1"

// runFakeScenario plays one scenario: it links the fakes, writes the
// transcript with the test's cwd, starts a session of the driver, sends
// the transcript's user message, answers or interrupts as the scenario
// says, waits for the turn's end, closes the session and checks the fake's
// log and exit.
func runFakeScenario(t *testing.T, name harness.Name, path string, c fakeScenario,
	driver func(env []string) harness.Driver, options func(cwd string) harness.Options,
	text func(t *testing.T, tr *aitest.Transcript) string) {
	bin, cwd, files := t.TempDir(), t.TempDir(), t.TempDir()
	aitest.Link(t, bin)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(files, c.name+".ndjson")
	if err := os.WriteFile(transcript, []byte(strings.ReplaceAll(string(raw), recordedCwd, cwd)), 0o600); err != nil {
		t.Fatal(err)
	}
	tr, err := aitest.Load(transcript)
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(files, "fake.log")
	env := cleanEnv(t, "PATH="+bin,
		aitest.TranscriptVar(name)+"="+transcript, aitest.LogVar+"="+log)
	defer func() {
		if l := aitest.FakeLog(t, log); l != "" {
			t.Errorf("the fake failed:\n%s", l)
		}
	}()

	rec := &recorder{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := driver(env).Start(ctx, rec, options(cwd))
	if err != nil {
		t.Fatal(err)
	}
	evs := watch(s.Events())
	defer s.Close()

	if _, err := s.Send(ctx, harness.Input{Text: text(t, tr)}); err != nil {
		t.Fatal(err)
	}
	started := evs.await(t, "the turn's start", func(ev harness.Event) bool {
		return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted
	})
	if c.answer != nil {
		req := evs.await(t, "the question", func(ev harness.Event) bool { return ev.Request != nil })
		if err := s.Answer(ctx, req.Request.ID, c.answer(t, tr)); err != nil {
			t.Fatal(err)
		}
	}
	if c.interrupt {
		if err := s.Interrupt(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	ended := evs.await(t, "the turn's end", func(ev harness.Event) bool {
		return ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded
	})
	if ended.Turn.ID != started.Turn.ID || ended.Turn.Status != c.want {
		t.Fatalf("the turn %s ended %s (%s), want %s %s", ended.Turn.ID, ended.Turn.Status, ended.Turn.Err, started.Turn.ID, c.want)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	evs.awaitClosed(t)

	rec.mu.Lock()
	procs := rec.procs
	rec.mu.Unlock()
	if len(procs) != 1 {
		t.Fatalf("the driver started %d processes, want 1", len(procs))
	}
	p := procs[0]
	if p.Pid() == os.Getpid() || filepath.Base(p.Argv()[0]) != string(name) {
		t.Fatalf("the harness ran as pid %d with %q", p.Pid(), p.Argv())
	}
	var ee *harness.ExitError
	switch err := p.Wait(); {
	case tr.Code == 0 && err != nil, tr.Code != 0 && (!errors.As(err, &ee) || ee.Code != tr.Code):
		t.Fatalf("the fake ended with %v, want the exit code %d", err, tr.Code)
	}
}

// claudeText returns the text of the transcript's first user message.
func claudeText(t *testing.T, tr *aitest.Transcript) string {
	t.Helper()
	for _, l := range tr.Lines {
		var f struct {
			Type    string `json:"type"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if l.Kind == aitest.Client && json.Unmarshal([]byte(l.Text), &f) == nil && f.Type == "user" {
			return f.Message.Content
		}
	}
	t.Fatalf("%s: no user message", tr.Name)
	return ""
}

// claudeAnswer reads the answers of the transcript's can_use_tool
// response: the chosen label for every question text.
func claudeAnswer(t *testing.T, tr *aitest.Transcript) harness.Answer {
	t.Helper()
	for _, l := range tr.Lines {
		var f struct {
			Type     string `json:"type"`
			Response struct {
				Response struct {
					UpdatedInput struct {
						Answers map[string]string `json:"answers"`
					} `json:"updatedInput"`
				} `json:"response"`
			} `json:"response"`
		}
		if l.Kind != aitest.Client || json.Unmarshal([]byte(l.Text), &f) != nil || f.Type != "control_response" {
			continue
		}
		a := harness.Answer{Answers: map[string][]string{}}
		for q, label := range f.Response.Response.UpdatedInput.Answers {
			a.Answers[q] = []string{label}
		}
		return a
	}
	t.Fatalf("%s: no answer", tr.Name)
	return harness.Answer{}
}

// codexText returns the text of the transcript's first turn/start.
func codexText(t *testing.T, tr *aitest.Transcript) string {
	t.Helper()
	for _, l := range tr.Lines {
		var f struct {
			Method string `json:"method"`
			Params struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"params"`
		}
		if l.Kind == aitest.Client && json.Unmarshal([]byte(l.Text), &f) == nil && f.Method == "turn/start" && len(f.Params.Input) > 0 {
			return f.Params.Input[0].Text
		}
	}
	t.Fatalf("%s: no turn/start", tr.Name)
	return ""
}

// codexAnswer reads the answers of the transcript's response to
// item/tool/requestUserInput, by question id.
func codexAnswer(t *testing.T, tr *aitest.Transcript) harness.Answer {
	t.Helper()
	for _, l := range tr.Lines {
		var f struct {
			Method *string `json:"method"`
			Result struct {
				Answers map[string]struct {
					Answers []string `json:"answers"`
				} `json:"answers"`
			} `json:"result"`
		}
		if l.Kind != aitest.Client || json.Unmarshal([]byte(l.Text), &f) != nil || f.Method != nil || len(f.Result.Answers) == 0 {
			continue
		}
		a := harness.Answer{Answers: map[string][]string{}}
		for id, ans := range f.Result.Answers {
			a.Answers[id] = ans.Answers
		}
		return a
	}
	t.Fatalf("%s: no answer", tr.Name)
	return harness.Answer{}
}

// events collects a session's events on a goroutine of its own, so that
// the session never waits for the test, and lets the test wait for one.
type events struct {
	mu     sync.Mutex
	cond   *sync.Cond
	all    []harness.Event
	next   int // the first event await has not looked at
	closed bool
}

func watch(ch <-chan harness.Event) *events {
	e := &events{}
	e.cond = sync.NewCond(&e.mu)
	go func() {
		for ev := range ch {
			e.mu.Lock()
			e.all = append(e.all, ev)
			e.cond.Broadcast()
			e.mu.Unlock()
		}
		e.mu.Lock()
		e.closed = true
		e.cond.Broadcast()
		e.mu.Unlock()
	}()
	return e
}

// await returns the first event after the last one await returned that
// pred takes, failing the test when none comes within ten seconds or the
// events end first.
func (e *events) await(t *testing.T, what string, pred func(harness.Event) bool) harness.Event {
	t.Helper()
	ev, ok := e.wait(pred)
	if !ok {
		e.mu.Lock()
		defer e.mu.Unlock()
		t.Fatalf("no event of %s; the session emitted %d events: %s", what, len(e.all), kinds(e.all))
	}
	return ev
}

// awaitClosed waits at most ten seconds for the events to end.
func (e *events) awaitClosed(t *testing.T) {
	t.Helper()
	e.wait(func(harness.Event) bool { return false })
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		t.Fatalf("the events did not end within 10s: %s", kinds(e.all))
	}
}

// wait looks for the next event pred takes for at most ten seconds; it
// reports false when the events end or the time is up first.
func (e *events) wait(pred func(harness.Event) bool) (harness.Event, bool) {
	expired := false
	timer := time.AfterFunc(10*time.Second, func() {
		e.mu.Lock()
		expired = true
		e.cond.Broadcast()
		e.mu.Unlock()
	})
	defer timer.Stop()
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		for ; e.next < len(e.all); e.next++ {
			if pred(e.all[e.next]) {
				e.next++
				return e.all[e.next-1], true
			}
		}
		if e.closed || expired {
			return harness.Event{}, false
		}
		e.cond.Wait()
	}
}

func kinds(evs []harness.Event) string {
	var b strings.Builder
	for _, ev := range evs {
		b.WriteString(string(ev.Kind))
		if ev.Notice != nil {
			b.WriteString("(" + string(ev.Notice.Code) + ": " + ev.Notice.Text + ")")
		}
		b.WriteByte(' ')
	}
	return b.String()
}
