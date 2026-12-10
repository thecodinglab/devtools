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
	methodTurnStart     = "turn/start"
	methodTurnSteer     = "turn/steer"
	methodTurnInterrupt = "turn/interrupt"
	methodCompact       = "thread/compact/start"

	noteThreadStarted      = "thread/started"
	noteThreadStatus       = "thread/status/changed"
	noteTurnStarted        = "turn/started"
	noteTurnCompleted      = "turn/completed"
	noteTurnDiff           = "turn/diff/updated"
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
	requestUserInput       = "item/tool/requestUserInput"
	requestCommandApproval = "item/commandExecution/requestApproval"
	requestFileApproval    = "item/fileChange/requestApproval"
	requestPermissions     = "item/permissions/requestApproval"
	requestApplyPatch      = "applyPatchApproval"
	requestExecCommand     = "execCommandApproval"
	requestElicitation     = "mcpServer/elicitation/request"
)

// ignoredNotes are the notifications P0 saw that the driver has no use for
// in P1 (section 4 of the plan, "Notifications to ignore"). They are
// counted like unknown frames and never fatal. mcpServer/startupStatus/
// updated is among them until P2 shows the devtools server's state.
var ignoredNotes = []string{
	"turn/moderationMetadata",
	"account/rateLimits/updated",
	"account/updated",
	"thread/readState/changed",
	"thread/settings/updated",
	"remoteControl/status/changed",
	"thread/goal/cleared",
	"deprecationNotice",
	"warning",
	"mcpServer/startupStatus/updated",
}

// The values every thread/start, thread/resume and turn/start passes
// explicitly, so that the user's own defaults change nothing (section 4,
// Permissions): no approval is asked for, and the sandbox is off.
const (
	approvalNever        = "never"
	sandboxFullAccess    = "danger-full-access" // thread/start, thread/resume: SandboxMode
	sandboxPolicyFull    = "dangerFullAccess"   // turn/start: SandboxPolicy.type
	featureUserInput     = "features.default_mode_request_user_input"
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
// in 0.174.0; the effort goes on every turn/start.
type threadStartParams struct {
	Cwd            string         `json:"cwd,omitempty"`
	Model          string         `json:"model,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
	ApprovalPolicy string         `json:"approvalPolicy"`
	Sandbox        string         `json:"sandbox"`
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

// threadResponse answers thread/start and thread/resume.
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

// emptyResponse is the answer of turn/interrupt and thread/compact/start.
type emptyResponse struct{}

// turnEntry is a turn as turn/start, turn/started and turn/completed carry
// it; its items are not read.
type turnEntry struct {
	ID         string     `json:"id"`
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

// notifications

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

	Summary  []string `json:"summary"`  // reasoning
	Query    string   `json:"query"`    // webSearch
	Prompt   *string  `json:"prompt"`   // collabAgentToolCall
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
}

// userInputItem is one part of a userMessage item.
type userInputItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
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
	TurnID string `json:"turnId"`
	ItemID string `json:"itemId"`
	Delta  string `json:"delta"`
}

type diffNote struct {
	TurnID string `json:"turnId"`
	Diff   string `json:"diff"`
}

type tokenUsageNote struct {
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

type errorNote struct {
	TurnID    string    `json:"turnId"`
	Error     turnError `json:"error"`
	WillRetry bool      `json:"willRetry"`
}

type statusNote struct {
	Status threadStatus `json:"status"`
}

type threadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags"`
}

// server requests

type userInputParams struct {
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
	TurnID    string            `json:"turnId"`
	ItemID    string            `json:"itemId"`
	Command   *string           `json:"command"`
	Reason    *string           `json:"reason"`
	Decisions []json.RawMessage `json:"availableDecisions"`
}

// fileApprovalParams is item/fileChange/requestApproval.
type fileApprovalParams struct {
	TurnID string  `json:"turnId"`
	ItemID string  `json:"itemId"`
	Reason *string `json:"reason"`
}

// permissionsApprovalParams is item/permissions/requestApproval; the
// permissions it asks for are granted back as they are, or none.
type permissionsApprovalParams struct {
	TurnID      string          `json:"turnId"`
	ItemID      string          `json:"itemId"`
	Reason      *string         `json:"reason"`
	Permissions json.RawMessage `json:"permissions"`
}

// applyPatchParams and execCommandParams are applyPatchApproval and
// execCommandApproval, the approvals of the v1 protocol.
type applyPatchParams struct {
	CallID string  `json:"callId"`
	Reason *string `json:"reason"`
}

type execCommandParams struct {
	CallID  string   `json:"callId"`
	Reason  *string  `json:"reason"`
	Command []string `json:"command"`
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
