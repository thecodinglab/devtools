// Package mux describes a terminal multiplexer to the commands and
// implements none (R14, 5.3.10 of the plan): the interface Multiplexer, the
// capabilities, the detection of the context a command runs in, the
// selection of the backend and the feature table.
//
// mux.go and caps.go are contracts (6.2, P2-12); P3-6 of docs/ai-plan.md
// added the seventh capability, ai-launch, and its gated methods Launch
// and CanLaunch.
// The types of context.go, select.go and gate.go are contracts too; their
// function bodies and the rows of Features are written by P2-13, and P3-6
// added the row ai.spawn.pane with the behaviour Headless. The package imports
// the standard library, internal/hub, internal/proto, internal/session and
// internal/client/guard, and nothing else (rule 12); only legacy.go imports
// internal/herdr, until P2-08a deletes it.
package mux

import (
	"context"
	"fmt"

	"devtools/internal/client/guard"
	"devtools/internal/hub"
	"devtools/internal/proto"
	"devtools/internal/session"
)

type Backend string

const (
	Devtools Backend = "devtools"
	Tmux     Backend = "tmux"
	Herdr    Backend = "herdr"
)

// Parse accepts exactly the three names.
func Parse(s string) (Backend, error) {
	switch b := Backend(s); b {
	case Devtools, Tmux, Herdr:
		return b, nil
	}
	return "", fmt.Errorf("unknown multiplexer %q, want devtools, tmux or herdr", s)
}

type HubRequest struct {
	Mode  hub.Mode
	Query string
}

// Entry says what a new window shows first.
type Entry struct {
	Target *session.Target // nil: the backend's last or default session
	Hub    *HubRequest     // nil: no hub
}

type Shown int

const (
	ShownInWindow Shown = iota // the window that shows the caller's pane shows it now
	OpenedOnly                 // the session exists; no window was switched
)

type Multiplexer interface {
	Name() Backend
	Caps() Caps

	// Every backend.

	// Show makes the session exist and, when a window shows the caller's
	// pane, switches that window to it. It never starts a client. Without
	// a window it needs CapDetached.
	Show(dir, name string) (Shown, error)
	// Leave moves the caller's window off the session of dir and returns
	// the function that ends that session.
	Leave(dir, fallbackDir, fallbackName string) (closeLast func() error, err error)
	// Hub opens the hub in the caller's window and acts on the pick.
	// Only valid inside this multiplexer.
	Hub(mode hub.Mode, query string) error
	// Sessions lists the sessions of this machine.
	Sessions(ctx context.Context) ([]hub.Item, error)
	// Enter turns this terminal into a window of the multiplexer and
	// returns when the window is detached or closed. It is the only
	// method that starts a client. A nil or invalid Pass is ErrNoPass
	// and starts nothing.
	Enter(p *guard.Pass, e Entry) error

	// Gated. Without the capability each returns *ErrUnsupported and
	// does nothing else.

	Agents(ctx context.Context) ([]hub.Item, error)       // CapAgents
	Jump(agent hub.Item) error                            // CapAgents
	Snapshot(ctx context.Context) (proto.Snapshot, error) // CapLayout
	FocusPane(direction string) (moved bool, err error)   // CapPaneFocus

	// Launch opens a pane that runs the conversation id of devtools ai,
	// whose spawn spec the caller has written, in dir, where says, and
	// returns the pane's id once it exists (CapAILaunch). The backend
	// builds the program the pane runs; the caller names only the
	// conversation. state is the caller's state directory of devtools ai,
	// where the conversation and its spec are: a backend whose panes
	// would keep conversations elsewhere cannot launch it. A server that
	// does not announce the capability, or announces it for another state
	// directory, is *ErrUnsupported too, found before the request is sent.
	// ctx bounds the launch up to the request: a ctx that ends before the
	// request is sent sends none and opens no pane, and its error is
	// returned; once the request is sent the backend waits for its answer,
	// within its own bound, as the pane may exist by then.
	Launch(ctx context.Context, dir, id string, where Placement, state string) (pane string, err error) // CapAILaunch
	// CanLaunch says whether Launch can open a pane for a caller whose
	// state directory of devtools ai is state now, without opening one
	// and without sending anything but a hello: nil, *ErrUnsupported, or
	// why the backend did not answer. A spawn asks it before it writes its
	// spec (section 2 of docs/ai-plan.md, "Launchers").
	CanLaunch(ctx context.Context, state string) error // CapAILaunch
}

// Placement says where Launch opens a conversation: a new tab in the
// session of the caller's pane, a split beside that pane, or a new tab in
// the session of dir, opened when there is none, even from a pane of
// another session (PlacementWorktree: a conversation spawned into another
// worktree than the caller's belongs in that worktree's session). A
// caller outside every pane gets a new tab in the session of dir,
// whatever it asks for, since there is no pane to split.
type Placement string

const (
	PlacementTab      Placement = "tab"
	PlacementSplit    Placement = "split"
	PlacementWorktree Placement = "worktree"
)

var ErrNoPass = guard.ErrNoPass
