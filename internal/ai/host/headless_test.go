package host

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/testkit"
)

// helperHeadless is a devtools ai outside a pane, without its view: it
// starts a host of a new conversation (its arguments: the state directory,
// the working directory, the conversation's id and the first message) on
// the claude of its PATH, with the real signals and the real move of the
// standard descriptors, sends the message, prints "sent <socket>" and
// waits for the host to end. What the host logs before it is headless
// goes to standard error. Only a process of its own may have its
// descriptors moved: the test runner's are the test's output.
const helperHeadless = "ai-host-headless"

func runHeadless(args []string) int {
	if len(args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: ai-host-headless <state> <cwd> <id> <message>")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := Start(ctx, Options{
		ID: args[2], Dir: store.At(args[0]), Harness: harness.Claude, Cwd: args[1], Machine: "test",
		MCPCommand: testMCPCommand,
		Log:        func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) },
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if _, err := h.Conversation().Send(ctx, harness.Input{Text: args[3]}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		h.Stop()
		<-h.Done()
		return 1
	}
	fmt.Printf("sent %s\n", h.Socket())
	<-h.Done()
	return 0
}

// pausedTurn writes the text turn of the claude recordings with a pause
// of d after its first streamed text, and returns its path: a turn that is
// still streaming when the test hangs up.
func pausedTurn(t *testing.T, d time.Duration) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	paused := false
	for _, l := range strings.Split(string(raw), "\n") {
		out = append(out, l)
		if !paused && strings.Contains(l, `"text_delta","text":"p"`) {
			out = append(out, fmt.Sprintf(`# {"pause":"%s"}`, d))
			paused = true
		}
	}
	if !paused {
		t.Fatal("the recording has no first streamed text to pause after")
	}
	path := filepath.Join(t.TempDir(), "text-turn.ndjson")
	if err := os.WriteFile(path, []byte(strings.Join(out, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAHangupOutsideAPaneGoesHeadlessAndTheTurnRunsToItsEnd(t *testing.T) {
	o, tr, _ := fakeHarness(t, harness.Claude, pausedTurn(t, 1500*time.Millisecond), "")
	id := store.NewID()
	argv, helper := testkit.HelperCommand(helperHeadless, o.Dir.Root(), o.Cwd, id, firstMessage(t, tr))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(append(o.Env, helper...), EnvInhibit+"=0")
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	stderr, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-exited
	})
	said := func() string {
		b, _ := os.ReadFile(stderrPath)
		return string(b)
	}

	out := bufio.NewReader(stdout)
	line := make(chan string, 1)
	go func() {
		l, _ := out.ReadString('\n')
		line <- l
	}()
	var socket string
	select {
	case l := <-line:
		var ok bool
		if socket, ok = strings.CutPrefix(strings.TrimSpace(l), "sent "); !ok || socket == "" {
			t.Fatalf("the helper said %q; its stderr:\n%s", l, said())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the helper did not send; its stderr:\n%s", said())
	}
	// The turn is running: the record says so before Send returns.
	if r, err := o.Dir.ReadRecord(id); err != nil || r.StatusLast != "working" {
		t.Fatalf("before the hangup the record is %+v (%v)", r, err)
	}

	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	// Its standard output moved to the log: the pipe has no writer left.
	eof := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(out)
		eof <- err
	}()
	select {
	case err := <-eof:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the helper's standard output still had a writer after the hangup")
	}

	// The fake goes on streaming after its pause, and the turn ends.
	waitFor(t, "the end of the turn", func() bool {
		r, err := o.Dir.ReadRecord(id)
		return err == nil && r.StatusLast == "idle" && r.Turns == 1
	})
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the host did not outlive its hangup: %v; its stderr:\n%s", err, said())
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("the socket went with the terminal: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := wire.Dial(ctx, socket)
	if err != nil {
		t.Fatal(err)
	}
	if w, err := cl.Hello(ctx); err != nil || w.Conversation != id {
		t.Fatalf("the headless host said hello as %+v (%v)", w, err)
	}
	cl.Close()

	log := o.Dir.LogPath(id)
	fi, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("the log has mode %v", fi.Mode().Perm())
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), id+" lost its terminal and goes on headless, logging to "+log) {
		t.Fatalf("the log holds:\n%s", b)
	}
	if strings.Contains(said(), "headless") {
		t.Fatalf("a line of the headless host went to the old standard error:\n%s", said())
	}

	// SIGTERM still stops it, and the socket goes.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		if waitErr != nil {
			t.Fatalf("the helper ended with %v; its stderr:\n%s", waitErr, said())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the headless host did not stop on SIGTERM")
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket is still there after the stop: %v", err)
	}
}

