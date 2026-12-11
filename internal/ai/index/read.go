package index

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// Reading one conversation (section 7 of the plan, conversation_read):
// its turns from any source in one shape, cut at a byte bound and
// continued from a turn number.
//
// A turn is a prompt of the user's and what the agent did for it, with any
// message the user steered into it (turnsBuilder): the turns are numbered
// from 0 in the order of the conversation, and FromTurn and NextTurn count
// them. Each turn reads as a user message and
// then the agent's: in summary mode one message, the turn's final answer;
// in transcript mode every message of the agent, each with the tools it
// used since the one before, and a last message without text for the
// tools after the last one. Tools come as a name and a brief of the
// call, never with their output.

// ReadMode chooses how much of each turn a Read gives.
type ReadMode string

const (
	// ModeSummary is the user's message and the final answer of each
	// turn; "" is ModeSummary.
	ModeSummary ReadMode = "summary"
	// ModeTranscript is every message and the brief of every tool call.
	ModeTranscript ReadMode = "transcript"
)

// The bounds of a Read.
const (
	// DefaultReadBytes is a MaxBytes of 0 and MaxReadBytes the largest
	// MaxBytes taken: the text, tool names and briefs of the turns a Read
	// returns add up to at most MaxBytes.
	DefaultReadBytes = 32 << 10
	MaxReadBytes     = 256 << 10
	// readKeep bounds the parts of the turns from FromTurn on that a Read
	// keeps, in bytes of text, tool names and briefs. The source is read
	// whole (an item log to its bound, store.MaxItemLog), so that every
	// turn keeps its number; the turns after what it kept are left out,
	// and the read goes on from the first of them.
	readKeep = 64 << 20
	// claudeReadText bounds the text ReadClaude keeps of a session, so
	// that a FromTurn far into a long session still finds its turn.
	claudeReadText = 16 << 20
)

// ReadOptions bound a Read.
type ReadOptions struct {
	Mode ReadMode
	// FromTurn is the first turn returned, from 0.
	FromTurn int
	// MaxBytes bounds the text returned: 0 is DefaultReadBytes, more
	// than MaxReadBytes is refused.
	MaxBytes int
}

// Role says who wrote a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one message of a Transcript.
type Message struct {
	// Turn is the number of the turn the message belongs to.
	Turn int
	Role Role
	// Harness is the harness that ran the turn's segment; for a user
	// message, the one the message went to.
	Harness harness.Name
	// Text is the message's text: untrusted.
	Text  string
	Tools []Tool
}

// Tool is one tool call of the agent: its name (mcp__<server>__<tool> for
// an MCP tool) and the brief of its input, folded to one line. Both are
// untrusted.
type Tool struct {
	Name  string
	Brief string
}

// Transcript is what a Read returns. Every text in it is the harness's or
// the user's, untrusted: Untrusted is always set, and the tool layer
// fences the text before a model sees it.
type Transcript struct {
	Ref   Ref
	Title string
	// Segments are the harness sessions of the conversation: those of a
	// devtools conversation's record, or the one session a foreign
	// conversation is.
	Segments []store.Segment
	Cwd      string
	Turns    []Message
	// Truncated is set when the transcript does not hold every turn from
	// FromTurn on: MaxBytes cut it, or a bound of the source did.
	Truncated bool
	// NextTurn is the turn a Read goes on from after a cut at MaxBytes or
	// at readKeep, 0 when there is no cut to go on from. A cut always
	// leaves at least part of one turn in, so NextTurn is past FromTurn;
	// it always names a turn of the conversation, so a last turn cut to
	// fit MaxBytes (TurnCut) leaves it 0.
	NextTurn int
	// TurnCut is set when the last turn in Turns is not whole: it alone
	// was larger than MaxBytes and was cut to fit, so that the read made
	// progress. The rest of it is in no later read; only a larger
	// MaxBytes gives more of it.
	TurnCut   bool
	Untrusted bool
	Machine   string
}

// ErrBadRead is the error of read options that cannot be honoured.
var ErrBadRead = errors.New("index: bad read")

