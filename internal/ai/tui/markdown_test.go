package tui

import (
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"devtools/internal/screen"
	"devtools/internal/syntax"
	"devtools/internal/ui"
)

// shape is what a test compares of a block: everything but its version.
func shape(bs []mdBlock) string {
	var out string
	for _, b := range bs {
		out += fmt.Sprintf("%d %q lines=%q items=%v rows=%q lang=%q code=%q closed=%v\n", b.kind, b.src, b.lines, b.items, b.rows, b.lang, b.code, b.closed)
	}
	return out
}

func TestAMessageParsedAsItStreamsEqualsItParsedWhole(t *testing.T) {
	for _, step := range []int{1, 3, 7, 40} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			var d mdDoc
			defer d.close()
			for end := step; ; end += step {
				end = min(end, len(markdownText))
				d.update(markdownText[:end], false)
				var whole mdDoc
				whole.update(markdownText[:end], false)
				if got, want := shape(d.blocks), shape(whole.blocks); got != want {
					t.Fatalf("after %d bytes the streamed parse is\n%s\nwant\n%s", end, got, want)
				}
				// A fence that streams is highlighted from its Doc as it
				// would be whole.
				if n := len(d.blocks); n > 0 && d.blocks[n-1].kind == mdFence && !d.blocks[n-1].closed {
					b := &d.blocks[n-1]
					if got, want := d.spansOf(b), syntax.Highlight(b.lang, []byte(b.code)); !reflect.DeepEqual(got, want) {
						t.Fatalf("after %d bytes the streamed fence is highlighted %v, want %v", end, got, want)
					}
				}
				whole.close()
				if end == len(markdownText) {
					break
				}
			}
		})
	}
}

func TestTheBlocksOfAMessage(t *testing.T) {
	var d mdDoc
	defer d.close()
	d.update(markdownText, true)
	var kinds []mdKind
	for _, b := range d.blocks {
		kinds = append(kinds, b.kind)
	}
	want := []mdKind{mdHeading, mdPara, mdQuote, mdTable, mdList, mdFence, mdRule, mdPara}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("the blocks are %v, want %v\n%s", kinds, want, shape(d.blocks))
	}
	table := d.blocks[3]
	if !reflect.DeepEqual(table.rows, [][]string{{"Case", "Before", "After"}, {"small", "1.2ms", "0.8ms"}, {"large", "140ms", "61ms"}}) {
		t.Fatalf("the table is %q", table.rows)
	}
	list := d.blocks[4]
	if len(list.items) != 3 || list.items[2].depth != 1 || list.items[2].text != "nested item" {
		t.Fatalf("the list is %+v", list.items)
	}
	if f := d.blocks[5]; f.lang != "go" || !f.closed || f.code[:len("// Parse")] != "// Parse" {
		t.Fatalf("the fence is %+v", f)
	}
}

func TestInlineMarkdown(t *testing.T) {
	st := newStyles(ui.Theme{}, 0)
	spans := inline("a **b** `c` [d](https://e.example) _f_ \\*g\\*", st.ink, st)
	type got struct {
		text string
		bold bool
		link string
	}
	var gs []got
	for _, sp := range spans {
		gs = append(gs, got{sp.Text, sp.Style.Attrs&screen.Bold != 0, sp.Style.Link})
	}
	var text string
	for _, g := range gs {
		text += g.text
	}
	if text != "a b c d f *g*" {
		t.Fatalf("the text is %q (%+v)", text, gs)
	}
	var bold, linked bool
	for _, g := range gs {
		bold = bold || (g.text == "b" && g.bold)
		linked = linked || (g.text == "d" && g.link == "https://e.example")
	}
	if !bold || !linked {
		t.Fatalf("the spans are %+v", gs)
	}
}

func TestParsingALongFenceCopiesItsTextOnlyAFewTimes(t *testing.T) {
	var b strings.Builder
	b.WriteString("```go\n")
	for i := range 10000 {
		fmt.Fprintf(&b, "x := %d // %s\n", i, strings.Repeat("y", 60))
	}
	src := b.String()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	blocks, _ := parseBlocks(src)
	runtime.ReadMemStats(&after)
	if len(blocks) != 1 || blocks[0].src != src {
		t.Fatalf("parsed %d blocks", len(blocks))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 20*uint64(len(src)) {
		t.Fatalf("parsing %d bytes allocated %d", len(src), alloc)
	}
}

func TestAFinishedMessageClosesAFenceAtItsEnd(t *testing.T) {
	text := "Here:\n\n```go\nx := 1\n```"
	var d mdDoc
	defer d.close()
	d.update(text, false)
	if f := d.blocks[len(d.blocks)-1]; f.kind != mdFence || f.closed {
		t.Fatalf("a streaming fence whose closing line has not ended closed: %+v", f)
	}
	d.update(text, true)
	f := d.blocks[len(d.blocks)-1]
	if f.kind != mdFence || !f.closed || f.code != "x := 1" {
		t.Fatalf("the fence of the finished message is %+v", f)
	}
	var whole mdDoc
	defer whole.close()
	whole.update(text, true)
	if got, want := shape(whole.blocks), shape(d.blocks); got != want {
		t.Fatalf("parsed whole\n%s\nwant\n%s", got, want)
	}
}

func TestANarrowTableWrapsItsCellsAtWords(t *testing.T) {
	st := newStyles(ui.Theme{}, 0)
	cell := "breaks a long cell between its words"
	e := tableElement([][]string{{"name", "what it does"}, {"wrap", cell}}, st)
	const w = 24
	h := e.Measure(w)
	if h <= 3 {
		t.Fatalf("the table takes %d lines at %d cells, want its cell wrapped", h, w)
	}
	cv := screen.New(w, h)
	e.Draw(cv)
	var lines []string
	for _, l := range cv.Lines() {
		lines = append(lines, regexp.MustCompile("\x1b\\[[0-9;]*m").ReplaceAllString(l, ""))
	}
	text := strings.Join(lines, "\n")
	if strings.Contains(text, st.theme.Glyph(ui.GlyphEllipsis)) {
		t.Fatalf("a cell was cut:\n%s", text)
	}
	var words []string
	for _, l := range lines[2:] {
		_, right, _ := strings.Cut(l, st.theme.Glyph(ui.GlyphDividerV))
		words = append(words, strings.Fields(right)...)
	}
	if got := strings.Join(words, " "); got != cell {
		t.Fatalf("the cell reads %q, want %q:\n%s", got, cell, text)
	}

	// A column gives way down to its longest word before any word breaks.
	if got := fitColumns([]int{4, 36}, []int{4, 7}, 12); !slices.Equal(got, []int{4, 8}) {
		t.Fatalf("fitColumns gives %v", got)
	}
	if got := fitColumns([]int{10, 10}, []int{10, 10}, 12); !slices.Equal(got, []int{6, 6}) {
		t.Fatalf("fitColumns past the words gives %v", got)
	}
	if got := fitColumns([]int{10, 7}, []int{8, 1}, 9); !slices.Equal(got, []int{8, 1}) {
		t.Fatalf("fitColumns with a column of short words gives %v", got)
	}
}

func TestATableColumnPastTheEdgeTakesNoLines(t *testing.T) {
	st := newStyles(ui.Theme{}, 0)
	e := tableElement([][]string{{"aaa", "bbb", "ccc"}, {"x", "y", strings.Repeat("abc ", 80)}}, st)
	if h := e.Measure(10); h != 3 {
		t.Fatalf("the table takes %d lines at 10 cells, want 3: its last column is not drawn", h)
	}
	cv := screen.New(10, 3)
	e.Draw(cv)
}
