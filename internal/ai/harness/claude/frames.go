package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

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
type apiMessage struct {
	ID      string         `json:"id"`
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
type assistantFrame struct {
	Message apiMessage `json:"message"`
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
	Version  string `json:"claude_code_version"`
	Pid      int    `json:"pid"`
	Commands []struct {
		Name         string `json:"name"`
		Description  string `json:"description"`
		ArgumentHint string `json:"argumentHint"`
	} `json:"commands"`
	Models []struct {
		Value   string   `json:"value"`
		Efforts []string `json:"supportedEffortLevels"`
	} `json:"models"`
	Account *struct {
		TokenSource  string `json:"tokenSource"`
		APIKeySource string `json:"apiKeySource"`
	} `json:"account"`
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
// token or API key source other than none.
func (r initResponse) loggedIn() bool {
	if r.Account == nil {
		return false
	}
	has := func(s string) bool { return s != "" && s != "none" }
	return has(r.Account.TokenSource) || has(r.Account.APIKeySource)
}

func (r initResponse) models() []harness.Model {
	var ms []harness.Model
	for _, m := range r.Models {
		ms = append(ms, harness.Model{ID: m.Value, Efforts: m.Efforts})
	}
	return ms
}

func (r initResponse) commands() []harness.Command {
	var cs []harness.Command
	for _, c := range r.Commands {
		cs = append(cs, harness.Command{Name: c.Name, Description: c.Description, Args: c.ArgumentHint})
	}
	return cs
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
