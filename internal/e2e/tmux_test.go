package e2e

// A private real tmux server for a machine (P6a-2 of docs/ai-plan.md): the
// tmux of the dev shell, bound to a socket of its own under the machine's
// directory, so that a test runs devtools inside real tmux panes without
// reaching the developer's server or another test's. The fake tmux of
// fakemux_test.go answers the backend's calls from a state file; this one
// is the program itself, for the tests that need tmux to open windows and
// run what is in them. It lives in a test file, as the fake does: outside
// the tests only internal/tmux runs tmux (N21, rule 13, held by
// internal/srccheck over every non-test file).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/testkit"
)

// tmuxLimit bounds each command the test runs against its private server.
const tmuxLimit = 10 * time.Second

// tmuxServer is the private tmux server of a machine. Every command, the
// test's own and those of the machine's programs through the wrapper
// InstallTmux places, runs the real tmux as
//
//	TMUX_TMPDIR=<root>/t tmux -u -L <label> -f /dev/null ...
//
// so the socket is <root>/t/tmux-<uid>/<label>, inside the machine's
// directory, and no configuration of the developer is read. -u makes tmux
// write UTF-8 whatever the locale, as the tests of internal/tmux do for the
// locale-less build sandbox. A program in one of its panes has TMUX naming
// that socket, so a tmux it runs reaches this server and no other.
type tmuxServer struct {
	t      *testing.T
	m      *Machine
	real   string // the real tmux, found on the test's PATH
	label  string // the socket name, -L
	tmpdir string // TMUX_TMPDIR
	pid    int    // the server's pid once Start has run, 0 before
	first  string // the pane Start opened, "" before
}

// newTmuxServer prepares the private tmux server of m, which Start starts.
// A tmux server opens a PTY for every pane, so the test is skipped as
// testkit.RequirePTY says, the one skip switch of the tree, before anything
// starts; with PTYs, a test PATH without tmux fails it, as the tests of
// internal/tmux do (the dev shell has one, and the Nix sandbox does not run
// internal/e2e). Its cleanup kills the server and fails the test when the
// server still answers afterwards or its process is still there 5 s later;
// it is registered here, so a cleanup a test registers later, such as one
// that ends the programs of the panes first, runs before it.
func newTmuxServer(t *testing.T, m *Machine) *tmuxServer {
	t.Helper()
	testkit.RequirePTY(t)
	real, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("no tmux on PATH (the dev shell has one): %v", err)
	}
	tmpdir := filepath.Join(m.Root(), "t")
	if err := os.MkdirAll(tmpdir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &tmuxServer{t: t, m: m, real: real, label: fmt.Sprintf("e2e-%d", os.Getpid()), tmpdir: tmpdir}
	t.Cleanup(s.kill)
	return s
}

// args are the words of the real tmux before a command.
func (s *tmuxServer) args() []string {
	return []string{"-u", "-L", s.label, "-f", "/dev/null"}
}

// env is the environment of a tmux command of the test: the machine's,
// with TMUX_TMPDIR. The command that starts the server gives it this
// environment as its global environment, which every pane inherits, so
// the variables of m.AddEnv are added before Start.
func (s *tmuxServer) env() []string {
	return s.m.Env("TMUX_TMPDIR=" + s.tmpdir)
}

// Run runs one tmux command against the server, within tmuxLimit, and
// returns its standard output without the final newline.
func (s *tmuxServer) Run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tmuxLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.real, append(s.args(), args...)...)
	cmd.Env = s.env()
	cmd.Dir = s.m.Home
	// A server started by this command keeps no pipe of the test: tmux
	// forks it with its descriptors closed, and a leftover is not waited
	// for.
	cmd.WaitDelay = 100 * time.Millisecond
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("tmux %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(stdout.String(), "\n"), nil
}

