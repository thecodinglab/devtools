package client

import (
	"testing"

	"devtools/internal/testkit"
	"devtools/internal/ui"
)

func TestConsoleFontIsReadOnlyForTheLinuxConsole(t *testing.T) {
	_, slave := testkit.OpenPTY(t, 80, 24)
	// Another terminal: its font is taken to draw everything.
	for _, env := range [][]string{nil, {"TERM=xterm-ghostty"}, {"TERM=linux", "TERM=tmux-256color"}} {
		if consoleFont(env, slave) != nil {
			t.Errorf("consoleFont(%q) is not nil", env)
		}
	}
	// TERM=linux on a pseudo-terminal, as over ssh: the kernel has no font
	// map for it, so the baseline every console font has stands in.
	font := consoleFont([]string{"TERM=xterm", "TERM=linux"}, slave)
	if font == nil {
		t.Fatal("consoleFont with TERM=linux is nil")
	}
	for _, r := range "│─←→↑↓»·├└a~" {
		if !font(r) {
			t.Errorf("the baseline lacks %q", r)
		}
	}
	for _, r := range "▎▌◂▸✓●⏎⌃" {
		if font(r) {
			t.Errorf("the baseline has %q", r)
		}
	}
	th, err := ui.NewTheme(ui.ThemeOptions{UTF8: true, Font: font})
	if err != nil {
		t.Fatal(err)
	}
	if got := th.Glyph(ui.GlyphDone); got != "+" {
		t.Errorf("done on the baseline is %q, want +", got)
	}
}
