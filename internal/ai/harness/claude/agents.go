package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"devtools/internal/ai/harness"
)

// The agents of Agent and Workflow calls (section 2 of docs/ai-plan.md,
// "Agent views"). Each call is a subagent item whose id is its tool_use
// id (toolItem). What its agent does is told by the call's result and by
// claude's task frames (taskFrame), never by the agent's own messages:
// the frames of a subagent (parent_tool_use_id) are counted and left
// alone, and its transcript is read from claude's files on demand
// (AgentTranscript), never kept in the conversation.
//
// While its call runs, the item is an item of its turn like any tool's,
// and the turn's end interrupts it if nothing ended it before. A result
// async_launched (the default for an agent in 2.1.336, and always for a
// workflow) leaves it running, marked Background, and takes it out of its
// turn into the session's registry (Session.agents), so that the turn ends
// without it; the task frames then update it there, as snapshots of the
// item outside any running turn, until one ends it.
//
// The task frames name the item by the call's tool_use id, or, task_updated
// alone, by the task's id; Session.tasks maps the one to the other once a
// frame or the launch has given both. A frame for no subagent item the
// session holds (a task of a Bash command, local_bash, or of an agent
// whose item has ended or that the session never saw) is known and
// changes nothing. The first end wins: once an item has ended, by a task
// frame or by its call's result, a later end, a duplicate frame and a late
// progress change nothing. The frames can come before the launch's result
// (task_started did, in the recording), when the item is still its turn's.
// The ends a frame tells:
//
//   - task_notification completed ends it done with the summary as its
//     result, failed ends it failed with the summary as its error, stopped
//     interrupts it;
//   - task_updated killed interrupts it, failed fails it with the patch's
//     error; its completed waits for the notification, which brings the
//     summary;
//   - task_progress and task_notification bring what the agent used (its
//     tokens, tool calls and time) and task_progress what it does now
//     (Run.Last).
//
// When the session ends, every item of the registry still running is
// emitted interrupted: no frame of its agent will come.
//
// An agent that has ended runs again when a SendMessage call writes to it
// (seen in the bundle of Claude Code 2.1.332): claude registers its task
// anew and sends task_started again, with the agent's id as the task id,
// is_backgrounded, and the SendMessage call as the tool_use id, which the
// frames of that run carry from then on. The session keeps the last
// snapshot of each item of an Agent call once it has ended
// (Session.endedAgents, by the agent's id); such a task_started reopens
// it (resumeAgent): running again, in the background, in the registry,
// without its last result and error, and named to the frames that follow
// by its task id. A frame naming a call that is no subagent item the
// session holds is taken for the item its task id names. Should the call
// wait for the agent (awaited), the agent's report comes in the call's result
// (inlineHandback) and no turn of claude's own takes its end in: that
// result ends the item done with the report, an error fails or interrupts
// it as finishTool would, and any other result leaves it to the task
// frames (endResumeCall). An agent whose item the session never held (one
// of a session before a resume of it) is not reopened: no frame names its
// item's call.

// agentItem returns the latest snapshot of the subagent item of the call
// with this tool_use id: from the registry once its agent runs in the
// background, else from the running turn. mu is held.
func (s *Session) agentItem(toolID string) (harness.Item, bool) {
	if toolID == "" {
		return harness.Item{}, false
	}
	if it, ok := s.agents[toolID]; ok {
		return it, true
	}
	if s.cur != nil {
		if it, ok := s.cur.items.Get(toolID); ok && it.Type == harness.ItemSubagent {
			return it, true
		}
	}
	return harness.Item{}, false
}

// putAgent records a new snapshot of a subagent item where it is held, and
// emits it. An item of the registry that has ended leaves it, with the
// task ids that named it. mu is held.
func (s *Session) putAgent(it harness.Item) {
	if _, ok := s.agents[it.ID]; ok {
		if it.State == harness.ItemRunning {
			s.agents[it.ID] = it
		} else {
			delete(s.agents, it.ID)
			s.forgetTasks()
		}
	} else if s.cur != nil {
		s.cur.items.Put(it)
	}
	s.noteEnded(it)
	s.emitItem(it)
}

// noteEnded keeps the snapshot of a subagent item of an Agent call that
// has ended, by its agent's id, for a SendMessage call that resumes the
// agent to reopen (resumeAgent), and forgets the call that waited for it
// should one have resumed it. Its result and error, which a reopened item
// drops, are not kept. Any other item changes nothing. mu is held.
func (s *Session) noteEnded(it harness.Item) {
	if it.Type != harness.ItemSubagent || it.State == harness.ItemRunning ||
		it.Run.Kind != harness.AgentTask || it.Run.ID == "" {
		return
	}
	for call, id := range s.resumes {
		if id == it.ID {
			delete(s.resumes, call)
		}
	}
	it.Result, it.Err = "", ""
	s.endedAgents[it.Run.ID] = it
}

