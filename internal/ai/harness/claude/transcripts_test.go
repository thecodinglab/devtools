package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// The session of the transcript fixtures in testdata/transcripts, built by
// hand in the shapes claude 2.1.336 writes (transcripts.go), with
// invented content: the files of one session's directory, and under
// final/ the final record of its workflow run, which a test puts in place
// to read the run as ended.
const (
	diskSession = "00000000-0000-4000-8000-000000000003"
	diskCwd     = "/private/tmp/live-w1"
	diskAgent   = "a1b2c3d4e5f60718a"
	diskNested  = "a2222222222222222"
	diskRunning = "a3333333333333333"
	diskRun     = "wf_0a1b2c3d-4e5"
)

// sessionTree copies the fixtures into a claude configuration directory of
// the test's own, as the directory of the session diskSession in the
// project of diskCwd, with the workflow's final record when final is set.
// It returns the configuration directory and the session's directory.
func sessionTree(t *testing.T, final bool) (config, dir string) {
	t.Helper()
	config = t.TempDir()
	dir = filepath.Join(config, "projects", projectDir(diskCwd), diskSession)
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "transcripts"))); err != nil {
		t.Fatal(err)
	}
	if final {
		name := diskRun + ".json"
		if err := os.Rename(filepath.Join(dir, "final", "workflows", name), filepath.Join(dir, "workflows", name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, "final")); err != nil {
		t.Fatal(err)
	}
	return config, dir
}

func readDisk(t *testing.T, config string, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
	t.Helper()
	return readTranscript(context.Background(), config, diskCwd, diskSession, run, sub, false)
}

// brief is what the replay tests compare of an item.
type brief struct {
	ID    string
	Type  harness.ItemType
	State harness.ItemState
	Phase harness.AgentPhase
	Text  string
}

func briefs(items []harness.Item) []brief {
	var out []brief
	for _, it := range items {
		text := it.Text
		switch it.Type {
		case harness.ItemCommand:
			text = it.Command
		case harness.ItemTool:
			text = it.Tool
		case harness.ItemFileChange:
			text = it.Files[0].Path
		}
		out = append(out, brief{ID: it.ID, Type: it.Type, State: it.State, Phase: it.Phase, Text: text})
	}
	return out
}

func TestAnAgentsFileReplaysToTheItemsALiveTurnWouldHaveHad(t *testing.T) {
	config, _ := sessionTree(t, false)
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentTask, ID: diskAgent}, "")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != "Tidy the widget package" || doc.State != harness.ItemDone || doc.Omitted != 0 {
		t.Fatalf("the doc: %q %s omitted %d", doc.Title, doc.State, doc.Omitted)
	}
	prompt := "00000000-0000-4000-8000-000000000500"
	want := []brief{
		{prompt, harness.ItemUser, harness.ItemDone, "", "Look at the widget package: run its tests, fix the doc comment of New, and ask a helper to list the TODOs."},
		{"msg_a01/thinking", harness.ItemReasoning, harness.ItemDone, "", ""},
		{"msg_a01", harness.ItemAgent, harness.ItemDone, harness.PhaseCommentary, "I will run the tests first."},
		{"toolu_b1", harness.ItemCommand, harness.ItemDone, "", "go test ./widget"},
		{"toolu_r1", harness.ItemTool, harness.ItemDone, "", "Read"},
		{"toolu_e1", harness.ItemFileChange, harness.ItemDone, "", "/w/widget/widget.go"},
		{"toolu_n1", harness.ItemSubagent, harness.ItemDone, "", "List the TODOs"},
		{prompt + "/plan", harness.ItemPlan, harness.ItemDone, "", ""},
		{"msg_a06", harness.ItemAgent, harness.ItemDone, harness.PhaseFinal, "The tests pass, New has its doc comment, and a helper lists the TODOs."},
	}
	if got := briefs(doc.Items); !reflect.DeepEqual(got, want) {
		t.Fatalf("the items:\n got %+v\nwant %+v", got, want)
	}
	for _, it := range doc.Items {
		if it.Turn != prompt {
			t.Fatalf("%s is in the turn %q, not the prompt's", it.ID, it.Turn)
		}
	}
	at := func(id string) harness.Item {
		for _, it := range doc.Items {
			if it.ID == id {
				return it
			}
		}
		t.Fatalf("no item %s", id)
		return harness.Item{}
	}
	if cmd := at("toolu_b1"); cmd.Output != "ok  \texample.com/widget\t0.012s" {
		t.Fatalf("the command's output: %q", cmd.Output)
	}
	if edit := at("toolu_e1"); edit.Files[0].Op != harness.FileUpdate || !strings.Contains(edit.Files[0].Diff, "+// New makes a widget.") {
		t.Fatalf("the edit: %+v", edit.Files)
	}
	// The nested agent can be entered: its id is the file beside this one,
	// whose meta says it has finished.
	nested := at("toolu_n1")
	if nested.Run != (harness.AgentRun{Kind: harness.AgentTask, ID: diskNested, Model: "claude-haiku-5-5", Background: true}) || nested.Agent != "Explore" {
		t.Fatalf("the nested agent's item: %+v", nested)
	}
	inner, err := readDisk(t, config, nested.Run, "")
	if err != nil || inner.State != harness.ItemDone || len(inner.Items) != 2 || inner.Items[1].Phase != harness.PhaseFinal {
		t.Fatalf("the nested agent's transcript: %+v, %v", inner, err)
	}
	if plan := at(prompt + "/plan"); len(plan.Steps) != 2 || plan.Steps[1].Status != harness.StepCompleted {
		t.Fatalf("the plan: %+v", plan.Steps)
	}
	for _, it := range doc.Items {
		if strings.Contains(it.Text, "reminder") || strings.Contains(it.Text, "still writing") {
			t.Fatalf("a record that is no message, or the partial last line, became %+v", it)
		}
	}
}

