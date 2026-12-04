package platform

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Inhibition is a hold on the sleep of this machine (InhibitSleep): while
// it lasts the machine does not go to sleep on its own, but the screen
// still locks and the display still turns off. It is a helper program of
// the system that holds the lock for as long as its standard input stays
// open; this process holds the other end, so the hold ends with the
// process too, however it ends, and with an exec (the pipe is
// close-on-exec).
type Inhibition struct {
	w    *os.File
	cmd  *exec.Cmd
	done chan struct{}
	err  error // why the helper ended; read after done

	once sync.Once
}

// releaseWait bounds how long Release waits for the helper to end before
// it kills it.
const releaseWait = time.Second

// ErrNoInhibitor: this machine has none of the programs that hold its sleep.
var ErrNoInhibitor = errors.New("no program here keeps the machine awake")

// InhibitSleep keeps this machine from sleeping on its own until Release:
// systemd-inhibit --what=sleep on Linux, which leaves the idle actions
// (locking, the display) alone, and caffeinate -i on macOS, which lets the
// display sleep. who and why are what the system lists as the holder and
// its reason.
func InhibitSleep(who, why string) (*Inhibition, error) {
	argv, err := inhibitArgv(who, why)
	if err != nil {
		return nil, err
	}
	return startInhibition(argv)
}

// startInhibition starts argv with a pipe as its standard input. The helper
// runs in a process group of its own, so a ctrl+c to a server started in a
// terminal does not end it before the server.
func startInhibition(argv []string) (*Inhibition, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = r
	var stderr bytes.Buffer
	cmd.Stderr = &limitWriter{w: &stderr, n: 4096}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Wait also waits for the copy of stderr; a descendant that keeps it
	// open does not hold a Release beyond this.
	cmd.WaitDelay = releaseWait
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	r.Close()
	in := &Inhibition{w: w, cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			err = fmt.Errorf("%s: %s", argv[0], line)
		} else if err != nil {
			err = fmt.Errorf("%s: %w", argv[0], err)
		} else {
			err = fmt.Errorf("%s ended", argv[0])
		}
		in.err = err
		close(in.done)
	}()
	return in, nil
}

// Done is closed when the helper ended: after Release, or on its own when
// it could not take the lock or was ended by someone else.
func (in *Inhibition) Done() <-chan struct{} { return in.done }

// Err is why the helper ended; nil while it runs.
func (in *Inhibition) Err() error {
	select {
	case <-in.done:
		return in.err
	default:
		return nil
	}
}

// Release ends the hold and returns once the helper ended and was reaped,
// after at most releaseWait and a kill. Idempotent.
func (in *Inhibition) Release() {
	in.once.Do(func() {
		in.w.Close()
		select {
		case <-in.done:
			return
		case <-time.After(releaseWait):
		}
		// the helper leads its own process group: end what it started too
		syscall.Kill(-in.cmd.Process.Pid, syscall.SIGKILL)
		in.cmd.Process.Kill()
		<-in.done
	})
}
