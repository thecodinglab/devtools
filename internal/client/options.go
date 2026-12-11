// Package client is the program that shows a session in the outer terminal
// (3.2.4, 5.3.7 of the plan).
//
// This file is a contract (6.2, P1-00b) and is read-only for P1-17a and
// P1-17b. Run is in stub.go until P1-17a replaces it with client.go.
package client

import (
	"context"
	"errors"
	"os"

	"devtools/internal/client/chrome"
	"devtools/internal/client/guard"
	"devtools/internal/client/keys"
	"devtools/internal/clipboard"
	"devtools/internal/config"
	"devtools/internal/fleet"
	"devtools/internal/hub"
	"devtools/internal/proto"
	"devtools/internal/session"
	"devtools/internal/ui"
)

// Fleet is what the client needs from internal/fleet; *fleet.Fleet satisfies it.
type Fleet interface {
	Updates() <-chan fleet.Update
	Switch(t session.Target)
	Cancel()
	Input(m proto.Msg)
	Request(m proto.Msg) <-chan proto.Msg
	// RequestIn and InputIn are Request and Input for the view of t only:
	// another view, or a switch, gets nothing (fleet.RequestIn).
	RequestIn(t session.Target, m proto.Msg) <-chan proto.Msg
	InputIn(t session.Target, m proto.Msg)
	Resize(cols, rows int)
	Focus(focused bool)
	Colors(m proto.Msg) // a view.colors message
	HubOpened() <-chan hub.Event
	HubClosed()
	Step(delta int)
	// Drop: a frame of the displayed target t (the Target of its Shown) was
	// unreadable (3.2.4, 4.2.5). The fleet ends the link of t's machine when
	// t is still the committed view and not stale; the view turns stale and
	// the link is supervised as after any loss (3.5.2, 3.5.5). Contract
	// change 14.
	Drop(t session.Target)
	// Active: the user had input in the window (a key, a click, a paste,
	// the focus gained), wherever it went; for the ssh agent of this
	// machine's server (fleet/activity.go).
	Active()
}

// Options configure Run.
type Options struct {
	Pass    *guard.Pass // from guard.Check; Run starts nothing without a valid one
	Fleet   Fleet
	Initial *session.Target   // what to show first; nil with Hub set: start in the hub
	Hub     *fleet.HubRequest // open the hub at start
	OpenHub func(req fleet.HubRequest, events <-chan hub.Event, theme ui.Theme) chrome.Overlay
	Keys    *keys.Table    // nil: defaults
	Chrome  chrome.Chrome  // nil: chrome.Plain
	Colors  []config.Color // the `color` lines
	Version string
	In, Out *os.File // nil: os.Stdin, os.Stdout
	Env     []string // nil: os.Environ()
	// Graphics: the outer terminal draws kitty's Unicode placeholders
	// (guard.Answer.Graphics of Pass) and the window's hello claimed
	// proto.CapGraphics, so its servers send the images of the displayed
	// panes. Drawing them also needs 24-bit colour, which is not known
	// before Run starts; Run checks it itself.
	Graphics bool
	// Font reports which code points the outer terminal's font draws
	// (ui.ThemeOptions.Font). nil: Run reads the font of a Linux console
	// (consoleFont); NewModel takes nil as a font that draws everything.
	Font func(r rune) bool
	// Clipboard reads the clipboard of this machine for paste-file
	// (drop.go). nil: SystemClipboard of Env.
	Clipboard func(ctx context.Context) (clipboard.Content, error)
}

var ErrNotTerminal = errors.New("devtools: not a terminal")
var ErrNoServer = errors.New("devtools: the server is not running")
