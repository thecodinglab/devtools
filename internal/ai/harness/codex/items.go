package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// How Codex's items map to harness items (section 4 of the plan, "Codex"):
// item/started and item/completed map one to one, with Codex's item id;
// item/*/delta notifications become Delta events of that id. A started
// item is running unless its status says otherwise; a completed one takes
// the state its status gives, done for the types that have none.
//
//   - userMessage: user, its text parts joined, its images counted and
//     the paths of its localImage parts kept (harness.BoundImagePaths);
//   - agentMessage: agent, Phase final for the phase final_answer and
//     commentary for commentary and partial_answer (none: unknown);
//   - reasoning: reasoning, the summary, or the raw content without one;
//   - commandExecution: command; fileChange: file_change; mcpToolCall:
//     mcp; dynamicToolCall: tool; collabAgentToolCall: subagent, with
//     the agent it addresses as Run and its collab tool as Tool
//     (agents.go); webSearch: web_search; plan: plan; contextCompaction:
//     compaction;
//   - exitedReviewMode: agent, Phase final, its review as the text: the
//     findings of a review (Session.Review), which end the review's turn
//     as its final message, so that the host's final_message is the
//     review;
//   - enteredReviewMode: no item, a debug notice NoticeReviewStarted with
//     what the review looks at, told once per item;
//   - any other type is a tool item named by the type, so nothing Codex
//     does is lost from the transcript.
//
// Both review items are in 0.174.0's schema, {id, review}, and were
// recorded with 0.174.0 after P0 (testdata/review.ndjson): Codex sends an
// agentMessage with the same text after exitedReviewMode, and one with the
// phase final_answer and no text that never completes before it, which
// the driver ends as done when exitedReviewMode comes (endBlank), so that
// the findings stay the turn's last final message.
//
// Two notifications make items too: turn/plan/updated is the turn's one
// plan item, "<turn id>/plan", its Steps the plan and its Text the
// explanation, replaced whole by every update; thread/compacted, which
// 0.174.0 does not send, is a compaction item only when no
// contextCompaction item stands for it (onCompacted). A compaction item has the trigger manual in the turn
// the driver's Compact runs as, none while a Compact waits for that turn,
// and auto otherwise (compactFacts), and the tokens of the context before
// it are those the last request took (thread/tokenUsage's last), 0 before
// any; Codex reports neither, so both are the driver's inference.

// itemTypes maps Codex's item types to the harness's.
var itemTypes = map[string]harness.ItemType{
	"userMessage":         harness.ItemUser,
	"agentMessage":        harness.ItemAgent,
	"reasoning":           harness.ItemReasoning,
	"commandExecution":    harness.ItemCommand,
	"fileChange":          harness.ItemFileChange,
	"mcpToolCall":         harness.ItemMCP,
	"dynamicToolCall":     harness.ItemTool,
	"collabAgentToolCall": harness.ItemSubagent,
	"webSearch":           harness.ItemWebSearch,
	"plan":                harness.ItemPlan,
	"contextCompaction":   harness.ItemCompaction,
	itemExitedReview:      harness.ItemAgent,
}

// The item types of a review.
const (
	itemEnteredReview = "enteredReviewMode"
	itemExitedReview  = "exitedReviewMode"
)

// Joins of the parts of one item's text.
const (
	partSeparator = "\n\n"
	resultJoin    = "\n"
)

// onItem emits an item/started or item/completed as an Item snapshot and
// keeps it for the turn's end. An item of a turn that has not begun begins
// it. An activity folded into its agent's spawn card (onActivity) begins
// none: the card of an agent in the background outlives its turn. mu is
// held.
func (s *Session) onItem(n itemNote, completed bool) {
	if n.Item.Type == itemSubAgentActivity && s.onActivity(n.Item, n.TurnID) {
		return
	}
	t := s.cur
	if t == nil {
		t = s.beginTurn(n.TurnID)
	}
	if n.Item.Type == itemEnteredReview {
		if t.entered != n.Item.ID || n.Item.ID == "" {
			t.entered = n.Item.ID
			s.notice(harness.NoticeDebug, NoticeReviewStarted, n.Item.Review)
		}
		return
	}
	it := mapItem(n.Item, n.TurnID, completed)
	switch {
	case it.Type == harness.ItemSubagent:
		s.onCollab(&it)
	case it.Type == harness.ItemUser:
		it.Text = t.userText(it.ID, it.Text)
	case it.Type == harness.ItemCompaction:
		if !s.compaction(t, &it) {
			return
		}
	case n.Item.Type == itemExitedReview:
		s.endBlank(t)
	case it.Type == harness.ItemAgent && it.State == harness.ItemRunning && it.Text == "" && (t.review || t.entered != ""):
		if _, seen := t.items.Get(it.ID); !seen {
			t.blank = append(t.blank, it.ID)
		}
	}
	t.items.Put(it)
	s.emitItem(it)
}

