package proc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/testkit"
)

func TestADetachedProcessRunsInASessionOfItsOwnWithItsOutputOnTheLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "child.log")
	// A log there already, too wide: it is appended to and narrowed.
	if err := os.WriteFile(logPath, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	argv, env := testkit.HelperCommand(helperSid)
	pid, err := StartDetached(argv, cleanEnv(t, env...), dir, logPath)
	if err != nil {
		t.Fatal(err)
	}
	// helperSid prints its pid, session and group, and exits at the end of
	// its standard input, which is /dev/null.
	var log string
	testkit.Eventually(t, 10*time.Second, "the helper's line in the log", func() bool {
		b, _ := os.ReadFile(logPath)
		log = string(b)
		return strings.Count(log, "\n") >= 2
	})
	if want := fmt.Sprintf("before\n%d %d %d\n", pid, pid, pid); log != want {
		t.Fatalf("the log holds %q, want %q: the leader of a session and a group of its own", log, want)
	}
	fi, err := os.Stat(logPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the log has mode %v (%v)", fi.Mode(), err)
	}
	// It is reaped once it has exited: no zombie is left behind.
	testkit.Eventually(t, 10*time.Second, "the helper reaped", func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
}

func TestADetachedProcessNeedsAProgramAndALog(t *testing.T) {
	log := filepath.Join(t.TempDir(), "child.log")
	for _, c := range []struct {
		name string
		argv []string
		log  string
	}{
		{"no program", nil, log},
		{"an empty program", []string{""}, log},
		{"no log", []string{"/bin/sh"}, ""},
		{"a log in a directory that does not exist", []string{"/bin/sh"}, filepath.Join(t.TempDir(), "gone", "child.log")},
		{"a program not on the path", []string{"devtools-not-installed"}, log},
	} {
		t.Run(c.name, func(t *testing.T) {
			if pid, err := StartDetached(c.argv, cleanEnv(t), "", c.log); err == nil {
				t.Fatalf("StartDetached started pid %d", pid)
			}
		})
	}
}

func TestADetachedProcessIsNotStartedOnALogThatIsNoFile(t *testing.T) {
	dir := t.TempDir()
	fifo, link, target := filepath.Join(dir, "fifo.log"), filepath.Join(dir, "link.log"), filepath.Join(dir, "target")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, log := range []string{fifo, link} {
		done := make(chan error, 1)
		go func() {
			_, err := StartDetached([]string{"/bin/sh"}, cleanEnv(t), "", log)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("a process was started on the log %s", log)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the start blocks on the log %s", log)
		}
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("the target of the link has mode %v (%v)", fi.Mode(), err)
	}
}
