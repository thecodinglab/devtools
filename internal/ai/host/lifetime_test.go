package host

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/store"
	"devtools/internal/platform"
	"devtools/internal/testkit"
)

// helperHolder is a harness that starts a helper of its own (helperSleeper)
// which inherits its stdout and stderr and outlives it, writes the
// helper's pid to the file its argument names, and exits as soon as its
// stdin ends. The helper leaves the harness's process group, which proc
// kills when the harness exits, so it is a holder nothing but the host's
// closing of the pipes gets past.
const helperHolder = "ai-host-holder"

// helperSleeper sleeps until it is killed; it ignores SIGTERM, so a
// SIGTERM to the group of a holder slow to exit leaves it running too.
const helperSleeper = "ai-host-sleeper"

func runHolder(args []string) int {
	exe, err := os.Executable()
	if err != nil || len(args) != 1 {
		return 2
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		return 2
	}
	p, err := os.StartProcess(exe, []string{exe}, &os.ProcAttr{
		Env:   []string{testkit.HelperVar + "=" + helperSleeper, "GORACE=atexit_sleep_ms=0"},
		Files: []*os.File{null, os.Stdout, os.Stderr},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		return 2
	}
	if err := os.WriteFile(args[0], []byte(strconv.Itoa(p.Pid)), 0o600); err != nil {
		return 2
	}
	io.Copy(io.Discard, os.Stdin)
	return 0
}

func runSleeper([]string) int {
	signal.Ignore(syscall.SIGTERM)
	for {
		time.Sleep(time.Hour)
	}
}

// pipeDriver is a driver whose session is the process it starts, read as
// the real drivers read theirs: the events end when the harness's stdout
// has ended, and Close half-closes stdin, waits a little for that end,
// kills the harness and then waits for the end without a bound. With hold
// its Start waits, once the harness has started, until its context ends,
// as a handshake the harness never answers. With release set instead it
// waits until release is closed, as a handshake the harness answers late.
type pipeDriver struct {
	argv, env []string
	hold      bool
	release   chan struct{}
	started   chan harness.Pipe // gets the process as soon as it runs
}

func newPipeDriver(argv []string, hold bool) *pipeDriver {
	return &pipeDriver{argv: argv, hold: hold, started: make(chan harness.Pipe, 1)}
}

// options returns the options of a host whose claude is d, with extra in
// the harness's environment.
func (d *pipeDriver) options(t *testing.T, extra ...string) Options {
	o := options(t, newFakes())
	o.ID = store.NewID()
	o.Drivers = map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func(env []string) harness.Driver {
			d.env = append(slices.Clone(env), extra...)
			return d
		},
	}
	return o
}

func (d *pipeDriver) Name() harness.Name { return harness.Claude }

func (d *pipeDriver) Probe(context.Context, harness.Spawner) (harness.Info, error) {
	return harness.Info{}, nil
}

func (d *pipeDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	p, err := sp.Start(ctx, d.argv, d.env, o.Cwd)
	if err != nil {
		return nil, err
	}
	d.started <- p
	if d.hold {
		<-ctx.Done()
		p.Close()
		return nil, ctx.Err()
	}
	if d.release != nil {
		select {
		case <-d.release:
		case <-ctx.Done():
			p.Close()
			return nil, ctx.Err()
		}
	}
	s := &pipeSession{Fake: harness.NewFake(harness.SessionInfo{Harness: harness.Claude, Pid: p.Pid()}), pipe: p, read: make(chan struct{})}
	go func() {
		io.Copy(io.Discard, p)
		s.Fake.End()
		close(s.read)
	}()
	return s, nil
}

type pipeSession struct {
	*harness.Fake
	pipe harness.Pipe
	read chan struct{} // closed when stdout has ended
}

func (s *pipeSession) Close() error {
	s.pipe.CloseWrite()
	select {
	case <-s.read:
	case <-time.After(100 * time.Millisecond):
		s.pipe.Kill()
		<-s.read
	}
	return nil
}

// takeLock reports whether the lock of the conversation id is free.
func takeLock(t *testing.T, d store.Dir, id string) bool {
	t.Helper()
	l, err := d.LockWait(id, 0)
	if err != nil {
		return false
	}
	l.Release()
	return true
}

