package codex

import "encoding/json"

// The messages of the app-server protocol as Codex 0.174.0 speaks it
// (docs/ai-plan.md section 1, docs/ai-p0-results.md section 2, and the
// schema under testdata/schema/0.174.0). Only the fields the driver sends
// or reads are declared; json drops the rest while decoding, which is how a
// large field (the items of a turn/completed, the moderation metadata) is
// never kept. TestTheStructsConformToTheCodexSchema holds every field here
// against the committed schema, so a field is added here and to the schema
// subset together.

// The methods the driver calls, the notification it sends, and the
// notifications and server requests it reads.
const (
	methodInitialize    = "initialize"
	methodInitialized   = "initialized"
	methodModelList     = "model/list"
	methodAccountRead   = "account/read"
	methodThreadStart   = "thread/start"
	methodThreadResume  = "thread/resume"
	methodThreadFork    = "thread/fork"
	methodThreadRevert  = "thread/revert"
	methodReviewStart   = "review/start"
	methodTurnStart     = "turn/start"
	methodTurnSteer     = "turn/steer"
	methodTurnInterrupt = "turn/interrupt"
	methodCompact       = "thread/compact/start"
	methodThreadList    = "thread/list"
	methodThreadSearch  = "thread/search"
	methodThreadRead    = "thread/read"
	methodThreadTurns   = "thread/turns/list"
	methodFuzzySearch   = "fuzzyFileSearch"

	noteThreadStarted      = "thread/started"
	noteThreadStatus       = "thread/status/changed"
	noteTurnStarted        = "turn/started"
	noteTurnCompleted      = "turn/completed"
	noteTurnDiff           = "turn/diff/updated"
	notePlanUpdated        = "turn/plan/updated"
	noteCompacted          = "thread/compacted"
	noteItemStarted        = "item/started"
	noteItemCompleted      = "item/completed"
	noteAgentDelta         = "item/agentMessage/delta"
	notePlanDelta          = "item/plan/delta"
	noteCommandDelta       = "item/commandExecution/outputDelta"
	noteFileChangeDelta    = "item/fileChange/outputDelta"
	noteReasoningDelta     = "item/reasoning/textDelta"
	noteSummaryDelta       = "item/reasoning/summaryTextDelta"
	noteTokenUsage         = "thread/tokenUsage/updated"
	noteRequestResolved    = "serverRequest/resolved"
	noteError              = "error"
	noteMCPStatus          = "mcpServer/startupStatus/updated"
	noteRateLimits         = "account/rateLimits/updated"
	requestUserInput       = "item/tool/requestUserInput"
	requestCommandApproval = "item/commandExecution/requestApproval"
	requestFileApproval    = "item/fileChange/requestApproval"
	requestPermissions     = "item/permissions/requestApproval"
	requestApplyPatch      = "applyPatchApproval"
	requestExecCommand     = "execCommandApproval"
	requestElicitation     = "mcpServer/elicitation/request"
)

// ignoredNotes are the notifications P0 saw that the driver has no use for
// (section 4 of the plan, "Notifications to ignore"). They are counted
// like unknown frames and never fatal.
var ignoredNotes = []string{
	"turn/moderationMetadata",
	"account/updated",
	"thread/readState/changed",
	"thread/settings/updated",
	"remoteControl/status/changed",
	"thread/goal/cleared",
	"deprecationNotice",
	"warning",
}

