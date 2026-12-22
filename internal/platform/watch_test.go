package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// within fails the test unless c gives a value soon.
func within[T any](t *testing.T, c <-chan T, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("no notification: %s", what)
	}
}

// quiet fails the test when c gives a value within a moment.
func quiet[T any](t *testing.T, c <-chan T, what string) {
	t.Helper()
	select {
	case <-c:
		t.Fatalf("a notification: %s", what)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWatchExitTellsOfTheEndOfAProcess(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	defer func() {
		if !reaped {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	pid := cmd.Process.Pid
	ended, other, stopped := make(chan struct{}, 2), make(chan struct{}, 2), make(chan struct{}, 2)
	watch := func(c chan struct{}) func() {
		stop, err := WatchExit(pid, func() { c <- struct{}{} })
		if err != nil {
			t.Fatal(err)
		}
		return stop
	}
	defer watch(ended)()
	defer watch(other)()
	stop := watch(stopped)
	stop()
	stop() // a second call does nothing
	quiet(t, ended, "the process runs")

	cmd.Process.Kill()
	// Not reaped yet: a process that ended is told of as a zombie too.
	within(t, ended, "the process ended")
	within(t, other, "the second watch of the process")
	quiet(t, stopped, "the watch was stopped")
	quiet(t, ended, "told already")

	cmd.Wait()
	reaped = true
	gone := make(chan struct{}, 1)
	if _, err := WatchExit(pid, func() { gone <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	within(t, gone, "a process that is gone already")
	if _, err := WatchExit(0, func() { t.Error("called for pid 0") }); err == nil {
		t.Error("pid 0 can be watched")
	}
}

func TestWatchDirsTellsOfChangedEntriesOnly(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	log := filepath.Join(a, "log")
	if err := os.WriteFile(log, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An interval no test waits for: what comes, the kernel said.
	w := WatchDirs(time.Hour, a, b)
	defer w.Close()
	quiet(t, w.C, "nothing changed")

	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("more")
	f.Close()
	quiet(t, w.C, "a file grew")

	settle := func() {
		time.Sleep(50 * time.Millisecond)
		select {
		case <-w.C:
		default:
		}
	}
	tmp := filepath.Join(b, "tmp")
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, w.C, "a file was made in the second directory")
	settle()
	if err := os.Rename(tmp, filepath.Join(b, "file")); err != nil {
		t.Fatal(err)
	}
	within(t, w.C, "a file was renamed")
	settle()
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	within(t, w.C, "a file was removed")
	settle()

	w.Close()
	w.Close()
	os.WriteFile(tmp, nil, 0o600)
	quiet(t, w.C, "the watch was closed")
}

func TestWatchDirsLooksEveryIntervalWhenItCannotWatch(t *testing.T) {
	w := WatchDirs(5*time.Millisecond, filepath.Join(t.TempDir(), "missing"))
	within(t, w.C, "the first interval")
	within(t, w.C, "the second")
	w.Close()
	none := WatchDirs(time.Millisecond)
	defer none.Close()
	quiet(t, none.C, "no directory is watched")
}

// The kernel watches a directory, not its path: one that is replaced is
// watched anew, and so is one that was missing.
func TestWatchDirsFollowsThePathOfAReplacedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir")
	w := WatchDirs(10*time.Millisecond, dir)
	defer w.Close()
	settled := func() {
		t.Helper()
		for {
			select {
			case <-w.C:
			case <-time.After(200 * time.Millisecond): // no interval: the kernel watches
				return
			}
		}
	}
	for _, replace := range []func() error{
		func() error { return nil },
		func() error { return os.Rename(dir, dir+"-old") },
		func() error { return os.RemoveAll(dir) },
	} {
		if err := replace(); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		within(t, w.C, "the directory was made")
		settled()
		if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		within(t, w.C, "a file was made in the directory now at the path")
		settled()
	}
}

func TestProcGroupFindsAMemberWhoseParentEnded(t *testing.T) {
	// The subshell ends at once: 63 is an orphan of the leader's group.
	cmd := exec.Command("sh", "-c", "(sleep 63 &); sleep 64; :")
	setsid(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	root := cmd.Process.Pid
	defer func() { killGroup(root); cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		procs, err := ProcGroup(root, root)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, p := range procs {
			if len(p.Args) > 0 {
				got[p.Args[len(p.Args)-1]] = p.PPid
			}
		}
		if got["64"] == root && got["63"] != 0 && got["63"] != root {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the group is %+v", procs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRunningIsNotSaidOfAZombie(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	pid := cmd.Process.Pid
	start, err := StartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := Running(pid, start); !ok || err != nil {
		t.Fatalf("a running process: %v, %v", ok, err)
	}
	if ok, _ := Running(pid, start+1); ok {
		t.Error("another process that had the pid runs")
	}
	ended := make(chan struct{})
	if _, err := WatchExit(pid, func() { close(ended) }); err != nil {
		t.Fatal(err)
	}
	cmd.Process.Kill()
	within(t, ended, "the process ended")
	if ok, _ := Running(pid, start); ok {
		t.Error("a zombie runs")
	}
}

func TestProcGroupListsTheGroupBelowTheSessionLeader(t *testing.T) {
	// A leader with a group of its own: a shell and its child, among a
	// child in another group (set -m gives each job one).
	cmd := exec.Command("sh", "-c", "sleep 61 & set -m; sleep 62 & set +m; echo $!; wait")
	setsid(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	root := cmd.Process.Pid
	line := make([]byte, 32)
	n, err := out.Read(line)
	if err != nil {
		t.Fatal(err)
	}
	job := 0
	for _, c := range line[:n] {
		if c >= '0' && c <= '9' {
			job = job*10 + int(c-'0')
		}
	}
	defer func() {
		killGroup(job)
		killGroup(root)
		cmd.Wait()
	}()
	args := func(pgid int) map[string]bool {
		procs, err := ProcGroup(root, pgid)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, p := range procs {
			if p.Pgid != pgid {
				t.Errorf("%+v is not of the group %d", p, pgid)
			}
			if len(p.Args) > 0 {
				got[p.Args[len(p.Args)-1]] = true
			}
		}
		return got
	}
	deadline := time.Now().Add(10 * time.Second)
	for !(args(root)["61"] && args(job)["62"]) {
		if time.Now().After(deadline) {
			t.Fatalf("groups %v and %v", args(root), args(job))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if args(root)["62"] || args(job)["61"] || len(args(job)) != 1 {
		t.Fatalf("groups %v and %v are mixed", args(root), args(job))
	}
	// A group that is not below root is found all the same.
	if procs, err := ProcGroup(job, root); err != nil || len(procs) < 2 {
		t.Fatalf("the group of a process above: %v, %v", procs, err)
	}
	// One that ended is not listed, reaped or not.
	killGroup(root)
	deadline = time.Now().Add(10 * time.Second)
	for {
		procs, err := ProcGroup(root, root)
		if len(procs) == 0 && err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ended group: %v, %v", procs, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func setsid(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func killGroup(pgid int) {
	if pgid > 1 {
		syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func BenchmarkProcGroup(b *testing.B) {
	pgid := syscall.Getpgrp()
	for b.Loop() {
		ProcGroup(os.Getpid(), pgid)
	}
}
