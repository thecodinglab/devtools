package proc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"devtools/internal/ai/aitest"
	"devtools/internal/testkit"
)

// The test binary is three programs besides the tests: the fakes of
// aitest when it is started as claude or codex, and the helpers below
// when testkit's variable names one of them.
func TestMain(m *testing.M) {
	if run, ok := aitest.Fakes()[filepath.Base(os.Args[0])]; ok {
		os.Exit(run(os.Args[1:]))
	}
	testkit.RegisterHelper(helperSid, runSid)
	testkit.RegisterHelper(helperStubborn, runStubborn)
	testkit.RegisterHelper(helperParent, runParent)
	testkit.RunHelper()
	os.Exit(m.Run())
}

// The helpers of this package.
const (
	helperSid      = "ai-proc-sid"
	helperStubborn = "ai-proc-stubborn"
	helperParent   = "ai-proc-parent"
)

// runSid prints its pid, its session id and its process group id on one
// line, then waits for the end of its stdin.
func runSid(args []string) int {
	sid, err := unix.Getsid(0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "getsid:", err)
		return 2
	}
	fmt.Printf("%d %d %d\n", os.Getpid(), sid, syscall.Getpgrp())
	io.Copy(io.Discard, os.Stdin)
	return 0
}

// runStubborn is a harness at its worst: it ignores SIGTERM, prints
// "ready" once it does, and goes on after its stdin ends. Only SIGKILL
// ends it.
func runStubborn(args []string) int {
	signal.Ignore(syscall.SIGTERM)
	fmt.Println("ready")
	io.Copy(io.Discard, os.Stdin)
	for {
		time.Sleep(time.Hour)
	}
}

// runParent is a harness with an MCP server at its worst: it starts the
// stubborn helper in its own group, with its own stdout and stderr, prints
// "child <pid>", and exits with code 0 when its stdin ends, leaving the
// child, which ignores SIGTERM, holding both pipes. The child prints its
// "ready" on the same stdout.
func runParent(args []string) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "executable:", err)
		return 2
	}
	child := exec.Command(exe)
	child.Env = append(os.Environ(), testkit.HelperVar+"="+helperStubborn)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "starting the child:", err)
		return 2
	}
	fmt.Printf("child %d\n", child.Process.Pid)
	io.Copy(io.Discard, os.Stdin)
	return 0
}

// startHelper starts a helper of the test binary through Start, with a
// clean environment, and ends it when the test ends.
func startHelper(t *testing.T, name string, args ...string) *Process {
	t.Helper()
	argv, env := testkit.HelperCommand(name, args...)
	p, err := Start(context.Background(), argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Kill()
		p.Wait()
		p.Close()
	})
	return p
}

// firstLine reads the first line of the process's stdout, failing the
// test after ten seconds.
func firstLine(t *testing.T, p *Process) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(p).ReadString('\n')
		got <- strings.TrimSpace(line)
	}()
	select {
	case line := <-got:
		return line
	case <-time.After(10 * time.Second):
		t.Fatal("no line from the helper within 10s")
		return ""
	}
}

// cleanEnv is testkit.CleanEnv in a fresh home, for a helper or a fake.
// The race runtime of a test binary built with -race sleeps a second at
// exit (GORACE atexit_sleep_ms); it is turned off, so that a helper exits
// as soon as the program it stands for would, and the timings of the stop
// tests hold.
func cleanEnv(t *testing.T, extra ...string) []string {
	return testkit.CleanEnv(t.TempDir(), append([]string{"GORACE=atexit_sleep_ms=0"}, extra...)...)
}