func TestARunningAgentsFileLeavesItsCallRunningAndItsTextCommentary(t *testing.T) {
	config, _ := sessionTree(t, false)
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentTask, ID: diskRunning}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []brief{
		{"00000000-0000-4000-8000-000000000522", harness.ItemUser, harness.ItemDone, "", "Watch the build log and report the first error."},
		{"msg_w01", harness.ItemAgent, harness.ItemDone, harness.PhaseCommentary, "Reading the log."},
		{"toolu_w1", harness.ItemCommand, harness.ItemRunning, "", "tail -f build.log"},
	}
	if got := briefs(doc.Items); doc.State != harness.ItemRunning || !reflect.DeepEqual(got, want) {
		t.Fatalf("a running agent: %s\n got %+v\nwant %+v", doc.State, got, want)
	}
}

// TestAnAgentThatReturnedItsStructuredAnswerHasEnded reads an agent whose
// prompt claude marked isMeta, as it does in half the files of 2.1.336,
// and whose meta never says finished, as for an agent that ends with its
// structured answer: the prompt is its prompt, a later isMeta record is
// none, and the answer's end is the agent's. The answer is the agent's
// final message, its JSON in a fenced block, in place of the call that
// gave it, which would be a step of its work.
func TestAnAgentThatReturnedItsStructuredAnswerHasEnded(t *testing.T) {
	config, _ := sessionTree(t, false)
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentTask, ID: "a4444444444444444"}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []brief{
		{"00000000-0000-4000-8000-000000000529", harness.ItemUser, harness.ItemDone, "", "Count the exported functions of widget.go and answer with the schema."},
		{"toolu_s1", harness.ItemTool, harness.ItemDone, "", "Grep"},
		{"toolu_s2", harness.ItemAgent, harness.ItemDone, harness.PhaseFinal, "```json\n{\n  \"count\": 2\n}\n```"},
	}
	if got := briefs(doc.Items); doc.State != harness.ItemDone || !reflect.DeepEqual(got, want) {
		t.Fatalf("an agent that returned its answer: %s\n got %+v\nwant %+v", doc.State, got, want)
	}
}

func TestAWorkflowWhileItRunsIsReadFromItsJournal(t *testing.T) {
	config, _ := sessionTree(t, false)
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := harness.AgentDoc{
		Title: "tidy-docs", State: harness.ItemRunning, Phases: []string{"Check", "Fix"},
		Agents: []harness.WorkflowAgent{
			{ID: "a00000000000000a1", Label: "check a.go", Phase: "Check", Type: "workflow-subagent", Model: "claude-haiku-5-5", State: harness.ItemDone,
				Result: `{"verdict":"ok","notes":"The doc comments of a.go are right."}`},
			{ID: "a00000000000000a2", Label: "check b.go", Phase: "Check", Type: "workflow-subagent", Model: "claude-haiku-5-5", State: harness.ItemDone,
				Result: "b.go: the comment of Close names the wrong type."},
			{ID: "a00000000000000a3", Label: "fix the comments", Phase: "Fix", Type: "workflow-subagent", Model: "claude-haiku-5-5", State: harness.ItemRunning},
		},
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("the running workflow:\n got %+v\nwant %+v", doc, want)
	}
}

