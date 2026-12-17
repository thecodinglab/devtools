package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"devtools/internal/ai/harness"
)

// Codex's sub-agents. The model spawns and addresses them with its collab
// tools (spawnAgent, wait, sendInput, closeAgent, ...), each call of which
// is a collabAgentToolCall item of the session's thread, and each agent
// runs as a thread of its own, a child of the thread that spawned it.
//
// The driver keeps the conversation to the session's own thread, the root:
//
//   - A notification of any other thread never reaches the root's turn,
//     status, usage, context or items. Codex's own TUI is an app-server
//     client that follows its sub-agents, so their threads may stream on
//     the session's connection; whether 0.174.0 does so unasked was not
//     recorded (no recording holds a collab call), so the driver routes
//     every notification by the thread it names, as protocol.go says where
//     that is. Before the root's id is known (a thread/start or
//     thread/fork not answered yet) every notification is the root's: no
//     child can exist before the root has run a turn.
//   - Of a child thread the driver keeps what the root's cards use: its
//     nickname and role from its thread/started, its status, and its
//     running turn (children). Its items, deltas, usage and errors are
//     dropped; its transcript is read on demand from Codex instead
//     (AgentTranscript), and never enters the conversation.
//   - A child's request (an approval, a question) is shown as any request
//     is, since Codex waits for its answer, which goes back on the same
//     connection. It belongs to the child's thread and turn: the end of a
//     root turn leaves it open, and the end of the child's turn, or
//     serverRequest/resolved, closes it.
//
// A collab item maps to a subagent item (mapItem): Text is the prompt,
// Tool the collab tool, Run the agent it addresses (AgentThread, the first
// of its receiverThreadIds, which is empty until a spawn has made the
// child) with the model asked for, and Result or Err the agent's answer
// or error once its state in agentsStates says it completed or errored
// (provisional: the schema says so, no recording does). Agent is the
// child's nickname, or its role, once its thread/started has come, ""
// before. A subAgentActivity item of an agent whose spawn card is in the
// running turn updates that card's Run.Last with what became of the agent
// (started, interacted, interrupted, completed) and is not shown itself;
// any other is a tool item named by its type, as before.
//
// Codex's multi-agent tools of 0.178.0 spawn without a collab item: the
// model's spawn_agent is a function call the thread does not show, and
// the started subAgentActivity that follows it is all that names the
// child. A started activity of an agent without a spawn card is made its
// spawn card (mapItem, startCard): running and marked Background, since
// the agent runs on after the call that started it, and kept by the
// driver out of any turn (child.card), so that the turn's end leaves it
// running, as claude's agents in the background are. The activities that
// follow update it there, whatever turn runs: interacted runs it again
// (the agent was given more work), completed ends it done, interrupted
// interrupts it; so does the end of the child's turn (done, failed or
// interrupted as the turn ended), should no activity tell it. When the
// session ends, a card still running is interrupted.

// maxChildren bounds the child threads a session keeps the facts of; the
// threads after it go unnamed, and are still kept out of the conversation.
const maxChildren = 1024

// maxAgentDepth bounds the parents AgentTranscript follows from a thread
// up to the session's own, one thread/read each.
const maxAgentDepth = 8

// The collab tool that spawns an agent, and the item type that tells what
// became of one.
const (
	collabSpawn          = "spawnAgent"
	itemSubAgentActivity = "subAgentActivity"
)

// The kinds of a subAgentActivity.
const (
	activityStarted     = "started"
	activityInteracted  = "interacted"
	activityInterrupted = "interrupted"
	activityCompleted   = "completed"
)

// child is what the driver knows of a child thread. mu guards it.
type child struct {
	nickname, role string
	parent         string // the thread that spawned it, "" when not told
	status         string // the type of its thread status, "" before any
	turn           string // the turn it runs, "" when none
	// ended is how its last turn ended (turnState), "" while one runs or
	// before any ended: the state a card made after it starts with.
	ended harness.ItemState
	// spawn is the id of the root's subagent item that spawned it, its
	// spawn card, "" until that item names the thread.
	spawn string
	// card is the spawn card the driver made of the agent's start, which
	// it keeps out of any turn; nil for the card of a collab spawn, an
	// item of its turn.
	card *harness.Item
	// named is set once a collab item of the root has addressed the
	// thread: it is one of the session's agents.
	named bool
}

// name is what the spawn card calls the agent: its nickname, else its
// role, else "".
func (c *child) name() string { return cmp.Or(c.nickname, c.role) }

