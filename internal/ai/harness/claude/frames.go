package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// The frames of the stream-json protocol, as Claude Code 2.1.336 writes
// them (docs/ai-p0-results.md and testdata/p0). Only the fields the driver
// reads are declared; json drops the rest while decoding, which is how a
// large field such as the originalFile of an Edit result is never kept.

// head is what every frame has: its type, and for system frames, results
// and control frames a subtype.
type head struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	// ParentToolUseID is set on the frames of a subagent (the Task tool).
	ParentToolUseID *string `json:"parent_tool_use_id"`
}

// kind names a frame for the frame counter: its type, and its subtype
// when it has one.
func (h head) kind() string {
	if h.Subtype != "" {
		return h.Type + "/" + h.Subtype
	}
	return h.Type
}

// systemInit is system/init, sent at the start of every turn.
// MCPServers is the state of every MCP server of the session, the
// injected ones among them (P0: {"name":"p0","status":"connected",
// "source":"dynamic"}).
type systemInit struct {
	SessionID  string      `json:"session_id"`
	Cwd        string      `json:"cwd"`
	Model      string      `json:"model"`
	Version    string      `json:"claude_code_version"`
	MCPServers []mcpStatus `json:"mcp_servers"`
}

// mcpStatus is one server of system/init's mcp_servers. Status is
// "connected" once the server answered initialize and "pending" while it
// starts; P0 saw only connected. Claude Code's other states for a server
// that did not come up ("failed", "needs-auth") are taken from its SDK
// types and are provisional.
type mcpStatus struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// streamFrame is a stream_event: one raw Messages API event.
type streamFrame struct {
	Event        streamEvent `json:"event"`
	APIMessageID string      `json:"api_message_id"`
}

type streamEvent struct {
	Type         string        `json:"type"`
	Index        int           `json:"index"`
	Message      *apiMessage   `json:"message"`       // message_start
	ContentBlock *contentBlock `json:"content_block"` // content_block_start
	Delta        *streamDelta  `json:"delta"`         // content_block_delta, message_delta
	Usage        *apiUsage     `json:"usage"`         // message_delta
}

// streamDelta is the delta of a content_block_delta (Type text_delta,
// thinking_delta, input_json_delta, signature_delta) or of a message_delta
// (StopReason, null when the stream was cut).
type streamDelta struct {
	Type       string  `json:"type"`
	Text       string  `json:"text"`
	Thinking   string  `json:"thinking"`
	StopReason *string `json:"stop_reason"`
}

// apiMessage is the message of an assistant frame or of message_start.
// Model is "<synthetic>" (syntheticModel) for a message claude wrote
// itself, without a model call.
type apiMessage struct {
	ID      string         `json:"id"`
	Model   string         `json:"model"`
	Content []contentBlock `json:"content"`
	Usage   *apiUsage      `json:"usage"`
}

// contentBlock is one block of an assistant message: text, thinking (whose
// text arrives empty, with only a signature) or tool_use.
type contentBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
}

type apiUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	OutputTokensDetails      *struct {
		ThinkingTokens int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

// context is what the message took of the context window.
func (u apiUsage) context() int64 {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens + u.OutputTokens
}

// assistantFrame carries one finished content block of a message.
// IsAPIError marks the synthetic message (model <synthetic>, never
// streamed) claude writes with the error of a request that failed, such
// as a 529 after its retries ran out; it carries claude's category of the
// failure in Error ("server_error" for that 529), the HTTP status in
// APIErrorStatus and the API's error type in APIErrorType
// ("overloaded_error"), as testdata/api-error.ndjson recorded them with
// 2.1.336 (errClass).
type assistantFrame struct {
	Message        apiMessage      `json:"message"`
	IsAPIError     bool            `json:"is_api_error_message"`
	Error          json.RawMessage `json:"error"`
	APIErrorStatus json.RawMessage `json:"api_error_status"`
	APIErrorType   json.RawMessage `json:"api_error_type"`
}

// class places the failure of claude's synthetic error message. The
// fields are taken as any JSON, so that a shape other than the recorded
// one tells nothing rather than make the frame unreadable.
func (f assistantFrame) class() harness.ErrClass {
	var category, apiType string
	var status int
	json.Unmarshal(f.Error, &category)
	json.Unmarshal(f.APIErrorStatus, &status)
	json.Unmarshal(f.APIErrorType, &apiType)
	return errClass(category, status, apiType)
}

// userFrame is a user message as claude writes it: the echo of one of the
// driver's (IsReplay), the result of a tool call (tool_result blocks, with
// the structured result at the top level as ToolUseResult), or the
// synthetic "[Request interrupted by user]" after an interrupt.
type userFrame struct {
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	IsReplay      bool            `json:"isReplay"`
	ToolUseResult json.RawMessage `json:"tool_use_result"`
}

// toolResult is a tool_result block. Content is a string or a list of
// blocks.
type toolResult struct {
	Type      string          `json:"type"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// toolResults returns the tool_result blocks of a user message's content;
// a content that is a plain string has none.
func toolResults(content json.RawMessage) []toolResult {
	var blocks []toolResult
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	out := blocks[:0]
	for _, b := range blocks {
		if b.Type == "tool_result" {
			out = append(out, b)
		}
	}
	return out
}

// contentText returns the text of a tool result's content: the string
// itself, or the text blocks joined by newlines; a content with no text
// (a ToolSearch tool_reference) is given as its JSON.
func contentText(content json.RawMessage) string {
	if len(content) == 0 || string(content) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) == nil {
		var texts []string
		for _, b := range blocks {
			if b.Type == "text" {
				texts = append(texts, b.Text)
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, "\n")
		}
	}
	return compactJSON(content)
}

// resultFrame ends a turn. UserMessageUUIDs lists the user messages it
// covers; it is null when the client gave the messages no uuid, which the
// driver never does but the older recordings did.
type resultFrame struct {
	Subtype          string               `json:"subtype"`
	IsError          bool                 `json:"is_error"`
	TerminalReason   string               `json:"terminal_reason"`
	UserMessageUUIDs []string             `json:"user_message_uuids"`
	Result           string               `json:"result"`
	Errors           []string             `json:"errors"`
	DurationMS       int64                `json:"duration_ms"`
	TotalCostUSD     *float64             `json:"total_cost_usd"`
	Usage            *apiUsage            `json:"usage"`
	ModelUsage       map[string]modelCost `json:"modelUsage"`
	SinceLastResult  map[string]modelCost `json:"model_usage_since_last_result"`
	// APIErrorStatus is the HTTP status of the request that failed a turn
	// with terminal_reason api_error (529 in testdata/api-error.ndjson),
	// taken as any JSON.
	APIErrorStatus json.RawMessage `json:"api_error_status"`
	// Origin is set on the result of a turn claude started by itself
	// rather than for a message of the driver's: Kind "task-notification"
	// for the turn that takes in the end of a background agent (recorded
	// with 2.1.336, claude -p). Such a result lists no user_message_uuids,
	// null like those of the older recordings.
	Origin *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
}

// originNotification is the origin kind of a turn claude starts by itself
// to take in a background task's end.
const originNotification = "task-notification"

// selfStarted reports whether the result ends a turn claude started by
// itself: such a turn runs no message of the driver's.
func (r resultFrame) selfStarted() bool {
	return r.Origin != nil && r.Origin.Kind == originNotification
}

// taskFrame is one of the system frames claude sends about its tasks: a
// subagent of the Agent (or Task) tool, a Workflow run, or a Bash command
// it runs as a task. They carry no parent_tool_use_id; TaskID names the
// task (for an agent, its agentId; for a workflow, the taskId of the
// Workflow call's result, not its runId) and ToolUseID the call that
// started it, on every frame but task_updated. The subtypes, as Claude
// Code 2.1.336 sends them (recorded with claude -p, the SDK schema of its
// bundle for the rest):
//
//   - task_started{task_id, tool_use_id, task_type, is_backgrounded,
//     description, subagent_type, workflow_name}, which can come before
//     the result of the call that launched the task;
//   - task_progress{task_id, tool_use_id, usage{total_tokens, tool_uses,
//     duration_ms}, last_tool_name, summary};
//   - task_updated{task_id, patch{status, error}}, status one of pending,
//     running, completed, failed, killed, paused;
//   - task_notification{task_id, tool_use_id, status, summary, usage},
//     status completed, failed or stopped, once the task has ended.
//
// A task_started also carries awaited, set when the call that started the
// agent waits for its end (Claude Code 2.1.332), and comes again for an
// agent that a SendMessage call resumes (agents.go).
//
// TaskType is local_agent for an agent, local_workflow for a workflow
// and local_bash for a command (testdata/steer-plain-during-tool.ndjson);
// only task_started and background_tasks_changed carry it.
type taskFrame struct {
	TaskID         string     `json:"task_id"`
	ToolUseID      string     `json:"tool_use_id"`
	TaskType       string     `json:"task_type"`
	IsBackgrounded *bool      `json:"is_backgrounded"`
	Awaited        bool       `json:"awaited"`
	WorkflowName   string     `json:"workflow_name"`
	Status         string     `json:"status"`
	Summary        string     `json:"summary"`
	LastToolName   string     `json:"last_tool_name"`
	Usage          *taskUsage `json:"usage"`
	Patch          *struct {
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
	} `json:"patch"`
}

// taskUsage is what a task used so far, or in all once it has ended.
type taskUsage struct {
	TotalTokens int64 `json:"total_tokens"`
	ToolUses    int   `json:"tool_uses"`
	DurationMS  int64 `json:"duration_ms"`
}

// The task types of the tasks a subagent item shows.
const (
	taskAgent    = "local_agent"
	taskWorkflow = "local_workflow"
)

// agentInput is the input of the Agent tool (Task in older versions and in
// system/init's tool list): the task in a few words, the prompt, the type
// of agent and, optionally, a model. The input also takes effort,
// run_in_background and isolation, which a card does not show.
type agentInput struct {
	Description  string `json:"description"`
	Prompt       string `json:"prompt"`
	SubagentType string `json:"subagent_type"`
	Model        string `json:"model"`
}

// workflowInput is the input of the Workflow tool: the script of the run,
// whose exported meta names the workflow. Name is read too, should a
// version name a stored workflow instead of passing its script.
type workflowInput struct {
	Script string `json:"script"`
	Name   string `json:"name"`
}

// agentResult is the tool_use_result of an Agent or a Workflow call, its
// structured result (camelCase, in the stream and on disk alike):
//
//   - an agent that ran to its end before the call returned (status
//     "completed"): agentId, content (its answer as text blocks),
//     totalTokens, totalToolUseCount, totalDurationMs and more;
//   - an agent launched in the background (status "async_launched", the
//     default in 2.1.336): agentId and resolvedModel, and the agent runs
//     on, its end told by task frames;
//   - a workflow, always launched (status "async_launched"): runId
//     ("wf_..."), taskId and workflowName.
type agentResult struct {
	Status            string          `json:"status"`
	AgentID           string          `json:"agentId"`
	ResolvedModel     string          `json:"resolvedModel"`
	Content           json.RawMessage `json:"content"`
	TotalTokens       int64           `json:"totalTokens"`
	TotalToolUseCount int             `json:"totalToolUseCount"`
	TotalDurationMS   int64           `json:"totalDurationMs"`
	RunID             string          `json:"runId"`
	TaskID            string          `json:"taskId"`
	WorkflowName      string          `json:"workflowName"`
}

// The statuses of an agentResult.
const (
	agentCompleted = "completed"
	agentLaunched  = "async_launched"
)

// resumeResult is the tool_use_result of a SendMessage call, cut to what
// tells that it resumed an agent and waited for its end (Claude Code
// 2.1.332): inlineHandback, the agent's report as content blocks, which
// stored marks as read from its saved transcript, the agent not resumed.
type resumeResult struct {
	InlineHandback *struct {
		Content json.RawMessage `json:"content"`
		Stored  bool            `json:"stored"`
	} `json:"inlineHandback"`
}

// modelCost is one model's entry in a result's modelUsage.
type modelCost struct {
	InputTokens              int64    `json:"inputTokens"`
	OutputTokens             int64    `json:"outputTokens"`
	CacheReadInputTokens     int64    `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64    `json:"cacheCreationInputTokens"`
	ThinkingTokens           int64    `json:"thinkingTokens"`
	CostUSD                  *float64 `json:"costUSD"`
	ContextWindow            int64    `json:"contextWindow"`
}

// lifecycleFrame is command_lifecycle: the state of one user message,
// queued, started, completed or cancelled.
type lifecycleFrame struct {
	CommandUUID string `json:"command_uuid"`
	State       string `json:"state"`
}

// progressFrame is tool_progress, a heartbeat every 30 s while a tool
// runs. For an MCP call ToolUseID is "<id>-heartbeat-<n>" and
// ParentToolUseID the call's id.
type progressFrame struct {
	ToolUseID       string  `json:"tool_use_id"`
	ParentToolUseID string  `json:"parent_tool_use_id"`
	Elapsed         float64 `json:"elapsed_time_seconds"`
}

// apiRetryFrame is system/api_retry: a request to the model's API failed
// with an error claude retries by itself after RetryDelayMS. Attempt is the
// retry about to be made, from 1, of at most MaxRetries; ErrorStatus is
// the HTTP status, null for a connection error without a response; Error
// is claude's category of the failure ("rate_limit" and the like), a
// string in the bundle's own frames and taken as any JSON here. The shape
// is the SDK schema of the 2.1.336 bundle; no retry happened in P0, so it
// is provisional.
type apiRetryFrame struct {
	Attempt      int             `json:"attempt"`
	MaxRetries   int             `json:"max_retries"`
	RetryDelayMS int64           `json:"retry_delay_ms"`
	ErrorStatus  *int            `json:"error_status"`
	Error        json.RawMessage `json:"error"`
}

// text returns what the notice of a retry says: the error's category and
// the HTTP status, when claude gave them.
func (f apiRetryFrame) text() string {
	var parts []string
	if e := contentText(f.Error); e != "" {
		parts = append(parts, e)
	}
	if f.ErrorStatus != nil {
		parts = append(parts, fmt.Sprintf("HTTP %d", *f.ErrorStatus))
	}
	return strings.Join(parts, ", ")
}

// class places the failure a retry is about by claude's category and the
// HTTP status, ErrOther when neither tells.
func (f apiRetryFrame) class() harness.ErrClass {
	var category string
	json.Unmarshal(f.Error, &category) // a category that is no string tells nothing
	status := 0
	if f.ErrorStatus != nil {
		status = *f.ErrorStatus
	}
	return errClass(category, status, "")
}

// errClass places a failed request by what claude reports of it: the
// category of its synthetic error message or of a retry (error, which the
// 2.1.336 bundle's SDK schema spells authentication_failed,
// billing_error, rate_limit, invalid_request, server_error, unknown or
// max_output_tokens), the HTTP status the API answered, and the API's
// own error type (overloaded_error). A category that tells nothing of
// the kind (server_error, unknown, invalid_request) leaves it to the
// status and the type; the caller falls back to the words of the error
// (harness.ClassifyText) when this answers ErrOther, which is how "prompt
// is too long", an invalid_request, is told a context failure.
func errClass(category string, status int, apiType string) harness.ErrClass {
	switch category {
	case "authentication_failed":
		return harness.ErrAuth
	case "rate_limit", "billing_error":
		return harness.ErrLimit
	}
	if apiType == "overloaded_error" {
		return harness.ErrOverloaded
	}
	return harness.ClassifyStatus(status)
}

// rateLimitFrame is rate_limit_event: how much of the account's usage
// limit is used, which claude sends when it changes (a claude.ai login;
// an API key has no such limit). None is recorded yet, so the shape is
// provisional, read from the SDK types of Claude Code (SDKRateLimitInfo)
// and the descriptions in the 2.1.353 bundle: Status is allowed,
// allowed_warning once past a warning threshold, or rejected while
// requests are refused; Utilization the share of the limiting window
// used, a fraction usually from 0 to 1 (more when usage runs past the
// limit); ResetsAt the window's reset in unix seconds; RateLimitType the
// window, five_hour, seven_day, seven_day_opus, seven_day_sonnet or
// overage. Every field may be missing, and a missing one is unknown.
type rateLimitFrame struct {
	Info *struct {
		Status        string   `json:"status"`
		ResetsAt      *float64 `json:"resetsAt"`
		RateLimitType string   `json:"rateLimitType"`
		Utilization   *float64 `json:"utilization"`
	} `json:"rate_limit_info"`
}

// limit is the normalized limit of the frame, and false when it carries
// no rate_limit_info.
func (f rateLimitFrame) limit() (harness.Limit, bool) {
	i := f.Info
	if i == nil {
		return harness.Limit{}, false
	}
	l := harness.Limit{
		Reached: i.Status == "rejected",
		Warning: i.Status == "allowed_warning",
		Name:    i.RateLimitType,
		Window:  limitWindows[i.RateLimitType],
	}
	if u := i.Utilization; u != nil && *u > 0 {
		l.UsedPercent = int(min(*u*100+0.5, 1000))
	}
	if r := i.ResetsAt; r != nil && *r > 0 && *r < 1<<40 {
		l.ResetsAt = time.Unix(int64(*r), 0).UTC()
	}
	return l, true
}

// limitWindows are the lengths of the windows rateLimitType names.
var limitWindows = map[string]time.Duration{
	"five_hour":        5 * time.Hour,
	"seven_day":        7 * 24 * time.Hour,
	"seven_day_opus":   7 * 24 * time.Hour,
	"seven_day_sonnet": 7 * 24 * time.Hour,
}

// statusFrame is system/status: what claude is doing between messages.
// Status is "requesting", "compacting" or null; the driver reads only the
// compaction: "compacting" comes when one starts, and again every 30 s
// while it runs, and the status after it carries CompactResult, "success"
// or "failed", with CompactError on a failure. A success comes before
// the system/init and the compact_boundary that follow it (recorded live
// with 2.1.336, testdata/compact.ndjson).
type statusFrame struct {
	UUID          string  `json:"uuid"`
	Status        *string `json:"status"`
	CompactResult string  `json:"compact_result"`
	CompactError  string  `json:"compact_error"`
}

// compactBoundaryFrame is system/compact_boundary: claude has compacted
// its context, and the messages before the boundary are now a summary.
// CompactMetadata.Trigger is "manual" (/compact) or "auto", PreTokens the
// tokens of the context before it. The bundle's SDK schema of 2.1.336
// requires both and adds optional fields the driver does not read
// (post_tokens, duration_ms and others); P0 recorded no compaction, so the
// shape is provisional.
type compactBoundaryFrame struct {
	UUID            string `json:"uuid"`
	CompactMetadata struct {
		Trigger   string `json:"trigger"`
		PreTokens int64  `json:"pre_tokens"`
	} `json:"compact_metadata"`
}

// todoInput is the input of TodoWrite: the whole todo list as it stands
// after the call, each entry with its imperative form (Content), its
// status (pending, in_progress, completed) and its present continuous
// form (ActiveForm), which claude shows while the entry is in progress.
// The shape is the tool's schema in the 2.1.336 bundle; P0 recorded no
// TodoWrite, so it is provisional.
type todoInput struct {
	Todos []struct {
		Content    string `json:"content"`
		Status     string `json:"status"`
		ActiveForm string `json:"activeForm"`
	} `json:"todos"`
}

// taskInput is the input of TaskCreate and TaskUpdate, the task tools
// that claude 2.1.336 offers instead of TodoWrite unless
// CLAUDE_CODE_ENABLE_TASKS is false, and to a current model only with
// CLAUDE_CODE_ENABLE_TODO_TOOLS true (Env). TaskCreate{subject, description,
// activeForm, metadata} adds one task, pending, whose id only its result
// gives; TaskUpdate{taskId, subject, description, activeForm, status,
// owner, addBlocks, addBlockedBy, metadata} changes one, and its status
// "deleted" removes it. The driver reads the fields a checklist shows. The
// shapes are the tools' schemas in the 2.1.336 bundle, as
// testdata/task-tools.ndjson recorded them.
type taskInput struct {
	Subject    *string `json:"subject"`
	ActiveForm *string `json:"activeForm"`
	TaskID     string  `json:"taskId"`
	Status     *string `json:"status"`
}

// taskResult is the tool_use_result of TaskCreate, {task:{id, subject,
// description}}, and of TaskUpdate, {success, taskId, updatedFields,
// error, statusChange}. A TaskUpdate claude could not apply (no such
// task, a TaskCompleted hook that blocked it) is no error result: its
// success is false, and its text is the error.
type taskResult struct {
	Task *struct {
		ID string `json:"id"`
	} `json:"task"`
	Success *bool `json:"success"`
}

// fileSuggestions is the answer to file_suggestions{query}: the paths
// claude's @ typeahead offers for the query, ranked best first, each
// relative to Cwd or absolute (a file under claude's config directory),
// a directory ending in a separator. Cwd is the directory the index was
// built for, as claude spells it (/private/tmp for a /tmp); older versions
// leave it out. Score is optional in the schema, and claude's print mode
// leaves it out, so the order of the list is the ranking. While claude
// still builds its index the list is empty. The shape is the SDK schema
// of the 2.1.336 bundle, and a recording of 2.1.336 without a model turn
// (testdata/file-suggestions.ndjson) bore it out for relative paths; an
// absolute path was not seen.
type fileSuggestions struct {
	Suggestions []struct {
		Path string `json:"path"`
	} `json:"suggestions"`
	Cwd string `json:"cwd"`
}

// controlRequestFrame is a request claude sends the driver.
type controlRequestFrame struct {
	RequestID string         `json:"request_id"`
	Request   controlRequest `json:"request"`
}

// controlRequest is the body of a control_request from claude:
// can_use_tool (AskUserQuestion with RequiresUserInteraction, or an
// approval), elicitation, or a subtype the driver does not serve.
type controlRequest struct {
	Subtype                 string          `json:"subtype"`
	ToolName                string          `json:"tool_name"`
	DisplayName             string          `json:"display_name"`
	Input                   json.RawMessage `json:"input"`
	ToolUseID               string          `json:"tool_use_id"`
	RequiresUserInteraction bool            `json:"requires_user_interaction"`
	Description             string          `json:"description"`

	// The fields of an approval beyond the tool's call: why claude asks,
	// in its words (decision_reason: under bypass, the check that would
	// not let the call through), and the agent that asks when a subagent
	// does (agent_id, the id an Agent call's result names).
	DecisionReason string `json:"decision_reason"`
	AgentID        string `json:"agent_id"`

	// The fields of an MCP elicitation. No elicitation arrived in P0, so
	// these follow the MCP elicitation request and are provisional.
	// Message is raw because other subtypes (mcp_message) carry an
	// object under the same key; text reads it as an elicitation's.
	ServerName      string          `json:"mcp_server_name"`
	Message         json.RawMessage `json:"message"`
	RequestedSchema json.RawMessage `json:"requested_schema"`
}

// text returns the message of an elicitation: a string, or its JSON when
// it is not one.
func (r controlRequest) text() string {
	var s string
	if json.Unmarshal(r.Message, &s) == nil {
		return s
	}
	return compactJSON(r.Message)
}

// controlResponseFrame answers a control_request of the driver's.
type controlResponseFrame struct {
	Type     string          `json:"type"`
	Response controlResponse `json:"response"`
}

type controlResponse struct {
	Subtype   string          `json:"subtype"` // success or error
	RequestID string          `json:"request_id"`
	Response  json.RawMessage `json:"response"`
	Error     string          `json:"error"`
}

// cancelFrame is control_cancel_request: claude withdraws one of its
// requests.
type cancelFrame struct {
	RequestID string `json:"request_id"`
}

// initResponse is the answer to initialize.
type initResponse struct {
	Version  string         `json:"claude_code_version"`
	Pid      int            `json:"pid"`
	Commands []commandFrame `json:"commands"`
	Models   []struct {
		Value   string   `json:"value"`
		Efforts []string `json:"supportedEffortLevels"`
	} `json:"models"`
	Account *initAccount `json:"account"`
}

// initAccount is the account of the answer to initialize. An API key or a
// token (apiKeyHelper, an environment variable) names its source; a
// claude.ai login (Claude Code 2.1.348) names none, only the account's
// email, organization and subscription, so those count as well. Only
// whether they are set is read: the values never leave the driver.
type initAccount struct {
	TokenSource      string `json:"tokenSource"`
	APIKeySource     string `json:"apiKeySource"`
	Email            string `json:"email"`
	SubscriptionType string `json:"subscriptionType"`
}

// parseInitialize reads the answer to initialize.
func parseInitialize(r controlResponse) (initResponse, error) {
	if r.Subtype != "success" {
		return initResponse{}, fmt.Errorf("claude: initialize failed: %s", r.Error)
	}
	var init initResponse
	if err := json.Unmarshal(r.Response, &init); err != nil {
		return initResponse{}, fmt.Errorf("claude: the answer to initialize: %w", err)
	}
	if init.Version == "" {
		return initResponse{}, fmt.Errorf("claude: the answer to initialize carries no claude_code_version")
	}
	return init, nil
}

// loggedIn reports whether claude has a credential: an account with a
// token or API key source other than none, or the email or subscription
// of a claude.ai login (initAccount).
func (r initResponse) loggedIn() bool {
	a := r.Account
	if a == nil {
		return false
	}
	has := func(s string) bool { return s != "" && s != "none" }
	return has(a.TokenSource) || has(a.APIKeySource) || a.Email != "" || a.SubscriptionType != ""
}

func (r initResponse) models() []harness.Model {
	var ms []harness.Model
	for _, m := range r.Models {
		ms = append(ms, harness.Model{ID: m.Value, Efforts: m.Efforts})
	}
	return ms
}

func (r initResponse) commands() []harness.Command { return toCommands(r.Commands) }

// commandFrame is one of claude's slash commands, as the answer to
// initialize and system/commands_changed list them. They carry more
// (aliases, builtin, descriptionEnding) that the driver does not read.
type commandFrame struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	ArgumentHint string `json:"argumentHint"`
}

