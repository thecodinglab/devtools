package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devtools/internal/hub"
	"devtools/internal/mux"
	"devtools/internal/session"
)

var (
	inTmux     = mux.Context{Where: mux.InTmux}
	inHerdr    = mux.Context{Where: mux.InHerdr}
	inTerminal = mux.Context{Where: mux.InTerminal}
)

func openTmux(t *testing.T, c mux.Context) *TmuxMultiplexer {
	t.Helper()
	m, err := Open(mux.Tmux, c, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	return m.(*TmuxMultiplexer)
}

// pickWith replaces the standalone hub for the test by a function that
// records the options it was given and returns pick (nil: the hub was
// closed without a choice). It reads no event of the feed.
func pickWith(t *testing.T, pick *hub.Item) *[]hub.ModelOptions {
	t.Helper()
	var seen []hub.ModelOptions
	old := runStandalone
	runStandalone = func(o hub.ModelOptions, in, out *os.File) (*hub.Item, error) {
		seen = append(seen, o)
		if pick == nil {
			return nil, nil
		}
		p := *pick
		return &p, nil
	}
	t.Cleanup(func() { runStandalone = old })
	return &seen
}

// noHub makes a call of the standalone hub fail the test.
func noHub(t *testing.T) {
	t.Helper()
	old := runStandalone
	runStandalone = func(o hub.ModelOptions, in, out *os.File) (*hub.Item, error) {
		t.Errorf("the standalone hub ran")
		return nil, nil
	}
	t.Cleanup(func() { runStandalone = old })
}

func TestTmuxShowInsideSwitchesTheClient(t *testing.T) {
	t.Run("a missing session is created detached, then the client switches", func(t *testing.T) {
		log := installFakeTmux(t)
		shown, err := openTmux(t, inTmux).Show("/work/proj/feat", "proj-feat")
		if err != nil {
			t.Fatal(err)
		}
		if shown != mux.ShownInWindow {
			t.Errorf("Show returned %v, want ShownInWindow", shown)
		}
		wantCalls(t, log,
			"has-session -t proj-feat",
			"new-session -d -s proj-feat -c /work/proj/feat",
			"switch-client -t proj-feat",
		)
	})
	t.Run("an existing session is only switched to", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-feat")
		shown, err := openTmux(t, inTmux).Show("/work/proj/feat", "proj-feat")
		if err != nil || shown != mux.ShownInWindow {
			t.Fatalf("Show = %v, %v; want ShownInWindow", shown, err)
		}
		wantCalls(t, log, "has-session -t proj-feat", "switch-client -t proj-feat")
	})
}

func TestTmuxShowOutsideCreatesDetached(t *testing.T) {
	for _, c := range []mux.Context{inTerminal, {Where: mux.NoTerminal}} {
		t.Run("where="+whereName(c.Where), func(t *testing.T) {
			log := installFakeTmux(t)
			shown, err := openTmux(t, c).Show("/work/proj/feat", "proj-feat")
			if err != nil {
				t.Fatal(err)
			}
			if shown != mux.OpenedOnly {
				t.Errorf("Show returned %v, want OpenedOnly", shown)
			}
			wantCalls(t, log, "has-session -t proj-feat", "new-session -d -s proj-feat -c /work/proj/feat")
			wantNoCall(t, log, "new-session -A", "attach-session", "attach", "switch-client")
		})
	}
	t.Run("an existing session is left as it is", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-feat")
		shown, err := openTmux(t, inTerminal).Show("/work/proj/feat", "proj-feat")
		if err != nil || shown != mux.OpenedOnly {
			t.Fatalf("Show = %v, %v; want OpenedOnly", shown, err)
		}
		wantCalls(t, log, "has-session -t proj-feat")
	})
}

func whereName(w mux.Where) string {
	return [...]string{"devtools", "tmux", "herdr", "ambiguous", "terminal", "no-terminal"}[w]
}