// foreign reports whether a notification or request of the thread id
// belongs to a thread other than the session's own: a child's. An empty
// id, as a notification of the whole app-server carries, is the root's,
// and so is every id before the root's own is known. mu is held.
func (s *Session) foreign(thread string) bool {
	return thread != "" && s.info.ID != "" && thread != s.info.ID
}

// child returns the facts of a child thread, made on first use; nil for a
// new thread once maxChildren are kept. mu is held.
func (s *Session) child(thread string) *child {
	if c := s.children[thread]; c != nil {
		return c
	}
	if len(s.children) >= maxChildren {
		return nil
	}
	if s.children == nil {
		s.children = map[string]*child{}
	}
	c := &child{}
	s.children[thread] = c
	return c
}

// onChildStarted takes the thread/started of a child thread: its nickname,
// role, parent and status, and names the agent on its spawn card when that
// is in the running turn. mu is held.
func (s *Session) onChildStarted(th threadInfo) {
	c := s.child(th.ID)
	if c == nil {
		return
	}
	c.nickname, c.role, c.parent = deref(th.AgentNickname), deref(th.AgentRole), deref(th.ParentThreadID)
	if th.Status.Type != "" {
		c.status = th.Status.Type
	}
	if name := c.name(); name != "" {
		s.updateSpawn(c, func(it *harness.Item) bool {
			if it.Agent != "" {
				return false
			}
			it.Agent = name
			return true
		})
	}
}

// onChildStatus keeps the status of a child thread. mu is held.
func (s *Session) onChildStatus(thread string, st threadStatus) {
	if c := s.child(thread); c != nil {
		c.status = st.Type
	}
}

// onChildTurn follows the turns of a child thread: the turn it runs, and
// at the end of one the requests of that turn, which have nowhere to go
// any more, as closeRequests does for the root's. mu is held.
func (s *Session) onChildTurn(thread string, e turnEntry, completed bool) {
	c := s.child(thread)
	if !completed {
		if c != nil {
			c.turn = e.ID
			c.ended = ""
		}
		return
	}
	if c != nil && c.turn == e.ID {
		c.turn = ""
	}
	if c != nil {
		c.ended = turnState(e.Status)
	}
	s.endCard(c, turnState(e.Status))
	if e.ID != "" {
		s.resolveWhere(func(r *openRequest) bool { return r.thread == thread && r.turn == e.ID })
	}
}

// updateSpawn changes the spawn card of the child c with change, when the
// card is one the driver keeps (child.card) or an item of the running
// turn, and emits the card when change reports a change. A collab card of
// a turn that has ended is left as it was. mu is held.
func (s *Session) updateSpawn(c *child, change func(*harness.Item) bool) bool {
	if c == nil || c.spawn == "" {
		return false
	}
	if c.card != nil {
		if !change(c.card) {
			return false
		}
		s.emitItem(*c.card)
		return true
	}
	t := s.cur
	if t == nil {
		return false
	}
	it, ok := t.items.Get(c.spawn)
	if !ok || !change(&it) {
		return false
	}
	t.items.Put(it)
	s.emitItem(it)
	return true
}

// onCollab completes the subagent item of a collab call of the root with
// what the driver knows of the child it addresses: its name, and, for a
// spawn, that this item is the child's spawn card. mu is held.
func (s *Session) onCollab(it *harness.Item) {
	c := s.child(it.Run.ID)
	if it.Run.ID == "" || c == nil {
		return
	}
	c.named = true
	if it.Tool == collabSpawn && c.spawn == "" {
		c.spawn = it.ID
	}
	if it.Agent == "" {
		it.Agent = c.name()
	}
}

// onActivity folds a subAgentActivity item of the root, of the turn
// turnID, into the spawn card of its agent: Run.Last says what became of
// the agent, and the model is taken when the card has none; a card the
// driver keeps takes the agent's state from it too (activityState). The
// start of an agent without a spawn card makes its card (startCard). It
// reports whether it did; an activity whose card is not in the running
// turn is shown as it is. mu is held.
func (s *Session) onActivity(c threadItem, turnID string) bool {
	if c.AgentThreadID == "" || c.Kind == "" {
		return false
	}
	ch := s.children[c.AgentThreadID]
	if (ch == nil || ch.spawn == "") && c.Kind == activityStarted {
		return s.startCard(c, turnID)
	}
	// The card is emitted, changed or not, in place of the activity item.
	return s.updateSpawn(ch, func(it *harness.Item) bool {
		if st := activityState(c.Kind); ch.card != nil && st != "" {
			it.State = st
		}
		last := c.Kind
		if len(last) > harness.MaxAgentLast {
			last = strings.ToValidUTF8(last[:harness.MaxAgentLast], "")
		}
		it.Run.Last = last
		if it.Run.Model == "" && c.Model != nil {
			it.Run.Model = *c.Model
		}
		return true
	})
}

