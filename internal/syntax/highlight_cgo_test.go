//go:build cgo

package syntax

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
)

// sample reads testdata/samples/<lang>.txt.
func sample(t testing.TB, lang string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "samples", lang+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// full is the spans of a whole source from one full parse, without the
// cache.
func full(lang string, src []byte) []Span {
	d := NewDoc(lang)
	defer d.Close()
	d.Append(src)
	return d.Spans()
}

// styles is the style of every byte of an n-byte source under spans.
func styles(n int, spans []Span) []Style {
	out := make([]Style, n)
	for _, s := range spans {
		for i := s.Start; i < s.End && i < n; i++ {
			out[i] = s.Style
		}
	}
	return out
}

var roleNames = map[ui.Role]string{
	ui.RoleInk: "ink", ui.RoleStrong: "strong", ui.RoleMuted: "muted", ui.RoleComment: "comment",
	ui.RoleAccent: "accent", ui.RoleWarning: "warning", ui.RoleError: "error", ui.RoleElsewhere: "elsewhere",
}

func (s Style) String() string {
	out := roleNames[s.Role]
	if s.Bold {
		out += "+bold"
	}
	if s.Italic {
		out += "+italic"
	}
	if s.Underline {
		out += "+underline"
	}
	return out
}

// listing prints spans one per line with the text they cover.
func listing(src []byte, spans []Span) string {
	var b strings.Builder
	for _, s := range spans {
		fmt.Fprintf(&b, "%d-%d %s %q\n", s.Start, s.End, s.Style, src[s.Start:s.End])
	}
	return b.String()
}

// checkSpans fails unless spans are sorted, non-empty, non-overlapping,
// inside src, and never of the default style.
func checkSpans(t *testing.T, src []byte, spans []Span) {
	t.Helper()
	end := 0
	for i, s := range spans {
		if s.Start < end || s.Start >= s.End || s.End > len(src) || s.Style == (Style{}) {
			t.Fatalf("span %d %+v is out of order, empty, outside the %d bytes or unstyled (previous end %d)", i, s, len(src), end)
		}
		end = s.End
	}
}

// styleAt is the style of the first occurrence of what in src.
func styleAt(t *testing.T, src []byte, spans []Span, what string) Style {
	t.Helper()
	i := bytes.Index(src, []byte(what))
	if i < 0 {
		t.Fatalf("%q is not in the source", what)
	}
	return styles(len(src), spans)[i]
}

// The predicates go-tree-sitter v0.25.0 parses but does not evaluate, which
// a query may use only where its copy says so in a "devtools:" comment.
var unevaluated = map[string]bool{"is-not? local": true}

func TestEveryQueryCompilesAgainstItsGrammar(t *testing.T) {
	names := make([]string, 0, len(langs))
	for name := range langs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			l := langs[name]
			for _, g := range []*grammar{l.block, l.inline} {
				if g == nil {
					continue
				}
				if err := g.load(); err != nil {
					t.Fatal(err)
				}
				for i := uint(0); i < g.query.PatternCount(); i++ {
					for _, p := range g.query.GeneralPredicates(i) {
						t.Errorf("%s: pattern %d uses #%s, which go-tree-sitter does not evaluate", g.name, i, p.Operator)
					}
					for _, p := range g.query.PropertyPredicates(i) {
						op := "is?"
						if !p.Positive {
							op = "is-not?"
						}
						if !unevaluated[op+" "+p.Property.Key] {
							t.Errorf("%s: pattern %d uses #%s %s, which go-tree-sitter does not evaluate", g.name, i, op, p.Property.Key)
						}
					}
					if s := g.query.PropertySettings(i); len(s) > 0 {
						t.Errorf("%s: pattern %d uses #set! %s, which devtools does not honour", g.name, i, s[0].Key)
					}
				}
				used := false
				for _, h := range g.caps {
					used = used || h.ok
				}
				if !used {
					t.Errorf("%s: no capture of the query is a highlight", g.name)
				}
			}
			// The sample of the language parses and gets every kind of
			// span the checks below rely on.
			src := sample(t, name)
			spans := full(name, src)
			checkSpans(t, src, spans)
			if len(spans) == 0 {
				t.Fatalf("the sample of %s gets no spans", name)
			}
		})
	}
}