func TestTmuxLeaveClosesForRemoval(t *testing.T) {
	t.Run("inside, the client moves to the fallback, then the session ends", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-main", "proj-feat")
		closeLast, err := openTmux(t, inTmux).Leave("/work/proj/feat", "/work/proj/main", "proj-main")
		if err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log,
			"has-session -t proj-main",
			"switch-client -t proj-main",
			"has-session -t proj-feat",
			"kill-session -t proj-feat",
		)
		if err := closeLast(); err != nil {
			t.Fatal(err)
		}
		if n := len(calls(t, log)); n != 4 {
			t.Errorf("the returned function ran tmux; %d calls", n)
		}
	})
	t.Run("inside, a missing fallback is created detached first", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-feat")
		if _, err := openTmux(t, inTmux).Leave("/work/proj/feat", "/work/proj/main", "proj-main"); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log,
			"has-session -t proj-main",
			"new-session -d -s proj-main -c /work/proj/main",
			"switch-client -t proj-main",
			"has-session -t proj-feat",
			"kill-session -t proj-feat",
		)
	})
	t.Run("inside, leaving the fallback itself detaches the client", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-main")
		if _, err := openTmux(t, inTmux).Leave("/work/proj/main", "/work/proj/main", "proj-main"); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log, "detach-client", "has-session -t proj-main", "kill-session -t proj-main")
	})
	t.Run("outside, the session only ends", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-main", "proj-feat")
		if _, err := openTmux(t, inTerminal).Leave("/work/proj/feat", "/work/proj/main", "proj-main"); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log, "has-session -t proj-feat", "kill-session -t proj-feat")
	})
	t.Run("the context decides, not the variable TMUX", func(t *testing.T) {
		log := installFakeTmux(t)
		tmuxHas(t, "proj-main", "proj-feat")
		t.Setenv("TMUX", "/tmp/tmux-1000/default,4242,0")
		t.Setenv("TMUX_PANE", "%3")
		if _, err := openTmux(t, inTerminal).Leave("/work/proj/feat", "/work/proj/main", "proj-main"); err != nil {
			t.Fatal(err)
		}
		wantNoCall(t, log, "switch-client", "detach-client")
		wantCalls(t, log, "has-session -t proj-feat", "kill-session -t proj-feat")
	})
	t.Run("outside, a session that does not exist is left alone", func(t *testing.T) {
		log := installFakeTmux(t)
		if _, err := openTmux(t, inTerminal).Leave("/work/proj/feat", "/work/proj/main", "proj-main"); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log, "has-session -t proj-feat")
	})
}

