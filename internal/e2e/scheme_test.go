package e2e

// Light and dark end to end: the outer terminal flips its colour scheme
// and reports it (mode 2031, as Ghostty does), the window asks for its
// colours again and redraws in the matching set of the `color` lines, and
// the server tells a program in a pane that enabled mode 2031, whose OSC
// 11 query is then answered with the new background. The program is the
// fake e2e-scheme.

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"

	"devtools/internal/vt"
)

// fakeSchemeName is the program that follows the colour scheme in a pane.
const fakeSchemeName = "e2e-scheme"

func init() { fakes[fakeSchemeName] = runFakeScheme }

// The marks e2e-scheme prints: a report it read (1 dark, 2 light), and
// the background its OSC 11 query was answered with.
func schemeMark(n int) string          { return fmt.Sprintf("report-997-%d", n) }
func backgroundMark(rgb string) string { return "answer-11-" + rgb }

var (
	schemeReport = regexp.MustCompile(`\x1b\[\?997;([12])n`)
	bgAnswer     = regexp.MustCompile(`\x1b\]11;(rgb:[0-9a-f/]+)(?:\x1b\\|\x07)`)
)

// runFakeScheme is e2e-scheme: it puts its terminal in raw mode, enables
// mode 2031 and prints "ready". For every scheme report it reads it prints
// schemeMark and, as neovim and Claude Code do, asks OSC 11 again; for
// every answer to that it prints backgroundMark. An "x" ends it.
func runFakeScheme(args []string) int {
	if fd := os.Stdin.Fd(); term.IsTerminal(fd) {
		if st, err := term.MakeRaw(fd); err == nil {
			defer term.Restore(fd, st)
		}
	}
	os.Stdout.WriteString("\x1b[?2031hscheme-ready\r\n")
	defer os.Stdout.WriteString("\x1b[?2031l")
	var pending []byte
	buf := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil || string(buf[:n]) == "x" {
			return 0
		}
		pending = append(pending, buf[:n]...)
		for {
			r := schemeReport.FindSubmatchIndex(pending)
			a := bgAnswer.FindSubmatchIndex(pending)
			switch {
			case r != nil && (a == nil || r[0] < a[0]):
				fmt.Fprintf(os.Stdout, "%s\r\n\x1b]11;?\x1b\\", schemeMark(int(pending[r[2]]-'0')))
				pending = pending[r[1]:]
				continue
			case a != nil:
				fmt.Fprintf(os.Stdout, "%s\r\n", backgroundMark(string(pending[a[2]:a[3]])))
				pending = pending[a[1]:]
				continue
			}
			break
		}
		// What is left is the start of a sequence still coming, or keys.
		if i := bytes.LastIndexByte(pending, 0x1b); i < 0 {
			pending = pending[:0]
		} else {
			pending = pending[i:]
		}
	}
}

// The `color` lines of the scheme windows: strong and muted, with values
// no default of the theme has, so the status row names the set it is
// drawn in.
const (
	strongLight, strongDark = 0x111111, 0xeeeeee
	mutedLight, mutedDark   = 0x555555, 0xaaaaaa
)

// rgbIn reports whether a wire row paints a cell with v as 24-bit colour.
func rgbIn(row string, v uint32) bool {
	return strings.Contains(row, fmt.Sprintf(";2;%d;%d;%d", v>>16, v>>8&0xff, v&0xff))
}

// The colours of the light terminal; the dark one is termColors.
var lightColors = vt.Colors{Fg: "#3760bf", Bg: "#e1e2e7", Dark: false}

// schemeMachine is a machine with the project alpha, e2e-scheme and the
// colour lines, started.
func schemeMachine(t *testing.T) *Machine {
	t.Helper()
	m := newMachine(t, "desktop")
	project(t, m, "alpha")
	m.link(fakeSchemeName, self())
	m.Config(
		fmt.Sprintf("color strong #%06x #%06x", strongLight, strongDark),
		fmt.Sprintf("color muted #%06x #%06x", mutedLight, mutedDark),
	)
	m.Start()
	return m
}

// schemeWindow is a terminal of m that reports 24-bit colour, so the
// window draws the colour lines (the truecolor tier).
func schemeWindow(m *Machine) TermOptions {
	o := plain(m, 100, 30)
	o.Env = append(o.Env, "TERM=xterm-256color", "COLORTERM=truecolor")
	return o
}

// drawnIn opens the hints of the status row (prefix ?), whose keys are
// drawn in the strong colour, waits until they are drawn in the light or
// the dark value of the colour lines and in no colour of the other set,
// and closes them again.
func drawnIn(t *testing.T, x *Term, light bool) {
	t.Helper()
	want, other := []uint32{strongDark, mutedDark}, []uint32{strongLight, mutedLight}
	name := "dark"
	if light {
		want, other, name = other, want, "light"
	}
	x.Key("prefix+?")
	eventually(t, 10*time.Second, "the hints drawn in the "+name+" colours", func() bool {
		lines := x.Golden().Lines
		row := lines[len(lines)-1]
		found := false
		for _, v := range want {
			found = found || rgbIn(row, v)
		}
		for _, v := range other {
			if rgbIn(row, v) {
				return false
			}
		}
		return found
	})
	x.Key("escape")
	waitUntil(t, x, 10*time.Second, "the hints closed", func(rows []string) bool {
		lines := x.Golden().Lines
		return !rgbIn(lines[len(lines)-1], want[0])
	})
}