// Must is Run that fails the test on an error.
func (s *tmuxServer) Must(args ...string) string {
	s.t.Helper()
	out, err := s.Run(args...)
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

// InstallTmux places the program tmux in m's bin directory, first on every
// PATH of the machine: the test binary under the name tmux, the fake of
// fakemux_test.go, in the mode that tmuxProxy describes, which runs the
// real tmux against this server, as the test's own commands do. With
// version not empty it is an old tmux instead: tmux -V prints "tmux
// <version>", and every other command still reaches the server. Each run
// appends its argument list to the log of the fake tmux, m.TmuxLog. The
// fake tmux in its own mode, m.InstallTmux, is not placed on the same
// machine.
func (s *tmuxServer) InstallTmux(version string) {
	s.t.Helper()
	if _, err := os.Lstat(s.m.Bin(fakeTmuxName)); err == nil {
		s.t.Fatalf("e2e: %s is in the bin directory already", s.m.Bin(fakeTmuxName))
	}
	b, err := json.Marshal(tmuxProxy{Real: s.real, Args: s.args(), Env: []string{"TMUX_TMPDIR=" + s.tmpdir}, Version: version})
	if err != nil {
		s.t.Fatal(err)
	}
	if err := os.MkdirAll(s.m.fakeDir(fakeTmuxName), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(s.m.fakeDir(fakeTmuxName, tmuxProxyFile), b, 0o600); err != nil {
		s.t.Fatal(err)
	}
	s.m.link(fakeTmuxName, self())
}

// Start starts the server with the detached session name of cols x rows,
// whose one window runs argv in dir, each word an argument of its own so
// that tmux runs it without a shell, and returns that window's pane, tmux's
// "%N". The pane stays after its program exits (remain-on-exit), so that
// PaneExit can read how it ended. No client attaches: the server's panes
// have the size of the session, and the test reads them with Capture and
// types into them with Keys.
func (s *tmuxServer) Start(name, dir string, cols, rows int, argv ...string) string {
	s.t.Helper()
	pane := s.Must(append([]string{"new-session", "-d", "-P", "-F", "#{pane_id}", "-s", name,
		"-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows), "-c", dir, "--"}, argv...)...)
	s.first = pane
	s.Must("set-option", "-w", "-t", pane, "remain-on-exit", "on")
	pid, err := strconv.Atoi(s.Must("display-message", "-p", "#{pid}"))
	if err != nil || pid <= 0 {
		s.t.Fatalf("e2e: the pid of the private tmux server: %q", s.Must("display-message", "-p", "#{pid}"))
	}
	s.pid = pid
	return pane
}

// Pane returns the value of the format of pane, such as #{pane_pid}.
func (s *tmuxServer) Pane(pane, format string) string {
	s.t.Helper()
	return s.Must("display-message", "-p", "-t", pane, format)
}

// PanePid returns the pid of the program of pane.
func (s *tmuxServer) PanePid(pane string) int {
	s.t.Helper()
	pid, err := strconv.Atoi(s.Pane(pane, "#{pane_pid}"))
	if err != nil || pid <= 0 {
		s.t.Fatalf("e2e: the pid of the tmux pane %s: %v", pane, err)
	}
	return pid
}

// Capture returns the visible rows of pane as plain text.
func (s *tmuxServer) Capture(pane string) []string {
	s.t.Helper()
	return strings.Split(s.Must("capture-pane", "-p", "-t", pane), "\n")
}

// WaitPane polls the rows of pane until ok holds; the test fails after d
// with the rows.
func (s *tmuxServer) WaitPane(pane string, d time.Duration, what string, ok func(rows []string) bool) {
	s.t.Helper()
	deadline := time.Now().Add(d)
	for {
		rows := s.Capture(pane)
		if ok(rows) {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%s: not within %v; the pane %s:\n%s", what, d, pane, strings.Join(rows, "\n"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Keys sends keys to pane, as tmux's send-keys names them ("C-d", "Enter").
func (s *tmuxServer) Keys(pane string, keys ...string) {
	s.t.Helper()
	s.Must(append([]string{"send-keys", "-t", pane}, keys...)...)
}

// PaneExit waits up to d for the program of pane to exit, the pane
// staying with remain-on-exit, and returns its exit status.
func (s *tmuxServer) PaneExit(pane string, d time.Duration) int {
	s.t.Helper()
	var status string
	eventually(s.t, d, "the program of the tmux pane "+pane+" exits", func() bool {
		out, err := s.Run("display-message", "-p", "-t", pane, "#{pane_dead} #{pane_dead_status}")
		dead, st, _ := strings.Cut(out, " ")
		status = st
		return err == nil && dead == "1"
	})
	code, err := strconv.Atoi(status)
	if err != nil {
		s.t.Fatalf("e2e: the exit status of the tmux pane %s: %q", pane, status)
	}
	return code
}

// FirstPanePid returns the pid of the program of the pane Start opened
// while that program runs, 0 before Start, once it exited, or when the
// server does not answer.
func (s *tmuxServer) FirstPanePid() int {
	if s.first == "" {
		return 0
	}
	out, err := s.Run("display-message", "-p", "-t", s.first, "#{pane_dead} #{pane_pid}")
	if err != nil {
		return 0
	}
	pids := livePanePids(out)
	if len(pids) != 1 {
		return 0
	}
	return pids[0]
}

// LivePanePids returns the pids of the programs that run in a pane of the
// server, in every session and window, none when the server does not
// answer. A pane whose program exited and that stays (remain-on-exit)
// still has a pid, which may have passed to another process since; it is
// left out.
func (s *tmuxServer) LivePanePids() []int {
	out, err := s.Run("list-panes", "-a", "-F", "#{pane_dead} #{pane_pid}")
	if err != nil {
		return nil
	}
	return livePanePids(out)
}

// livePanePids reads lines of "#{pane_dead} #{pane_pid}" and returns the
// pids of the panes that are not dead.
func livePanePids(out string) []int {
	var pids []int
	for _, l := range strings.Split(out, "\n") {
		dead, p, ok := strings.Cut(l, " ")
		pid, err := strconv.Atoi(p)
		if ok && err == nil && pid > 0 && dead == "0" {
			pids = append(pids, pid)
		}
	}
	return pids
}

// kill is the cleanup of newTmuxServer: kill-server, then the server must
// no longer answer and its process must be gone.
func (s *tmuxServer) kill() {
	if s.pid == 0 {
		if _, err := s.Run("list-sessions"); err != nil {
			return
		}
	}
	s.Run("kill-server")
	if out, err := s.Run("list-sessions"); err == nil {
		s.t.Errorf("e2e: the private tmux server %s still answers after kill-server: %s", s.label, out)
	}
	if s.pid == 0 {
		return
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(s.pid, 0) == syscall.ESRCH {
			return
		}
	}
	s.t.Errorf("e2e: the private tmux server %s (pid %d) still runs 5 s after kill-server", s.label, s.pid)
}