// awaitedResume tells whether a call that resumed the agent of the item
// with this id waits for it. mu is held.
func (s *Session) awaitedResume(id string) bool {
	for _, item := range s.resumes {
		if item == id {
			return true
		}
	}
	return false
}

// resumeAgent reopens the item of an agent that had ended, on a
// task_started of a local_agent task that names it by its agent's id: the
// item the frame named, should it have ended, else the one
// Session.endedAgents holds of that agent. It reports whether it reopened one. mu is held.
func (s *Session) resumeAgent(f taskFrame, it harness.Item, ok bool) bool {
	if ok && it.State == harness.ItemRunning {
		return false
	}
	if !ok {
		it, ok = s.endedAgents[f.TaskID]
	}
	if !ok || f.TaskID == "" || it.Run.Kind != harness.AgentTask || it.Run.ID != f.TaskID {
		return false
	}
	delete(s.endedAgents, f.TaskID)
	if s.cur != nil {
		s.cur.items.Delete(it.ID)
	}
	it.State = harness.ItemRunning
	it.Result, it.Err, it.Run.Last = "", "", ""
	it.Run.Background = true
	it.Duration = 0
	s.agents[it.ID] = it
	s.tasks[f.TaskID] = it.ID
	if f.Awaited && f.ToolUseID != "" && f.ToolUseID != it.ID {
		s.resumes[f.ToolUseID] = it.ID
	}
	s.emitItem(it)
	return true
}

// endResumeCall takes the result of a call that resumed an agent and
// waited for it (Session.resumes), which ends the agent's item while it
// runs: done with the report the result brings (inlineHandback), or as
// finishTool ends a tool on an error. A result without a report leaves the
// item running (the agent went on in the background), for its task frames
// to end, as those of any background agent. mu is held.
func (s *Session) endResumeCall(t *turn, r toolResult, structured json.RawMessage) {
	id, ok := s.resumes[r.ToolUseID]
	if !ok {
		return
	}
	delete(s.resumes, r.ToolUseID)
	it, ok := s.agents[id]
	if !ok || it.State != harness.ItemRunning {
		return
	}
	var res resumeResult
	switch {
	case r.IsError:
		it = finishTool(it, r, structured, t.interrupting)
	case len(structured) > 0 && structured[0] == '{' && json.Unmarshal(structured, &res) == nil &&
		res.InlineHandback != nil && !res.InlineHandback.Stored:
		it.State, it.Result = harness.ItemDone, contentText(res.InlineHandback.Content)
	default:
		return
	}
	s.putAgent(it)
}

// forgetTasks drops the task ids of the items the registry no longer
// holds: those of the items that have ended, and of those of a turn that
// has. mu is held.
func (s *Session) forgetTasks() {
	for task, id := range s.tasks {
		if _, ok := s.agents[id]; ok {
			continue
		}
		if s.cur != nil {
			if _, ok := s.cur.items.Get(id); ok {
				continue
			}
		}
		delete(s.tasks, task)
	}
}

// endAgentCall takes the result of an Agent or Workflow call (finishAgent).
// A launch leaves the item running and moves it from its turn into the
// registry; any other result ends it. An item a task frame has ended
// already keeps its end; the result only gives it the agent's id, should
// it have none yet. mu is held.
func (s *Session) endAgentCall(t *turn, it harness.Item, r toolResult, structured json.RawMessage) {
	got, launched, task := finishAgent(it, r, structured, t.interrupting)
	if it.State != harness.ItemRunning {
		if it.Run.ID == "" && got.Run.ID != "" {
			it.Run.ID = got.Run.ID
			t.items.Put(it)
			s.noteEnded(it)
			s.emitItem(it)
		}
		return
	}
	if task != "" {
		s.tasks[task] = it.ID
	}
	if launched && got.State == harness.ItemRunning {
		t.items.Delete(got.ID)
		s.agents[got.ID] = got
	} else {
		t.items.Put(got)
		s.noteEnded(got)
	}
	s.emitItem(got)
}