func TestTmuxEnterAttachesOnlyWithAPass(t *testing.T) {
	t.Run("without a pass nothing runs", func(t *testing.T) {
		log := installFakeTmux(t)
		noHub(t)
		target := &session.Target{Dir: "/work/proj/feat", Name: "proj-feat"}
		err := openTmux(t, inTerminal).Enter(nil, mux.Entry{Target: target})
		if !errors.Is(err, mux.ErrNoPass) {
			t.Fatalf("Enter without a pass = %v, want ErrNoPass", err)
		}
		wantEmpty(t, log)
	})
	t.Run("a target is attached to, created in its directory when missing", func(t *testing.T) {
		log := installFakeTmux(t)
		noHub(t)
		target := &session.Target{Dir: "/work/proj/feat", Name: "proj-feat"}
		if err := openTmux(t, inTerminal).Enter(realPass(t), mux.Entry{Target: target}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log, "new-session -A -s proj-feat -c /work/proj/feat")
	})
	t.Run("without a target the last session is attached to", func(t *testing.T) {
		log := installFakeTmux(t)
		noHub(t)
		if err := openTmux(t, inTerminal).Enter(realPass(t), mux.Entry{}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log, "attach-session")
	})
	t.Run("with a hub the pick is attached to after the hub ended", func(t *testing.T) {
		log := installFakeTmux(t)
		seen := pickWith(t, &hub.Item{Kind: hub.KindWorktree, Path: "/work/proj/feat", Session: "proj-feat"})
		err := openTmux(t, inTerminal).Enter(realPass(t), mux.Entry{Hub: &mux.HubRequest{Mode: hub.ModeAll, Query: "feat"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(*seen) != 1 {
			t.Fatalf("the standalone hub ran %d times, want once", len(*seen))
		}
		if o := (*seen)[0]; o.Query != "feat" || o.Mode != hub.ModeAll || o.Features != (hub.Features{}) || o.Events == nil {
			t.Errorf("hub options = mode %v, query %q, features %+v, events %v", o.Mode, o.Query, o.Features, o.Events != nil)
		}
		wantCalls(t, log, "new-session -A -s proj-feat -c /work/proj/feat")
	})
	t.Run("a picked open session is attached to by its name", func(t *testing.T) {
		log := installFakeTmux(t)
		pickWith(t, &hub.Item{Kind: hub.KindSession, Session: "notes"})
		if err := openTmux(t, inTerminal).Enter(realPass(t), mux.Entry{Hub: &mux.HubRequest{Mode: hub.ModeSessions}}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log, "attach-session -t notes")
	})
	t.Run("a cancelled hub starts no client", func(t *testing.T) {
		log := installFakeTmux(t)
		pickWith(t, nil)
		if err := openTmux(t, inTerminal).Enter(realPass(t), mux.Entry{Hub: &mux.HubRequest{}}); err != nil {
			t.Fatal(err)
		}
		wantEmpty(t, log)
	})
}

func TestTmuxHubShowsThePick(t *testing.T) {
	t.Run("the client switches to the pick", func(t *testing.T) {
		log := installFakeTmux(t)
		seen := pickWith(t, &hub.Item{Kind: hub.KindWorktree, Path: "/work/proj/feat", Session: "proj-feat"})
		if err := openTmux(t, inTmux).Hub(hub.ModeNew, "fix"); err != nil {
			t.Fatal(err)
		}
		if len(*seen) != 1 || (*seen)[0].Mode != hub.ModeNew || (*seen)[0].Query != "fix" {
			t.Fatalf("hub options = %+v", *seen)
		}
		if f := (*seen)[0].Features; f.Agents || f.Machines {
			t.Errorf("the tmux hub has features %+v, want none", f)
		}
		wantCalls(t, log,
			"has-session -t proj-feat",
			"new-session -d -s proj-feat -c /work/proj/feat",
			"switch-client -t proj-feat",
		)
		wantNoCall(t, log, "attach-session", "new-session -A")
	})
	t.Run("a cancelled hub switches nothing", func(t *testing.T) {
		log := installFakeTmux(t)
		pickWith(t, nil)
		if err := openTmux(t, inTmux).Hub(hub.ModeAll, ""); err != nil {
			t.Fatal(err)
		}
		wantEmpty(t, log)
	})
	t.Run("outside tmux the hub does not run", func(t *testing.T) {
		log := installFakeTmux(t)
		noHub(t)
		if err := openTmux(t, inTerminal).Hub(hub.ModeAll, ""); err == nil {
			t.Fatal("Hub outside tmux succeeded")
		}
		wantEmpty(t, log)
	})
}

func TestTmuxSessionsListsTheSessionsOfThisMachine(t *testing.T) {
	log := installFakeTmuxWithSessions(t, "work\t1\t0\nops\t2\t1")
	items, err := openTmux(t, inTmux).Sessions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("Sessions = %+v, want two", items)
	}
	for i, want := range []struct {
		name    string
		focused bool
	}{{"work", false}, {"ops", true}} {
		it := items[i]
		if it.Kind != hub.KindSession || it.Session != want.name || it.Label != want.name ||
			!it.State.Open || it.State.Focused != want.focused || it.Machine != "" {
			t.Errorf("item %d = %+v, want the open session %s", i, it, want.name)
		}
	}
	wantCalls(t, log, "list-sessions -F #{session_name}\t#{session_windows}\t#{session_attached}")
}

func TestTmuxAvailableIsTheProgramOnPath(t *testing.T) {
	if err := Available(mux.Tmux); err == nil {
		t.Fatal("tmux is available without a tmux on PATH")
	}
	log := installFakeTmux(t)
	if err := Available(mux.Tmux); err != nil {
		t.Fatalf("tmux is not available with a tmux on PATH: %v", err)
	}
	wantEmpty(t, log)
}

func TestLeaveNamesTheSessionOfTheWorktree(t *testing.T) {
	for dir, want := range map[string]string{
		"/work/proj/feat":             "proj-feat",
		"/work/My Project/feature.x/": "my-project-feature-x",
		"/home/u/dev/devtools/main":   "devtools-main",
	} {
		if got := sessionOfDir(dir); got != want {
			t.Errorf("sessionOfDir(%q) = %q, want %q", dir, got, want)
		}
	}
}

// fakeExecutable makes launchExecutable return a runnable file of the test
// and returns its path.
func fakeExecutable(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "devtools")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := launchExecutable
	launchExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { launchExecutable = old })
	return exe
}

