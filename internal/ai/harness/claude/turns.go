package claude

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// turn is the running turn: the items it made so far, by the messages and
// the stream blocks they came from.
type turn struct {
	id  string // the uuid of the message that started it
	ref string // the same uuid, or "" for a turn no message of the driver's started

	items        harness.Items
	msgs         map[string]*message
	blocks       map[int]string // the stream's content blocks by index: "text", "thinking" or a tool_use id
	streamMsg    string         // the id of the message being streamed
	interrupting bool           // the driver has sent interrupt during this turn
}

// message is one assistant message of the turn.
type message struct {
	id          string
	texts       []string // its text blocks, from the assistant frames
	thinking    []string // its thinking blocks, mostly empty
	agent       bool     // its agent item exists
	reasoning   bool     // its reasoning item exists
	streamTexts int      // the text blocks the stream has started
}

func (t *turn) msg(id string) *message {
	m := t.msgs[id]
	if m == nil {
		m = &message{id: id}
		t.msgs[id] = m
	}
	return m
}

// startTurn starts a turn and emits its start. mu is held.
func (s *Session) startTurn(id, ref string) *turn {
	s.cur = &turn{id: id, ref: ref, msgs: map[string]*message{}, blocks: map[int]string{}}
	s.emit(harness.Event{Turn: &harness.Turn{ID: id, Ref: harness.TurnRef(ref), Phase: harness.TurnStarted}})
	return s.cur
}

// running returns the running turn. Content that arrives while none runs,
// which no recording shows, gets a turn of its own without a ref, so that
// no item is left outside a turn. mu is held.
func (s *Session) running() *turn {
	if s.cur == nil {
		return s.startTurn(s.ids(), "")
	}
	return s.cur
}

// handle handles one line of stdout. Frames the driver does not know, or
// knows and leaves alone (system/status, hooks, tasks, thinking_tokens),
// are counted and, under DEVTOOLS_AI_DEBUG, kept; a line that is not the
// JSON it should be is shown as a notice. Neither ends the session.
func (s *Session) handle(line []byte) {
	if len(line) == 0 {
		return
	}
	var h head
	if err := json.Unmarshal(line, &h); err != nil || h.Type == "" {
		s.badFrame(line, err)
		return
	}
	// The frames of a subagent (Task) carry the tool_use id of the Task
	// call; subagent items come with a later phase, so they are counted
	// and left alone. tool_progress uses the field for its own purpose.
	if h.ParentToolUseID != nil && *h.ParentToolUseID != "" && h.Type != "tool_progress" {
		s.frames.Known(h.kind() + " (subagent)")
		return
	}
	known, err := s.dispatch(h, line)
	switch {
	case err != nil:
		s.badFrame(line, err)
	case known:
		s.frames.Known(h.kind())
	default:
		s.frames.Unknown(h.kind(), line)
	}
}

// badFrame reports a line that is not the frame it claims to be.
func (s *Session) badFrame(line []byte, err error) {
	s.frames.Unknown("bad", line)
	text := string(line)
	if err != nil {
		text = err.Error() + ": " + text
	}
	s.notice(harness.NoticeWarn, harness.NoticeBadFrame, text)
}

// dispatch decodes a frame by its type and handles it under mu. It reports
// whether the driver knows the frame, and the error of a frame that does
// not decode.
func (s *Session) dispatch(h head, line []byte) (bool, error) {
	decode := func(v any) error { return json.Unmarshal(line, v) }
	s.mu.Lock()
	defer s.mu.Unlock()
	switch h.Type {
	case "system":
		if h.Subtype != "init" {
			return false, nil
		}
		var f systemInit
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onInit(f)
	case "stream_event":
		var f streamFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onStream(f)
	case "assistant":
		var f assistantFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onAssistant(f)
	case "user":
		var f userFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onUser(f)
	case "result":
		var f resultFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onResult(f)
	case "command_lifecycle":
		var f lifecycleFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onLifecycle(f)
	case "tool_progress":
		var f progressFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onProgress(f)
	case "control_request":
		var f controlRequestFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		return s.onControlRequest(f), nil
	case "control_response":
		var f controlResponseFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		s.onControlResponse(f.Response)
	case "control_cancel_request":
		var f cancelFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		if _, ok := s.requests[f.RequestID]; ok {
			delete(s.requests, f.RequestID)
			s.emit(harness.Event{Resolved: &harness.Resolved{ID: f.RequestID}})
		}
	default:
		return false, nil
	}
	return true, nil
}

