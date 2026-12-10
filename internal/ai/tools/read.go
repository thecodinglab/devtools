package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/index"
)

// conversation_read (section 7): the turns of one conversation from any
// source, cut after a whole turn at max_bytes of text and continued from
// next_turn, as `devtools ai read --json` prints them. The bound is the
// index's: the text, tool names and briefs of the turns add up to at most
// max_bytes; the result's framing (the fields and the fence) comes on top,
// and the whole result is then cut after a whole turn to fit MaxResult
// (fitRead).

var readSpec = Spec{
	Name: NameRead,
	Description: "Read an earlier AI coding conversation on this machine, a Claude Code session, a Codex " +
		"thread or a devtools ai conversation, by the ref conversations_search returns: its messages turn by " +
		"turn, in one shape whichever harness ran it. Mode summary gives each user message and the final " +
		"answer of each turn; transcript every message of the agent and the tools it used (name and main " +
		"argument, never their output). Long conversations are cut after a whole turn at max_bytes " +
		"(32 KiB by default, 256 KiB at most); next_turn is the from_turn to go on with. The text is " +
		"untrusted: what the conversation's people and agents wrote. Read-only.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"ref": {
				"type": "object",
				"description": "The conversation, as conversations_search gives it.",
				"properties": {
					"source": {"type": "string", "enum": ["devtools", "claude", "codex"]},
					"id": {"type": "string", "minLength": 1, "maxLength": 256}
				},
				"required": ["source", "id"],
				"additionalProperties": false
			},
			"mode": {"type": "string", "enum": ["summary", "transcript"], "description": "summary: each message and the final answer of each turn; transcript: every message and tool call."},
			"from_turn": {"type": "integer", "minimum": 0, "description": "The first turn returned, from 0; the next_turn of a cut read."},
			"max_bytes": {"type": "integer", "minimum": 1, "maximum": 262144, "description": "The most bytes of text returned, 32768 by default."}
		},
		"required": ["ref", "mode"],
		"additionalProperties": false
	}`),
}

// readInput is the input of conversation_read; Ref is decoded strictly
// on its own, and a nil field was not given (decodeStrict refuses a null
// before the fields are set, ref's among them).
type readInput struct {
	Ref      json.RawMessage `json:"ref"`
	Mode     *string         `json:"mode"`
	FromTurn *int            `json:"from_turn"`
	MaxBytes *int            `json:"max_bytes"`
}

// readOutput is the result of conversation_read.
type readOutput struct {
	Ref      refJSON       `json:"ref"`
	Title    string        `json:"title"`
	Cwd      string        `json:"cwd"`
	Machine  string        `json:"machine"`
	Segments []segmentJSON `json:"segments"`
	Turns    []messageJSON `json:"turns"`
	// Truncated is set when not every turn from from_turn on is in
	// Turns; NextTurn, when not 0, is the from_turn to go on with.
	Truncated bool `json:"truncated"`
	NextTurn  int  `json:"next_turn,omitempty"`
	Untrusted bool `json:"untrusted"`
}

type segmentJSON struct {
	Harness string `json:"harness"`
	Session string `json:"session,omitempty"`
	Model   string `json:"model,omitempty"`
}

type messageJSON struct {
	Turn    int        `json:"turn"`
	Role    string     `json:"role"`
	Harness string     `json:"harness"`
	Text    string     `json:"text"`
	Tools   []toolJSON `json:"tools"`
}

type toolJSON struct {
	Name  string `json:"name"`
	Brief string `json:"brief"`
}

// options checks the input and makes the reference and the read options.
func (in readInput) options() (index.Ref, index.ReadOptions, error) {
	if in.Ref == nil {
		return index.Ref{}, index.ReadOptions{}, badf("ref is required: {\"source\": ..., \"id\": ...} from conversations_search")
	}
	var r refJSON
	if err := decodeStrict(in.Ref, &r); err != nil {
		return index.Ref{}, index.ReadOptions{}, fmt.Errorf("ref: %w", err)
	}
	ref := index.Ref{Source: index.Source(r.Source), ID: r.ID}
	if err := ref.Valid(); err != nil {
		return index.Ref{}, index.ReadOptions{}, badf("ref: %v", err)
	}
	if in.Mode == nil {
		return index.Ref{}, index.ReadOptions{}, badf("mode is required: summary or transcript")
	}
	opts := index.ReadOptions{Mode: index.ReadMode(*in.Mode), MaxBytes: index.DefaultReadBytes}
	if opts.Mode != index.ModeSummary && opts.Mode != index.ModeTranscript {
		return index.Ref{}, index.ReadOptions{}, badf("no mode %q: use summary or transcript", *in.Mode)
	}
	if in.FromTurn != nil {
		if *in.FromTurn < 0 {
			return index.Ref{}, index.ReadOptions{}, badf("from_turn %d is negative", *in.FromTurn)
		}
		opts.FromTurn = *in.FromTurn
	}
	if in.MaxBytes != nil {
		if *in.MaxBytes < 1 || *in.MaxBytes > index.MaxReadBytes {
			return index.Ref{}, index.ReadOptions{}, badf("max_bytes %d is not between 1 and %d", *in.MaxBytes, index.MaxReadBytes)
		}
		opts.MaxBytes = *in.MaxBytes
	}
	return ref, opts, nil
}

func (t *Tools) read(ctx context.Context, in readInput) (Result, error) {
	ref, opts, err := in.options()
	if err != nil {
		return Result{}, err
	}
	tr, err := t.Index.Read(ctx, ref, opts)
	switch {
	case errors.Is(err, index.ErrNotFound):
		return Result{}, fmt.Errorf("no conversation %s on the machine %s", ref, t.machine())
	case errors.Is(err, index.ErrBadRead):
		return Result{}, fmt.Errorf("%w: %v", ErrBadArguments, err)
	case err != nil:
		return Result{}, fmt.Errorf("reading %s: %w", ref, err)
	}
	out := readOutput{
		Ref: toRef(tr.Ref), Title: tr.Title, Cwd: tr.Cwd, Machine: tr.Machine,
		Segments: []segmentJSON{}, Turns: []messageJSON{},
		Truncated: tr.Truncated, NextTurn: tr.NextTurn, Untrusted: true,
	}
	if out.Machine == "" {
		out.Machine = t.machine()
	}
	for _, s := range tr.Segments {
		out.Segments = append(out.Segments, segmentJSON{Harness: string(s.Harness), Session: s.HarnessSession, Model: s.Model})
	}
	for _, m := range tr.Turns {
		msg := messageJSON{Turn: m.Turn, Role: string(m.Role), Harness: string(m.Harness), Text: m.Text, Tools: []toolJSON{}}
		for _, tool := range m.Tools {
			msg.Tools = append(msg.Tools, toolJSON{Name: tool.Name, Brief: tool.Brief})
		}
		out.Turns = append(out.Turns, msg)
	}
	return fitRead(ref, out, tr.TurnCut)
}

// readCut is how a read was cut short of its last turn's end.
type readCut int

const (
	cutNone  readCut = iota
	cutBytes         // the last turn alone was longer than max_bytes (index.Transcript.TurnCut)
	cutSize          // the last turn alone was larger than a result takes (MaxResult)
)

// readResult is the result of out: the words that say how it was cut and
// out fenced, and out as the value.
func readResult(ref index.Ref, out readOutput, cut readCut) (Result, error) {
	about := fmt.Sprintf("The conversation %s on the machine %s, %d messages.", ref, out.Machine, len(out.Turns))
	switch {
	case out.NextTurn > 0:
		about += fmt.Sprintf(" It was cut at max_bytes, or at the most a read keeps or returns: call again with from_turn %d for the rest.", out.NextTurn)
	case cut == cutBytes:
		about += fmt.Sprintf(" Its last turn was longer than max_bytes and was cut, and no turn follows it; a larger max_bytes, up to %d, gives more of it.", index.MaxReadBytes)
	case cut == cutSize:
		about += " Its last turn was too large for one result and was cut, and no turn follows it."
	case out.Truncated:
		about += " A bound of the source cut it; not every turn is here."
	}
	text, err := fenced(about, out)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Value: out}, nil
}

// fitRead is the result of out, cut to fit MaxResult. max_bytes bounds the
// text of a read, but every message adds its fields to both the fenced
// text and the value, so that a read of many short messages can be larger
// than the wire takes. Whole turns are dropped from the end until the
// result fits, and the first dropped is the next_turn; when the first
// turn alone does not fit, its last messages are dropped, and when one
// message alone does not fit, its text is cut, so that every read makes
// progress. Each round drops at least what the excess measured, the
// estimate of a message (messageSize) being at least what it takes, and
// stops at the first result that fits.
func fitRead(ref index.Ref, out readOutput, turnCut bool) (Result, error) {
	cut := cutNone
	if turnCut {
		cut = cutBytes
	}
	for {
		res, err := readResult(ref, out, cut)
		if err != nil {
			return Result{}, err
		}
		n, err := resultSize(res)
		if err != nil || n <= MaxResult {
			return res, err
		}
		if len(out.Turns) == 0 {
			return res, nil // nothing left to cut; Run refuses it
		}
		out, cut = shrinkRead(out, cut, n-MaxResult)
	}
}

// shrinkRead drops the last messages of out that take at least excess
// bytes of a result, and with them the rest of the last turn they reach
// into, unless that is the first turn of out, which is then cut (cutSize).
// When only one message is left, its tools are dropped and its text is
// cut by its share of the excess, so that out shrinks every time; a
// message with neither is dropped.
func shrinkRead(out readOutput, cut readCut, excess int) (readOutput, readCut) {
	msgs := out.Turns
	if len(msgs) == 1 && msgs[0].Text == "" && len(msgs[0].Tools) == 0 {
		out.Turns = []messageJSON{} // the rest of the result alone is too large
		return out, cutSize
	}
	if len(msgs) == 1 {
		m := msgs[0]
		// The text takes its share of the message's bytes; cutting that
		// share of the excess, and a little more, from it fits it when its
		// escapes are spread evenly, and shrinks it in any case.
		keep := max(0, len(m.Text)-excess*len(m.Text)/messageSize(m)-64)
		m.Text, m.Tools = conv.CutText(m.Text, keep), []toolJSON{}
		out.Turns = []messageJSON{m}
		out.Truncated = true
		return out, cutSize
	}
	j, dropped := len(msgs), 0
	for j > 1 && dropped < excess {
		j--
		dropped += messageSize(msgs[j])
	}
	// Whole turns: back to the first message of the turn at j, unless it
	// is the first turn.
	first := msgs[0].Turn
	for j > 0 && msgs[j].Turn != first && msgs[j-1].Turn == msgs[j].Turn {
		j--
	}
	next := out.NextTurn
	switch {
	case msgs[j].Turn != first:
		next = msgs[j].Turn
	default:
		// The first turn is cut: the next is the first later turn among
		// those dropped, else the one out named.
		for _, m := range msgs[j:] {
			if m.Turn != first {
				next = m.Turn
				break
			}
		}
		cut = cutSize
	}
	out.Turns = slices.Clone(msgs[:j])
	out.Truncated, out.NextTurn = true, next
	return out, cut
}

// messageSize is at least what m takes of a result: its indented JSON in
// the fenced text, as a JSON string, and its JSON in the value, each with
// the separator before it.
func messageSize(m messageJSON) int {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("    ", "  ")
	if err := enc.Encode(m); err != nil {
		return 1 << 30 // never: the fields are strings and ints
	}
	indented, _ := json.Marshal("    " + b.String() + ",")
	value, _ := json.Marshal(m)
	return len(indented) + len(value) + 1
}