func TestTheTerminalTurningLightReachesTheWindowAndAPaneThatAskedForIt(t *testing.T) {
	t.Parallel()
	m := schemeMachine(t)
	x := openSession(t, m, schemeWindow(m), "alpha")
	drawnIn(t, x, false)

	x.Type(fakeSchemeName + "\r")
	waitText(t, x, 15*time.Second, "scheme-ready")
	// Enabling mode 2031 is answered with the scheme of the moment, dark.
	waitText(t, x, 10*time.Second, schemeMark(1))
	waitText(t, x, 10*time.Second, backgroundMark("rgb:0000/0000/0000"))

	// The desktop turns light: the terminal reports it to the window,
	// which asks for the colours again and tells the server; the program
	// is told and its OSC 11 straight after is answered with the light
	// background.
	x.SetColors(lightColors)
	waitText(t, x, 10*time.Second, schemeMark(2))
	waitText(t, x, 10*time.Second, backgroundMark("rgb:e1e1/e2e2/e7e7"))
	drawnIn(t, x, true)

	// And dark again.
	x.SetColors(termColors)
	waitUntil(t, x, 10*time.Second, "a second dark report", func(rows []string) bool {
		return strings.Count(strings.Join(rows, "\n"), schemeMark(1)) == 2
	})
	waitUntil(t, x, 10*time.Second, "the dark background answered again", func(rows []string) bool {
		return strings.Count(strings.Join(rows, "\n"), backgroundMark("rgb:0000/0000/0000")) == 2
	})
	drawnIn(t, x, false)
	if got := strings.Count(strings.Join(x.Screen(), "\n"), "report-997-"); got != 3 {
		t.Fatalf("the program read %d reports, want 3:\n%s", got, x.Golden().Plain())
	}
}

// Two windows show the session, one in a light terminal and one in a
// dark: the one the user worked in last decides the scheme of the panes,
// and when it detaches the other one does.
func TestTheWindowWorkedInLastDecidesTheSchemeOfThePanes(t *testing.T) {
	t.Parallel()
	m := schemeMachine(t)
	dark := openSession(t, m, schemeWindow(m), "alpha")
	dark.Type(fakeSchemeName + "\r")
	waitText(t, dark, 15*time.Second, schemeMark(1))

	o := schemeWindow(m)
	lightWin := Attach(t, m, o, "switch", "alpha")
	lightWin.SetColors(lightColors)
	waitShows(t, lightWin, 15*time.Second, "", "alpha")
	drawnIn(t, lightWin, true)
	// Attaching takes the panes to the light window's scheme.
	waitText(t, lightWin, 10*time.Second, schemeMark(2))
	waitText(t, lightWin, 10*time.Second, backgroundMark("rgb:e1e1/e2e2/e7e7"))

	// A key in the dark window makes it the one worked in last.
	dark.Type("k")
	waitUntil(t, dark, 10*time.Second, "a dark report after the key", func(rows []string) bool {
		return strings.Count(strings.Join(rows, "\n"), schemeMark(1)) == 2
	})
	drawnIn(t, dark, false)
	drawnIn(t, lightWin, true)

	// The dark window, worked in last, detaches: the light one is left,
	// and the panes take its scheme.
	dark.Key("prefix+d")
	if code, out := dark.Exit(); code != 0 {
		t.Fatalf("the dark window ended with %d: %s", code, out)
	}
	waitUntil(t, lightWin, 10*time.Second, "a light report once the dark window detached", func(rows []string) bool {
		return strings.Count(strings.Join(rows, "\n"), schemeMark(2)) == 2
	})
	waitUntil(t, lightWin, 10*time.Second, "the light background answered again", func(rows []string) bool {
		return strings.Count(strings.Join(rows, "\n"), backgroundMark("rgb:e1e1/e2e2/e7e7")) == 2
	})
	if got := strings.Count(strings.Join(lightWin.Screen(), "\n"), schemeMark(1)); got != 2 {
		t.Fatalf("the program read %d dark reports, want 2:\n%s", got, lightWin.Golden().Plain())
	}
}

// A window ended by a signal (a closed terminal's SIGHUP, SIGQUIT, a
// user's SIGTERM or SIGINT) ends as a detach does: it disables mode 2031,
// with DA1 after it, before it leaves the alternate screen and gives the
// terminal back, so a flip after it reaches no shell.
func TestAWindowEndedByASignalLeavesNoSchemeReportsOn(t *testing.T) {
	t.Parallel()
	m := schemeMachine(t)
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			x := openSession(t, m, schemeWindow(m), "alpha")
			// the window's own process, started by this test
			if err := syscall.Kill(x.Pid(), sig); err != nil {
				t.Fatal(err)
			}
			if code, out := x.Exit(); code != 0 {
				t.Fatalf("the window ended with %d after %v: %s", code, sig, out)
			}
			raw := x.Raw()
			ask, leave := strings.LastIndex(raw, "\x1b[?2031l\x1b[c"), strings.LastIndex(raw, "\x1b[?1049l")
			if ask < 0 || leave < 0 || ask > leave {
				t.Fatalf("after %v mode 2031 is not disabled before the alternate screen is left (at %d, left at %d): %q", sig, ask, leave, raw[max(0, len(raw)-200):])
			}
			if r := x.SetColors(lightColors); len(r) != 0 {
				t.Fatalf("a flip after the window ended by %v reported %q", sig, r)
			}
		})
	}
}