// The values every thread/start, thread/resume, thread/fork and turn/start
// passes explicitly, so that the user's own defaults change nothing
// (section 4, Permissions): no approval is asked for, and the sandbox is
// off for every turn.
//
// thread/start alone passes the sandbox read-only. Codex 0.174.0 takes a
// thread/start with sandbox danger-full-access or workspace-write, or with
// neither when the user's own sandbox_mode is one of them, in a directory
// of a Git checkout no trust entry names, as the user trusting the project,
// and writes [projects."<root>"] trust_level = "trusted" into the user's
// ~/.codex/config.toml, for good (a live smoke test left an entry for the
// temporary repository it ran Codex in). A read-only thread/start writes
// nothing; the first turn/start then sets the thread to danger-full-access
// for that turn and every later one, and thread/resume and thread/fork
// with danger-full-access write nothing either. So devtools makes no trust
// decision for the user: a project the user never trusted keeps its
// .codex config, hooks and exec policies unloaded, as Codex itself would,
// and one the user marked untrusted stays so. A review/start before the
// first turn runs read-only.
const (
	approvalNever        = "never"
	sandboxReadOnly      = "read-only"          // thread/start: SandboxMode
	sandboxFullAccess    = "danger-full-access" // thread/resume, thread/fork: SandboxMode
	sandboxPolicyFull    = "dangerFullAccess"   // turn/start: SandboxPolicy.type
	featureUserInput     = "features.default_mode_request_user_input"
	toolUpdatePlan       = "tools.update_plan.enabled"
	modelReasoningEffort = "model_reasoning_effort"
	inputText            = "text"
	inputLocalImage      = "localImage"
	clientName           = "devtools"
	defaultClientVersion = "dev"
)

// rpcMessage is one JSON-RPC message in either direction, without the
// "jsonrpc" field Codex leaves out. A request has ID and Method, a
// notification Method only, a response ID with Result or Error.
type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

// rpcError is the error of a response.
type rpcError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

// initialize

type initializeParams struct {
	ClientInfo   clientInfo         `json:"clientInfo"`
	Capabilities initializeCapables `json:"capabilities"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// initializeCapables opts into the experimental API, which carries
// item/tool/requestUserInput; P0 recorded every session with it.
type initializeCapables struct {
	ExperimentalAPI bool `json:"experimentalApi"`
}

// initializeResponse carries the version only in the user agent:
// "<client>/0.174.0 (Mac OS 27.2.1; arm64) ...".
type initializeResponse struct {
	UserAgent string `json:"userAgent"`
}

// model/list

type modelListParams struct {
	Cursor *string `json:"cursor,omitempty"`
}

type modelListResponse struct {
	Data       []modelEntry `json:"data"`
	NextCursor *string      `json:"nextCursor"`
}

type modelEntry struct {
	ID      string         `json:"id"`
	Hidden  bool           `json:"hidden"`
	Efforts []effortOption `json:"supportedReasoningEfforts"`
}

type effortOption struct {
	Effort string `json:"reasoningEffort"`
}

// account/read

type accountReadParams struct{}

type accountReadResponse struct {
	Account            *accountEntry `json:"account"`
	RequiresOpenaiAuth bool          `json:"requiresOpenaiAuth"`
}

type accountEntry struct {
	Type string `json:"type"`
}

// thread/start and thread/resume. Config holds dotted config keys only,
// each one in SeenConfigKeys (configkeys.go). Thread/start takes no effort
// field in 0.174.0; the effort goes on every turn/start, and in Config as
// model_reasoning_effort for a review (threadConfig).
//
// DeveloperInstructions are the session's instructions and its rendered
// preamble (section 5, step 3). Codex stores them in the rollout as a
// developer message, not as turns (P0, 50 KB accepted). They go on
// thread/start only: threadResumeParams has no such field, since whether
// Codex duplicates them when they are sent again on resume is unknown.
type threadStartParams struct {
	Cwd                   string         `json:"cwd,omitempty"`
	Model                 string         `json:"model,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
	ApprovalPolicy        string         `json:"approvalPolicy"`
	Sandbox               string         `json:"sandbox"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
}

// threadResumeParams resumes a thread. ExcludeTurns keeps the thread's
// history out of the answer: 0.174.0 says full-history hydration is
// deprecated, and the TUI draws the history from the devtools transcript
// (section 5), so the answer would only be a large line to skip.
type threadResumeParams struct {
	ThreadID       string         `json:"threadId"`
	Cwd            string         `json:"cwd,omitempty"`
	Model          string         `json:"model,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
	ApprovalPolicy string         `json:"approvalPolicy"`
	Sandbox        string         `json:"sandbox"`
	ExcludeTurns   bool           `json:"excludeTurns"`
}