// endBlank ends, as done, the agent items of the review's turn t that
// started without text and are still running and without text when the
// review's findings come (turn.blank). The findings stand for them: left
// running, the turn's end would close them as interrupted after the
// findings, so that a review that ended well showed an interrupted
// message, and its empty text, the last final agent message of the turn,
// would be the host's final_message instead of the findings. mu is held.
func (s *Session) endBlank(t *turn) {
	for _, id := range t.blank {
		if it, ok := t.items.Get(id); ok && it.State == harness.ItemRunning && it.Text == "" {
			it.State = harness.ItemDone
			t.items.Put(it)
			s.emitItem(it)
		}
	}
	t.blank = nil
}

// planID returns the id of the plan item turn/plan/updated makes for a
// turn.
func planID(turnID string) string { return turnID + "/plan" }

// compactedID returns the id of the compaction item the nth
// thread/compacted of a turn makes when no contextCompaction item came
// before it.
func compactedID(turnID string, n int) string {
	return fmt.Sprintf("%s/compaction/%d", turnID, n)
}

// compaction fills in a contextCompaction item of the turn t: a new one
// takes the id of an item an earlier thread/compacted made for it, and
// the trigger and the tokens before (compactFacts); a later snapshot keeps
// those of the first. It reports whether the snapshot is to be emitted: an
// item/started is not, once thread/compacted has shown the compaction
// done. mu is held.
func (s *Session) compaction(t *turn, it *harness.Item) bool {
	id := it.ID
	if a, ok := t.alias[id]; ok {
		id = a
	} else if _, seen := t.items.Get(id); !seen {
		t.compactItems++
		if len(t.orphans) > 0 {
			id = t.orphans[0]
			t.orphans = t.orphans[1:]
			if t.alias == nil {
				t.alias = map[string]string{}
			}
			t.alias[it.ID] = id
		}
	}
	it.ID = id
	prev, ok := t.items.Get(id)
	if !ok {
		it.Trigger, it.Before = s.compactFacts(t)
		return true
	}
	it.Trigger, it.Before = prev.Trigger, prev.Before
	return prev.State == harness.ItemRunning || it.State != harness.ItemRunning
}

// compactFacts returns the trigger and the tokens before of a compaction
// of the turn t seen now: manual in the turn a Compact of the driver's
// runs as, none while another Compact waits for its turn (the compaction
// may be the one it asked for, run where the driver cannot tell), and auto
// otherwise. mu is held.
func (s *Session) compactFacts(t *turn) (harness.CompactTrigger, int64) {
	switch {
	case t.manual:
		return harness.CompactManual, s.ctxUsed
	case len(s.compactAsks) > 0:
		return "", s.ctxUsed
	}
	return harness.CompactAuto, s.ctxUsed
}

// onCompacted takes thread/compacted, which 0.174.0 does not send (its
// compactions bring the contextCompaction item alone); a version that sends
// it is taken to send it along with the item of the same compaction, so it
// makes an item only when the turn has had fewer such items than
// notifications: the item, done, stands for the compaction until its
// contextCompaction item comes and takes it over (compaction). One for a
// turn that has ended, which no item can join any more, is dropped. mu is
// held.
func (s *Session) onCompacted(n compactedNote) {
	t := s.turnFor(n.TurnID)
	if t == nil {
		return
	}
	t.compactNotes++
	if t.compactNotes <= t.compactItems {
		return
	}
	it := harness.Item{ID: compactedID(t.id, t.compactNotes), Turn: t.id, Type: harness.ItemCompaction, State: harness.ItemDone}
	it.Trigger, it.Before = s.compactFacts(t)
	t.orphans = append(t.orphans, it.ID)
	t.items.Put(it)
	s.emitItem(it)
}

