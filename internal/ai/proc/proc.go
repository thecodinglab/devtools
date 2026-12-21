// Package proc starts the harness binaries of devtools ai, Claude Code and
// Codex, as the harness.Spawner of the host (section 2 of docs/ai-plan.md,
// "The harness process"; section 4, Packages). It is the only package under
// internal/ai that imports os/exec (execAllowed in internal/srccheck).
//
// A harness runs in a session of its own (setsid), so a hangup of the
// terminal the host runs in does not reach it, and it leads a process group
// whose id is its pid: Kill, Stop and EndLeftover signal that group, which
// also reaches the processes the harness started in it (its MCP servers).
// The host decides when the harness ends, with the bounded sequence of Stop.
//
// A Process is watched by a goroutine of its own. When the harness exits,
// the goroutine kills what is left of its group (an MCP server that
// ignores the harness's end and would hold its stdout or stderr open) while
// the harness is a zombie that keeps the group's id taken, and then reaps
// it, under the same lock as every signal. From then on the group is never
// signalled again: the pid is free for the system to hand out, and a
// signal to the group of that id could reach a process that is not ours.
package proc

import (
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

	"golang.org/x/sys/unix"

	"devtools/internal/ai/harness"
)

// Spawner starts harness binaries as processes. The zero value is ready.
type Spawner struct{}

var _ harness.Spawner = Spawner{}

// Start starts argv in a session of its own, with stdin, stdout and stderr
// on three pipes, in dir ("" is the current directory) and with env as its
// complete environment (nil is the host's own).
//
// A program named without a slash is looked up in the PATH of env, not in
// the host's, so that a test can put fake binaries in front of the real ones
// for the harness alone; with env nil the host's PATH is used. Only
// absolute PATH entries are searched: an empty or relative entry would run
// a program from the working directory. argv[0] stays as it was given, so
// the harness sees the name it was called by.
//
// When ctx ends before the process has exited, its group is killed.
func (Spawner) Start(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
	p, err := Start(ctx, argv, env, dir)
	if err != nil {
		return nil, err // not a nil *Process in a non-nil Pipe
	}
	return p, nil
}

// Start is Spawner.Start returning the concrete *Process, for the host,
// which needs Stop and the group's signals besides the harness.Pipe.
func Start(ctx context.Context, argv, env []string, dir string) (*Process, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("proc: no program to start")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := lookPath(argv[0], env)
	if err != nil {
		return nil, err
	}

	// The three pipes. The child's ends go to the process and are closed
	// here once it has them; every descriptor is close-on-exec, so no
	// other child of the host inherits an end and keeps a pipe open.
	var files []*os.File
	closeAll := func() {
		for _, f := range files {
			f.Close()
		}
	}
	pipe := func() (r, w *os.File, err error) {
		r, w, err = os.Pipe()
		if err == nil {
			files = append(files, r, w)
		}
		return r, w, err
	}
	inR, inW, err := pipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("proc: stdin pipe: %w", err)
	}
	outR, outW, err := pipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("proc: stdout pipe: %w", err)
	}
	errR, errW, err := pipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("proc: stderr pipe: %w", err)
	}

	cmd := &exec.Cmd{
		Path:        path,
		Args:        append([]string(nil), argv...),
		Env:         env,
		Dir:         dir,
		Stdin:       inR,
		Stdout:      outW,
		Stderr:      errW,
		SysProcAttr: sysProcAttr(),
	}
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, fmt.Errorf("proc: starting %s: %w", argv[0], err)
	}
	inR.Close()
	outW.Close()
	errW.Close()

	p := &Process{
		cmd:    cmd,
		pid:    cmd.Process.Pid,
		argv:   append([]string(nil), argv...),
		stdin:  inW,
		stdout: outR,
		stderr: errR,
		reaped: make(chan struct{}),
	}
	stop := context.AfterFunc(ctx, func() { p.Kill() })
	go p.reap(stop)
	return p, nil
}

// lookPath finds a program named without a slash in the PATH of env (the
// last PATH entry of env wins, as exec does), or in the host's PATH when env
// is nil: the first that this process may execute. A name with a slash is
// returned as it is. A program found nowhere is notFound: exec.ErrNotFound
// and harness.ErrNotInstalled.
func lookPath(file string, env []string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	path := os.Getenv("PATH")
	if env != nil {
		path = ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "PATH="); ok {
				path = v
			}
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, file)
		if executable(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("proc: %s: %w", file, notFound{})
}

// notFound is the error of a program found on no directory of PATH. It
// says what exec.ErrNotFound says, and is both it and
// harness.ErrNotInstalled, which the callers above the drivers test for
// without importing os/exec.
type notFound struct{}

func (notFound) Error() string { return exec.ErrNotFound.Error() }

func (notFound) Is(target error) bool {
	return target == exec.ErrNotFound || target == harness.ErrNotInstalled
}

// executable reports whether path is a regular file this process may
// execute: an execute bit for another owner or group is not enough, so a
// file only they may run does not hide a working program later on PATH.
// The check uses the effective ids (AT_EACCESS), as exec.LookPath does.
func executable(path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return false
	}
	return unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil
}