// threadForkParams forks a thread: Codex copies the thread ThreadID into a
// new one, which the answer names, and the old thread stays as it was
// (section 5, Forking). It takes what threadResumeParams takes, and for
// the same reasons: the MCP servers again in Config, approvalPolicy never
// and the sandbox off, and no developerInstructions, which the copied
// history holds already. ExcludeTurns is always set: without it the
// answer carries the whole history of the thread in thread.turns, one
// line that can pass the 64 MiB bound of a line (section 5, Codex limits).
// Recorded with 0.174.0 after P0 (testdata/fork.ndjson): the answer names
// the new thread, with forkedFromId the old one and no turns, and, as
// after thread/start, thread/started and the first thread/status/changed
// come only once the first turn/start has been written.
type threadForkParams struct {
	ThreadID       string         `json:"threadId"`
	Cwd            string         `json:"cwd,omitempty"`
	Model          string         `json:"model,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
	ApprovalPolicy string         `json:"approvalPolicy"`
	Sandbox        string         `json:"sandbox"`
	ExcludeTurns   bool           `json:"excludeTurns"`
}

// threadRevertParams cuts a fork before a turn (harness.Options.Cut): Codex
// replaces the history of the thread ThreadID with the turns before
// BeforeTurnID, which it leaves out with every turn after it. It changes
// the thread's history only, not the files a turn changed. The driver
// sends it to the thread a thread/fork has just made, never to another:
// a fork keeps its source's turn ids, so the source's turn names the
// fork's copy of it, and the source stays as it was. A revert before the
// first turn leaves the fork empty. Its answer, {thread}, is not read
// (emptyResponse). thread/revert was checked against Codex 0.178.0 and
// 0.172.0, which both have it, and a cut fork ran live with 0.178.0; its
// part of the schema subset under testdata/schema/0.174.0 is cut from the
// schema 0.178.0 generates.
type threadRevertParams struct {
	ThreadID     string `json:"threadId"`
	BeforeTurnID string `json:"beforeTurnId"`
}

// threadResponse answers thread/start, thread/resume and thread/fork.
type threadResponse struct {
	Thread          threadEntry `json:"thread"`
	Model           string      `json:"model"`
	ReasoningEffort *string     `json:"reasoningEffort"`
	Cwd             string      `json:"cwd"`
}

type threadEntry struct {
	ID string `json:"id"`
}

// turn/start, turn/steer, turn/interrupt

type turnStartParams struct {
	ThreadID       string        `json:"threadId"`
	Input          []userInput   `json:"input"`
	Model          string        `json:"model,omitempty"`
	Effort         string        `json:"effort,omitempty"`
	ApprovalPolicy string        `json:"approvalPolicy"`
	SandboxPolicy  sandboxPolicy `json:"sandboxPolicy"`
}

type sandboxPolicy struct {
	Type string `json:"type"`
}

// userInput is one part of a user message: a text (with its empty list of
// UI spans, as P0 sent it) or a local image, which Codex reads by path.
type userInput struct {
	Type         string         `json:"type"`
	Text         string         `json:"text,omitempty"`
	TextElements *[]textElement `json:"text_elements,omitempty"`
	Path         string         `json:"path,omitempty"`
}

// textElement is a UI span of a text input; the driver sends none.
type textElement struct{}

type turnResponse struct {
	Turn turnEntry `json:"turn"`
}

type turnSteerParams struct {
	ThreadID       string      `json:"threadId"`
	ExpectedTurnID string      `json:"expectedTurnId"`
	Input          []userInput `json:"input"`
}

type turnSteerResponse struct {
	TurnID string `json:"turnId"`
}

type turnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type compactParams struct {
	ThreadID string `json:"threadId"`
}

// reviewStartParams starts a review of Target on the thread ThreadID.
// Delivery is always inline, the one value 0.174.0 knows: the review runs
// as a turn of the same thread, which the driver follows as it follows
// any turn, but for the execution id its turn/started names
// (Session.onTurnStarted). review/start is in 0.174.0's schema, and a
// review was recorded with 0.174.0 after P0 (testdata/review.ndjson).
type reviewStartParams struct {
	ThreadID string       `json:"threadId"`
	Target   reviewTarget `json:"target"`
	Delivery string       `json:"delivery"`
}

// reviewTarget is the union ReviewTarget, told by Type: baseBranch with
// Branch, uncommittedChanges with neither field, custom with
// Instructions. The schema's fourth kind, commit, is not used.
type reviewTarget struct {
	Type         string `json:"type"`
	Branch       string `json:"branch,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// The values of reviewStartParams.
const (
	reviewInline      = "inline"
	reviewBaseBranch  = "baseBranch"
	reviewUncommitted = "uncommittedChanges"
	reviewCustom      = "custom"
)

// reviewStartResponse answers review/start with the review's turn. Its
// reviewThreadId, the thread the review runs on, is the request's own
// with an inline delivery, so it is not read.
type reviewStartResponse struct {
	Turn turnEntry `json:"turn"`
}

// emptyResponse is the answer of turn/interrupt and thread/compact/start.
type emptyResponse struct{}

// turnEntry is a turn as turn/start, turn/started and turn/completed carry
// it; its items are not read. RootTurnID is the first turn of the chain of
// work that led to it, "" when null: a review's turn/started names its
// execution in ID and the review's own turn here (Session.onTurnStarted).
type turnEntry struct {
	ID         string     `json:"id"`
	RootTurnID string     `json:"rootTurnId"`
	Status     string     `json:"status"`
	Error      *turnError `json:"error"`
	DurationMs *int64     `json:"durationMs"`
}

type turnError struct {
	Message           string  `json:"message"`
	AdditionalDetails *string `json:"additionalDetails"`
}

// The turn statuses of 0.174.0.
const (
	turnCompleted   = "completed"
	turnInterrupted = "interrupted"
	turnFailed      = "failed"
)

// thread/list, thread/search, thread/read and thread/turns/list, which
// the lister of threads.go calls on an app-server of its own.

// threadListParams lists the threads of one cwd, or of every cwd when Cwd
// is empty. Codex resolves the symlinks of a cwd that exists and, once it
// is deleted, matches only the spelling the thread was started with (P0).
// SearchTerm filters on the title only; thread/search searches the text.
type threadListParams struct {
	Cwd        string  `json:"cwd,omitempty"`
	SearchTerm string  `json:"searchTerm,omitempty"`
	Limit      int     `json:"limit,omitempty"`
	Cursor     *string `json:"cursor,omitempty"`
}

type threadListResponse struct {
	Data       []threadInfo `json:"data"`
	NextCursor *string      `json:"nextCursor"`
}

// threadSearchParams searches the full text of every thread. SearchTerm is
// required.
type threadSearchParams struct {
	SearchTerm string  `json:"searchTerm"`
	Limit      int     `json:"limit,omitempty"`
	Cursor     *string `json:"cursor,omitempty"`
}

type threadSearchResponse struct {
	Data       []searchResult `json:"data"`
	NextCursor *string        `json:"nextCursor"`
}

type searchResult struct {
	Snippet string     `json:"snippet"`
	Thread  threadInfo `json:"thread"`
}

// threadReadParams reads a thread. IncludeTurns is always false: the
// whole history in one answer grows with the thread, past the line bound
// of a long one (0.174.0 answered a 144-turn thread of 512 KiB items
// with one line of 75.6 MB), and 0.174.0 calls it deprecated; the lister
// pages the turns with thread/turns/list instead.
type threadReadParams struct {
	ThreadID     string `json:"threadId"`
	IncludeTurns bool   `json:"includeTurns"`
}

type threadReadResponse struct {
	Thread threadInfo `json:"thread"`
}

// threadTurnsParams asks for one page of a thread's turns, oldest first
// (SortDirection "asc") or newest first ("desc", Codex's default), each with its items as ItemsView says: "full" is
// every item, the same turns and items thread/read with includeTurns
// gives (verified on 0.174.0 by comparing both on the same thread);
// "notLoaded" is the turn without its items. thread/items/list, the other
// pager the deprecation names, answers "not supported yet" on 0.174.0.
type threadTurnsParams struct {
	ThreadID      string  `json:"threadId"`
	Limit         int     `json:"limit"`
	SortDirection string  `json:"sortDirection"`
	ItemsView     string  `json:"itemsView"`
	Cursor        *string `json:"cursor,omitempty"`
}

// The values of threadTurnsParams.
const (
	sortAscending  = "asc"
	sortDescending = "desc"
	itemsFull      = "full"
	itemsNotLoaded = "notLoaded"
)

// threadTurnsResponse is one page of turns. NextCursor is null after the
// last turn.
type threadTurnsResponse struct {
	Data       []threadTurn `json:"data"`
	NextCursor *string      `json:"nextCursor"`
}

// threadInfo is a thread as thread/list, thread/search, thread/read and
// thread/started describe it. Cwd is the spelling the thread was started
// with, not the one the list asked for (P0). Name is the title the user
// gave it, Preview its first user message; the times are Unix seconds.
//
// The rest is read for the child threads a collab tool call spawns (the
// agents of agents.go). ParentThreadID is set only for such a sub-agent's
// thread, by the schema of 0.174.0: the thread that spawned it.
// AgentNickname is the random name Codex gives the sub-agent, AgentRole
// the role it was spawned with, either nil when Codex gave none. Status
// is the thread's runtime status: active while one of its turns runs.
type threadInfo struct {
	ID             string       `json:"id"`
	Cwd            string       `json:"cwd"`
	Name           *string      `json:"name"`
	Preview        string       `json:"preview"`
	CreatedAt      int64        `json:"createdAt"`
	UpdatedAt      int64        `json:"updatedAt"`
	Path           *string      `json:"path"`
	ParentThreadID *string      `json:"parentThreadId"`
	AgentNickname  *string      `json:"agentNickname"`
	AgentRole      *string      `json:"agentRole"`
	Status         threadStatus `json:"status"`
}

// threadTurn is a turn of thread/turns/list with its items. A turn that
// no app-server runs any more, its last included, reads as completed or
// interrupted (0.174.0).
type threadTurn struct {
	ID     string       `json:"id"`
	Status string       `json:"status"`
	Items  []threadItem `json:"items"`
}

// statusInProgress is the status of a turn, or of an item, that still
// runs: in thread/turns/list, a turn another app-server is running.
const statusInProgress = "inProgress"

// notifications
//
// Every notification of a thread names it, so that the driver can tell
// those of the session's own thread from those of the child threads its
// collab tool calls spawn, should they come on the same connection
// (agents.go): most in threadId, thread/started in its thread's id, and
// mcpServer/startupStatus/updated in a threadId that is null for a server
// of the whole app-server.

// threadStartedNote is thread/started: a thread the app-server has
// started or loaded, the session's own or a child's.
type threadStartedNote struct {
	Thread threadInfo `json:"thread"`
}

// turnNote is turn/started and turn/completed.
type turnNote struct {
	ThreadID string    `json:"threadId"`
	Turn     turnEntry `json:"turn"`
}

// itemNote is item/started and item/completed.
type itemNote struct {
	ThreadID string     `json:"threadId"`
	TurnID   string     `json:"turnId"`
	Item     threadItem `json:"item"`
}

// threadItem is one item of a turn, a union told by Type. The fields of
// every type the driver maps are declared together; each is read only for
// the types that have it (items.go).
type threadItem struct {
	Type string `json:"type"`
	ID   string `json:"id"`

	// Content is a list of user inputs for a userMessage and a list of
	// strings for a reasoning item, so it is decoded by type (items.go).
	Content json.RawMessage `json:"content"`
	Text    string          `json:"text"`  // agentMessage, plan
	Phase   *string         `json:"phase"` // agentMessage

	// Review is the text of a review item: for enteredReviewMode what
	// the review looks at, for exitedReviewMode the review itself.
	Review string `json:"review"`

	Summary  []string `json:"summary"`  // reasoning
	Query    string   `json:"query"`    // webSearch
	Prompt   *string  `json:"prompt"`   // collabAgentToolCall
	Model    *string  `json:"model"`    // collabAgentToolCall, subAgentActivity
	Path     string   `json:"path"`     // imageView
	Server   string   `json:"server"`   // mcpToolCall
	Tool     string   `json:"tool"`     // mcpToolCall, dynamicToolCall, collabAgentToolCall
	Status   string   `json:"status"`   // commandExecution, fileChange, mcpToolCall, dynamicToolCall, collabAgentToolCall
	Command  string   `json:"command"`  // commandExecution
	Cwd      string   `json:"cwd"`      // commandExecution
	ExitCode *int     `json:"exitCode"` // commandExecution
	Output   *string  `json:"aggregatedOutput"`
	Changes  []change `json:"changes"` // fileChange

	Arguments    json.RawMessage `json:"arguments"`    // mcpToolCall, dynamicToolCall
	Result       *mcpResult      `json:"result"`       // mcpToolCall
	CallError    *mcpError       `json:"error"`        // mcpToolCall
	ContentItems []dynamicOutput `json:"contentItems"` // dynamicToolCall
	DurationMs   *int64          `json:"durationMs"`   // commandExecution, mcpToolCall, dynamicToolCall

	// The fields of a collabAgentToolCall, the call of one of the model's
	// tools that spawn and address sub-agents (Tool: spawnAgent, wait,
	// sendInput, closeAgent, ...). SenderThreadID is the thread that
	// called it; ReceiverThreadIDs the threads it addresses, for
	// spawnAgent the new child's, and empty while the spawn has not made
	// it yet; ReasoningEffort the effort asked for a spawned agent;
	// AgentsStates the last known state of each addressed agent, by its
	// thread id.
	SenderThreadID    string                      `json:"senderThreadId"`
	ReceiverThreadIDs []string                    `json:"receiverThreadIds"`
	ReasoningEffort   *string                     `json:"reasoningEffort"`
	AgentsStates      map[string]collabAgentState `json:"agentsStates"`

	// The fields of a subAgentActivity item, which tells what became of a
	// sub-agent: Kind is started, interacted, interrupted or completed,
	// AgentThreadID the sub-agent's thread, AgentPath its place in the
	// tree of agents (/root/scout), whose last segment is its task's name.
	Kind          string `json:"kind"`
	AgentThreadID string `json:"agentThreadId"`
	AgentPath     string `json:"agentPath"`
}

// collabAgentState is the state of one agent a collab tool call
// addresses: Status is pendingInit, running, interrupted, completed,
// errored, shutdown or notFound, and Message what it said last, by the
// schema its answer once completed and its error once errored, nil when it
// has said nothing (provisional: no collab call was recorded).
type collabAgentState struct {
	Status  string  `json:"status"`
	Message *string `json:"message"`
}

// The agent states of collabAgentState whose Message is the agent's
// answer, or its error.
const (
	agentCompleted = "completed"
	agentErrored   = "errored"
)

// userInputItem is one part of a userMessage item: Text for a text, Path
// for a localImage.
type userInputItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Path string `json:"path"`
}