// onPlan makes the turn's plan item from turn/plan/updated, which carries
// the whole plan each time: the item runs until the turn ends (endTurn).
// An update of a turn that has ended is dropped. mu is held.
func (s *Session) onPlan(n planUpdatedNote) {
	t := s.turnFor(n.TurnID)
	if t == nil {
		return
	}
	it := harness.Item{ID: planID(t.id), Turn: t.id, Type: harness.ItemPlan, State: harness.ItemRunning}
	if n.Explanation != nil {
		it.Text = *n.Explanation
	}
	it.Steps = make([]harness.Step, 0, len(n.Plan))
	for _, p := range n.Plan {
		it.Steps = append(it.Steps, harness.Step{Text: p.Step, Status: stepStatus(p.Status)})
	}
	t.items.Put(it)
	s.emitItem(it)
}

// stepStatus maps the status of a plan step; one the schema does not
// list is pending.
func stepStatus(s string) harness.StepStatus {
	switch s {
	case "inProgress":
		return harness.StepInProgress
	case "completed":
		return harness.StepCompleted
	}
	return harness.StepPending
}

// turnFor returns the turn a notification of turnID belongs to: the
// running one, or one it begins while none runs, as an item does; nil
// when another turn runs, or for the turn that ended last, whose
// notifications came late. mu is held.
func (s *Session) turnFor(turnID string) *turn {
	if t := s.cur; t != nil {
		if t.is(turnID) {
			return t
		}
		return nil
	}
	if turnID == "" || turnID == s.lastDiff.Turn {
		return nil
	}
	return s.beginTurn(turnID)
}

// mapItem returns the harness item of a Codex item.
func mapItem(c threadItem, turnID string, completed bool) harness.Item {
	it := harness.Item{ID: c.ID, Turn: turnID, Type: itemTypes[c.Type], State: itemState(c.Status, completed)}
	if it.Type == "" {
		it.Type, it.Tool = harness.ItemTool, c.Type
	}
	if c.DurationMs != nil {
		it.Duration = time.Duration(*c.DurationMs) * time.Millisecond
	}
	switch c.Type {
	case "userMessage":
		var parts []userInputItem
		json.Unmarshal(c.Content, &parts) // a content of another form shows no text
		var texts, paths []string
		for _, p := range parts {
			switch p.Type {
			case inputText:
				texts = append(texts, p.Text)
			case "image":
				it.Images++
			case inputLocalImage:
				it.Images++
				paths = append(paths, p.Path)
			}
		}
		it.Text = strings.Join(texts, partSeparator)
		it.ImagePaths = harness.BoundImagePaths(paths)
	case "agentMessage":
		it.Text = c.Text
		if c.Phase != nil {
			switch *c.Phase {
			case "final_answer":
				it.Phase = harness.PhaseFinal
			case "commentary", "partial_answer":
				it.Phase = harness.PhaseCommentary
			}
		}
	case itemExitedReview:
		it.Text, it.Phase = c.Review, harness.PhaseFinal
	case "plan":
		it.Text = c.Text
	case "reasoning":
		it.Text = strings.Join(c.Summary, partSeparator)
		if it.Text == "" {
			var content []string
			json.Unmarshal(c.Content, &content)
			it.Text = strings.Join(content, partSeparator)
		}
	case "commandExecution":
		it.Command, it.Cwd, it.ExitCode = c.Command, c.Cwd, c.ExitCode
		if c.Output != nil {
			it.Output = *c.Output
		}
	case "fileChange":
		for _, ch := range c.Changes {
			it.Files = append(it.Files, fileOf(ch))
		}
	case "mcpToolCall":
		it.Server, it.Tool, it.Input = c.Server, c.Tool, compactJSON(c.Arguments)
		if c.Result != nil {
			var texts []string
			for _, b := range c.Result.Content {
				if b.Type == "text" {
					texts = append(texts, b.Text)
				}
			}
			it.Result = strings.Join(texts, resultJoin)
		}
		if c.CallError != nil {
			it.Err = c.CallError.Message
		}
	case "dynamicToolCall":
		it.Tool, it.Input = c.Tool, compactJSON(c.Arguments)
		var texts []string
		for _, o := range c.ContentItems {
			if o.Type == "inputText" {
				texts = append(texts, o.Text)
			}
		}
		it.Result = strings.Join(texts, resultJoin)
	case "collabAgentToolCall":
		// Agent is the child's name, which only the session knows
		// (Session.onCollab); the tool stays visible as Tool.
		it.Tool, it.Run = c.Tool, collabRun(c)
		if c.Prompt != nil {
			it.Text = *c.Prompt
		}
		collabResult(&it, c)
	case itemSubAgentActivity:
		// The start of an agent is its spawn card: codex's multi-agent
		// tools of 0.178.0 spawn without a collab item (spawn_agent is a
		// function call of the model's, of which the thread keeps only
		// this activity), so that the activity is all that names the
		// child. Its task is the name the spawn gave it, the last segment
		// of its path; the spawn's message is not told.
		if c.Kind == activityStarted && c.AgentThreadID != "" {
			it.Type, it.Tool = harness.ItemSubagent, collabSpawn
			it.Run = harness.AgentRun{Kind: harness.AgentThread, ID: c.AgentThreadID, Model: deref(c.Model)}
			if p := strings.TrimRight(c.AgentPath, "/"); p != "" {
				it.Text = p[strings.LastIndex(p, "/")+1:]
			}
		}
	case "webSearch":
		it.Query = c.Query
	case "imageView":
		it.Input = c.Path
	}
	return it
}

