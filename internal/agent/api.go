// Package agent recognises the coding agents running in panes and follows
// their status (3.6 of the plan). It imports the standard library and
// internal/session only (import rule 6).
//
// This file is the contract (P2-00) and is read-only for the package that
// implements it (P2-05): Tracker, Set, Rank and Rollup are written there.
// Adding a Kind is the one change it takes from elsewhere: AI came with
// devtools ai (section 6 of docs/ai-plan.md).
package agent

import "time"

// Kind is what agent a pane runs; "" is not an agent.
type Kind string

const (
	Claude Kind = "claude"
	Codex  Kind = "codex"
	// AI is the host of a devtools ai conversation (devtools ai, devtools
	// ai resume [id]). Its status comes from its OSC 7501 reports only.
	AI Kind = "ai"
)

// Status is what an agent is doing.
type Status string

const (
	Idle    Status = "idle"
	Working Status = "working"
	Blocked Status = "blocked"
	Done    Status = "done"
	Unknown Status = "unknown"
)

// Proc is one process of a pane's foreground group. Pid and Pgid are 0 when
// they are not known; the trackers do not read them, internal/agent/resume
// does (the lookup of an agent's conversation, the leader of the group).
type Proc struct {
	Pid  int
	Pgid int
	Name string
	Args []string
}

// Report is one OSC 7501 report, parsed by the engine and handed over as
// vt.AgentReport. State may also be "error", which the table of 3.6 maps to
// idle.
type Report struct{ State, Kind string }

// State is what is known of the agent of one pane.
type State struct {
	Kind   Kind
	Status Status
	Since  time.Time // the last change of Status
	Title  string
}

// Change is one change of the agent of a pane, as Set reports it.
type Change struct {
	Pane   string
	State  State // Kind "" means the pane is no longer an agent
	Notify bool  // a transition into blocked or done: emit event.agent
	// Event is what the change tells a user who is away from the machine
	// (docs/mobile-plan.md, section 7). It does not depend on Seen: a turn
	// that ends while a window shows the pane goes to idle and not to done,
	// and is EventFinished all the same.
	Event Event
}

// Event is something a user who is away may want to be told of; "" is
// nothing.
type Event string

const (
	// EventAsked: the agent waits for the user now and did not before.
	EventAsked Event = "asked"
	// EventFinished: the agent left working without asking. How the turn
	// ended, well or not, no pane says.
	EventFinished Event = "finished"
)
