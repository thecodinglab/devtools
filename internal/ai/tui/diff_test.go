package tui

import (
	"reflect"
	"strings"
	"testing"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/syntax"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

func TestARemovedAndAnAddedLineArePairedAndTheirChangedWordsMarked(t *testing.T) {
	type r = [][2]int
	long := strings.Repeat("a ", 130)
	cases := []struct {
		name         string
		old, new     string
		wantOld, wNw r
	}{
		{"one word", "\treturn nil", "\treturn err", r{{8, 11}}, r{{8, 11}}},
		{"moved indentation", "\tfoo(x)", "\t\tfoo(x)", r{{0, 1}}, r{{0, 2}}},
		{"two words joined over the space between them", "a := foo bar", "a := baz qux", r{{5, 12}}, r{{5, 12}}},
		{"a word added", "f(a)", "f(a, b)", nil, r{{3, 6}}},
		{"the same line", "x := 1", "x := 1", nil, nil},
		{"an empty removed line", "", "x := 1", nil, r{{0, 6}}},
		{"an empty added line", "x := 1", "", r{{0, 6}}, nil},
		{"two empty lines", "", "", nil, nil},
		{"a pair over the token bound", long + "a", long + "b", r{{0, len(long) + 1}}, r{{0, len(long) + 1}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotOld, gotNew := wordDiff(c.old, c.new)
			if !reflect.DeepEqual(gotOld, c.wantOld) || !reflect.DeepEqual(gotNew, c.wNw) {
				t.Errorf("wordDiff(%q, %q) = %v, %v; want %v, %v", c.old, c.new, gotOld, gotNew, c.wantOld, c.wNw)
			}
		})
	}
	if n := len(tokens(long + "a")); n != 261 || 2*n <= maxWordTokens {
		t.Fatalf("the long line has %d tokens; the case does not cross the bound of %d", n, maxWordTokens)
	}

	// A run of removed lines pairs with the run of added lines right
	// after it, line by line; the rest of the longer run and an added line
	// after a context line have no pair.
	files := parseDiff("@@ -1,4 +1,4 @@\n-a := 1\n-b := 2\n+a := 10\n c := 3\n+d := 4\n-e := 5\n")
	if len(files) != 1 {
		t.Fatalf("%d files", len(files))
	}
	lines := files[0].lines[1:]
	pairDiff(files[0].lines)
	want := [][][2]int{
		{{5, 6}}, // -a := 1, paired with +a := 10
		nil,      // -b := 2, no pair
		{{5, 7}}, // +a := 10
		nil,      //  c := 3
		nil,      // +d := 4, after a context line
		nil,      // -e := 5, nothing after it
	}
	for i, l := range lines {
		if !reflect.DeepEqual(l.changed, want[i]) {
			t.Errorf("line %d %c%q: changed %v, want %v", i, l.sign, l.text, l.changed, want[i])
		}
	}
}

// fileDiff is a diff of a Go file in two hunks: a signature and a body
// that change, a line removed alone and lines added alone.
const fileDiff = "@@ -8,7 +8,11 @@ import (\n" +
	" // Parse reads a config from src.\n" +
	"-func Parse(src string) (*Config, error) {\n" +
	"-\tif src == \"\" {\n" +
	"+func Parse(src string, opts Options) (*Config, error) {\n" +
	"+\tif strings.TrimSpace(src) == \"\" {\n" +
	" \t\treturn nil, errEmpty\n" +
	" \t}\n" +
	"-\treturn parse(src, 0)\n" +
	"+\tcfg, err := parse(src, opts.Depth)\n" +
	"+\tif err != nil {\n" +
	"+\t\treturn nil, fmt.Errorf(\"parse: %w\", err)\n" +
	"+\t}\n" +
	"+\treturn cfg, nil\n" +
	" }\n" +
	"@@ -40,5 +44,4 @@ func parse(src string, depth int) (*Config, error) {\n" +
	" \tfor _, line := range lines {\n" +
	"-\t\t// skip blank lines\n" +
	" \t\tif line == \"\" {\n" +
	" \t\t\tcontinue\n" +
	" \t\t}\n"

func TestAUnifiedDiffIsReadByTheCountsOfItsHunks(t *testing.T) {
	files := parseDiff(fileDiff)
	if len(files) != 1 || files[0].path != "" {
		t.Fatalf("files %+v", files)
	}
	var got []string
	for _, l := range files[0].lines {
		if l.sign == '@' || l.sign == 0 {
			got = append(got, string(rune(max(l.sign, '!'))))
			continue
		}
		got = append(got, string(l.sign)+itoa(l.old)+"/"+itoa(l.new))
	}
	want := "@  8/8 -9/0 -10/0 +0/9 +0/10  11/11  12/12 -13/0 +0/13 +0/14 +0/15 +0/16 +0/17  14/18 @  40/44 -41/0  42/45  43/46  44/47"
	if strings.Join(got, " ") != want {
		t.Errorf("lines\n got %s\nwant %s", strings.Join(got, " "), want)
	}

	// A removed line that reads like a file's header is still a line of
	// its hunk, and a line after the counts is a note.
	files = parseDiff("@@ -1,2 +1,1 @@\n--- not a header\n+++ nor this\n-x\n\\ No newline at end of file\n")
	if n := len(files); n != 1 {
		t.Fatalf("%d files", n)
	}
	var signs []byte
	for _, l := range files[0].lines {
		signs = append(signs, max(l.sign, '!'))
	}
	if string(signs) != "@-+-!" {
		t.Errorf("signs %q, want @-+-!", signs)
	}
}

// turnDiff is the diff of a whole turn as Codex reports it
// (turn/diff/updated): git's headers, two files, one of them new.
const turnDiff = "diff --git a/internal/a.go b/internal/a.go\n" +
	"index 83db48f..bf269f4 100644\n" +
	"--- a/internal/a.go\n" +
	"+++ b/internal/a.go\n" +
	"@@ -1,3 +1,3 @@\n" +
	" package a\n" +
	"-var x = 1\n" +
	"+var x = 2\n" +
	" \n" +
	"diff --git a/docs/new.md b/docs/new.md\n" +
	"new file mode 100644\n" +
	"index 0000000..e69de29\n" +
	"--- /dev/null\n" +
	"+++ b/docs/new.md\n" +
	"@@ -0,0 +1,2 @@\n" +
	"+# New\n" +
	"+text\n"

func TestAGitDiffOfATurnIsReadFileByFile(t *testing.T) {
	files := parseDiff(turnDiff)
	if len(files) != 2 || files[0].path != "internal/a.go" || files[1].path != "docs/new.md" {
		t.Fatalf("files %+v", files)
	}
	if n := len(files[0].lines); n != 5 {
		t.Errorf("the first file has %d lines, want a header and 4: %+v", n, files[0].lines)
	}
	if l := files[1].lines[2]; l.sign != '+' || l.text != "text" || l.new != 2 {
		t.Errorf("the new file's last line is %+v", l)
	}

	// A card whose one file carries a diff with git's headers shows each
	// file under its name. (The turn's diff of turn/diff/updated itself
	// stays with the Codex driver and reaches no card.)
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	item(c, harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone,
		Files: []harness.File{{Path: "internal/a.go", Op: harness.FileUpdate, Diff: turnDiff}}})
	feed(m)
	openCard(m, "f1")
	text := screenText(m)
	for _, want := range []string{"docs/new.md", "1 + # New", "2 + text", "2 + var x = 2", "2   - var x = 1"} {
		if !strings.Contains(text, want) {
			t.Errorf("the screen lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "index") || strings.Contains(text, "dev/null") {
		t.Errorf("the screen shows git's headers:\n%s", text)
	}
}

func TestAPathGitQuotedIsDecodedAndPicksItsGrammar(t *testing.T) {
	// git quotes a path with a byte outside ASCII, a quote or a control
	// character in it, the bytes past ASCII as octal escapes.
	diff := "diff --git \"a/caf\\303\\251.go\" \"b/caf\\303\\251.go\"\n" +
		"index 83db48f..bf269f4 100644\n" +
		"--- \"a/caf\\303\\251.go\"\n" +
		"+++ \"b/caf\\303\\251.go\"\n" +
		"@@ -1 +1 @@\n" +
		"-var x = 1\n" +
		"+var x = 2\n" +
		"diff --git \"a/say \\\"hi\\\".go\" \"b/say \\\"hi\\\".go\"\n" +
		"deleted file mode 100644\n" +
		"--- \"a/say \\\"hi\\\".go\"\n" +
		"+++ /dev/null\n" +
		"@@ -1 +0,0 @@\n" +
		"-package p\n" +
		"diff --git a/plain.go \"b/t\\tab.go\"\n" +
		"similarity index 100%\n" +
		"rename from plain.go\n" +
		"rename to \"t\\tab.go\"\n"
	files := parseDiff(diff)
	var paths []string
	for _, f := range files {
		paths = append(paths, f.path)
	}
	want := []string{"café.go", `say "hi".go`, "t\tab.go"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths %q, want %q", paths, want)
	}
	if lang, ok := syntax.LangOfPath(files[0].path); !ok || lang != "go" {
		t.Errorf("the grammar of %q is %q (%v), want go", files[0].path, lang, ok)
	}
}

func TestANoNewlineNoteKeepsAReplacementSideBySide(t *testing.T) {
	// The old file ended without a newline: git's note stands between the
	// removed line and the added one that replaced it.
	diff := "@@ -1,2 +1,2 @@\n" +
		" first line\n" +
		"-the old last line\n" +
		"\\ No newline at end of file\n" +
		"+the new last line\n"
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 140, 24, nil)
	item(c, harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone,
		Files: []harness.File{{Path: "notes.txt", Op: harness.FileUpdate, Diff: diff}}})
	feed(m)
	openCard(m, "f1")
	text := screenText(m)
	row := lineWith(text, "- the old last line")
	if !strings.Contains(row, "│2 + the new last line") {
		t.Errorf("the removed and the added line are not side by side: %q\n%s", row, text)
	}
	note := lineWith(text, "No newline")
	if !noteFollows(text, "- the old last line") || strings.Index(note, "No newline") > strings.Index(note, "│") {
		t.Errorf("the note is not under its line on the old side:\n%s", text)
	}

	// Unified, the note stays under the line it is about.
	m = newModel(t, c, 80, 24, nil)
	feed(m)
	openCard(m, "f1")
	text = screenText(m)
	if !noteFollows(text, "- the old last line") {
		t.Errorf("unified, the note does not follow its line:\n%s", text)
	}
}