// headlessOptions are the options of a host under test that goes headless
// without moving the test runner's descriptors: the stand-in records the
// log it was given. idle is Options.IdleExit.
func headlessOptions(t *testing.T, f fakes, idle time.Duration) (Options, chan *os.File) {
	t.Helper()
	o := options(t, f)
	o.IdleExit = idle
	moved := make(chan *os.File, 4)
	o.MoveStdio = func(log *os.File) error {
		moved <- log
		return nil
	}
	return o, moved
}

// endsWithin waits for h to end and returns how long it took from since,
// failing the test after limit.
func endsWithin(t *testing.T, h *Host, since time.Time, limit time.Duration) time.Duration {
	t.Helper()
	select {
	case <-h.Done():
		return time.Since(since)
	case <-time.After(limit - time.Since(since)):
		t.Fatalf("the headless host did not end within %v", limit)
		return 0
	}
}

// staysAlive fails the test when h ends within d.
func staysAlive(t *testing.T, h *Host, d time.Duration, what string) {
	t.Helper()
	select {
	case <-h.Done():
		t.Fatalf("the host ended %s", what)
	case <-time.After(d):
	}
}

func TestTheViewGetsAtMostItsWaitToLetGoOfTheTerminal(t *testing.T) {
	f := newFakes()
	o, moved := headlessOptions(t, f, time.Hour)
	o.OnHeadless = func(ctx context.Context) { time.Sleep(time.Hour) } // a view that never lets go
	h := start(t, o)
	begin := time.Now()
	h.GoHeadless()
	if took := time.Since(begin); took < headlessWait-20*time.Millisecond || took > headlessWait+time.Second {
		t.Fatalf("going headless took %v, want about %v", took, headlessWait)
	}
	if len(moved) != 1 {
		t.Fatal("the descriptors were not moved after the wait")
	}
}

func TestAHostHeadlessFromTheStartMovesItsDescriptorsBeforeTheLockAndIgnoresAHangup(t *testing.T) {
	f := newFakes()
	o, moved := headlessOptions(t, f, time.Hour)
	o.Headless = true
	sigs := make(chan os.Signal, 4)
	o.Signals = sigs
	o.OnHeadless = func(context.Context) { t.Error("a host without a view told a view to let go") }
	h := start(t, o)
	select {
	case <-h.Headless():
	default:
		t.Fatal("a host started headless says it is not")
	}
	if len(moved) != 1 || <-moved == nil {
		t.Fatal("the descriptors were not moved onto the log once")
	}
	sigs <- syscall.SIGHUP
	staysAlive(t, h, 300*time.Millisecond, "on a hangup")
	if len(moved) != 0 {
		t.Fatal("a hangup moved the descriptors again")
	}
	sigs <- syscall.SIGTERM
	endsWithin(t, h, time.Now(), 5*time.Second)
}

