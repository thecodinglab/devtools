package host

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

func TestAHeadlessHostEndsAfterItsIdleTimeWithNothingAttached(t *testing.T) {
	const idle = 200 * time.Millisecond
	f := newFakes()
	o, moved := headlessOptions(t, f, idle)
	sigs := make(chan os.Signal, 4)
	o.Signals = sigs
	var views atomic.Int32
	o.OnHeadless = func(ctx context.Context) { views.Add(1) }
	h := start(t, o)

	// With its terminal, an idle host never ends by itself.
	staysAlive(t, h, 3*idle, "by itself while it had its terminal")

	sigs <- syscall.SIGHUP
	select {
	case <-h.Headless():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not go headless on a hangup outside a pane")
	}
	var log *os.File
	select {
	case log = <-moved:
	case <-time.After(5 * time.Second):
		t.Fatal("the descriptors were not moved")
	}
	headless := time.Now()
	sigs <- syscall.SIGHUP // a second hangup does nothing
	if log == nil || log.Name() != o.Dir.LogPath(h.ID()) {
		t.Fatalf("the descriptors were moved onto %v, want the log %s", log, o.Dir.LogPath(h.ID()))
	}

	took := endsWithin(t, h, headless, idle+2*time.Second)
	if took < idle-20*time.Millisecond {
		t.Fatalf("the headless host ended after %v, before its idle time of %v", took, idle)
	}
	if n := views.Load(); n != 1 {
		t.Fatalf("the view was told to let go %d times", n)
	}
	if len(moved) != 0 {
		t.Fatal("the second hangup moved the descriptors again")
	}
	if calls := f.claude.Started()[0].Calls(); len(calls) != 1 || calls[0].Method != harness.CallClose {
		t.Fatalf("the session was called %+v", calls)
	}
	b, err := os.ReadFile(o.Dir.LogPath(h.ID()))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{" lost its terminal and goes on headless", " had nothing to do for 200ms with nothing attached: ending"} {
		if !strings.Contains(string(b), h.ID()+want) {
			t.Fatalf("the log lacks %q:\n%s", want, b)
		}
	}
}

func TestAWatcherARunningTurnOrAWaitingQuestionKeepsAHeadlessHostAlive(t *testing.T) {
	const idle = 200 * time.Millisecond
	cases := []struct {
		name string
		// keep makes something keep the host alive and returns what lets
		// it go again.
		keep func(t *testing.T, h *Host, fake *harness.Fake) (release func())
	}{
		{"a watcher", func(t *testing.T, h *Host, fake *harness.Fake) func() {
			cl := dial(t, h)
			if err := cl.Watch(context.Background()); err != nil {
				t.Fatal(err)
			}
			return func() { cl.Close() }
		}},
		{"a running turn", func(t *testing.T, h *Host, fake *harness.Fake) func() {
			fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
			return func() {
				fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
			}
		}},
		{"a waiting question", func(t *testing.T, h *Host, fake *harness.Fake) func() {
			fake.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion}})
			return func() { fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}}) }
		}},
		{"a background agent past its turn", func(t *testing.T, h *Host, fake *harness.Fake) func() {
			agent := harness.Item{ID: "toolu_bg1", Turn: "t0", Type: harness.ItemSubagent, State: harness.ItemRunning,
				Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a77", Background: true}}
			fake.Push(harness.Event{Item: &agent})
			return func() {
				agent.State = harness.ItemDone
				fake.Push(harness.Event{Item: &agent})
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakes()
			o, _ := headlessOptions(t, f, idle)
			h := start(t, o)
			release := c.keep(t, h, f.claude.Started()[0])
			// The status or the subscription has reached the owner.
			waitFor(t, "the keeper to reach the host", func() bool {
				var busy bool
				h.do(context.Background(), func() { busy = len(h.subs) > 0 || h.st.Status != conv.Idle || len(h.bgAgents) > 0 })
				return busy
			})
			h.GoHeadless()
			staysAlive(t, h, 4*idle, "while "+c.name+" kept it")
			let := time.Now()
			release()
			took := endsWithin(t, h, let, idle+2*time.Second)
			if took < idle-20*time.Millisecond {
				t.Fatalf("the host ended %v after %s let go, before its idle time of %v", took, c.name, idle)
			}
		})
	}
}

func TestTheIdleTimeStartsOverWhenSomethingComesAndGoes(t *testing.T) {
	const idle = 400 * time.Millisecond
	f := newFakes()
	o, _ := headlessOptions(t, f, idle)
	o.Headless = true
	h := start(t, o)
	fake := f.claude.Started()[0]
	// Most of the idle time passes; a turn comes and goes; the host then
	// has a whole idle time again.
	time.Sleep(idle * 3 / 4)
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	waitFor(t, "the turn's end", func() bool {
		r, err := o.Dir.ReadRecord(h.ID())
		return err == nil && r.Turns == 1
	})
	ended := time.Now()
	took := endsWithin(t, h, ended, idle+2*time.Second)
	if took < idle-50*time.Millisecond {
		t.Fatalf("the host ended %v after the turn, before a whole idle time of %v", took, idle)
	}
}