// itemState is the state of an item: from its status when it has one,
// otherwise running until item/completed and done after.
func itemState(status string, completed bool) harness.ItemState {
	switch status {
	case "completed":
		return harness.ItemDone
	case "failed":
		return harness.ItemFailed
	case "declined":
		return harness.ItemDeclined
	case "interrupted":
		return harness.ItemInterrupted
	}
	if completed {
		return harness.ItemDone
	}
	return harness.ItemRunning
}

// fileOf is the File of one change. Codex gives an added file's content
// and a deleted file's old content rather than a diff; both are turned
// into a unified diff of additions or removals, so that every File holds
// a diff (harness.File).
func fileOf(ch change) harness.File {
	f := harness.File{Path: ch.Path, Diff: ch.Diff}
	switch ch.Kind.Type {
	case "add":
		f.Op, f.Diff = harness.FileAdd, wholeDiff(ch.Diff, '+')
	case "delete":
		f.Op, f.Diff = harness.FileDelete, wholeDiff(ch.Diff, '-')
	default:
		f.Op = harness.FileUpdate
		if ch.Kind.MovePath != nil {
			f.MovePath = *ch.Kind.MovePath
		}
	}
	return f
}

// wholeDiff is the unified diff hunk that adds (sign '+') or removes
// (sign '-') the whole of content.
func wholeDiff(content string, sign byte) string {
	if content == "" {
		return ""
	}
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var b strings.Builder
	if sign == '+' {
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
	} else {
		fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", len(lines))
	}
	for _, l := range lines {
		b.WriteByte(sign)
		b.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			b.WriteString("\n\\ No newline at end of file\n")
		}
	}
	return b.String()
}

// compactJSON returns raw without insignificant space, "" for nothing or
// null.
func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return string(raw)
	}
	return buf.String()
}

// openRequest is a request of Codex's that waits for Answer, and then for
// serverRequest/resolved.
type openRequest struct {
	kind      harness.RequestKind
	method    string
	rawID     json.RawMessage // the id as Codex sent it, for the answer
	thread    string          // the thread it comes from, "" when unknown: the session's own or a child's
	turn      string          // the turn of that thread it belongs to, "" when unknown
	questions []harness.Question
	decisions []string                   // as the Request shows them
	raw       map[string]json.RawMessage // an approval's decision as Codex spelt it, by the name shown
	asked     json.RawMessage            // the permissions a permissions approval asks for
	answered  bool
	serial    uint64 // harness.Request.Serial
}

// The decisions of the approvals that do not list their own, from the
// schema of 0.174.0, and of an elicitation (MCP).
var (
	commandDecisions     = []string{"accept", "acceptForSession", "decline", "cancel"}
	fileDecisions        = []string{"accept", "acceptForSession", "decline", "cancel"}
	legacyDecisions      = []string{"approved", "approved_for_session", "abort"}
	permissionDecisions  = []string{"accept", "decline"}
	elicitationDecisions = []string{"accept", "decline", "cancel"}
)