// onTask takes a task frame (taskFrame) of the subtype sub. It is about
// the subagent item of the call it names, else about the item its task id
// names: the frames of an agent a SendMessage call resumed name that call.
// mu is held.
func (s *Session) onTask(sub string, f taskFrame) {
	if f.TaskType != "" && f.TaskType != taskAgent && f.TaskType != taskWorkflow {
		return
	}
	it, ok := s.agentItem(f.ToolUseID)
	if !ok {
		it, ok = s.agentItem(s.tasks[f.TaskID])
	}
	if sub == "task_started" && f.TaskType == taskAgent && s.resumeAgent(f, it, ok) {
		return
	}
	if !ok || it.State != harness.ItemRunning {
		return
	}
	toolID := it.ID
	if f.TaskID != "" {
		s.tasks[f.TaskID] = toolID
	}
	_, launched := s.agents[toolID]
	before := it
	switch sub {
	case "task_started":
		// An agent's task id is its agentId; a workflow's is not its
		// runId, which only the launch's result gives.
		if it.Run.ID == "" && it.Run.Kind == harness.AgentTask {
			it.Run.ID = f.TaskID
		}
		if f.IsBackgrounded != nil && *f.IsBackgrounded {
			it.Run.Background = true
		}
		if it.Text == "" {
			it.Text = oneLine(f.WorkflowName, agentTitle)
		}
	case "task_progress":
		taskUsed(&it, f.Usage)
		last := oneLine(f.Summary, harness.MaxAgentLast)
		if last == "" {
			last = oneLine(f.LastToolName, harness.MaxAgentLast)
		}
		if last != "" {
			it.Run.Last = last
		}
	case "task_updated":
		if f.Patch == nil {
			return
		}
		switch f.Patch.Status {
		case "killed":
			it.State = harness.ItemInterrupted
		case "failed":
			it.State, it.Err = harness.ItemFailed, contentText(f.Patch.Error)
		}
	case "task_notification":
		taskUsed(&it, f.Usage)
		switch f.Status {
		case "completed":
			it.State, it.Result = harness.ItemDone, f.Summary
		case "failed":
			it.State, it.Err = harness.ItemFailed, f.Summary
		case "stopped":
			it.State = harness.ItemInterrupted
		}
	}
	if reflect.DeepEqual(it, before) {
		return
	}
	if launched && it.State != harness.ItemRunning && !s.awaitedResume(it.ID) {
		// Claude takes the end of a background agent in with a turn of
		// its own (Session.selfTurn), but for that of an agent a call
		// waits for, which the call's result brings.
		s.selfTurn = true
	}
	s.putAgent(it)
}

// taskUsed sets what an agent used so far, from a task frame's usage: its
// tokens and tool calls, and the time it has run, which is the item's
// Duration (the elapsed time while it runs). A frame without usage
// changes nothing.
func taskUsed(it *harness.Item, u *taskUsage) {
	if u == nil {
		return
	}
	it.Run.Tokens = max(u.TotalTokens, 0)
	it.Run.Tools = max(u.ToolUses, 0)
	if u.DurationMS > 0 {
		it.Duration = time.Duration(u.DurationMS) * time.Millisecond
	}
}

// closeAgents emits every item of the registry still running as
// interrupted, as the session ends: no frame of its agent will come. mu
// is held.
func (s *Session) closeAgents() {
	for _, id := range slices.Sorted(maps.Keys(s.agents)) {
		it := s.agents[id]
		it.State = harness.ItemInterrupted
		s.emitItem(it)
	}
	clear(s.agents)
	clear(s.tasks)
	clear(s.endedAgents)
	clear(s.resumes)
}

var _ harness.AgentStopper = (*Session)(nil)

// StopAgent stops the agent of the running subagent item with this id, the
// tool_use id of its call (harness.AgentStopper), with claude's stop_task
// control request, which names the agent's task: for an Agent call the
// agent's id, which is its task id, else the task id the task frames gave
// for the item (Session.tasks). claude stops the one task and leaves the turn and
// the other agents running; its task_notification stopped then interrupts
// the item (onTask), as any end of the agent does. An item that is no
// running subagent of the session, or whose task claude has not named
// yet, wraps harness.ErrNoAgent, and so asks nothing of claude. A claude
// that does not know stop_task answers with an error, which is returned.
//
// stop_task and its task_id come from the binary of 2.1.353, and no
// recorded session calls it yet: the tests play its frames. Whether it
// stops a foreground Agent call as it stops a background agent is not
// checked live, so a caller says only that it asked, and the item ends
// once claude's task_notification comes.
func (s *Session) StopAgent(ctx context.Context, item string) error {
	s.mu.Lock()
	it, ok := s.agentItem(item)
	task := ""
	if ok && it.State == harness.ItemRunning {
		if it.Run.Kind == harness.AgentTask {
			task = it.Run.ID
		}
		for t, id := range s.tasks {
			if task == "" && id == item {
				task = t
			}
		}
	}
	s.mu.Unlock()
	switch {
	case !ok || it.State != harness.ItemRunning:
		return fmt.Errorf("claude: the item %q is no running agent: %w", item, harness.ErrNoAgent)
	case task == "":
		return fmt.Errorf("claude: claude has not named the task of the item %q yet: %w", item, harness.ErrNoAgent)
	}
	_, err := s.control(ctx, s.ids(), "stop_task", map[string]any{"task_id": task}, nil)
	return err
}