// ErrNotFound is the error of a reference to a conversation that is not
// on this machine.
var ErrNotFound = errors.New("index: no such conversation")

// Read returns the turns of the conversation ref, from opts.FromTurn and
// within opts.MaxBytes: a devtools conversation from its record and its
// item log, a Claude session through ReadClaude, a Codex thread through
// thread/read.
func (ix *Index) Read(ctx context.Context, ref Ref, opts ReadOptions) (Transcript, error) {
	ix.init()
	if err := ref.Valid(); err != nil {
		return Transcript{}, err
	}
	switch {
	case opts.MaxBytes < 0 || opts.MaxBytes > MaxReadBytes:
		return Transcript{}, fmt.Errorf("%w: max_bytes %d is not between 0 and %d", ErrBadRead, opts.MaxBytes, MaxReadBytes)
	case opts.FromTurn < 0:
		return Transcript{}, fmt.Errorf("%w: from_turn %d is negative", ErrBadRead, opts.FromTurn)
	case opts.Mode != "" && opts.Mode != ModeSummary && opts.Mode != ModeTranscript:
		return Transcript{}, fmt.Errorf("%w: no mode %q: use summary or transcript", ErrBadRead, opts.Mode)
	}
	if opts.MaxBytes == 0 {
		opts.MaxBytes = DefaultReadBytes
	}
	if opts.Mode == "" {
		opts.Mode = ModeSummary
	}
	var (
		t   Transcript
		b   = newTurnsBuilder(opts.FromTurn, ix.keep())
		cut bool
		err error
	)
	switch ref.Source {
	case SourceDevtools:
		t, cut, err = ix.readDevtools(ref.ID, b)
	case SourceClaude:
		t, cut, err = ix.readClaude(ref.ID, b)
	case SourceCodex:
		t, cut, err = ix.readCodex(ctx, ref.ID, b)
	}
	if err != nil {
		return Transcript{}, err
	}
	t.Ref, t.Untrusted = ref, true
	t.Turns, t.Truncated, t.NextTurn, t.TurnCut = render(b, opts)
	t.Truncated = t.Truncated || cut || b.cut
	if t.Machine == "" {
		t.Machine = ix.machine()
	}
	return t, nil
}

// rawTurn is one turn as a source gives it, before render: the user's
// messages and the agent's texts and tool calls, in the order they came.
type rawTurn struct {
	parts []rawPart
}

// rawPart is one message of the user's when user is set, else one agent
// text, or one tool call when tool is set.
type rawPart struct {
	harness harness.Name
	user    bool
	text    string
	final   bool // the harness marked the text as the turn's final answer
	tool    string
	brief   string
}

// size is what a part counts against what a Read keeps.
func (p rawPart) size() int64 {
	return int64(len(p.text) + len(p.tool) + len(p.brief))
}

// turnsBuilder groups a source's items into turns, numbered from 0 in the
// order their first items came, as the carried context groups them
// (harness.CarryTurns):
//
//   - an item with a source turn id (Item.Turn) is in that turn, wherever
//     it comes: a message steered into a running turn has that turn's id
//     and stays in it, and an item of a turn that comes after the user
//     message of a later one (a steer that claude runs as a turn of its
//     own) goes back to its turn;
//   - an item without one opens a turn when it is a user message, and is
//     in the turn of the item before otherwise; agent items before any
//     user message are a turn without one.
//
// It counts every turn but keeps only those from from on, and of those no
// more than keep bytes of parts: once that is reached it keeps nothing
// more, and render goes on from the first turn it left out. So a source
// is read whole, in bounded memory, and every turn keeps its number
// however long the source is.
type turnsBuilder struct {
	from int
	keep int64
	// turns are the turns kept: turns[j] is the turn from+j.
	turns []rawTurn
	// n is the number of turns opened, kept or not.
	n int
	// byTurn is the number of the turn of each source turn id; cur the
	// number of the turn of the item before, -1 before the first.
	byTurn map[string]int
	cur    int
	// at is where each item kept by id is, so that an item logged again
	// replaces its first entry in place; users are the ids of every user
	// message, so that one logged again opens no turn.
	at    map[string][2]int
	users map[string]bool
	kept  int64
	// full is set once keep bytes are kept; cut once a part of a turn
	// that is kept was left out for it.
	full, cut bool
}

