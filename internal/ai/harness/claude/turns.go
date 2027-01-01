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

	// planCalls holds the calls of plan tools (planTool) of the turn that
	// have not ended, in the order they started. The plan item shows what
	// they would make of the session's list (shownPlan); each commits its
	// own change only with a result that tells of its success, so that a
	// call that fails takes back nothing but its own.
	planCalls []*planCall
	// compaction is the id of the compaction item whose compact_boundary
	// has not come yet, "" when there is none. Claude sends the status
	// that ends a compaction before its boundary (recorded live with
	// 2.1.336), so compacted tells that the item succeeded and waits only
	// for the boundary: it stays running until the boundary ends it with
	// its trigger and size, or the turn ends without one.
	compaction string
	compacted  bool
	// refused is the error of the turn's last compaction that failed, ""
	// when none did. Claude repeats it as a synthetic assistant message
	// and as the result's text (a /compact in a new session), which the
	// failed compaction item already shows, so neither is the turn's.
	refused string
	// class is the class of the turn's failed request that claude placed
	// in its synthetic error message, and retryClass that of the last
	// request claude retried (errClass). A turn that fails takes the first
	// as its Class, and the second only when nothing of the failure itself
	// places it: a retry that went well tells nothing of a later failure
	// (failClass).
	class, retryClass harness.ErrClass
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
	s.cur = &turn{
		id: id, ref: ref, msgs: map[string]*message{}, blocks: map[int]string{},
		streamed: map[string][]byte{},
	}
	s.selfTurn = false
	s.emit(harness.Event{Turn: &harness.Turn{ID: id, Ref: harness.TurnRef(ref), Phase: harness.TurnStarted}})
	return s.cur
}

