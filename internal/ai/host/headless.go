package host

import (
	"context"
	"fmt"
	"time"
)

// Going headless (section 2 of docs/ai-plan.md, "Host and views").
//
// Outside a devtools pane the terminal of a conversation can go away under
// it: the window closed, the ssh link dropped. The kernel then sends the
// session SIGHUP, and from then on a write to the terminal returns EIO and a
// read returns EOF, at once. The harness runs in a session of its own and
// is not reached by the hangup. The host goes on without the terminal:
//
//  1. it tells the local view to let go of the terminal (Options.OnHeadless)
//     and waits for that at most headlessWait. The view draws on the
//     process's standard output, so it must have stopped writing before
//     descriptor 1 points at the log, or the log fills with its escapes;
//  2. it opens the conversation's log, <state>/ai/log/<id>.log, mode 0600,
//     for appending, as a file that may be foreign: never blocking on a
//     fifo, never through a symlink, a regular file of this user or
//     /dev/null in its place (openLog). Then it moves /dev/null onto descriptor 0 and the log onto
//     1 and 2 with dup2 (Options.MoveStdio, headless_unix.go). Anything of
//     the process that still writes to its standard output or error, the
//     Go runtime's last words included, lands in the log rather than on a
//     terminal that answers EIO;
//  3. its own lines go to the log from then on, each with its time, and
//     no longer to Options.Log;
//  4. it marks itself headless on the owner goroutine, which starts the
//     idle exit (idle.go).
//
// The harness, the endpoint, the record and the keep-awake lock run on
// unchanged; a view attaches again over the endpoint. The host stays in
// its session, which has lost its terminal: no setsid is needed (verified
// in P0), and a later SIGHUP, which the session may get again, does
// nothing. SIGTERM still stops the host. A host that stops while it waits
// for its view moves nothing: the stop sequence closes the log before
// Done, and a detach after that is given up (detach, closeLog).
//
// A hangup outside a pane while Start runs is kept for its end: a start
// that succeeds goes headless before it returns, without a view to tell,
// and the caller finds Headless closed (signals.go).

// headlessWait bounds the wait for the local view to let go of the
// terminal before the descriptors move.
const headlessWait = 500 * time.Millisecond

// DefaultIdleExit is how long a headless host goes on with nothing to do:
// no turn running, no request waiting, nothing attached.
const DefaultIdleExit = 30 * time.Minute

// Headless returns a channel that is closed once the host begins to go
// headless: after a hangup outside a pane, after GoHeadless, or at once
// for a host started with Options.Headless. It is never closed for a host
// that stops without going headless.
func (h *Host) Headless() <-chan struct{} { return h.headlessC }

// GoHeadless makes the host go on without its terminal, as a hangup
// outside a pane does: a view that found its terminal gone (EIO, EOF) calls
// it, since its read or write may come before the hangup's signal. It
// returns once the descriptors have moved, or once it has given that up
// because the host stopped meanwhile. It does nothing after the first
// call or hangup, for a host headless from the start, or once the host is
// stopping.
func (h *Host) GoHeadless() {
	h.goHeadless(true, "lost its terminal and goes on headless")
}

// goHeadless is GoHeadless; tell says whether a view may run that must
// let go of the terminal first (Options.OnHeadless). A hangup during
// Start goes headless without it: no view runs before Start returns.
// what is the first line the host logs to its log.
func (h *Host) goHeadless(tell bool, what string) {
	if h.isStopping() || !h.headlessOnce.CompareAndSwap(false, true) {
		return
	}
	close(h.headlessC)
	if fn := h.o.OnHeadless; fn != nil && tell {
		ctx, cancel := context.WithTimeout(context.Background(), headlessWait)
		released := make(chan struct{})
		go func() {
			defer close(released)
			fn(ctx)
		}()
		select {
		case <-released:
		case <-ctx.Done():
			h.logf("the view of %s did not let go of the terminal within %v", h.id, headlessWait)
		}
		cancel()
	}
	if !h.detach(what) {
		return // the host has stopped meanwhile
	}
	h.do(context.Background(), func() {
		h.headless = true
		h.checkIdle()
	})
}

// detach moves the descriptors 0, 1 and 2 of the process, /dev/null onto
// 0 and the conversation's log onto 1 and 2, and sends the host's lines to
// the log from then on; what names why, in the log's first line of this
// host. A log that cannot be opened is logged where the lines went so far,
// and /dev/null takes 1 and 2 too: the host goes on either way.
//
// detach and closeLog exclude each other (logMu): a detach that comes
// after the end of the host, which a view's wait during GoHeadless can
// make it do, moves nothing and opens no log, and reports false. So the
// descriptors of the process never move once the host has reported that
// it stopped, and every log it opened is closed before Done.
func (h *Host) detach(what string) bool {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	if h.logShut {
		return false
	}
	path := h.dir.LogPath(h.id)
	f, err := openLog(h)
	if err != nil {
		h.logf("no log for %s: %v", h.id, err)
		f = nil
	}
	move := h.o.MoveStdio
	if move == nil {
		move = moveStdio
	}
	if err := move(f); err != nil {
		h.logf("moving the standard descriptors of %s: %v", h.id, err)
	}
	if f != nil {
		h.logOut.Store(f)
		h.logf("%s %s, logging to %s (pid %d)", h.id, what, path, h.pid)
	}
	return true
}

// closeLog closes the log file of a headless host, and makes every later
// detach do nothing; the stop sequence calls it before Done, and so does
// a failed Start. A line logged after it is lost: the host has ended.
func (h *Host) closeLog() {
	h.logMu.Lock()
	h.logShut = true
	f := h.logOut.Load()
	h.logMu.Unlock()
	if f != nil {
		f.Close()
	}
}

// log is the host's logf: a line to Options.Log while the host has its
// terminal, and to the log file, stamped with the time, once it is
// headless. A write to the log that fails is dropped: there is nowhere
// else left to say so. Each line is one write, so lines logged at once
// from several goroutines do not interleave.
func (h *Host) log(format string, args ...any) {
	if f := h.logOut.Load(); f != nil {
		line := time.Now().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...) + "\n"
		f.WriteString(line)
		return
	}
	if h.o.Log != nil {
		h.o.Log(format, args...)
	}
}
