// Package tui is the view of devtools ai (section 8 of docs/ai-plan.md): a
// full-screen bubbletea program over a conv.Conversation. It draws the
// transcript (messages with markdown, code blocks highlighted by
// internal/syntax, tool cards), the card of a question or an approval the
// harness waits on, the composer and the status bar, and it sends, answers,
// interrupts and switches harness (/harness and its picker) through the
// conversation, with a divider in the transcript at each switch. /resume
// opens the conversation picker (picker.go) over the view; a pick ends the
// view with Result.Picked, for its caller to resume. Pick runs the same
// picker on its own, as the screen of devtools ai resume without an id.
// The children sidebar (sidebar.go) lists the live conversations the
// conversation spawned, and shows one in place when it is chosen.
//
// It draws with internal/widget onto a screen.Canvas, never with strings:
// the element tree of a frame is laid out and painted by widget, and the
// canvas renders into the tea.View. It is the only package of devtools ai
// that imports bubbletea (import rule 3), and it imports neither the client
// nor the hub (rule 14): what it shares with them is screen, widget, syntax
// and ui. Every word it shows comes from internal/ui (ui.AI), every colour
// from a role of ui.Theme, and every glyph from the theme's glyphs, which
// have an ASCII set.
//
// The view reports the conversation's status to the terminal with OSC
// 7501 (state=working, blocked or idle), which the agent tracker of a
// devtools pane reads, and sets the window title with OSC 2. A terminal
// that goes away (EIO on a write, EOF on a read) ends the view; it is
// never an error (terminal.go).
package tui