// running returns the running turn. Content that arrives while none runs
// belongs to the message claude runs next: the first pending one when its
// command_lifecycle "started" did not come first. Content with no message
// pending gets a turn of its own without a ref, so that no item is left
// outside a turn: so does the content after a background agent's end
// (selfTurn), which claude takes in with a turn it starts by itself
// before any message of the driver's. mu is held.
func (s *Session) running() *turn {
	if s.cur == nil {
		if len(s.pending) > 0 && !s.selfTurn {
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
// knows and leaves alone (system/status, hooks, thinking_tokens, a
// subagent's own messages), are counted and, under DEVTOOLS_AI_DEBUG,
// kept; a line that is not the JSON it should be is shown as a notice.
// Neither ends the session.
func (s *Session) handle(line []byte) {
	if len(line) == 0 {
		return
	}
	var h head
	if err := json.Unmarshal(line, &h); err != nil || h.Type == "" {
		s.badFrame(line, err)
		return
	}
	// The frames of a subagent carry the tool_use id of its Agent call.
	// The call's item shows the agent from its result and the task frames
	// (agents.go), and a view reads the agent's messages from claude's
	// files (AgentTranscript), so these are counted and left alone: they
	// never start, join or end a turn. tool_progress uses the field for
	// its own purpose.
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
		switch h.Subtype {
		case "init":
			var f systemInit
			if err := decode(&f); err != nil {
				return true, err
			}
			s.onInit(f)
		case "api_retry":
			var f apiRetryFrame
			if err := decode(&f); err != nil {
				return true, err
			}
			s.onRetry(f)
		case "status":
			// Only a compaction's statuses mean something to the
			// driver; the others are counted as before.
			var f statusFrame
			if err := decode(&f); err != nil {
				return true, err
			}
			return s.onStatus(f), nil
		case "compact_boundary":
			var f compactBoundaryFrame
			if err := decode(&f); err != nil {
				return true, err
			}
			s.onCompactBoundary(f)
		case "commands_changed":
			var f commandsChangedFrame
			if err := decode(&f); err != nil {
				return true, err
			}
			s.onCommandsChanged(f)
		case "task_started", "task_progress", "task_updated", "task_notification":
			var f taskFrame
			if err := decode(&f); err != nil {
				return true, err
			}
			s.onTask(h.Subtype, f)
		case "background_tasks_changed":
			// The list of the tasks that run, which the task frames
			// tell one by one already.
		default:
			return false, nil
		}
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
	case "rate_limit_event":
		// Provisional (rateLimitFrame): a frame without rate_limit_info
		// is counted as unknown.
		var f rateLimitFrame
		if err := decode(&f); err != nil {
			return true, err
		}
		l, ok := f.limit()
		if !ok {
			return false, nil
		}
		s.onRateLimit(l)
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

// onRateLimit takes in the limit of one window a rate_limit_event told.
// claude sends one frame per window (rateLimitType), so the frame of a
// window little used must not hide one that is high or reached: the
// session keeps the last limit of each window and emits the worst of
// them (worstLimit), and only when it changes. A window whose reset has
// passed by the time another frame comes is dropped, as its limit is
// gone. mu is held.
func (s *Session) onRateLimit(l harness.Limit) {
	if s.limits == nil {
		s.limits = map[string]harness.Limit{}
	}
	now := s.now()
	maps.DeleteFunc(s.limits, func(_ string, o harness.Limit) bool { return o.Expired(now) })
	s.limits[l.Name] = l
	w := worstLimit(s.limits)
	if s.limit != nil && *s.limit == w {
		return
	}
	last := w
	s.limit = &last
	s.emit(harness.Event{Limit: &w})
}

// worstLimit is the limit of limits that holds back most: a reached one
// first, then one that is high (harness.Limit.High), then the most used,
// and of equals the one that resets last, as it holds back longest; the
// window's name settles the rest, so that the choice never depends on the
// map's order.
func worstLimit(limits map[string]harness.Limit) harness.Limit {
	rank := func(l harness.Limit) [3]int {
		return [3]int{boolInt(l.Reached), boolInt(l.High()), l.UsedPercent}
	}
	var w harness.Limit
	first := true
	for _, name := range slices.Sorted(maps.Keys(limits)) {
		l := limits[name]
		if first {
			w, first = l, false
			continue
		}
		rl, rw := rank(l), rank(w)
		switch {
		case rl != rw:
			if slices.Compare(rl[:], rw[:]) > 0 {
				w = l
			}
		case l.ResetsAt.After(w.ResetsAt):
			w = l
		}
	}
	return w
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// onRetry tells a retry of claude's as a warning notice of code
// harness.NoticeRetry with its numbers. The turn goes on: claude retries by
// itself, and a failure after the last retry ends the turn with its
// result. mu is held.
func (s *Session) onRetry(f apiRetryFrame) {
	if c := f.class(); c != harness.ErrOther && s.cur != nil {
		s.cur.retryClass = c
	}
	text := f.text()
	if len(text) > noticeText {
		text = harness.CutUTF8(text, noticeText) + "…"
	}
	s.emit(harness.Event{Notice: &harness.Notice{
		Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: text,
		Attempt: f.Attempt, MaxRetries: f.MaxRetries,
	}})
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

// onCommandsChanged takes claude's new list of slash commands into the
// session's info, and emits the info when the list differs from the one
// it held, so that a view's palette lists the commands claude offers now.
// mu is held.
func (s *Session) onCommandsChanged(f commandsChangedFrame) {
	cs := toCommands(f.Commands)
	if slices.Equal(cs, s.info.Commands) {
		return
	}
	s.info.Commands = cs
	info := s.info
	s.emit(harness.Event{Session: &info})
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
	if planTool(b.Name) {
		s.startPlanCall(t, b)
		return
	}
	if _, ok := t.items.Get(b.ID); ok || b.ID == "" {
		return
	}
	if _, ok := s.agents[b.ID]; ok {
		return // an agent launched in the background, out of its turn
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
	if f.IsAPIError {
		if c := f.class(); c != harness.ErrOther {
			t.class = c
		}
	}
	if t.repeatsRefusal(f.Message) {
		return
	}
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
			if planTool(b.Name) {
				s.readPlanCall(t, b)
				continue
			}
			if it, ok := t.items.Get(b.ID); ok {
				fillInput(&it, b.Name, b.Input)
				t.items.Put(it)
				s.emitItem(it)
			}
		}
	}
	if f.IsAPIError && m.agent {
		s.failItem(t, m.id)
	}
}

// failItem ends the agent item of claude's synthetic message with the
// error of a failed request as failed: the message is whole when it
// comes, no stream ends it, and the turn it ends fails with the same
// error. It is no final answer either. mu is held.
func (s *Session) failItem(t *turn, id string) {
	it, ok := t.current(id)
	if !ok || it.State != harness.ItemRunning {
		return
	}
	it.State = harness.ItemFailed
	t.items.Put(it)
	s.emitItem(it)
}

// syntheticModel is the model of an assistant message claude wrote itself.
const syntheticModel = "<synthetic>"

// repeatsRefusal reports whether m is claude's synthetic message that only
// repeats the error of a compaction of the turn that failed: the item of
// the compaction tells it already.
func (t *turn) repeatsRefusal(m apiMessage) bool {
	if t.refused == "" || m.Model != syntheticModel || len(m.Content) == 0 {
		return false
	}
	for _, b := range m.Content {
		if b.Type != "text" || strings.TrimSpace(b.Text) != t.refused {
			return false
		}
	}
	return true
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
		// The structured result at the top level belongs to the frame's
		// only tool_result; claude sends one per frame.
		var structured json.RawMessage
		if len(rs) == 1 {
			structured = f.ToolUseResult
		}
		s.endResumeCall(t, r, structured)
		if c := t.planCall(r.ToolUseID); c != nil {
			s.endPlanCall(t, c, r, structured)
			continue
		}
		it, ok := t.items.Get(r.ToolUseID)
		if !ok {
			continue
		}
		if it.Type == harness.ItemSubagent {
			s.endAgentCall(t, it, r, structured)
			continue
		}
		it = finishTool(it, r, structured, t.interrupting)
		t.items.Put(it)
		s.emitItem(it)
	}
}

// planCall returns the call of a plan tool of the turn with the tool_use
// id, nil when no such call runs.
func (t *turn) planCall(id string) *planCall {
	i := slices.IndexFunc(t.planCalls, func(c *planCall) bool { return c.id == id })
	if i < 0 {
		return nil
	}
	return t.planCalls[i]
}

// shownPlan returns the session's list with what the running plan calls of
// the turn would make of it, in the order they started. mu is held.
func (s *Session) shownPlan(t *turn) []harness.Step {
	list := s.plan
	for _, c := range t.planCalls {
		list = c.apply(list, "")
	}
	return planSteps(list)
}

// startPlanCall takes the start of a plan tool's call: the plan item, when
// the turn has one, runs again with its steps as they were until the
// call's input is whole (readPlanCall). A turn's first such call makes the
// item only then, so that no empty checklist shows. mu is held.
func (s *Session) startPlanCall(t *turn, b contentBlock) {
	if b.ID == "" || t.planCall(b.ID) != nil {
		return
	}
	t.planCalls = append(t.planCalls, &planCall{id: b.ID, tool: b.Name})
	if it, ok := t.items.Get(planID(t.id)); ok && it.State != harness.ItemRunning {
		it.State = harness.ItemRunning
		t.items.Put(it)
		s.emitItem(it)
	}
}

// readPlanCall takes the whole input of a plan tool's call: the turn's
// plan item runs with the list as the running calls would leave it. The
// item is made by a TodoWrite, even of no todos, and by a task tool once
// the list holds a task: a TaskUpdate of a task the driver never saw
// shows nothing. mu is held.
func (s *Session) readPlanCall(t *turn, b contentBlock) {
	c := t.planCall(b.ID)
	if c == nil || c.whole {
		return
	}
	c.read(b.Input)
	if !c.whole {
		return
	}
	steps := s.shownPlan(t)
	it, had := t.items.Get(planID(t.id))
	if !had {
		if c.tool != todoWrite && len(steps) == 0 {
			return
		}
		it = harness.Item{ID: planID(t.id), Turn: t.id, Type: harness.ItemPlan}
	}
	it.State, it.Steps = harness.ItemRunning, steps
	t.items.Put(it)
	s.emitItem(it)
}

// endPlanCall ends a plan tool's call with its result. A call that
// succeeded commits its change to the session's list; one that did not
// (an error result, such as an input that fails the tool's schema, or a
// TaskUpdate claude could not apply) changes nothing, and the plan shows
// the list without it, whatever the other calls did. The plan item is
// done with the list once no call of the turn runs, and runs while one
// does. A call an interrupt cut leaves it interrupted, and one refused
// while the session has never had a list leaves it failed with the error,
// showing what the call asked for. mu is held.
func (s *Session) endPlanCall(t *turn, c *planCall, r toolResult, structured json.RawMessage) {
	t.planCalls = slices.DeleteFunc(t.planCalls, func(x *planCall) bool { return x == c })
	ok, task := c.succeeded(r, structured)
	if ok && c.whole {
		s.plan = c.apply(s.plan, task)
		s.planSet = true
	}
	steps := s.shownPlan(t)
	it, had := t.items.Get(planID(t.id))
	if !had {
		if len(steps) == 0 {
			return // the call never showed a list
		}
		it = harness.Item{ID: planID(t.id), Turn: t.id, Type: harness.ItemPlan}
	}
	switch {
	case !ok && r.IsError && t.interrupting:
		it.State, it.Steps = harness.ItemInterrupted, steps
	case !ok && !s.planSet && len(t.planCalls) == 0:
		it.State, it.Err = harness.ItemFailed, contentText(r.Content)
	case len(t.planCalls) > 0:
		it.State, it.Steps = harness.ItemRunning, steps
	default:
		it.State, it.Steps = harness.ItemDone, steps
	}
	t.items.Put(it)
	s.emitItem(it)
}

// onStatus takes a compaction's system/status frames: "compacting" starts
// the compaction item of the running turn, once however often claude
// repeats it; the status after it ends the item as failed when its
// compact_result says so. A compact_result "success" comes before the
// compact_boundary (a system/init between them), so the item runs on
// until the boundary ends it done with its trigger and size, and is done
// without them only when the turn ends, or another compaction starts,
// before its boundary came (endCompaction). A status null without a
// compact_result while the item runs is a compaction claude skipped: the
// 2.1.336 bundle sends it when a PreCompact hook blocks a reactive
// compaction, and when an attempt started early gives no result. No
// boundary follows, so the item ends declined, and a later "compacting"
// of the turn makes an item of its own. It reports whether the frame was
// about a compaction; the other statuses are left alone. mu is held.
func (s *Session) onStatus(f statusFrame) bool {
	switch {
	case f.Status != nil && *f.Status == "compacting":
		t := s.running()
		s.endCompaction(t)
		if it, ok := t.items.Get(t.compaction); !ok || it.State != harness.ItemRunning {
			id := f.UUID
			if id == "" {
				id = s.ids()
			}
			t.compaction = id
			it := harness.Item{ID: id, Turn: t.id, Type: harness.ItemCompaction, State: harness.ItemRunning}
			t.items.Put(it)
			s.emitItem(it)
		}
		return true
	case f.CompactResult != "":
		t := s.cur
		if t == nil || t.compaction == "" {
			return true
		}
		if f.CompactResult != "failed" {
			// Its boundary follows and ends it.
			t.compacted = true
			return true
		}
		// No boundary follows a compaction that failed.
		it, _ := t.items.Get(t.compaction)
		t.compaction, t.compacted = "", false
		it.State, it.Err = harness.ItemFailed, f.CompactError
		t.refused = strings.TrimSpace(f.CompactError)
		t.items.Put(it)
		s.emitItem(it)
		return true
	case f.Status == nil:
		t := s.cur
		if t == nil || t.compaction == "" {
			return false
		}
		if t.compacted {
			return true // the compaction succeeded; its boundary is still to come
		}
		it, ok := t.items.Get(t.compaction)
		if !ok || it.State != harness.ItemRunning {
			return false
		}
		t.compaction = ""
		it.State = harness.ItemDeclined
		t.items.Put(it)
		s.emitItem(it)
		return true
	}
	return false
}

// onCompactBoundary ends the compaction item that waits for it, or makes
// one when no "compacting" status came before, with the trigger and the
// tokens of the context before the compaction. mu is held.
func (s *Session) onCompactBoundary(f compactBoundaryFrame) {
	t := s.running()
	id := t.compaction
	if id == "" {
		id = f.UUID
	}
	if id == "" {
		id = s.ids()
	}
	t.compaction, t.compacted = "", false
	it, ok := t.items.Get(id)
	if !ok {
		it = harness.Item{ID: id, Turn: t.id, Type: harness.ItemCompaction}
	}
	it.State = harness.ItemDone
	it.Trigger = compactTrigger(f.CompactMetadata.Trigger)
	it.Before = max(f.CompactMetadata.PreTokens, 0)
	t.items.Put(it)
	s.emitItem(it)
}

// endCompaction ends done the compaction item of t that succeeded but
// whose compact_boundary has not come, so that it is not left running:
// without the boundary it has no trigger or size. mu is held.
func (s *Session) endCompaction(t *turn) {
	if t.compaction == "" || !t.compacted {
		return
	}
	it, ok := t.items.Get(t.compaction)
	t.compaction, t.compacted = "", false
	if !ok || it.State != harness.ItemRunning {
		return
	}
	it.State = harness.ItemDone
	t.items.Put(it)
	s.emitItem(it)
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
// without uuids need, but for the result of a turn claude started by
// itself (selfStarted), which covers none: its null says that no message
// of the driver's ran in it, and a message the driver had written stays
// pending for the turn claude runs it in. A result while no turn runs ends
// the turn of the first message it lists.
func (s *Session) onResult(r resultFrame) {
	usage := s.usage(r)
	listed := func(ref string) bool {
		if r.UserMessageUUIDs == nil {
			return !r.selfStarted()
		}
		return slices.Contains(r.UserMessageUUIDs, ref)
	}
	if r.selfStarted() {
		// The turn claude started for a background agent's end has run,
		// whichever turn its content joined.
		s.selfTurn = false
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
	// A /compact the user asked for that claude refused failed, though
	// claude ends its turn as a success; a compaction that failed along
	// the way of a prompt fails nothing.
	if status == harness.TurnOK && t.refused != "" && s.asksCompact(t.ref) {
		status, errText = harness.TurnFailed, t.refused
	}
	class := harness.ErrOther
	if status == harness.TurnFailed {
		class = t.failClass(r, errText)
	}
	if status == harness.TurnOK {
		for _, id := range slices.Sorted(maps.Keys(t.msgs)) {
			s.finishMessage(t, id, "end_turn") // a stream that ended without a message_delta
		}
	}
	s.endCompaction(t)
	s.fold(t)
	for _, it := range t.items.EndTurn() {
		s.noteEnded(it)
		s.emitItem(it)
	}
	s.forgetTasks()  // of the items the turn's end forgot
	clear(s.resumes) // a call that waited for an agent has ended with its turn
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
	// The text of a turn whose compaction failed may be only the error,
	// which the compaction item tells (refused), and, of a /compact, the
	// turn's error.
	final := ""
	if status == harness.TurnOK && (t.refused == "" || strings.TrimSpace(r.Result) != t.refused) {
		final = harness.CutUTF8(r.Result, harness.TurnFinalMax)
	}
	s.emit(harness.Event{Usage: &usage})
	s.emit(harness.Event{Turn: &harness.Turn{
		ID: t.id, Ref: harness.TurnRef(ref), Phase: harness.TurnEnded, Covers: covers,
		Status: status, Err: errText, Class: class, Duration: time.Duration(r.DurationMS) * time.Millisecond, Final: final,
	}})
	s.cur = nil
	s.lastStatus = status
	s.advance()
}

// asksCompact reports whether the pending message ref is the /compact
// command. mu is held.
func (s *Session) asksCompact(ref string) bool {
	if ref == "" {
		return false
	}
	i := slices.IndexFunc(s.pending, func(p pendingMsg) bool { return p.ref == ref })
	if i < 0 {
		return false
	}
	f := strings.Fields(s.pending[i].item.Text)
	return len(f) > 0 && f[0] == "/compact"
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

// failClass places the failure of a turn that the result r ends with the
// error errText: by what claude reported of the request that failed (the
// turn's class), else by the result's HTTP status, else by the words of
// the error, else by the request claude last retried (retryClass).
func (t *turn) failClass(r resultFrame, errText string) harness.ErrClass {
	if t.class != harness.ErrOther {
		return t.class
	}
	var status int
	json.Unmarshal(r.APIErrorStatus, &status)
	if c := harness.ClassifyStatus(status); c != harness.ErrOther {
		return c
	}
	if c := harness.ClassifyText(errText); c != harness.ErrOther {
		return c
	}
	return t.retryClass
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
		req := &harness.Request{ID: id, Kind: harness.RequestQuestion, Item: r.ToolUseID, Questions: qs}
		req.Serial = s.ask(id, &openRequest{kind: harness.RequestQuestion, input: r.Input, questions: qs})
		s.markAgent(req, r.AgentID)
		s.emit(harness.Event{Request: req})
	case r.Subtype == "can_use_tool":
		s.approvals++
		decisions := []string{"allow", "deny"}
		req := &harness.Request{
			ID: id, Kind: harness.RequestApproval, Item: r.ToolUseID,
			Title: approvalTitle(r), Text: approvalSubject(r.Input), Reason: strings.TrimSpace(r.DecisionReason),
			Decisions: decisions,
			Serial:    s.ask(id, &openRequest{kind: harness.RequestApproval, input: r.Input, decisions: decisions}),
		}
		s.markAgent(req, r.AgentID)
		s.emit(harness.Event{Request: req})
	case r.Subtype == "elicitation":
		decisions := []string{"accept", "decline", "cancel"}
		schema := ""
		if len(r.RequestedSchema) > 0 {
			schema = compactJSON(r.RequestedSchema)
		}
		s.emit(harness.Event{Request: &harness.Request{
			ID: id, Kind: harness.RequestElicitation, Title: r.ServerName, Text: r.text(), Decisions: decisions, Schema: schema,
			Serial: s.ask(id, &openRequest{kind: harness.RequestElicitation, decisions: decisions}),
		}})
	default:
		s.refuse(id, "devtools ai does not serve "+r.Subtype)
		return false
	}
	return true
}

// ask keeps req as the open request of id and returns its serial. mu is
// held.
func (s *Session) ask(id string, req *openRequest) uint64 {
	s.serial++
	req.serial = s.serial
	s.requests[id] = req
	return req.serial
}

// markAgent marks req, a question or an approval, as asked by one of the
// session's agents when claude names one (agentID), with the subagent
// item whose agent asks when the driver can tell which (askingAgent). A
// request of the session's own turn names no agent.
func (s *Session) markAgent(req *harness.Request, agentID string) {
	if agentID == "" {
		return
	}
	req.Subagent = true
	req.Agent = s.askingAgent(agentID)
}

// approvalTitle names the call an approval is for: the tool's name, and
// the model's own words for the call (its description, "Clearer failure
// message for verify/check" for a Bash command) when it gave some.
func approvalTitle(r controlRequest) string {
	title := r.DisplayName
	if title == "" {
		title = r.ToolName
	}
	if d := strings.TrimSpace(r.Description); d != "" && d != title {
		title += ": " + d
	}
	return title
}

// subjectKeys are the members of a tool's input that say what a call
// would do, best first: the command it runs, the file it writes, the
// address it fetches.
var subjectKeys = []string{"command", "file_path", "notebook_path", "path", "url"}

// approvalSubject is what an approval lets run, as the user must read it
// before they answer: the first string of subjectKeys in the input, whole,
// else the input as JSON. The model's description of the call is no
// subject: it is the model's word for what it runs, not what it runs.
func approvalSubject(input json.RawMessage) string {
	var in map[string]json.RawMessage
	if json.Unmarshal(input, &in) == nil {
		for _, k := range subjectKeys {
			var s string
			if json.Unmarshal(in[k], &s) == nil && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return compactJSON(input)
}

// askingAgent returns the id of the subagent item whose agent asks for an
// approval: the one whose agent has this id, else the only one running
// (a workflow's agents and the nested agents of an agent have ids of
// their own, which no item holds). "" when it cannot tell. mu is held.
func (s *Session) askingAgent(agentID string) string {
	var running []harness.Item
	for _, it := range s.agents {
		running = append(running, it)
	}
	if s.cur != nil {
		for it := range s.cur.items.All() {
			if it.Type == harness.ItemSubagent && it.State == harness.ItemRunning {
				running = append(running, it)
			}
		}
	}
	for _, it := range running {
		if it.Run.ID == agentID {
			return it.ID
		}
	}
	if len(running) == 1 {
		return running[0].ID
	}
	return ""
}

// refuse answers one of claude's requests with an error. mu is held.
func (s *Session) refuse(id, msg string) {
	if line, err := controlErrorLine(id, msg); err == nil {
		s.enqueue(line)
	}
}