// spawnerEnv is the environment of the spawning process the tests give
// the backend: a tmux pane, a PATH, and a variable that no launched window
// gets.
var spawnerEnv = []string{"TMUX_PANE=%4", "PATH=/spawner/bin:/usr/bin:/bin", "SPAWNER_SECRET=x"}

func openTmuxWith(t *testing.T, c mux.Context, env []string) *TmuxMultiplexer {
	t.Helper()
	m, err := Open(mux.Tmux, c, Deps{Env: env})
	if err != nil {
		t.Fatal(err)
	}
	return m.(*TmuxMultiplexer)
}

// launchTail is the end of every command that opens a launched pane: the
// variables of its environment, and the program after "--".
func launchTail(exe string) string {
	return "-e DEVTOOLS_AI_STATE=/state/ai -e PATH=/spawner/bin:/usr/bin:/bin -e DEVTOOLS_PANE= -- " + exe + " ai resume " + launchID
}

// wantLaunchPath fails the test unless the last call of the fake ran with
// the spawner's PATH, which tmux gives the new pane.
func wantLaunchPath(t *testing.T, log string) {
	t.Helper()
	paths := calls(t, log+".path")
	if len(paths) == 0 || paths[len(paths)-1] != "/spawner/bin:/usr/bin:/bin" {
		t.Errorf("the PATHs of the calls of the fake = %q, want the spawner's last", paths)
	}
}

