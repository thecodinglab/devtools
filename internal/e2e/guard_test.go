package e2e

// The guard of R3 with the real binary (10.2.1): the client is kept out of
// a devtools pane and of tmux, and starts in every other terminal.

import (
	"strings"
	"testing"
	"time"

	"devtools/internal/ui"
)

// refused runs `devtools <cmd>` in a terminal of o on m and asserts that it
// ends with status 1 and the words want, and that no client started: no
// alternate screen in its output, no client process and no interactive
// connection on m. It returns how long the command ran.
func refused(t *testing.T, m *Machine, o TermOptions, want string, cmd ...string) time.Duration {
	t.Helper()
	start := time.Now()
	x := Attach(t, m, o, cmd...)
	code, out := x.Exit()
	took := time.Since(start)
	if code != 1 {
		t.Errorf("devtools %s: exit %d, want 1; output:\n%s", strings.Join(cmd, " "), code, out)
	}
	if got := strings.TrimSpace(lines(out)); got != want {
		t.Errorf("devtools %s: output %q, want %q", strings.Join(cmd, " "), got, want)
	}
	if strings.Contains(rawOutput(x), altScreen) {
		t.Errorf("devtools %s entered the alternate screen: a client started", strings.Join(cmd, " "))
	}
	if n := m.Clients(); n != 0 {
		t.Errorf("devtools %s: %d clients", strings.Join(cmd, " "), n)
	}
	return took
}

func TestGuardOpensHubInsidePane(t *testing.T) {
	m := StartMachine(t, "desktop")
	project(t, m, "alpha")
	x := openSession(t, m, plain(m, 80, 24), "alpha")
	// typed in the pane: the pane's own environment and terminal
	x.Type("devtools attach; echo attach-status-$?\r")
	waitUntil(t, x, 10*time.Second, "the window's hub opens", hubOpen)
	if st, ok := m.ServerStatus(); !ok || st.Clients != 1 {
		t.Errorf("server status %+v (%v) while the hub is open: want the one interactive connection of the window", st, ok)
	}
	closeHub(t, x)
	waitText(t, x, 10*time.Second, "attach-status-0")
	if n := attachProcs(t, m, x); n != 1 {
		t.Errorf("%d client processes, want the one of the window", n)
	}
	if st, ok := m.ServerStatus(); !ok || st.Clients != 1 {
		t.Errorf("server status %+v (%v): want one interactive connection, the window's", st, ok)
	}
	// The pane said that it is already inside devtools: the line before the
	// status (the text is the command line's own, not one of internal/ui,
	// so it is not compared word for word here).
	rows := x.Screen()
	for i, r := range rows {
		if strings.Contains(r, "attach-status-0") && (i == 0 || strings.TrimSpace(rows[i-1]) == "" || strings.Contains(rows[i-1], "devtools attach;")) {
			t.Errorf("devtools attach printed nothing before its status; screen:\n%s", strings.Join(rows, "\n"))
		}
	}
}

// attached starts `devtools attach` in a terminal of o on m, waits for the
// client, and detaches it.
func attached(t *testing.T, m *Machine, o TermOptions) {
	t.Helper()
	x := Attach(t, m, o)
	eventually(t, 10*time.Second, "the client starts", func() bool {
		return strings.Contains(rawOutput(x), altScreen) && m.Clients() == 1
	})
	x.Key("prefix+d")
	if code, out := x.Exit(); code != 0 {
		t.Errorf("detach: exit %d; output:\n%s", code, out)
	}
}

func TestGuardAcceptsScreenAndZellij(t *testing.T) {
	m := StartMachine(t, "desktop")
	screen := In(m, Screen).Env
	for _, kv := range []string{screen[0], "ZELLIJ=0", "ZELLIJ_SESSION_NAME=e2e"} {
		name, _, _ := strings.Cut(kv, "=")
		t.Run(name, func(t *testing.T) {
			// The terminal answers as ghostty; the mark says screen or
			// zellij runs around it, which the guard lets through.
			attached(t, m, TermOptions{Env: []string{kv}, Identity: ghosttyIdentity})
		})
	}
}

func TestGuardRefusesByProbeName(t *testing.T) {
	m := StartMachine(t, "desktop")
	t.Run("a devtools pane reached over ssh", func(t *testing.T) {
		o := In(m, DevtoolsPaneOverSSH)
		host := o.Identity[strings.LastIndexByte(o.Identity, ' ')+1:]
		refused(t, m, overSSH(o.Identity), ui.Message("nested", devtools, host), "attach")
	})
	t.Run("a tmux pane reached over ssh", func(t *testing.T) {
		refused(t, m, overSSH(In(m, TmuxPane).Identity), ui.Message("othermux", devtools, "tmux"), "attach")
	})
	if got := m.TmuxLog(); len(got) != 0 {
		t.Errorf("tmux ran: %q", got)
	}
}

func TestGuardAcceptsSilentTerminal(t *testing.T) {
	m := StartMachine(t, "desktop")
	o := overSSH("")
	o.Silent = true
	start := time.Now()
	attached(t, m, o)
	// The probe waits 2 s for DA1 (3.4) and then lets the terminal in.
	if took := time.Since(start); took < 1500*time.Millisecond {
		t.Errorf("the client started after %v, before the probe's 2 s", took)
	}
}

func TestGuardAcceptsPlainTerminal(t *testing.T) {
	m := StartMachine(t, "desktop")
	t.Run("ghostty", func(t *testing.T) {
		if id := In(m, Plain).Identity; !strings.HasPrefix(id, "ghostty ") {
			t.Fatalf("the plain identity is %q", id)
		}
		attached(t, m, In(m, Plain))
	})
	// The Linux console answers DA1 and not XTVERSION.
	t.Run("DA1 without XTVERSION", func(t *testing.T) {
		attached(t, m, overSSH(""))
	})
	t.Run("a relay that names itself libghostty", func(t *testing.T) {
		attached(t, m, overSSH(herdrIdentity))
	})
}
