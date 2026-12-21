package proc

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"devtools/internal/ai/harness"
	"devtools/internal/testkit"
)

func TestTheHarnessRunsInASessionOfItsOwn(t *testing.T) {
	p := startHelper(t, helperSid)
	f := strings.Fields(firstLine(t, p))
	if len(f) != 3 {
		t.Fatalf("the helper printed %q, want its pid, sid and pgid", f)
	}
	pid, _ := strconv.Atoi(f[0])
	sid, _ := strconv.Atoi(f[1])
	pgid, _ := strconv.Atoi(f[2])
	mine, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	if pid != p.Pid() {
		t.Fatalf("the helper's pid is %d, Pid says %d", pid, p.Pid())
	}
	if sid == mine {
		t.Fatalf("the harness shares the test's session %d", mine)
	}
	if sid != pid || pgid != pid {
		t.Fatalf("the harness (pid %d) is in session %d and group %d, want to lead both", pid, sid, pgid)
	}
	p.CloseWrite()
	if err := p.Wait(); err != nil {
		t.Fatalf("the helper ended with %v after its stdin closed", err)
	}
}

func TestThePipesCarryStdinStdoutAndStderrApart(t *testing.T) {
	argv, env := testkit.HelperCommand("cat")
	p, err := Start(context.Background(), argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := io.WriteString(p, "hello\n"); err != nil {
		t.Fatal(err)
	}
	p.CloseWrite()
	out, err := io.ReadAll(p)
	if err != nil || string(out) != "hello\n" {
		t.Fatalf("stdout %q, %v", out, err)
	}
	if p.Stderr() != p.Stderr() {
		t.Fatal("Stderr returns another reader on the second call")
	}
	if b, _ := io.ReadAll(p.Stderr()); len(b) != 0 {
		t.Fatalf("stderr %q, want nothing", b)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("a second Wait: %v", err)
	}
}

func TestTheExitCodeAndTheSignalReachWait(t *testing.T) {
	argv, env := testkit.HelperCommand("exit", "7")
	p, err := Start(context.Background(), argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var ee *harness.ExitError
	if err := p.Wait(); !errors.As(err, &ee) || ee.Code != 7 || ee.Signal != "" {
		t.Fatalf("Wait: %v, want exit code 7", err)
	}

	q := startHelper(t, helperStubborn)
	firstLine(t, q)
	if err := q.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := q.Wait(); !errors.As(err, &ee) || ee.Code != -1 || ee.Signal != "killed" {
		t.Fatalf("Wait: %v, want the signal killed", err)
	}
}

func TestTheEndOfTheContextKillsTheHarness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	argv, env := testkit.HelperCommand(helperStubborn)
	p, err := Start(ctx, argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	firstLine(t, p)
	cancel()
	select {
	case <-p.Exited():
	case <-time.After(5 * time.Second):
		p.Kill()
		t.Fatal("the harness outlived its context by 5s")
	}
}

func TestKillOfAGoneGroupIsNotAnError(t *testing.T) {
	argv, env := testkit.HelperCommand("exit", "0")
	p, err := Start(context.Background(), argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	// After the reap: the group is not signalled at all.
	if err := p.Kill(); err != nil {
		t.Fatalf("Kill after the reap: %v", err)
	}
	// The group itself is gone: kill answers ESRCH, which is no error.
	if err := syscall.Kill(-p.Pid(), 0); !errors.Is(err, syscall.ESRCH) {
		t.Skipf("the group %d still answers (%v); its pid was handed out again", p.Pid(), err)
	}
	if err := signalGroup(p.Pid(), syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL to a gone group: %v", err)
	}
	// EPERM, which macOS answers while a group's last member exits, means
	// the same; anything else is an error.
	if !goneOrGoing(syscall.ESRCH) || !goneOrGoing(syscall.EPERM) || goneOrGoing(syscall.EINVAL) {
		t.Fatal("goneOrGoing does not take exactly ESRCH and EPERM")
	}
	if err := signalGroup(1, 0); err == nil {
		t.Fatal("the group of pid 1 was signalled")
	}
}

func TestTheProgramIsFoundOnThePathOfTheHarnessEnvironment(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "fake-harness")); err != nil {
		t.Fatal(err)
	}
	if got, err := lookPath("fake-harness", []string{"PATH=/nowhere", "PATH=rel:" + dir}); err != nil || got != filepath.Join(dir, "fake-harness") {
		t.Fatalf("lookPath: %q, %v", got, err)
	}
	if _, err := lookPath("fake-harness", []string{"PATH=/usr/bin"}); !errors.Is(err, exec.ErrNotFound) || !errors.Is(err, harness.ErrNotInstalled) {
		t.Fatalf("a PATH without the program: %v", err)
	} else if err.Error() != "proc: fake-harness: "+exec.ErrNotFound.Error() {
		t.Fatalf("a program not found says %q", err)
	}
	// A relative entry is never searched, even when it holds the program.
	t.Chdir(dir)
	if _, err := lookPath("fake-harness", []string{"PATH=.:"}); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("a relative PATH entry was searched: %v", err)
	}
	if got, err := lookPath("./x/y", nil); err != nil || got != "./x/y" {
		t.Fatalf("a path with a slash: %q, %v", got, err)
	}

	// Start keeps argv[0] as given.
	argv, env := testkit.HelperCommand("env")
	argv[0] = "fake-harness"
	p, err := Start(context.Background(), argv, cleanEnv(t, append(env, "PATH="+dir)...), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	out, _ := io.ReadAll(p)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 || lines[len(lines)-2] != "fake-harness" {
		t.Fatalf("the helper's argv[0] and cwd: %q", lines[max(0, len(lines)-2):])
	}
	if wd, _ := filepath.EvalSymlinks(lines[len(lines)-1]); wd != mustEval(t, dir) {
		t.Fatalf("the helper ran in %s, want %s", lines[len(lines)-1], dir)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAHarnessThatCannotStartIsAnErrorAndNoPipe(t *testing.T) {
	pipe, err := Spawner{}.Start(context.Background(), []string{"no-such-harness"}, []string{"PATH=/nowhere"}, "")
	if err == nil || pipe != nil {
		t.Fatalf("Start of a missing program: %v, %v", pipe, err)
	}
	if _, err := Start(context.Background(), nil, nil, ""); err == nil {
		t.Fatal("Start without argv succeeded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	argv, env := testkit.HelperCommand("cat")
	if _, err := Start(ctx, argv, cleanEnv(t, env...), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with an ended context: %v", err)
	}
}

func TestAProgramThisProcessMayNotRunDoesNotHideOneLaterOnThePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may run a file with any execute bit")
	}
	// (Not claude: the test binary started as claude is the fake.) The
	// first some-harness has execute bits for its group and others only:
	// its owner, this process, may not run it.
	first, second := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(first, "some-harness"), []byte("#!/bin/sh\nexit 9\n"), 0o611); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(first, "some-harness"), 0o611); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(second, "some-harness")); err != nil {
		t.Fatal(err)
	}
	path := "PATH=" + first + ":" + second
	if got, err := lookPath("some-harness", []string{path}); err != nil || got != filepath.Join(second, "some-harness") {
		t.Fatalf("lookPath: %q, %v, want the some-harness this process may run", got, err)
	}
	argv, env := testkit.HelperCommand("exit", "0")
	argv[0] = "some-harness"
	p, err := Start(context.Background(), argv, cleanEnv(t, append(env, path)...), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer p.Close()
	if err := p.Wait(); err != nil {
		t.Fatalf("the some-harness found ended with %v", err)
	}
	// Alone on the PATH, it is not found at all.
	if _, err := lookPath("some-harness", []string{"PATH=" + first}); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("a program this process may not run was found: %v", err)
	}
}
