package spawn

// Launchers: where a spawned conversation opens (section 2 of
// docs/ai-plan.md, "Launchers"; section 6, "mux" and "CLI"). The spawn
// tool tries them in order, each checked before anything is written: the
// pane of a devtools server on the machine (capability ai-launch), which
// the CLI adapts from mux.Multiplexer.Launch, since this package may not
// import mux or backend (import rule 14), and last, always, the headless
// launcher of this package (headless.go). Spawning therefore never depends
// on a multiplexer. With every launcher the spawner then waits up to
// ReadyWait for the child's hello on its endpoint (ready.go), and only
// then reports the spawn.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// Placement says where a launcher opens a conversation: a new tab in the
// session of the caller's worktree, a split beside the caller's pane, or
// a new tab in the session of the directory the conversation runs in,
// opened when there is none, whatever pane the caller runs in
// (PlacementWorktree, the spawn into another worktree, whose conversation
// belongs with that worktree and not beside the caller). The headless
// launcher has no pane and takes none of them into account.
type Placement string

const (
	PlacementTab      Placement = store.PlacementTab
	PlacementSplit    Placement = store.PlacementSplit
	PlacementWorktree Placement = store.PlacementWorktree
)

// ErrUnsupported is what a launcher that cannot open a conversation here
// returns, from Ready or from Launch: a multiplexer without ai-launch, or a
// devtools server older than ai.launch. Choose then takes the next one.
var ErrUnsupported = errors.New("spawn: the launcher cannot open a conversation here")

// Launcher opens a spawned conversation, whose spec the caller has
// written, so that a host runs it. d is the state directory the spawner
// keeps the conversation and its spec in: a launcher whose host would
// look in another one (a devtools server whose panes run with another
// DEVTOOLS_AI_STATE) cannot launch it, as that host would never find
// what it is to run.
type Launcher interface {
	// Name names the launcher for logs and results.
	Name() string
	// Ready says whether Launch can open a conversation of d now, asking
	// what it must but writing nothing and starting nothing: nil, or why
	// not (ErrUnsupported when the launcher cannot launch at all here, or
	// not for d). ctx bounds it.
	Ready(ctx context.Context, d store.Dir) error
	// Launch starts a host of the conversation id of d in dir, placed
	// where says, and returns its pane, "" when it has none. It returns
	// once the host's process or pane exists, not once the host is ready.
	Launch(ctx context.Context, d store.Dir, dir, id string, where Placement) (pane string, err error)
}