// Process is a started harness, a harness.Pipe.
type Process struct {
	cmd    *exec.Cmd
	pid    int
	argv   []string
	stdin  *os.File // the write end of the harness's stdin
	stdout *os.File // the read end of its stdout
	stderr *os.File // the read end of its stderr

	reaped chan struct{} // closed once the process is reaped and exit is set
	exit   error         // what Wait returns; written before reaped is closed

	// mu orders the signals against the reap: the reap happens under mu
	// and sets gone, and no signal is sent once it is set, so a signal
	// never goes out while the group's id is free.
	mu   sync.Mutex
	gone bool

	stopOnce sync.Once // the stop sequence runs once; a second Stop joins it
	stopErr  error
}

var _ harness.Pipe = (*Process)(nil)

// reapHook, when set by a test, runs under mu between the exit of the
// harness and its reap.
var reapHook func(pid int)

// reap waits for the process to exit, kills what is left of its group,
// reaps it, records how it ended, and stops the context's watch.
//
// The harness's exit is seen without reaping it (waitExited): as a zombie
// it keeps its pid, and with it the group's id, from being handed out, so
// the SIGKILL to the group reaches only the processes the harness left in
// it. The reap and gone follow under the same lock, so no Signal falls
// between them. Where the exit cannot be seen that way, the process is
// reaped first, and gone is set right after.
func (p *Process) reap(stopWatch func() bool) {
	var err error
	if waitExited(p.pid) {
		p.mu.Lock()
		// The harness is gone; what it started in its group goes with it.
		signalGroup(p.pid, syscall.SIGKILL)
		if reapHook != nil {
			reapHook(p.pid)
		}
		err = p.cmd.Wait()
		p.gone = true
		p.mu.Unlock()
	} else {
		err = p.cmd.Wait()
		p.mu.Lock()
		p.gone = true
		p.mu.Unlock()
	}
	stopWatch()
	p.exit = exitError(err)
	close(p.reaped)
}

// exitError turns what exec.Cmd.Wait returned into what harness.Pipe.Wait
// promises: nil for code 0, a *harness.ExitError for another code or a
// signal.
func exitError(err error) error {
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return &harness.ExitError{Code: -1, Signal: ws.Signal().String()}
			}
			return &harness.ExitError{Code: ws.ExitStatus()}
		}
		return &harness.ExitError{Code: ee.ExitCode()}
	}
	return fmt.Errorf("proc: waiting for the harness: %w", err)
}

// Read reads the harness's stdout. What the harness wrote before it exited
// stays readable after the reap, until Close.
func (p *Process) Read(b []byte) (int, error) { return p.stdout.Read(b) }

// Write writes the harness's stdin. A harness that has exited makes it fail
// with EPIPE (the host does not die of SIGPIPE: Go turns it into the error
// for every descriptor but 1 and 2).
func (p *Process) Write(b []byte) (int, error) { return p.stdin.Write(b) }

// CloseWrite closes the harness's stdin, so that it reads EOF. A second
// call does nothing.
func (p *Process) CloseWrite() error { return closeOnce(p.stdin) }

// Close closes stdin and the read ends of stdout and stderr, which ends any
// Read in progress; it does not wait for the process. A second call does
// nothing.
func (p *Process) Close() error {
	return errors.Join(closeOnce(p.stdin), closeOnce(p.stdout), closeOnce(p.stderr))
}

// closeOnce closes f; a file closed already is no error.
func closeOnce(f *os.File) error {
	if err := f.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

// Stderr returns the read end of the harness's stderr, the same reader on
// every call. It reaches EOF when every process holding the pipe (the
// harness and whatever it started with it) has closed it.
func (p *Process) Stderr() io.Reader { return p.stderr }

// Pid returns the harness's pid, which is also the id of its process group
// and its session.
func (p *Process) Pid() int { return p.pid }

// Argv returns the command line the harness was started with, argv[0] as
// it was given: what the run file records for EndLeftover.
func (p *Process) Argv() []string { return append([]string(nil), p.argv...) }

// Wait waits until the process has exited and is reaped, and returns nil
// for exit code 0 or a *harness.ExitError. Unlike exec.Cmd.Wait it does not
// wait for stdout and stderr, which stay readable, and it may be called any
// number of times from any goroutine: the process is reaped once, by the
// goroutine Start started, and every call returns the same result.
func (p *Process) Wait() error {
	<-p.reaped
	return p.exit
}

// Exited returns a channel that is closed once the process is reaped.
func (p *Process) Exited() <-chan struct{} { return p.reaped }

// Kill sends SIGKILL to the harness's process group. A group that is gone,
// or whose last member is exiting, is no error, and neither is a process
// already reaped; Wait tells how it ended.
func (p *Process) Kill() error { return p.Signal(syscall.SIGKILL) }

// Signal sends sig to the harness's process group, unless the harness has
// been reaped. ESRCH and EPERM mean the group is gone or going (macOS
// answers EPERM while the group's only member is exiting, P0) and are no
// error.
func (p *Process) Signal(sig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gone {
		return nil
	}
	return signalGroup(p.pid, sig)
}

// signalGroup sends sig to the process group pgid; ESRCH and EPERM are no
// error (gone or going).
func signalGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		// kill(-1) would signal every process of the user, kill(0) the
		// host's own group.
		return fmt.Errorf("proc: refusing to signal the process group %d", pgid)
	}
	if err := syscall.Kill(-pgid, sig); err != nil && !goneOrGoing(err) {
		return fmt.Errorf("proc: %v to the group %d: %w", sig, pgid, err)
	}
	return nil
}

// goneOrGoing reports whether an error of kill means that the target has
// exited or is exiting.
func goneOrGoing(err error) bool {
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM)
}
