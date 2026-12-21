package claude

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

// How claude's content maps to items (section 4 of the plan, "Claude"):
//
//   - the text blocks of one assistant message are one agent item whose id
//     is the message id; its thinking blocks are one reasoning item,
//     "<message id>/thinking". Thinking arrives with empty text and only a
//     signature, so a reasoning item may stay empty.
//   - every tool_use block is one item whose id is the tool_use id: Bash
//     a command, Edit and Write a file_change, mcp__<server>__<tool> an
//     mcp item, anything else a tool item. Its tool_result, with the
//     structured tool_use_result at the top level of the same user frame,
//     ends it.
//   - an Agent call (Task in older versions) and a Workflow call are a
//     subagent item: Agent the agent's type, Text its task (a workflow's
//     name), Input the call's input, Run what claude tells of the agent.
//     A result that launched the agent in the background leaves it
//     running past its turn, and claude's task frames end it (agents.go);
//     the agent's own messages are read from claude's files on demand
//     (transcripts.go), never mapped here.
//   - TodoWrite, TaskCreate and TaskUpdate are no tool items: the
//     checklist they write is the turn's one plan item, "<turn id>/plan",
//     whose Steps every such call of the turn updates in place. The list
//     is the session's: a call's tool_result that tells of its success
//     commits what the call did to it, and a turn's plan starts from what
//     the turns before committed, as claude's task list carries over. The
//     item runs while such a call does and shows what the calls running
//     would make of the list, in the order they started.
//   - system/status "compacting" starts a compaction item, and
//     system/compact_boundary ends it with the trigger and the tokens
//     before; its id is the uuid of the first of those frames. The status
//     with compact_result "success" comes before the boundary and leaves
//     the item running for it. A status
//     null without a compact_result while it runs ends it declined: claude
//     skipped the compaction (a PreCompact hook blocked it). A
//     compact_result "failed" ends it failed with compact_error; the
//     synthetic assistant message (model <synthetic>) that repeats that
//     error is no agent item, and the result's text that does is not the
//     turn's final text.

// reasoningID returns the id of the reasoning item of a message.
func reasoningID(msgID string) string { return msgID + "/thinking" }

// planID returns the id of the plan item of a turn.
func planID(turnID string) string { return turnID + "/plan" }

// The tools whose calls make the plan item: TodoWrite writes the whole
// list each time; TaskCreate and TaskUpdate, which claude 2.1.336 offers
// in its place unless CLAUDE_CODE_ENABLE_TASKS is false, add and change
// one task of it. Claude offers either to a current model only with
// CLAUDE_CODE_ENABLE_TODO_TOOLS true, which the driver sets (Env).
const (
	todoWrite  = "TodoWrite"
	taskCreate = "TaskCreate"
	taskUpdate = "TaskUpdate"
)

// planTool tells whether a tool's calls make the plan item.
func planTool(name string) bool {
	return name == todoWrite || name == taskCreate || name == taskUpdate
}

// planEntry is one entry of claude's checklist: its step, and for the
// task tools the id of its task, "" for a todo of TodoWrite's or a task
// whose id its result did not give.
type planEntry struct {
	task string
	step harness.Step
}

// planCall is a call of a plan tool that has not ended. whole is set once
// its input has come whole, and only such a call changes the list:
// todos is a TodoWrite's list, task the input of a task tool.
type planCall struct {
	id    string
	tool  string
	whole bool
	todos []harness.Step
	task  taskInput
}

// read takes the call's input. An input that is not yet whole (the {} of
// a stream's tool_use start) or not of the tool's shape leaves the call
// as it was: a TodoWrite needs its todos, which may be an empty list, a
// TaskCreate its subject and a TaskUpdate its taskId.
func (c *planCall) read(input json.RawMessage) {
	if len(input) == 0 || string(input) == "{}" {
		return
	}
	if c.tool == todoWrite {
		if steps, ok := todoSteps(input); ok {
			c.todos, c.whole = steps, true
		}
		return
	}
	var in taskInput
	if json.Unmarshal(input, &in) != nil {
		return
	}
	if c.tool == taskCreate && in.Subject != nil || c.tool == taskUpdate && in.TaskID != "" {
		c.task, c.whole = in, true
	}
}

