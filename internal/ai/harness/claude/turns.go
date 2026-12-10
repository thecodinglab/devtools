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

	// streamed holds, by item, the text the consumer has from the last
	// snapshot and the deltas after it, for the items whose deltas came
	// after their last snapshot; a snapshot takes it in (current), so
	// that it never drops text the consumer already shows.
	streamed map[string][]byte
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
	s.cur = &turn{id: id, ref: ref, msgs: map[string]*message{}, blocks: map[int]string{}, streamed: map[string][]byte{}}
	s.emit(harness.Event{Turn: &harness.Turn{ID: id, Ref: harness.TurnRef(ref), Phase: harness.TurnStarted}})
	return s.cur
}

// running returns the running turn. Content that arrives while none runs
// belongs to the message claude runs next: the first pending one when its
// command_lifecycle "started" did not come first. Content with no message
// pending, which no recording shows, gets a turn of its own without a
// ref, so that no item is left outside a turn. mu is held.
func (s *Session) running() *turn {
	if s.cur == nil {
		if len(s.pending) > 0 {
			return s.promote(0)
		}
		return s.startTurn(s.ids(), "")
	}
	return s.cur
}

// busy tells whether claude runs a turn or has written messages to run.
// mu is held.
func (s *Session) busy() bool { return s.cur != nil || len(s.pending) > 0 }

// turnID is the turn a message written now joins: the running one, or the
// one claude runs next, where promote moves it should claude run another
// first. mu is held and busy is true.
func (s *Session) turnID() string {
	if s.cur != nil {
		return s.cur.id
	}
	return s.pending[0].ref
}

// promote starts the turn of the pending message at i, which claude has
// started: its id is the message's uuid, unless an earlier turn of that id
// ended without it. Every pending user item moves to that turn. mu is
// held.
func (s *Session) promote(i int) *turn {
	p := s.pending[i]
	id := p.ref
	if p.ran {
		id = s.ids()
	}
	t := s.startTurn(id, p.ref)
	t.interrupting = s.interruptNext
	s.interruptNext = false
	for i := range s.pending {
		s.pending[i].item.Turn = t.id
		s.emitItem(s.pending[i].item)
	}
	return t
}

// current returns the snapshot of an item with the text the consumer has
// from its deltas taken in, and records it. mu is held.
func (t *turn) current(id string) (harness.Item, bool) {
	it, ok := t.items.Get(id)
	if !ok {
		return it, false
	}
	if b, ok := t.streamed[id]; ok {
		it.Text = string(b)
		delete(t.streamed, id)
		t.items.Put(it)
	}
	return it, true
}

// fold takes the streamed text of every item into its snapshot, before
// the turn's end closes them. mu is held.
func (s *Session) fold(t *turn) {
	for _, id := range slices.Sorted(maps.Keys(t.streamed)) {
		t.current(id)
	}
}