func TestTmuxLaunchOpensATabInTheCallersSessionWithTheStateAndPathAndNoPane(t *testing.T) {
	log := installFakeTmux(t)
	exe := fakeExecutable(t)
	t.Setenv("TMUX_DISPLAY", "$3")
	t.Setenv("TMUX_PANE", "%77") // the process's own; Deps.Env names the caller
	pane, err := openTmuxWith(t, inTmux, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai")
	if err != nil || pane != "%9" {
		t.Fatalf("Launch = %q, %v; want %%9", pane, err)
	}
	wantCalls(t, log,
		"-V",
		"display-message -p -t %4 #{session_id}",
		"new-window -d -P -F #{pane_id} -t $3: -c /work/proj/feat "+launchTail(exe),
	)
	wantLaunchPath(t, log)
	wantNoCall(t, log, "switch-client", "select-window", "attach")
	if strings.Contains(strings.Join(calls(t, log), "\n"), "SPAWNER_SECRET") {
		t.Error("a variable of the spawner reached tmux")
	}
}

func TestTmuxLaunchSplitsBesideTheCallersPane(t *testing.T) {
	log := installFakeTmux(t)
	exe := fakeExecutable(t)
	pane, err := openTmuxWith(t, inTmux, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementSplit, "/state/ai")
	if err != nil || pane != "%9" {
		t.Fatalf("Launch = %q, %v; want %%9", pane, err)
	}
	wantCalls(t, log,
		"-V",
		"split-window -d -P -F #{pane_id} -t %4 -c /work/proj/feat "+launchTail(exe),
	)
	wantLaunchPath(t, log)
}

func TestTmuxLaunchIntoAWorktreeCreatesItsSessionWhenMissing(t *testing.T) {
	t.Run("a missing session is created detached, running the conversation", func(t *testing.T) {
		log := installFakeTmux(t)
		exe := fakeExecutable(t)
		tmuxHas(t, "=proj-main", "proj-feat") // a prefix match is not the session
		pane, err := openTmuxWith(t, inTmux, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementWorktree, "/state/ai")
		if err != nil || pane != "%9" {
			t.Fatalf("Launch = %q, %v; want %%9", pane, err)
		}
		wantCalls(t, log,
			"-V",
			"has-session -t =proj-feat",
			"new-session -d -E -s proj-feat -c /work/proj/feat -P -F #{pane_id} "+launchTail(exe),
		)
		wantLaunchPath(t, log)
	})
	t.Run("an existing session gets a new window", func(t *testing.T) {
		log := installFakeTmux(t)
		exe := fakeExecutable(t)
		tmuxHas(t, "=proj-feat")
		pane, err := openTmuxWith(t, inTmux, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementWorktree, "/state/ai")
		if err != nil || pane != "%9" {
			t.Fatalf("Launch = %q, %v; want %%9", pane, err)
		}
		wantCalls(t, log,
			"-V",
			"has-session -t =proj-feat",
			"new-window -d -P -F #{pane_id} -t =proj-feat: -c /work/proj/feat "+launchTail(exe),
		)
	})
	t.Run("inside tmux without a pane (a popup) a tab goes there too", func(t *testing.T) {
		log := installFakeTmux(t)
		exe := fakeExecutable(t)
		env := []string{"TMUX_PANE=", "PATH=/spawner/bin:/usr/bin:/bin"}
		if _, err := openTmuxWith(t, inTmux, env).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementSplit, "/state/ai"); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log,
			"-V",
			"has-session -t =proj-feat",
			"new-session -d -E -s proj-feat -c /work/proj/feat -P -F #{pane_id} "+launchTail(exe),
		)
	})
}

func TestTmuxLaunchOutsideTmuxOpensTheSessionOfTheDirectory(t *testing.T) {
	for _, where := range []mux.Placement{mux.PlacementTab, mux.PlacementSplit, mux.PlacementWorktree} {
		t.Run(string(where), func(t *testing.T) {
			log := installFakeTmux(t)
			exe := fakeExecutable(t)
			tmuxHas(t, "=proj-feat")
			// the context decides, not a TMUX_PANE of the environment
			pane, err := openTmuxWith(t, inTerminal, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, where, "/state/ai")
			if err != nil || pane != "%9" {
				t.Fatalf("Launch = %q, %v; want %%9", pane, err)
			}
			wantCalls(t, log,
				"-V",
				"has-session -t =proj-feat",
				"new-window -d -P -F #{pane_id} -t =proj-feat: -c /work/proj/feat "+launchTail(exe),
			)
			wantNoCall(t, log, "split-window", "display-message", "switch-client")
		})
	}
}