// apply returns list as the call leaves it, a new slice; id is the id of
// the task a TaskCreate made, "" while it has not ended. A TodoWrite
// replaces the list, a TaskCreate adds a pending task at its end, and a
// TaskUpdate changes the task of its taskId, or removes it for the status
// "deleted"; one of a task the list does not hold (made before this
// session of the driver began, or by a call still running) changes
// nothing.
func (c *planCall) apply(list []planEntry, id string) []planEntry {
	switch {
	case !c.whole:
		return list
	case c.tool == todoWrite:
		out := make([]planEntry, 0, len(c.todos))
		for _, st := range c.todos {
			out = append(out, planEntry{step: st})
		}
		return out
	case c.tool == taskCreate:
		st := harness.Step{Text: *c.task.Subject, Status: harness.StepPending}
		if c.task.ActiveForm != nil {
			st.Active = *c.task.ActiveForm
		}
		return append(slices.Clone(list), planEntry{task: id, step: st})
	}
	i := slices.IndexFunc(list, func(e planEntry) bool { return e.task == c.task.TaskID })
	if i < 0 {
		return list
	}
	if c.task.Status != nil && *c.task.Status == "deleted" {
		return slices.Delete(slices.Clone(list), i, i+1)
	}
	out := slices.Clone(list)
	e := &out[i].step
	if c.task.Subject != nil {
		e.Text = *c.task.Subject
	}
	if c.task.ActiveForm != nil {
		e.Active = *c.task.ActiveForm
	}
	if c.task.Status != nil {
		e.Status = stepStatus(*c.task.Status)
	}
	return out
}

// succeeded tells whether a plan tool's call did what it asked, from its
// result: not an error, and for a TaskUpdate a success the structured
// result confirms, or, when the frame gave none (claude sends one
// tool_result per frame, so it does), a text of the form "Updated task
// #<id> ...". It also returns the id of the task a TaskCreate made, from
// the structured result or its text "Task #<id> created successfully:
// ...", "" when neither gives it.
func (c *planCall) succeeded(r toolResult, structured json.RawMessage) (bool, string) {
	if r.IsError {
		return false, ""
	}
	var res taskResult
	parsed := len(structured) > 0 && json.Unmarshal(structured, &res) == nil
	text := contentText(r.Content)
	switch c.tool {
	case taskCreate:
		if parsed && res.Task != nil && res.Task.ID != "" {
			return true, res.Task.ID
		}
		if rest, ok := strings.CutPrefix(text, "Task #"); ok {
			if id, _, ok := strings.Cut(rest, " created successfully"); ok && id != "" {
				return true, id
			}
		}
		return true, ""
	case taskUpdate:
		if parsed && res.Success != nil {
			return *res.Success, ""
		}
		return strings.HasPrefix(text, "Updated task #"), ""
	}
	return true, ""
}

// planSteps returns the steps of a list.
func planSteps(list []planEntry) []harness.Step {
	steps := make([]harness.Step, 0, len(list))
	for _, e := range list {
		steps = append(steps, e.step)
	}
	return steps
}

// todoSteps reads the steps of a TodoWrite's input. It reports false for
// an input that is not a todo list; an empty list is a plan with no steps
// left.
func todoSteps(input json.RawMessage) ([]harness.Step, bool) {
	var in todoInput
	if json.Unmarshal(input, &in) != nil || in.Todos == nil {
		return nil, false
	}
	steps := make([]harness.Step, 0, len(in.Todos))
	for _, td := range in.Todos {
		steps = append(steps, harness.Step{Text: td.Content, Active: td.ActiveForm, Status: stepStatus(td.Status)})
	}
	return steps, true
}

