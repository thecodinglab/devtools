package server

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/testkit"
)

// fakeHold is a SleepHold that records its release.
type fakeHold struct {
	once     sync.Once
	done     chan struct{}
	released bool
	mu       sync.Mutex
	err      error
}

func newFakeHold() *fakeHold { return &fakeHold{done: make(chan struct{})} }

func (h *fakeHold) Release() {
	h.mu.Lock()
	h.released = true
	h.mu.Unlock()
	h.end(nil)
}

func (h *fakeHold) end(err error) {
	h.once.Do(func() {
		h.err = err
		close(h.done)
	})
}

func (h *fakeHold) Done() <-chan struct{} { return h.done }
func (h *fakeHold) Err() error            { return h.err }

func (h *fakeHold) wasReleased() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.released
}

// fakeInhibitor hands out fakeHolds, or fails while fail is set.
type fakeInhibitor struct {
	mu    sync.Mutex
	holds []*fakeHold
	fail  bool
}

func (f *fakeInhibitor) start(who, why string) (SleepHold, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, errors.New("no logind")
	}
	h := newFakeHold()
	f.holds = append(f.holds, h)
	return h, nil
}

// held is the number of holds taken and whether the last one is held.
func (f *fakeInhibitor) held() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.holds) == 0 {
		return 0, false
	}
	last := f.holds[len(f.holds)-1]
	select {
	case <-last.done:
		return len(f.holds), false
	default:
		return len(f.holds), true
	}
}

func newGuard(f *fakeInhibitor) *sleepGuard {
	return &sleepGuard{start: f.start, log: slog.New(slog.DiscardHandler)}
}

// settled waits until no take runs.
func settled(g *sleepGuard) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.taking {
		g.cond().Wait()
	}
}

// heldAs waits until the guard settled and the fake has n holds, the last
// one held or not.
func heldAs(t *testing.T, f *fakeInhibitor, n int, on bool) {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, "the holds settle", func() bool {
		got, held := f.held()
		return got == n && held == on
	})
}

func TestSleepGuardHoldsWhileWanted(t *testing.T) {
	f := &fakeInhibitor{}
	g := newGuard(f)
	g.set(true)
	g.set(true) // still wanted: the same hold
	heldAs(t, f, 1, true)
	settled(g)
	g.set(true)
	heldAs(t, f, 1, true)
	g.set(false)
	heldAs(t, f, 1, false)
	g.set(true)
	heldAs(t, f, 2, true)
	g.stop()
	if _, on := f.held(); on {
		t.Fatal("the hold outlived the stop")
	}
	g.set(true)
	settled(g)
	if n, _ := f.held(); n != 2 {
		t.Fatal("a stopped guard took a hold")
	}
}

// A take that ends after the agent stopped working releases what it took.
func TestSleepGuardReleasesATakeNobodyWantsAnyMore(t *testing.T) {
	gate := make(chan struct{})
	f := &fakeInhibitor{}
	g := newGuard(f)
	g.start = func(who, why string) (SleepHold, error) {
		<-gate
		return f.start(who, why)
	}
	g.set(true)
	g.set(false)
	close(gate)
	heldAs(t, f, 1, false)
}