func TestAHangupWhileTheHarnessStartsStopsTheHostAndTheRunFileNamesTheHarnessMeanwhile(t *testing.T) {
	argv, env := testkit.HelperCommand(helperHarness) // ignores the end of its stdin
	d := newPipeDriver(argv, true)
	o := d.options(t, env...)
	sigs := make(chan os.Signal, 4)
	o.Signals, o.InPane = sigs, true
	errc := make(chan error, 1)
	go func() {
		h, err := Start(context.Background(), o)
		if err == nil {
			stop(t, h)
		}
		errc <- err
	}()
	var p *proc.Process
	select {
	case pipe := <-d.started:
		p = pipe.(*proc.Process)
	case <-time.After(10 * time.Second):
		t.Fatal("the harness did not start")
	}
	t.Cleanup(func() {
		p.Kill()
		p.Wait()
	})

	// While the driver waits for its handshake, the run file names the
	// harness: a host killed now leaves a harness the next one can end.
	start, err := platform.StartTime(p.Pid())
	if err != nil {
		t.Fatal(err)
	}
	rf, err := store.ReadRunFile(o.Dir.RunPath(os.Getpid()))
	if err != nil || rf.HarnessPid != p.Pid() || rf.HarnessStart != start || !slices.Equal(rf.HarnessArgv, argv) {
		t.Fatalf("during the handshake the run file says %+v (%v), the harness is %d started at %d", rf, err, p.Pid(), start)
	}

	// The pane closes: Start ends at once, well before the SIGKILL of
	// Pane.Close 500 ms later, with the harness killed and the lock free.
	begin := time.Now()
	sigs <- syscall.SIGHUP
	select {
	case err := <-errc:
		if !errors.Is(err, ErrStopped) {
			t.Fatalf("Start returned %v, want ErrStopped", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start went on waiting for the handshake after a hangup")
	}
	select {
	case <-p.Exited():
	case <-time.After(2 * time.Second):
		t.Fatal("the harness outlived the start that a hangup cut")
	}
	if took := time.Since(begin); took > 500*time.Millisecond {
		t.Fatalf("the host took %v to stop its start", took)
	}
	if !takeLock(t, o.Dir, o.ID) {
		t.Fatal("the lock is still held")
	}
	if _, err := os.Stat(o.Dir.RunPath(os.Getpid())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the run file is still there")
	}
}

func TestAnOutputPipeHeldPastTheHarnessDoesNotHoldTheLock(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "sleeper")
	argv, env := testkit.HelperCommand(helperHolder, pidFile)
	d := newPipeDriver(argv, false)
	o := d.options(t, append(env, "GORACE=atexit_sleep_ms=0")...)
	h := start(t, o)
	var sleeper int
	waitFor(t, "the helper of the harness", func() bool {
		b, err := os.ReadFile(pidFile)
		sleeper, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && sleeper > 0
	})
	t.Cleanup(func() { syscall.Kill(sleeper, syscall.SIGKILL) })

	// The harness exits on the end of its stdin, and its helper, in a
	// group of its own, keeps the stdout and stderr pipes open.
	h.Stop()
	select {
	case <-h.Done():
	case <-time.After(4*eventsGrace + time.Second):
		t.Fatal("the host did not stop while a helper of its harness held the pipes")
	}
	if syscall.Kill(sleeper, 0) != nil {
		t.Fatal("the helper is gone; the test shows nothing")
	}
	if !takeLock(t, o.Dir, o.ID) {
		t.Fatal("the lock is still held")
	}
}

func TestALeftoverWhosePidBelongsToAnotherProcessNowIsLeftAlone(t *testing.T) {
	for _, c := range []struct {
		name  string
		shift int64 // added to the leftover's start time in the run file
		ended bool
	}{
		{"the same process", 0, true},
		{"a process that got the pid later", 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The process has the recorded pid and the recorded argv, as
			// every `codex app-server` has the argv of every other.
			leftover := startLeftover(t)
			born, err := platform.StartTime(leftover.Pid())
			if err != nil {
				t.Fatal(err)
			}
			o := options(t, newFakes())
			o.ID = store.NewID()
			if err := o.Dir.Make(); err != nil {
				t.Fatal(err)
			}
			if err := o.Dir.WriteRunFile(deadPid, store.RunFile{
				ID: o.ID, Key: store.Key(o.ID), Gen: 1,
				HarnessPid: leftover.Pid(), HarnessStart: born + c.shift, HarnessArgv: leftover.Argv(),
			}); err != nil {
				t.Fatal(err)
			}
			start(t, o)
			select {
			case <-leftover.Exited():
				if !c.ended {
					t.Fatal("a process that only shares the pid and the argv was ended")
				}
			case <-time.After(time.Second):
				if c.ended {
					t.Fatal("the leftover harness is still running")
				}
			}
			if _, err := os.Stat(o.Dir.RunPath(deadPid)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the stale run file is still there")
			}
		})
	}
}