// change is one file of a fileChange item. For an add, Diff is the new
// content; for a delete, the old one; for an update, a unified diff.
type change struct {
	Path string     `json:"path"`
	Kind changeKind `json:"kind"`
	Diff string     `json:"diff"`
}

type changeKind struct {
	Type     string  `json:"type"`
	MovePath *string `json:"move_path"`
}

type mcpResult struct {
	Content []mcpContent `json:"content"`
}

// mcpContent is one MCP content block; only text blocks are shown.
type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpError struct {
	Message string `json:"message"`
}

type dynamicOutput struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// deltaNote is every item/*/delta: a piece of an item's text or output.
type deltaNote struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

type diffNote struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Diff     string `json:"diff"`
}

// planUpdatedNote is turn/plan/updated: the whole checklist of a turn as
// Codex's update_plan tool last wrote it, with the model's explanation of
// the change. Status is pending, inProgress or completed. Recorded with
// 0.174.0 after P0 (testdata/plan-updated.ndjson), which sent it twice in
// a turn with a null explanation. Codex offers the model its update_plan
// tool only with tools.update_plan.enabled in the thread's config
// (toolUpdatePlan); without it no turn/plan/updated comes at all.
type planUpdatedNote struct {
	ThreadID    string     `json:"threadId"`
	TurnID      string     `json:"turnId"`
	Explanation *string    `json:"explanation"`
	Plan        []planStep `json:"plan"`
}

type planStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

// compactedNote is thread/compacted: Codex has compacted the thread's
// context during this turn. 0.174.0's schema still lists it, deprecated in
// favour of the contextCompaction item, but 0.174.0 does not send it: a
// compaction asked for brings the item alone (testdata/compact.ndjson).
// The driver takes it should a version send it as well (onCompacted).
type compactedNote struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type tokenUsageNote struct {
	ThreadID   string     `json:"threadId"`
	TurnID     string     `json:"turnId"`
	TokenUsage tokenUsage `json:"tokenUsage"`
}

type tokenUsage struct {
	Total         tokenCounts `json:"total"`
	Last          tokenCounts `json:"last"`
	ContextWindow *int64      `json:"modelContextWindow"`
}

type tokenCounts struct {
	Total     int64 `json:"totalTokens"`
	Input     int64 `json:"inputTokens"`
	Cached    int64 `json:"cachedInputTokens"`
	Output    int64 `json:"outputTokens"`
	Reasoning int64 `json:"reasoningOutputTokens"`
}

type resolvedNote struct {
	RequestID json.RawMessage `json:"requestId"`
}

// fuzzySearchParams is fuzzyFileSearch, a request of the experimental
// API: the files under Roots whose paths match Query fuzzily. A search with
// the CancellationToken of one still running cancels that one, which then
// answers with no files; the driver sends none, a nil CancellationToken
// going out as null (Session.Complete). In 0.174.0's schema, and recorded
// with 0.174.0 after P0, without a thread
// (testdata/fuzzy-file-search.ndjson): an empty Query finds nothing.
type fuzzySearchParams struct {
	Query             string   `json:"query"`
	Roots             []string `json:"roots"`
	CancellationToken *string  `json:"cancellationToken"`
}

