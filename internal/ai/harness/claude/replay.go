package claude

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"devtools/internal/ai/harness"
)

// The replay of an agent's transcript as claude keeps it on disk: the
// file of a subagent (subagents/agent-<id>.jsonl) or of a workflow's agent
// (subagents/workflows/<runId>/agent-<id>.jsonl), whose records are those
// of a session's own transcript, line for line, as 2.1.336 writes them:
// user and assistant records, isSidechain set, one content block per
// assistant record, the blocks of one message under one message id, and
// the structured result of a tool as toolUseResult, in camelCase where
// the stream says tool_use_result. Between them come records that are no
// part of a transcript (api-request, api-request-blob, api-request-shape,
// attachment, system), some of them megabytes long, which the replay
// skips by their type alone (peekType), without decoding them.
//
// The replay maps the records to the items a live conversation would have
// had, with the helpers the live path uses (toolItem, fillInput,
// finishTool, finishAgent, planCall) and none of the Session's state: it
// is pure, and owes nothing to the turn the session runs.
//
//   - A user record with text is a user item whose id is the record's
//     uuid, and starts a turn of that id. The first record of a file, the
//     one without a parentUuid, is the agent's prompt, even when claude
//     marks it isMeta (half the files of 2.1.336 do); any other record
//     claude made itself (isMeta, a compaction's summary, the "[Request
//     interrupted by user]" after an interrupt) is none.
//   - The text blocks of one message are one agent item, its id the
//     message id; its thinking blocks one reasoning item,
//     "<message id>/thinking". Records are whole, so both are done as
//     they come; an agent item is commentary unless its message stopped
//     for another reason than a tool call (its stop_reason, which every
//     record of the message carries), as live, and the last one is the
//     final answer once the agent has finished.
//   - A tool_use is the item a live call gives, a subagent item for a
//     nested Agent call among them, which its result names (Run.ID) so
//     that a view can open it too: a nested agent's file lies in the
//     same subagents directory. The plan tools make the turn's plan item.
//   - A tool_result ends its item, as live, with the record's
//     toolUseResult when it is the record's only tool_result.
//
// A line that does not decode, as the last line is while claude still
// writes it, is skipped. Once the agent has finished, an item still
// running is interrupted, as the end of a turn leaves it, but for a
// nested agent launched in the background, which may run on.