// noteFollows reports whether the line of text after the first that
// holds s is git's note on a missing newline.
func noteFollows(text, s string) bool {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.Contains(l, s) {
			return i+1 < len(lines) && strings.Contains(lines[i+1], "No newline at end of file")
		}
	}
	return false
}

// rawDiff turns a raw string of a Go file into code: in the old file the
// line func f() {} is inside the string, in the new one it is a function.
const rawDiff = "@@ -1,5 +1,3 @@\n" +
	" package p\n" +
	" \n" +
	"-var s = `\n" +
	" func f() {}\n" +
	"-`\n"

func TestEachSideOfADiffIsHighlightedAsItsOwnFile(t *testing.T) {
	if syntax.Highlight("go", []byte("package p")) == nil {
		t.Skip("no grammars in this build (cgo off)")
	}
	lines := parseDiff(rawDiff)[0].lines
	highlightDiff("p/s.go", lines)
	fn := lines[4]
	if fn.text != "func f() {}" {
		t.Fatalf("line 4 is %+v", fn)
	}
	// the old side: the whole line is the raw string
	if len(fn.hlOld) != 1 || fn.hlOld[0].Start != 0 || fn.hlOld[0].End != len(fn.text) || fn.hlOld[0].Role != ui.RoleStrong {
		t.Errorf("the old side of %q has the spans %+v, want one string", fn.text, fn.hlOld)
	}
	// the new side: a keyword and a function
	if len(fn.hl) < 2 || fn.hl[0].Start != 0 || fn.hl[0].End != 4 || fn.hl[0].Role != ui.RoleAccent ||
		fn.hl[1].Start != 5 || fn.hl[1].End != 6 || !fn.hl[1].Bold {
		t.Errorf("the new side of %q has the spans %+v, want the keyword and the function", fn.text, fn.hl)
	}
	// the removed line opens the string on the old side
	if v := lines[3]; len(v.hl) < 2 || v.hl[0].Role != ui.RoleAccent || v.hl[len(v.hl)-1].Role != ui.RoleStrong {
		t.Errorf("the removed line %q has the spans %+v", v.text, v.hl)
	}
	// each side's spans are those of the side's own text
	newSide := syntax.Highlight("go", []byte("package p\n\nfunc f() {}\n"))
	var want []syntax.Span
	for _, s := range newSide {
		if s.Start >= 11 && s.End <= 22 {
			s.Start, s.End = s.Start-11, s.End-11
			want = append(want, s)
		}
	}
	if !reflect.DeepEqual(fn.hl, want) {
		t.Errorf("the new side's spans %+v differ from those of the new file %+v", fn.hl, want)
	}

	// A diff whose sides are over syntax.MaxSource is drawn plain.
	var b strings.Builder
	b.WriteString("@@ -0,0 +1,140000 @@\n")
	for range 140000 {
		b.WriteString("+x := 1\n")
	}
	huge := parseDiff(b.String())[0].lines
	highlightDiff("huge.go", huge)
	for _, l := range huge {
		if l.hl != nil {
			t.Fatalf("a line of a diff over the bound has spans: %+v", l)
		}
	}
}