// delta passes a piece of streamed text on and keeps it with its item,
// whose snapshots then carry it. mu is held.
func (s *Session) delta(t *turn, id string, field harness.DeltaField, text string) {
	if it, ok := t.items.Get(id); ok {
		b, ok := t.streamed[id]
		if !ok {
			b = []byte(it.Text)
		}
		t.streamed[id] = append(b, text...)
	}
	s.emit(harness.Event{Delta: &harness.Delta{Item: id, Field: field, Text: text}})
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
// which starts every turn, and emits a Session event when they changed;
// then it tells the injected MCP servers that did not start (onMCP).
func (s *Session) onInit(f systemInit) {
	defer s.onMCP(f.MCPServers)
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

// onMCP emits a warning notice of code NoticeMCPFailed for every server
// of Options.MCP that system/init reports in a state other than connected
// or pending, the state its Text, once per state: system/init comes with
// every turn, and a server that stays failed is told once. The user's own
// servers are not told; claude shows them itself. mu is held.
func (s *Session) onMCP(servers []mcpStatus) {
	for _, m := range servers {
		if !s.injected[m.Name] {
			continue
		}
		switch m.Status {
		case "connected", "pending", "":
			s.mcpTold[m.Name] = m.Status
			continue
		}
		if s.mcpTold[m.Name] == m.Status {
			continue
		}
		s.mcpTold[m.Name] = m.Status
		s.notice(harness.NoticeWarn, harness.NoticeMCPFailed, m.Status)
	}
}

// onControlResponse hands an answer to the request waiting for it. The
// answer to initialize fills the session's info first: the version, the
// pid and the commands.
func (s *Session) onControlResponse(r controlResponse) {
	if r.RequestID == s.initID {
		s.onInitialize(r)
	}
	if w := s.waiters[r.RequestID]; w != nil {
		delete(s.waiters, r.RequestID)
		if w.apply != nil && r.Subtype == "success" {
			w.apply(r.Response)
		}
		w.ch <- r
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
				s.delta(t, m.id, harness.FieldText, textSeparator)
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
			s.delta(t, msgID, harness.FieldText, d.Text)
		case d.Type == "thinking_delta" && d.Thinking != "" && t.blocks[ev.Index] == "thinking":
			s.delta(t, reasoningID(msgID), harness.FieldThinking, d.Thinking)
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
	if it, ok := t.current(reasoningID(m.id)); ok && it.State == harness.ItemDone {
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
	it, ok := t.current(id)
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

// setText sets the whole text of an agent or reasoning item, which
// replaces what its deltas streamed. A snapshot that would change nothing
// is not emitted, and neither is an empty text (that of a thinking block),
// which would drop what the stream showed.
func (s *Session) setText(t *turn, id, text string) {
	it, ok := t.items.Get(id)
	_, streamed := t.streamed[id]
	if !ok || text == "" || it.Text == text && !streamed {
		return
	}
	delete(t.streamed, id)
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

// onLifecycle follows command_lifecycle.
//
//   - "started" of a pending message while no turn runs starts that
//     message's turn: claude runs the messages written during a turn in an
//     order of its own (priority now first), so the turn after a result is
//     the one claude starts, not the first one written. During a turn it
//     means the message was steered into it, which needs nothing.
//   - A message claude cancels before any result covered it (an interrupt
//     can drop the messages claude holds) will not run: its ref ends here,
//     as an interrupted turn of its own, and the next held message may go.
//
// The other states need nothing: a result, not "completed", ends a turn,
// since "completed" can come before the result that covers the message.
func (s *Session) onLifecycle(f lifecycleFrame) {
	i := slices.IndexFunc(s.pending, func(p pendingMsg) bool { return p.ref == f.CommandUUID })
	if i < 0 {
		return
	}
	switch {
	case f.State == "started" && s.cur == nil:
		s.promote(i)
		return
	case f.State != "cancelled" || (s.cur != nil && s.cur.ref == f.CommandUUID):
		return
	}
	s.pending = slices.Delete(s.pending, i, i+1)
	s.emit(harness.Event{Turn: &harness.Turn{
		ID: f.CommandUUID, Ref: harness.TurnRef(f.CommandUUID), Phase: harness.TurnEnded, Status: harness.TurnInterrupted,
	}})
	s.advance()
}

// onResult ends the running turn. The refs it covers are the uuids the
// result lists that the driver wrote and no result covered yet; a message
// not listed stays pending and runs as a later turn, even the one the
// driver took the turn for: the turn then ends without its ref, and the
// message's own turn comes later. A result without user_message_uuids
// (null) covers every pending message, which only the older recordings
// without uuids need. A result while no turn runs ends the turn of the
// first message it lists.
func (s *Session) onResult(r resultFrame) {
	usage := s.usage(r)
	listed := func(ref string) bool {
		return r.UserMessageUUIDs == nil || slices.Contains(r.UserMessageUUIDs, ref)
	}
	t := s.cur
	if t == nil {
		i := slices.IndexFunc(s.pending, func(p pendingMsg) bool { return listed(p.ref) })
		if i < 0 {
			s.emit(harness.Event{Usage: &usage})
			return
		}
		t = s.promote(i)
	}
	status, errText := turnStatus(r, t.interrupting)
	if status == harness.TurnOK {
		for _, id := range slices.Sorted(maps.Keys(t.msgs)) {
			s.finishMessage(t, id, "end_turn") // a stream that ended without a message_delta
		}
	}
	s.fold(t)
	for _, it := range t.items.EndTurn() {
		s.emitItem(it)
	}
	ref := t.ref
	if ref != "" && !listed(ref) {
		ref = ""
	}
	var covers []harness.TurnRef
	var keep []pendingMsg
	for _, p := range s.pending {
		switch {
		case !listed(p.ref):
			if p.ref == t.ref {
				p.ran = true
			}
			keep = append(keep, p)
		case p.ref != ref:
			covers = append(covers, harness.TurnRef(p.ref))
		}
	}
	s.pending = keep
	// result.result of a turn that ended ok is claude's own text of its
	// answer, the turn's final message (section 7 of the plan).
	final := ""
	if status == harness.TurnOK {
		final = harness.CutUTF8(r.Result, harness.TurnFinalMax)
	}
	s.emit(harness.Event{Usage: &usage})
	s.emit(harness.Event{Turn: &harness.Turn{
		ID: t.id, Ref: harness.TurnRef(ref), Phase: harness.TurnEnded, Covers: covers,
		Status: status, Err: errText, Duration: time.Duration(r.DurationMS) * time.Millisecond, Final: final,
	}})
	s.cur = nil
	s.lastStatus = status
	s.advance()
}

// advance starts what comes after a turn. While written messages wait for
// claude, their turn starts when claude starts one (onLifecycle) and
// nothing is written; otherwise the first held message is written now.
// mu is held.
func (s *Session) advance() {
	if s.busy() {
		return
	}
	s.interruptNext = false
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