// stepStatus maps the status of a todo or a task: in_progress, completed,
// and pending for any other.
func stepStatus(s string) harness.StepStatus {
	switch s {
	case "in_progress":
		return harness.StepInProgress
	case "completed":
		return harness.StepCompleted
	}
	return harness.StepPending
}

// compactTrigger maps compact_metadata's trigger; another value is left
// out rather than guessed.
func compactTrigger(s string) harness.CompactTrigger {
	switch s {
	case "manual":
		return harness.CompactManual
	case "auto":
		return harness.CompactAuto
	}
	return ""
}

// textSeparator joins the text blocks of one message into its agent item.
const textSeparator = "\n\n"

// The tools whose calls run agents, and are subagent items: Agent starts
// one subagent (Task is its older name, and the name system/init lists
// for it in 2.1.336, whose tool_use blocks say Agent), Workflow a run of
// many in phases.
const (
	agentTool    = "Agent"
	taskTool     = "Task"
	workflowTool = "Workflow"
)

// agentKind returns the kind of agent a tool's calls run, "" for a tool
// that runs none.
func agentKind(name string) harness.AgentKind {
	switch name {
	case agentTool, taskTool:
		return harness.AgentTask
	case workflowTool:
		return harness.AgentWorkflow
	}
	return ""
}

// toolItem returns the running item of a tool_use block that has just
// started; its input may still be empty.
func toolItem(turnID string, b contentBlock) harness.Item {
	it := harness.Item{ID: b.ID, Turn: turnID, State: harness.ItemRunning}
	switch {
	case b.Name == "Bash":
		it.Type = harness.ItemCommand
	case b.Name == "Edit" || b.Name == "Write":
		it.Type = harness.ItemFileChange
	case agentKind(b.Name) != "":
		it.Type = harness.ItemSubagent
		it.Run.Kind = agentKind(b.Name)
	case strings.HasPrefix(b.Name, "mcp__"):
		it.Type = harness.ItemMCP
		it.Server, it.Tool = mcpName(b.Name)
	default:
		it.Type = harness.ItemTool
		it.Tool = b.Name
	}
	fillInput(&it, b.Name, b.Input)
	return it
}

// mcpName splits mcp__<server>__<tool>; a server name holds no "__".
func mcpName(name string) (server, tool string) {
	rest := strings.TrimPrefix(name, "mcp__")
	server, tool, ok := strings.Cut(rest, "__")
	if !ok {
		return rest, ""
	}
	return server, tool
}