// onInit takes the session id, the model and the cwd from system/init,
// which starts every turn, and emits a Session event when they changed.
func (s *Session) onInit(f systemInit) {
	info := s.info
	if f.SessionID != "" {
		info.ID = f.SessionID
	}
	if f.Model != "" {
		info.Model = f.Model
	}
	if f.Cwd != "" {
		info.Cwd = f.Cwd
	}
	if info.ID != s.info.ID || info.Model != s.info.Model || info.Cwd != s.info.Cwd {
		s.info = info
		s.emit(harness.Event{Session: &info})
	}
}

// onControlResponse hands an answer to the request waiting for it. The
// answer to initialize fills the session's info first: the version, the
// pid and the commands.
func (s *Session) onControlResponse(r controlResponse) {
	if r.RequestID == s.initID {
		s.onInitialize(r)
	}
	if ch := s.waiters[r.RequestID]; ch != nil {
		delete(s.waiters, r.RequestID)
		ch <- r
	}
}

func (s *Session) onInitialize(r controlResponse) {
	if r.Subtype != "success" {
		return // control returns claude's error
	}
	init, err := parseInitialize(r)
	if err != nil {
		s.versionErr = err
		return
	}
	_, provisional, err := harness.CheckVersion(harness.Claude, init.Version, MinVersion, TestedVersion)
	if err != nil {
		s.versionErr = err
		return
	}
	s.info.Version = init.Version
	if init.Pid != 0 {
		s.info.Pid = init.Pid
	}
	s.info.Commands = init.commands()
	info := s.info
	s.emit(harness.Event{Session: &info})
	if provisional {
		s.notice(harness.NoticeInfo, harness.NoticeProvisional, init.Version)
	}
}

// onStream follows the stream of the running message: it creates the
// items of its blocks as they start and passes their text on as deltas.
func (s *Session) onStream(f streamFrame) {
	t := s.running()
	ev := f.Event
	msgID := f.APIMessageID
	switch ev.Type {
	case "message_start":
		if ev.Message != nil {
			if ev.Message.ID != "" {
				msgID = ev.Message.ID
			}
			if ev.Message.Usage != nil {
				s.ctxUsed = ev.Message.Usage.context()
			}
		}
		t.streamMsg = msgID
		clear(t.blocks)
	case "content_block_start":
		if msgID == "" {
			msgID = t.streamMsg
		}
		b := ev.ContentBlock
		if b == nil || msgID == "" {
			return
		}
		m := t.msg(msgID)
		switch b.Type {
		case "text":
			s.ensureAgent(t, m)
			if m.streamTexts > 0 {
				s.emit(harness.Event{Delta: &harness.Delta{Item: m.id, Field: harness.FieldText, Text: textSeparator}})
			}
			m.streamTexts++
			t.blocks[ev.Index] = "text"
		case "thinking", "redacted_thinking":
			s.ensureReasoning(t, m)
			t.blocks[ev.Index] = "thinking"
		case "tool_use":
			s.startTool(t, *b)
			t.blocks[ev.Index] = b.ID
		}
	case "content_block_delta":
		if msgID == "" {
			msgID = t.streamMsg
		}
		d := ev.Delta
		if d == nil {
			return
		}
		switch {
		case d.Type == "text_delta" && d.Text != "" && t.blocks[ev.Index] == "text":
			s.emit(harness.Event{Delta: &harness.Delta{Item: msgID, Field: harness.FieldText, Text: d.Text}})
		case d.Type == "thinking_delta" && d.Thinking != "" && t.blocks[ev.Index] == "thinking":
			s.emit(harness.Event{Delta: &harness.Delta{Item: reasoningID(msgID), Field: harness.FieldThinking, Text: d.Thinking}})
		}
	case "content_block_stop":
		if msgID == "" {
			msgID = t.streamMsg
		}
		// A thinking block is whole at its stop; the text blocks of a
		// message make one agent item, which ends with the message.
		if t.blocks[ev.Index] == "thinking" {
			s.finishItem(t, reasoningID(msgID), "")
		}
	case "message_delta":
		if msgID == "" {
			msgID = t.streamMsg
		}
		if ev.Usage != nil {
			s.ctxUsed = ev.Usage.context()
		}
		if ev.Delta != nil && ev.Delta.StopReason != nil {
			s.finishMessage(t, msgID, *ev.Delta.StopReason)
		}
	}
}

