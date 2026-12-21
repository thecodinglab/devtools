package tui

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
)

// The conversations this one spawned (the devtools tool
// conversation_spawn) are subagents of it, and the view treats them as it
// does the harness's own:
//
//   - The card of the call is the agent's card (spawnCall): "Agent", the
//     harness and the title, in place of the tool's name and its JSON, and
//     no fold hides it. While the child works or waits on a question the
//     card says so, with the time the view has seen it at that; the call
//     itself is over once the child runs.
//   - A child that works or waits on a question is listed among the
//     running agents over the composer (agentstrip.go).
//   - The open affordance of the card, enter on it in the line cursor and
//     the child's row each open the child in place (attachChild), as the
//     sidebar does (sidebar.go).
//
// What the children do comes from the polls of Options.Children, which the
// sidebar lists too; the id of a card's child from the result of its call.
// A card whose child is no longer listed (its host ended) keeps its
// affordance: Options.Attach starts one again.

// spawnServer and spawnTool name the tool whose card is an agent's card:
// the MCP server the host gives every harness, and its tool that spawns a
// conversation. Names, never shown.
var spawnServer, spawnTool = "devtools", "conversation_spawn"

// spawnMembers find the members of a call's input that its card shows, for
// an input that was cut to fit the wire (conv.Fit) and is no JSON any more:
// each is a JSON string, which may have lost its end.
var spawnMembers = regexp.MustCompile(`"(harness|title|prompt|preset)"\s*:\s*"((?:[^"\\]|\\.)*)`)

// isSpawn reports whether it is a call that spawns a conversation.
func isSpawn(it harness.Item) bool {
	return it.Type == harness.ItemMCP && it.Server == spawnServer && it.Tool == spawnTool
}

// spawnedID is the id of the conversation the call it spawned; "" when it
// is no such call, or the call has not succeeded.
func spawnedID(it harness.Item) string {
	if !isSpawn(it) || it.State != harness.ItemDone {
		return ""
	}
	var out struct {
		Ref struct {
			Source string `json:"source"`
			ID     string `json:"id"`
		} `json:"ref"`
	}
	// The whole result is the JSON the tool answers with (claude), or its
	// last line is, after the tool's words (codex).
	text := strings.TrimSpace(it.Result)
	if json.Unmarshal([]byte(text), &out) != nil {
		if json.Unmarshal([]byte(text[strings.LastIndexByte(text, '\n')+1:]), &out) != nil {
			return ""
		}
	}
	if out.Ref.Source != spawnServer || !childID.MatchString(out.Ref.ID) {
		return ""
	}
	return out.Ref.ID
}

// childID is the form of a conversation's id.
var childID = regexp.MustCompile(`^[0-9a-f-]{36}$`)

// spawnCall is what the card of a spawn shows of its input: the harness
// asked for, the title, or without one the first line of the prompt, or of
// a review without a prompt the preset, and the prompt.
func spawnCall(it harness.Item) (name, title, prompt string) {
	type input struct {
		Harness string `json:"harness"`
		Title   string `json:"title"`
		Prompt  string `json:"prompt"`
		Preset  string `json:"preset"`
	}
	var in input
	if json.Unmarshal([]byte(it.Input), &in) != nil {
		whole := map[string]json.RawMessage{}
		for _, m := range spawnMembers.FindAllStringSubmatch(it.Input, -1) {
			if _, ok := whole[m[1]]; !ok && json.Valid([]byte(`"`+m[2]+`"`)) {
				whole[m[1]] = json.RawMessage(`"` + m[2] + `"`)
			}
		}
		in = input{}
		if b, err := json.Marshal(whole); err != nil || json.Unmarshal(b, &in) != nil {
			return "", "", ""
		}
	}
	for _, s := range []string{in.Title, in.Prompt, in.Preset} {
		if title = firstLine(s); title != "" {
			break
		}
	}
	if in.Harness != "" {
		name = ui.AI("harness", in.Harness)
	}
	return name, title, in.Prompt
}

// childRun is a live child as the last poll listed it. since is when the
// view saw it begin to work, zero while it is idle or has ended; a
// question it asks on the way does not start the time again.
type childRun struct {
	Child
	since time.Time
}

// active reports whether the child works or waits on a question.
func (c Child) active() bool { return c.Status == conv.Working || c.Status == conv.Blocked }

// setChildren takes the live children of a poll: the time each has worked
// goes on, and the cards of the children whose state changed are built
// again.
func (t *transcript) setChildren(kids []Child) {
	was := t.kids
	t.kids = make(map[string]childRun, len(kids))
	for _, c := range kids {
		r := childRun{Child: c}
		if c.active() {
			if r.since = was[c.ID].since; r.since.IsZero() {
				r.since = t.now()
			}
		}
		t.kids[c.ID] = r
	}
	for _, e := range t.entries {
		if id := spawnedID(e.item); id != "" && was[id].Status != t.kids[id].Status {
			t.bump(e)
		}
	}
}

// spawnActive returns the child the call it spawned while it works or
// waits on a question.
func (t *transcript) spawnActive(it harness.Item) (childRun, bool) {
	if len(t.kids) == 0 {
		return childRun{}, false
	}
	c, ok := t.kids[spawnedID(it)]
	return c, ok && c.active()
}

// cardLook is the mark of a card's header and its style, and whether it
// animates: the state of its item, or of the child a spawn started, which
// works on, or needs the user, after the call has ended.
func (t *transcript) cardLook(it harness.Item) (string, screen.Style, bool) {
	c, ok := t.spawnActive(it)
	switch {
	case ok && c.Status == conv.Blocked:
		glyph, _, style := statusLook(c.Status, t.st)
		return glyph, style, false
	case ok:
		glyph, style := t.stateGlyph(harness.ItemRunning)
		return glyph, style, true
	}
	glyph, style := t.stateGlyph(it.State)
	return glyph, style, it.State == harness.ItemRunning
}

// childTail is what the header of a spawn's card says after the argument
// once the child runs, in place of how long the call took: that the child
// needs the user, and how long it has worked; "" once it is idle.
func (t *transcript) childTail(it harness.Item) (string, screen.Style) {
	c, ok := t.spawnActive(it)
	if !ok {
		return "", t.st.comment
	}
	d := ""
	if ran := t.now().Sub(c.since).Truncate(time.Second); ran > 0 {
		d = ui.AIDuration(ran)
	}
	if c.Status == conv.Blocked {
		_, word, style := statusLook(c.Status, t.st)
		return strings.TrimSpace(word + " " + d), style
	}
	return d, t.st.comment
}

// childActive are the children listed over the composer that wait on a
// question (blocked), or that work, in the order of the poll.
func (m *Model) childActive(blocked bool) []Child {
	var out []Child
	for _, c := range m.children {
		if c.active() && (c.Status == conv.Blocked) == blocked {
			out = append(out, c)
		}
	}
	return out
}