// fillInput sets what an item shows of its tool's input, once the
// assistant frame has brought it whole. name is the tool's name.
func fillInput(it *harness.Item, name string, input json.RawMessage) {
	if len(input) == 0 || string(input) == "{}" {
		return
	}
	switch it.Type {
	case harness.ItemCommand:
		var in struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(input, &in) == nil {
			it.Command = in.Command
		}
	case harness.ItemFileChange:
		var in struct {
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal(input, &in) == nil && in.FilePath != "" {
			// An Edit updates a file. A Write creates or replaces one,
			// which only its result tells; until then its Op is empty.
			op := harness.FileOp("")
			if name == "Edit" {
				op = harness.FileUpdate
			}
			it.Files = []harness.File{{Path: in.FilePath, Op: op}}
		}
	case harness.ItemSubagent:
		// The input is kept whole, so that a view shows the agent's
		// prompt, or the workflow's script, from it.
		it.Input = compactJSON(input)
		fillAgent(it, input)
	default:
		it.Input = compactJSON(input)
	}
}

// fillAgent sets what a subagent item shows of its call's input. An Agent
// call names its agent's type and its task, in a few words or else by the
// first line of its prompt, and maybe a model, which its result replaces
// with the one claude resolved it to. A Workflow call names its workflow
// in the meta of its script; its result names it too, and that name
// stands.
func fillAgent(it *harness.Item, input json.RawMessage) {
	if it.Run.Kind == harness.AgentWorkflow {
		var in workflowInput
		if it.Text == "" && json.Unmarshal(input, &in) == nil {
			it.Text = in.Name
			if it.Text == "" {
				it.Text = scriptName(in.Script)
			}
		}
		return
	}
	var in agentInput
	if json.Unmarshal(input, &in) != nil {
		return
	}
	it.Agent = in.SubagentType
	it.Text = in.Description
	if it.Text == "" {
		it.Text = oneLine(firstLine(in.Prompt), agentTitle)
	}
	if it.Run.Model == "" {
		it.Run.Model = in.Model
	}
}

// agentTitle bounds the task a subagent item takes from the first line of
// its prompt, when its call gave no description.
const agentTitle = 200

// firstLine returns the first line of s that is not blank.
func firstLine(s string) string {
	for line := range strings.Lines(s) {
		if strings.TrimSpace(line) != "" {
			return line
		}
	}
	return ""
}

// scriptHead bounds how far into a workflow's script scriptName looks for
// its meta, which the script exports first.
const scriptHead = 4 << 10

// scriptName returns the name a Workflow script gives itself in the meta
// it exports, `export const meta = { name: 'review', ... }`, "" when its
// first scriptHead bytes name none. It is a cheap look at the text, not
// a parse of the script: a name quoted with ', " or ` on one line, after
// a key name (quoted or not) and a colon, the first after "meta".
func scriptName(script string) string {
	head := script[:min(len(script), scriptHead)]
	i := strings.Index(head, "meta")
	if i < 0 {
		return ""
	}
	rest := head[i:]
	for {
		j := strings.Index(rest, "name")
		if j < 0 {
			return ""
		}
		before := byte(' ')
		if j > 0 {
			before = rest[j-1]
		}
		rest = rest[j+len("name"):]
		if !strings.ContainsRune(" \t\n{,'\"", rune(before)) {
			continue
		}
		v := strings.TrimLeft(rest, "'\"")
		v = strings.TrimLeft(v, " \t")
		if !strings.HasPrefix(v, ":") {
			continue
		}
		v = strings.TrimLeft(v[1:], " \t")
		if v == "" || !strings.ContainsRune("'\"`", rune(v[0])) {
			return ""
		}
		end := strings.IndexByte(v[1:], v[0])
		if end < 0 || strings.ContainsAny(v[1:1+end], "\n\\") {
			return ""
		}
		return oneLine(v[1:1+end], agentTitle)
	}
}

// oneLine folds every run of whitespace and control characters in s to one
// space, trims it, and cuts it to at most max bytes on a rune boundary:
// what an agent does now (AgentRun.Last) shows on one line, and a title
// taken from a prompt or a script is no place for a line break or a
// terminal's escape either. A text of nothing but characters that draw
// nothing (invisible) is "", as an empty one is, so that what falls back to
// another name for want of one does.
func oneLine(s string, max int) string {
	var sb strings.Builder
	space, shows := false, false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == utf8.RuneError {
			space = true
			continue
		}
		if space && sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		space = false
		if sb.Len()+utf8.RuneLen(r) > max {
			break
		}
		sb.WriteRune(r)
		shows = shows || !invisible(r)
	}
	if !shows {
		return ""
	}
	return strings.TrimRight(sb.String(), " ")
}

