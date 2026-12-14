package host

import (
	"time"

	"devtools/internal/ai/conv"
)

// The idle exit of a headless host (section 2 of docs/ai-plan.md, "Host
// and views"). A headless host goes on as long as any of these holds:
//
//   - a turn runs, or a message was sent whose turn has not ended: the
//     status is working;
//   - a request of the harness waits for an answer: the status is blocked;
//   - something is attached: a view or a watcher subscribed (the local
//     view until it closes its subscription, each ai.watch of the endpoint
//     until its connection ends; local.go);
//   - a switch of harness runs;
//   - a background agent runs past the turn that started it (bgAgents,
//     agents.go): the status says idle, but the harness, and the agent
//     with it, would end with the host.
//
// When none has held for Options.IdleExit, the host stops; the
// conversation can be resumed, so nothing is lost. The timer runs on the
// owner goroutine and is driven by the owner's own state, so it never
// races it: checkIdle runs after every change of the status
// (updateStatus), of the subscribers and of the switch, starts the timer
// when the host has just become idle and stops it when it no longer is.
// So the timer starts over whenever one of the conditions becomes true
// and then false again. A host that is not headless never runs it.

// idle reports whether the headless host has nothing to do. It runs on
// the owner goroutine.
func (h *Host) idle() bool {
	return h.headless && !h.ended && h.st.Status == conv.Idle && len(h.subs) == 0 && h.sw == nil && len(h.bgAgents) == 0
}

// checkIdle starts the idle timer when the host has become idle and stops
// it when it no longer is. It runs on the owner goroutine, or in Start
// before the owner runs; own ends the host when the timer fires.
func (h *Host) checkIdle() {
	switch idle := h.idle(); {
	case idle && h.idleT == nil:
		h.idleT = time.NewTimer(h.idleExit)
	case !idle && h.idleT != nil:
		h.idleT.Stop()
		h.idleT = nil
	}
}