// diffItem is the file_change item of the goldens of a diff.
func diffItem() harness.Item {
	return harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone,
		Files: []harness.File{{Path: "internal/config/parse.go", Op: harness.FileUpdate, Diff: fileDiff}}}
}

func diffScene(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
	userSaid(c, "u1", "Let Parse take options.")
	item(c, diffItem())
	feed(m)
	openCard(m, "f1")
}

func TestTheScreenOfADiffAt80ColumnsIsUnified(t *testing.T) {
	tieredScreens(t, "diff", harness.Claude, threeSizes[:1], func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		diffScene(t, c, m, clk)
		text := screenText(m)
		for _, want := range []string{" 9    - func Parse(src string) (*Config, error) {", "   9 + func Parse(src string, opts Options)", "11 11           return nil, errEmpty"} {
			if !strings.Contains(text, want) {
				t.Errorf("the unified diff lacks %q:\n%s", want, text)
			}
		}
	})
}

func TestTheScreenOfADiffAt120AndMoreIsSideBySide(t *testing.T) {
	tieredScreens(t, "diff", harness.Claude, threeSizes[1:], func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		diffScene(t, c, m, clk)
		text := screenText(m)
		row := lineWith(text, " 9 - func Parse(src string) (*Config, error) {")
		if !strings.Contains(row, "│ 9 + func Parse(src string, opts") {
			t.Errorf("the removed and the added line are not side by side: %q\n%s", row, text)
		}
		if row := lineWith(text, "41 -         // skip blank lines"); !strings.HasSuffix(row, "│") {
			t.Errorf("a removed line alone does not face a blank: %q", row)
		}
		// the changed words stand on the word ground; in the palette
		// tier in reverse video, on no ground elsewhere in the line
		x, y := cellOf(t, m, "TrimSpace")
		word, line := m.canvas.At(x, y).Style, m.canvas.At(x-12, y).Style
		if m.theme.HasGround(ui.GroundAddedWord) {
			if word.Bg.Kind != 3 || line.Bg.Kind != 3 || word.Bg == line.Bg {
				t.Errorf("the changed word is %+v, the line before it %+v: want two grounds", word, line)
			}
		} else if word.Attrs&screen.Reverse == 0 || line.Attrs&screen.Reverse != 0 || line.Bg != (screen.Color{}) {
			t.Errorf("the changed word is %+v, the line before it %+v", word, line)
		}
	})
}