// onServerRequest turns a request of Codex's into a Request event, or
// refuses one the driver does not serve so that Codex does not wait for
// it. mu is held.
//
//   - item/tool/requestUserInput is a question. It arrives only with the
//     feature default_mode_request_user_input (or in plan mode, which the
//     driver does not use). A non-blocking one (isBlocking false) is shown
//     the same way; the turn goes on meanwhile.
//   - every approval is one that arrived despite approvalPolicy never: it
//     is shown with exactly the decisions Codex offers (its
//     availableDecisions, or those its schema allows), never answered by
//     the driver, and counted.
//   - mcpServer/elicitation/request, from an MCP server, is shown with the
//     actions of an MCP elicitation (provisional: none arrived in P0).
//
// A request of a child thread is shown the same way, since Codex waits for
// its answer, and is answered on the same connection; it keeps its
// thread, so that only the end of its own thread's turn closes it
// (closeRequests, Session.onChildTurn).
func (s *Session) onServerRequest(m rpcMessage, line []byte) {
	id := requestKey(m.ID)
	decode := func(v any) bool {
		if err := json.Unmarshal(m.Params, v); err != nil {
			s.refuse(m.ID, "devtools ai could not read the request")
			s.badFrame(line, err)
			return false
		}
		return true
	}
	req := &openRequest{method: m.Method, rawID: append(json.RawMessage(nil), m.ID...), thread: requestThread(m.Method, m.Params)}
	ev := harness.Request{ID: id}
	switch m.Method {
	case requestUserInput:
		var p userInputParams
		if !decode(&p) {
			return
		}
		req.kind, req.turn = harness.RequestQuestion, p.TurnID
		for _, q := range p.Questions {
			hq := harness.Question{
				ID: q.ID, Header: q.Header, Text: q.Question,
				Other: q.IsOther, Secret: q.IsSecret, Blocking: p.IsBlocking,
			}
			for _, o := range q.Options {
				hq.Options = append(hq.Options, harness.Option{Label: o.Label, Description: o.Description})
			}
			req.questions = append(req.questions, hq)
		}
		ev.Item, ev.Questions = p.ItemID, req.questions
	case requestCommandApproval:
		var p commandApprovalParams
		if !decode(&p) {
			return
		}
		req.turn, ev.Item = p.TurnID, p.ItemID
		ev.Title, ev.Text = deref(p.Command), deref(p.Reason)
		if p.Decisions != nil {
			req.raw = map[string]json.RawMessage{}
			for _, d := range p.Decisions {
				name := decisionName(d)
				if name == "" {
					continue
				}
				// Two decisions shown alike would send the same answer.
				for n, base := 2, name; req.raw[name] != nil; n++ {
					name = fmt.Sprintf("%s #%d", base, n)
				}
				req.decisions = append(req.decisions, name)
				req.raw[name] = d
			}
		} else {
			req.decisions = commandDecisions
		}
	case requestFileApproval:
		var p fileApprovalParams
		if !decode(&p) {
			return
		}
		req.turn, ev.Item, ev.Text, req.decisions = p.TurnID, p.ItemID, deref(p.Reason), fileDecisions
	case requestPermissions:
		var p permissionsApprovalParams
		if !decode(&p) {
			return
		}
		req.turn, ev.Item, ev.Text, req.decisions = p.TurnID, p.ItemID, deref(p.Reason), permissionDecisions
		req.asked = p.Permissions
		ev.Title = compactJSON(p.Permissions)
	case requestApplyPatch:
		var p applyPatchParams
		if !decode(&p) {
			return
		}
		ev.Item, ev.Text, req.decisions = p.CallID, deref(p.Reason), legacyDecisions
	case requestExecCommand:
		var p execCommandParams
		if !decode(&p) {
			return
		}
		ev.Item, ev.Title, ev.Text, req.decisions = p.CallID, strings.Join(p.Command, " "), deref(p.Reason), legacyDecisions
	case requestElicitation:
		var p elicitationParams
		if !decode(&p) {
			return
		}
		req.kind, req.turn, req.decisions = harness.RequestElicitation, deref(p.TurnID), elicitationDecisions
		ev.Title, ev.Text = p.ServerName, p.Message
		if p.URL != "" {
			ev.Text = strings.TrimSpace(p.Message + "\n" + p.URL)
		}
		ev.Schema = compactJSON(p.Schema)
	default:
		s.refuse(m.ID, "devtools ai does not serve "+m.Method)
		s.frames.Unknown(m.Method, line)
		return
	}
	if req.kind == "" {
		req.kind = harness.RequestApproval
		s.approvals++
	}
	ev.Kind, ev.Decisions = req.kind, req.decisions
	s.serial++
	req.serial, ev.Serial = s.serial, s.serial
	s.requests[id] = req
	s.frames.Known(m.Method)
	s.emit(harness.Event{Request: &ev})
}