// Choose returns the first of launchers whose Ready succeeds for a
// conversation of d, trying them in order, and headless when none does:
// the headless launcher is always tried last, so a spawn falls back to
// it, before anything is written, whenever no multiplexer can launch.
// When headless is not ready either, the error names why each launcher was
// not.
func Choose(ctx context.Context, d store.Dir, launchers []Launcher, headless Launcher) (Launcher, error) {
	var errs []error
	for _, l := range append(append([]Launcher(nil), launchers...), headless) {
		if l == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		err := l.Ready(ctx, d)
		if err == nil {
			return l, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", l.Name(), err))
	}
	return nil, fmt.Errorf("spawn: no launcher can open the conversation: %w", errors.Join(errs...))
}

// Started is where a spawned conversation runs, once its host has said
// hello: the launcher that opened it, its pane ("" when headless), and the
// welcome of its host, whose SpawnTurn is the ref of the turn of the
// spec's prompt.
type Started struct {
	Launcher string
	Pane     string
	Welcome  wire.Welcome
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
	ID       string
	Launcher string
	Err      error
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("%v; but %s took its spec before that, so it may be working on its prompt: "+
		"look at it with conversation_status before spawning the task again", e.Err, e.ID)
}

func (e *UncertainError) Unwrap() []error { return []error{ErrUncertain, e.Err} }

// Start spawns the conversation spec describes, in the order of section 2
// of the plan: it chooses the launcher first (Choose, the headless one
// last), so that a launcher that cannot launch costs nothing; then it
// takes a place of the quota and writes the spec (Reserve, refused with
// the errors of the limits); then it launches, falling back to headless
// when the chosen launcher turns out unable to (ErrUnsupported, a server
// replaced in between); then it waits for the host's hello (WaitReady)
// until ReadyWait after the spec was written. The spec is placed where
// spec.Placement says, a tab when it says nothing, in spec.Cwd.
//
// The spec carries that moment as its ReadyBy, so that the host and the
// spawner give up together: a host that has not sent the prompt by then
// stops without sending it. A launch that fails, and a host that does not
// say hello in time, give the place back by taking the spec back
// (Withdraw). When the host had taken it already, its record holds the
// place while it runs, and the error is *UncertainError: the host may
// have sent the prompt in the moment before ReadyBy and run on. Every
// error names the launcher.
func Start(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, launchers []Launcher, headless Launcher) (Started, error) {
	return StartWithin(ctx, d, l, spec, launchers, headless, ReadyWait)
}

// StartWithin is Start with the wait for the child's hello bounded by
// ready instead of ReadyWait; a ready of zero or less is ReadyWait. The
// tests of the spawn tool shorten it. It sets spec.ReadyBy.
func StartWithin(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, launchers []Launcher, headless Launcher, ready time.Duration) (Started, error) {
	return start(ctx, d, l, spec, nil, launchers, headless, ready)
}

// StartHeld is StartWithin for a spawn that took its place of the quota
// before with h (HoldPlace): the final spec is written in the place of
// h's placeholder (Hold.replace) instead of reserving one, so that the
// spawn is not refused for the limits now. A spawn that fails before the
// launch gives the place back; after it, it fails as StartWithin does. h
// is StartHeld's from the call on, and its Release does nothing.
func StartHeld(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, h *Hold, launchers []Launcher, headless Launcher, ready time.Duration) (Started, error) {
	if h == nil {
		return Started{}, errors.New("spawn: no place held")
	}
	return start(ctx, d, l, spec, h, launchers, headless, ready)
}

// start is StartWithin, with the place of h when it is not nil.
func start(ctx context.Context, d store.Dir, l Limits, spec *store.SpawnSpec, h *Hold, launchers []Launcher, headless Launcher, ready time.Duration) (Started, error) {
	if h != nil {
		h.passed.Store(true)
	}
	// release gives back the place of h, for an error before the spec is
	// written.
	release := func(err error) (Started, error) {
		if h != nil {
			h.end()
			_, _ = Withdraw(d, h.id)
		}
		return Started{}, err
	}
	if ready <= 0 {
		ready = ReadyWait
	}
	if err := spec.Check(); err != nil {
		return release(err)
	}
	chosen, err := Choose(ctx, d, launchers, headless)
	if err != nil {
		return release(err)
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
		return Started{}, err
	}
	// fail gives the place back, or says that the host has it.
	fail := func(s Started, err error) (Started, error) {
		taken, werr := Withdraw(d, spec.ID)
		if taken || werr != nil {
			return s, &UncertainError{ID: spec.ID, Launcher: chosen.Name(), Err: errors.Join(err, werr)}
		}
		return s, err
	}
	where := Placement(spec.Placement)
	if where == "" {
		where = PlacementTab
	}
	pane, err := chosen.Launch(ctx, d, spec.Cwd, spec.ID, where)
	if errors.Is(err, ErrUnsupported) && chosen != headless && headless != nil {
		chosen = headless
		pane, err = chosen.Launch(ctx, d, spec.Cwd, spec.ID, where)
	}
	if err != nil {
		return fail(Started{}, fmt.Errorf("spawn: %s could not open %s: %w", chosen.Name(), spec.ID, err))
	}
	s := Started{Launcher: chosen.Name(), Pane: pane}
	w, err := WaitReady(ctx, d, spec.ID, time.Until(readyBy))
	if err != nil {
		return fail(s, fmt.Errorf("spawn: %s opened %s: %w", chosen.Name(), spec.ID, err))
	}
	s.Welcome = w
	return s, nil
}