func TestTmuxLaunchRunsNothingForAnEndedContextOrAnInvalidID(t *testing.T) {
	log := installFakeTmux(t)
	fakeExecutable(t)
	m := openTmuxWith(t, inTmux, spawnerEnv)

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, where := range []mux.Placement{mux.PlacementTab, mux.PlacementSplit, mux.PlacementWorktree} {
		if pane, err := m.Launch(ended, "/work/proj/feat", launchID, where, "/state/ai"); !errors.Is(err, context.Canceled) || pane != "" {
			t.Errorf("Launch(%s) with an ended context = %q, %v; want context.Canceled", where, pane, err)
		}
	}
	if err := m.CanLaunch(ended, "/state/ai"); !errors.Is(err, context.Canceled) {
		t.Errorf("CanLaunch with an ended context = %v, want context.Canceled", err)
	}
	for _, id := range []string{"", "not-an-id", "../" + launchID, launchID + " x", "-x", "$(touch x)"} {
		if pane, err := m.Launch(t.Context(), "/work/proj/feat", id, mux.PlacementTab, "/state/ai"); err == nil || pane != "" {
			t.Errorf("Launch of the id %q = %q, %v; want an error", id, pane, err)
		}
	}
	if _, err := m.Launch(t.Context(), "work/proj/feat", launchID, mux.PlacementTab, "/state/ai"); err == nil {
		t.Error("Launch into a relative directory succeeded")
	}
	if _, err := m.Launch(t.Context(), "/work/proj/feat", launchID, mux.Placement("window"), "/state/ai"); err == nil {
		t.Error("Launch with an unknown placement succeeded")
	}
	wantEmpty(t, log)
}

func TestTmuxCanLaunchRefusesATmuxOlderThan3_2AsUnsupported(t *testing.T) {
	unsupported := func(t *testing.T, what string, err error) {
		t.Helper()
		var u *mux.ErrUnsupported
		if !errors.As(err, &u) || u.Backend != mux.Tmux || u.Capability != mux.CapAILaunch {
			t.Errorf("%s = %v, want *ErrUnsupported{tmux, ai-launch}", what, err)
		}
	}
	for _, v := range []string{"tmux 3.1c", "tmux 3.0", "tmux 2.9"} {
		t.Run(v, func(t *testing.T) {
			log := installFakeTmux(t)
			fakeExecutable(t)
			t.Setenv("TMUX_VERSION", v)
			m := openTmuxWith(t, inTmux, spawnerEnv)
			unsupported(t, "CanLaunch", m.CanLaunch(t.Context(), "/state/ai"))
			_, err := m.Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai")
			unsupported(t, "Launch", err)
			wantCalls(t, log, "-V", "-V")
		})
	}
	for _, v := range []string{"tmux 3.2", "tmux 3.2a", "tmux next-3.9"} {
		t.Run(v, func(t *testing.T) {
			log := installFakeTmux(t)
			fakeExecutable(t)
			t.Setenv("TMUX_VERSION", v)
			if err := openTmuxWith(t, inTmux, spawnerEnv).CanLaunch(t.Context(), "/state/ai"); err != nil {
				t.Errorf("CanLaunch with %s = %v, want nil", v, err)
			}
			wantCalls(t, log, "-V")
		})
	}
	t.Run("a version that cannot be read is an error", func(t *testing.T) {
		installFakeTmux(t)
		fakeExecutable(t)
		t.Setenv("TMUX_VERSION", "tmux master")
		if err := openTmuxWith(t, inTmux, spawnerEnv).CanLaunch(t.Context(), "/state/ai"); err == nil {
			t.Error("CanLaunch with an unreadable version succeeded")
		}
	})
	t.Run("no tmux, a relative state or no runnable executable is unsupported, asking nothing", func(t *testing.T) {
		fakeExecutable(t)
		m := openTmuxWith(t, inTmux, spawnerEnv)
		unsupported(t, "CanLaunch without tmux", m.CanLaunch(t.Context(), "/state/ai"))
		log := installFakeTmux(t)
		unsupported(t, "CanLaunch with a relative state", m.CanLaunch(t.Context(), "state/ai"))
		launchExecutable = func() (string, error) { return filepath.Join(t.TempDir(), "gone"), nil }
		unsupported(t, "CanLaunch with an executable that is gone", m.CanLaunch(t.Context(), "/state/ai"))
		launchExecutable = func() (string, error) { return "devtools", nil }
		unsupported(t, "CanLaunch with a relative executable", m.CanLaunch(t.Context(), "/state/ai"))
		wantEmpty(t, log)
	})
}

