package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/testkit"
)

// TestMain keeps the tests hermetic: TMUX and TMUX_PANE of the developer
// are removed, so no function here can reach the developer's server
// through them, and TMUX_TMPDIR is a directory of the test, so even a tmux
// started without -L would make its socket there. The locale variables are
// removed too, so every run has the locale of the Nix build sandbox, which
// has none: there tmux prints each tab of a -F format as '_' unless it is
// started with -u, and the tests show that privateTmux passes it.
//
// When the test binary runs under the name fakeName it is the program of a
// launched pane instead (fakeProgram), started by a real tmux.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == fakeName {
		os.Exit(fakeProgram(os.Args[1:]))
	}
	tmp, err := os.MkdirTemp("/tmp", "dt-tmux-")
	if err != nil {
		panic(err)
	}
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); k == "LANG" || k == "LANGUAGE" || strings.HasPrefix(k, "LC_") {
			os.Unsetenv(k)
		}
	}
	os.Setenv("TMUX_TMPDIR", tmp)
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

// privateTmux puts a tmux first on PATH that is the real tmux of the dev
// shell bound to a private server, tmux -L devtools-test-<pid> -f
// /dev/null, so every function of the package talks to that server and to
// no other. It returns a function that runs the real tmux against the same
// server. The cleanup kills that server, and only that one, and fails the
// test unless it is gone afterwards. Both pass -u: without a UTF-8 locale
// (the Nix build sandbox has none) tmux 3.8 writes each tab of a -F format
// as '_', and ListSessions then reads a line without fields.
func privateTmux(t *testing.T) func(args ...string) (string, error) {
	t.Helper()
	real, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("no tmux on PATH (the dev shell and nativeCheckInputs have one): %v", err)
	}
	name := fmt.Sprintf("devtools-test-%d", os.Getpid())
	bin := t.TempDir()
	wrapper := fmt.Sprintf("#!/bin/sh\nexec '%s' -u -L '%s' -f /dev/null \"$@\"\n", real, name)
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	private := func(args ...string) (string, error) {
		out, err := exec.Command(real, append([]string{"-u", "-L", name, "-f", "/dev/null"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	t.Cleanup(func() {
		private("kill-server")
		if out, err := private("ls"); err == nil {
			t.Errorf("the private tmux server %s still runs after kill-server: %s", name, out)
		}
	})
	return private
}

func TestRealTmuxDetachedSessionAndPaneTTY(t *testing.T) {
	testkit.RequirePTY(t)
	private := privateTmux(t)

	// Every pane's shell writes the terminal device it has to the file tty
	// in its directory and then waits.
	shell := filepath.Join(t.TempDir(), "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\ntty > tty.tmp && mv tty.tmp tty\nexec sleep 600\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	alpha, beta := t.TempDir(), t.TempDir()

	if Has("alpha") {
		t.Fatal("Has(alpha) before any server")
	}
	if err := NewDetached("alpha", alpha); err != nil {
		t.Fatal(err)
	}
	if err := NewDetached("beta", beta); err != nil {
		t.Fatal(err)
	}
	if !Has("alpha") || !Has("beta") || Has("gamma") {
		t.Fatalf("Has: alpha %v, beta %v, gamma %v; want true, true, false", Has("alpha"), Has("beta"), Has("gamma"))
	}
	sessions, err := ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range sessions {
		names = append(names, s.Name)
		if s.Attached {
			t.Errorf("session %s has a client; NewDetached attaches none", s.Name)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"alpha", "beta"}) {
		t.Fatalf("ListSessions = %v, want alpha and beta", names)
	}

	socket, err := private("display-message", "-p", "-t", "alpha", "#{socket_path}")
	if err != nil {
		t.Fatalf("socket path: %v %s", err, socket)
	}
	pid, err := private("display-message", "-p", "#{pid}")
	if err != nil {
		t.Fatalf("server pid: %v %s", err, pid)
	}
	pane, err := private("display-message", "-p", "-t", "alpha", "#{pane_id}")
	if err != nil {
		t.Fatalf("pane id: %v %s", err, pane)
	}
	tmuxVar := socket + "," + pid + ",0"

	// The device PaneTTY reports is the one the pane's shell has.
	var shellTTY string
	testkit.Eventually(t, 10*time.Second, "the pane's shell wrote its tty", func() bool {
		data, err := os.ReadFile(filepath.Join(alpha, "tty"))
		shellTTY = strings.TrimSpace(string(data))
		return err == nil && shellTTY != ""
	})
	tty, known, err := PaneTTY(tmuxVar, pane)
	if err != nil || !known || tty != shellTTY {
		t.Fatalf("PaneTTY(%s) = %q, %v, %v; the shell has %q", pane, tty, known, err, shellTTY)
	}
	if tty, known, err := PaneTTY(tmuxVar, "%999"); err != nil || known || tty != "" {
		t.Errorf("PaneTTY of an unknown pane = %q, %v, %v; want not known, no error", tty, known, err)
	}

	if alive, err := Alive(tmuxVar); err != nil || !alive {
		t.Errorf("Alive with the server's pid = %v, %v; want true", alive, err)
	}
	if alive, err := Alive(socket + ",1,0"); err != nil || alive {
		t.Errorf("Alive with another pid = %v, %v; want false, no error", alive, err)
	}

	// Remove from outside: the session ends, the fallback stays, no client
	// is touched (there is none).
	if err := Remove("beta", "alpha", alpha, false); err != nil {
		t.Fatal(err)
	}
	if Has("beta") || !Has("alpha") {
		t.Fatalf("after Remove: beta %v, alpha %v; want false, true", Has("beta"), Has("alpha"))
	}
	if err := Remove("beta", "alpha", alpha, false); err != nil {
		t.Errorf("Remove of a session that is gone = %v, want nil", err)
	}

	// A server that is gone answers no, not "unknown".
	if out, err := private("kill-server"); err != nil {
		t.Fatalf("kill-server: %v %s", err, out)
	}
	testkit.Eventually(t, 5*time.Second, "the killed server answers no", func() bool {
		alive, err := Alive(tmuxVar)
		_, known, perr := PaneTTY(tmuxVar, pane)
		return err == nil && !alive && perr == nil && !known
	})
}

func TestSplitTmuxVarTakesTheFieldsFromTheEnd(t *testing.T) {
	for v, want := range map[string][2]string{
		"/tmp/tmux-1000/default,1234,0": {"/tmp/tmux-1000/default", "1234"},
		"/tmp/a,b/sock,77,3":            {"/tmp/a,b/sock", "77"},
	} {
		socket, pid, ok := splitTmuxVar(v)
		if !ok || socket != want[0] || pid != want[1] {
			t.Errorf("splitTmuxVar(%q) = %q, %q, %v; want %q, %q", v, socket, pid, ok, want[0], want[1])
		}
	}
	for _, v := range []string{"", "nocomma", ",1"} {
		if _, _, ok := splitTmuxVar(v); ok {
			t.Errorf("splitTmuxVar(%q) is ok", v)
		}
	}
	if _, _, err := PaneTTY("nocomma", "%1"); err == nil {
		t.Error("PaneTTY of a malformed TMUX is no error")
	}
}

// fakeName is the name under which the test binary is the program of a
// pane that NewWindow, SplitWindow or NewSessionRunning opened.
const fakeName = "devtools-fake-ai"

// launched is what the program of a launched pane found: its arguments
// after the program's name, its working directory, and the three
// variables the launch sets (Pane: DEVTOOLS_PANE, PaneSet: whether it is
// set at all), and Spawner: DEVTOOLS_TEST_SPAWNER, which the tests set in
// the caller only.
type launched struct {
	Argv    []string
	Cwd     string
	State   string
	Path    string
	Pane    string
	PaneSet bool
	Spawner string
}

// fakeProgram writes what it found to launched.json in its working
// directory, written whole and then renamed, and then waits until the
// server's end hangs it up, ten minutes at most.
func fakeProgram(args []string) int {
	cwd, err := os.Getwd()
	if err != nil {
		return 1
	}
	pane, set := os.LookupEnv("DEVTOOLS_PANE")
	data, err := json.Marshal(launched{
		Argv: args, Cwd: cwd, State: os.Getenv("DEVTOOLS_AI_STATE"), Path: os.Getenv("PATH"),
		Pane: pane, PaneSet: set, Spawner: os.Getenv("DEVTOOLS_TEST_SPAWNER"),
	})
	if err != nil {
		return 1
	}
	if err := os.WriteFile("launched.json.tmp", data, 0o600); err != nil {
		return 1
	}
	if err := os.Rename("launched.json.tmp", "launched.json"); err != nil {
		return 1
	}
	time.Sleep(10 * time.Minute)
	return 0
}

// fakeAI is the path of the test binary under fakeName: a symlink in a
// directory of the test.
func fakeAI(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), fakeName)
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	return link
}

// waitLaunched waits for the program of a launched pane to write what it
// found in dir, and returns it.
func waitLaunched(t *testing.T, dir string) launched {
	t.Helper()
	var l launched
	testkit.Eventually(t, 10*time.Second, "the launched program wrote what it found", func() bool {
		data, err := os.ReadFile(filepath.Join(dir, "launched.json"))
		return err == nil && json.Unmarshal(data, &l) == nil
	})
	return l
}

// realDir is dir with its symbolic links resolved, so that two names of
// one directory compare equal (the temporary directories of macOS are
// under /var or /tmp, links into /private; a working directory reads as
// either).
func realDir(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// launchEnv is the environment the tests give a launched pane.
var launchEnv = []string{"DEVTOOLS_AI_STATE=/state/ai", "PATH=/spawner/bin:/usr/bin:/bin", "DEVTOOLS_PANE="}

// launchClient is the environment the tmux command of a launch runs with:
// this process's, with the PATH of launchEnv, which tmux gives the new
// pane over the -e of launchEnv.
func launchClient() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return append(env, "PATH=/spawner/bin:/usr/bin:/bin")
}

// wantLaunched fails the test unless the program of the pane ran in dir
// with exactly the arguments args and the variables of launchEnv, and
// nothing of the caller beyond them.
func wantLaunched(t *testing.T, dir string, args ...string) {
	t.Helper()
	l := waitLaunched(t, dir)
	if !slices.Equal(l.Argv, args) {
		t.Errorf("the program got the arguments %q, want %q", l.Argv, args)
	}
	if want := realDir(t, dir); realDir(t, l.Cwd) != want {
		t.Errorf("the program ran in %q, want %q", l.Cwd, want)
	}
	if l.State != "/state/ai" || l.Path != "/spawner/bin:/usr/bin:/bin" || !l.PaneSet || l.Pane != "" {
		t.Errorf("the program has DEVTOOLS_AI_STATE %q, PATH %q, DEVTOOLS_PANE %q (set %v); want those of the launch, DEVTOOLS_PANE set and empty",
			l.State, l.Path, l.Pane, l.PaneSet)
	}
	if l.Spawner != "" {
		t.Errorf("the program has the caller's DEVTOOLS_TEST_SPAWNER %q, which the launch does not pass", l.Spawner)
	}
}

// baseSession starts the private server with a session "base" whose pane
// waits, with DEVTOOLS_PANE and DEVTOOLS_AI_STATE in the server's global
// environment (the server is started from a devtools pane, say), and then
// sets DEVTOOLS_TEST_SPAWNER in the caller only. It returns the pane.
func baseSession(t *testing.T, private func(args ...string) (string, error)) string {
	t.Helper()
	t.Setenv("DEVTOOLS_PANE", "p77")
	t.Setenv("DEVTOOLS_AI_STATE", "/server/ai")
	if out, err := private("new-session", "-d", "-s", "base", "-c", t.TempDir(), "--", "sleep", "600"); err != nil {
		t.Fatalf("new-session: %v %s", err, out)
	}
	t.Setenv("DEVTOOLS_TEST_SPAWNER", "spawner-only")
	pane, err := private("display-message", "-p", "-t", "=base:", "#{pane_id}")
	if err != nil || !strings.HasPrefix(pane, "%") {
		t.Fatalf("the pane of base: %v %s", err, pane)
	}
	return pane
}

func TestNewWindowRunsTheArgvInDirWithOnlyTheGivenVariablesSetAndReturnsItsPane(t *testing.T) {
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	basePane := baseSession(t, private)
	dir := t.TempDir()

	pane, err := NewWindow("=base", dir, launchEnv, []string{fake, "ai", "resume", "id-1"}, launchClient())
	if err != nil {
		t.Fatal(err)
	}
	wantLaunched(t, dir, "ai", "resume", "id-1")
	panes, err := private("list-panes", "-s", "-t", "=base", "-F", "#{pane_id}")
	if err != nil {
		t.Fatalf("list-panes: %v %s", err, panes)
	}
	if !slices.Contains(strings.Fields(panes), pane) {
		t.Fatalf("NewWindow returned %q; the panes of base are %q", pane, panes)
	}
	// -d: the window is not selected, the session's current window is the
	// one it had
	if active, err := private("display-message", "-p", "-t", pane, "#{window_active}"); err != nil || active != "0" {
		t.Errorf("the new window is active: %v %q", err, active)
	}
	if active, err := private("display-message", "-p", "-t", basePane, "#{window_active}"); err != nil || active != "1" {
		t.Errorf("the window of base is no longer active: %v %q", err, active)
	}
}

func TestSplitWindowOpensBesideTheGivenPaneWithoutTakingFocus(t *testing.T) {
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	basePane := baseSession(t, private)
	dir := t.TempDir()

	pane, err := SplitWindow(basePane, dir, launchEnv, []string{fake, "ai", "resume", "id-2"}, launchClient())
	if err != nil {
		t.Fatal(err)
	}
	wantLaunched(t, dir, "ai", "resume", "id-2")
	if pane == basePane {
		t.Fatalf("SplitWindow returned the pane it split, %s", pane)
	}
	windowOf := func(p string) string {
		w, err := private("display-message", "-p", "-t", p, "#{window_id}")
		if err != nil {
			t.Fatalf("the window of %s: %v %s", p, err, w)
		}
		return w
	}
	if a, b := windowOf(basePane), windowOf(pane); a != b {
		t.Errorf("the new pane is in window %s, the split one in %s", b, a)
	}
	for p, want := range map[string]string{basePane: "1", pane: "0"} {
		if active, err := private("display-message", "-p", "-t", p, "#{pane_active}"); err != nil || active != want {
			t.Errorf("pane_active of %s = %q, %v; want %s: the focus stays where it was", p, active, err, want)
		}
	}
}

func TestNewSessionRunningOpensADetachedSessionWhoseFirstWindowRunsTheArgv(t *testing.T) {
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	// The server runs already: one that the command started would take
	// the caller's whole environment as its global environment, the one
	// every pane starts from.
	baseSession(t, private)
	dir := t.TempDir()

	pane, err := NewSessionRunning("conv", dir, launchEnv, []string{fake, "ai", "resume", "id-3"}, launchClient())
	if err != nil {
		t.Fatal(err)
	}
	wantLaunched(t, dir, "ai", "resume", "id-3")
	sessions, err := ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	var conv *Session
	for i := range sessions {
		if sessions[i].Name == "conv" {
			conv = &sessions[i]
		}
	}
	if conv == nil || conv.Attached || conv.Windows != 1 {
		t.Fatalf("sessions = %+v, want conv with one window and no client", sessions)
	}
	if first, err := private("list-panes", "-t", "=conv:", "-F", "#{pane_id}"); err != nil || first != pane {
		t.Errorf("the pane of conv's window is %q, %v; NewSessionRunning returned %q", first, err, pane)
	}
	if _, err := NewSessionRunning("conv", dir, launchEnv, []string{fake, "ai", "resume", "id-4"}, launchClient()); !errors.Is(err, ErrDuplicateSession) {
		t.Errorf("NewSessionRunning of a session that exists = %v, want ErrDuplicateSession", err)
	}
	if out, err := private("list-windows", "-t", "=conv", "-F", "#{window_id}"); err != nil || len(strings.Fields(out)) != 1 {
		t.Errorf("conv has the windows %q, %v; the refused NewSessionRunning added one", out, err)
	}
}

func TestAnArgvWithSpacesAndQuotesReachesTheProgramUnparsed(t *testing.T) {
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	baseSession(t, private)
	dir := t.TempDir()

	words := []string{"a b", "it's", `"quoted"`, "$HOME", "`id`", "; touch pwned", "*", "-x", "--", "back\\slash", ""}
	if _, err := NewWindow("=base", dir, launchEnv, append([]string{fake}, words...), launchClient()); err != nil {
		t.Fatal(err)
	}
	wantLaunched(t, dir, words...)
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Error("a shell ran a word of the argument vector")
	}
}

func TestAWordEndingInASemicolonReachesThePaneWhole(t *testing.T) {
	// tmux splits its command line at every argument that ends in ";",
	// whichever option or word it is, so a directory, a variable and a
	// word of the program that end in one would end the command there.
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	baseSession(t, private)
	dir := filepath.Join(t.TempDir(), "semi;")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"DEVTOOLS_AI_STATE=/state/ai;", "PATH=/spawner/bin:/usr/bin:/bin", "DEVTOOLS_PANE="}
	words := []string{"w;", ";", `\;`, `a\;`, "{", "}"}
	if _, err := NewWindow("=base", dir, env, append([]string{fake}, words...), launchClient()); err != nil {
		t.Fatal(err)
	}
	l := waitLaunched(t, dir)
	if !slices.Equal(l.Argv, words) {
		t.Errorf("the program got the arguments %q, want %q", l.Argv, words)
	}
	if l.State != "/state/ai;" {
		t.Errorf("the program has DEVTOOLS_AI_STATE %q, want /state/ai;", l.State)
	}
}