// startCard makes the started activity a, of the turn turnID, the spawn
// card of its agent, which the driver keeps out of any turn, running in
// the background until an activity or the end of the agent's turn ends
// it, or ended already when the agent's turn ended before the start was
// told (child.ended). It reports whether it did: not for a thread past
// maxChildren. mu is held.
func (s *Session) startCard(a threadItem, turnID string) bool {
	c := s.child(a.AgentThreadID)
	if c == nil {
		return false
	}
	it := mapItem(a, turnID, true)
	it.State, it.Run.Background, it.Run.Last = harness.ItemRunning, true, a.Kind
	if c.ended != "" {
		// The agent's turn ended before its start was told.
		it.State = c.ended
	}
	it.Agent = c.name()
	c.named, c.spawn, c.card = true, it.ID, &it
	s.emitItem(it)
	return true
}

// activityState is the state of an agent the activity kind tells, "" for
// a kind that tells none.
func activityState(kind string) harness.ItemState {
	switch kind {
	case activityStarted, activityInteracted:
		return harness.ItemRunning
	case activityCompleted:
		return harness.ItemDone
	case activityInterrupted:
		return harness.ItemInterrupted
	}
	return ""
}

// turnState is the state of an agent whose turn ended with the status
// status.
func turnState(status string) harness.ItemState {
	switch status {
	case turnFailed:
		return harness.ItemFailed
	case turnInterrupted:
		return harness.ItemInterrupted
	}
	return harness.ItemDone
}

// endCard ends the running card the driver keeps of the child c, if it
// has one, with the state st, and emits it. mu is held.
func (s *Session) endCard(c *child, st harness.ItemState) {
	if c == nil || c.card == nil || c.card.State != harness.ItemRunning {
		return
	}
	c.card.State = st
	s.emitItem(*c.card)
}

// closeCards interrupts the cards the driver keeps that still run, as the
// session ends: no activity of their agents will come. mu is held.
func (s *Session) closeCards() {
	for _, id := range slices.Sorted(maps.Keys(s.children)) {
		s.endCard(s.children[id], harness.ItemInterrupted)
	}
}

// collabRun is the AgentRun of a collab item: the agent it addresses, the
// first of its receivers, or the one agent of its agentsStates when it
// names no receiver; "" when it names neither, as a spawn that has not
// made its child yet. Model is the model asked for.
func collabRun(c threadItem) harness.AgentRun {
	run := harness.AgentRun{Kind: harness.AgentThread, Model: deref(c.Model)}
	switch {
	case len(c.ReceiverThreadIDs) > 0:
		run.ID = c.ReceiverThreadIDs[0]
	case len(c.AgentsStates) == 1:
		for id := range c.AgentsStates {
			run.ID = id
		}
	}
	return run
}

// collabResult sets the Result or the Err of a collab item from the state
// of the agent it addresses: its message once it completed or errored.
func collabResult(it *harness.Item, c threadItem) {
	st, ok := c.AgentsStates[it.Run.ID]
	if it.Run.ID == "" || !ok || st.Message == nil {
		return
	}
	switch st.Status {
	case agentCompleted:
		it.Result = *st.Message
	case agentErrored:
		it.Err = *st.Message
	}
}

// requestThread is the thread a request of Codex's comes from, "" when
// its params do not say.
func requestThread(method string, params json.RawMessage) string {
	var p struct {
		ThreadID       string `json:"threadId"`
		ConversationID string `json:"conversationId"`
	}
	json.Unmarshal(params, &p) // a request whose params do not decode is refused by onServerRequest
	switch method {
	case requestApplyPatch, requestExecCommand:
		return p.ConversationID
	}
	return p.ThreadID
}

// resolveWhere resolves the open requests that match, in the order of
// their ids. mu is held.
func (s *Session) resolveWhere(match func(*openRequest) bool) {
	for _, id := range slices.Sorted(maps.Keys(s.requests)) {
		if match(s.requests[id]) {
			delete(s.requests, id)
			s.emit(harness.Event{Resolved: &harness.Resolved{ID: id}})
		}
	}
}