func TestTmuxLaunchOpensATabInTheSessionOfTheCallersTMUXWhileItHoldsThePane(t *testing.T) {
	// The caller's pane %4 was opened in $1, whose id its TMUX names; its
	// window was linked into $3 since, which tmux names for the pane.
	env := append([]string{"TMUX=/tmp/tmux-1/default,123,1"}, spawnerEnv...)
	t.Run("the session of TMUX holds the pane", func(t *testing.T) {
		log := installFakeTmux(t)
		exe := fakeExecutable(t)
		t.Setenv("TMUX_DISPLAY", "$3")
		t.Setenv("TMUX_PANES_OF", "$1")
		t.Setenv("TMUX_PANES", "%2 %4")
		if _, err := openTmuxWith(t, inTmux, env).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai"); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, log,
			"-V",
			"list-panes -s -t $1 -F #{pane_id}",
			"new-window -d -P -F #{pane_id} -t $1: -c /work/proj/feat "+launchTail(exe),
		)
	})
	t.Run("a session of TMUX that is gone or no longer holds the pane leaves it to tmux", func(t *testing.T) {
		for name, panes := range map[string][2]string{"gone": {"$7", "%4"}, "moved": {"$1", "%2 %5"}} {
			t.Run(name, func(t *testing.T) {
				log := installFakeTmux(t)
				exe := fakeExecutable(t)
				t.Setenv("TMUX_DISPLAY", "$3")
				t.Setenv("TMUX_PANES_OF", panes[0])
				t.Setenv("TMUX_PANES", panes[1])
				if _, err := openTmuxWith(t, inTmux, env).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai"); err != nil {
					t.Fatal(err)
				}
				wantCalls(t, log,
					"-V",
					"list-panes -s -t $1 -F #{pane_id}",
					"display-message -p -t %4 #{session_id}",
					"new-window -d -P -F #{pane_id} -t $3: -c /work/proj/feat "+launchTail(exe),
				)
			})
		}
	})
}

func TestTmuxLaunchOpensAWindowInTheSessionAnotherLaunchCreatedMeanwhile(t *testing.T) {
	t.Run("a duplicate session gets a window", func(t *testing.T) {
		log := installFakeTmux(t)
		exe := fakeExecutable(t)
		t.Setenv("TMUX_NEWSESSION_ERR", "duplicate session: proj-feat")
		pane, err := openTmuxWith(t, inTerminal, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai")
		if err != nil || pane != "%9" {
			t.Fatalf("Launch = %q, %v; want %%9", pane, err)
		}
		wantCalls(t, log,
			"-V",
			"has-session -t =proj-feat",
			"new-session -d -E -s proj-feat -c /work/proj/feat -P -F #{pane_id} "+launchTail(exe),
			"new-window -d -P -F #{pane_id} -t =proj-feat: -c /work/proj/feat "+launchTail(exe),
		)
	})
	t.Run("any other failure of new-session is not tried again", func(t *testing.T) {
		log := installFakeTmux(t)
		fakeExecutable(t)
		t.Setenv("TMUX_NEWSESSION_ERR", "server exited unexpectedly")
		if _, err := openTmuxWith(t, inTerminal, spawnerEnv).Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai"); err == nil {
			t.Fatal("Launch with a failing new-session succeeded")
		}
		wantNoCall(t, log, "new-window")
	})
}

func TestTmuxLaunchGivesUpOnAServerThatDoesNotAnswerWhenItsContextEnds(t *testing.T) {
	log := installFakeTmux(t)
	fakeExecutable(t)
	t.Setenv("TMUX_HAS_SLEEP", "30")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	pane, err := openTmuxWith(t, inTerminal, spawnerEnv).Launch(ctx, "/work/proj/feat", launchID, mux.PlacementTab, "/state/ai")
	if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || pane != "" || took > 3*time.Second {
		t.Fatalf("Launch against a tmux that does not answer = %q, %v after %s; want the context's deadline within 3s", pane, err, took)
	}
	wantNoCall(t, log, "new-session", "new-window")
}