func TestADirectoryWithAFormatInItsNameIsTakenLiterallyByEveryLaunch(t *testing.T) {
	// tmux expands the formats of -c, so a directory named with "#{...}"
	// or "#S" would be another one, and the pane would start in HOME.
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	basePane := baseSession(t, private)
	for i, open := range []func(dir string) error{
		func(dir string) error {
			_, err := NewWindow("=base", dir, launchEnv, []string{fake, "ai", "resume", "id-5"}, launchClient())
			return err
		},
		func(dir string) error {
			_, err := SplitWindow(basePane, dir, launchEnv, []string{fake, "ai", "resume", "id-5"}, launchClient())
			return err
		},
		func(dir string) error {
			_, err := NewSessionRunning("fmt", dir, launchEnv, []string{fake, "ai", "resume", "id-5"}, launchClient())
			return err
		},
	} {
		// and one that ends in "\;" keeps its backslash
		dir := filepath.Join(t.TempDir(), fmt.Sprintf(`%d-h#{session_name}#S##x\;`, i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := open(dir); err != nil {
			t.Fatal(err)
		}
		wantLaunched(t, dir, "ai", "resume", "id-5")
	}
}

func TestANewSessionTakesNoVariableOfTheCallerThatUpdateEnvironmentNames(t *testing.T) {
	// update-environment names variables that new-session copies from the
	// environment of the command into the session; a launch passes only
	// its own.
	testkit.RequirePTY(t)
	private := privateTmux(t)
	fake := fakeAI(t)
	baseSession(t, private)
	if out, err := private("set-option", "-g", "update-environment", "DEVTOOLS_TEST_SPAWNER"); err != nil {
		t.Fatalf("set-option: %v %s", err, out)
	}
	dir := t.TempDir()
	if _, err := NewSessionRunning("conv", dir, launchEnv, []string{fake, "ai", "resume", "id-6"}, launchClient()); err != nil {
		t.Fatal(err)
	}
	wantLaunched(t, dir, "ai", "resume", "id-6")
	if out, _ := private("show-environment", "-t", "=conv", "DEVTOOLS_TEST_SPAWNER"); strings.Contains(out, "spawner-only") {
		t.Errorf("the session conv has the caller's variable: %s", out)
	}
}

func TestHasSessionAnswersNoWithoutAServerAndForAMissingSession(t *testing.T) {
	testkit.RequirePTY(t)
	private := privateTmux(t)
	if has, err := HasSession(t.Context(), "=base"); err != nil || has {
		t.Fatalf("HasSession with no server = %v, %v; want false, no error", has, err)
	}
	baseSession(t, private)
	if has, err := HasSession(t.Context(), "=base"); err != nil || !has {
		t.Errorf("HasSession(=base) = %v, %v; want true", has, err)
	}
	if has, err := HasSession(t.Context(), "=bas"); err != nil || has {
		t.Errorf("HasSession(=bas) = %v, %v; want false, no error: = takes the name exactly", has, err)
	}
	// a server killed leaves its socket behind, where nobody listens
	if out, err := private("kill-server"); err != nil {
		t.Fatalf("kill-server: %v %s", err, out)
	}
	if has, err := HasSession(t.Context(), "=base"); err != nil || has {
		t.Errorf("HasSession after kill-server = %v, %v; want false, no error", has, err)
	}
}

func TestAStoppedServerMakesTheLookupsOfALaunchFailWhenTheirContextEnds(t *testing.T) {
	// A server that does not answer would hold has-session until it does;
	// the lookups give up with their context and say they do not know.
	testkit.RequirePTY(t)
	private := privateTmux(t)
	basePane := baseSession(t, private)
	out, err := private("display-message", "-p", "#{pid}")
	if err != nil {
		t.Fatalf("server pid: %v %s", err, out)
	}
	var pid int
	if _, err := fmt.Sscan(out, &pid); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// resumed before the cleanup of privateTmux kills it
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGCONT) })
	for name, lookup := range map[string]func(ctx context.Context) error{
		"HasSession":    func(ctx context.Context) error { _, err := HasSession(ctx, "=base"); return err },
		"SessionHolds":  func(ctx context.Context) error { _, err := SessionHolds(ctx, "=base", basePane); return err },
		"SessionOfPane": func(ctx context.Context) error { _, err := SessionOfPane(ctx, basePane); return err },
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		start := time.Now()
		err := lookup(ctx)
		cancel()
		if took := time.Since(start); err == nil || !errors.Is(err, context.DeadlineExceeded) || took > 2*time.Second {
			t.Errorf("%s against a stopped server = %v after %s; want the context's deadline within 2s", name, err, took)
		}
	}
}