func TestSleepGuardPausesForTheExec(t *testing.T) {
	gate := make(chan struct{})
	f := &fakeInhibitor{}
	g := newGuard(f)
	g.start = func(who, why string) (SleepHold, error) {
		<-gate
		return f.start(who, why)
	}
	g.set(true) // a take runs
	paused := make(chan struct{})
	go func() {
		g.pause()
		close(paused)
	}()
	select {
	case <-paused:
		t.Fatal("pause returned while a take ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	<-paused
	// pause waits: what the take took is gone when it returns
	if n, on := f.held(); n != 1 || on {
		t.Fatalf("after the pause: %d holds, held %v; want 1, false", n, on)
	}
	g.set(true)
	settled(g)
	if n, _ := f.held(); n != 1 {
		t.Fatal("a paused guard took a hold")
	}
	g.resume()
	heldAs(t, f, 2, true)
	// a resume when no agent works takes none
	g.set(false)
	g.pause()
	g.resume()
	settled(g)
	if n, _ := f.held(); n != 2 {
		t.Fatal("a resume took a hold nobody wanted")
	}
}

func TestSleepGuardWaitsAfterAFailure(t *testing.T) {
	f := &fakeInhibitor{fail: true}
	g := newGuard(f)
	g.set(true)
	settled(g)
	f.mu.Lock()
	f.fail = false
	f.mu.Unlock()
	g.set(false)
	g.set(true) // within sleepRetry of the failure
	settled(g)
	if n, _ := f.held(); n != 0 {
		t.Fatal("a hold was tried again right after a failure")
	}
	g.mu.Lock()
	g.failedAt = time.Now().Add(-sleepRetry)
	g.mu.Unlock()
	g.set(true)
	heldAs(t, f, 1, true)

	// A hold that ends on its own counts as a failure.
	f.mu.Lock()
	first := f.holds[0]
	f.mu.Unlock()
	first.end(errors.New("systemd-inhibit: access denied"))
	testkit.Eventually(t, 5*time.Second, "the guard notices", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.hold == nil && !g.failedAt.IsZero()
	})
	g.set(true)
	settled(g)
	if n, _ := f.held(); n != 1 {
		t.Fatal("a hold was tried again right after one ended on its own")
	}
}

// The core follows its agents: a working agent takes the hold, and it is
// released when none works any more, also when its pane closes.
func TestServerHoldsSleepWhileAnAgentWorks(t *testing.T) {
	f := &fakeInhibitor{}
	ts := newTestServer(t, func(o *Options) { o.InhibitSleep = f.start })
	c := ts.oneshot()
	_, _, p := ts.open(c)
	var split proto.PaneSplitResult
	ok(t, c, proto.PaneSplit{Pane: p, Direction: proto.SplitRight}).Msg.Decode(&split)
	q := split.Pane

	put := func(pane, status string) {
		ts.do(func(c *core) { c.PutAgent(pane, proto.Agent{Kind: proto.AgentClaude, Status: status}) })
		settled(&ts.s.sleep)
	}

	put(p, proto.StatusIdle)
	if n, _ := f.held(); n != 0 {
		t.Fatal("an idle agent holds the sleep")
	}
	put(p, proto.StatusWorking)
	heldAs(t, f, 1, true)
	put(q, proto.StatusWorking)
	put(p, proto.StatusBlocked)
	heldAs(t, f, 1, true) // one agent still works
	put(q, proto.StatusDone)
	heldAs(t, f, 1, false)

	put(q, proto.StatusWorking)
	heldAs(t, f, 2, true)
	ok(t, c, proto.PaneClose{Pane: q})
	heldAs(t, f, 2, false) // the agent of a closed pane works no more

	put(p, proto.StatusWorking)
	heldAs(t, f, 3, true)
	ts.s.halt()
	if _, on := f.held(); on {
		t.Fatal("the hold outlived the server")
	}
}

// A failure is tried again after sleepRetry while the agent works, without
// any further change of the agents.
func TestSleepGuardRetriesWhileWanted(t *testing.T) {
	old := sleepRetry
	sleepRetry = 50 * time.Millisecond
	t.Cleanup(func() { sleepRetry = old })
	f := &fakeInhibitor{fail: true}
	g := newGuard(f)
	g.set(true)
	settled(g)
	f.mu.Lock()
	f.fail = false
	f.mu.Unlock()
	heldAs(t, f, 1, true)
	g.stop()
}

// slowHold is a hold whose Release waits for its gate, as a helper that
// takes a moment to end.
type slowHold struct {
	*fakeHold
	gate chan struct{}
}

func (h slowHold) Release() {
	<-h.gate
	h.fakeHold.Release()
}

// A release that runs when the upgrade pauses is waited for: the helper
// ends before the exec.
func TestSleepGuardPauseWaitsForARelease(t *testing.T) {
	gate := make(chan struct{})
	h := slowHold{fakeHold: newFakeHold(), gate: gate}
	g := &sleepGuard{log: slog.New(slog.DiscardHandler), start: func(who, why string) (SleepHold, error) { return h, nil }}
	g.set(true)
	settled(g)
	g.set(false) // its release waits for the gate
	paused := make(chan struct{})
	go func() {
		g.pause()
		close(paused)
	}()
	select {
	case <-paused:
		t.Fatal("pause returned while a release ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	<-paused
	if !h.wasReleased() {
		t.Fatal("pause returned before the hold was released")
	}
}
