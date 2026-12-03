package fleet

import (
	"time"

	"devtools/internal/proto"
)

// The window's activity, for the ssh agent its own machine's server hands
// out (server/sshagent.go): that server ranks the windows by the input they
// had, but sees only the input that goes to its own sessions. Active tells
// it of the rest, a session of another machine or the hub, with
// input.activity on the local link, and every dial carries how long ago
// the last input was (hello.idle, Idle).

// activityEvery is how often input.activity goes out at most while the
// user types; the last input of a burst goes out at the end of its second.
const activityEvery = time.Second

// activityState is the loop's part of the activity.
type activityState struct {
	sent  time.Time // the last input.activity
	trail *timer    // the one that reports the end of a burst
}

// Active records input of the user in the window: a key, a click, a paste,
// the focus gained. Safe from any goroutine.
func (f *Fleet) Active() {
	f.inputAt.Store(f.clock.Now().UnixNano())
	f.post(f.reportActivity)
}

// Idle is how long ago the window last had input; the window's start
// counts as input. Safe from any goroutine: the dials ask for it.
func (f *Fleet) Idle() time.Duration {
	return max(f.clock.Now().Sub(time.Unix(0, f.inputAt.Load())), 0)
}

// reportActivity sends input.activity on the local link, at most once per
// activityEvery; input within that time goes out at its end.
func (f *Fleet) reportActivity() {
	a := &f.activity
	if a.trail.active() {
		return
	}
	if wait := activityEvery - f.clock.Now().Sub(a.sent); wait > 0 {
		a.trail = f.after(wait, f.sendActivity)
		return
	}
	f.sendActivity()
}

// sendActivity is input.activity on the local link, when its server claims
// CapActivity. While the link is down nothing is sent: its next hello says
// how long ago the input was.
func (f *Fleet) sendActivity() {
	mc := f.byName[""]
	if mc == nil || mc.status != "online" || !hasCap(mc, proto.CapActivity) {
		return
	}
	f.activity.sent = f.clock.Now()
	f.send(mc, proto.Encode(proto.Activity{Ago: f.Idle().Milliseconds()}))
}
