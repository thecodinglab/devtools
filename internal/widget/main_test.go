package widget

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/screen"
	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
)

// TestMain is hermetic by construction: widget reads no environment, no
// clock outside Scroll.Measure's budget and the coalescer's arguments, and
// no file outside testdata.
func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// paletteTheme is the palette tier with UTF-8 glyphs: the zero theme.
var paletteTheme = ui.Theme{}

// truecolorTheme is the truecolor tier: a dark terminal that reported
// 24-bit colour and a config with five colour tokens.
func truecolorTheme(t testing.TB) ui.Theme {
	t.Helper()
	th, err := ui.NewTheme(ui.ThemeOptions{
		Tokens: []ui.Token{
			{Name: "strong", Light: 0x202124, Dark: 0xe6e7eb},
			{Name: "muted", Light: 0x5f6368, Dark: 0x9aa0a6},
			{Name: "warning", Light: 0xb06000, Dark: 0xf9ab00},
			{Name: "raised", Light: 0xf1f3f4, Dark: 0x30323a},
			{Name: "selection", Light: 0xc8d7f5, Dark: 0x264f78},
		},
		Dark: true, Known: true, Colors: 1 << 24, UTF8: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// asciiTheme draws every glyph from the ASCII set.
func asciiTheme(t testing.TB) ui.Theme {
	t.Helper()
	th, err := ui.NewTheme(ui.ThemeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// paintAt lays root out at width w with its own height, paints it on a
// canvas of that size and returns the canvas.
func paintAt(p *Painter, root *Element, w int) *screen.Canvas {
	_, h := p.Layout(root, w, -1).Size()
	c := screen.New(w, h)
	p.Frame(c, root)
	return c
}

// plainRows returns the rows of c without styles, right-trimmed.
func plainRows(c *screen.Canvas) []string {
	var out []string
	for _, l := range c.Lines() {
		out = append(out, golden.PlainRow(l))
	}
	return out
}

// assertGolden compares the Runs form of c (its characters, then every
// styled run) with testdata/<name>.golden; under -update it writes the
// file instead.
func assertGolden(t *testing.T, name string, c *screen.Canvas) {
	t.Helper()
	w, h := c.Size()
	got := golden.Screen{Cols: w, Rows: h, Lines: c.Lines()}.Runs()
	path := filepath.Join("testdata", name+".golden")
	if golden.Updating() {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden %s: %v (run go test ./internal/widget -update); got:\n%s", name, err, got)
	}
	if msg, ok := golden.Diff(string(want), got); !ok {
		t.Errorf("golden %s: %s", name, msg)
	}
}

// lineTexts returns the text of laid-out lines.
func lineTexts(ls []line) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		var b strings.Builder
		for _, r := range l.runs {
			b.WriteString(r.text)
		}
		out[i] = b.String()
	}
	return out
}

// tiers are the two colour tiers the paint goldens are drawn in.
func tiers(t *testing.T) []struct {
	name  string
	theme ui.Theme
} {
	return []struct {
		name  string
		theme ui.Theme
	}{{"palette", paletteTheme}, {"truecolor", truecolorTheme(t)}}
}
