package host

import (
	"errors"
	"sync"
	"time"

	"devtools/internal/platform"
)

// The keep-awake lock of a host (section 2 of docs/ai-plan.md, "What
// works where"). Inside a pane the server holds the machine's sleep while
// the pane's agent works, and the view reports the conversation's status
// to it; outside one nothing would, so the host holds a lock of its own
// while its conversation is working, and releases it when the
// conversation is idle, blocked on a request or ended, as the server does
// for its agents. The work the status does not show (below) the server
// never sees, so for that the host holds its lock inside a pane too. The lock is platform.InhibitSleep: a helper
// (caffeinate -i, systemd-inhibit) that holds it while its standard input,
// a pipe from the host, stays open. It survives the terminal's hangup, so
// a headless host keeps it, and it ends within milliseconds of the host's
// death however the host dies (verified in P0).
//
// The lock is taken and released on a goroutine of its own, since both
// start or wait for a program and the owner goroutine, which reports the
// status, must never block. The lock is wanted while the status is
// working (outside a pane only), and while work runs that the status does
// not show: a hidden turn (a switch's summary) or a background agent past
// its turn (keepAwake in host.go).
//
// A helper can start and still not hold the lock: systemd-inhibit exits at
// once when logind is not there or refuses it, and the helper can be
// killed later. The loop watches the hold's Done, and a hold that ended
// without a release is a failure as a failed start is. The first failure
// of either kind is logged, once for the host's life; the host goes on
// without the lock, and while the lock is still wanted it tries again
// after awakeRetryMin, then after twice as long each time it fails again,
// up to awakeRetryMax, so that a logind that comes back while a long turn
// runs is asked again, and a helper that keeps failing is not started
// more than about once a minute. A hold released because the
// conversation stopped working starts the delays over; a new working
// status tries again at once, as it did before any failure.
// DEVTOOLS_INHIBIT_SLEEP=0 turns it off, as it does the server's.

// The bounds of the delay before a failed keep-awake lock is tried again
// while it is still wanted. Variables, so that tests can shorten them;
// newAwake reads them once, on the goroutine of Start.
var (
	awakeRetryMin = time.Second
	awakeRetryMax = time.Minute
)

// EnvInhibit names the variable whose value 0 turns the keep-awake lock
// off; the server reads the same one.
const EnvInhibit = "DEVTOOLS_INHIBIT_SLEEP"

// The holder and the reason of the lock, as the system lists them.
const (
	awakeWho = "devtools ai"
	awakeWhy = "a conversation is working"
)

// SleepHold is one hold on the machine's sleep (*platform.Inhibition).
type SleepHold interface {
	// Release ends the hold and returns once it has ended. Idempotent.
	Release()
	// Done is closed when the hold has ended, by Release or on its own.
	Done() <-chan struct{}
	// Err says why the hold ended; nil while it holds.
	Err() error
}

// inhibitSleep is the default Options.Inhibit.
func inhibitSleep(who, why string) (SleepHold, error) {
	in, err := platform.InhibitSleep(who, why)
	if err != nil {
		return nil, err
	}
	return in, nil
}

// awake takes the lock while it is wanted. Its methods may be called on a
// nil *awake, which holds nothing: a host inside a pane, or with the lock
// turned off.
type awake struct {
	take func(who, why string) (SleepHold, error)
	logf func(format string, args ...any)
	kick chan struct{} // a buffer of one: the loop looks at want and closed again
	done chan struct{} // closed when the loop has ended, the lock released

	retryMin, retryMax time.Duration // awakeRetryMin and awakeRetryMax as newAwake found them

	mu     sync.Mutex
	want   bool
	closed bool
}

// newAwake starts the loop of a keep-awake lock taken with take (nil is
// platform.InhibitSleep), wanted by nothing yet.
func newAwake(take func(who, why string) (SleepHold, error), logf func(string, ...any)) *awake {
	if take == nil {
		take = inhibitSleep
	}
	a := &awake{take: take, logf: logf, kick: make(chan struct{}, 1), done: make(chan struct{}),
		retryMin: awakeRetryMin, retryMax: awakeRetryMax}
	go a.run()
	return a
}

// set says whether the conversation is working; the lock follows. It
// never blocks.
func (a *awake) set(want bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.want = want
	a.mu.Unlock()
	a.poke()
}

func (a *awake) poke() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// close releases the lock and ends the loop, and returns once both are
// done. Idempotent.
func (a *awake) close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	a.poke()
	<-a.done
}

// run takes and releases the lock as want says, until close. Each kick
// makes it look at want and closed as they are then, so the last state
// set is always the one it ends in, however many sets came meanwhile.
// Besides the kicks it waits for the end of the hold it has (ended) and
// for the retry after a failure (retry): see the comment at the top of
// the file.
func (a *awake) run() {
	defer close(a.done)
	var hold SleepHold
	var ended <-chan struct{} // hold's Done; nil while there is no hold
	var retry <-chan time.Time
	var timer *time.Timer
	wait := a.retryMin
	logged, wanted := false, false
	failed := func(err error) {
		if !logged {
			a.logf("no keep-awake lock while the conversation works: %v", err)
			logged = true
		}
		timer = time.NewTimer(wait)
		retry = timer.C
		wait = min(2*wait, a.retryMax)
	}
	noRetry := func() {
		if timer != nil {
			timer.Stop()
		}
		timer, retry = nil, nil
	}
	for {
		again := false
		select {
		case _, ok := <-a.kick:
			if !ok {
				return
			}
		case <-ended:
			// The helper ended without a release: it never held the lock,
			// or it was ended. Its Release only closes what is left.
			err := hold.Err()
			if err == nil {
				err = errors.New("the keep-awake helper ended")
			}
			hold.Release()
			hold, ended = nil, nil
			failed(err)
			continue
		case <-retry:
			timer, retry = nil, nil
			again = true
		}
		a.mu.Lock()
		want, closed := a.want, a.closed
		a.mu.Unlock()
		switch {
		case closed || !want:
			if hold != nil {
				hold.Release()
				hold, ended = nil, nil
				wait = a.retryMin
			}
			noRetry()
			if closed {
				return
			}
		case hold == nil && (again || !wanted || retry == nil):
			// Wanted and not held: at the start of the work, when the
			// retry is due, or when no retry is armed.
			noRetry()
			h, err := a.take(awakeWho, awakeWhy)
			if err != nil {
				failed(err)
				break
			}
			hold, ended = h, h.Done()
		}
		wanted = want
	}
}