import (
	"context"
	"errors"
	"io"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/clipboard"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// Options says what a view shows and where.
type Options struct {
	// Conv is the conversation shown.
	Conv conv.Conversation
	// In and Out are the terminal: usually the process's standard input
	// and output. A nil In reads no keys.
	In  io.Reader
	Out io.Writer
	// Env is the environment the terminal's look is read from: the
	// locale for the glyph set, TERM and the like for bubbletea.
	Env []string
	// Tokens are the colour lines of the config.
	Tokens []ui.Token
	// Place names the worktree or the directory of the conversation, for
	// the status bar.
	Place string
	// PlaceOf is Place for the directory of a child shown in place, which
	// may run in another worktree; nil shows a child without a place. It
	// may read files, and is called on a goroutine of the view.
	PlaceOf func(cwd string) string
	// Prompt is a first message, sent as the view starts; "" sends none.
	Prompt string
	// Draft is a first text of the composer, not sent: the message a fork
	// was cut before (Result.Forked), for the view of the fork. It takes
	// precedence over the draft Drafts holds for the conversation.
	Draft string
	// Context bounds the view's calls into the conversation; nil is
	// context.Background. Run cancels it when the view ends.
	Context context.Context
	// Now is the clock of durations and toasts; nil is time.Now.
	Now func() time.Time
	// Width and Height are the size of a terminal that cannot be asked
	// (an Out that is no terminal, in tests); 0 asks the terminal.
	Width, Height int
	// Harnesses lists the models of each harness for the harness picker,
	// by probing them. The view calls it on a goroutine of its own when
	// the picker first opens, bounded by harnessesWait, and again on the
	// next opening after a failure. It may return the harnesses it could
	// probe with an error for the others; those are shown without models.
	// nil lists none.
	Harnesses func(ctx context.Context) (map[harness.Name]harness.Info, error)
	// Search, Scopes and DefaultScope are those of the conversation
	// picker /resume opens, as PickOptions has them, and Home the home
	// directory it writes ~; a nil Search makes /resume a notice that
	// conversations cannot be searched.
	Search       SearchFunc
	Scopes       []index.ScopeKind
	DefaultScope index.ScopeKind
	Home         string
	// Archive, Preview and Remove are ctrl+x, the preview pane and alt+x
	// of that picker, as PickOptions has them.
	Archive ArchiveFunc
	Preview PreviewFunc
	Remove  RemoveFunc
	// Children watches the live conversations a conversation spawned, for
	// the children sidebar (sidebar.go): the view lists those of Conv's id
	// on a goroutine as it starts and whenever they changed, each poll
	// bounded by childrenWait, and a child shown in place those of the
	// child's id. nil shows no sidebar.
	Children ChildrenFunc
	// Attach opens the conversation of a child chosen in the sidebar, to
	// show it in place; the view closes what it returns (an io.Closer)
	// when it goes back to the parent or ends. nil makes a choice a
	// notice that children cannot be opened here.
	Attach AttachFunc
	// Clipboard is the clipboard ctrl+v reads (chips.go): the system's
	// (platform.SystemClipboard), or a fake in a test. nil makes ctrl+v a
	// notice that no clipboard can be read here.
	Clipboard clipboard.Source
	// SaveImage writes an image ctrl+v took from the clipboard to a file
	// of its own named name and returns its path, which the message then
	// attaches (store.Dir.SaveImage). nil makes such an image a notice.
	SaveImage func(name string, data []byte) (string, error)
	// Drafts keeps the composer's draft of each conversation, read as the
	// view opens it and written as it changes (draft.go): the state
	// directory (store.Dir). nil keeps no draft past the view.
	Drafts DraftStore
	// InPane says that the view runs inside a devtools pane (the cli sets
	// it from host.InPane). Without PaneGraphics images are then always
	// drawn in half blocks, and the terminal is not asked about kitty
	// graphics, since the pane's server may keep no images (image.go,
	// kitty.go).
	InPane bool
	// PaneGraphics says, with InPane, that the pane's server keeps the
	// pane's images and passes them on to its windows: the cli sets it
	// when the server's welcome lists proto.CapGraphics. The view then
	// asks as it does outside devtools, and the pane's own XTVERSION
	// answer ("devtools <version> <host>") counts as drawing
	// placeholders; the server answers the query only while a window
	// that draws images shows the pane, so elsewhere images are still
	// half blocks. Without InPane it changes nothing.
	PaneGraphics bool
	// PaneReports says, with PaneGraphics, that the pane reports a change of
	// its answer to that query (proto.CapGraphicsReport): the view then asks
	// again on a report, and otherwise every kittyReprobe.
	PaneReports bool

	// imgs is the image store of the view a child shown in place belongs
	// to, which it shares; nil for a view of its own.
	imgs *imageStore
	// quitAtEnd makes the view quit as the conversation ends, instead of
	// staying with its last row: the measurement of the frames
	// (frames_test.go) ends its view so, as no key reaches a terminal it
	// does not own and its context would take bubbletea's kill path.
	quitAtEnd bool
}

// PickOptions says what the conversation picker of Pick searches, and
// where it is shown.
type PickOptions struct {
	// Search searches the conversations; Pick refuses a nil one.
	Search SearchFunc
	// Archive archives a conversation, or takes it out of the archive, for
	// ctrl+x; nil makes ctrl+x a notice that nothing can be archived here.
	Archive ArchiveFunc
	// Preview reads the last messages of the highlighted conversation for
	// the preview pane of a picker at least previewMinW wide (pickpreview.go);
	// nil shows no pane.
	Preview PreviewFunc
	// Remove deletes a conversation and its files for alt+x pressed twice;
	// nil makes alt+x a notice that nothing can be deleted here.
	Remove RemoveFunc
	// Scopes are the scopes tab steps through, in order (PickScopes),
	// and Default the one the picker opens on; an empty Scopes is all
	// only, and a Default not among them the first.
	Scopes  []index.ScopeKind
	Default index.ScopeKind
	// Home is the home directory, written ~ in the places of the
	// results; "" writes them as they are.
	Home string
	// In, Out, Env, Tokens, Now, Width and Height are those of Options.
	In            io.Reader
	Out           io.Writer
	Env           []string
	Tokens        []ui.Token
	Now           func() time.Time
	Width, Height int
}

// Result is how a view ended.
type Result struct {
	// Gone: the terminal went away.
	Gone bool
	// Ended: the conversation ended (its host stopped) while the view
	// showed it; the view stayed until the user quit.
	Ended bool
	// Lost: with Ended, the conversation ended for the view without the
	// host saying so: the connection of a view to a host of its own
	// broke, and the conversation may go on there.
	Lost bool
	// Picked is the conversation chosen in the conversation picker: of
	// /resume, which ends the view with it, or of Pick. nil when none was
	// chosen (esc, ctrl+c, the terminal gone).
	Picked *index.Result
	// Forked is the conversation a fork made (/fork, f in the line
	// cursor), which ends the view for its caller to show next; nil when
	// none was made.
	Forked *Forked
}

// Run shows the view until the user quits or the terminal goes away. A
// conversation that ends does not end it: the view stays, its transcript
// on screen and a last row saying how it ended (progress.go), until the
// user quits. ctx ends it early.
func Run(ctx context.Context, o Options) (Result, error) {
	term := newTerminal()
	look := ui.ThemeOptions{Tokens: o.Tokens, UTF8: utf8Locale(o.Env), Colors: 16}
	theme, err := ui.NewTheme(look)
	if err != nil {
		return Result{}, err
	}
	if o.Context == nil {
		o.Context = ctx
	}
	m := New(o, look, theme)
	m.term = term
	defer m.Close()
	final, err := runProgram(ctx, m, term, o.In, o.Out, o.Env, o.Width, o.Height)
	if fm, ok := final.(*Model); ok && fm != nil {
		m = fm
	}
	if o.Out != nil && m.imgs.kitty.reports && !term.isGone() {
		_, _ = io.WriteString(o.Out, ansi.ResetModeLightDark) // the shell takes no reports
	}
	res := Result{Gone: m.gone || term.isGone(), Ended: m.ended, Lost: m.ended && m.lost, Picked: m.picked, Forked: m.forkedTo}
	return res, programError(ctx, err, res.Gone)
}

// ErrNoSearch is the error of a Pick without a Search.
var ErrNoSearch = errors.New(ui.AI("no-search"))

// Pick shows the conversation picker on its own until a conversation is
// chosen (Result.Picked), the user cancels (esc, ctrl+c; Result.Picked
// nil) or the terminal goes away (Result.Gone). ctx ends it early.
func Pick(ctx context.Context, o PickOptions) (Result, error) {
	if o.Search == nil {
		return Result{}, ErrNoSearch
	}
	term := newTerminal()
	look := ui.ThemeOptions{Tokens: o.Tokens, UTF8: utf8Locale(o.Env), Colors: 16}
	theme, err := ui.NewTheme(look)
	if err != nil {
		return Result{}, err
	}
	m := newPickModel(ctx, o, look, theme)
	m.term = term
	defer m.close()
	final, err := runProgram(ctx, m, term, o.In, o.Out, o.Env, o.Width, o.Height)
	if fm, ok := final.(*pickModel); ok && fm != nil {
		m = fm
	}
	res := Result{Gone: m.gone || term.isGone(), Picked: m.picked}
	return res, programError(ctx, err, res.Gone)
}

// runProgram runs model as a bubbletea program on the terminal in and
// out, watched by term, until it quits; w and h are the size of a
// terminal that cannot be asked, 0 to ask.
func runProgram(ctx context.Context, model tea.Model, term *terminal, in io.Reader, out io.Writer, env []string, w, h int) (tea.Model, error) {
	var input io.Reader
	if in != nil {
		input = term.wrapIn(in)
	}
	opts := []tea.ProgramOption{
		tea.WithInput(input),
		tea.WithOutput(term.wrapOut(out)),
		tea.WithEnvironment(env),
		tea.WithContext(ctx),
		tea.WithFPS(widget.MaxFPS),
	}
	if w > 0 && h > 0 {
		opts = append(opts, tea.WithWindowSize(w, h))
	}
	return tea.NewProgram(model, opts...).Run()
}

// programError is the error of a program that ended with err: none when
// the terminal went away or ctx ended it.
func programError(ctx context.Context, err error, gone bool) error {
	switch {
	case err == nil, gone:
		return nil
	case errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil:
		return nil
	}
	return err
}
