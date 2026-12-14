package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
)

func TestTheSignalsOfAViewReachTheHostToo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sig    os.Signal
		inPane bool
		stops  bool
	}{
		{"a SIGTERM", syscall.SIGTERM, false, true},
		{"a hangup inside a pane", syscall.SIGHUP, true, true},
		{"a hangup outside a pane", syscall.SIGHUP, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := make(chan os.Signal, 4)
			done := make(chan struct{})
			defer close(done)
			stopped := make(chan struct{}, 4)
			// the signal comes before anything watches it
			in <- tc.sig
			out := aiRelaySignals(in, tc.inPane, func() { stopped <- struct{}{} }, done)
			select {
			case s := <-out:
				if s != tc.sig {
					t.Fatalf("the host got %v, want %v", s, tc.sig)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the host did not get the signal")
			}
			select {
			case <-stopped:
				if !tc.stops {
					t.Fatal("a hangup outside a pane ended the view")
				}
			case <-time.After(100 * time.Millisecond):
				if tc.stops {
					t.Fatal("the view did not end")
				}
			}
		})
	}
}

// A SIGTERM that came while the command set things up, before the host
// started, stops the host: it waits for the host in Options.Signals, and
// the start does not go on to wait through its harness's handshake.
func TestASIGTERMBeforeTheHostStartsStopsIt(t *testing.T) {
	w := newAIWorld(t)
	aitest.Link(t, w.bin)
	in := make(chan os.Signal, 4)
	done := make(chan struct{})
	defer close(done)
	in <- syscall.SIGTERM
	ended := make(chan struct{}, 4)
	sigs := aiRelaySignals(in, false, func() { ended <- struct{}{} }, done)
	log := filepath.Join(w.base, "fake.log")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := host.Start(ctx, host.Options{
		Dir: w.state, Harness: harness.Claude, Cwd: w.main, Machine: "test",
		Env:     append(os.Environ(), aitest.TranscriptVar(harness.Claude)+"="+aiFakeClaudeIdle(t, w.base), aitest.LogVar+"="+log),
		Signals: sigs, Log: t.Logf,
	})
	switch {
	case errors.Is(err, host.ErrStopped):
		// the signal cut the start short
	case err != nil:
		t.Fatalf("Start returned %v, want ErrStopped", err)
	default:
		// the start won the race: the signal waited for watchSignals
		select {
		case <-h.Done():
		case <-time.After(10 * time.Second):
			h.Stop()
			<-h.Done()
			t.Fatal("the host did not stop on the SIGTERM that came before it started")
		}
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the view was not ended")
	}
}
