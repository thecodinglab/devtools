//go:build cgo

package syntax

import (
	"cmp"
	"math"
	"slices"
	"time"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// Highlight returns the spans of src as a program of lang, a fence name or
// file extension (see Lang). It returns nil for an unknown language, an
// empty source, a source over MaxSource, and a parse that fails or runs past
// ParseBudget: the block is then drawn plain.
//
// Results are cached by language and content (cache.go), so a frame that
// draws the same block again does not parse it again, and a block that only
// grew since the last call (a streaming code block) is parsed incrementally.
// The returned slice is shared with the cache and must not be modified.
func Highlight(lang string, src []byte) []Span {
	if len(src) == 0 || len(src) > MaxSource {
		return nil
	}
	name, ok := Lang(lang)
	if !ok || lookup(name) == nil {
		return nil
	}
	return shared.highlight(name, src)
}

// parseBudget is ParseBudget; a variable so that a test can run a parse
// past its deadline.
var parseBudget = ParseBudget

// readChunk is the most the read callback of a parse hands tree-sitter at
// once. go-tree-sitter copies every chunk into C memory that lives until the
// parse ends, so an incremental parse, which reads only around the edit,
// copies a few chunks and not the whole rest of the source.
const readChunk = 4 << 10

// parse parses src with p, reusing old (edited to match src) when it is not
// nil. It returns nil when the deadline has passed before the parse starts,
// when the parse is cancelled at the deadline or fails, and when it ends
// after the deadline: a parse that returns a tree is always one that ended
// within its budget.
//
// The deadline is checked by tree-sitter only after a batch of 100 parser
// operations, so a short parse never reaches the check: the deadline is
// therefore also checked here before the parse starts and after it
// returns, and a late tree is closed. A cancelled parse leaves the parser
// ready to resume that parse, so the parser is reset.
//
// The deadline is handed to tree-sitter through SetTimeoutMicros, not
// through the progress callback of ParseWithOptions: go-tree-sitter v0.25.0
// (and its master of November 2025) saves the options of each
// ParseWithOptions in go-pointer's global table and never releases the
// handle, so every parse would leak an entry and a closure for the life of
// the process. The timeout is checked at the same point of the parser as
// the progress callback (ts_parser__check_progress). Both SetTimeoutMicros
// and ParseWith are deprecated and go in 0.26; the binding is pinned at
// v0.25.0, and a move to 0.26 has to bring back the progress callback with
// a release of its handle (TestAParseLeavesNoHandleBehind).
func parse(p *ts.Parser, src []byte, old *ts.Tree, deadline time.Time) *ts.Tree {
	left := time.Until(deadline)
	if left <= 0 {
		return nil
	}
	read := func(off int, _ ts.Point) []byte {
		if off >= len(src) {
			return nil
		}
		return src[off:min(off+readChunk, len(src))]
	}
	// A timeout of 0 means none: the shortest one is a microsecond.
	p.SetTimeoutMicros(uint64(max(left.Microseconds(), 1)))
	t := p.ParseWith(read, old)
	if t == nil {
		p.Reset()
		return nil
	}
	if !time.Now().Before(deadline) {
		t.Close()
		return nil
	}
	return t
}

// newParser returns a parser for g's language; the caller closes it.
func newParser(g *grammar) *ts.Parser {
	p := ts.NewParser()
	if err := p.SetLanguage(g.lang); err != nil {
		// The language's ABI is outside what the library supports; the
		// query would not have compiled either, so lookup never hands out
		// such a grammar. Treat it as no grammar all the same.
		p.Close()
		return nil
	}
	return p
}

// capture is one highlight capture of a node: its byte range, its style
// and its rank in a tie.
type capture struct {
	start, end int
	style      Style
	rank       rank
}

// collect appends the highlight captures of g's query on tree that
// intersect [from, to). Pattern indices are offset by base, so that the
// captures of an inner layer win a tie with those of the outer one.
//
// QueryCursor.Matches is used rather than Captures: in go-tree-sitter
// v0.25.0 every capture Captures returns leaks the C buffer of its match,
// while Matches frees it.
func collect(out []capture, g *grammar, tree *ts.Tree, src []byte, from, to int, base uint) []capture {
	qc := ts.NewQueryCursor()
	defer qc.Close()
	qc.SetByteRange(uint(from), uint(to))
	root := tree.RootNode()
	ms := qc.Matches(g.query, root, src)
	for m := ms.Next(); m != nil; m = ms.Next() {
		for _, c := range m.Captures {
			h := g.caps[c.Index]
			if !h.ok {
				continue
			}
			s, e := int(c.Node.StartByte()), int(c.Node.EndByte())
			if s >= e || e <= from || s >= to {
				continue
			}
			r := rank{bare: g.bare[m.PatternIndex], weak: h.weak, pattern: m.PatternIndex + base}
			out = append(out, capture{start: s, end: e, style: h.style, rank: r})
		}
	}
	return out
}

// flatten turns captures into the spans of [from, to): sorted,
// non-overlapping, without the default style, adjacent spans of one style
// merged.
//
// Captures are the ranges of nodes of one tree (or of an inner layer inside
// a node of the outer one), so any two are nested or disjoint. The innermost
// capture wins over every capture around it (an escape inside a string).
// Of captures of the same range, the one that beats the others is drawn. The sweep keeps the open captures on a stack, innermost on top; it
// is linear after the sort.
func flatten(caps []capture, from, to int) []Span {
	slices.SortFunc(caps, func(a, b capture) int {
		if a.start != b.start {
			return cmp.Compare(a.start, b.start)
		}
		if a.end != b.end {
			return cmp.Compare(b.end, a.end) // the outer one first
		}
		switch {
		case a.rank.beats(b.rank):
			return 1 // the winner last, on top of the stack
		case b.rank.beats(a.rank):
			return -1
		}
		return 0
	})
	var out []Span
	emit := func(s, e int, st Style) {
		s, e = max(s, from), min(e, to)
		if s >= e || st == (Style{}) {
			return
		}
		if n := len(out); n > 0 && out[n-1].End == s && out[n-1].Style == st {
			out[n-1].End = e
			return
		}
		out = append(out, Span{Start: s, End: e, Style: st})
	}
	var stack []capture
	pos := from
	// pop closes every open capture that ends at or before limit, drawing
	// its rest.
	pop := func(limit int) {
		for n := len(stack); n > 0 && stack[n-1].end <= limit; n = len(stack) {
			top := stack[n-1]
			emit(pos, top.end, top.style)
			pos = max(pos, top.end)
			stack = stack[:n-1]
		}
	}
	for _, c := range caps {
		pop(c.start)
		if n := len(stack); n > 0 {
			emit(pos, c.start, stack[n-1].style)
			// Nested by construction; clipped so that a crossing range
			// could never let the stack go out of order.
			c.end = min(c.end, stack[n-1].end)
		}
		pos = max(pos, c.start)
		stack = append(stack, c)
	}
	pop(math.MaxInt)
	return out
}

// inlineNode is one inline node of a markdown block tree: its extent, and
// the ranges the inline grammar parses for it, which leave out its named
// children (the continuation markers of a quote, for example) as other
// editors do.
type inlineNode struct {
	full  ts.Range
	parts []ts.Range
}

// inlineNodes returns the inline nodes of the block tree that end after
// from, in order.
func inlineNodes(tree *ts.Tree, from int) []inlineNode {
	var out []inlineNode
	c := tree.Walk()
	defer c.Close()
	for {
		n := c.Node()
		descend := int(n.EndByte()) > from
		if descend && n.Kind() == inlineKind {
			descend = false
			r := n.Range()
			in := inlineNode{full: r}
			start, startPoint := r.StartByte, r.StartPoint
			for i := uint(0); i < n.NamedChildCount(); i++ {
				ch := n.NamedChild(i).Range()
				if ch.StartByte > start {
					in.parts = append(in.parts, ts.Range{StartByte: start, EndByte: ch.StartByte, StartPoint: startPoint, EndPoint: ch.StartPoint})
				}
				if ch.EndByte > start {
					start, startPoint = ch.EndByte, ch.EndPoint
				}
			}
			if r.EndByte > start {
				in.parts = append(in.parts, ts.Range{StartByte: start, EndByte: r.EndByte, StartPoint: startPoint, EndPoint: r.EndPoint})
			}
			out = append(out, in)
		}
		if descend && c.GotoFirstChild() {
			continue
		}
		for !c.GotoNextSibling() {
			if !c.GotoParent() {
				return out
			}
		}
	}
}