// fuzzySearchResponse answers fuzzyFileSearch: each match with the root it
// was found under, spelled as the request gave it, its path below that
// root (a directory without a trailing /), whether it is a file or a
// directory (MatchType "file" or "directory"), and its score, higher being
// better; 0.174.0 sent them best first. The file_name and indices of a match (the characters the query
// matched, for highlighting) are not read.
type fuzzySearchResponse struct {
	Files []fuzzyMatch `json:"files"`
}

type fuzzyMatch struct {
	Root      string `json:"root"`
	Path      string `json:"path"`
	MatchType string `json:"match_type"`
	Score     uint32 `json:"score"`
}

// errorNote is the error notification: a failure of the turn TurnID, after
// which the turn fails unless WillRetry says Codex retries by itself.
type errorNote struct {
	ThreadID  string     `json:"threadId"`
	TurnID    string     `json:"turnId"`
	Error     notedError `json:"error"`
	WillRetry bool       `json:"willRetry"`
}

// notedError is the error of an error notification: a turnError with
// CodexErrorInfo, Codex's own code of the failure, which the driver places
// the failure by (errorInfoClass). The code is a string ("usageLimitExceeded",
// "unauthorized") or an object of one member that names it and holds the
// HTTP status ({"responseStreamDisconnected": {"httpStatusCode": null}});
// it is taken as any JSON, so that a code of a later version tells
// nothing rather than make the notification unreadable.
type notedError struct {
	Message           string          `json:"message"`
	AdditionalDetails *string         `json:"additionalDetails"`
	CodexErrorInfo    json.RawMessage `json:"codexErrorInfo"`
}

