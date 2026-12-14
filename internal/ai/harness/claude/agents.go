package claude

import (
	"encoding/json"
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
	s.emitItem(it)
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
	}
	s.emitItem(got)
}

// onTask takes a task frame (taskFrame) of the subtype sub. mu is held.
func (s *Session) onTask(sub string, f taskFrame) {
	if f.TaskType != "" && f.TaskType != taskAgent && f.TaskType != taskWorkflow {
		return
	}
	toolID := f.ToolUseID
	if toolID == "" {
		toolID = s.tasks[f.TaskID]
	}
	it, ok := s.agentItem(toolID)
	if !ok || it.State != harness.ItemRunning {
		return
	}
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
	if launched && it.State != harness.ItemRunning {
		// Claude takes the end of a background agent in with a turn of
		// its own (Session.selfTurn).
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
}
