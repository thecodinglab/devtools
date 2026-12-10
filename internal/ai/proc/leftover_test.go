package proc

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/platform"
)

func TestALeftoverHarnessIsRecognisedByPidStartTimeAndArgvOnly(t *testing.T) {
	p := startHelper(t, helperStubborn)
	firstLine(t, p)
	argv := p.Argv()
	born, err := platform.StartTime(p.Pid())
	if err != nil {
		t.Fatal(err)
	}

	if _, ok, err := FindLeftover(p.Pid(), born, argv); err != nil || !ok {
		t.Fatalf("FindLeftover of the harness's own pid, start time and argv: %v, %v", ok, err)
	}
	// The same pid with another command line, or with the same command
	// line and another start time (a pid handed to another conversation's
	// "codex app-server"), or with no start time recorded, is some other
	// process now: it is neither found nor signalled.
	for _, other := range []struct {
		start int64
		argv  []string
	}{
		{born, append(append([]string(nil), argv...), "--resume", "x")},
		{born, []string{"codex", "app-server"}},
		{born, []string{}},
		{born + 1, argv},
		{born - 1, argv},
		{0, argv},
	} {
		if _, ok, err := FindLeftover(p.Pid(), other.start, other.argv); err != nil || ok {
			t.Fatalf("FindLeftover(%d, %q): %v, %v", other.start, other.argv, ok, err)
		}
		ended, err := EndLeftover(p.Pid(), other.start, other.argv, DefaultBudget)
		if err != nil || ended {
			t.Fatalf("EndLeftover(%d, %q): %v, %v", other.start, other.argv, ended, err)
		}
	}
	select {
	case <-p.Exited():
		t.Fatalf("another process was ended: %v", p.Wait())
	case <-time.After(50 * time.Millisecond):
	}
	if err := syscall.Kill(p.Pid(), 0); err != nil {
		t.Fatalf("the process is gone: %v", err)
	}

	// With its own start time and argv it is ended: it ignores SIGTERM,
	// so it takes the SIGKILL after the wait.
	start := time.Now()
	ended, err := EndLeftover(p.Pid(), born, argv, DefaultBudget)
	if err != nil || !ended {
		t.Fatalf("EndLeftover of the harness: %v, %v", ended, err)
	}
	var ee *harness.ExitError
	if err := p.Wait(); !errors.As(err, &ee) || ee.Signal != "killed" {
		t.Fatalf("the leftover ended with %v, want killed", err)
	}
	if took := time.Since(start); took > DefaultBudget.Term+50*time.Millisecond+stopSlack {
		t.Fatalf("EndLeftover took %v", took)
	}
	// A pid that is gone is no leftover.
	if ended, err := EndLeftover(p.Pid(), born, argv, DefaultBudget); err != nil || ended {
		t.Fatalf("EndLeftover of a gone pid: %v, %v", ended, err)
	}
}

func TestAnArgvMatchesByProgramNameAndArguments(t *testing.T) {
	argv := []string{"claude", "-p", "--resume", "abc"}
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"claude", "-p", "--resume", "abc"}, true},
		{[]string{"/opt/bin/claude", "-p", "--resume", "abc"}, true},
		{[]string{"node", "/opt/lib/claude", "-p", "--resume", "abc"}, true},
		{[]string{"claude", "-p", "--resume", "abd"}, false},
		{[]string{"claude", "-p", "--resume"}, false},
		{[]string{"claude", "-p", "--resume", "abc", "more"}, false},
		{[]string{"codex", "-p", "--resume", "abc"}, false},
		{nil, false},
	} {
		if got := matchArgv(c.args, argv); got != c.want {
			t.Errorf("matchArgv(%q) = %v, want %v", c.args, got, c.want)
		}
	}
	if matchArgv([]string{"claude"}, nil) {
		t.Error("an empty argv matched")
	}
}
