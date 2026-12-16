package harness

import (
	"iter"
	"slices"
	"time"
)

// Item is a full snapshot of one thing in a turn: a message, a piece of
// reasoning, a tool call and its result. Every Item event replaces what
// the consumer holds for that ID; Delta events in between append to it.
// Which fields are set depends on Type, as the comments say.
type Item struct {
	ID    string    `json:"id"`
	Turn  string    `json:"turn,omitempty"`
	Type  ItemType  `json:"type"`
	State ItemState `json:"state"`

	// Text is the text of a user, agent or reasoning item, the summary
	// of a compaction and the task of a subagent. Of a plan item it is
	// the plan itself (codex's plan mode), or the explanation above its
	// Steps.
	Text string `json:"text,omitempty"`
	// Phase is set for agent items: the final answer of the turn or
	// commentary before it.
	Phase AgentPhase `json:"phase,omitempty"`
	// Images counts the images of a user item.
	Images int `json:"images,omitempty"`
	// ImagePaths are the paths of a user item's images where the driver
	// knows them: the paths of the Input it sent (claude, which gets the
	// bytes inline and never sees a path), or the localImage paths of
	// codex's userMessage. An image without a path (codex's image by URL)
	// is counted in Images and has none here. Drivers bound them with
	// BoundImagePaths, and the wire cuts them as it cuts texts, so a view
	// can name or draw them later.
	ImagePaths []string `json:"image_paths,omitempty"`

	// Command, Cwd, Output and ExitCode are set for command items. Output
	// is stdout and stderr as the harness gave them, ANSI colours kept.
	Command  string `json:"command,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
	Output   string `json:"output,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`

	// Files is set for file_change items.
	Files []File `json:"files,omitempty"`

	// Server, Tool, Input, Result and Err are set for mcp and tool items
	// (Server only for mcp); Input is the JSON of the arguments, Result the
	// text of the result. Err is the error of a failed item of any type.
	Server string `json:"server,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Input  string `json:"input,omitempty"`
	Result string `json:"result,omitempty"`
	Err    string `json:"err,omitempty"`

	// Query is set for web_search items.
	Query string `json:"query,omitempty"`

	// Steps is set for plan items: the checklist as it stands.
	Steps []Step `json:"steps,omitempty"`

	// Trigger and Before are set for a compaction item a harness made:
	// what started it, and how many tokens the context held before it, 0
	// when the harness did not say. A compaction item that carries a
	// summary of devtools's own (a switch of harness) has neither.
	Trigger CompactTrigger `json:"trigger,omitempty"`
	Before  int64          `json:"before,omitempty"`

	// Agent names the subagent of a subagent item.
	Agent string `json:"agent,omitempty"`
	// Run is what the harness reports of the agent of a subagent item, the
	// zero value for every other item. It is a value of comparable fields
	// so that a snapshot copies it whole and == tells a change.
	Run AgentRun `json:"run,omitzero"`

	// Duration is how long the item ran, once it has ended; for a running
	// item it is the elapsed time of the last heartbeat (claude
	// tool_progress).
	Duration time.Duration `json:"duration,omitempty"`
	// Started is when the host first saw a running item running, set by
	// the host and kept while the item runs; zero once it has ended. A
	// view that attaches while the item runs counts its elapsed time from
	// it, rather than from when the view first saw it.
	Started time.Time `json:"started,omitzero"`
}

// ItemType is the type of an Item.
type ItemType string

const (
	ItemUser       ItemType = "user"
	ItemAgent      ItemType = "agent"
	ItemReasoning  ItemType = "reasoning"
	ItemCommand    ItemType = "command"
	ItemFileChange ItemType = "file_change"
	ItemMCP        ItemType = "mcp"
	ItemTool       ItemType = "tool"
	ItemWebSearch  ItemType = "web_search"
	ItemPlan       ItemType = "plan"
	ItemCompaction ItemType = "compaction"
	ItemSubagent   ItemType = "subagent"
)

// ItemState is the state of an Item. Every state but running is final.
type ItemState string

const (
	ItemRunning     ItemState = "running"
	ItemDone        ItemState = "done"
	ItemFailed      ItemState = "failed"
	ItemDeclined    ItemState = "declined"
	ItemInterrupted ItemState = "interrupted"
)

// AgentPhase tells the final answer of a turn from the commentary before
// it (codex phase final_answer; for claude the text of the turn's result).
type AgentPhase string

const (
	PhaseFinal      AgentPhase = "final"
	PhaseCommentary AgentPhase = "commentary"
)

// CompactTrigger tells what started a compaction.
type CompactTrigger string

const (
	// CompactManual is a compaction the user asked for (/compact).
	CompactManual CompactTrigger = "manual"
	// CompactAuto is one the harness made by itself, as the context ran
	// full.
	CompactAuto CompactTrigger = "auto"
)

// File is one file of a file_change item. Diff is a unified diff of the
// change; a created file is all additions. MovePath is the new path of a
// moved file.
type File struct {
	Path     string `json:"path"`
	Op       FileOp `json:"op"`
	MovePath string `json:"move_path,omitempty"`
	Diff     string `json:"diff,omitempty"`
}

// FileOp is what a file_change did to a file.
type FileOp string

const (
	FileAdd    FileOp = "add"
	FileUpdate FileOp = "update"
	FileDelete FileOp = "delete"
)

// Step is one entry of a plan. Active is what the step says while it is
// in progress ("Running the tests" for "Run the tests"), "" when the
// harness gives no such form (codex).
type Step struct {
	Text   string     `json:"text"`
	Status StepStatus `json:"status"`
	Active string     `json:"active,omitempty"`
}

// StepStatus is the state of a Step.
type StepStatus string

const (
	StepPending    StepStatus = "pending"
	StepInProgress StepStatus = "in_progress"
	StepCompleted  StepStatus = "completed"
)

// CloseRunningItems returns the items of items that are still running, in
// their order, each with State interrupted. A turn's end leaves no item
// running: Codex sends no item/completed for the item a turn/interrupt cut
// (verified in P0), and a harness that dies mid-turn completes nothing.
// items itself is not changed.
func CloseRunningItems(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.State == ItemRunning {
			it.State = ItemInterrupted
			out = append(out, it)
		}
	}
	return out
}

// Items holds the latest snapshot of every item of the running turn, in
// the order they were first seen, for a driver to close at the turn's end.
// The zero value is ready to use. It is not safe for concurrent use: it
// belongs to the goroutine that reads the harness.
type Items struct {
	order []string
	byID  map[string]Item
}

// Put records the latest snapshot of an item.
func (s *Items) Put(it Item) {
	if s.byID == nil {
		s.byID = make(map[string]Item)
	}
	if _, ok := s.byID[it.ID]; !ok {
		s.order = append(s.order, it.ID)
	}
	s.byID[it.ID] = it
}

// Get returns the latest snapshot of an item.
func (s *Items) Get(id string) (Item, bool) {
	it, ok := s.byID[id]
	return it, ok
}

// All yields the latest snapshot of every item, in the order they were
// first seen.
func (s *Items) All() iter.Seq[Item] {
	return func(yield func(Item) bool) {
		for _, id := range s.order {
			if !yield(s.byID[id]) {
				return
			}
		}
	}
}

// Delete forgets an item, which the turn's end then leaves alone: a
// driver takes out of its turn the item of an agent that runs on in the
// background (AgentRun.Background), whose end the harness tells later.
func (s *Items) Delete(id string) {
	if _, ok := s.byID[id]; !ok {
		return
	}
	delete(s.byID, id)
	s.order = slices.DeleteFunc(s.order, func(o string) bool { return o == id })
}

// EndTurn returns the items still running as interrupted snapshots, for
// the driver to emit before the Turn event that ends the turn, and forgets
// every item of the turn.
func (s *Items) EndTurn() []Item {
	items := make([]Item, 0, len(s.order))
	for _, id := range s.order {
		items = append(items, s.byID[id])
	}
	s.order, s.byID = nil, nil
	return CloseRunningItems(items)
}

// AgentRun is what a harness reports of the agent behind a subagent item.
// The agent's own transcript is not in the conversation: a view reads it on
// demand (conv.AgentReader), from where the harness keeps it, by ID.
type AgentRun struct {
	// Kind tells what ID names.
	Kind AgentKind `json:"kind,omitempty"`
	// ID names the agent to its harness: claude's agentId of an Agent
	// call, the runId of a Workflow call, codex's thread id of the child
	// an agent tool call spawned or addressed. "" until the harness says.
	ID string `json:"id,omitempty"`
	// Model is the model the agent runs on, when the harness says.
	Model string `json:"model,omitempty"`
	// Background is set for an agent that runs on after the call that
	// started it returned (claude's async_launched): its item stays
	// running past its turn's end, until the harness reports its end.
	Background bool `json:"background,omitempty"`
	// Tokens and Tools are the tokens the agent used and the tools it
	// called so far, 0 when the harness did not say.
	Tokens int64 `json:"tokens,omitempty"`
	Tools  int   `json:"tools,omitempty"`
	// Last is what the agent does now or did last, on one line (claude's
	// last_tool_name or progress summary), at most MaxAgentLast bytes.
	Last string `json:"last,omitempty"`
}

// AgentKind is the kind of agent of an AgentRun.
type AgentKind string

const (
	// AgentTask is one subagent (claude's Agent or Task tool).
	AgentTask AgentKind = "task"
	// AgentWorkflow is a run of many agents in phases (claude's Workflow
	// tool); ID is its runId.
	AgentWorkflow AgentKind = "workflow"
	// AgentThread is a codex child thread; ID is its thread id.
	AgentThread AgentKind = "thread"
)

// MaxAgentLast bounds AgentRun.Last.
const MaxAgentLast = 200