var _ harness.AgentTranscripts = (*Session)(nil)

// AgentTranscript reads the child thread of run on the session's own
// app-server, as the lister reads a thread (threads.go): thread/read for
// the thread without its turns, then its turns with thread/turns/list,
// newest first, each item mapped as a live one is (mapItem). It keeps the
// newest harness.MaxAgentItems items, and Omitted counts those before
// them among the turns read. The pages stop once they fill that window,
// since no older one could add to it; a thread longer than the bounds of
// a read (maxReadPages, maxReadBytes) is read from its newest turn back
// as far as they allow; and an older page that fails, or does not come
// before ctx ends, ends the read with the newer pages it has. The turns
// not read then are not counted, but Omitted counts one more for them,
// so that it says some came before. A first page that fails fails the
// read.
//
// run must be a codex child thread (AgentThread) named by its thread id,
// a UUID, and sub must be "": a thread has no agents of its own to name.
// The thread must be one of the session's agents: one a collab item of the
// session's thread addressed, or one whose parents lead up to the
// session's thread (parentThreadId, at most maxAgentDepth of them). Any
// other, and a thread Codex does not know, is an error wrapping
// harness.ErrNoTranscript; so is the session's own thread.
//
// State is running while the thread is active or its newest turn runs
// (in another app-server), failed after a system error or a failed turn,
// interrupted after an interrupted one, and done otherwise. Title is the
// agent's nickname or role, else the first line of its first message, its
// task. A session whose app-server has ended cannot read and says so.
func (s *Session) AgentTranscript(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
	if run.Kind != harness.AgentThread || sub != "" || !isThreadID(run.ID) {
		return harness.AgentDoc{}, fmt.Errorf("codex: %q names no agent thread: %w", run.ID, harness.ErrNoTranscript)
	}
	s.mu.Lock()
	root, ended := s.info.ID, s.ended
	var known child
	if c := s.children[run.ID]; c != nil {
		known = *c
	}
	s.mu.Unlock()
	if ended {
		return harness.AgentDoc{}, closedErr(harness.ErrClosed)
	}
	if run.ID == root {
		return harness.AgentDoc{}, fmt.Errorf("codex: %s is the session's own thread: %w", run.ID, harness.ErrNoTranscript)
	}
	info, err := s.readThread(ctx, run.ID)
	if err != nil {
		return harness.AgentDoc{}, err
	}
	if !known.named {
		if err := s.checkLineage(ctx, root, info); err != nil {
			return harness.AgentDoc{}, err
		}
	}

	var (
		pages   [][]harness.Item // newest first, each in the order of the conversation
		kept    int
		omitted int
		newest  string // the status of the newest turn, "" before any
		seen    bool
		read    bool // a page came
	)
	cut, err := pageTurns(ctx, s.decodeCall, run.ID, sortDescending, func(page []threadTurn) bool {
		read = true
		if !seen && len(page) > 0 {
			newest, seen = page[0].Status, true
		}
		page = slices.Clone(page)
		slices.Reverse(page)
		items := turnItems(page)
		if room := max(harness.MaxAgentItems-kept, 0); len(items) > room {
			omitted += len(items) - room
			items = items[len(items)-room:]
		}
		kept += len(items)
		if len(items) > 0 {
			pages = append(pages, items)
		}
		// Once the window is full no older page adds an item to it.
		return kept >= harness.MaxAgentItems
	})
	switch {
	case err != nil && !read:
		return harness.AgentDoc{}, readErr(run.ID, err)
	case err != nil || cut:
		// The pages stopped before the thread's first turn: the window
		// was full, a bound of a read was reached, or an older page
		// failed or did not come in time, which costs only what it would
		// have added. The items before those read are not counted, but
		// there are some.
		omitted++
	}
	doc := harness.AgentDoc{
		Title:   agentTitle(known, info),
		State:   agentState(info.Status, newest),
		Omitted: omitted,
	}
	for _, p := range slices.Backward(pages) {
		doc.Items = append(doc.Items, p...)
	}
	return doc, nil
}