func newTurnsBuilder(from int, keep int64) *turnsBuilder {
	return &turnsBuilder{from: from, keep: keep, cur: -1, byTurn: map[string]int{}, at: map[string][2]int{}, users: map[string]bool{}}
}

// add adds one part of the item id ("" for a source without item ids) of
// the source turn turn ("" for none).
func (b *turnsBuilder) add(id, turn string, p rawPart) {
	if id != "" {
		if loc, ok := b.at[id]; ok {
			old := &b.turns[loc[0]].parts[loc[1]]
			b.kept += p.size() - old.size()
			*old = p
			return
		}
		if p.user {
			if b.users[id] {
				return
			}
			b.users[id] = true
		}
	}
	g, ok := b.byTurn[turn]
	switch {
	case turn != "" && ok:
	case turn != "" || p.user || b.cur < 0:
		g = b.n
		b.n++
		if turn != "" {
			b.byTurn[turn] = g
		}
	default:
		g = b.cur
	}
	b.cur = g
	if g < b.from {
		return
	}
	j := g - b.from
	if b.full {
		if j < len(b.turns) {
			b.cut = true
		}
		return
	}
	for len(b.turns) <= j {
		b.turns = append(b.turns, rawTurn{})
	}
	b.turns[j].parts = append(b.turns[j].parts, p)
	if id != "" {
		b.at[id] = [2]int{j, len(b.turns[j].parts) - 1}
	}
	b.kept += p.size()
	if b.kept >= b.keep {
		b.full = true
	}
}

// keep is what a Read keeps of a source: readKeep, or the tests' own.
func (ix *Index) keep() int64 {
	if ix.readKeep > 0 {
		return ix.readKeep
	}
	return readKeep
}

// readDevtools reads a devtools conversation: its record, and every item
// of its item log, each under the harness of its segment. The log is read
// whole (store.ScanItems, in bounded pieces), never only its end, so that
// the turns keep their numbers as it grows: a NextTurn given before still
// names the same turn after.
func (ix *Index) readDevtools(id string, b *turnsBuilder) (Transcript, bool, error) {
	r, err := ix.Dir.ReadRecord(id)
	if errors.Is(err, fs.ErrNotExist) {
		return Transcript{}, false, fmt.Errorf("%w: devtools:%s", ErrNotFound, id)
	}
	if err != nil {
		return Transcript{}, false, err
	}
	err = ix.Dir.ScanItems(id, func(e store.Entry) {
		h := harness.Name("")
		if e.Segment >= 0 && e.Segment < len(r.Segments) {
			h = r.Segments[e.Segment].Harness
		}
		addItem(b, e.Item, h)
	})
	if err != nil {
		return Transcript{}, false, err
	}
	t := Transcript{Title: r.Title, Segments: r.Segments, Cwd: r.Cwd, Machine: r.Machine}
	return t, false, nil
}

// addItem adds one item of a harness to the turns (turnsBuilder): a user
// message, an agent message as a text, a tool of any kind as a tool call;
// reasoning, plans and compactions are left out.
func addItem(b *turnsBuilder, it harness.Item, h harness.Name) {
	if p, ok := itemPart(it, h); ok {
		b.add(it.ID, it.Turn, p)
	}
}

