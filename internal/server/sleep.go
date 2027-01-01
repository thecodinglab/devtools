package server

import (
	"log/slog"
	"sync"
	"time"
)

// Sleep inhibition. While an agent of a pane of this server is working, the
// machine does not go to sleep on its own (Options.InhibitSleep): a long
// run of Claude Code or Codex is not cut off by the suspend of an idle
// desktop. The screen still locks and the display still turns off. The
// agents of other machines are their servers' own; this server holds the
// sleep of its machine only.
//
// After a push told the user something (notice.go) the machine stays awake
// for proto.PushAwakeMinutes too, so that they find it when they answer,
// also when the conversation is one outside devtools.

// keepAwake brings the hold up to date: wanted while an agent of a pane
// works and until the time a push asked for. On the loop, or before it runs.
func (c *core) keepAwake() {
	left := time.Until(c.notices.awake)
	c.s.sleep.set(c.model.Working() || left > 0)
	if left > 0 && !c.notices.awakeArmed {
		c.notices.awakeArmed = true
		c.after(left, func(c *core) {
			c.notices.awakeArmed = false
			c.keepAwake()
		})
	}
}

// SleepHold is one hold on the machine's sleep (*platform.Inhibition).
type SleepHold interface {
	// Release ends the hold and returns once it ended. Idempotent.
	Release()
	// Done is closed when the hold ended, by Release or on its own.
	Done() <-chan struct{}
	// Err is why it ended.
	Err() error
}

// Who and why of the hold, as the system lists them.
const (
	sleepWho = "devtools"
	sleepWhy = "a coding agent is working or waits for you"
)

// sleepRetry is how long after a failure the hold is tried again: a
// machine without logind would otherwise start a helper at every agent
// change, and a logind that was restarting is asked again even when no
// agent changes meanwhile.
var sleepRetry = time.Minute

// sleepGuard takes and releases the hold. want comes from the loop (an
// agent is working); paused from the live upgrade, which ends the hold
// before the exec (the helper is a child the new image would not reap)
// and takes it again after a rollback; the adopting image takes it from the
// agents it adopts. A hold is taken and released on goroutines of their
// own, since that starts or waits for a program and the loop blocks on
// nothing; pause and stop wait for both. Nothing is logged under mu: a
// log that blocks must not hold the loop's next set.
type sleepGuard struct {
	mu        sync.Mutex
	idle      *sync.Cond                               // signalled when a take or a release ends; on mu
	start     func(who, why string) (SleepHold, error) // nil: no hold is ever taken
	log       *slog.Logger
	want      bool
	paused    bool
	stopped   bool
	taking    bool      // a take runs
	releasing int       // releases that run
	hold      SleepHold // nil: none
	failedAt  time.Time // the last failure; zero: none
	retrying  bool      // a retry after the failure is armed
}

// set says whether an agent is working; the hold follows.
func (g *sleepGuard) set(want bool) {
	g.mu.Lock()
	g.want = want
	note := g.sync()
	g.mu.Unlock()
	note()
}

// pause ends the hold, after the take and the releases that run, and
// returns once every helper ended; resume takes it again when it is still
// wanted.
func (g *sleepGuard) pause() {
	g.mu.Lock()
	g.paused = true
	g.end()
}

func (g *sleepGuard) resume() {
	g.mu.Lock()
	g.paused = false
	note := g.sync()
	g.mu.Unlock()
	note()
}

// stop ends the hold for good, as pause does.
func (g *sleepGuard) stop() {
	g.mu.Lock()
	g.stopped = true
	g.end()
}

// end waits for a take that runs, ends the hold, and waits for every
// release; called with mu held, returns with it released.
func (g *sleepGuard) end() {
	for g.taking {
		g.cond().Wait()
	}
	h := g.hold
	g.hold = nil
	if h != nil {
		g.mu.Unlock()
		h.Release()
		g.mu.Lock()
	}
	for g.releasing > 0 {
		g.cond().Wait()
	}
	g.mu.Unlock()
}

func (g *sleepGuard) cond() *sync.Cond {
	if g.idle == nil {
		g.idle = sync.NewCond(&g.mu)
	}
	return g.idle
}

func nothing() {}

// sync starts a take when the hold is wanted and a release when it is not;
// under mu. It returns what to log once mu is released.
func (g *sleepGuard) sync() (note func()) {
	if g.start == nil || g.taking {
		return nothing // a take that ends syncs again
	}
	on := g.want && !g.paused && !g.stopped
	switch {
	case on && g.hold == nil:
		if wait := sleepRetry - time.Since(g.failedAt); !g.failedAt.IsZero() && wait > 0 {
			g.retryIn(wait)
			return nothing
		}
		g.taking = true
		go g.take()
	case !on && g.hold != nil:
		h := g.hold
		g.hold = nil
		g.releasing++
		go func() {
			h.Release()
			g.mu.Lock()
			g.releasing--
			g.cond().Broadcast()
			g.mu.Unlock()
		}()
		return func() { g.log.Info("sleep: no agent works; the machine may sleep") }
	}
	return nothing
}

// retryIn syncs again after d, once per failure; under mu.
func (g *sleepGuard) retryIn(d time.Duration) {
	if g.retrying {
		return
	}
	g.retrying = true
	time.AfterFunc(d, func() {
		g.mu.Lock()
		g.retrying = false
		note := g.sync()
		g.mu.Unlock()
		note()
	})
}

// failed notes a failure and arms the retry; under mu.
func (g *sleepGuard) failed() {
	g.failedAt = time.Now()
	if g.want && !g.paused && !g.stopped {
		g.retryIn(sleepRetry)
	}
}

// take starts the hold, then lets it follow what is wanted by now.
func (g *sleepGuard) take() {
	h, err := g.start(sleepWho, sleepWhy)
	g.mu.Lock()
	g.taking = false
	g.cond().Broadcast()
	if err != nil {
		g.failed()
		g.mu.Unlock()
		g.log.Warn("sleep: cannot keep the machine awake", "err", err.Error())
		return
	}
	g.failedAt = time.Time{}
	g.hold = h
	go g.watch(h)
	note := nothing
	if !g.paused && !g.stopped {
		note = g.sync() // released at once when no agent works any more
	}
	// paused or stopped: the end that waited for this take ends it
	g.mu.Unlock()
	g.log.Info("sleep: kept awake while an agent works")
	note()
}

// watch notices a hold that ended without a release: the helper could not
// take the lock, or was ended. Its Release then only closes what is left.
func (g *sleepGuard) watch(h SleepHold) {
	<-h.Done()
	g.mu.Lock()
	if g.hold != h {
		g.mu.Unlock()
		return // released
	}
	g.hold = nil
	g.failed()
	g.mu.Unlock()
	h.Release()
	msg := "the hold ended"
	if err := h.Err(); err != nil {
		msg = err.Error()
	}
	g.log.Warn("sleep: the machine is no longer kept awake", "err", msg)
}