func TestAFifoOrASymlinkInPlaceOfTheLogIsNotOpenedAndTheHostGoesOnWithoutIt(t *testing.T) {
	for _, kind := range []string{"fifo", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newFakes()
			o, moved := headlessOptions(t, f, time.Hour)
			o.ID, o.Headless = store.NewID(), true
			var logged []string
			var lmu sync.Mutex
			o.Log = func(format string, args ...any) {
				lmu.Lock()
				defer lmu.Unlock()
				logged = append(logged, fmt.Sprintf(format, args...))
			}
			if err := o.Dir.MakeLogs(); err != nil {
				t.Fatal(err)
			}
			path := o.Dir.LogPath(o.ID)
			target := filepath.Join(t.TempDir(), "elsewhere")
			switch kind {
			case "fifo":
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
				// An open that blocked on the fifo is let go when the
				// test ends, so that it does not outlive the test.
				t.Cleanup(func() {
					if r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
						time.Sleep(50 * time.Millisecond)
						r.Close()
					}
				})
			case "symlink":
				if err := os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}

			// The start does not block on the log: it goes on with
			// /dev/null in its place, and says so where it logged so far.
			started := make(chan *Host, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				h, err := Start(ctx, o)
				if err != nil {
					t.Error(err)
				}
				started <- h
			}()
			var h *Host
			select {
			case h = <-started:
			case <-time.After(5 * time.Second):
				t.Fatalf("the start of a headless host blocked on a %s in place of its log", kind)
			}
			if h == nil {
				return
			}
			t.Cleanup(func() { stop(t, h) })
			select {
			case log := <-moved:
				if log != nil {
					t.Fatalf("the descriptors were moved onto %s, a %s", log.Name(), kind)
				}
			default:
				t.Fatal("the descriptors were not moved")
			}
			lmu.Lock()
			said := strings.Join(logged, "\n")
			lmu.Unlock()
			if !strings.Contains(said, "no log for "+o.ID) {
				t.Fatalf("the host did not say that it has no log:\n%s", said)
			}
			if b, err := os.ReadFile(target); kind == "symlink" && (err != nil || len(b) != 0) {
				t.Fatalf("the file the symlink names holds %q (%v)", b, err)
			}
			staysAlive(t, h, 100*time.Millisecond, "without its log")
		})
	}
}

func TestAHostThatStopsWhileItsViewLetsGoMovesNoDescriptorsAfterItsEnd(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	var h *Host
	type move struct {
		log       *os.File
		afterDone bool
	}
	moved := make(chan move, 4)
	o.MoveStdio = func(log *os.File) error {
		select {
		case <-h.Done():
			moved <- move{log, true}
		default:
			moved <- move{log, false}
		}
		return nil
	}
	stopped := make(chan struct{})
	o.OnHeadless = func(context.Context) { <-stopped } // a view that lets go only after the host has ended
	h = start(t, o)

	// The terminal goes, and while the host waits for its view, it is
	// stopped (a SIGTERM, or its harness ending).
	went := make(chan struct{})
	go func() {
		defer close(went)
		h.GoHeadless()
	}()
	<-h.Headless()
	h.Stop()
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop")
	}
	close(stopped)
	select {
	case <-went:
	case <-time.After(5 * time.Second):
		t.Fatal("GoHeadless did not return after the host stopped")
	}
	select {
	case m := <-moved:
		// The stop took longer than the view's wait: the descriptors
		// moved before the end, and the end closed the log.
		if m.afterDone {
			t.Fatal("the descriptors were moved after the host had stopped")
		}
		if m.log != nil {
			if _, err := m.log.WriteString("x"); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("the log is still open after the host stopped: %v", err)
			}
		}
	default:
		if _, err := os.Lstat(o.Dir.LogPath(h.ID())); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a log was opened for a host that had stopped: %v", err)
		}
	}
}

// heldStart starts the host of o, whose claude is d with a handshake held
// until d.release is closed, on a goroutine of its own, and returns what
// Start returns once it does. It waits for the harness to have started,
// and kills it when the test ends.
func heldStart(t *testing.T, d *pipeDriver, o Options) <-chan startResult {
	t.Helper()
	got := make(chan startResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h, err := Start(ctx, o)
		got <- startResult{h, err}
	}()
	select {
	case pipe := <-d.started:
		p := pipe.(*proc.Process)
		t.Cleanup(func() {
			p.Kill()
			p.Wait()
		})
	case <-time.After(10 * time.Second):
		t.Fatal("the harness did not start")
	}
	return got
}

type startResult struct {
	h   *Host
	err error
}