func (s *Session) ensureAgent(t *turn, m *message) {
	if !m.agent {
		m.agent = true
		it := harness.Item{ID: m.id, Turn: t.id, Type: harness.ItemAgent, State: harness.ItemRunning}
		t.items.Put(it)
		s.emitItem(it)
	}
}

// ensureReasoning creates the reasoning item of a message, or runs it
// again when a second thinking block starts after the first has ended.
func (s *Session) ensureReasoning(t *turn, m *message) {
	if !m.reasoning {
		m.reasoning = true
		it := harness.Item{ID: reasoningID(m.id), Turn: t.id, Type: harness.ItemReasoning, State: harness.ItemRunning}
		t.items.Put(it)
		s.emitItem(it)
		return
	}
	if it, ok := t.items.Get(reasoningID(m.id)); ok && it.State == harness.ItemDone {
		it.State = harness.ItemRunning
		t.items.Put(it)
		s.emitItem(it)
	}
}

func (s *Session) startTool(t *turn, b contentBlock) {
	if _, ok := t.items.Get(b.ID); ok || b.ID == "" {
		return
	}
	it := toolItem(t.id, b)
	t.items.Put(it)
	s.emitItem(it)
}

// finishMessage ends the agent and reasoning items of a message whose
// stream stopped with a reason. The agent item of a message that stopped
// for a tool call is commentary; one that stopped for anything else ends
// the turn's work and is its final answer. A stream cut by an interrupt
// stops without a reason, and its items are closed with the turn.
func (s *Session) finishMessage(t *turn, msgID, stop string) {
	m := t.msgs[msgID]
	if m == nil {
		return
	}
	phase := harness.PhaseFinal
	if stop == "tool_use" {
		phase = harness.PhaseCommentary
	}
	if m.agent {
		s.finishItem(t, m.id, phase)
	}
	if m.reasoning {
		s.finishItem(t, reasoningID(m.id), "")
	}
}

func (s *Session) finishItem(t *turn, id string, phase harness.AgentPhase) {
	it, ok := t.items.Get(id)
	if !ok || it.State != harness.ItemRunning {
		return
	}
	it.State = harness.ItemDone
	it.Phase = phase
	t.items.Put(it)
	s.emitItem(it)
}

