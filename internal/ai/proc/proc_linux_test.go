package proc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"devtools/internal/testkit"
)

// helperHost is the helper of the Linux tests, registered before TestMain
// runs testkit.RunHelper.
const helperHost = "ai-proc-host"

func init() { testkit.RegisterHelper(helperHost, runHost) }

// runHost stands in for a host: it starts the stubborn helper through
// Start, as the host starts a harness, waits for its "ready", prints the
// harness's pid and then never returns, until it is killed. The harness
// gets the host's own HOME, so the test's temporary directory holds both.
func runHost(args []string) int {
	argv, env := testkit.HelperCommand(helperStubborn)
	env = testkit.CleanEnv(os.Getenv("HOME"), append([]string{"GORACE=atexit_sleep_ms=0"}, env...)...)
	p, err := Start(context.Background(), argv, env, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		return 2
	}
	if line, _ := bufio.NewReader(p).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		fmt.Fprintf(os.Stderr, "the harness printed %q\n", line)
		return 2
	}
	fmt.Println(p.Pid())
	for {
		time.Sleep(time.Hour)
	}
}

// maxStat bounds the read of /proc/<pid>/stat: the pid, the command name
// of at most 16 bytes in parentheses and some fifty numbers.
const maxStat = 4 << 10

// parent returns the parent pid of pid from /proc/<pid>/stat. The state and
// then the parent pid are the first fields after the command name, which
// ends at the last ')'.
func parent(pid int) (int, error) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxStat))
	if err != nil {
		return 0, err
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, fmt.Errorf("no command name in %q", b)
	}
	fields := strings.Fields(string(b[i+1:]))
	if len(fields) < 2 {
		return 0, fmt.Errorf("no parent pid in %q", b)
	}
	return strconv.Atoi(fields[1])
}

// exited waits up to d for the process of pidfd to exit and reports
// whether it has. A pidfd turns readable once its process has exited,
// zombie or reaped, so an orphan its new parent has not reaped yet counts
// as ended.
func exited(t *testing.T, pidfd int, d time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		ms := max(int(time.Until(deadline).Milliseconds()), 0)
		fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, ms)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			t.Fatalf("poll of the harness's pidfd: %v", err)
		}
		return n > 0
	}
}

// harnessFd opens a pidfd for the harness pid of host, while host lives
// and the harness is its unreaped child, and fails the test unless pid
// still is that child once the descriptor holds it. Every later look at
// the harness and any signal to it go through the descriptor, so a pid
// the kernel hands out again after the harness is reaped is never touched.
func harnessFd(t *testing.T, pid, host int) int {
	t.Helper()
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatalf("pidfd_open of the harness %d: %v", pid, err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	// The parent read from /proc belongs to the process of fd only if
	// that process still lives after the read.
	ppid, err := parent(pid)
	if err != nil || ppid != host || exited(t, fd, 0) {
		t.Fatalf("the harness %d is not a live child of the stand-in host %d (parent %d, %v)", pid, host, ppid, err)
	}
	return fd
}

func TestOnLinuxAHarnessThatIgnoresEOFAndSIGTERMDiesWithAHostKilledOutright(t *testing.T) {
	host := startHelper(t, helperHost)
	pid, err := strconv.Atoi(firstLine(t, host))
	if err != nil || pid <= 0 {
		t.Fatalf("the stand-in host printed no harness pid (%v)", err)
	}
	fd := harnessFd(t, pid, host.Pid())
	// Should the death signal not come, the harness is ended here, through
	// its pidfd. Registered after harnessFd, this runs before the
	// descriptor is closed.
	t.Cleanup(func() { unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0) })

	// SIGKILL to the host alone: the harness leads a group of its own and
	// gets no signal from it, and its stdin closing does not end it. Only
	// Pdeathsig can.
	if err := syscall.Kill(host.Pid(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	host.Wait()
	if !exited(t, fd, 2*time.Second) {
		t.Fatalf("the harness %d outlived its host killed outright by 2s", pid)
	}
}
