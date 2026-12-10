package host

import (
	"os"
	"sync"
	"syscall"
)

// watchSignals runs the stop sequence on SIGHUP and SIGTERM until the host
// has stopped.
//
//   - SIGHUP inside a devtools pane: the pane is closing. The host stops
//     its harness and exits. When the host leads the pane, Pane.Close sends
//     SIGTERM after 250 ms and SIGKILL after 500 ms, which the stop
//     sequence's two waits of 200 ms fit; under a shell only the SIGHUP
//     arrives, and the host stops by itself.
//   - SIGHUP outside devtools: the terminal is gone. The host goes
//     headless and keeps the conversation running (headless.go; section
//     2 of the plan, "Host and views"), on a goroutine of its own, so
//     that a SIGTERM meanwhile is still taken. A second SIGHUP, and one
//     to a host headless from the start, does nothing.
//   - SIGTERM: the host stops, headless or not. A SIGTERM that arrives
//     while it is stopping (Pane.Close escalating) keeps the sequence
//     running: Stop runs it once, and proc.Stop never starts over.
//
// The signals were registered by Start before the harness started, and
// until Start returns watchStart takes them instead: a SIGTERM, and a
// hangup inside a pane, cut the start short, since the pane is closing
// and a host that waited for its harness would be killed with it running.
// A hangup outside a pane is kept: the terminal is gone, but the
// conversation goes on as after a hangup once started, so a start that
// succeeds goes headless before Start returns. A host headless from the
// start ignores a hangup then too.
func (h *Host) watchSignals(sigs <-chan os.Signal) {
	for {
		select {
		case sig, ok := <-sigs:
			if !ok {
				return
			}
			h.onSignal(sig)
		case <-h.done:
			return
		}
	}
}

// onSignal acts on one signal.
func (h *Host) onSignal(sig os.Signal) {
	switch sig {
	case syscall.SIGHUP:
		if h.o.InPane {
			h.Stop()
			return
		}
		go h.GoHeadless()
	case syscall.SIGTERM:
		h.Stop()
	}
}

// startWatch is the watch of the signals while Start runs.
type startWatch struct {
	quit chan struct{}
	once sync.Once
	done chan struct{}
	// Written by the watch before done is closed, read after end.
	sig    os.Signal // the signal that cut the start, nil when none did
	hungUp bool      // a hangup outside a pane came: a start that succeeds goes headless
}

// watchStart takes the signals that come while Start runs. A SIGTERM, and
// a SIGHUP inside a pane, cancel h.ctx, the harness's lifetime, and end
// the watch. A start can take long: the wait for the lock, the end of a
// leftover, and the driver's handshake, which a harness can take seconds
// over. A pane closing meanwhile sends SIGHUP, then SIGTERM after 250 ms
// and SIGKILL after 500 ms (internal/pane); a host that waited for the
// handshake before it looked at the signals would be killed with its
// harness, which runs in a session of its own, still running. Cancelling
// h.ctx kills the harness's group at once (proc.Start), ends the
// handshake, and Start returns ErrStopped and releases the lock.
//
// A SIGHUP outside a pane is the terminal going away, which does not stop
// a conversation: the watch notes it (hungUp) and goes on watching, so
// that a SIGTERM after it still cuts the start short. A host headless
// from the start (Options.Headless) has no terminal to lose and ignores
// it. inPane and headless are read here, before the watch runs, since
// Start may still change h.o.
func (h *Host) watchStart(sigs <-chan os.Signal) *startWatch {
	w := &startWatch{quit: make(chan struct{}), done: make(chan struct{})}
	inPane, headless := h.o.InPane, h.o.Headless
	go func() {
		defer close(w.done)
		for {
			select {
			case sig, ok := <-sigs:
				if !ok {
					return
				}
				if sig == syscall.SIGHUP && !inPane {
					w.hungUp = w.hungUp || !headless
					continue
				}
				w.sig = sig
				h.cancel()
				return
			case <-w.quit:
				return
			}
		}
	}()
	return w
}

// end ends the watch and returns the signal that cut the start, nil when
// none did; hungUp may be read after it. It may be called any number of
// times.
func (w *startWatch) end() os.Signal {
	w.once.Do(func() { close(w.quit) })
	<-w.done
	return w.sig
}