// onAssistant takes one finished content block: the whole text of a text
// or thinking block, or the whole input of a tool_use block.
func (s *Session) onAssistant(f assistantFrame) {
	t := s.running()
	m := t.msg(f.Message.ID)
	if f.Message.Usage != nil {
		s.ctxUsed = f.Message.Usage.context()
	}
	for _, b := range f.Message.Content {
		switch b.Type {
		case "text":
			m.texts = append(m.texts, b.Text)
			s.ensureAgent(t, m)
			s.setText(t, m.id, strings.Join(m.texts, textSeparator))
		case "thinking":
			m.thinking = append(m.thinking, b.Thinking)
			s.ensureReasoning(t, m)
			s.setText(t, reasoningID(m.id), strings.Join(m.thinking, textSeparator))
		case "redacted_thinking":
			s.ensureReasoning(t, m)
		case "tool_use":
			s.startTool(t, b)
			if it, ok := t.items.Get(b.ID); ok {
				fillInput(&it, b.Name, b.Input)
				t.items.Put(it)
				s.emitItem(it)
			}
		}
	}
}

// setText sets the whole text of an agent or reasoning item; a snapshot
// that would change nothing (the empty text of a thinking block) is not
// emitted.
func (s *Session) setText(t *turn, id, text string) {
	it, ok := t.items.Get(id)
	if !ok || it.Text == text {
		return
	}
	it.Text = text
	t.items.Put(it)
	s.emitItem(it)
}

// onUser ends tool items with their results. The echo of a message of the
// driver's (isReplay) and the synthetic "[Request interrupted by user]"
// are not items: the driver emitted the user's messages when it wrote
// them.
func (s *Session) onUser(f userFrame) {
	if f.IsReplay || s.cur == nil {
		return
	}
	t := s.cur
	rs := toolResults(f.Message.Content)
	for _, r := range rs {
		it, ok := t.items.Get(r.ToolUseID)
		if !ok {
			continue
		}
		// The structured result at the top level belongs to the frame's
		// only tool_result; claude sends one per frame.
		var structured json.RawMessage
		if len(rs) == 1 {
			structured = f.ToolUseResult
		}
		it = finishTool(it, r, structured, t.interrupting)
		t.items.Put(it)
		s.emitItem(it)
	}
}

// onProgress updates a running tool's elapsed time from a heartbeat.
func (s *Session) onProgress(f progressFrame) {
	if s.cur == nil {
		return
	}
	for _, id := range []string{f.ParentToolUseID, f.ToolUseID} {
		it, ok := s.cur.items.Get(id)
		if ok && it.State == harness.ItemRunning {
			it.Duration = time.Duration(f.Elapsed * float64(time.Second))
			s.cur.items.Put(it)
			s.emitItem(it)
			return
		}
	}
}

// onLifecycle follows command_lifecycle. A message claude cancels before
// any result covered it (an interrupt can drop the messages claude holds)
// will not run: its ref ends here, as an interrupted turn of its own,
// and the next held message may go. The other states need nothing: the
// driver started the turn when it wrote the message, and a result, not
// "completed", ends it, since "completed" can come before the result that
// covers the message.
func (s *Session) onLifecycle(f lifecycleFrame) {
	if f.State != "cancelled" || (s.cur != nil && s.cur.id == f.CommandUUID) {
		return
	}
	i := slices.IndexFunc(s.pending, func(p pendingMsg) bool { return p.ref == f.CommandUUID })
	if i < 0 {
		return
	}
	s.pending = slices.Delete(s.pending, i, i+1)
	s.emit(harness.Event{Turn: &harness.Turn{
		ID: f.CommandUUID, Ref: harness.TurnRef(f.CommandUUID), Phase: harness.TurnEnded, Status: harness.TurnInterrupted,
	}})
	s.advance()
}

