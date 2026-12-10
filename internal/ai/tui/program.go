// Package tui is the view of devtools ai (section 8 of docs/ai-plan.md): a
// full-screen bubbletea program over a conv.Conversation. It draws the
// transcript (messages with markdown, code blocks highlighted by
// internal/syntax, tool cards), the card of a question or an approval the
// harness waits on, the composer and the status bar, and it sends, answers
// and interrupts through the conversation.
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

	"devtools/internal/ai/conv"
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
	// Prompt is a first message, sent as the view starts; "" sends none.
	Prompt string
	// Context bounds the view's calls into the conversation; nil is
	// context.Background. Run cancels it when the view ends.
	Context context.Context
	// Now is the clock of durations and toasts; nil is time.Now.
	Now func() time.Time
	// Width and Height are the size of a terminal that cannot be asked
	// (an Out that is no terminal, in tests); 0 asks the terminal.
	Width, Height int
}

// Result is how a view ended.
type Result struct {
	// Gone: the terminal went away.
	Gone bool
	// Ended: the conversation ended (its host stopped).
	Ended bool
}

// Run shows the view until the user quits, the conversation ends or the
// terminal goes away. ctx ends it early.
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
	var in io.Reader
	if o.In != nil {
		in = term.wrapIn(o.In)
	}
	opts := []tea.ProgramOption{
		tea.WithInput(in),
		tea.WithOutput(term.wrapOut(o.Out)),
		tea.WithEnvironment(o.Env),
		tea.WithContext(ctx),
		tea.WithFPS(widget.MaxFPS),
	}
	if o.Width > 0 && o.Height > 0 {
		opts = append(opts, tea.WithWindowSize(o.Width, o.Height))
	}
	final, err := tea.NewProgram(m, opts...).Run()
	if fm, ok := final.(*Model); ok && fm != nil {
		m = fm
	}
	res := Result{Gone: m.gone || term.isGone(), Ended: m.ended}
	switch {
	case err == nil, res.Gone:
		return res, nil
	case errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil:
		return res, nil
	}
	return res, err
}