// started returns the host Start returned on got, failing the test when it
// failed or took more than ten seconds; it stops the host when the test
// ends.
func started(t *testing.T, got <-chan startResult) *Host {
	t.Helper()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("Start returned %v", r.err)
		}
		t.Cleanup(func() { stop(t, r.h) })
		return r.h
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return once the handshake was answered")
		return nil
	}
}

// stillStarting fails the test when Start returns on got within d.
func stillStarting(t *testing.T, got <-chan startResult, d time.Duration, what string) {
	t.Helper()
	select {
	case r := <-got:
		t.Fatalf("Start returned %v %s", r.err, what)
	case <-time.After(d):
	}
}

func TestAHangupOutsideAPaneWhileTheHarnessStartsGoesHeadlessOnceStarted(t *testing.T) {
	argv, env := testkit.HelperCommand(helperHarness)
	d := newPipeDriver(argv, false)
	d.release = make(chan struct{})
	o := d.options(t, env...)
	sigs := make(chan os.Signal, 4)
	o.Signals = sigs
	moved := make(chan *os.File, 4)
	o.MoveStdio = func(log *os.File) error {
		moved <- log
		return nil
	}
	o.OnHeadless = func(context.Context) { t.Error("a view was told to let go before Start returned") }
	got := heldStart(t, d, o)

	// The terminal closes during the handshake: the start goes on.
	sigs <- syscall.SIGHUP
	stillStarting(t, got, 300*time.Millisecond, "after a hangup outside a pane")
	close(d.release)
	h := started(t, got)
	select {
	case <-h.Headless():
	default:
		t.Fatal("a host whose terminal went away while it started is not headless")
	}
	if len(moved) != 1 || <-moved == nil {
		t.Fatal("the descriptors were not moved onto the log once")
	}
	b, err := os.ReadFile(o.Dir.LogPath(h.ID()))
	if err != nil || !strings.Contains(string(b), h.ID()+" lost its terminal while starting and goes on headless") {
		t.Fatalf("the log holds %q (%v)", b, err)
	}
	staysAlive(t, h, 200*time.Millisecond, "after its start went headless")

	// SIGTERM still stops it.
	sigs <- syscall.SIGTERM
	endsWithin(t, h, time.Now(), 5*time.Second)
}

func TestASigtermAfterAHangupOutsideAPaneStillCutsTheStartShort(t *testing.T) {
	argv, env := testkit.HelperCommand(helperHarness)
	d := newPipeDriver(argv, true)
	o := d.options(t, env...)
	sigs := make(chan os.Signal, 4)
	o.Signals = sigs
	o.MoveStdio = func(*os.File) error { return nil }
	got := heldStart(t, d, o)
	sigs <- syscall.SIGHUP
	stillStarting(t, got, 200*time.Millisecond, "after a hangup outside a pane")
	sigs <- syscall.SIGTERM
	select {
	case r := <-got:
		if !errors.Is(r.err, ErrStopped) {
			t.Fatalf("Start returned %v, want ErrStopped", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start went on waiting for the handshake after a SIGTERM")
	}
	if !takeLock(t, o.Dir, o.ID) {
		t.Fatal("the lock is still held")
	}
}

func TestAHostHeadlessFromTheStartIgnoresAHangupWhileItsHarnessStarts(t *testing.T) {
	argv, env := testkit.HelperCommand(helperHarness)
	d := newPipeDriver(argv, false)
	d.release = make(chan struct{})
	o := d.options(t, env...)
	sigs := make(chan os.Signal, 4)
	o.Signals, o.Headless = sigs, true
	moved := make(chan *os.File, 4)
	o.MoveStdio = func(log *os.File) error {
		moved <- log
		return nil
	}
	got := heldStart(t, d, o)
	sigs <- syscall.SIGHUP
	stillStarting(t, got, 300*time.Millisecond, "after a hangup to a host headless from the start")
	close(d.release)
	h := started(t, got)
	if len(moved) != 1 {
		t.Fatalf("the descriptors were moved %d times, want once at the start", len(moved))
	}
	staysAlive(t, h, 200*time.Millisecond, "after a hangup during its start")
}