func TestAnEndedWorkflowMergesItsFinalRecordWithItsJournal(t *testing.T) {
	config, _ := sessionTree(t, true)
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := harness.AgentDoc{
		Title: "tidy-docs", State: harness.ItemFailed, Phases: []string{"Check", "Fix"},
		Agents: []harness.WorkflowAgent{
			{ID: "a00000000000000a1", Label: "check a.go", Phase: "Check", Type: "workflow-subagent", Model: "claude-haiku-5-5", State: harness.ItemDone,
				Tokens: 12000, Tools: 3, Duration: 41 * time.Second, Result: `{"verdict":"ok"}`},
			{ID: "a00000000000000a2", Label: "check b.go", Phase: "Check", Type: "workflow-subagent", Model: "claude-haiku-5-5", State: harness.ItemDone,
				Tokens: 15000, Tools: 4, Duration: 52 * time.Second, Result: "b.go: the comment of Close names the wrong type."},
			{ID: "a00000000000000a3", Label: "fix the comments", Phase: "Fix", Type: "workflow-subagent", Model: "claude-sonnet-5-5", State: harness.ItemFailed,
				Tokens: 30000, Tools: 9, Duration: 90 * time.Second, Err: "the writer gave up"},
			// Queued when the run ended: no agent, and cut by the run's end.
			{Label: "review the fix", Phase: "Fix", State: harness.ItemInterrupted},
		},
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("the ended workflow:\n got %+v\nwant %+v", doc, want)
	}
}

