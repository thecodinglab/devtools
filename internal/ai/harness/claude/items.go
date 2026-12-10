package claude

import (
	"encoding/json"
	"fmt"
	"strings"

	"devtools/internal/ai/harness"
)

// How claude's content maps to items (section 4 of the plan, "Claude"):
//
//   - the text blocks of one assistant message are one agent item whose id
//     is the message id; its thinking blocks are one reasoning item,
//     "<message id>/thinking". Thinking arrives with empty text and only a
//     signature, so a reasoning item may stay empty.
//   - every tool_use block is one item whose id is the tool_use id: Bash
//     a command, Edit and Write a file_change, mcp__<server>__<tool> an
//     mcp item, anything else a tool item. Its tool_result, with the
//     structured tool_use_result at the top level of the same user frame,
//     ends it.

// reasoningID returns the id of the reasoning item of a message.
func reasoningID(msgID string) string { return msgID + "/thinking" }

// textSeparator joins the text blocks of one message into its agent item.
const textSeparator = "\n\n"

// toolItem returns the running item of a tool_use block that has just
// started; its input may still be empty.
func toolItem(turnID string, b contentBlock) harness.Item {
	it := harness.Item{ID: b.ID, Turn: turnID, State: harness.ItemRunning}
	switch {
	case b.Name == "Bash":
		it.Type = harness.ItemCommand
	case b.Name == "Edit" || b.Name == "Write":
		it.Type = harness.ItemFileChange
	case strings.HasPrefix(b.Name, "mcp__"):
		it.Type = harness.ItemMCP
		it.Server, it.Tool = mcpName(b.Name)
	default:
		it.Type = harness.ItemTool
		it.Tool = b.Name
	}
	fillInput(&it, b.Name, b.Input)
	return it
}

// mcpName splits mcp__<server>__<tool>; a server name holds no "__".
func mcpName(name string) (server, tool string) {
	rest := strings.TrimPrefix(name, "mcp__")
	server, tool, ok := strings.Cut(rest, "__")
	if !ok {
		return rest, ""
	}
	return server, tool
}