// diskRecord is the part of a transcript record the replay reads.
type diskRecord struct {
	Type             string  `json:"type"`
	UUID             string  `json:"uuid"`
	ParentUUID       *string `json:"parentUuid"`
	IsMeta           bool    `json:"isMeta"`
	IsCompactSummary bool    `json:"isCompactSummary"`
	IsAPIError       bool    `json:"isApiErrorMessage"`
	Message          struct {
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		Content    json.RawMessage `json:"content"`
		StopReason *string         `json:"stop_reason"`
	} `json:"message"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
}

// interruptedText starts the text of the user record claude writes after
// an interrupt.
const interruptedText = "[Request interrupted by user"

// replay holds what the replay of one transcript has made so far.
type replay struct {
	items   []harness.Item
	at      map[string]int // the index of each item in items, by id
	omitted int            // the items let go from the front of items
	turn    string         // the id of the turn records join now
	msgs    map[string]*message
	// plan is the agent's checklist as the plan calls that succeeded left
	// it, and planCalls the calls that have not ended, as Session.plan and
	// turn.planCalls are for the session.
	plan      []planEntry
	planCalls []*planCall
	// output is the id of the agent's last call when it was a call of
	// StructuredOutput, "" once anything followed it (returned).
	output string
}

// outputTool is the tool an agent asked for a structured answer ends with:
// a workflow's agents, and others, return their answer as its input, and
// claude marks their meta finished only for some of them (2.1.336).
const outputTool = "StructuredOutput"

// returned reports whether the agent has given its structured answer: its
// last call, of outputTool, has ended done. Claude writes nothing after it
// for an agent that has ended so.
func (r *replay) returned() bool {
	it, ok := r.get(r.output)
	return r.output != "" && ok && it.State == harness.ItemDone
}

func newReplay() *replay {
	return &replay{at: map[string]int{}, msgs: map[string]*message{}}
}

// replayKeep bounds the items the replay holds while it reads: once it
// holds twice harness.MaxAgentItems, the oldest beyond the bound are let
// go, so that a long file never holds more than that in memory.
const replayKeep = 2 * harness.MaxAgentItems

// line takes one line of the file.
func (r *replay) line(b []byte) {
	typ, ok := peekType(b)
	if !ok || typ != "user" && typ != "assistant" {
		return
	}
	var rec diskRecord
	if json.Unmarshal(b, &rec) != nil {
		return
	}
	if r.turn == "" {
		r.turn = rec.UUID
	}
	switch rec.Type {
	case "user":
		r.user(rec)
	case "assistant":
		r.assistant(rec)
	}
	if len(r.items) > replayKeep {
		r.trim(harness.MaxAgentItems)
	}
}

// put records an item, new or a later snapshot of one it holds.
func (r *replay) put(it harness.Item) {
	if i, ok := r.at[it.ID]; ok {
		r.items[i] = it
		return
	}
	r.at[it.ID] = len(r.items)
	r.items = append(r.items, it)
}

func (r *replay) get(id string) (harness.Item, bool) {
	i, ok := r.at[id]
	if !ok {
		return harness.Item{}, false
	}
	return r.items[i], true
}

// trim lets go of the oldest items beyond keep, and of what it holds for
// them.
func (r *replay) trim(keep int) {
	drop := len(r.items) - keep
	if drop <= 0 {
		return
	}
	r.omitted += drop
	r.items = slices.Clone(r.items[drop:])
	clear(r.at)
	for i, it := range r.items {
		r.at[it.ID] = i
	}
	for id := range r.msgs {
		if _, ok := r.at[id]; !ok {
			if _, ok := r.at[reasoningID(id)]; !ok {
				delete(r.msgs, id)
			}
		}
	}
}

// user takes a user record: the results of tool calls, or a message.
func (r *replay) user(rec diskRecord) {
	prompt := rec.ParentUUID == nil
	if rec.IsMeta && !prompt || rec.IsCompactSummary {
		return
	}
	if rs := toolResults(rec.Message.Content); len(rs) > 0 {
		for _, res := range rs {
			var structured json.RawMessage
			if len(rs) == 1 {
				structured = rec.ToolUseResult
			}
			r.result(res, structured)
		}
		return
	}
	text, images := userContent(rec.Message.Content)
	if text == "" && images == 0 || strings.HasPrefix(text, interruptedText) || rec.UUID == "" {
		return
	}
	r.turn, r.output = rec.UUID, ""
	r.put(harness.Item{ID: rec.UUID, Turn: r.turn, Type: harness.ItemUser, State: harness.ItemDone, Text: text, Images: images})
}

// userContent returns the text of a user message's content, a string or
// text blocks joined, and the number of its images.
func userContent(content json.RawMessage) (string, int) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, 0
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return "", 0
	}
	var texts []string
	images := 0
	for _, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			images++
		}
	}
	return strings.Join(texts, "\n"), images
}

// assistant takes an assistant record: one block of a message, mostly.
func (r *replay) assistant(rec diskRecord) {
	id := rec.Message.ID
	if id == "" {
		id = rec.UUID
	}
	if id == "" {
		return
	}
	var blocks []contentBlock
	if json.Unmarshal(rec.Message.Content, &blocks) != nil {
		return
	}
	m := r.msgs[id]
	if m == nil {
		m = &message{id: id}
		r.msgs[id] = m
	}
	for _, b := range blocks {
		r.output = ""
		switch b.Type {
		case "text":
			m.texts = append(m.texts, b.Text)
			r.textItem(m, harness.ItemAgent, id, strings.Join(m.texts, textSeparator))
		case "thinking":
			m.thinking = append(m.thinking, b.Thinking)
			r.textItem(m, harness.ItemReasoning, reasoningID(id), strings.Join(m.thinking, textSeparator))
		case "redacted_thinking":
			r.textItem(m, harness.ItemReasoning, reasoningID(id), strings.Join(m.thinking, textSeparator))
		case "tool_use":
			r.toolUse(b)
			if b.Name == outputTool {
				r.output = b.ID
			}
		}
	}
	it, ok := r.get(id)
	if !m.agent || !ok {
		return
	}
	if stop := rec.Message.StopReason; stop != nil && *stop != "tool_use" {
		it.Phase = harness.PhaseFinal
	}
	if rec.IsAPIError && rec.Message.Model == syntheticModel {
		it.State = harness.ItemFailed
	}
	r.put(it)
}

// textItem sets the whole text of a message's agent or reasoning item,
// done, made the first time.
func (r *replay) textItem(m *message, typ harness.ItemType, id, text string) {
	it, ok := r.get(id)
	if !ok {
		it = harness.Item{ID: id, Turn: r.turn, Type: typ, State: harness.ItemDone}
		if typ == harness.ItemAgent {
			it.Phase = harness.PhaseCommentary
			m.agent = true
		} else {
			m.reasoning = true
		}
	}
	it.Text = text
	r.put(it)
}

// toolUse takes a tool_use block, whose input is whole on disk.
func (r *replay) toolUse(b contentBlock) {
	if b.ID == "" {
		return
	}
	if planTool(b.Name) {
		if slices.ContainsFunc(r.planCalls, func(c *planCall) bool { return c.id == b.ID }) {
			return
		}
		c := &planCall{id: b.ID, tool: b.Name}
		c.read(b.Input)
		r.planCalls = append(r.planCalls, c)
		r.showPlan(c.tool == todoWrite && c.whole, false, "")
		return
	}
	if _, ok := r.get(b.ID); ok {
		return
	}
	it := toolItem(r.turn, b)
	fillInput(&it, b.Name, b.Input)
	r.put(it)
}

// result takes a tool_result: it ends the item of its call.
func (r *replay) result(res toolResult, structured json.RawMessage) {
	if i := slices.IndexFunc(r.planCalls, func(c *planCall) bool { return c.id == res.ToolUseID }); i >= 0 {
		c := r.planCalls[i]
		r.planCalls = slices.Delete(r.planCalls, i, i+1)
		ok, task := c.succeeded(res, structured)
		if ok && c.whole {
			r.plan = c.apply(r.plan, task)
		}
		errText := ""
		if !ok && res.IsError {
			errText = contentText(res.Content)
		}
		r.showPlan(ok && c.whole, true, errText)
		return
	}
	it, ok := r.get(res.ToolUseID)
	if !ok || it.State != harness.ItemRunning {
		return
	}
	if it.Type == harness.ItemSubagent {
		it, _, _ = finishAgent(it, res, structured, false)
	} else {
		it = finishTool(it, res, structured, false)
	}
	r.put(it)
}

// showPlan updates the plan item of the turn: the list with what the
// calls still running would make of it, running while one runs and done
// once none does. show is set when a call has shown a list, which makes
// the item should the turn have none; ended when a call has just ended,
// failed with errText should it have changed nothing of a list that never
// was. A task call on a list the agent never had shows nothing, as live.
func (r *replay) showPlan(show, ended bool, errText string) {
	list := r.plan
	for _, c := range r.planCalls {
		list = c.apply(list, "")
	}
	steps := planSteps(list)
	id := planID(r.turn)
	it, had := r.get(id)
	if !had {
		if len(steps) == 0 && !show {
			return
		}
		it = harness.Item{ID: id, Turn: r.turn, Type: harness.ItemPlan}
	}
	it.Steps = steps
	switch {
	case len(r.planCalls) > 0:
		it.State = harness.ItemRunning
	case ended && errText != "" && len(steps) == 0:
		it.State, it.Err = harness.ItemFailed, errText
	default:
		it.State = harness.ItemDone
	}
	r.put(it)
}

// done returns the items of the replay, at most harness.MaxAgentItems,
// the newest, and how many before them it let go. finished tells that the
// agent has ended: its final answer is its structured answer when it
// returned one (returned), its call made the agent item of the answer
// (answerItem), else its last agent item; and an item still running is
// interrupted, but for a nested agent in the background.
func (r *replay) done(finished bool) ([]harness.Item, int) {
	if finished {
		last := -1
		for i, it := range r.items {
			if it.Type == harness.ItemAgent {
				last = i
			}
			if it.State == harness.ItemRunning && !(it.Type == harness.ItemSubagent && it.Run.Background) {
				r.items[i].State = harness.ItemInterrupted
			}
		}
		switch {
		case r.returned():
			i := r.at[r.output]
			r.items[i] = answerItem(r.items[i])
		case last >= 0 && r.items[last].State == harness.ItemDone:
			r.items[last].Phase = harness.PhaseFinal
		}
	}
	r.trim(harness.MaxAgentItems)
	return r.items, r.omitted
}

// answerItem is the agent item of the final answer an agent gave as the
// input of its call of outputTool, it: the item keeps the call's id and
// turn, and its text is the answer's JSON, indented, in a fenced block,
// so that a view shows it as the agent's last message rather than as a
// step of the agent's work.
func answerItem(it harness.Item) harness.Item {
	// fillInput leaves the input of an empty answer, {}, unset.
	text := cmp.Or(it.Input, "{}")
	var buf bytes.Buffer
	if json.Indent(&buf, []byte(text), "", "  ") == nil {
		text = buf.String()
	}
	return harness.Item{
		ID: it.ID, Turn: it.Turn, Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal,
		Text: "```json\n" + text + "\n```",
	}
}