// readThread reads a thread without its turns on the session's
// connection.
func (s *Session) readThread(ctx context.Context, id string) (threadInfo, error) {
	var r threadReadResponse
	if err := s.decodeCall(ctx, methodThreadRead, threadReadParams{ThreadID: id}, &r); err != nil {
		return threadInfo{}, readErr(id, err)
	}
	if r.Thread.ID == "" {
		return threadInfo{}, fmt.Errorf("codex: %s answered without the thread %s: %w", methodThreadRead, id, harness.ErrNoTranscript)
	}
	return r.Thread, nil
}

// checkLineage follows the parents of the thread info up to the
// session's own thread root, and fails with harness.ErrNoTranscript when
// they do not lead there within maxAgentDepth threads: the thread is no
// agent of this session's.
func (s *Session) checkLineage(ctx context.Context, root string, info threadInfo) error {
	for range maxAgentDepth {
		parent := deref(info.ParentThreadID)
		s.mu.Lock()
		named := s.children[parent] != nil && s.children[parent].named
		s.mu.Unlock()
		switch {
		case parent == "":
			return fmt.Errorf("codex: the thread %s is no agent of this session: %w", info.ID, harness.ErrNoTranscript)
		case parent == root || named:
			return nil
		case !isThreadID(parent):
			return fmt.Errorf("codex: the thread %s has the parent %q: %w", info.ID, parent, harness.ErrNoTranscript)
		}
		var err error
		if info, err = s.readThread(ctx, parent); err != nil {
			return err
		}
	}
	return fmt.Errorf("codex: the thread %s is more than %d agents below this session's: %w", info.ID, maxAgentDepth, harness.ErrNoTranscript)
}

// decodeCall makes a call on the session's connection and decodes its
// result into result, for the pager of threads.go. The calls only read,
// so one whose ctx ends is taken back (callRead): a view that reads again
// and again of an app-server that does not answer leaves nothing behind.
func (s *Session) decodeCall(ctx context.Context, method string, params, result any) error {
	raw, err := s.callRead(ctx, method, params)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, result); err != nil {
		return fmt.Errorf("codex: the answer to %s: %w", method, err)
	}
	return nil
}

// readErr is the error of reading an agent's thread: one wrapping
// harness.ErrNoTranscript for a thread Codex refuses to read (one it does
// not know), one that says the app-server has ended once it has, and the
// error itself otherwise.
func readErr(id string, err error) error {
	var rpc *RPCError
	switch {
	case errors.As(err, &rpc):
		return fmt.Errorf("codex: reading the agent thread %s: %w: %w", id, harness.ErrNoTranscript, err)
	case errors.Is(err, harness.ErrClosed):
		return closedErr(err)
	}
	return err
}

// closedErr is the error of an agent's thread that cannot be read since
// the session's app-server has ended.
func closedErr(err error) error {
	return fmt.Errorf("codex: the session's app-server has ended, so no agent thread can be read through it: %w", err)
}

// failReads fails the reads of agent threads that wait for an answer,
// after the reader skipped a line longer than its bound: it may have been
// the answer of one, whose call would wait for it forever. The pager then
// asks again for less (pageTurns). The calls that run the conversation
// are left to wait. mu is held.
func (s *Session) failReads(err error) {
	for id, c := range s.calls {
		if c.method != methodThreadRead && c.method != methodThreadTurns {
			continue
		}
		delete(s.calls, id)
		c.done <- callResult{err: err}
	}
}

// agentState is the state of an agent thread of the status st whose
// newest turn has the status newest, "" for a thread without turns.
func agentState(st threadStatus, newest string) harness.ItemState {
	switch {
	case st.Type == "active" || newest == statusInProgress:
		return harness.ItemRunning
	case st.Type == "systemError" || newest == turnFailed:
		return harness.ItemFailed
	case newest == turnInterrupted:
		return harness.ItemInterrupted
	}
	return harness.ItemDone
}

// agentTitle names an agent thread: its nickname or role as thread/started
// gave it (c) or thread/read does, else the first line of its first user
// message, the task it was spawned with, cut to titleMax bytes.
func agentTitle(c child, info threadInfo) string {
	title := cmp.Or(c.name(), deref(info.AgentNickname), deref(info.AgentRole))
	if title == "" {
		title, _, _ = strings.Cut(strings.TrimSpace(info.Preview), "\n")
	}
	return cutText(strings.TrimSpace(title), titleMax)
}

// isThreadID reports whether id has the form of a Codex thread id, a UUID
// in its canonical text form: 36 bytes, hex digits in groups of 8, 4, 4,
// 4 and 12 between dashes. Nothing else is ever sent as one.
func isThreadID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}