// newFile is the diff Claude's driver makes of a Write that created a Go
// file: every line added.
const newFile = "@@ -0,0 +1,8 @@\n+package main\n+\n+import \"fmt\"\n+\n+// main greets.\n+func main() {\n+\tfmt.Println(\"hello\")\n+}\n"

func TestTheScreenOfANewFileIsAllAddedAndHighlighted(t *testing.T) {
	tieredScreens(t, "newfile", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Write a hello world.")
		item(c, harness.Item{ID: "w1", Type: harness.ItemFileChange, State: harness.ItemDone,
			Files: []harness.File{{Path: "cmd/hello/main.go", Op: harness.FileAdd, Diff: newFile}}})
		feed(m)
		openCard(m, "w1")
		text := screenText(m)
		if row := lineWith(text, "1 + package main"); strings.Contains(row, "│") || !strings.HasPrefix(unmargined(m, row), "       1 + ") {
			t.Errorf("a new file is not drawn unified: %q\n%s", row, text)
		}
		for i, want := range []string{"1 + package main", "6 + func main() {", "8 + }"} {
			if !strings.Contains(text, want) {
				t.Errorf("%d: the new file lacks %q:\n%s", i, want, text)
			}
		}
		if syntax.Highlight("go", []byte("package p")) != nil {
			x, y := cellOf(t, m, "package main")
			if st := m.canvas.At(x, y).Style; st.Fg != fgOf(m, ui.RoleAccent) {
				t.Errorf("the keyword package is drawn %+v, not as a keyword", st)
			}
		}
	})
}