// itemPart is the part of a turn an item of the harness h is, as addItem
// adds it; ok is false for an item addItem leaves out.
func itemPart(it harness.Item, h harness.Name) (rawPart, bool) {
	p := rawPart{harness: h}
	switch it.Type {
	case harness.ItemUser:
		p.user, p.text = true, it.Text
	case harness.ItemAgent:
		if strings.TrimSpace(it.Text) == "" {
			return rawPart{}, false
		}
		p.text, p.final = it.Text, it.Phase == harness.PhaseFinal
	case harness.ItemCommand:
		p.tool, p.brief = "command", oneLine(it.Command, briefMax)
	case harness.ItemFileChange:
		var paths []string
		for _, f := range it.Files {
			paths = append(paths, f.Path)
		}
		p.tool, p.brief = "file_change", oneLine(strings.Join(paths, ", "), briefMax)
	case harness.ItemMCP:
		p.tool, p.brief = "mcp__"+it.Server+"__"+it.Tool, brief(json.RawMessage(it.Input))
	case harness.ItemTool:
		p.tool, p.brief = it.Tool, brief(json.RawMessage(it.Input))
	case harness.ItemWebSearch:
		p.tool, p.brief = "web_search", oneLine(it.Query, briefMax)
	case harness.ItemSubagent:
		p.tool, p.brief = "subagent", oneLine(strings.TrimSpace(it.Agent+" "+it.Text), briefMax)
	default:
		return rawPart{}, false
	}
	p.tool = oneLine(p.tool, briefMax)
	return p, true
}

// readClaude reads a Claude session through ReadClaude: the session's
// file is found by its id under every project directory, the newest when
// two hold it; its title is the light parse's.
func (ix *Index) readClaude(id string, b *turnsBuilder) (Transcript, bool, error) {
	path, err := ix.claude.find(id)
	if err != nil {
		return Transcript{}, false, err
	}
	ct, err := ReadClaude(path, ReadBounds{Text: claudeReadText})
	if err != nil {
		return Transcript{}, false, err
	}
	addClaude(b, ct)
	t := Transcript{
		Title:    ix.claude.title(path),
		Segments: []store.Segment{{Harness: harness.Claude, HarnessSession: id}},
		Cwd:      ct.Cwd,
	}
	return t, ct.Cut, nil
}

// addClaude adds the turns of a Claude session to b: each prompt as a
// user message, each text and tool use of the agent's after it.
func addClaude(b *turnsBuilder, ct ClaudeTranscript) {
	for _, turn := range ct.Turns {
		if turn.User != "" {
			b.add("", "", rawPart{harness: harness.Claude, user: true, text: turn.User})
		}
		for _, p := range turn.Parts {
			b.add("", "", rawPart{harness: harness.Claude, text: p.Text, tool: p.Tool, brief: p.Brief})
		}
	}
}

// find returns the path of the session id: <projects>/<dir>/<id>.jsonl of
// a real project directory; when more than one holds it, the first by
// newestFirst, the newest by mtime and of equal mtimes the first by path,
// the copy the listing keeps (oneCopy). At most claudeMaxFiles project
// directories are looked in.
func (c *Claude) find(id string) (string, error) {
	root := c.projectsDir()
	projects, _, err := readDirBounded(root, claudeMaxFiles)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("index: reading %s: %w", root, err)
	}
	var best *ClaudeSession
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		path := filepath.Join(root, p.Name(), id+".jsonl")
		info, err := statRegular(path)
		if err != nil {
			continue
		}
		s := ClaudeSession{Path: path, Modified: info.ModTime()}
		if best == nil || newestFirst(s, *best) < 0 {
			best = &s
		}
	}
	if best == nil {
		return "", fmt.Errorf("%w: claude:%s", ErrNotFound, id)
	}
	return best.Path, nil
}

// title returns the title of the session at path as the light parse
// finds it, its first prompt without one.
func (c *Claude) title(path string) string {
	// Background never ends, so the wait cannot fail.
	c.lock(context.Background())
	defer c.unlock()
	s, _ := c.light(path)
	if s.Title != "" {
		return s.Title
	}
	return s.FirstPrompt
}

// readCodex reads a Codex thread through thread/read and
// thread/turns/list, on an app-server of its own; a Read that a bound of
// the lister stopped is cut.
func (ix *Index) readCodex(ctx context.Context, id string, b *turnsBuilder) (Transcript, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, codexBudget)
	defer cancel()
	th, err := ix.codex().Open(ctx, ix.codexDir())
	if err != nil {
		return Transcript{}, false, err
	}
	defer th.Close()
	thread, items, cut, err := th.Read(ctx, id)
	if err != nil {
		return Transcript{}, false, err
	}
	for _, it := range items {
		addItem(b, it, harness.Codex)
	}
	t := Transcript{
		Title:    oneLine(thread.Title, titleMax),
		Segments: []store.Segment{{Harness: harness.Codex, HarnessSession: id}},
		Cwd:      thread.Cwd,
	}
	return t, cut, nil
}

