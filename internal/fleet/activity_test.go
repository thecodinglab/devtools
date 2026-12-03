package fleet_test

import (
	"testing"
	"time"

	"devtools/internal/fleet"
	"devtools/internal/fleet/fleettest"
	"devtools/internal/proto"
)

// withActivity makes the links of machine name claim CapActivity.
func withActivity(r *fleettest.Rig, name string) {
	w := r.M(name).Welcome()
	w.Caps = append(append([]string(nil), w.Caps...), proto.CapActivity)
	r.M(name).SetWelcome(w)
}

// The window's input reaches its own machine's server as input.activity, at
// most once a second, the end of a burst at the end of its second; no other
// machine gets it.
func TestActivityReachesTheLocalServerOnceASecond(t *testing.T) {
	r := fleettest.New(t, machines("macmini connect")...)
	withActivity(r, "")
	withActivity(r, "macmini")
	r.M("").Online(fleettest.Snapshot(here))
	r.Settle(func(s fleet.SummaryData) bool { return fleettest.StateOf(s, "") == "online" })
	online(t, r, "macmini", fleettest.Snapshot(fleettest.Sess{N: 2, Dir: "/srv/blog", Label: "blog"}))
	sent := func() int { return len(r.M("").SentOf(proto.TypeInputActivity)) }

	r.F.Active()
	r.Eventually("the first input.activity", func() bool { return sent() == 1 })

	r.Advance(400 * time.Millisecond)
	r.F.Active()
	r.F.Active()
	r.Clock.WaitTimer(t, 600*time.Millisecond)
	if n := sent(); n != 1 {
		t.Fatalf("%d input.activity within a second, want 1", n)
	}
	r.Advance(600 * time.Millisecond)
	r.Eventually("the input.activity at the end of the burst", func() bool { return sent() == 2 })

	r.Advance(5 * time.Second)
	if got := r.F.Idle(); got != 5600*time.Millisecond {
		t.Errorf("Idle() = %v, want 5.6s since the last input", got)
	}
	if n := len(r.M("macmini").SentOf(proto.TypeInputActivity)); n != 0 {
		t.Errorf("macmini got %d input.activity, want none", n)
	}
}

func TestNoActivityForAServerWithoutTheCapability(t *testing.T) {
	r := start(t)
	r.F.Active()
	r.Advance(2 * time.Second)
	time.Sleep(20 * time.Millisecond)
	if n := len(r.M("").SentOf(proto.TypeInputActivity)); n != 0 {
		t.Fatalf("a server without activity got %d input.activity", n)
	}
}
