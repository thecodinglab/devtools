package spawn

// Starting a spawned conversation (section 2 of docs/ai-plan.md,
// "Launchers"). It runs as a subagent of the conversation that spawned it:
// its host is headless (headless.go), in no pane of any multiplexer, and
// the spawner's view lists it and shows it in place (internal/ai/tui,
// sidebar.go and agentstrip.go). The spawner waits up to ReadyWait for the
// child's hello on its endpoint (ready.go), and only then reports the
// spawn.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// Launcher starts the host of a spawned conversation, whose spec the
// caller has written. Headless is the one there is; the tests have others.
type Launcher interface {
	// Launch starts a host of the conversation id in dir. It returns once
	// the host's process exists, not once the host is ready.
	Launch(ctx context.Context, dir, id string) error
}

// ErrUncertain is matched by the error of a spawn whose outcome is not
// known: the host took the spec, so it may be working on the prompt, but
// did not say hello before the spawner gave up (UncertainError).
var ErrUncertain = errors.New("spawn: the spawned conversation may be running")

// UncertainError is the error of a spawn that failed after its host took
// the spec: the launch or the wait for the hello failed (Err), yet the
// conversation ID exists and may have sent its prompt just before the
// spawner gave up. A caller looks at the conversation before it spawns
// the same task again. It matches ErrUncertain and Err.
type UncertainError struct {
	ID  string
	Err error
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("%v; but %s took its spec before that, so it may be working on its prompt: "+
		"look at it with conversation_status before spawning the task again", e.Err, e.ID)
}

func (e *UncertainError) Unwrap() []error { return []error{ErrUncertain, e.Err} }

// Start spawns the conversation spec describes, in the order of section 2
// of the plan: it takes a place of the quota and writes the spec (Reserve,
// refused with the errors of the limits); then it has launcher start the
// host in spec.Cwd; then it waits for the host's hello (WaitReady) until
// ready after the spec was written, ReadyWait for a ready of zero or less,
// and returns the welcome, whose SpawnTurn is the ref of the turn of the
// spec's prompt.
//
// The spec carries that moment as its ReadyBy, which Start sets, so that
// the host and the spawner give up together: a host that has not sent the
// prompt by then stops without sending it. A launch that fails, and a host
// that does not say hello in time, give the place back by taking the spec
// back (Withdraw). When the host had taken it already, its record holds
// the place while it runs, and the error is *UncertainError: the host may
// have sent the prompt in the moment before ReadyBy and run on.
func Start(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, launcher Launcher, ready time.Duration) (wire.Welcome, error) {
	return start(ctx, d, l, spec, nil, launcher, ready)
}

// StartHeld is Start for a spawn that took its place of the quota before
// with h (HoldPlace): the final spec is written in the place of h's
// placeholder (Hold.replace) instead of reserving one, so that the spawn
// is not refused for the limits now. A spawn that fails before the launch
// gives the place back; after it, it fails as Start does. h is
// StartHeld's from the call on, and its Release does nothing.
func StartHeld(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, h *Hold, launcher Launcher, ready time.Duration) (wire.Welcome, error) {
	if h == nil {
		return wire.Welcome{}, errors.New("spawn: no place held")
	}
	return start(ctx, d, l, spec, h, launcher, ready)
}

// start is Start, with the place of h when it is not nil.
func start(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, h *Hold, launcher Launcher, ready time.Duration) (wire.Welcome, error) {
	if h != nil {
		h.passed.Store(true)
	}
	if ready <= 0 {
		ready = ReadyWait
	}
	err := spec.Check()
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if h != nil {
			h.end()
			_, _ = Withdraw(d, h.id)
		}
		return wire.Welcome{}, err
	}
	// The bound is taken from the wall clock, the one a host compares
	// ReadyBy with, and counts from just before the spec is written: the
	// launch is part of it.
	readyBy := time.Now().Add(ready)
	spec.ReadyBy = readyBy.UTC().Round(0)
	if h != nil {
		err = h.replace(l, spec, time.Now)
	} else {
		err = Reserve(d, l, spec)
	}
	if err != nil {
		return wire.Welcome{}, err
	}
	// fail gives the place back, or says that the host has it.
	fail := func(err error) (wire.Welcome, error) {
		taken, werr := Withdraw(d, spec.ID)
		if taken || werr != nil {
			return wire.Welcome{}, &UncertainError{ID: spec.ID, Err: errors.Join(err, werr)}
		}
		return wire.Welcome{}, err
	}
	if err := launcher.Launch(ctx, spec.Cwd, spec.ID); err != nil {
		return fail(fmt.Errorf("spawn: the host of %s could not be started: %w", spec.ID, err))
	}
	w, err := WaitReady(ctx, d, spec.ID, time.Until(readyBy))
	if err != nil {
		return fail(err)
	}
	return w, nil
}