// invisible reports whether r draws nothing of its own: a zero-width
// space or joiner, a direction mark, a variation selector, a filler.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// finishAgent ends, or not, a subagent item with the result of its call,
// and reports whether the call launched its agent in the background, and
// the id of the agent's task (an agent's agentId, a workflow's taskId),
// "" when the result names none.
//
//   - A launch (async_launched) gives the agent's id (a workflow's runId)
//     and resolved model, and the workflow's name, and leaves the item
//     running, marked Background: the agent runs on after the call, and
//     the task frames tell its end.
//   - An agent that ran to its end (completed) ends the item done with its
//     answer, its id and what it used.
//   - Any other result ends it as finishTool ends a tool: an error fails
//     it, or, during an interrupt, interrupts it.
//
// It only maps; the caller keeps the item where it belongs.
func finishAgent(it harness.Item, r toolResult, structured json.RawMessage, interrupting bool) (harness.Item, bool, string) {
	var res agentResult
	if r.IsError || len(structured) == 0 || structured[0] != '{' || json.Unmarshal(structured, &res) != nil {
		return finishTool(it, r, structured, interrupting), false, ""
	}
	switch {
	case it.Run.Kind == harness.AgentWorkflow && res.RunID != "":
		it.Run.ID = res.RunID
	case res.AgentID != "":
		it.Run.ID = res.AgentID
	}
	if res.ResolvedModel != "" {
		it.Run.Model = res.ResolvedModel
	}
	if res.WorkflowName != "" {
		it.Text = res.WorkflowName
	}
	task := res.TaskID
	if task == "" {
		task = res.AgentID
	}
	switch res.Status {
	case agentLaunched:
		it.Run.Background = true
		return it, true, task
	case agentCompleted:
		it.State = harness.ItemDone
		it.Run.Tokens = max(res.TotalTokens, 0)
		it.Run.Tools = max(res.TotalToolUseCount, 0)
		if res.TotalDurationMS > 0 {
			it.Duration = time.Duration(res.TotalDurationMS) * time.Millisecond
		}
		it.Result = contentText(res.Content)
		if it.Result == "" {
			it.Result = contentText(r.Content)
		}
		return it, false, task
	}
	return finishTool(it, r, structured, interrupting), false, task
}

// fileResult is the tool_use_result of Edit and Write. originalFile, which
// can be the whole file, is not declared, so decoding drops it.
type fileResult struct {
	Type            string  `json:"type"` // Write: create or update; Edit: none
	FilePath        string  `json:"filePath"`
	Content         string  `json:"content"`
	StructuredPatch []hunk  `json:"structuredPatch"`
	OldString       *string `json:"oldString"` // set by Edit only
}

