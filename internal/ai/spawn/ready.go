package spawn

import (
	"context"
	"errors"
	"fmt"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
)

// ReadyWait bounds how long a spawn waits for its child's hello (section 2
// of the plan, "Launchers"): the launcher has started the host's process, and
// the host takes its lock and spec, starts its harness, sends the
// prompt and then answers on its endpoint. SpecTTL, the life of a spec no
// host took, is well beyond it.
const ReadyWait = 10 * time.Second

// readyRetry is how long WaitReady waits to say hello again to a host that
// has its run file but does not answer yet: it is about to listen.
const readyRetry = 20 * time.Millisecond

// readyLook is how often WaitReady looks again while nothing says that a host
// runs.
const readyLook = time.Second

// ErrNotReady is what WaitReady returns when no host of the conversation
// said hello within its bound.
var ErrNotReady = errors.New("spawn: the spawned conversation did not answer")

// WaitReady waits, for at most bound and within ctx, until the host of the
// conversation id answers a hello as a view on its endpoint, and returns
// its welcome. The kernel says when a run file is written
// (platform.WatchDirs), and it looks for the endpoint through the run
// files (store.Dir.Live: a live host, a socket of this user named for the
// id), so it never connects to a socket another conversation or another
// user put there, and it takes a welcome only when it names id. A host that
// has no endpoint, its socket path being too long for the system, is never
// ready. The connection is closed before it returns.
func WaitReady(ctx context.Context, d store.Dir, id string, bound time.Duration) (wire.Welcome, error) {
	if !store.Valid(id) {
		return wire.Welcome{}, fmt.Errorf("%w: %q", store.ErrInvalidID, id)
	}
	wctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	dir := platform.WatchDirs(readyRetry, d.Run()) // before the first look
	defer dir.Close()
	var last error
	for {
		if socket, ok := d.Live(id); ok {
			w, err := hello(wctx, socket)
			switch {
			case err != nil:
				last = err
			case w.Conversation != id:
				last = fmt.Errorf("the endpoint answered for %q", w.Conversation)
			default:
				return w, nil
			}
		}
		// A look can also fail for a moment, and the kernel says nothing
		// when it would work again.
		wait := readyLook
		if _, runs := d.LiveRun(id); runs {
			wait = readyRetry
		}
		retry := time.After(wait)
		select {
		case <-wctx.Done():
			if err := ctx.Err(); err != nil {
				return wire.Welcome{}, err
			}
			if last != nil {
				return wire.Welcome{}, fmt.Errorf("%w within %v: %s: %v", ErrNotReady, bound, id, last)
			}
			return wire.Welcome{}, fmt.Errorf("%w within %v: %s", ErrNotReady, bound, id)
		case <-dir.C:
		case <-retry:
		}
	}
}

// hello connects to socket, says hello as a view and closes the
// connection again, returning the welcome.
func hello(ctx context.Context, socket string) (wire.Welcome, error) {
	c, err := wire.Dial(ctx, socket)
	if err != nil {
		return wire.Welcome{}, err
	}
	defer c.Close()
	return c.Hello(ctx)
}
