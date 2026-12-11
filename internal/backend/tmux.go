package backend

// The tmux backend (5.3.11 of the plan, P2-14). Its capability set is
// detached-open (F39) and, since P6a-1 of docs/ai-plan.md, ai-launch: a
// conversation of devtools ai spawned by another opens in a tmux window
// of its own (Launch). Inside tmux it runs only switch-client, new-session
// -d, new-window -d, split-window -d, kill-session and detach-client, none
// of which starts a client; Enter is the one method that starts one,
// through tmux.Attach and only with a valid guard pass. Agents, Jump,
// Snapshot and FocusPane are refused before anything runs (R14).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"devtools/internal/agent/resume"
	"devtools/internal/client/guard"
	"devtools/internal/hub"
	"devtools/internal/mux"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/session"
	"devtools/internal/tmux"
)

// TmuxMultiplexer is the commands' view of tmux.
type TmuxMultiplexer struct {
	inside bool // the context the backend was opened with is InTmux
	deps   Deps
}

func newTmux(c mux.Context, d Deps) (*TmuxMultiplexer, error) {
	return &TmuxMultiplexer{inside: c.Where == mux.InTmux, deps: d}, nil
}

// tmuxAvailable: the program is found on PATH.
func tmuxAvailable() error {
	if !tmux.Installed() {
		return errors.New("tmux is not installed")
	}
	return nil
}

func (m *TmuxMultiplexer) Name() mux.Backend { return mux.Tmux }
func (m *TmuxMultiplexer) Caps() mux.Caps    { return CapsOf(m.Name()) }

// Show makes the session exist, detached when it is missing. Inside tmux
// it then switches the caller's client to it; outside no window shows the
// caller, the session is only opened. It never attaches.
func (m *TmuxMultiplexer) Show(dir, name string) (mux.Shown, error) {
	if !tmux.Has(name) {
		if err := tmux.NewDetached(name, dir); err != nil {
			return 0, err
		}
	}
	if !m.inside {
		return mux.OpenedOnly, nil
	}
	if err := tmux.SwitchClient(name); err != nil {
		return 0, err
	}
	return mux.ShownInWindow, nil
}

// Leave is tmux.Remove: inside tmux the client moves to the fallback and
// the session of dir ends; outside it only ends. Whether the caller is
// inside comes from the context, never from the environment. The session
// ends here, as today; the returned function has nothing left to do.
func (m *TmuxMultiplexer) Leave(dir, fallbackDir, fallbackName string) (func() error, error) {
	if err := tmux.Remove(sessionOfDir(dir), fallbackName, fallbackDir, m.inside); err != nil {
		return nil, err
	}
	return func() error { return nil }, nil
}

// Hub runs the standalone hub in the caller's pane or popup and shows the
// pick. Only valid inside tmux.
func (m *TmuxMultiplexer) Hub(mode hub.Mode, query string) error {
	if !m.inside {
		return errors.New("the tmux hub runs only inside tmux")
	}
	pick, err := standaloneHub(m, m.deps, mode, query, hub.Features{})
	if err != nil || pick == nil {
		return err
	}
	_, err = m.Show(pick.Path, pick.Session)
	return err
}

// Sessions lists the tmux sessions of this machine.
func (m *TmuxMultiplexer) Sessions(ctx context.Context) ([]hub.Item, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	list, err := tmux.ListSessions()
	if err != nil {
		return nil, err
	}
	items := make([]hub.Item, 0, len(list))
	for _, s := range list {
		items = append(items, hub.Item{
			Kind:      hub.KindSession,
			Project:   s.Name,
			Label:     s.Name,
			Session:   s.Name,
			SessionID: s.Name,
			State:     uiSession(true, s.Attached, "", ""),
		})
	}
	return items, nil
}

// Enter turns this terminal into a tmux client. Without a valid pass it
// returns ErrNoPass and runs nothing. With Entry.Hub the standalone hub
// runs first, in the plain terminal, and a cancelled pick starts no
// client. Then tmux.Attach of the pick, of Entry.Target, or of the session
// tmux used last.
func (m *TmuxMultiplexer) Enter(p *guard.Pass, e mux.Entry) error {
	if !p.Valid() {
		return mux.ErrNoPass
	}
	var name, dir string
	switch {
	case e.Hub != nil:
		pick, err := standaloneHub(m, m.deps, e.Hub.Mode, e.Hub.Query, hub.Features{})
		if err != nil || pick == nil {
			return err
		}
		name, dir = pick.Session, pick.Path
	case e.Target != nil:
		name, dir = targetName(e.Target), e.Target.Dir
	}
	return tmux.Attach(name, dir)
}

func (m *TmuxMultiplexer) Agents(ctx context.Context) ([]hub.Item, error) {
	return nil, m.refuse(mux.CapAgents)
}

func (m *TmuxMultiplexer) Jump(agent hub.Item) error { return m.refuse(mux.CapAgents) }

func (m *TmuxMultiplexer) Snapshot(ctx context.Context) (proto.Snapshot, error) {
	return proto.Snapshot{}, m.refuse(mux.CapLayout)
}

