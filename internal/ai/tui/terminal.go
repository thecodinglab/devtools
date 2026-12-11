package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

// The terminal of a view, and the moment it goes away.
//
// After a hangup (the terminal window closed, the ssh link dropped) a write
// to the terminal returns EIO and a read returns EOF, at once and from then
// on (section 2 of docs/ai-plan.md, verified in P0; Linux may also return
// EIO on the read). Neither is an error of the view: the terminal is gone,
// so the view ends and leaves the conversation to its caller, which the
// host outlives. bubbletea ignores errors of its writes, but it ends with an
// error on any read error other than EOF, and on EOF it just stops reading;
// so both ends are wrapped here. The first EIO of a write or EOF or error of
// a read marks the terminal gone once and tells the program (goneMsg);
// later writes are dropped and report success, so nothing in bubbletea
// sees an error, and a read returns EOF, which bubbletea's reader takes as
// the quiet end of input.

// terminal watches the input and output of one program.
type terminal struct {
	once sync.Once
	gone chan struct{} // closed when the terminal is gone
}

func newTerminal() *terminal { return &terminal{gone: make(chan struct{})} }

// markGone records that the terminal is gone; later calls do nothing.
func (t *terminal) markGone() { t.once.Do(func() { close(t.gone) }) }

// isGone reports whether the terminal is gone.
func (t *terminal) isGone() bool {
	select {
	case <-t.gone:
		return true
	default:
		return false
	}
}

// goneMsg tells the model that the terminal is gone.
type goneMsg struct{}

// wait returns a command that delivers goneMsg once the terminal is gone,
// or nothing once ctx, the view's, ends: a view that ends for another
// reason leaves no watch behind, and its end is no hangup.
func (t *terminal) wait(ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-t.gone:
			return goneMsg{}
		case <-ctx.Done():
			return nil
		}
	}
}

// output is the writer the program draws with.
type output struct {
	w io.Writer
	t *terminal
}

// Write writes p, or drops it once the terminal is gone. EIO (and EPIPE or
// ENXIO, how a closed pty or a vanished device answer) marks the terminal
// gone. Every write reports success, so bubbletea never stops on one.
func (o *output) Write(p []byte) (int, error) {
	if o.t.isGone() {
		return len(p), nil
	}
	if _, err := o.w.Write(p); err != nil && terminalGone(err) {
		o.t.markGone()
	}
	return len(p), nil
}

// input is the reader the program reads keys from.
type input struct {
	r io.Reader
	t *terminal
}

// Read reads from the terminal. EOF, or any other error, marks the
// terminal gone and is returned as EOF. Bytes read together with an error
// are returned first; the next read meets the error again.
func (in *input) Read(p []byte) (int, error) {
	if in.t.isGone() {
		return 0, io.EOF
	}
	n, err := in.r.Read(p)
	if err != nil {
		if n > 0 {
			return n, nil
		}
		in.t.markGone()
		return 0, io.EOF
	}
	return n, nil
}

// device is the terminal's device as bubbletea finds one: something read
// and written that has a descriptor and a name. An *os.File is one; so is
// anything that stands between the view and such a file and passes the
// descriptor through, as the frame probe of the tests does (frames_test.go).
type device interface {
	io.ReadWriter
	Fd() uintptr
	Name() string
}

var _ device = (*os.File)(nil)

// fileIn and fileOut are input and output over a device: they pass its
// descriptor and name through, so bubbletea finds a terminal (raw mode,
// the window size, resizes) and the cancelable reader of its input waits
// on the descriptor and still reads through Read here, and so through the
// device's own Read. Close is the caller's, never bubbletea's.
type fileIn struct {
	input
	f device
}

type fileOut struct {
	output
	f device
}

func (f *fileIn) Write(p []byte) (int, error) { return (&output{w: f.f, t: f.t}).Write(p) }
func (f *fileIn) Fd() uintptr                 { return f.f.Fd() }
func (f *fileIn) Name() string                { return f.f.Name() }
func (f *fileIn) Close() error                { return nil }
func (f *fileOut) Read(p []byte) (int, error) { return (&input{r: f.f, t: f.t}).Read(p) }
func (f *fileOut) Fd() uintptr                { return f.f.Fd() }
func (f *fileOut) Name() string               { return f.f.Name() }
func (f *fileOut) Close() error               { return nil }

// wrapIn and wrapOut put r and w under t's watch.
func (t *terminal) wrapIn(r io.Reader) io.Reader {
	if f, ok := r.(device); ok {
		return &fileIn{input: input{r: f, t: t}, f: f}
	}
	return &input{r: r, t: t}
}

func (t *terminal) wrapOut(w io.Writer) io.Writer {
	if f, ok := w.(device); ok {
		return &fileOut{output: output{w: f, t: t}, f: f}
	}
	return &output{w: w, t: t}
}

// terminalGone reports whether a write error means that the terminal is
// gone rather than that one write failed.
func terminalGone(err error) bool {
	return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENXIO) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF)
}

// localeVars are the variables that set the locale, the first set one
// deciding, as for the C library.
var localeVars = []string{"LC_ALL", "LC_CTYPE", "LANG"}

// utf8Codesets are the spellings of UTF-8 in a locale's name, lower case.
var utf8Codesets = []string{"utf-8", "utf8"}

// utf8Locale reports whether the locale of env is UTF-8; with no locale
// variable set it is C, which is not.
func utf8Locale(env []string) bool {
	vars := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	for _, name := range localeVars {
		if v := vars[name]; v != "" {
			v = strings.ToLower(v)
			return strings.Contains(v, utf8Codesets[0]) || strings.Contains(v, utf8Codesets[1])
		}
	}
	return false
}

// profileColors is the Colors of ui.ThemeOptions for a colour profile.
func profileColors(p colorprofile.Profile) int {
	switch p {
	case colorprofile.TrueColor:
		return 1 << 24
	case colorprofile.ANSI256:
		return 256
	}
	return 16
}

// noColor reports whether a colour profile has no colour at all: images
// are then drawn as their chips.
func noColor(p colorprofile.Profile) bool {
	return p == colorprofile.Ascii || p == colorprofile.NoTTY
}

// reports2027 reports whether a mode report says that the terminal
// measures grapheme clusters as the canvas does (mode 2027, set or not:
// a terminal that knows the mode switches it on when bubbletea asks). It
// is the condition under which bubbletea itself switches its width method
// to graphemes, so the canvas, widget and bubbletea agree.
func reports2027(m tea.ModeReportMsg) bool {
	return m.Mode == ansi.ModeUnicodeCore &&
		(m.Value == ansi.ModeReset || m.Value == ansi.ModeSet || m.Value == ansi.ModePermanentlySet)
}
