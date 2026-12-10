//go:build cgo

package syntax

import (
	"bytes"
	"time"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// Doc is the highlighting of a code block that is still streaming. It keeps
// the text and the tree: Append edits the tree with tree-sitter's Edit,
// parses again incrementally, and highlights again only from the start of
// the line the append began on, or from the start of the first range whose
// structure the parse changed (Tree.ChangedRanges), whichever is earlier.
// So Spans always equals, span for span, the Highlight of the whole text.
// An appended line of Go costs about 55 µs in a block of 150 lines and
// 190 µs in one of 2,000, against 7 ms for a full parse and highlight of
// the latter (BenchmarkIncrementalAppendOfALine, Apple M4 Pro).
//
// An error in the tree is where tree-sitter's recovery chose one reading of
// text that was not finished yet; reusing that recovery when more text
// comes can keep a reading a fresh parse would not make (a Rust string
// closed by the next append stayed unhighlighted, see
// TestAnAppendIsDrawnSpanForSpanAsAFullParse). So the edit Append hands
// tree-sitter starts at the first error or missing node of the old tree,
// not at the old end: every node from there on is parsed again, and only
// the error-free nodes before it are reused. A stream whose only error is
// the block still open at its end keeps almost all of its tree.
//
// A Doc owns a parser and a tree in C memory and no finalizer frees them:
// the owner calls Close. A Doc is not safe for concurrent use.
//
// A Doc becomes plain for good, keeping only the length of its text and no
// text, tree or spans, when its language has no grammar, when its text
// would grow past MaxSource and when a parse fails or runs past
// ParseBudget: a block that took too long once would only take longer as
// it grows. A plain Doc copies nothing that is appended to it, so it holds
// a few words however long its text grows.
type Doc struct {
	name   string      // the canonical language, "" when unknown
	lang   *syntaxLang // nil when the Doc is plain
	parser *ts.Parser  // the block grammar's; nil before the first parse
	inline *ts.Parser  // the inline grammar's, for markdown; nil otherwise
	tree   *ts.Tree    // the tree of text; nil before the first parse
	n      int         // the length of the text, kept when the Doc is plain
	clean  int         // no error or missing node of tree starts before this byte
	text   []byte      // the text; nil when the Doc is plain
	end    ts.Point    // the point at the end of text
	spans  []Span
	closed bool
}

// NewDoc returns an empty Doc for lang, a fence name or file extension (see
// Lang). An unknown language gives a Doc that stays plain.
func NewDoc(lang string) *Doc {
	name, _ := Lang(lang)
	return &Doc{name: name, lang: lookup(name)}
}

// Append adds p to the end of the text and highlights it. It does nothing
// on a closed Doc.
func (d *Doc) Append(p []byte) {
	if d == nil || d.closed || len(p) == 0 {
		return
	}
	d.n += len(p)
	if d.lang == nil {
		return
	}
	if d.n > MaxSource {
		d.plain()
		return
	}
	old, oldEnd := len(d.text), d.end
	d.text = append(d.text, p...)
	d.end = advance(d.end, p)
	deadline := time.Now().Add(parseBudget)
	if d.parser == nil {
		if d.parser = newParser(d.lang.block); d.parser == nil {
			d.plain()
			return
		}
	}
	// start is where the edit begins: the old end, or the first error of
	// the old tree before it (see Doc).
	start := old
	if d.tree != nil {
		startPoint := oldEnd
		if b, pt, ok := firstError(d.tree, d.clean); ok && int(b) < old {
			start, startPoint = int(b), pt
		}
		d.tree.Edit(&ts.InputEdit{
			StartByte: uint(start), OldEndByte: uint(old), NewEndByte: uint(len(d.text)),
			StartPosition: startPoint, OldEndPosition: oldEnd, NewEndPosition: d.end,
		})
	}
	tree := parse(d.parser, d.text, d.tree, deadline)
	if tree == nil {
		d.plain()
		return
	}
	from := 0
	if d.tree != nil {
		from = bytes.LastIndexByte(d.text[:start], '\n') + 1
		for _, r := range d.tree.ChangedRanges(tree) {
			from = min(from, int(r.StartByte))
		}
		d.tree.Close()
	}
	d.tree = tree

	var inline []inlineNode
	if d.lang.inline != nil {
		inline = inlineNodes(tree, from)
		// The end of an emphasis can change how the lines before it in
		// the same paragraph are drawn: from moves back to the start of
		// the inline node it falls in.
		for _, n := range inline {
			if int(n.full.StartByte) < from && int(n.full.EndByte) >= from {
				from = int(n.full.StartByte)
			}
		}
	}
	// No error node of the new tree starts before from: before start the
	// old tree had none, and before the first changed range the two trees
	// are the same.
	d.clean = from
	caps := collect(nil, d.lang.block, tree, d.text, from, len(d.text), 0)
	if len(inline) > 0 {
		var ok bool
		if caps, ok = d.collectInline(caps, inline, from, deadline); !ok {
			d.plain()
			return
		}
	}
	add := flatten(caps, from, len(d.text))

	// Keep the spans before from, cutting the one that straddles it, and
	// join the last kept span with the first new one when they meet in one
	// style, as a full parse draws them (a string that runs on past from).
	// The kept part is copied when anything in it changes or anything
	// after it is replaced: a slice Spans returned earlier (the cache keeps
	// them) must not change.
	i := len(d.spans)
	for i > 0 && d.spans[i-1].End > from {
		i--
	}
	var cut *Span
	if i < len(d.spans) && d.spans[i].Start < from {
		s := d.spans[i]
		s.End = from
		cut = &s
	}
	last := cut
	if last == nil && i > 0 {
		last = &d.spans[i-1]
	}
	joins := len(add) > 0 && last != nil && last.End == add[0].Start && last.Style == add[0].Style
	if i == len(d.spans) && !joins {
		d.spans = append(d.spans, add...)
		return
	}
	spans := make([]Span, i, i+1+len(add))
	copy(spans, d.spans[:i])
	if cut != nil {
		spans = append(spans, *cut)
	}
	if joins {
		spans[len(spans)-1].End = add[0].End
		add = add[1:]
	}
	d.spans = append(spans, add...)
}

// firstError returns the start, as a byte and a point, of the first error
// or missing node of t; ok is false when t has none. The caller knows that
// none starts before the byte clean. It descends from the root into the
// first child that has an error, skipping in one step (in C) the children
// that end before clean, which hold no error: a block that streams into
// its end visits a few nodes per level, not every declaration before the
// append (visiting each cost a third more per appended line at 2,000
// lines of Go).
func firstError(t *ts.Tree, clean int) (b uint, pt ts.Point, ok bool) {
	root := t.RootNode()
	if !root.HasError() {
		return 0, ts.Point{}, false
	}
	c := root.Walk()
	defer c.Close()
	for {
		n := c.Node()
		if n.IsError() || n.IsMissing() {
			return n.StartByte(), n.StartPosition(), true
		}
		// A child ending at or before clean-1 starts before clean and
		// holds no error; a child ending at clean may hold an empty
		// missing node there. The cursor's jump past them can fail where
		// a child is an invisible node (go-tree-sitter v0.25.0 does not
		// go back up and on, as Node.FirstChildForByte does): then every
		// child is visited.
		down := clean > 0 && c.GotoFirstChildForByte(uint32(clean-1)) != nil
		if !down {
			down = c.GotoFirstChild()
		}
		for down && !c.Node().HasError() {
			down = c.GotoNextSibling()
		}
		if !down {
			// No child carries the error: it is n's own.
			return n.StartByte(), n.StartPosition(), true
		}
	}
}

// collectInline parses each inline node with the inline grammar, on its
// own as other editors inject it, and appends its captures in [from, end
// of text). Only the nodes that end after from are given (inlineNodes), so
// an append parses the inline content of the last paragraphs, not of the
// whole block; each inline tree is closed at once. Their pattern indices
// follow the block query's, so an inline capture wins a tie with a block
// one. ok is false when a parse failed or the deadline, shared with the
// block parse, passed: every inline parse is checked against it, and the
// first that starts or ends late stops the loop.
func (d *Doc) collectInline(caps []capture, nodes []inlineNode, from int, deadline time.Time) (_ []capture, ok bool) {
	g := d.lang.inline
	if d.inline == nil {
		if d.inline = newParser(g); d.inline == nil {
			return caps, false
		}
	}
	base := d.lang.block.query.PatternCount()
	for _, n := range nodes {
		if len(n.parts) == 0 {
			continue
		}
		if err := d.inline.SetIncludedRanges(n.parts); err != nil {
			return caps, false
		}
		t := parse(d.inline, d.text, nil, deadline)
		if t == nil {
			return caps, false
		}
		caps = collect(caps, g, t, d.text, from, len(d.text), base)
		t.Close()
	}
	return caps, true
}

// Spans returns the spans of the whole text, sorted and non-overlapping;
// nil when the Doc is plain. The slice stays valid after later Appends and
// must not be modified.
func (d *Doc) Spans() []Span {
	if d == nil {
		return nil
	}
	return d.spans
}

// Len is the length of the text in bytes, also of a plain Doc.
func (d *Doc) Len() int {
	if d == nil {
		return 0
	}
	return d.n
}

// Close frees the tree and the parsers. The Doc stays readable (Spans) but
// takes no more text. Close may be called more than once.
func (d *Doc) Close() {
	if d == nil {
		return
	}
	d.release()
	d.closed = true
}

// plain drops the tree, the parsers, the text and the spans: the Doc is
// drawn plain from now on and counts the bytes appended to it.
func (d *Doc) plain() {
	d.release()
	d.lang, d.spans, d.text = nil, nil, nil
}

// release closes the tree and the parsers.
func (d *Doc) release() {
	if d.tree != nil {
		d.tree.Close()
		d.tree = nil
	}
	if d.parser != nil {
		d.parser.Close()
		d.parser = nil
	}
	if d.inline != nil {
		d.inline.Close()
		d.inline = nil
	}
}

// advance returns the point after p, starting at pt: the row counts
// newlines and the column counts bytes, as tree-sitter's points do.
func advance(pt ts.Point, p []byte) ts.Point {
	if n := bytes.Count(p, []byte{'\n'}); n > 0 {
		return ts.Point{Row: pt.Row + uint(n), Column: uint(len(p) - bytes.LastIndexByte(p, '\n') - 1)}
	}
	return ts.Point{Row: pt.Row, Column: pt.Column + uint(len(p))}
}
