// Package pane is one pane: a child program on a PTY, parsed by a vt.Term,
// with its events (3.2.1, 5.3.3). The pane actor, one goroutine per pane, is
// the only caller of its terminal.
//
// This file is the contract (P1-00a). The type Pane, its methods, Start and
// Env are written by P1-12.
package pane

import (
	"time"

	"devtools/internal/graphics"
	"devtools/internal/vt"
)

// Options configure a pane.
type Options struct {
	ID       string
	Argv     []string // program and arguments; Argv[0] is the path
	Arg0     string   // overrides argv[0]: "-zsh" for a login shell
	Dir      string
	Env      []string // the environment from Env; Start adds DEVTOOLS_TTY (proto.EnvTTY) once it has opened the PTY
	Cols     int
	Rows     int
	History  int
	Colors   vt.Colors
	Notify   func(Event)                                      // called from the pane's goroutines; must return quickly
	OnReflow func(remap func(abs int64) (now int64, ok bool)) // vt.Options.OnReflow, called from the pane's goroutine during a resize; must return quickly. remap answers only for lines passed to Follow
	// Graphics bounds the kitty images of every pane that shares it; the
	// server makes one per process (NewGraphicsBudget, 128 MiB). With it
	// set the pane keeps its program's images in a store of its own (at
	// most graphics.StoreMax, 32 MiB) until it is closed, and the
	// terminal engine keeps none and answers no kitty command itself.
	// nil: Images is empty and the engine handles kitty graphics as
	// without the hook (internal/vt): it answers the query and keeps what
	// it is sent, which nothing shows; the tests' panes run so.
	Graphics *graphics.Budget
	// GraphicsViewers is how many viewers draw images as the program
	// starts, as SetGraphicsViewers says later: with Graphics and a count
	// above 0 the program's kitty graphics query is answered from its
	// first byte of output on, so a program that asks as it starts, before
	// the server could call SetGraphicsViewers, learns that images are
	// shown.
	GraphicsViewers int

	KillGrace time.Duration // 250 ms
	SyncHold  time.Duration // 150 ms
}

// Snap is what a viewer shows: the live screen, or rows from Top on when
// scrolled.
type Snap struct {
	Cols, Rows  int
	Lines       []string // wire rows
	Cursor      vt.Cursor
	Modes       vt.Modes
	Top         int64 // effective first line when scrolled
	Scrolled    bool
	First, Base int64
}

// Info describes a pane; Pane.Info returns a copy.
type Info struct {
	State string // "running", "exited"
	Title string
	Cwd   string
	Pid   int    // the child
	Shell int    // process group of the child
	Fg    int    // foreground process group of the PTY
	TTY   string // slave device name
	Exit  *Exit
}

// Exit is how the program of a pane ended.
type Exit struct {
	Code     int
	Signal   string // "" or the signal name
	ByServer bool   // Close caused it
	Text     string // spawn error
}

// EventKind is the kind of an Event.
type EventKind int

const (
	InfoChanged EventKind = iota // title, cwd, foreground group
	Exited
	Bell
	Clipboard
	AgentReport
	Output // the program wrote something, once after each NotifyOutput
)

// Event is what a pane reports through Options.Notify.
type Event struct {
	Pane      string
	Kind      EventKind
	Clipboard []byte
	Agent     vt.AgentReport
}

// ImageInfo describes one kitty image of a pane (Pane.Images). It is
// graphics.Info, named here so that the server reaches the images through
// the pane alone.
type ImageInfo = graphics.Info

// GraphicsBudget is the bound of the images of every pane that shares it
// (Options.Graphics), named here for the server as ImageInfo is.
type GraphicsBudget = graphics.Budget

// NewGraphicsBudget is the budget of the panes of one server:
// graphics.BudgetMax, 128 MiB of image data together. When a transmit
// needs room the least recently transmitted image of any pane goes.
func NewGraphicsBudget() *GraphicsBudget { return graphics.NewBudget() }
