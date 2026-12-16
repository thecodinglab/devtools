package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// fakeInhibit stands for platform.InhibitSleep: it records each hold taken
// and released, and fails the takes while fail is set. Each hold it gives
// is kept in holds, so that a test can end one by itself (die), as a
// helper that never got the lock does.
type fakeInhibit struct {
	mu     sync.Mutex
	events []string // "take who/why", "release" and "failed"
	held   int
	fail   bool
	holds  []*fakeHold
}

type fakeHold struct {
	f    *fakeInhibit
	once sync.Once
	done chan struct{}
	err  error // why it ended; set before done is closed
}

// end ends the hold once, as released or with err.
func (h *fakeHold) end(event string, err error) {
	h.once.Do(func() {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		h.f.held--
		h.f.events = append(h.f.events, event)
		h.err = err
		close(h.done)
	})
}

func (h *fakeHold) Release()              { h.end("release", errors.New("released")) }
func (h *fakeHold) Done() <-chan struct{} { return h.done }

func (h *fakeHold) Err() error {
	select {
	case <-h.done:
		return h.err
	default:
		return nil
	}
}

// die ends the hold by itself, as systemd-inhibit does that logind turned
// down.
func (h *fakeHold) die() { h.end("died", errors.New("Failed to inhibit: Access denied")) }

func (f *fakeInhibit) take(who, why string) (SleepHold, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		f.events = append(f.events, "failed")
		return nil, errors.New("no program here keeps the machine awake")
	}
	f.held++
	f.events = append(f.events, "take "+who+"/"+why)
	h := &fakeHold{f: f, done: make(chan struct{})}
	f.holds = append(f.holds, h)
	return h, nil
}

// last returns the hold taken last, nil when none was.
func (f *fakeInhibit) last() *fakeHold {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.holds) == 0 {
		return nil
	}
	return f.holds[len(f.holds)-1]
}

// failing sets whether the takes fail.
func (f *fakeInhibit) failing(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

// state returns the holds held now and every event so far.
func (f *fakeInhibit) state() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held, slices.Clone(f.events)
}

// working starts a turn of fake and returns what ends it.
func working(fake *harness.Fake) (end func()) {
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	return func() {
		fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	}
}

func TestKeepAwakeIsHeldWhileWorkingOutsideAPaneAndReleasedWhenIdle(t *testing.T) {
	t.Setenv(EnvInhibit, "1")
	f := newFakes()
	o := options(t, f)
	in := &fakeInhibit{}
	o.Inhibit = in.take
	var logged []string
	var lmu sync.Mutex
	o.Log = func(format string, args ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, format)
	}
	h := start(t, o)
	fake := f.claude.Started()[0]
	if held, _ := in.state(); held != 0 {
		t.Fatal("an idle conversation holds the machine awake")
	}

	end := working(fake)
	waitFor(t, "the hold of a working conversation", func() bool { held, _ := in.state(); return held == 1 })
	end()
	waitFor(t, "the release at idle", func() bool { held, _ := in.state(); return held == 0 })

	// Blocked on a question is not working either.
	end = working(fake)
	waitFor(t, "the hold of the second turn", func() bool { held, _ := in.state(); return held == 1 })
	fake.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion}})
	waitFor(t, "the release while a question waits", func() bool { held, _ := in.state(); return held == 0 })
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	waitFor(t, "the hold once the question is answered", func() bool { held, _ := in.state(); return held == 1 })

	// The end of the host releases it, before Done.
	stop(t, h)
	held, events := in.state()
	if held != 0 {
		t.Fatalf("the hold outlived the host: %q", events)
	}
	if want := "take devtools ai/a conversation is working"; events[0] != want {
		t.Fatalf("the first hold was %q, want %q", events[0], want)
	}
	end()

	// A failure is logged once, and the host goes on.
	f = newFakes()
	o = options(t, f)
	in = &fakeInhibit{fail: true}
	o.Inhibit = in.take
	logged = nil
	o.Log = func(format string, args ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, format)
	}
	h = start(t, o)
	fake = f.claude.Started()[0]
	for range 2 {
		end := working(fake)
		waitFor(t, "a try to take the hold", func() bool {
			_, events := in.state()
			return len(events) > 0 && events[len(events)-1] == "failed"
		})
		end()
		waitFor(t, "idle", func() bool { return h.Conversation().Snapshot().Status == "idle" })
		time.Sleep(20 * time.Millisecond)
	}
	if _, events := in.state(); len(events) < 2 {
		t.Fatalf("the hold was tried %q", events)
	}
	lmu.Lock()
	n := 0
	for _, l := range logged {
		if strings.Contains(l, "keep-awake") {
			n++
		}
	}
	lmu.Unlock()
	if n != 1 {
		t.Fatalf("the failure to keep awake was logged %d times", n)
	}
}