func TestSessionHoldsTellsTheSessionAPaneWasOpenedInFromOneItsWindowIsLinkedInto(t *testing.T) {
	// The window of a pane of session A linked into B is in both, and
	// SessionHolds says that A holds it still.
	testkit.RequirePTY(t)
	private := privateTmux(t)
	for _, s := range []string{"A", "B"} {
		if out, err := private("new-session", "-d", "-s", s, "--", "sleep", "600"); err != nil {
			t.Fatalf("new-session %s: %v %s", s, err, out)
		}
	}
	pane, err := private("display-message", "-p", "-t", "=A:", "#{pane_id}")
	if err != nil {
		t.Fatalf("the pane of A: %v %s", err, pane)
	}
	a, _ := private("display-message", "-p", "-t", "=A:", "#{session_id}")
	b, _ := private("display-message", "-p", "-t", "=B:", "#{session_id}")
	if out, err := private("link-window", "-s", pane, "-t", "=B:"); err != nil {
		t.Fatalf("link-window: %v %s", err, out)
	}
	// tmux 3.8 names B, the session the window was linked into last; either
	// is one that holds the pane
	if got, err := SessionOfPane(t.Context(), pane); err != nil || (got != a && got != b) {
		t.Errorf("SessionOfPane of a linked pane = %q, %v; want %s or %s", got, err, a, b)
	}
	for s, want := range map[string]bool{a: true, b: true, "$999": false} {
		if holds, err := SessionHolds(t.Context(), s, pane); err != nil || holds != want {
			t.Errorf("SessionHolds(%s, %s) = %v, %v; want %v", s, pane, holds, err, want)
		}
	}
}
