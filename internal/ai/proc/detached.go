package proc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// StartDetached starts argv as a process that outlives its caller: the
// headless host of a spawned conversation, `<devtools> ai host <id>`
// (section 2 of docs/ai-plan.md, "Host and views", and "Launchers"). It
// runs in a session of its own (setsid), so that no hangup of the caller's
// terminal reaches it and it is the leader of a group the caller's job
// control does not touch; its standard input is /dev/null, and its
// standard output and error go to the file at logPath, opened for
// appending, created 0600 when it does not exist and narrowed to 0600 when
// it does, as the host's own log is. A log that exists may be anything put
// there: it is opened without blocking on a fifo nor following a symlink,
// and refused unless it is a regular file. The directory of logPath must
// exist.
//
// Unlike a harness (Start), the process is not the caller's to end: it
// gets no Pdeathsig on Linux, since it must outlive a parent host that
// ends, and no context kills it. It is not waited for either: a goroutine
// reaps it when it exits, so that it never stays a zombie while the
// caller runs, and once the caller has exited the system reaps it. dir is
// its working directory ("" the caller's), env its complete environment
// (nil the caller's own); argv[0] is looked up as Start looks it up. It
// returns the process's pid once the process exists.
func StartDetached(argv, env []string, dir, logPath string) (int, error) {
	if len(argv) == 0 || argv[0] == "" {
		return 0, errors.New("proc: no program to start")
	}
	if logPath == "" {
		return 0, errors.New("proc: no log for a detached process")
	}
	path, err := lookPath(argv[0], env)
	if err != nil {
		return 0, err
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		return 0, fmt.Errorf("proc: %w", err)
	}
	defer null.Close()
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, fmt.Errorf("proc: the log of a detached process: %w", err)
	}
	defer log.Close()
	if fi, err := log.Stat(); err != nil {
		return 0, fmt.Errorf("proc: the log of a detached process: %w", err)
	} else if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("proc: the log of a detached process: %s is not a regular file", logPath)
	}
	if err := log.Chmod(0o600); err != nil {
		return 0, fmt.Errorf("proc: the log of a detached process: %w", err)
	}
	if err := unix.SetNonblock(int(log.Fd()), false); err != nil {
		return 0, fmt.Errorf("proc: the log of a detached process: %w", err)
	}
	cmd := &exec.Cmd{
		Path:        path,
		Args:        append([]string(nil), argv...),
		Env:         env,
		Dir:         dir,
		Stdin:       null,
		Stdout:      log,
		Stderr:      log,
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("proc: starting %s: %w", argv[0], err)
	}
	// The files are the child's now; the caller's copies close on return.
	go cmd.Wait()
	return cmd.Process.Pid, nil
}