// commandsChangedFrame is system/commands_changed: claude's whole list of
// slash commands anew, not a change to the last one. Claude Code 2.1.336
// sends it with the first message, after the answer to initialize, with
// the commands the MCP servers added since (P0 recorded 48 commands in the
// answer and 54 in the frame, the six new ones prompts of an MCP server).
type commandsChangedFrame struct {
	Commands []commandFrame `json:"commands"`
}

// toCommands turns claude's commands into the harness's, cut to the
// bounds of harness.CutCommands: the list goes into the session's info,
// which every snapshot carries, and a list of any size claude sends within
// a line must not make the snapshot too large for the wire.
func toCommands(fs []commandFrame) []harness.Command {
	var cs []harness.Command
	for _, c := range fs[:min(len(fs), harness.MaxCommands)] {
		cs = append(cs, harness.Command{Name: c.Name, Description: c.Description, Args: c.ArgumentHint})
	}
	return harness.CutCommands(cs)
}

// The frames the driver writes.

// userLine is a user message. The driver always sets UUID, so claude's
// command_lifecycle frames and result.user_message_uuids name it; Priority
// "now" ends the running turn at its next safe point (P0).
type userLine struct {
	Type            string      `json:"type"`
	Message         userMessage `json:"message"`
	ParentToolUseID *string     `json:"parent_tool_use_id"`
	SessionID       string      `json:"session_id"`
	UUID            string      `json:"uuid"`
	Priority        string      `json:"priority,omitempty"`
}

type userMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // a string, or blocks when there are images
}

type imageBlock struct {
	Type   string      `json:"type"`
	Source imageSource `json:"source"`
}

type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"` // base64 by encoding/json
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// encodeUser returns the line of a user message: plain text as a string
// content, as claude's own clients send it; with images, the images as
// base64 blocks before the text.
func encodeUser(uuid string, in harness.Input, priority string) ([]byte, error) {
	var content any = in.Text
	if len(in.Images) > 0 {
		var blocks []any
		for _, im := range in.Images {
			blocks = append(blocks, imageBlock{Type: "image", Source: imageSource{Type: "base64", MediaType: im.MediaType, Data: im.Data}})
		}
		if in.Text != "" {
			blocks = append(blocks, textBlock{Type: "text", Text: in.Text})
		}
		content = blocks
	}
	return marshalLine(userLine{
		Type:     "user",
		Message:  userMessage{Role: "user", Content: content},
		UUID:     uuid,
		Priority: priority,
	})
}

// controlRequestLine returns a control_request of the driver's: the
// subtype and the fields of the request body.
func controlRequestLine(id, subtype string, fields map[string]any) ([]byte, error) {
	body := map[string]any{"subtype": subtype}
	for k, v := range fields {
		body[k] = v
	}
	return marshalLine(map[string]any{"type": "control_request", "request_id": id, "request": body})
}

// controlResponseLine answers one of claude's requests with success and
// the body.
func controlResponseLine(id string, body any) ([]byte, error) {
	return marshalLine(map[string]any{
		"type":     "control_response",
		"response": map[string]any{"subtype": "success", "request_id": id, "response": body},
	})
}

// controlErrorLine answers one of claude's requests with an error, so that
// claude does not wait for a request the driver does not serve.
func controlErrorLine(id, msg string) ([]byte, error) {
	return marshalLine(map[string]any{
		"type":     "control_response",
		"response": map[string]any{"subtype": "error", "request_id": id, "error": msg},
	})
}

// marshalLine encodes v as one NDJSON line, newline included, without
// escaping <, > and &.
func marshalLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// compactJSON returns raw without insignificant space, or raw as it is
// when it is not JSON.
func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return string(raw)
	}
	return buf.String()
}