func (m *TmuxMultiplexer) FocusPane(direction string) (bool, error) {
	return false, m.refuse(mux.CapPaneFocus)
}

// launchRelease is the oldest tmux Launch works with: new-session takes
// -e from 3.2 on, new-window and split-window from 3.0.
var launchRelease = tmux.Release{Major: 3, Minor: 2}

// launchExecutable is the devtools a launched window runs: the file of the
// running image (platform.RunningExecutable), else os.Executable. It is
// the build that spawns, so it certainly has `ai resume`; never the
// profile's link, which may point at another build by now. The tests
// replace it.
var launchExecutable = func() (string, error) {
	if p := platform.RunningExecutable(); p != "" {
		return p, nil
	}
	return os.Executable()
}

// Launch opens a tmux window, or a pane, that runs the conversation id of
// devtools ai (section 2 of docs/ai-plan.md, "Launchers", item 2) and
// returns its pane, tmux's "%N". The program is built here, never taken
// from the caller:
//
//	<this devtools executable> ai resume <id>
//
// as separate arguments of tmux, which runs it without a shell; the id is
// checked with resume.AI first, as the devtools server checks it.
//
// Where it opens: inside tmux, with the caller's pane known (TMUX_PANE of
// Deps.Env, else of this process), PlacementTab is a new window in the
// caller's session (callerSession) and PlacementSplit a split beside the
// caller's pane; PlacementWorktree, a caller outside tmux, and one whose
// pane is not known (a popup) get a new window in the session of dir
// (sessionOfDir), which is created detached, its first window running the
// conversation, when it is missing. Two launches that find that session
// missing at once both create it; tmux refuses the second with "duplicate
// session" before it creates anything, and that one opens a window in the
// session instead. Any other failure of the command that opens is not
// tried again, as the pane may exist by then. No client's window or pane
// changes (-d).
//
// The window's environment is set, not inherited from the caller: the
// state directory state as DEVTOOLS_AI_STATE, the caller's PATH (of
// Deps.Env, else of this process; tmux takes it from the environment of
// the command that asks, see internal/tmux), so that the conversation finds
// the harness its caller would, and DEVTOOLS_PANE empty, so that a tmux
// server started from a devtools pane, whose panes would inherit that
// pane's variable, does not make the conversation think it runs in a
// devtools pane (where a hangup stops it instead of making it go
// headless). Everything else comes from tmux's own environment, as in any
// window of the server; a server that is not running yet is started with
// this process's environment as its global environment.
//
// Launch checks what CanLaunch checks once more, and looks at ctx just
// before the first tmux command and again before each one that opens a
// pane, running none once ctx has ended. Each tmux command is bounded on
// its own (internal/tmux); the ones that only ask (whether the session
// exists, which session the caller's is) also end with ctx, and one that
// does not answer, or answers neither yes nor no, is an error and opens
// nothing. Once an opening one runs, its answer is waited for even when
// ctx ends, as the pane may exist by then.
func (m *TmuxMultiplexer) Launch(ctx context.Context, dir, id string, where mux.Placement, state string) (string, error) {
	if !(resume.AI{}).Valid(id) {
		return "", fmt.Errorf("tmux: %q is not the id of a conversation of devtools ai", session.Sanitize(id, 64))
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("tmux: the directory of a launched conversation is not absolute: %q", dir)
	}
	switch where {
	case mux.PlacementTab, mux.PlacementSplit, mux.PlacementWorktree:
	default:
		return "", fmt.Errorf("tmux: no placement %q", where)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	exe, err := m.launchable(state)
	if err != nil {
		return "", err
	}
	env, client := m.launchEnv(state)
	argv := []string{exe, "ai", "resume", id}
	if pane := m.callerPane(); m.inside && pane != "" && where != mux.PlacementWorktree {
		if where == mux.PlacementSplit {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return tmux.SplitWindow(pane, dir, env, argv, client)
		}
		sid, err := m.callerSession(ctx, pane)
		if err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return tmux.NewWindow(sid, dir, env, argv, client)
	}
	// "=" makes tmux take the name exactly, not as the prefix of another
	// session's name.
	name := sessionOfDir(dir)
	exists, err := tmux.HasSession(ctx, "="+name)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !exists {
		pane, err := tmux.NewSessionRunning(name, dir, env, argv, client)
		if !errors.Is(err, tmux.ErrDuplicateSession) {
			return pane, err
		}
		// Another launch created the session since has-session, and tmux
		// created nothing for this one: it opens a window there instead,
		// unless ctx has ended meanwhile.
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return tmux.NewWindow("="+name, dir, env, argv, client)
}

// callerSession is the session, "$N", in which a tab of the caller's pane
// opens: the session whose id the caller's TMUX names (its last field,
// the session the caller's pane was opened in, which its processes
// inherit) as long as that session still holds the pane. A window linked
// into a second session is in both, and tmux, asked for the session of
// the pane alone, may name the second; the caller's own stays the one it
// works in. When TMUX names no session, or one that is gone or no longer
// holds the pane (its window was moved or unlinked from it), it is the
// session tmux names for the pane, one that holds it now. Both questions
// are bounded by ctx and launchLimit.
func (m *TmuxMultiplexer) callerSession(ctx context.Context, pane string) (string, error) {
	// TMUX is "socket,pid,session", and the socket's path may hold commas
	// itself: the session is the field after the last one of two or more.
	tmuxVar, _ := m.callerVar("TMUX")
	if i := strings.LastIndexByte(tmuxVar, ','); i >= 0 && strings.Count(tmuxVar, ",") >= 2 {
		if n := tmuxVar[i+1:]; n != "" && strings.Trim(n, "0123456789") == "" {
			holds, err := tmux.SessionHolds(ctx, "$"+n, pane)
			if err != nil {
				return "", err
			}
			if holds {
				return "$" + n, nil
			}
		}
	}
	return tmux.SessionOfPane(ctx, pane)
}

// CanLaunch is nil when Launch can open a window now, without opening one:
// ctx has not ended, tmux is installed and is 3.2 or later, state is
// absolute, and the devtools executable is known, absolute and runnable.
// Otherwise it is *mux.ErrUnsupported, or the error of `tmux -V`; it asks
// no tmux server.
func (m *TmuxMultiplexer) CanLaunch(ctx context.Context, state string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := m.launchable(state)
	return err
}

// launchable checks what CanLaunch says and returns the executable.
func (m *TmuxMultiplexer) launchable(state string) (string, error) {
	unsupported := &mux.ErrUnsupported{Backend: mux.Tmux, Capability: mux.CapAILaunch}
	if !tmux.Installed() {
		return "", fmt.Errorf("%w: tmux is not installed", unsupported)
	}
	if !filepath.IsAbs(state) {
		return "", fmt.Errorf("%w: the state directory %q is not absolute", unsupported, state)
	}
	exe, err := launchExecutable()
	if err != nil || !filepath.IsAbs(exe) || !runnableFile(exe) {
		return "", fmt.Errorf("%w: the devtools executable %q cannot be run (%v)", unsupported, exe, err)
	}
	r, err := tmux.Version()
	if err != nil {
		return "", err
	}
	if !r.AtLeast(launchRelease.Major, launchRelease.Minor) {
		return "", fmt.Errorf("%w: tmux %s is older than %s", unsupported, r, launchRelease)
	}
	return exe, nil
}

// runnableFile reports whether path is a regular file with an execute bit.
func runnableFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

// launchEnv is the environment of a launched window, env: the state
// directory, the caller's PATH when it has one, and an empty
// DEVTOOLS_PANE. client is the environment the tmux command that opens it
// runs with: this process's with PATH replaced by the caller's, since tmux
// gives a new pane the PATH of that command over the one of -e; nil, this
// process's as it is, when the caller has no PATH.
func (m *TmuxMultiplexer) launchEnv(state string) (env, client []string) {
	env = []string{proto.EnvAIState + "=" + state}
	if path, ok := m.callerVar("PATH"); ok {
		env = append(env, "PATH="+path)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "PATH=") {
				client = append(client, kv)
			}
		}
		client = append(client, "PATH="+path)
	}
	return append(env, proto.EnvPane+"="), client
}

