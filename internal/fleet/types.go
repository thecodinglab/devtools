// Package fleet is the client's model of all machines: which are connected,
// what they report, what the window shows and what the hub and the status
// row get (3.5, 3.6.3 of the plan).
//
// This file is the contract (P2-00) and is read-only for the packages that
// implement it (P2-03, P2-06): Fleet, New and its methods are written
// there.
package fleet

import (
	"time"

	"devtools/internal/agent"
	"devtools/internal/config"
	"devtools/internal/hub"
	"devtools/internal/proto"
	"devtools/internal/remote"
	"devtools/internal/session"
)

// Options configure New.
type Options struct {
	Machines   []config.Machine
	Dialer     remote.Dialer
	Clock      Clock // real time in production
	Cols, Rows int   // pane area
}

// Clock is the time the fleet runs on: real time in production, a fake one
// in tests (fleettest, P2-03).
type Clock interface {
	Now() time.Time
	// AfterFunc calls f in its own goroutine once d has passed, unless the
	// timer is stopped first.
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a timer of a Clock.
type Timer interface {
	// Stop prevents the call; false when it already ran or was stopped.
	Stop() bool
}

// UpdateKind says what an Update carries.
type UpdateKind int

const (
	Shown     UpdateKind = iota // a switch committed; Target and View are set; frames follow
	Frame                       // a frame, event.reflow, or the state of the displayed target (state.snapshot, contract change 14)
	Summary                     // roll-up, machine states, mode
	Stale                       // the displayed machine was lost; Target and Problem are set
	Notice                      // one sanitised line for the status row
	Bell                        // ring the outer terminal once
	OpenHub                     // a routed ui.hub arrived, or nothing is left to show
	Clipboard                   // event.clipboard of the displayed target
	// Image: an image.put, image.place or image.del of the displayed
	// target, in Frame, as its server sent it (proto/graphics.go); the
	// client checks it. Only a window whose hello claimed graphics gets
	// any. Added by P6b after the contract.
	Image
	// ImagesLost: image updates were dropped because the client did not
	// take them fast enough (imageBound). The client drops every image of
	// the view, as it lacks some of what its server sent, and the fleet
	// has asked that server for all of them again. Every image update
	// before it was delivered and none that was dropped comes after it.
	// It also comes when the server showed the view again, after another,
	// while a switch runs, which leaves no Shown to carry Update.Anew.
	ImagesLost
)

// Update is one thing the client renders.
type Update struct {
	Kind   UpdateKind
	Target session.Target
	View   proto.ViewOK
	// Anew, of a Shown: the server showed another view on the link since
	// the window last got a Shown of this one (a switch it accepted and
	// that was rolled back, or replaced by a switch back), so it sends the
	// view's images from scratch, and the window cannot tell which of
	// those it holds were deleted meanwhile. The window drops every image
	// of the view, and the fleet has asked the server for all of them
	// again (image.resend). Added by P6b after the contract.
	Anew    bool
	Frame   proto.Msg
	Summary SummaryData
	Problem hub.Problem
	Notice  string
	Hub     HubRequest
	Data    []byte
}

// HubRequest is the hub a routed ui.hub asks for.
type HubRequest struct {
	Mode  hub.Mode
	Query string
	Here  session.Target
}

// SummaryData is what the status row shows of all machines.
type SummaryData struct {
	Mode     string         // "showing", "switching", "stale", "none"
	Target   session.Target // what is displayed or being switched to
	Top      agent.Status   // roll-up over all online machines
	Counts   map[agent.Status]int
	Machines []MachineState // local first, then config order
	Stale    bool           // the displayed view is stale; stays true while Mode is "switching" away from it
	Urgent   session.Target // the most urgent blocked or done agent of an online machine: machine, session, tab, pane; zero when none
}

// MachineState is the state of one machine.
type MachineState struct {
	Name    string // config alias; "" local
	Host    string // welcome.host, sanitised, secondary
	State   string // "off", "connecting", "online", "retrying", "attention"
	Problem hub.Problem
	Agents  map[agent.Status]int
	Busy    int // agents that were not idle in the last snapshot; kept while State is "off"
	// Version is welcome.version of the machine's server, sanitised; kept
	// after the link is gone. Installed is what its server says is
	// installed and waits for a restart of the server (welcome.installed,
	// event.update): "" none, "unknown" a build that did not say its version.
	Version   string
	Installed string
}