// rateLimitsNote is account/rateLimits/updated: how much of the account's
// usage limits is used, which Codex sends after the token usage of every
// model request (recorded with 0.174.0: every scenario has some, with
// usedPercent alone moving). Primary and Secondary are the limit's two
// windows (a short and a long one), either null when the update does not
// carry it: the update is sparse, and a null keeps what an earlier one
// said (the schema's own words). RateLimitReachedType names the limit
// that is reached ("rate_limit_reached",
// "workspace_member_usage_limit_reached" and others), null while none is.
type rateLimitsNote struct {
	RateLimits rateLimitSnapshot `json:"rateLimits"`
}

type rateLimitSnapshot struct {
	LimitID              *string          `json:"limitId"`
	Primary              *rateLimitWindow `json:"primary"`
	Secondary            *rateLimitWindow `json:"secondary"`
	RateLimitReachedType *string          `json:"rateLimitReachedType"`
}

// rateLimitWindow is one window of a limit: the share of it used, in
// percent, its length in minutes and when it resets, in unix seconds;
// either of the last two null when not known.
type rateLimitWindow struct {
	UsedPercent        int    `json:"usedPercent"`
	WindowDurationMins *int64 `json:"windowDurationMins"`
	ResetsAt           *int64 `json:"resetsAt"`
}