func TestAWorkflowResumedAfterItEndedRunsDespiteItsOldFinalRecord(t *testing.T) {
	config, dir := sessionTree(t, true)
	runs := filepath.Join(dir, "subagents", "workflows", diskRun)
	// The resumed run started an agent the old record does not know.
	const fresh = "a00000000000000b1"
	j, err := os.OpenFile(filepath.Join(runs, "journal.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(j, `{"type":"started","key":"v2:4444","agentId":%q,"label":"review again","phase":"Fix"}`+"\n", fresh)
	if err := errors.Join(err, j.Close()); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"user","uuid":"u1","parentUuid":null,"message":{"content":"Review the fix."}}` + "\n" +
		`{"type":"assistant","uuid":"u2","parentUuid":"u1","message":{"id":"m1","content":[{"type":"tool_use","id":"toolu_r","name":"Bash","input":{"command":"go test ./..."}}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(runs, "agent-"+fresh+".jsonl"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	d := testDriver()
	d.ConfigDir = config
	s := startWire(t, d)
	s.w.frame(fmt.Sprintf(`{"type":"system","subtype":"init","session_id":%q,"cwd":%q,"model":"claude-haiku-5-5"}`, diskSession, diskCwd))
	s.until("the session's id", func(ev harness.Event) bool { return ev.Session != nil && ev.Session.ID == diskSession })
	ref, _ := s.send("resume the workflow", harness.Queue)
	s.w.frame(
		toolStart("msg_1", "toolu_w", "Workflow"),
		toolUse("msg_1", "toolu_w", "Workflow", fmt.Sprintf(`{"scriptPath":"/x","resumeFromRunId":%q}`, diskRun)),
		toolResultText("toolu_w", "Workflow launched in background.", false,
			fmt.Sprintf(`{"status":"async_launched","taskId":"w2","taskType":"local_workflow","workflowName":"tidy-docs","runId":%q}`, diskRun)),
		textFrame("msg_2", "It runs."), resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)

	run := harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}
	read := func(sub string) harness.AgentDoc {
		t.Helper()
		doc, err := s.AgentTranscript(context.Background(), run, sub)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	states := func(doc harness.AgentDoc) (got []string) {
		for _, a := range doc.Agents {
			got = append(got, a.Label+": "+string(a.State))
		}
		return got
	}

	doc := read("")
	// The agent the old end left queued is gone: the run queues it anew.
	want := []string{"check a.go: done", "check b.go: done", "fix the comments: failed", "review again: running"}
	if got := states(doc); doc.State != harness.ItemRunning || !reflect.DeepEqual(got, want) {
		t.Errorf("the resumed run is %s with %q, want running with %q", doc.State, got, want)
	}
	if doc.Agents[0].Tokens != 12000 || !reflect.DeepEqual(doc.Phases, []string{"Check", "Fix"}) {
		t.Errorf("the resumed run lost what the old record tells: %+v", doc)
	}
	agent := read(fresh)
	if n := len(agent.Items); agent.State != harness.ItemRunning || n == 0 || agent.Items[n-1].State != harness.ItemRunning {
		t.Errorf("the resumed run's agent: %+v, want it and its call running", agent)
	}

	// Once the run has ended its final record is the run's own again.
	s.w.frame(taskSystem("task_notification", `"task_id":"w2","tool_use_id":"toolu_w","status":"failed","summary":"one failed"`))
	s.until("the end of the run", itemEvent("toolu_w", harness.ItemFailed))
	doc = read("")
	want = []string{"check a.go: done", "check b.go: done", "fix the comments: failed", "review the fix: interrupted", "review again: interrupted"}
	got := states(doc)
	slices.Sort(got)
	slices.Sort(want)
	if doc.State != harness.ItemFailed || !reflect.DeepEqual(got, want) {
		t.Errorf("the ended run is %s with %q, want failed with %q", doc.State, got, want)
	}
}

// workflowTree is a session's directory with a run diskRun of this journal
// and, unless it is "", this final record. It returns the claude
// configuration directory.
func workflowTree(t *testing.T, journal, record string) string {
	t.Helper()
	config := t.TempDir()
	dir := filepath.Join(config, "projects", projectDir(diskCwd), diskSession)
	files := map[string]string{filepath.Join("subagents", "workflows", diskRun, "journal.jsonl"): journal}
	if record != "" {
		files[filepath.Join("workflows", diskRun+".json")] = record
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	return config
}

// readRun reads the overview of diskRun, live as the session tells.
func readRun(t *testing.T, config string, live bool) harness.AgentDoc {
	t.Helper()
	doc, err := readTranscript(context.Background(), config, diskCwd, diskSession, harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}, "", live)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestAWorkflowsAgentIsAsItsJournalTellsWhileTheRunGoes(t *testing.T) {
	const (
		launched = `{"type":"launched"}` + "\n"
		started  = `{"type":"started","key":"v2:1","agentId":"a1","label":"slow","phase":"Slow"}` + "\n"
		result   = `{"type":"result","key":"v2:1","agentId":"a1","result":"slow done"}` + "\n"
		failed   = `{"type":"failed","key":"v2:1","agentId":"a1","marksFollowers":true}` + "\n"
		// A call that failed before it had an agent.
		noAgent = `{"type":"failed","key":"v2:0","agentId":"","marksFollowers":true}` + "\n"
	)
	record := func(state string) string {
		return fmt.Sprintf(`{"status":"killed","workflowName":"w","phases":[{"title":"Slow"}],"workflowProgress":[`+
			`{"type":"workflow_agent","index":1,"label":"slow","phaseTitle":"Slow","agentId":"a1","state":%q,"tokens":70,"toolCalls":2,"durationMs":9000,"error":"it was cut","resultPreview":"old"}]}`, state)
	}
	for _, tc := range []struct {
		name, journal, record string
		live                  bool
		state                 harness.ItemState
		result                string
		tokens                int64
	}{
		{"it failed", launched + noAgent + started + failed, "", true, harness.ItemFailed, "", 0},
		{"it failed and was tried again", launched + started + failed + started, "", true, harness.ItemRunning, "", 0},
		{"a stop cut it, not started again yet", launched + started, record("progress"), true, harness.ItemInterrupted, "old", 70},
		{"a stop cut it, started again", launched + started + started, record("progress"), true, harness.ItemRunning, "", 0},
		{"a stop cut it, started again and done", launched + started + started + result, record("progress"), true, harness.ItemDone, "slow done", 0},
		{"a stop cut it, started again and failed", launched + started + started + failed, record("progress"), true, harness.ItemFailed, "", 0},
		{"it had failed, started again", launched + started + failed + started, record("error"), true, harness.ItemRunning, "", 0},
		{"it had ended before the resume", launched + started + result, record("done"), true, harness.ItemDone, "old", 70},
		{"the run ended", launched + started + started + result, record("done"), false, harness.ItemDone, "old", 70},
		{"the run was stopped", launched + started, record("progress"), false, harness.ItemInterrupted, "old", 70},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := readRun(t, workflowTree(t, tc.journal, tc.record), tc.live)
			if len(doc.Agents) != 1 {
				t.Fatalf("agents: %+v, want one", doc.Agents)
			}
			if a := doc.Agents[0]; a.State != tc.state || a.Result != tc.result || a.Tokens != tc.tokens || a.Label != "slow" || a.Phase != "Slow" {
				t.Errorf("the agent: %+v, want it %s with the result %q and %d tokens", a, tc.state, tc.result, tc.tokens)
			}
		})
	}
}

func TestPhasesWhoseTitlesAreCutToTheSameTextStayApart(t *testing.T) {
	long := strings.Repeat("a very long phase title ", 10)
	journal := fmt.Sprintf(`{"type":"started","agentId":"a2","label":"two","phase":%q}`+"\n"+`{"type":"started","agentId":"a1","label":"one","phase":%q}`+"\n", long+"TWO", long+"ONE")
	record := fmt.Sprintf(`{"status":"completed","phases":[{"title":%q},{"title":%q}],"workflowProgress":[{"type":"workflow_agent","agentId":"a2","phaseTitle":%q,"state":"done"},{"type":"workflow_agent","agentId":"a1","phaseTitle":%q,"state":"done"}]}`,
		long+"ONE", long+"TWO", long+"TWO", long+"ONE")
	for _, rec := range []string{"", record} {
		doc := readRun(t, workflowTree(t, journal, rec), rec == "")
		if len(doc.Phases) != 2 || doc.Phases[0] == doc.Phases[1] {
			t.Fatalf("the phases: %q, want two apart", doc.Phases)
		}
		one, two := doc.Agents[1].Phase, doc.Agents[0].Phase
		if one == two || !slices.Contains(doc.Phases, one) || !slices.Contains(doc.Phases, two) {
			t.Errorf("the agents' phases %q and %q, want one each of %q", one, two, doc.Phases)
		}
		if rec != "" && one != doc.Phases[0] {
			t.Errorf("the first phase's agent is in %q, want %q", one, doc.Phases[0])
		}
		for _, p := range doc.Phases {
			if len(p) > agentTitle {
				t.Errorf("a phase of %d bytes, want at most %d", len(p), agentTitle)
			}
		}
	}
}

func TestATextThatShowsNothingIsNone(t *testing.T) {
	for in, want := range map[string]string{
		"\u200b":           "",
		" \u200d\u2060\n ": "",
		"\u202e\ufe0f":     "",
		"\u3164":           "",
		"zero\u200bwidth":  "zero\u200bwidth",
		"👩\u200d🚀":         "👩\u200d🚀",
		"-":                "-",
	} {
		if got := oneLine(in, agentTitle); got != want {
			t.Errorf("oneLine(%+q) = %+q, want %+q", in, got, want)
		}
	}
}

func TestAWorkflowsAgentIsReadByItsID(t *testing.T) {
	config, _ := sessionTree(t, false)
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}, "a00000000000000a2")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != "check b.go" || doc.State != harness.ItemDone || len(doc.Agents) != 0 || len(doc.Phases) != 0 {
		t.Fatalf("the workflow's agent: %+v", doc)
	}
	got := briefs(doc.Items)
	if len(got) != 3 || got[1].Type != harness.ItemTool || got[1].State != harness.ItemDone || got[2].Phase != harness.PhaseFinal {
		t.Fatalf("the workflow agent's items: %+v", got)
	}
	// An agent of the run whose file is not there (yet) has none.
	if _, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}, "a00000000000000a3"); !errors.Is(err, harness.ErrNoTranscript) {
		t.Fatalf("an agent without a file: %v", err)
	}
}