// hunk is one hunk of a structuredPatch; Lines are unified-diff lines
// starting with " ", "-" or "+".
type hunk struct {
	OldStart int      `json:"oldStart"`
	OldLines int      `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines int      `json:"newLines"`
	Lines    []string `json:"lines"`
}

// bashResult is the tool_use_result of Bash.
type bashResult struct {
	Stdout      string `json:"stdout"`
	Stderr      string `json:"stderr"`
	Interrupted bool   `json:"interrupted"`
}

// finishTool ends a tool item with its result. interrupting is set when
// the driver has asked to interrupt the turn: claude then ends the running
// tool with an error result ("The user doesn't want to proceed ..."),
// which is an interruption, not a failure.
func finishTool(it harness.Item, r toolResult, structured json.RawMessage, interrupting bool) harness.Item {
	text := contentText(r.Content)
	// An error's tool_use_result is a plain string ("User rejected tool
	// use", "Error: MCP server ... timed out"); the structured results
	// below are objects.
	var plain string
	isString := json.Unmarshal(structured, &plain) == nil
	if text == "" {
		text = plain
	}
	it.State = harness.ItemDone
	switch it.Type {
	case harness.ItemCommand:
		var b bashResult
		if !isString && len(structured) > 0 && json.Unmarshal(structured, &b) == nil {
			it.Output = joinOutput(b.Stdout, b.Stderr)
			if b.Interrupted {
				it.State = harness.ItemInterrupted
			}
		} else {
			it.Output = text
		}
	case harness.ItemFileChange:
		var f fileResult
		if !isString && len(structured) > 0 && json.Unmarshal(structured, &f) == nil {
			it.Files = []harness.File{fileOf(f, it.Files)}
		}
	case harness.ItemMCP, harness.ItemTool, harness.ItemSubagent:
		if !r.IsError {
			it.Result = text
		}
	}
	if r.IsError {
		it.Err = text
		if it.State == harness.ItemDone {
			it.State = harness.ItemFailed
		}
	}
	if interrupting && it.State == harness.ItemFailed {
		it.State = harness.ItemInterrupted
	}
	return it
}

// joinOutput puts stderr after stdout, on a line of its own.
func joinOutput(stdout, stderr string) string {
	switch {
	case stderr == "":
		return stdout
	case stdout == "":
		return stderr
	case strings.HasSuffix(stdout, "\n"):
		return stdout + stderr
	}
	return stdout + "\n" + stderr
}

// fileOf returns the File of an Edit or Write result. A created file is
// all additions; an update is its hunks. had is what the input gave, for
// the path when the result lacks one.
func fileOf(f fileResult, had []harness.File) harness.File {
	file := harness.File{Path: f.FilePath, Op: harness.FileUpdate}
	if file.Path == "" && len(had) > 0 {
		file.Path = had[0].Path
	}
	switch {
	case f.Type == "create":
		file.Op = harness.FileAdd
		file.Diff = createDiff(f.Content)
	default:
		file.Diff = hunksDiff(f.StructuredPatch)
	}
	return file
}

// hunksDiff renders structuredPatch hunks as a unified diff without file
// headers: the item's File carries the path.
func hunksDiff(hs []hunk) string {
	var b strings.Builder
	for _, h := range hs {
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		for _, l := range h.Lines {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// createDiff renders the content of a created file as one hunk of
// additions.
func createDiff(content string) string {
	if content == "" {
		return ""
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, l := range lines {
		b.WriteByte('+')
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// question is one question of AskUserQuestion's input.
type question struct {
	Question    string `json:"question"`
	Header      string `json:"header"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// askQuestions reads the questions of AskUserQuestion's input. A question's
// id is its text: claude keys the answers by question text (P0), so the
// text names it on both sides.
func askQuestions(input json.RawMessage) ([]harness.Question, error) {
	var in struct {
		Questions []question `json:"questions"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	var qs []harness.Question
	for _, q := range in.Questions {
		hq := harness.Question{
			ID: q.Question, Header: q.Header, Text: q.Question, Multi: q.MultiSelect,
			// Claude's own question dialog always offers a free-text
			// answer besides the options.
			Other:    true,
			Blocking: true,
		}
		for _, o := range q.Options {
			hq.Options = append(hq.Options, harness.Option{Label: o.Label, Description: o.Description})
		}
		qs = append(qs, hq)
	}
	return qs, nil
}

// multiSeparator joins the labels of a multi-select answer.
//
// Provisional: P0 tested a single-select answer only (the chosen label as
// the value). Claude's own question dialog joins several chosen labels with
// ", ", and a free-text answer is sent as the text itself; both shapes are
// untested against a live claude (docs/ai-p0-results.md, "Still unknown").
const multiSeparator = ", "

// questionAnswer returns the updatedInput of an AskUserQuestion answer:
// the input as claude sent it with "answers" added, which maps each
// question's text to the chosen label, the labels of a multi-select joined,
// or the free text. A question left unanswered is left out.
func questionAnswer(input json.RawMessage, qs []harness.Question, a harness.Answer) (map[string]json.RawMessage, error) {
	known := map[string]bool{}
	for _, q := range qs {
		known[q.ID] = true
	}
	answers := map[string]string{}
	for id, labels := range a.Answers {
		if !known[id] {
			return nil, fmt.Errorf("claude: no question %q in this request", id)
		}
		if len(labels) > 0 {
			answers[id] = strings.Join(labels, multiSeparator)
		}
	}
	updated := map[string]json.RawMessage{}
	if err := json.Unmarshal(input, &updated); err != nil {
		return nil, fmt.Errorf("claude: the input of the question: %w", err)
	}
	raw, err := json.Marshal(answers)
	if err != nil {
		return nil, err
	}
	updated["answers"] = raw
	return updated, nil
}