// callerPane is the caller's tmux pane, TMUX_PANE; "" when it is not set.
func (m *TmuxMultiplexer) callerPane() string {
	pane, _ := m.callerVar("TMUX_PANE")
	return pane
}

// callerVar is the variable name of the caller's environment: of
// Deps.Env when the backend was given one (the first value wins), else of
// this process.
func (m *TmuxMultiplexer) callerVar(name string) (string, bool) {
	if m.deps.Env == nil {
		return os.LookupEnv(name)
	}
	for _, kv := range m.deps.Env {
		if v, found := strings.CutPrefix(kv, name+"="); found {
			return v, true
		}
	}
	return "", false
}

// refuse is what every gated method of tmux is: tmux has none of the
// capabilities they need, so each returns *mux.ErrUnsupported and does
// nothing else.
func (m *TmuxMultiplexer) refuse(c mux.Capability) error {
	return &mux.ErrUnsupported{Backend: m.Name(), Capability: c}
}

// sessionOfDir is the name of the session devtools gives the worktree at
// dir: session.Name of its project and worktree, which in the bare layout
// are the names of dir's parent and of dir (internal/devgit). merge and
// done, the callers of Leave, work on such worktrees only.
func sessionOfDir(dir string) string {
	dir = filepath.Clean(dir)
	return session.Name(filepath.Base(filepath.Dir(dir)), filepath.Base(dir))
}

// targetName is the label of the session a Target names: its Name, else
// its Session, else the session of its Dir.
func targetName(t *session.Target) string {
	switch {
	case t.Name != "":
		return t.Name
	case t.Session != "":
		return t.Session
	case t.Dir != "":
		return sessionOfDir(t.Dir)
	}
	return ""
}
