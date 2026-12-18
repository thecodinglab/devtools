package client

// What the client learns of the outer terminal (3.2.4, 5a.16.1): its focus,
// its foreground and background colours, asked at start, on every focus
// gain and on every colour scheme report (mode 2031), its colour profile,
// and on a Linux console the glyphs its font has. A changed colour answer
// goes to the fleet as view.colors and sets the light or dark tier of the
// theme.

import (
	"fmt"
	"image/color"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/ui"
)

// consoleFont is the Font of the theme for the terminal on out when env's
// TERM is linux: the map of the console's font, or ui.ConsoleBaseline when
// it cannot be read (a console reached over ssh). nil for every other
// terminal, whose font is taken to draw the whole UTF-8 set.
func consoleFont(env []string, out *os.File) func(r rune) bool {
	term := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "TERM="); ok {
			term = v
		}
	}
	if term != "linux" {
		return nil
	}
	if f, err := platform.ConsoleFont(out); err == nil {
		return f
	}
	return ui.ConsoleBaseline
}

// colors is what the terminal answered.
type colors struct {
	fg, bg  string // "#rrggbb"; "" before an answer
	dark    bool
	known   bool   // a background answer came (ThemeOptions.Known)
	sent    string // the last view.colors sent, as "fg bg dark"
	profile int    // 16, 256 or 1<<24
}

// defaultFg is what the server assumes without an answer (4.2.1).
const defaultFg = "#d0d0d0"

// askColors asks the terminal for its foreground, then its background, in
// that order: a terminal answers in the order it was asked, so the answer
// of the background, which may flip the scheme the panes are told
// (background), comes with the new foreground already known.
func (m *Model) askColors() tea.Cmd {
	return tea.Sequence(tea.RequestForegroundColor, tea.RequestBackgroundColor)
}

// The colour scheme updates of the outer terminal, DEC private mode 2031,
// as tmux 3.6 uses them. They are on only while the terminal is in raw
// mode: Init enables them once bubbletea has put it so (a terminal may
// report the scheme at once, and the line discipline would echo a report
// that came before), and quit disables them before bubbletea gives the
// terminal back (disableSchemeReports). A terminal that has them
// (Ghostty, kitty, foot, contour) then reports CSI ? 997 ; 1 n or 2 n
// whenever its scheme changes, also through ssh, and the window asks for
// its colours again (schemeChanged). A terminal without them ignores both
// sequences, and the colours are asked again on every focus gain, as
// before.
const (
	schemeReportsOn  = "\x1b[?2031h"
	schemeReportsOff = "\x1b[?2031l"
)

// schemeOutput is a Raw that enables or disables the scheme reports. Its
// echo (tea.RawMsg) is the window's own and goes to no overlay.
type schemeOutput string

// enableSchemeReports enables mode 2031 on the outer terminal.
func enableSchemeReports() tea.Cmd { return tea.Raw(schemeOutput(schemeReportsOn)) }

// askDA1 is DA1, which every terminal answers, in order: its answer marks
// the end of what the terminal sent before it.
const askDA1 = "\x1b[c"

// schemeDrainMax bounds the wait for the answer to the DA1 written after
// mode 2031 is disabled; a terminal over a link that stalls answers
// later, and the program ends without it.
const schemeDrainMax = 500 * time.Millisecond

// schemeDrained: the terminal answered the DA1 written after disabling
// mode 2031, or schemeDrainMax passed.
type schemeDrained struct{}

// disableSchemeReports is the first step of the quit, while the terminal
// is still in raw mode: it disables mode 2031 and asks DA1. A report the
// terminal sent before it read the reset may still be on its way; it
// comes before the DA1 answer, and the quit waits for that answer
// (Update, while it quits) or schemeDrainMax, so whatever was in flight
// is read and dropped by the program and never reaches the shell after
// it. Run writes the reset once more after the program, for an end that
// did not go through quit (a second signal, a panic).
func (m *Model) disableSchemeReports() tea.Cmd {
	return tea.Batch(
		tea.Raw(schemeOutput(schemeReportsOff+askDA1)),
		m.hk.After(schemeDrainMax, schemeDrained{}),
	)
}

// schemeChanged is a colour scheme report of the outer terminal: it asks
// for the colours again. The report itself decides nothing: the scheme of
// the theme and of the panes follows the background's answer, as the
// answer at the start and after a focus gain does, so that a pane is told
// of a flip only once the colours it asks for next are the new ones.
func (m *Model) schemeChanged() tea.Cmd { return m.askColors() }

// focus is a focus change of the outer terminal: the fleet hears it, and a
// gain asks for the colours again.
func (m *Model) focus(focused bool) tea.Cmd {
	if focused == m.focused {
		if focused {
			return m.askColors()
		}
		return nil
	}
	m.focused = focused
	m.fleet.Focus(focused)
	if focused {
		return m.askColors()
	}
	return nil
}

func (m *Model) foreground(msg tea.ForegroundColorMsg) tea.Cmd {
	if msg.Color == nil {
		return nil
	}
	m.colors.fg = hexColor(msg.Color)
	return m.colorsChanged()
}

func (m *Model) background(msg tea.BackgroundColorMsg) tea.Cmd {
	if msg.Color == nil {
		return nil
	}
	m.colors.bg = hexColor(msg.Color)
	dark := msg.IsDark()
	if !m.colors.known || dark != m.colors.dark {
		m.colors.known, m.colors.dark = true, dark
		if err := m.rebuildTheme(); err == nil {
			m.comp.full = true
		}
	}
	return tea.Batch(m.colorsChanged(), m.themeToOverlay())
}

// colorsChanged sends view.colors when the answer differs from what was
// sent; nothing before the background is known.
func (m *Model) colorsChanged() tea.Cmd {
	c := &m.colors
	if c.bg == "" {
		return nil
	}
	fg := c.fg
	if fg == "" {
		fg = defaultFg
	}
	key := fmt.Sprintf("%s %s %v", fg, c.bg, c.dark)
	if key == c.sent {
		return nil
	}
	c.sent = key
	m.fleet.Colors(proto.Encode(proto.ViewColors{Fg: fg, Bg: c.bg, Dark: c.dark}))
	return nil
}

// profile is the colour profile bubbletea detected; only "24-bit or not"
// changes the theme (5a.16.1).
func (m *Model) profile(msg tea.ColorProfileMsg) tea.Cmd {
	p := 16
	switch msg.Profile.String() {
	case "TrueColor":
		p = 1 << 24
	case "ANSI256":
		p = 256
	}
	if p == m.colors.profile {
		return nil
	}
	m.colors.profile = p
	if err := m.rebuildTheme(); err != nil {
		return nil
	}
	m.comp.full = true
	return m.themeToOverlay()
}

// themeToOverlay tells an open hub the theme.
func (m *Model) themeToOverlay() tea.Cmd {
	if m.overlay == nil {
		return nil
	}
	return m.toOverlay(ui.ThemeMsg{Theme: m.theme})
}

// hexColor is c as "#rrggbb".
func hexColor(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}