// fillInput sets what an item shows of its tool's input, once the
// assistant frame has brought it whole. name is the tool's name.
func fillInput(it *harness.Item, name string, input json.RawMessage) {
	if len(input) == 0 || string(input) == "{}" {
		return
	}
	switch it.Type {
	case harness.ItemCommand:
		var in struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(input, &in) == nil {
			it.Command = in.Command
		}
	case harness.ItemFileChange:
		var in struct {
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal(input, &in) == nil && in.FilePath != "" {
			// An Edit updates a file. A Write creates or replaces one,
			// which only its result tells; until then its Op is empty.
			op := harness.FileOp("")
			if name == "Edit" {
				op = harness.FileUpdate
			}
			it.Files = []harness.File{{Path: in.FilePath, Op: op}}
		}
	default:
		it.Input = compactJSON(input)
	}
}

// fileResult is the tool_use_result of Edit and Write. originalFile, which
// can be the whole file, is not declared, so decoding drops it.
type fileResult struct {
	Type            string  `json:"type"` // Write: create or update; Edit: none
	FilePath        string  `json:"filePath"`
	Content         string  `json:"content"`
	StructuredPatch []hunk  `json:"structuredPatch"`
	OldString       *string `json:"oldString"` // set by Edit only
}

// hunk is one hunk of a structuredPatch; Lines are unified-diff lines
// starting with " ", "-" or "+".
type hunk struct {
	OldStart int      `json:"oldStart"`
	OldLines int      `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines int      `json:"newLines"`
	Lines    []string `json:"lines"`
}

// bashResult is the tool_use_result of Bash.
type bashResult struct {
	Stdout      string `json:"stdout"`
	Stderr      string `json:"stderr"`
	Interrupted bool   `json:"interrupted"`
}

// finishTool ends a tool item with its result. interrupting is set when
// the driver has asked to interrupt the turn: claude then ends the running
// tool with an error result ("The user doesn't want to proceed ..."),
// which is an interruption, not a failure.
func finishTool(it harness.Item, r toolResult, structured json.RawMessage, interrupting bool) harness.Item {
	text := contentText(r.Content)
	// An error's tool_use_result is a plain string ("User rejected tool
	// use", "Error: MCP server ... timed out"); the structured results
	// below are objects.
	var plain string
	isString := json.Unmarshal(structured, &plain) == nil
	if text == "" {
		text = plain
	}
	it.State = harness.ItemDone
	switch it.Type {
	case harness.ItemCommand:
		var b bashResult
		if !isString && len(structured) > 0 && json.Unmarshal(structured, &b) == nil {
			it.Output = joinOutput(b.Stdout, b.Stderr)
			if b.Interrupted {
				it.State = harness.ItemInterrupted
			}
		} else {
			it.Output = text
		}
	case harness.ItemFileChange:
		var f fileResult
		if !isString && len(structured) > 0 && json.Unmarshal(structured, &f) == nil {
			it.Files = []harness.File{fileOf(f, it.Files)}
		}
	case harness.ItemMCP, harness.ItemTool:
		if !r.IsError {
			it.Result = text
		}
	}
	if r.IsError {
		it.Err = text
		if it.State == harness.ItemDone {
			it.State = harness.ItemFailed
		}
	}
	if interrupting && it.State == harness.ItemFailed {
		it.State = harness.ItemInterrupted
	}
	return it
}

// joinOutput puts stderr after stdout, on a line of its own.
func joinOutput(stdout, stderr string) string {
	switch {
	case stderr == "":
		return stdout
	case stdout == "":
		return stderr
	case strings.HasSuffix(stdout, "\n"):
		return stdout + stderr
	}
	return stdout + "\n" + stderr
}

// fileOf returns the File of an Edit or Write result. A created file is
// all additions; an update is its hunks. had is what the input gave, for
// the path when the result lacks one.
func fileOf(f fileResult, had []harness.File) harness.File {
	file := harness.File{Path: f.FilePath, Op: harness.FileUpdate}
	if file.Path == "" && len(had) > 0 {
		file.Path = had[0].Path
	}
	switch {
	case f.Type == "create":
		file.Op = harness.FileAdd
		file.Diff = createDiff(f.Content)
	default:
		file.Diff = hunksDiff(f.StructuredPatch)
	}
	return file
}

// hunksDiff renders structuredPatch hunks as a unified diff without file
// headers: the item's File carries the path.
func hunksDiff(hs []hunk) string {
	var b strings.Builder
	for _, h := range hs {
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		for _, l := range h.Lines {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// createDiff renders the content of a created file as one hunk of
// additions.
func createDiff(content string) string {
	if content == "" {
		return ""
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, l := range lines {
		b.WriteByte('+')
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// question is one question of AskUserQuestion's input.
type question struct {
	Question    string `json:"question"`
	Header      string `json:"header"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// askQuestions reads the questions of AskUserQuestion's input. A question's
// id is its text: claude keys the answers by question text (P0), so the
// text names it on both sides.
func askQuestions(input json.RawMessage) ([]harness.Question, error) {
	var in struct {
		Questions []question `json:"questions"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	var qs []harness.Question
	for _, q := range in.Questions {
		hq := harness.Question{
			ID: q.Question, Header: q.Header, Text: q.Question, Multi: q.MultiSelect,
			// Claude's own question dialog always offers a free-text
			// answer besides the options.
			Other:    true,
			Blocking: true,
		}
		for _, o := range q.Options {
			hq.Options = append(hq.Options, harness.Option{Label: o.Label, Description: o.Description})
		}
		qs = append(qs, hq)
	}
	return qs, nil
}

// multiSeparator joins the labels of a multi-select answer.
//
// Provisional: P0 tested a single-select answer only (the chosen label as
// the value). Claude's own question dialog joins several chosen labels with
// ", ", and a free-text answer is sent as the text itself; both shapes are
// untested against a live claude (docs/ai-p0-results.md, "Still unknown").
const multiSeparator = ", "

// questionAnswer returns the updatedInput of an AskUserQuestion answer:
// the input as claude sent it with "answers" added, which maps each
// question's text to the chosen label, the labels of a multi-select joined,
// or the free text. A question left unanswered is left out.
func questionAnswer(input json.RawMessage, qs []harness.Question, a harness.Answer) (map[string]json.RawMessage, error) {
	known := map[string]bool{}
	for _, q := range qs {
		known[q.ID] = true
	}
	answers := map[string]string{}
	for id, labels := range a.Answers {
		if !known[id] {
			return nil, fmt.Errorf("claude: no question %q in this request", id)
		}
		if len(labels) > 0 {
			answers[id] = strings.Join(labels, multiSeparator)
		}
	}
	updated := map[string]json.RawMessage{}
	if err := json.Unmarshal(input, &updated); err != nil {
		return nil, fmt.Errorf("claude: the input of the question: %w", err)
	}
	raw, err := json.Marshal(answers)
	if err != nil {
		return nil, err
	}
	updated["answers"] = raw
	return updated, nil
}