func TestEveryFenceAliasPicksAGrammar(t *testing.T) {
	for _, alias := range []string{
		"sh", "zsh", "bash", "ts", "typescript", "tsx", "js", "javascript", "py", "python", "yml", "yaml",
		"rs", "rust", "c", "go", "golang", "md", "markdown", "patch", "diff",
		"lua", "toml", "json", "html", "css",
	} {
		if _, ok := aliases[alias]; !ok {
			t.Errorf("the fence name %q has no alias", alias)
		}
	}
	reached := map[string]bool{}
	for alias, name := range aliases {
		got, ok := Lang(alias)
		if !ok || got != name {
			t.Errorf("Lang(%q) = %q, %v; want %q", alias, got, ok, name)
		}
		if lookup(name) == nil {
			t.Errorf("the alias %q names %q, which has no grammar", alias, name)
		}
		reached[name] = true
	}
	for name := range langs {
		if !reached[name] || aliases[name] != name {
			t.Errorf("the grammar %q is not named by an alias of its own name", name)
		}
	}
	for in, want := range map[string]string{
		"Go": "go", "go title=main.go": "go", ".go": "go", "{.python}": "python", " ZSH ": "bash", "H": "c",
	} {
		if got, ok := Lang(in); !ok || got != want {
			t.Errorf("Lang(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for in, want := range map[string]string{
		"main.go": "go", "a/b/c.test.tsx": "tsx", "x.PY": "python", "Makefile": "", "dir.d/README": "", "a.nix": "",
		// A file name is not an info string: its whole extension counts.
		"notes.go backup": "", "a.go\tb": "", "a. go": "", "a.{go}": "",
	} {
		if got, _ := LangOfPath(in); got != want {
			t.Errorf("LangOfPath(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestAnUnknownLanguageIsDrawnPlain(t *testing.T) {
	src := []byte("let x = 1 in x\n")
	// Nix, SQL and C++ were left out of the set (queries/VERSIONS).
	for _, lang := range []string{"", "nix", "sql", "cpp", "c++", "brainfuck", "  ", "go-ish"} {
		if spans := Highlight(lang, src); spans != nil {
			t.Errorf("Highlight(%q) = %v, want no spans", lang, spans)
		}
		d := NewDoc(lang)
		d.Append(src)
		if spans := d.Spans(); spans != nil {
			t.Errorf("a Doc of %q has spans %v", lang, spans)
		}
		if d.Len() != len(src) {
			t.Errorf("a plain Doc of %q keeps %d bytes, want %d", lang, d.Len(), len(src))
		}
		d.Close()
	}
	if spans := Highlight("go", nil); spans != nil {
		t.Errorf("an empty source has spans %v", spans)
	}
}

func TestAKeywordStringAndCommentGetTheirRoles(t *testing.T) {
	for _, c := range []struct {
		lang, src                  string
		keyword, str, comment, fun string
	}{
		{"go", "// add returns the sum.\nfunc add(a, b int) int {\n\ts := \"sum\"\n\treturn a + b + len(s) + 0x1f\n}\n",
			"func", `"sum"`, "// add", "add("},
		{"python", "# add returns the sum.\ndef add(a, b):\n    s = 'sum'\n    return a + b + len(s) if True else None\n",
			"def", "'sum'", "# add", "add("},
	} {
		t.Run(c.lang, func(t *testing.T) {
			src := []byte(c.src)
			spans := full(c.lang, src)
			checkSpans(t, src, spans)
			for what, want := range map[string]Style{
				c.keyword:  {Role: ui.RoleAccent},
				c.str:      {Role: ui.RoleStrong},
				c.comment:  {Role: ui.RoleComment},
				c.fun:      {Role: ui.RoleStrong, Bold: true},
				"return a": {Role: ui.RoleAccent},
				"int":      {Role: ui.RoleAccent, Italic: true},
				"None":     {Role: ui.RoleWarning},
				"0x1f":     {Role: ui.RoleWarning},
			} {
				if !bytes.Contains(src, []byte(what)) {
					continue
				}
				if got := styleAt(t, src, spans, what); got != want {
					t.Errorf("%q is drawn %s, want %s", what, got, want)
				}
			}
			golden.Assert(t, "roles-"+c.lang, listing(src, spans))
		})
	}
}

func TestTheInnermostCaptureWins(t *testing.T) {
	src := []byte("package p\n\nvar s = \"a\\tb\"\n")
	spans := full("go", src)
	checkSpans(t, src, spans)
	str := bytes.IndexByte(src, '"')
	esc := bytes.Index(src, []byte(`\t`))
	st := styles(len(src), spans)
	for i, want := range map[int]Style{
		str:     {Role: ui.RoleStrong},  // the opening quote: the string
		str + 1: {Role: ui.RoleStrong},  // a
		esc:     {Role: ui.RoleWarning}, // the escape inside the string
		esc + 1: {Role: ui.RoleWarning},
		esc + 2: {Role: ui.RoleStrong}, // b: the string again
		esc + 3: {Role: ui.RoleStrong}, // the closing quote
	} {
		if st[i] != want {
			t.Errorf("byte %d (%q) is drawn %s, want %s\n%s", i, src[i], st[i], want, listing(src, spans))
		}
	}
}

func TestVariablesAndOperatorsKeepTheDefaultStyle(t *testing.T) {
	for _, name := range []string{"variable", "variable.parameter", "variable.builtin", "operator", "property", "punctuation.bracket", "punctuation.delimiter"} {
		h := captureHighlight(name)
		if !h.ok || h.style != (Style{}) {
			t.Errorf("capture %q: %+v, want a highlight of the default style", name, h)
		}
	}
	for _, c := range []struct{ lang, src string }{
		{"go", "package p\n\nfunc f() {\n\tsum := first + second*third.field\n\t_ = sum\n}\n"},
		{"python", "sum = first + second * third.field\n"},
		{"javascript", "let sum = first + second * third.field;\n"},
	} {
		src := []byte(c.src)
		spans := full(c.lang, src)
		st := styles(len(src), spans)
		line := bytes.Index(src, []byte("sum "))
		end := line + bytes.IndexByte(src[line:], '\n')
		for i := line; i < end; i++ {
			if st[i] != (Style{}) && src[i] != ';' {
				t.Errorf("%s: byte %d (%q) of %q is drawn %s, want the default style\n%s", c.lang, i, src[i], src[line:end], st[i], listing(src, spans))
			}
		}
	}
}

func TestAppendingToADocMatchesAFullParse(t *testing.T) {
	names := make([]string, 0, len(langs))
	for name := range langs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		src := sample(t, name)
		for _, piece := range []string{"line", "7 bytes"} {
			t.Run(name+"/"+piece, func(t *testing.T) {
				d := NewDoc(name)
				defer d.Close()
				for at := 0; at < len(src); {
					next := at + 7
					if piece == "line" {
						next = at + bytes.IndexByte(src[at:], '\n') + 1
						if next == at {
							next = len(src)
						}
					}
					next = min(next, len(src))
					d.Append(src[at:next])
					at = next
					compareSpans(t, src[:at], d.Spans(), full(name, src[:at]))
					// The bound the next append searches for the
					// first error from holds: no error starts before it.
					if d.tree != nil {
						b, _, ok := firstError(d.tree, d.clean)
						want, _, wantOK := firstError(d.tree, 0)
						if b != want || ok != wantOK {
							t.Errorf("after %d bytes, the first error from byte %d is %d (%v), from the start %d (%v)", at, d.clean, b, ok, want, wantOK)
						}
					}
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

// compareLines fails at the first line of text whose styles differ between
// got (incremental) and want (a full parse).
func compareLines(t *testing.T, text []byte, got, want []Span) {
	t.Helper()
	g, w := styles(len(text), got), styles(len(text), want)
	start := 0
	for n, line := range bytes.SplitAfter(text, []byte("\n")) {
		end := start + len(line)
		if !slices.Equal(g[start:end], w[start:end]) {
			t.Errorf("after %d bytes, line %d %q differs from a full parse\nincremental:\n%sfull:\n%s",
				len(text), n+1, line, listing(text, clip(got, start, end)), listing(text, clip(want, start, end)))
			return
		}
		start = end
	}
}

// compareSpans fails unless got (incremental) and want (a full parse) are
// the same spans, first showing the first line whose styles differ.
func compareSpans(t *testing.T, text []byte, got, want []Span) {
	t.Helper()
	compareLines(t, text, got, want)
	if !t.Failed() && !slices.Equal(got, want) {
		t.Errorf("after %d bytes, the spans differ from a full parse in their bounds\nincremental:\n%sfull:\n%s",
			len(text), listing(text, got), listing(text, want))
	}
}

// clip returns the spans that intersect [from, to).
func clip(spans []Span, from, to int) []Span {
	var out []Span
	for _, s := range spans {
		if s.End > from && s.Start < to {
			out = append(out, s)
		}
	}
	return out
}

func TestSourceOverOneMiBIsDrawnPlain(t *testing.T) {
	line := []byte("var x = \"a string of some length\" // and a comment\n")
	src := append([]byte("package p\n"), bytes.Repeat(line, MaxSource/len(line)+1)...)
	if len(src) <= MaxSource {
		t.Fatalf("the source has %d bytes, want more than %d", len(src), MaxSource)
	}
	// Time is not what this test is about: half a MiB may take longer
	// than ParseBudget on a slow machine.
	defer func(b time.Duration) { parseBudget = b }(parseBudget)
	parseBudget = time.Minute
	if spans := Highlight("go", src); spans != nil {
		t.Fatalf("a source of %d bytes has %d spans", len(src), len(spans))
	}
	if spans := Highlight("go", src[:4<<10]); len(spans) == 0 {
		t.Fatal("4 KB of the same source have no spans")
	}

	// A Doc growing past the bound drops its spans for good.
	d := NewDoc("go")
	defer d.Close()
	d.Append(src[:MaxSource/2])
	if len(d.Spans()) == 0 {
		t.Fatal("half a MiB in a Doc has no spans")
	}
	d.Append(src[MaxSource/2:])
	d.Append(line)
	if d.Spans() != nil || d.tree != nil || d.parser != nil {
		t.Fatal("a Doc over MaxSource keeps its spans, tree or parser")
	}
}

func TestAParsePastItsDeadlineIsDrawnPlain(t *testing.T) {
	src := goFile(40)
	if len(full("go", src)) == 0 {
		t.Fatal("the source has no spans within the normal budget")
	}
	defer func(b time.Duration) { parseBudget = b }(parseBudget)
	parseBudget = 0

	c := newCache(8, 1<<20, 8, 1<<20)
	if spans := c.highlight("go", src); spans != nil {
		t.Fatalf("a parse past its deadline gives %d spans", len(spans))
	}

	// A Doc whose parse ran past its deadline stays plain, even with time
	// to spare: it would only take longer as it grows.
	d := NewDoc("go")
	defer d.Close()
	d.Append(src)
	if d.Spans() != nil || d.tree != nil {
		t.Fatal("a Doc keeps spans or a tree after a parse past its deadline")
	}
	parseBudget = ParseBudget
	d.Append([]byte("var more = 1\n"))
	if d.Spans() != nil {
		t.Fatal("a Doc that ran past its deadline has spans again")
	}
	// The parser was reset: a new parse of another source works.
	if spans := full("go", src[:1<<10]); len(spans) == 0 {
		t.Fatal("a parse after a cancelled one gives no spans")
	}
}

func TestTheCacheClosesTheTreeOfAnEvictedDoc(t *testing.T) {
	a := []byte("package a\n\nfunc A() {}\n")
	b := []byte("package b\n\nfunc B() {}\n")
	docOf := func(c *cache, src []byte) *Doc {
		for _, e := range c.docs {
			if bytes.Equal(e.doc.text, src) {
				return e.doc
			}
		}
		t.Fatalf("the cache keeps no Doc of %q", src)
		return nil
	}
	closed := func(d *Doc) bool { return d.closed && d.tree == nil && d.parser == nil }

	t.Run("past the Doc bound", func(t *testing.T) {
		c := newCache(8, 1<<20, 1, 1<<20)
		want := c.highlight("go", a)
		da := docOf(c, a)
		c.highlight("go", b)
		if !closed(da) {
			t.Fatal("the Doc pushed out by a newer one is not closed")
		}
		if got := c.highlight("go", a); !slices.Equal(got, want) {
			t.Fatal("the entry of a closed Doc lost its spans")
		}
	})
	t.Run("with its entry", func(t *testing.T) {
		c := newCache(1, 1<<20, 8, 1<<20)
		c.highlight("go", a)
		da := docOf(c, a)
		c.highlight("go", b)
		if !closed(da) {
			t.Fatal("the Doc of an evicted entry is not closed")
		}
		if len(c.entries) != 1 || len(c.docs) != 1 {
			t.Fatalf("the cache keeps %d entries and %d Docs, want 1 and 1", len(c.entries), len(c.docs))
		}
	})
	t.Run("too large to keep", func(t *testing.T) {
		c := newCache(8, 1<<20, 8, len(a)-1)
		c.highlight("go", a)
		if len(c.docs) != 0 {
			t.Fatal("the cache keeps a Doc over its text bound")
		}
	})
}

func TestAGrowingSourceContinuesItsDoc(t *testing.T) {
	src := sample(t, "go")
	c := newCache(8, 1<<20, 8, 1<<20)
	half := bytes.Index(src, []byte("type Point"))
	c.highlight("go", src[:half])
	d := c.docs[0].doc
	got := c.highlight("go", src)
	if len(c.docs) != 1 || c.docs[0].doc != d {
		t.Fatal("the grown source did not continue the Doc of its prefix")
	}
	compareLines(t, src, got, full("go", src))
	if again := c.highlight("go", src); &again[0] != &got[0] {
		t.Fatal("the same source is not served from the cache")
	}
	// The prefix keeps its own spans.
	compareLines(t, src[:half], c.highlight("go", src[:half]), full("go", src[:half]))
}

func TestMarkdownHighlightsItsInlineContent(t *testing.T) {
	src := sample(t, "markdown")
	spans := full("markdown", src)
	checkSpans(t, src, spans)
	for what, want := range map[string]Style{
		"A small document": {Role: ui.RoleStrong, Bold: true},
		"emphasis":         {Italic: true},
		"strong":           {Bold: true},
		"inline code":      {Role: ui.RoleStrong},
		"https://":         {Role: ui.RoleAccent, Underline: true},
	} {
		if got := styleAt(t, src, spans, what); got != want {
			t.Errorf("%q is drawn %s, want %s\n%s", what, got, want, listing(src, spans))
		}
	}
}

func TestEveryStyleIsDrawnInTheSixteenColours(t *testing.T) {
	var th ui.Theme // the zero theme is the palette tier
	for name, s := range captureStyles {
		f := th.Face(s.Role, ui.GroundNone)
		if f.Fg.Kind == ui.PaintRGB || (f.Fg.Kind == ui.PaintPalette && f.Fg.V > 15) {
			t.Errorf("capture %q is drawn in %+v, not one of the 16 colours", name, f.Fg)
		}
	}
}

// goFile is a Go source of the sample's declarations repeated n times
// under distinct names: about 25 lines each.
func goFile(n int) []byte {
	src, err := os.ReadFile(filepath.Join("testdata", "samples", "go.txt"))
	if err != nil {
		panic(err)
	}
	head, body, _ := bytes.Cut(src, []byte("// Greeting"))
	out := bytes.Clone(head)
	for i := range n {
		r := strings.NewReplacer("Greet", fmt.Sprintf("Greet%d", i), "Point", fmt.Sprintf("Point%d", i))
		out = append(out, r.Replace("// Greeting"+string(body))...)
	}
	return out
}

// BenchmarkIncrementalAppendOfALine streams a Go function into a block,
// a line at a time, as a model writes it: the function is still open
// (no closing brace yet), so every parse recovers from the error at the
// end. The block starts at size lines of declarations and grows by 50
// lines before it starts again.
func BenchmarkIncrementalAppendOfALine(b *testing.B) {
	for _, size := range []struct {
		name  string
		decls int
	}{{"150 lines", 6}, {"2000 lines", 80}} {
		b.Run(size.name, func(b *testing.B) {
			base := append(goFile(size.decls), "func streamed() {\n"...)
			var d *Doc
			reset := func() {
				d.Close()
				d = NewDoc("go")
				d.Append(base)
			}
			reset()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i%50 == 0 && i > 0 {
					b.StopTimer()
					reset()
					b.StartTimer()
				}
				d.Append(fmt.Appendf(nil, "\tv%d := fmt.Sprintf(%q, i) // line %d\n", i, "text", i))
			}
			b.StopTimer()
			if d.Spans() == nil {
				b.Fatal("the Doc lost its spans")
			}
			d.Close()
		})
	}
}

func BenchmarkFullHighlightOfAGoFile(b *testing.B) {
	src := goFile(80)
	b.SetBytes(int64(len(src)))
	for i := 0; i < b.N; i++ {
		if full("go", src) == nil {
			b.Fatal("no spans")
		}
	}
}

func TestATieGoesToTheSpecificPattern(t *testing.T) {
	for _, c := range []struct {
		lang, src, what string
		want            Style
	}{
		// Old style: the specific pattern first, the catch-all after it.
		{"go", "package p\n\nfunc f() { b.WriteString(x) }\n", "WriteString", Style{Role: ui.RoleStrong, Bold: true}},
		{"go", "package p\n\nfunc f() { _ = b.field }\n", "field", Style{}},
		{"json", "{\"key\": \"value\"}\n", "\"key\"", Style{}},
		{"json", "{\"key\": \"value\"}\n", "\"value\"", Style{Role: ui.RoleStrong}},
		// New style: the catch-all first, the specific pattern after it.
		{"yaml", "key: value\n", "key", Style{}},
		{"yaml", "key: value\n", "value", Style{Role: ui.RoleStrong}},
		{"python", "MAX_DEPTH = Node(1)\n", "MAX_DEPTH", Style{Role: ui.RoleWarning}},
		{"python", "MAX_DEPTH = Node(1)\n", "Node", Style{Role: ui.RoleStrong, Bold: true}},
		{"python", "x = Node\n", "Node", Style{Role: ui.RoleAccent, Italic: true}},
		// Inherited: TypeScript's own patterns come before JavaScript's.
		{"typescript", "let p: Point = make();\n", "Point", Style{Role: ui.RoleAccent, Italic: true}},
		{"typescript", "let p: Point = make();\n", "make", Style{Role: ui.RoleStrong, Bold: true}},
	} {
		src := []byte(c.src)
		spans := full(c.lang, src)
		if got := styleAt(t, src, spans, c.what); got != c.want {
			t.Errorf("%s: %q in %q is drawn %s, want %s\n%s", c.lang, c.what, c.src, got, c.want, listing(src, spans))
		}
	}
}

func TestAnAppendIsDrawnSpanForSpanAsAFullParse(t *testing.T) {
	for _, c := range []struct {
		name, lang string
		pieces     []string
	}{
		// The error recovery of the first piece reads "t" as a type and
		// the rest as broken; a fresh parse of both reads a string.
		{"a Rust string closed by the next append", "rust", []string{"t{n\"{:g}}", "\""}},
		{"a Rust string closed inside a function", "rust", []string{"fn main() {\n    let s = 1;\n    t{n\"{:g}}", "\"", "\n}\n"}},
		// The raw string runs on past the start of the appended line:
		// it is one span, not two that meet.
		{"a Go raw string over the start of the appended line", "go", []string{"package p\n\nvar s = `a\nb\nc`", "\n"}},
		{"a Go comment streamed a line at a time", "go", []string{"package p\n\n/* a\n", "b\n", "c */\n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := NewDoc(c.lang)
			defer d.Close()
			var text []byte
			for _, p := range c.pieces {
				d.Append([]byte(p))
				text = append(text, p...)
				compareSpans(t, text, d.Spans(), full(c.lang, text))
				if t.Failed() {
					return
				}
			}
		})
	}
}

func TestAnErrorIsParsedAgainWhenTextIsAppended(t *testing.T) {
	// The tree of an open block has its error at the end: the edit starts
	// there, and the declarations before it are kept.
	d := NewDoc("go")
	defer d.Close()
	src := append(goFile(2), "func open() {\n\tx := 1\n"...)
	d.Append(src)
	b, _, ok := firstError(d.tree, 0)
	if !ok || int(b) < bytes.Index(src, []byte("func open")) {
		t.Fatalf("the first error of an open function is at byte %d (%v), want inside it from byte %d", b, ok, bytes.Index(src, []byte("func open")))
	}
	// A tree without an error has no first error.
	whole := NewDoc("go")
	defer whole.Close()
	whole.Append(goFile(1))
	if b, _, ok := firstError(whole.tree, 0); ok {
		t.Fatalf("a complete file has its first error at byte %d", b)
	}
}

// pointerStore is go-pointer's table of the Go values C code holds a
// handle to; go-tree-sitter adds one entry per call it hands a Go value
// to tree-sitter, and must remove it when the call returns.
//
//go:linkname pointerStore github.com/mattn/go-pointer.store
var pointerStore map[unsafe.Pointer]any

func TestAParseLeavesNoHandleBehind(t *testing.T) {
	gosrc, md := sample(t, "go"), sample(t, "markdown")
	before := len(pointerStore)
	for range 50 {
		full("go", gosrc)
		full("markdown", md) // a parse per inline node
	}
	if after := len(pointerStore); after != before {
		t.Fatalf("100 Docs left %d handles in go-pointer's table, want none", after-before)
	}
}

func TestAShortParseAfterItsDeadlineIsDrawnPlain(t *testing.T) {
	// The parse is far too short to reach tree-sitter's own check of the
	// deadline, which comes after 100 parser operations.
	src := []byte(`"s"`)
	if len(full("json", src)) == 0 {
		t.Fatal("the source has no spans within the normal budget")
	}
	defer func(b time.Duration) { parseBudget = b }(parseBudget)
	parseBudget = 0
	if spans := full("json", src); spans != nil {
		t.Fatalf("a parse started after its deadline gives %v", spans)
	}

	// The inline parses of markdown share the block parse's deadline: once
	// it has passed, the next inline parse is not started.
	parseBudget = ParseBudget
	d := NewDoc("markdown")
	defer d.Close()
	d.Append([]byte(strings.Repeat("# a *heading*\n\n", 20)))
	if d.Spans() == nil {
		t.Fatal("the markdown has no spans within the normal budget")
	}
	nodes := inlineNodes(d.tree, 0)
	if len(nodes) != 20 {
		t.Fatalf("the markdown has %d inline nodes, want 20", len(nodes))
	}
	if _, ok := d.collectInline(nil, nodes, 0, time.Now().Add(-time.Millisecond)); ok {
		t.Fatal("the inline parses went on after their deadline")
	}
}

func TestALongParseIsCancelledAtItsDeadline(t *testing.T) {
	src := goFile(400)
	defer func(b time.Duration) { parseBudget = b }(parseBudget)
	parseBudget = time.Minute
	start := time.Now()
	if full("go", src) == nil {
		t.Fatal("the source has no spans without a deadline")
	}
	whole := time.Since(start)

	parseBudget = time.Millisecond
	start = time.Now()
	if spans := full("go", src); spans != nil {
		t.Fatalf("a parse of %d bytes within a millisecond gives %d spans", len(src), len(spans))
	}
	if cancelled := time.Since(start); cancelled > whole/2 {
		t.Fatalf("the cancelled parse took %v, the whole parse and highlight %v: it was not cancelled at its deadline", cancelled, whole)
	}
}

func TestAPlainDocKeepsNoText(t *testing.T) {
	big := bytes.Repeat([]byte("var x = 1\n"), (4<<20)/10)
	for _, c := range []struct {
		name, lang string
		first      []byte
	}{
		{"over MaxSource", "go", big},
		{"of a language without a grammar", "nix", []byte("let x = 1; in x\n")},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := NewDoc(c.lang)
			defer d.Close()
			d.Append(c.first)
			d.Append([]byte("var y = 2\n"))
			if want := len(c.first) + 10; d.Len() != want || d.text != nil || d.Spans() != nil {
				t.Fatalf("the plain Doc has Len %d (want %d), %d bytes of text and %d spans, want no text and no spans",
					d.Len(), want, len(d.text), len(d.Spans()))
			}
		})
	}
	t.Run("past its deadline", func(t *testing.T) {
		defer func(b time.Duration) { parseBudget = b }(parseBudget)
		d := NewDoc("go")
		defer d.Close()
		d.Append([]byte("package p\n"))
		parseBudget = 0
		d.Append([]byte("var x = 1\n"))
		if d.Len() != 20 || d.text != nil || d.Spans() != nil {
			t.Fatalf("the Doc past its deadline has Len %d, %d bytes of text and %d spans", d.Len(), len(d.text), len(d.Spans()))
		}
	})
}

func TestAGrowingSourceContinuesItsPlainDoc(t *testing.T) {
	src := goFile(2)
	other := bytes.Replace(src, []byte("package"), []byte("pkgname"), 1)
	more := []byte("var more = 1\n")
	c := newCache(8, 1<<20, 8, 1<<20)
	defer func(b time.Duration) { parseBudget = b }(parseBudget)
	parseBudget = 0
	if spans := c.highlight("go", src); spans != nil {
		t.Fatalf("a parse past its deadline gives %d spans", len(spans))
	}
	if len(c.docs) != 1 || c.docs[0].doc.text != nil || c.docText != 0 {
		t.Fatalf("the cache keeps %d Docs and %d bytes of their text, want the plain Doc and no text", len(c.docs), c.docText)
	}

	// With time to spare, the grown source continues the plain Doc and is
	// not parsed again; a source that did not grow from it is.
	parseBudget = ParseBudget
	if spans := c.highlight("go", append(bytes.Clone(src), more...)); spans != nil {
		t.Fatalf("the source grown from a plain one gives %d spans", len(spans))
	}
	if spans := c.highlight("go", append(bytes.Clone(other), more...)); len(spans) == 0 {
		t.Fatal("a source of the same length that did not grow from the plain one gives no spans")
	}
}