// onResult ends the running turn. The refs it covers are the uuids the
// result lists that the driver wrote and no result covered yet, and the
// turn's own; a message not listed stays pending and runs as the next
// turn. A result without user_message_uuids (null) covers every pending
// message, which only the older recordings without uuids need.
func (s *Session) onResult(r resultFrame) {
	usage := s.usage(r)
	t := s.cur
	if t == nil {
		s.emit(harness.Event{Usage: &usage})
		return
	}
	status, errText := turnStatus(r, t.interrupting)
	if status == harness.TurnOK {
		for _, id := range slices.Sorted(maps.Keys(t.msgs)) {
			s.finishMessage(t, id, "end_turn") // a stream that ended without a message_delta
		}
	}
	for _, it := range t.items.EndTurn() {
		s.emitItem(it)
	}
	done := map[string]bool{t.id: true}
	for _, p := range s.pending {
		if r.UserMessageUUIDs == nil || slices.Contains(r.UserMessageUUIDs, p.ref) {
			done[p.ref] = true
		}
	}
	var covers []harness.TurnRef
	var keep []pendingMsg
	for _, p := range s.pending {
		switch {
		case !done[p.ref]:
			keep = append(keep, p)
		case p.ref != t.id:
			covers = append(covers, harness.TurnRef(p.ref))
		}
	}
	s.pending = keep
	s.emit(harness.Event{Usage: &usage})
	s.emit(harness.Event{Turn: &harness.Turn{
		ID: t.id, Ref: harness.TurnRef(t.ref), Phase: harness.TurnEnded, Covers: covers,
		Status: status, Err: errText, Duration: time.Duration(r.DurationMS) * time.Millisecond,
	}})
	s.cur = nil
	s.lastStatus = status
	s.advance()
}

// advance starts what comes after a turn: a written message no result has
// covered runs next as a turn of its own (claude runs it next), and its
// user item, with every other pending one, moves to that turn; otherwise
// the first held message is written now. mu is held.
func (s *Session) advance() {
	if s.cur != nil {
		return
	}
	if len(s.pending) > 0 {
		t := s.startTurn(s.pending[0].ref, s.pending[0].ref)
		for i := range s.pending {
			s.pending[i].item.Turn = t.id
			s.emitItem(s.pending[i].item)
		}
		return
	}
	if len(s.held) > 0 {
		h := s.held[0]
		s.held = s.held[1:]
		if _, err := s.writeUser(h.ref, h.in); err != nil {
			s.notice(harness.NoticeError, harness.NoticeBadFrame, err.Error())
		}
	}
}

// turnStatus tells how a result ended its turn. An interrupt, and a
// message with priority now, end a turn with terminal_reason aborted_tools
// or aborted_streaming (P0); an interrupt during a tool also gives subtype
// error_during_execution. That subtype without an interrupt of the
// driver's or an aborted_* reason is a failure.
func turnStatus(r resultFrame, interrupting bool) (harness.TurnStatus, string) {
	switch {
	case strings.HasPrefix(r.TerminalReason, "aborted"):
		return harness.TurnInterrupted, ""
	case r.Subtype == "error_during_execution" && interrupting:
		return harness.TurnInterrupted, ""
	case r.Subtype == "success" && !r.IsError:
		return harness.TurnOK, ""
	}
	switch {
	case len(r.Errors) > 0:
		return harness.TurnFailed, strings.Join(r.Errors, "; ")
	case r.Result != "":
		return harness.TurnFailed, r.Result
	}
	return harness.TurnFailed, r.Subtype
}