// decisionName is the name a decision is shown by: a plain decision is its
// string; one with a payload is the single key of its object, such as
// acceptWithExecpolicyAmendment. A network policy amendment adds its
// action and host, "applyNetworkPolicyAmendment (deny example.com)": Codex
// can offer an allow and a deny for one host, and the user must see which
// is which. The caller keeps the names of one request distinct.
func decisionName(d json.RawMessage) string {
	var s string
	if json.Unmarshal(d, &s) == nil {
		return s
	}
	var o map[string]json.RawMessage
	if json.Unmarshal(d, &o) != nil || len(o) != 1 {
		return ""
	}
	for k, v := range o {
		if k == decisionNetworkAmendment {
			var p struct {
				Amendment struct {
					Action string `json:"action"`
					Host   string `json:"host"`
				} `json:"network_policy_amendment"`
			}
			if json.Unmarshal(v, &p) == nil && p.Amendment.Action != "" {
				return fmt.Sprintf("%s (%s %s)", k, p.Amendment.Action, p.Amendment.Host)
			}
		}
		return k
	}
	return ""
}

// decisionNetworkAmendment is the decision that applies a persistent
// network policy rule, allow or deny, for one host.
const decisionNetworkAmendment = "applyNetworkPolicyAmendment"

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// refuse answers a request of Codex's with an error. mu is held.
func (s *Session) refuse(id json.RawMessage, msg string) {
	if line, err := errorLine(id, codeMethodNotFound, msg); err == nil {
		s.enqueue(line)
	}
}

// closeRequests resolves the requests of a turn of the session's own
// thread that has ended: an answer after the end of its turn has nowhere
// to go. A request Codex resolves itself is gone by then
// (serverRequest/resolved comes before turn/completed). A child thread's
// request stays open, whatever its turn id: its own thread's turn goes on.
// mu is held.
func (s *Session) closeRequests(t *turn) {
	s.resolveWhere(func(r *openRequest) bool { return !s.foreign(r.thread) && t.is(r.turn) })
}

// answer returns the result that answers the request:
//
//   - a question: {answers: {<question id>: {answers: [<label or free
//     text>]}}}, by the ids of its questions (verified in P0); an Answer
//     without answers sends an empty map, which declines;
//   - an approval: {decision: <one of its decisions, as Codex spelt it>},
//     or for a permissions approval {permissions, scope: "turn"} with the
//     permissions it asked for when accepted and none when declined;
//   - an elicitation: {action, content}, the content only on accept.
func (r *openRequest) answer(a harness.Answer) (any, error) {
	switch r.kind {
	case harness.RequestQuestion:
		out := userInputResponse{Answers: map[string]inputAnswer{}}
		for qid, answers := range a.Answers {
			if !slices.ContainsFunc(r.questions, func(q harness.Question) bool { return q.ID == qid }) {
				return nil, fmt.Errorf("codex: the request asks no question %q", qid)
			}
			if answers == nil {
				answers = []string{}
			}
			out.Answers[qid] = inputAnswer{Answers: answers}
		}
		return out, nil
	case harness.RequestElicitation:
		if !slices.Contains(r.decisions, a.Decision) {
			break
		}
		out := elicitationResponse{Action: a.Decision}
		if a.Decision == "accept" && len(a.Content) > 0 {
			out.Content = a.Content
		}
		return out, nil
	case harness.RequestApproval:
		if !slices.Contains(r.decisions, a.Decision) {
			break
		}
		if r.method == requestPermissions {
			granted := json.RawMessage("{}")
			if a.Decision == "accept" && len(r.asked) > 0 {
				granted = r.asked
			}
			return permissionsResponse{Permissions: granted, Scope: "turn"}, nil
		}
		raw, ok := r.raw[a.Decision]
		if !ok {
			var err error
			if raw, err = json.Marshal(a.Decision); err != nil {
				return nil, err
			}
		}
		return decisionResponse{Decision: raw}, nil
	default:
		return nil, errors.New("codex: a request of no known kind")
	}
	return nil, fmt.Errorf("codex: %q is not one of the decisions %q", a.Decision, r.decisions)
}