// mcpStatusNote is mcpServer/startupStatus/updated, the state of one MCP
// server of the thread: starting, ready, failed or cancelled. P0 saw
// starting and ready only; Error is Codex's text of a failure.
type mcpStatusNote struct {
	ThreadID *string `json:"threadId"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Error    *string `json:"error"`
}

type statusNote struct {
	ThreadID string       `json:"threadId"`
	Status   threadStatus `json:"status"`
}

type threadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags"`
}

// server requests
//
// The params of every request name the thread it comes from: threadId,
// or conversationId for the approvals of the v1 protocol. A child
// thread's request comes on the session's connection as well, and waits
// for its answer there (onServerRequest).

type userInputParams struct {
	ThreadID   string          `json:"threadId"`
	TurnID     string          `json:"turnId"`
	ItemID     string          `json:"itemId"`
	Questions  []inputQuestion `json:"questions"`
	IsBlocking bool            `json:"isBlocking"`
}

type inputQuestion struct {
	ID       string        `json:"id"`
	Header   string        `json:"header"`
	Question string        `json:"question"`
	IsOther  bool          `json:"isOther"`
	IsSecret bool          `json:"isSecret"`
	Options  []inputOption `json:"options"`
}

type inputOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// userInputResponse answers item/tool/requestUserInput: for every
// question id, the chosen labels or the free text.
type userInputResponse struct {
	Answers map[string]inputAnswer `json:"answers"`
}

type inputAnswer struct {
	Answers []string `json:"answers"`
}

// commandApprovalParams is item/commandExecution/requestApproval, the one
// approval that lists its own decisions.
type commandApprovalParams struct {
	ThreadID  string            `json:"threadId"`
	TurnID    string            `json:"turnId"`
	ItemID    string            `json:"itemId"`
	Command   *string           `json:"command"`
	Reason    *string           `json:"reason"`
	Decisions []json.RawMessage `json:"availableDecisions"`
}

// fileApprovalParams is item/fileChange/requestApproval.
type fileApprovalParams struct {
	ThreadID string  `json:"threadId"`
	TurnID   string  `json:"turnId"`
	ItemID   string  `json:"itemId"`
	Reason   *string `json:"reason"`
}

// permissionsApprovalParams is item/permissions/requestApproval; the
// permissions it asks for are granted back as they are, or none.
type permissionsApprovalParams struct {
	ThreadID    string          `json:"threadId"`
	TurnID      string          `json:"turnId"`
	ItemID      string          `json:"itemId"`
	Reason      *string         `json:"reason"`
	Permissions json.RawMessage `json:"permissions"`
}

// applyPatchParams and execCommandParams are applyPatchApproval and
// execCommandApproval, the approvals of the v1 protocol.
type applyPatchParams struct {
	ConversationID string  `json:"conversationId"`
	CallID         string  `json:"callId"`
	Reason         *string `json:"reason"`
}

type execCommandParams struct {
	ConversationID string   `json:"conversationId"`
	CallID         string   `json:"callId"`
	Reason         *string  `json:"reason"`
	Command        []string `json:"command"`
}

// decisionResponse answers every approval but the permissions one.
type decisionResponse struct {
	Decision json.RawMessage `json:"decision"`
}

type permissionsResponse struct {
	Permissions json.RawMessage `json:"permissions"`
	Scope       string          `json:"scope"`
}

type elicitationParams struct {
	ThreadID   string          `json:"threadId"`
	TurnID     *string         `json:"turnId"`
	ServerName string          `json:"serverName"`
	Mode       string          `json:"mode"`
	Message    string          `json:"message"`
	Schema     json.RawMessage `json:"requestedSchema"`
	URL        string          `json:"url"`
}

type elicitationResponse struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content,omitempty"`
}
