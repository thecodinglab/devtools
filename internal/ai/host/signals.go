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
//   - SIGHUP outside devtools: the terminal is gone. From P3 on the host
//     goes headless there and keeps the conversation running (section 2,
//     "Host and views"); in P1 it stops as it does in a pane.
//   - SIGTERM: the host stops. A SIGTERM that arrives while it is stopping
//     (Pane.Close escalating) keeps the sequence running: Stop runs it
//     once, and proc.Stop never starts over.
//
// The signals were registered by Start before the harness started, and
// until Start returns watchStart takes them instead.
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
		if !h.o.InPane {
			// P3: go headless here instead (dup2 the log over fds 0 to 2
			// and keep running); until then a hangup ends the host.
			h.logf("hangup outside a pane: stopping (going headless is P3)")
		}
		h.Stop()
	case syscall.SIGTERM:
		h.Stop()
	}
}

// startWatch is the watch of the signals while Start runs.
type startWatch struct {
	quit chan struct{}
	once sync.Once
	done chan struct{}
	sig  os.Signal // the signal taken, written before done is closed
}

// watchStart takes a SIGHUP or a SIGTERM that comes while Start runs and
// cancels h.ctx, the harness's lifetime. A start can take long: the wait
// for the lock, the end of a leftover, and the driver's handshake, which
// a harness can take seconds over. A pane closing meanwhile sends SIGHUP,
// then SIGTERM after 250 ms and SIGKILL after 500 ms (internal/pane); a
// host that waited for the handshake before it looked at the signals
// would be killed with its harness, which runs in a session of its own,
// still running. Cancelling h.ctx kills the harness's group at once
// (proc.Start), ends the handshake, and Start returns ErrStopped and
// releases the lock.
func (h *Host) watchStart(sigs <-chan os.Signal) *startWatch {
	w := &startWatch{quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		select {
		case sig, ok := <-sigs:
			if ok {
				w.sig = sig
				h.cancel()
			}
		case <-w.quit:
		}
	}()
	return w
}

// end ends the watch and returns the signal it took, nil when none came.
// It may be called any number of times.
func (w *startWatch) end() os.Signal {
	w.once.Do(func() { close(w.quit) })
	<-w.done
	return w.sig
}