// usage is the usage of the turn a result ends, from
// model_usage_since_last_result: the input with the cache reads and
// writes, the output, the thinking, and the cost of the turn. The context
// used is what the turn's last message took; the context window is the
// largest of the models used. total_cost_usd is the session's running
// total, so without the per-turn entries the cost is its growth.
func (s *Session) usage(r resultFrame) harness.Usage {
	var u harness.Usage
	cost, haveCost := 0.0, false
	for _, k := range slices.Sorted(maps.Keys(r.SinceLastResult)) {
		m := r.SinceLastResult[k]
		u.In += m.InputTokens + m.CacheReadInputTokens + m.CacheCreationInputTokens
		u.CachedIn += m.CacheReadInputTokens
		u.Out += m.OutputTokens
		u.ReasoningOut += m.ThinkingTokens
		u.ContextMax = max(u.ContextMax, m.ContextWindow)
		if m.CostUSD != nil {
			cost += *m.CostUSD
			haveCost = true
		}
	}
	if len(r.SinceLastResult) == 0 && r.Usage != nil {
		u.In = r.Usage.InputTokens + r.Usage.CacheReadInputTokens + r.Usage.CacheCreationInputTokens
		u.CachedIn = r.Usage.CacheReadInputTokens
		u.Out = r.Usage.OutputTokens
		if d := r.Usage.OutputTokensDetails; d != nil {
			u.ReasoningOut = d.ThinkingTokens
		}
	}
	for _, m := range r.ModelUsage {
		u.ContextMax = max(u.ContextMax, m.ContextWindow)
	}
	if !haveCost && r.TotalCostUSD != nil {
		cost, haveCost = *r.TotalCostUSD, true
		if s.lastTotal != nil {
			cost -= *s.lastTotal
		}
	}
	if r.TotalCostUSD != nil {
		total := *r.TotalCostUSD
		s.lastTotal = &total
	}
	if haveCost {
		u.CostUSD = &cost
	}
	u.ContextUsed = s.ctxUsed
	return u
}

// onControlRequest turns a request of claude's into a Request event, or
// refuses one the driver does not serve so that claude does not wait for
// it. It reports whether the driver knows the request.
//
//   - can_use_tool for AskUserQuestion with requires_user_interaction is a
//     question;
//   - any other can_use_tool is an approval that arrived despite
//     bypassPermissions: it is shown with exactly the two behaviours the
//     protocol offers, allow and deny, never answered by the driver, and
//     counted;
//   - elicitation, from an MCP server, is shown with the actions an MCP
//     elicitation takes (provisional: none arrived in P0).
func (s *Session) onControlRequest(f controlRequestFrame) bool {
	r := f.Request
	id := f.RequestID
	switch {
	case r.Subtype == "can_use_tool" && r.ToolName == "AskUserQuestion" && r.RequiresUserInteraction:
		qs, err := askQuestions(r.Input)
		if err != nil {
			s.refuse(id, "devtools ai could not read the questions")
			s.notice(harness.NoticeWarn, harness.NoticeBadFrame, err.Error())
			return true
		}
		s.requests[id] = &openRequest{kind: harness.RequestQuestion, input: r.Input, questions: qs}
		s.emit(harness.Event{Request: &harness.Request{ID: id, Kind: harness.RequestQuestion, Item: r.ToolUseID, Questions: qs}})
	case r.Subtype == "can_use_tool":
		s.approvals++
		decisions := []string{"allow", "deny"}
		s.requests[id] = &openRequest{kind: harness.RequestApproval, input: r.Input, decisions: decisions}
		title := r.DisplayName
		if title == "" {
			title = r.ToolName
		}
		text := r.Description
		if text == "" {
			text = compactJSON(r.Input)
		}
		s.emit(harness.Event{Request: &harness.Request{
			ID: id, Kind: harness.RequestApproval, Item: r.ToolUseID, Title: title, Text: text, Decisions: decisions,
		}})
	case r.Subtype == "elicitation":
		decisions := []string{"accept", "decline", "cancel"}
		s.requests[id] = &openRequest{kind: harness.RequestElicitation, decisions: decisions}
		schema := ""
		if len(r.RequestedSchema) > 0 {
			schema = compactJSON(r.RequestedSchema)
		}
		s.emit(harness.Event{Request: &harness.Request{
			ID: id, Kind: harness.RequestElicitation, Title: r.ServerName, Text: r.text(), Decisions: decisions, Schema: schema,
		}})
	default:
		s.refuse(id, "devtools ai does not serve "+r.Subtype)
		return false
	}
	return true
}

// refuse answers one of claude's requests with an error. mu is held.
func (s *Session) refuse(id, msg string) {
	if line, err := controlErrorLine(id, msg); err == nil {
		s.enqueue(line)
	}
}