func TestAResizeAcross120ColumnsSwitchesTheDiffLayoutAndKeepsTheAnchor(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	userSaid(c, "u1", "Let Parse take options.")
	item(c, diffItem())
	for i := range 20 {
		item(c, harness.Item{ID: "a" + itoa(i), Type: harness.ItemAgent, State: harness.ItemDone,
			Text: "Step " + itoa(i) + " of the work, which takes a line or two to tell about."})
	}
	feed(m)
	openCard(m, "f1")
	m.scroll.ScrollTo("f1")
	m.dirty = true
	unified := screenText(m)
	if key, _ := m.scroll.Top(); key != "f1" || strings.Contains(unified, "│ 9 +") {
		t.Fatalf("at 100 columns the view shows %s:\n%s", key, unified)
	}
	for i, w := range []int{140, 100, 160} {
		m.Update(sizeMsg(w, 30))
		text := screenText(m)
		if key, line := m.scroll.Top(); key != "f1" || line != 0 {
			t.Fatalf("%d: after a resize to %d the view shows %s line %d", i, w, key, line)
		}
		side := strings.Contains(text, "│ 9 + func Parse(src string, opts Options)")
		if side != (w >= sideBySideFrom) {
			t.Errorf("%d: at %d columns the diff is side by side: %v\n%s", i, w, side, text)
		}
		if !strings.Contains(text, header("Edit", "internal/config/parse.go")) {
			t.Errorf("%d: the card left the top:\n%s", i, text)
		}
	}
}

// lineWith is the row of a screen's text that holds s, "" when none does.
func lineWith(text, s string) string {
	for l := range strings.SplitSeq(text, "\n") {
		if strings.Contains(l, s) {
			return l
		}
	}
	return ""
}

// cellOf is the cell where s, one cell per byte, first starts on the
// model's canvas.
func cellOf(t *testing.T, m *Model, s string) (int, int) {
	t.Helper()
	m.View()
	w, h := m.canvas.Size()
	for y := range h {
		for x := 0; x+len(s) <= w; x++ {
			k := 0
			for k < len(s) && m.canvas.At(x+k, y).S == s[k:k+1] {
				k++
			}
			if k == len(s) {
				return x, y
			}
		}
	}
	t.Fatalf("%q is not on the screen:\n%s", s, screenText(m))
	return 0, 0
}

// fgOf is the foreground of role r on the default ground in m's theme.
func fgOf(m *Model, r ui.Role) screen.Color { return widget.RoleStyle(m.theme, r, ui.GroundNone).Fg }