// Inside a pane the server holds the machine awake while the view
// reports the status working; a background agent past its turn leaves the
// status idle, so the server lets the machine sleep, and the host holds
// its own lock for it.
func TestKeepAwakeInsideAPaneIsHeldOnlyForWorkTheStatusDoesNotShow(t *testing.T) {
	t.Setenv(EnvInhibit, "1")
	o, a := agentOptions(t)
	o.InPane = true
	in := &fakeInhibit{}
	o.Inhibit = in.take
	h := start(t, o)
	fake := a.claude.Started()[0]
	c := h.Conversation()

	// A working turn is the server's to hold.
	end := working(fake)
	waitFor(t, "working", func() bool { return c.Snapshot().Status == conv.Working })
	time.Sleep(200 * time.Millisecond)
	if _, events := in.state(); len(events) != 0 {
		t.Fatalf("a working host inside a pane held the machine awake itself: %q", events)
	}

	// A background agent that outlives the turn is the host's.
	bg := taskItem
	bg.State = harness.ItemRunning
	bg.Run.Background = true
	push(t, h, fake, bg)
	end()
	waitFor(t, "idle", func() bool { return c.Snapshot().Status == conv.Idle })
	waitFor(t, "the hold of the background agent", func() bool { held, _ := in.state(); return held == 1 })
	done := bg
	done.State = harness.ItemDone
	push(t, h, fake, done)
	waitFor(t, "the release once the agent is done", func() bool { held, _ := in.state(); return held == 0 })
}

func TestDevtoolsInhibitSleepZeroTakesNoLock(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	f := newFakes()
	o := options(t, f)
	in := &fakeInhibit{}
	o.Inhibit = in.take
	start(t, o)
	end := working(f.claude.Started()[0])
	time.Sleep(200 * time.Millisecond)
	end()
	if _, events := in.state(); len(events) != 0 {
		t.Fatalf("DEVTOOLS_INHIBIT_SLEEP=0 still held the machine awake: %q", events)
	}
}

// countLogged returns how many of the lines logged hold what.
func countLogged(mu *sync.Mutex, logged *[]string, what string) int {
	mu.Lock()
	defer mu.Unlock()
	n := 0
	for _, l := range *logged {
		if strings.Contains(l, what) {
			n++
		}
	}
	return n
}

func TestAKeepAwakeHelperThatEndsByItselfIsLoggedOnceAndTakenAgainWhileTheTurnRuns(t *testing.T) {
	t.Setenv(EnvInhibit, "1")
	savedMin, savedMax := awakeRetryMin, awakeRetryMax
	awakeRetryMin, awakeRetryMax = 20*time.Millisecond, 80*time.Millisecond
	t.Cleanup(func() { awakeRetryMin, awakeRetryMax = savedMin, savedMax })
	f := newFakes()
	o := options(t, f)
	in := &fakeInhibit{}
	o.Inhibit = in.take
	var logged []string
	var lmu sync.Mutex
	o.Log = func(format string, args ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	h := start(t, o)
	end := working(f.claude.Started()[0])
	waitFor(t, "the hold of a working conversation", func() bool { held, _ := in.state(); return held == 1 })

	// The helper exits on its own, as systemd-inhibit does when logind
	// turns the lock down, and logind goes on turning it down for a while.
	in.failing(true)
	in.last().die()
	waitFor(t, "two more tries while the turn runs", func() bool {
		_, events := in.state()
		return slices.Index(events, "died") >= 0 && len(events)-slices.Index(events, "died") > 2
	})
	if held, _ := in.state(); held != 0 {
		t.Fatalf("%d holds are counted after the helper died", held)
	}
	// logind is back: the next try holds again, with the turn still
	// running and no change of status meanwhile.
	in.failing(false)
	waitFor(t, "the hold taken again", func() bool { held, _ := in.state(); return held == 1 })
	if s := h.Conversation().Snapshot().Status; s != conv.Working {
		t.Fatalf("the status is %s, want working", s)
	}
	if n := countLogged(&lmu, &logged, "keep-awake"); n != 1 {
		t.Fatalf("the failures to keep awake were logged %d times", n)
	}
	if n := countLogged(&lmu, &logged, "Access denied"); n != 1 {
		t.Fatal("the log does not say why the helper ended")
	}

	// The retries are spaced: no more than the delays allow.
	_, events := in.state()
	tries := len(events) - slices.Index(events, "died") - 1
	if tries > 20 {
		t.Fatalf("the hold was tried %d times in a few delays", tries)
	}
	end()
	waitFor(t, "the release at idle", func() bool { held, _ := in.state(); return held == 0 })
}

func TestTheHiddenSummaryTurnOfASwitchKeepsTheMachineAwake(t *testing.T) {
	t.Setenv(EnvInhibit, "1")
	f := newFakes()
	o := options(t, f)
	in := &fakeInhibit{}
	o.Inhibit = in.take
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	claude := lastFake(t, f.claude)
	// Over codex's budget: the switch asks claude for a summary.
	bigTurns(t, c, sub, claude, 6, 30<<10)
	waitFor(t, "the release after the turns", func() bool { held, _ := in.state(); return held == 0 })

	done := make(chan error, 1)
	go func() { done <- c.Switch(context.Background(), conv.SwitchTo{Harness: harness.Codex}) }()
	var ask harness.Call
	waitFor(t, "the request for a summary", func() bool {
		for _, call := range claude.Calls() {
			if call.Method == harness.CallSend && strings.Contains(call.Input.Text, "summary") {
				ask = call
				return true
			}
		}
		return false
	})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "hidden", Ref: ask.Ref, Phase: harness.TurnStarted}})
	// The views see no turn, but the machine is kept awake.
	waitFor(t, "the hold during the summary", func() bool { held, _ := in.state(); return held == 1 })
	if s := c.Snapshot().Status; s != conv.Idle {
		t.Fatalf("the status during the hidden turn is %s", s)
	}
	claude.Push(harness.Event{Item: &harness.Item{ID: "hidden-a", Turn: "hidden", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "THE SUMMARY"}})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "hidden", Ref: ask.Ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the release after the summary", func() bool { held, _ := in.state(); return held == 0 })
}