// render turns the turns b kept, from opts.FromTurn on, into messages,
// whole turns while their bytes fit in opts.MaxBytes. The first turn that
// does not fit ends the read, and is the NextTurn; when even the first
// turn read does not fit, it is cut to fit, so that every read makes
// progress (turnCut), and the turn after it is the NextTurn, when the
// conversation has one. When every turn kept fits but b left later turns
// out, the first of those is the NextTurn.
func render(b *turnsBuilder, opts ReadOptions) (out []Message, truncated bool, next int, turnCut bool) {
	out = []Message{}
	left := opts.MaxBytes
	for j, t := range b.turns {
		i := b.from + j
		msgs := turnMessages(i, t, opts.Mode)
		n := messagesSize(msgs)
		if n <= left {
			out = append(out, msgs...)
			left -= n
			continue
		}
		if len(out) > 0 {
			return out, true, i, false
		}
		if next = i + 1; next >= b.n {
			next = 0 // the last turn of the conversation: none follows
		}
		return append(out, cutMessages(msgs, left)...), true, next, true
	}
	if end := b.from + len(b.turns); len(b.turns) > 0 && end < b.n {
		return out, true, end, false
	}
	return out, false, 0, false
}

// turnMessages are the messages of turn i in the mode: the user's
// messages, and in summary mode the final answer after them, in
// transcript mode every agent text with the tools since the one before,
// in the order they came. A user message without text (images only) is
// left out.
func turnMessages(i int, t rawTurn, mode ReadMode) []Message {
	var out []Message
	user := func(p rawPart) {
		if p.text != "" {
			out = append(out, Message{Turn: i, Role: RoleUser, Harness: p.harness, Text: p.text})
		}
	}
	if mode == ModeSummary {
		// The final answer: the text the harness marked final, else the
		// last text of the turn.
		var final *rawPart
		for j := range t.parts {
			p := &t.parts[j]
			if p.user {
				user(*p)
				continue
			}
			if p.tool != "" || p.text == "" {
				continue
			}
			if final == nil || !final.final || p.final {
				final = p
			}
		}
		if final != nil {
			out = append(out, Message{Turn: i, Role: RoleAssistant, Harness: final.harness, Text: final.text})
		}
		return out
	}
	var tools []Tool
	var h harness.Name
	flush := func() {
		if len(tools) > 0 {
			out = append(out, Message{Turn: i, Role: RoleAssistant, Harness: h, Tools: tools})
			tools = nil
		}
	}
	for _, p := range t.parts {
		if p.user {
			flush()
			user(p)
			continue
		}
		h = p.harness
		if p.tool != "" {
			tools = append(tools, Tool{Name: p.tool, Brief: p.brief})
			continue
		}
		out = append(out, Message{Turn: i, Role: RoleAssistant, Harness: p.harness, Text: p.text, Tools: tools})
		tools = nil
	}
	flush()
	return out
}

// messagesSize is the bytes of text of msgs that MaxBytes counts: every
// text, tool name and brief.
func messagesSize(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Text)
		for _, t := range m.Tools {
			n += len(t.Name) + len(t.Brief)
		}
	}
	return n
}

// cutMessages keeps of msgs what fits in n bytes, in order: a text that
// does not fit whole is cut on a rune boundary, and the messages and tools
// after it are left out.
func cutMessages(msgs []Message, n int) []Message {
	var out []Message
	for _, m := range msgs {
		if n <= 0 {
			break
		}
		if len(m.Text) > n {
			m.Text, m.Tools = cutUTF8(m.Text, n), nil
			out = append(out, m)
			break
		}
		n -= len(m.Text)
		var tools []Tool
		for _, t := range m.Tools {
			if s := len(t.Name) + len(t.Brief); s <= n {
				tools = append(tools, t)
				n -= s
			} else {
				n = 0
				break
			}
		}
		m.Tools = tools
		out = append(out, m)
	}
	return out
}