// nestedAgent writes a nested agent of the session's directory dir as
// claude does, in subagents/: a transcript of one prompt, and a meta that
// names parent as the agent that started it, or none when parent is "-".
func nestedAgent(t *testing.T, dir, id, parent string) {
	t.Helper()
	sub := filepath.Join(dir, "subagents")
	prompt := fmt.Sprintf(`{"parentUuid":null,"isSidechain":true,"agentId":%q,"message":{"role":"user","content":"Prompt of %s."},"type":"user","uuid":"u-%s"}`, id, id, id)
	if err := os.WriteFile(filepath.Join(sub, "agent-"+id+".jsonl"), []byte(prompt+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if parent == "-" {
		return
	}
	meta := fmt.Sprintf(`{"agentType":"general-purpose","description":"Nested %s","spawnDepth":2,"parentAgentId":%q}`, id, parent)
	if err := os.WriteFile(filepath.Join(sub, "agent-"+id+".meta.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestANestedAgentIsReadOnlyWhenItsParentsLeadToTheAgentRead reads the
// agents nested below an agent and below a workflow's agent, at depth 2
// and 3, and refuses those its storage does not tell are below: a
// sibling's, one in a cycle, one without a meta, one too deep.
func TestANestedAgentIsReadOnlyWhenItsParentsLeadToTheAgentRead(t *testing.T) {
	config, dir := sessionTree(t, false)
	task := harness.AgentRun{Kind: harness.AgentTask, ID: diskAgent}
	wf := harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}
	nestedAgent(t, dir, "an3", diskNested)             // diskAgent > diskNested > an3
	nestedAgent(t, dir, "asib", diskRunning)           // below another agent
	nestedAgent(t, dir, "acyc1", "acyc2")              // a cycle of two,
	nestedAgent(t, dir, "acyc2", "acyc1")              // nowhere near diskAgent
	nestedAgent(t, dir, "anometa", "-")                // no meta at all
	nestedAgent(t, dir, "awf2", "a00000000000000a2")   // a workflow agent's
	nestedAgent(t, dir, "awf3", "awf2")                // and below it
	nestedAgent(t, dir, "aother", "a00000000000000b1") // an agent of no run of the session
	prev := diskAgent
	for i := range maxNestDepth + 1 { // a chain one longer than read
		id := fmt.Sprintf("adeep%d", i)
		nestedAgent(t, dir, id, prev)
		prev = id
	}

	for _, tc := range []struct {
		run harness.AgentRun
		sub string
	}{
		{task, diskNested},
		{task, "an3"},
		{task, fmt.Sprintf("adeep%d", maxNestDepth-1)},
		{wf, "awf2"},
		{wf, "awf3"},
	} {
		doc, err := readDisk(t, config, tc.run, tc.sub)
		if err != nil || len(doc.Items) == 0 || doc.Items[0].Type != harness.ItemUser {
			t.Errorf("%s of %s: %+v, %v", tc.sub, tc.run.ID, doc, err)
		}
	}
	if doc, _ := readDisk(t, config, task, "an3"); doc.Title != "Nested an3" || doc.Items[0].Text != "Prompt of an3." {
		t.Errorf("the agent at depth 3: %+v", doc)
	}

	for _, tc := range []struct {
		name string
		run  harness.AgentRun
		sub  string
	}{
		{"the agent itself", task, diskAgent},
		{"a sibling's agent", task, "asib"},
		{"an agent in a cycle", task, "acyc1"},
		{"an agent without a meta", task, "anometa"},
		{"an agent too deep", task, fmt.Sprintf("adeep%d", maxNestDepth)},
		{"a workflow agent's agent below an agent", task, "awf2"},
		{"an agent's agent below a workflow", wf, "an3"},
		{"an agent of another run's agent", wf, "aother"},
		{"a sub with a path", task, "../" + diskNested},
	} {
		if doc, err := readDisk(t, config, tc.run, tc.sub); !errors.Is(err, harness.ErrNoTranscript) {
			t.Errorf("%s: %+v, %v, want ErrNoTranscript", tc.name, doc, err)
		}
	}

	// A meta that does not decode leads nowhere, though the decoder fills
	// in the parent it names before it fails on a field of the wrong type.
	nestedAgent(t, dir, "abadmeta", "-")
	bad := fmt.Sprintf(`{"agentType":"general-purpose","parentAgentId":%q,"finished":"yes"}`, diskAgent)
	if err := os.WriteFile(filepath.Join(dir, "subagents", "agent-abadmeta.meta.json"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if doc, err := readDisk(t, config, task, "abadmeta"); !errors.Is(err, harness.ErrNoTranscript) {
		t.Errorf("an agent whose meta does not decode: %+v, %v, want ErrNoTranscript", doc, err)
	}

	// A parent that is a symlink to the agent read leads nowhere.
	sub := filepath.Join(dir, "subagents")
	if err := os.Symlink(filepath.Join(sub, "agent-"+diskNested+".meta.json"), filepath.Join(sub, "agent-alink.meta.json")); err != nil {
		t.Fatal(err)
	}
	nestedAgent(t, dir, "abelowlink", "alink")
	if _, err := readDisk(t, config, task, "abelowlink"); !errors.Is(err, harness.ErrNoTranscript) {
		t.Errorf("a parent whose meta is a symlink: %v", err)
	}
}

func TestATranscriptIsReadOnlyByAnIDAndOnlyFromARegularFileUnderTheProjects(t *testing.T) {
	config, dir := sessionTree(t, false)
	task := func(id string) harness.AgentRun { return harness.AgentRun{Kind: harness.AgentTask, ID: id} }
	wf := harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}
	for _, tc := range []struct {
		name string
		run  harness.AgentRun
		sub  string
	}{
		{"a path", task("../" + diskAgent), ""},
		{"a separator", task("x/" + diskAgent), ""},
		{"a dot", task("a.b"), ""},
		{"no id", task(""), ""},
		{"a long id", task(strings.Repeat("a", 129)), ""},
		{"a sub of an agent", task(diskAgent), "a00000000000000a2"},
		{"a run that is no wf_", harness.AgentRun{Kind: harness.AgentWorkflow, ID: "a00000000000000a2"}, ""},
		{"a run with a path", harness.AgentRun{Kind: harness.AgentWorkflow, ID: "wf_../" + diskRun}, ""},
		{"a sub with a path", wf, "../agent-a00000000000000a2"},
		{"a codex thread", harness.AgentRun{Kind: harness.AgentThread, ID: diskAgent}, ""},
		{"an agent with no file", task("a9999999999999999"), ""},
		{"a run with no files", harness.AgentRun{Kind: harness.AgentWorkflow, ID: "wf_none"}, ""},
	} {
		if _, err := readDisk(t, config, tc.run, tc.sub); !errors.Is(err, harness.ErrNoTranscript) {
			t.Errorf("%s: %v, want ErrNoTranscript", tc.name, err)
		}
	}
	if _, err := readTranscript(context.Background(), config, diskCwd, "", task(diskAgent), "", false); !errors.Is(err, harness.ErrNoTranscript) {
		t.Errorf("a session without an id: %v", err)
	}
	if _, err := readTranscript(context.Background(), "", diskCwd, diskSession, task(diskAgent), "", false); !errors.Is(err, harness.ErrNoTranscript) {
		t.Errorf("no configuration directory: %v", err)
	}

	sub := filepath.Join(dir, "subagents")
	// A symlink to a transcript of the same session is refused too.
	if err := os.Symlink(filepath.Join(sub, "agent-"+diskAgent+".jsonl"), filepath.Join(sub, "agent-alink.jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := readDisk(t, config, task("alink"), ""); !errors.Is(err, harness.ErrNoTranscript) {
		t.Errorf("a symlinked file: %v", err)
	}
	// A directory that leads out of the projects.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "agent-aout.jsonl"), []byte(`{"type":"user","uuid":"u","message":{"content":"secret"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(sub, "workflows", "wf_out")); err != nil {
		t.Fatal(err)
	}
	if doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: "wf_out"}, "aout"); !errors.Is(err, harness.ErrNoTranscript) {
		t.Errorf("a file outside the projects: %+v, %v", doc, err)
	}
	// A fifo is no regular file, and the read does not block on it.
	if err := syscall.Mkfifo(filepath.Join(sub, "agent-afifo.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readDisk(t, config, task("afifo"), "")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, harness.ErrNoTranscript) {
			t.Errorf("a fifo: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read of a fifo blocks")
	}
}

func TestOfALongFileOnlyTheTailIsReadAndOmittedSaysSo(t *testing.T) {
	config, dir := sessionTree(t, false)
	var b bytes.Buffer
	b.WriteString(`{"type":"user","uuid":"u-first","message":{"role":"user","content":"The prompt the tail cuts off."}}` + "\n")
	// The records of the requests claude made, which are skipped by their
	// type, fill the file past the bound.
	filler := `{"type":"api-request","body":"` + strings.Repeat("x", 1<<20) + `"}` + "\n"
	for b.Len() < maxTranscriptRead+(2<<20) {
		b.WriteString(filler)
	}
	// One record longer than a record may be, which is skipped whole.
	b.WriteString(`{"type":"assistant","message":{"id":"msg_long","content":[{"type":"text","text":"` + strings.Repeat("y", maxRecordLine) + `"}]}}` + "\n")
	b.WriteString(`{"parentUuid":"u-first","type":"assistant","uuid":"u-last","message":{"id":"msg_last","content":[{"type":"text","text":"The answer."}],"stop_reason":"end_turn"}}` + "\n")
	path := filepath.Join(dir, "subagents", "agent-along.jsonl")
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentTask, ID: "along"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := briefs(doc.Items); len(got) != 1 || got[0].ID != "msg_last" || doc.Omitted < 1 {
		t.Fatalf("the tail of a long file: %+v, omitted %d", got, doc.Omitted)
	}
}

func TestReadLinesStartsAtTheFirstWholeLineOfTheTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lines")
	if err := os.WriteFile(path, []byte("first\nsecond\nthird"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A bound past the size reads it all; a smaller one reads the tail
	// from the first line that starts in it, whole.
	for _, tc := range []struct {
		limit int64
		want  string
		cut   bool
	}{
		{18, "[first second third]", false},
		{12, "[second third]", true}, // starts at "second"
		{8, "[third]", true},         // starts within "second"
		{6, "[third]", true},         // starts at the newline before "third"
		{5, "[third]", true},         // starts at "third"
	} {
		var got []string
		cut, err := readLines(context.Background(), f, 18, tc.limit, func(b []byte) { got = append(got, string(b)) })
		if err != nil || cut != tc.cut || fmt.Sprint(got) != tc.want {
			t.Errorf("limit %d: %q, cut %v, %v; want %s", tc.limit, got, cut, err, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readLines(ctx, f, 18, 18, func([]byte) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read with an ended ctx: %v", err)
	}
}

func TestTheReplayKeepsTheNewestItems(t *testing.T) {
	rp := newReplay()
	n := harness.MaxAgentItems + 10
	for i := range n {
		rp.line(fmt.Appendf(nil, `{"type":"user","uuid":"u%d","message":{"role":"user","content":"message %d"}}`, i, i))
	}
	items, omitted := rp.done(true)
	if len(items) != harness.MaxAgentItems || omitted != 10 || items[0].ID != "u10" || items[len(items)-1].ID != fmt.Sprintf("u%d", n-1) {
		t.Fatalf("%d items from %s, omitted %d", len(items), items[0].ID, omitted)
	}
}

func TestASessionReadsItsAgentsFromTheDirectoryOfItsCwdOrElseByItsID(t *testing.T) {
	config, _ := sessionTree(t, false)
	for _, cwd := range []string{diskCwd, "/somewhere/claude/names/otherwise"} {
		d := testDriver()
		d.ConfigDir = config
		s := startWire(t, d)
		s.w.frame(fmt.Sprintf(`{"type":"system","subtype":"init","session_id":%q,"cwd":%q,"model":"claude-haiku-5-5"}`, diskSession, cwd))
		s.until("the session's id", func(ev harness.Event) bool { return ev.Session != nil && ev.Session.ID == diskSession })
		var at harness.AgentTranscripts = s.Session
		doc, err := at.AgentTranscript(context.Background(), harness.AgentRun{Kind: harness.AgentTask, ID: diskAgent}, "")
		if err != nil || doc.Title != "Tidy the widget package" || len(doc.Items) == 0 {
			t.Fatalf("cwd %s: %+v, %v", cwd, doc, err)
		}
	}
}

func TestClaudesConfigDirIsTheOneItsEnvironmentNames(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	d := testDriver()
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{nil, filepath.Join(home, ".claude")},
		{[]string{"CLAUDE_CONFIG_DIR=/a", "PATH=/bin", "CLAUDE_CONFIG_DIR=/b"}, "/b"},
		{[]string{"CLAUDE_CONFIG_DIR=/a", "CLAUDE_CONFIG_DIR="}, filepath.Join(home, ".claude")},
	} {
		if got := d.configDir(tc.env); got != tc.want {
			t.Errorf("configDir(%q) = %q, want %q", tc.env, got, tc.want)
		}
	}
	d.ConfigDir = "/given"
	if got := d.configDir([]string{"CLAUDE_CONFIG_DIR=/b"}); got != "/given" {
		t.Errorf("the driver's ConfigDir is not the one: %q", got)
	}
	if got := projectDir("/private/tmp/live-w1.x_y é😀"); got != "-private-tmp-live-w1-x-y----" {
		t.Errorf("projectDir = %q", got)
	}
}

// A link inside claude's projects that leads to another session's files
// is no way into them: a session reads only its own directory, and every
// directory on the way to a file of it is a directory of its own, no
// symlink, whatever lies at the link's other end.
func TestATranscriptIsReadOnlyFromItsOwnSessionsDirectory(t *testing.T) {
	const sibling = "00000000-0000-4000-8000-000000000004"
	setup := func(t *testing.T) (config, dir, other string) {
		t.Helper()
		config, dir = sessionTree(t, false)
		other = filepath.Join(filepath.Dir(dir), sibling)
		agent := `{"type":"user","uuid":"u","message":{"role":"user","content":"another session's prompt"}}` + "\n"
		for _, p := range []string{
			filepath.Join(other, "subagents", "agent-asib.jsonl"),
			filepath.Join(other, "subagents", "workflows", "wf_sib", "agent-asib.jsonl"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(agent), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// The sibling's own read of its agent works.
		if _, err := readTranscript(context.Background(), config, diskCwd, sibling, harness.AgentRun{Kind: harness.AgentTask, ID: "asib"}, "", false); err != nil {
			t.Fatalf("the sibling's own read: %v", err)
		}
		return config, dir, other
	}
	task := harness.AgentRun{Kind: harness.AgentTask, ID: "asib"}

	t.Run("a workflow's directory that links into the sibling", func(t *testing.T) {
		config, dir, other := setup(t)
		if err := os.Symlink(filepath.Join(other, "subagents", "workflows", "wf_sib"), filepath.Join(dir, "subagents", "workflows", "wf_sib")); err != nil {
			t.Fatal(err)
		}
		if doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: "wf_sib"}, "asib"); !errors.Is(err, harness.ErrNoTranscript) {
			t.Fatalf("the sibling's workflow agent through a link: %+v, %v", doc, err)
		}
	})
	t.Run("a subagents directory that links into the sibling", func(t *testing.T) {
		config, dir, other := setup(t)
		sub := filepath.Join(dir, "subagents")
		if err := os.RemoveAll(sub); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(other, "subagents"), sub); err != nil {
			t.Fatal(err)
		}
		if doc, err := readDisk(t, config, task, ""); !errors.Is(err, harness.ErrNoTranscript) {
			t.Fatalf("the sibling's agent through a link: %+v, %v", doc, err)
		}
	})
	t.Run("a session directory that links to the sibling", func(t *testing.T) {
		config, dir, other := setup(t)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, dir); err != nil {
			t.Fatal(err)
		}
		if doc, err := readDisk(t, config, task, ""); !errors.Is(err, harness.ErrNoTranscript) {
			t.Fatalf("the sibling's agent through a linked session: %+v, %v", doc, err)
		}
	})
}

// A running workflow without a final record is named by its script's file
// name. A fifo where the scripts' directory should be leaves it unnamed,
// and the read does not wait on it.
func TestAFifoForTheWorkflowScriptsLeavesTheRunUnnamedWithoutBlocking(t *testing.T) {
	config, dir := sessionTree(t, false)
	scripts := filepath.Join(dir, "workflows", "scripts")
	if err := os.RemoveAll(scripts); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(scripts, 0o600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		doc harness.AgentDoc
		err error
	}
	done := make(chan result, 1)
	go func() {
		doc, err := readDisk(t, config, harness.AgentRun{Kind: harness.AgentWorkflow, ID: diskRun}, "")
		done <- result{doc, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.doc.Title != "" || len(r.doc.Agents) != 3 {
			t.Fatalf("the workflow beside a fifo: %+v, %v", r.doc, r.err)
		}
	case <-time.After(5 * time.Second):
		// Unblock the open so that the test's goroutine ends.
		if f, err := os.OpenFile(scripts, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		t.Fatal("the read of the workflow blocks on the fifo of its scripts")
	}
}
