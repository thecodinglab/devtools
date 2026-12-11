package backend

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/client"
	"devtools/internal/client/guard"
	"devtools/internal/config"
	"devtools/internal/fleet"
	"devtools/internal/hub"
	"devtools/internal/mux"
	"devtools/internal/proto"
	"devtools/internal/session"
	"devtools/internal/testkit"
	"devtools/internal/ui"
)

var inDevtools = mux.Context{Where: mux.InDevtools}

// paneSnapshot is the state of the fake server: two sessions of one
// project, one pane each, and an agent in the main session.
var paneSnapshot = proto.Snapshot{
	Rev: 3,
	Sessions: []proto.Session{
		{ID: "s1", Dir: "/work/proj/feat", Label: "proj-feat", Tabs: []string{"t1"}, Current: "t1"},
		{ID: "s2", Dir: "/work/proj/main", Label: "proj-main", Tabs: []string{"t2"}, Current: "t2"},
	},
	Tabs: []proto.Tab{
		{ID: "t1", Session: "s1", Index: 1, Panes: []string{"p1"}, Focused: "p1"},
		{ID: "t2", Session: "s2", Index: 1, Panes: []string{"p2"}, Focused: "p2"},
	},
	Panes: []proto.Pane{
		{ID: "p1", Tab: "t1", Session: "s1", State: proto.PaneRunning, Cwd: "/work/proj/feat"},
		{ID: "p2", Tab: "t2", Session: "s2", State: proto.PaneRunning, Cwd: "/work/proj/main"},
	},
	Agents: []proto.Agent{
		{Pane: "p2", Tab: "t2", Session: "s2", Kind: proto.AgentClaude, Status: proto.StatusBlocked, Title: "fix it", Cwd: "/work/proj/main"},
	},
}

// openDevtools opens the devtools backend in context c against the fake
// server, with DEVTOOLS_PANE set to pane.
func openDevtools(t *testing.T, f *fakeServer, c mux.Context, pane string, d Deps) *DevtoolsMultiplexer {
	t.Helper()
	d.Env = append([]string{proto.EnvSocket + "=" + f.socket, proto.EnvPane + "=" + pane}, d.Env...)
	m, err := Open(mux.Devtools, c, d)
	if err != nil {
		t.Fatal(err)
	}
	return m.(*DevtoolsMultiplexer)
}

// recordClient replaces runClient for the test and returns the options of
// every call.
func recordClient(t *testing.T, result error) *[]client.Options {
	t.Helper()
	var seen []client.Options
	old := runClient
	runClient = func(o client.Options) error {
		seen = append(seen, o)
		return result
	}
	t.Cleanup(func() { runClient = old })
	return &seen
}

func wantRequests(t *testing.T, f *fakeServer, want ...string) {
	t.Helper()
	if got := f.Requests(); !slices.Equal(got, want) {
		t.Fatalf("requests of the fake server =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestDevtoolsShowSwitchesTheWindowOfThePane(t *testing.T) {
	t.Run("a window shows the pane", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		m := openDevtools(t, f, inDevtools, "p1", Deps{})
		shown, err := m.Show("/work/proj/main", "proj-main")
		if err != nil || shown != mux.ShownInWindow {
			t.Fatalf("Show = %v, %v; want ShownInWindow", shown, err)
		}
		wantRequests(t, f, `ui.switch {"dir":"/work/proj/main","name":"proj-main"}`)
		h := f.Hellos()
		if len(h) != 1 || h[0].Kind != proto.KindOneshot || h[0].Pane != "p1" || len(h[0].Ancestors) == 0 || h[0].Ancestors[0] != os.Getpid() {
			t.Fatalf("hellos = %+v, want one one-shot with the pane and this pid first", h)
		}
	})
	t.Run("no window shows the pane", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		f.set(func(f *fakeServer) { f.noClient = true })
		m := openDevtools(t, f, inDevtools, "p1", Deps{})
		shown, err := m.Show("/work/proj/main", "proj-main")
		if err != nil || shown != mux.OpenedOnly {
			t.Fatalf("Show = %v, %v; want OpenedOnly", shown, err)
		}
		wantRequests(t, f,
			`ui.switch {"dir":"/work/proj/main","name":"proj-main"}`,
			`session.open {"dir":"/work/proj/main","name":"proj-main"}`)
	})
	t.Run("the server does not take the pane for the caller's", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		f.set(func(f *fakeServer) { f.refuse = proto.CodeNoPane })
		m := openDevtools(t, f, inDevtools, "p1", Deps{})
		shown, err := m.Show("/work/proj/main", "proj-main")
		if err != nil || shown != mux.OpenedOnly {
			t.Fatalf("Show = %v, %v; want OpenedOnly", shown, err)
		}
		wantRequests(t, f, `session.open {"dir":"/work/proj/main","name":"proj-main"}`)
	})
}

func TestDevtoolsShowWithoutAPaneOpensOnly(t *testing.T) {
	for _, c := range []mux.Context{inTerminal, {Where: mux.NoTerminal}} {
		t.Run(whereName(c.Where), func(t *testing.T) {
			f := newFakeServer(t, paneSnapshot)
			// a pane variable that is set decides nothing outside a pane
			m := openDevtools(t, f, c, "p1", Deps{})
			shown, err := m.Show("/work/proj/main", "proj-main")
			if err != nil || shown != mux.OpenedOnly {
				t.Fatalf("Show = %v, %v; want OpenedOnly", shown, err)
			}
			wantRequests(t, f, `session.open {"dir":"/work/proj/main","name":"proj-main"}`)
			for _, h := range f.Hellos() {
				if h.Pane != "" {
					t.Fatalf("a hello named the pane %s outside a pane", h.Pane)
				}
			}
		})
	}
}

func TestLeaveSwitchesAwayOnlyWhenThePaneIsInTheSessionBeingRemoved(t *testing.T) {
	t.Run("the pane is in the session", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		m := openDevtools(t, f, inDevtools, "p1", Deps{})
		closeLast, err := m.Leave("/work/proj/feat", "/work/proj/main", "proj-main")
		if err != nil {
			t.Fatal(err)
		}
		wantRequests(t, f, `state.get {}`, `ui.switch {"dir":"/work/proj/main","name":"proj-main"}`)
		if err := closeLast(); err != nil {
			t.Fatal(err)
		}
		wantRequests(t, f, `state.get {}`, `ui.switch {"dir":"/work/proj/main","name":"proj-main"}`, `session.close {"dir":"/work/proj/feat"}`)
	})
	t.Run("the pane is in another session", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		m := openDevtools(t, f, inDevtools, "p2", Deps{})
		closeLast, err := m.Leave("/work/proj/feat", "/work/proj/main", "proj-main")
		if err != nil {
			t.Fatal(err)
		}
		if err := closeLast(); err != nil {
			t.Fatal(err)
		}
		wantRequests(t, f, `state.get {}`, `session.close {"dir":"/work/proj/feat"}`)
	})
	t.Run("outside a pane", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		m := openDevtools(t, f, inTerminal, "p1", Deps{})
		closeLast, err := m.Leave("/work/proj/feat", "/work/proj/main", "proj-main")
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Requests(); len(got) != 0 {
			t.Fatalf("Leave outside a pane sent %q before the close", got)
		}
		if err := closeLast(); err != nil {
			t.Fatal(err)
		}
		wantRequests(t, f, `session.close {"dir":"/work/proj/feat"}`)
	})
}

// The close is the last request, on a connection of its own: when every
// connection of the command was hung up after Leave (the window moved, the
// terminal went away), the close still reaches the server.
func TestCloseIsSentLastAndSurvivesHangup(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	closeLast, err := m.Leave("/work/proj/feat", "/work/proj/main", "proj-main")
	if err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeServer) {
		for _, c := range f.conns {
			c.Close()
		}
	})
	before := len(f.Hellos())
	if err := closeLast(); err != nil {
		t.Fatalf("the close after a hangup: %v", err)
	}
	got := f.Requests()
	if len(got) == 0 || got[len(got)-1] != `session.close {"dir":"/work/proj/feat"}` {
		t.Fatalf("requests = %q, want the close last", got)
	}
	if after := len(f.Hellos()); after != before+1 {
		t.Fatalf("the close said %d hellos, want one connection of its own", after-before)
	}
}

func TestDevtoolsKnowsOnlyAPaneOfTheSnapshot(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	if got := devtoolsKnows(f.socket, "p1"); got != mux.Live {
		t.Errorf("a pane of the snapshot: %v, want Live", got)
	}
	if got := devtoolsKnows(f.socket, "p9"); got != mux.Dead {
		t.Errorf("a pane the snapshot lacks: %v, want Dead", got)
	}
	if got := devtoolsKnows(f.socket+".missing", "p1"); got != mux.Dead {
		t.Errorf("a socket that does not exist: %v, want Dead", got)
	}
	if got := devtoolsKnows(refusedSocket(t), "p1"); got != mux.Dead {
		t.Errorf("a socket nobody listens on: %v, want Dead", got)
	}

	silent := newFakeServer(t, paneSnapshot)
	silent.set(func(f *fakeServer) { f.silent = true })
	start := time.Now()
	if got := devtoolsKnows(silent.socket, "p1"); got != mux.Unknown {
		t.Errorf("a server that does not answer: %v, want Unknown", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the check took %v, want the limit of 500 ms", d)
	}

	garbage := newFakeServer(t, paneSnapshot)
	garbage.set(func(f *fakeServer) { f.garbage = true })
	if got := devtoolsKnows(garbage.socket, "p1"); got != mux.Unknown {
		t.Errorf("a server that answers garbage: %v, want Unknown", got)
	}
}

func TestUnavailableWordsNameTmuxOnlyWhenItIsInstalled(t *testing.T) {
	devtools := &mux.ErrUnavailable{Backend: mux.Devtools, Reason: "no server"}
	t.Run("without tmux", func(t *testing.T) {
		if got, want := UnavailableWords(devtools), ui.Message("noserver"); got != want {
			t.Fatalf("UnavailableWords = %q, want %q", got, want)
		}
	})
	t.Run("with tmux", func(t *testing.T) {
		log := installFakeTmux(t)
		if got, want := UnavailableWords(devtools), ui.Message("noserver", "tmux"); got != want {
			t.Fatalf("UnavailableWords = %q, want %q", got, want)
		}
		for _, b := range []mux.Backend{mux.Tmux, mux.Herdr} {
			if got, want := UnavailableWords(&mux.ErrUnavailable{Backend: b}), ui.Message("unavailable", string(b)); got != want {
				t.Fatalf("UnavailableWords(%s) = %q, want %q", b, got, want)
			}
		}
		// the PATH lookup is all: tmux itself never ran
		wantEmpty(t, log)
	})
}

// actionsProbe is a hub.Actions that records its calls.
type actionsProbe struct{ created []hub.CreateRequest }

func (a *actionsProbe) Create(req hub.CreateRequest) (hub.Item, error) {
	a.created = append(a.created, req)
	return hub.Item{}, nil
}
func (a *actionsProbe) Merge(item hub.Item) (hub.Item, error) { return item, nil }

func TestDevtoolsEnterBuildsTheClientOptions(t *testing.T) {
	cfg := &config.Config{
		Machines: []config.Machine{{Name: "macmini", Connect: true}, {Name: "server"}},
		Binds:    []config.Bind{{Chord: "prefix+y", Action: "tab-new", Line: 3}},
		Unbinds:  []config.Unbind{{Chord: "prefix+c", Line: 4}},
		Colors:   []config.Color{{Token: "warning", Light: "#aa0000", Dark: "#ff5555", Line: 5}},
	}
	actions := &actionsProbe{}
	var fleets []fleet.Options
	oldFleet := newFleet
	newFleet = func(o fleet.Options) *fleet.Fleet {
		fleets = append(fleets, o)
		return oldFleet(o)
	}
	t.Cleanup(func() { newFleet = oldFleet })

	f := newFakeServer(t, paneSnapshot)
	target := &session.Target{Dir: "/work/proj/main", Name: "proj-main"}
	for _, e := range []struct {
		name  string
		entry mux.Entry
	}{
		{"a target", mux.Entry{Target: target}},
		{"a hub", mux.Entry{Hub: &mux.HubRequest{Mode: hub.ModeAgents, Query: "fix"}}},
		{"nothing", mux.Entry{}},
	} {
		t.Run(e.name, func(t *testing.T) {
			seen := recordClient(t, nil)
			fleets = nil
			m := openDevtools(t, f, inTerminal, "", Deps{Config: cfg, Actions: actions, Version: "1.2.3"})
			pass := realPass(t)
			if err := m.Enter(pass, e.entry); err != nil {
				t.Fatal(err)
			}
			if len(*seen) != 1 {
				t.Fatalf("runClient was called %d times, want once", len(*seen))
			}
			o := (*seen)[0]
			if o.Pass != pass || !o.Pass.Valid() {
				t.Fatal("the client was not given the pass of the guard")
			}
			if got := o.Keys.Chords("tab-new", ""); !slices.Contains(got, "prefix+y") || slices.Contains(got, "prefix+c") {
				t.Fatalf("chords of tab-new = %q, want the bind line and not the unbound default", got)
			}
			if len(fleets) != 1 || !slices.Equal(fleets[0].Machines, cfg.Machines) || fleets[0].Dialer == nil {
				t.Fatalf("fleet options = %+v, want the machines of the config and a dialer", fleets)
			}
			if o.Fleet == nil || o.Chrome == nil || o.OpenHub == nil {
				t.Fatalf("options lack the fleet, the chrome or the hub: %+v", o)
			}
			if overlay := o.OpenHub(fleet.HubRequest{Mode: hub.ModeAll}, make(chan hub.Event), ui.Theme{}); overlay == nil {
				t.Fatal("OpenHub returned no overlay")
			}
			if !slices.Equal(o.Colors, cfg.Colors) || o.Version != "1.2.3" {
				t.Fatalf("colors %+v, version %q", o.Colors, o.Version)
			}
			switch {
			case e.entry.Target != nil:
				if o.Initial == nil || *o.Initial != *target || o.Hub != nil {
					t.Fatalf("initial %+v, hub %+v; want the target", o.Initial, o.Hub)
				}
			case e.entry.Hub != nil:
				if o.Hub == nil || o.Hub.Mode != hub.ModeAgents || o.Hub.Query != "fix" || o.Initial != nil {
					t.Fatalf("initial %+v, hub %+v; want the hub in agents mode", o.Initial, o.Hub)
				}
			default:
				// no session of the fixture was ever shown: the hub
				if o.Initial != nil || o.Hub == nil || o.Hub.Mode != hub.ModeAll || o.Hub.Query != "" {
					t.Fatalf("initial %+v, hub %+v; want the hub in mode all", o.Initial, o.Hub)
				}
			}
			// building the options asks the server nothing, except what
			// was shown last when the entry names nothing
			want := []string{}
			if e.entry.Target == nil && e.entry.Hub == nil {
				want = []string{`state.get {}`}
			}
			wantRequests(t, f, want...)
			f.set(func(f *fakeServer) { f.requests = nil })
		})
	}

	t.Run("a bind line the key table refuses starts nothing", func(t *testing.T) {
		seen := recordClient(t, nil)
		bad := &config.Config{Binds: []config.Bind{{Chord: "prefix+y", Action: "last-pane", Line: 7}}}
		m := openDevtools(t, f, inTerminal, "", Deps{Config: bad})
		err := m.Enter(realPass(t), mux.Entry{})
		if err == nil || !strings.Contains(err.Error(), "line 7") || !strings.Contains(err.Error(), "prefix+y") {
			t.Fatalf("Enter = %v, want a start error naming the line and the chord", err)
		}
		if len(*seen) != 0 {
			t.Fatal("the client started")
		}
	})

	t.Run("the server went away before the client", func(t *testing.T) {
		recordClient(t, client.ErrNoServer)
		m := openDevtools(t, f, inTerminal, "", Deps{})
		err := m.Enter(realPass(t), mux.Entry{})
		if u, ok := errAs[*mux.ErrUnavailable](err); !ok || u.Backend != mux.Devtools {
			t.Fatalf("Enter = %v, want *ErrUnavailable for devtools", err)
		}
	})
}

// `devtools attach` in a plain terminal is Enter with Entry{}: the client
// shows the session most recently shown, else it opens with the hub
// (4.5, the attach row). Found by the tests of P2-11.
func TestDevtoolsAttachShowsTheSessionMostRecentlyShownElseTheHub(t *testing.T) {
	enter := func(t *testing.T, socket string) client.Options {
		t.Helper()
		seen := recordClient(t, nil)
		m, err := Open(mux.Devtools, inTerminal, Deps{Env: []string{proto.EnvSocket + "=" + socket}})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Enter(realPass(t), mux.Entry{}); err != nil {
			t.Fatal(err)
		}
		if len(*seen) != 1 {
			t.Fatalf("runClient was called %d times, want once", len(*seen))
		}
		return (*seen)[0]
	}
	wantHub := func(t *testing.T, o client.Options) {
		t.Helper()
		if o.Initial != nil || o.Hub == nil || o.Hub.Mode != hub.ModeAll || o.Hub.Query != "" {
			t.Fatalf("initial %+v, hub %+v; want the hub in mode all", o.Initial, o.Hub)
		}
	}

	t.Run("a session was shown", func(t *testing.T) {
		snap := paneSnapshot
		snap.Sessions = []proto.Session{
			{ID: "s1", Dir: "/work/proj/feat", Label: "proj-feat", Tabs: []string{"t1"}, Current: "t1", Shown: 1795000000000},
			{ID: "s2", Dir: "/work/proj/main", Label: "proj-main", Tabs: []string{"t2"}, Current: "t2", Shown: 1795000009000},
			{ID: "s3", Dir: "/work/other", Label: "other", Tabs: []string{"t3"}, Current: "t3"},
		}
		f := newFakeServer(t, snap)
		o := enter(t, f.socket)
		if o.Initial == nil || *o.Initial != (session.Target{Session: "s2"}) || o.Hub != nil {
			t.Fatalf("initial %+v, hub %+v; want the session s2, shown last, and no hub", o.Initial, o.Hub)
		}
		wantRequests(t, f, `state.get {}`)
	})
	t.Run("no session was ever shown", func(t *testing.T) {
		f := newFakeServer(t, paneSnapshot)
		wantHub(t, enter(t, f.socket))
	})
	t.Run("the server has no session", func(t *testing.T) {
		f := newFakeServer(t, proto.Snapshot{Rev: 1})
		wantHub(t, enter(t, f.socket))
	})
	t.Run("the snapshot cannot be read", func(t *testing.T) {
		// the client then says that the server is not there (ErrNoServer)
		wantHub(t, enter(t, refusedSocket(t)))
	})
}

func TestDevtoolsHubAsksTheWindow(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	if err := m.Hub(hub.ModeAgents, "fix"); err != nil {
		t.Fatal(err)
	}
	got := f.Requests()
	if len(got) != 1 || !strings.HasPrefix(got[0], `ui.hub {"here":`) || !strings.Contains(got[0], `"mode":"agents"`) || !strings.Contains(got[0], `"query":"fix"`) {
		t.Fatalf("requests = %q, want one ui.hub in agents mode", got)
	}
	f.set(func(f *fakeServer) { f.noClient = true })
	if err := m.Hub(hub.ModeAll, ""); err == nil || err.Error() != ui.Message("no-client") {
		t.Fatalf("Hub without a window = %v, want the no-client words", err)
	}
}

func TestDevtoolsListsSessionsAgentsAndTheSnapshot(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	m := openDevtools(t, f, inTerminal, "", Deps{})
	sessions, err := m.Sessions(t.Context())
	if err != nil || len(sessions) != 2 || sessions[0].SessionID != "s1" || sessions[1].State.Agent != proto.StatusBlocked {
		t.Fatalf("Sessions = %+v, %v", sessions, err)
	}
	agents, err := m.Agents(t.Context())
	if err != nil || len(agents) != 1 || agents[0].Pane != "p2" || agents[0].Kind != hub.KindAgent || agents[0].Status != proto.StatusBlocked {
		t.Fatalf("Agents = %+v, %v", agents, err)
	}
	snap, err := m.Snapshot(t.Context())
	if err != nil || len(snap.Panes) != 2 || snap.Rev != 3 {
		t.Fatalf("Snapshot = %+v, %v", snap, err)
	}
	wantRequests(t, f, `state.get {}`, `state.get {}`, `state.get {}`)
}

// The window's link and every command claim ai-hosts, so the server
// sends them the conversations of devtools ai outside devtools, which the
// fleet cleans and agents --json prints; a hello that does not claim it
// would get them stripped (server/aihost.go).
func TestTheHelloOfTheWindowAndOfACommandClaimAiHosts(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	m := openDevtools(t, f, inTerminal, "", Deps{})
	if h := m.interactiveHello("v", realPass(t)); !slices.Contains(h.Caps, proto.CapAIHosts) || !slices.Contains(h.Caps, proto.CapAgents) {
		t.Fatalf("the interactive hello claims %v, want %s among them", h.Caps, proto.CapAIHosts)
	}
	if _, err := m.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	hellos := f.Hellos()
	if len(hellos) == 0 {
		t.Fatal("the snapshot sent no hello")
	}
	for _, h := range hellos {
		if h.Kind != proto.KindOneshot || !slices.Contains(h.Caps, proto.CapAIHosts) {
			t.Fatalf("a hello of a command is %s claiming %v, want a one-shot with %s", h.Kind, h.Caps, proto.CapAIHosts)
		}
	}
}

// kittyTerminal is a scripted terminal that answers the probe of the guard
// as kitty does: XTVERSION and DA1 once the first queries were written,
// then OK to the graphics query, under its id, and DA1 once that was
// written. A read waits for the next answer; after the last the reader
// sees io.EOF.
type kittyTerminal struct {
	mu      sync.Mutex
	answers chan string
	stage   int
	pending string
}

func newKittyTerminal() *kittyTerminal { return &kittyTerminal{answers: make(chan string, 2)} }

func (k *kittyTerminal) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case k.stage == 0 && strings.Contains(string(p), "\x1b[>q"):
		k.answers <- "\x1bP>|kitty(0.35.2)\x1b\\\x1b[?62;c"
		k.stage = 1
	case k.stage == 1 && strings.Contains(string(p), "\x1b_G"):
		// kitty answers under the id the query was sent with
		_, keys, _ := strings.Cut(string(p), "\x1b_G")
		keys, _, _ = strings.Cut(keys, ";")
		id := ""
		for _, kv := range strings.Split(keys, ",") {
			if v, ok := strings.CutPrefix(kv, "i="); ok {
				id = v
			}
		}
		k.answers <- "\x1b_Gi=" + id + ";OK\x1b\\\x1b[?62;c"
		close(k.answers)
		k.stage = 2
	}
	return len(p), nil
}

// SetWriteDeadline does nothing: a write never blocks. The probe asks
// about graphics only a terminal whose writes it can bound.
func (k *kittyTerminal) SetWriteDeadline(time.Time) error { return nil }

func (k *kittyTerminal) Read(p []byte) (int, error) {
	if k.pending == "" {
		a, ok := <-k.answers
		if !ok {
			return 0, io.EOF
		}
		k.pending = a
	}
	n := copy(p, k.pending)
	k.pending = k.pending[n:]
	return n, nil
}

// The window claims graphics in the hello of its links, and its client is
// told to draw images, exactly when the probe of its pass found a
// terminal that draws kitty's Unicode placeholders; an ordinary terminal
// (Ghostty without the graphics answer here) and a pass that no probe made
// claim nothing.
func TestTheInteractiveHelloClaimsGraphicsOnlyWhenTheTerminalDrawsPlaceholders(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	// The terminal reports 24-bit colour (CLICOLOR_FORCE stands for a
	// terminal on the output, which a test has not).
	m := openDevtools(t, f, inTerminal, "", Deps{Env: trueColorEnv})
	kitty, nested, err := guard.Check(newKittyTerminal(), []string{"TERM=xterm-kitty", "HOME=/nonexistent"}, nil, 2*time.Second)
	if err != nil || nested != nil || !kitty.Valid() || !kitty.Answer().Graphics {
		t.Fatalf("guard.Check on kitty = %+v, %+v, %v; want a valid pass with graphics", kitty.Answer(), nested, err)
	}
	for _, c := range []struct {
		name string
		pass *guard.Pass
		want bool
	}{
		{"kitty", kitty, true},
		{"an ordinary terminal", realPass(t), false},
		{"no pass", nil, false},
		{"the zero pass", &guard.Pass{}, false},
	} {
		h := m.interactiveHello("v", c.pass)
		if got := slices.Contains(h.Caps, proto.CapGraphics); got != c.want {
			t.Errorf("%s: the hello claims %v, want graphics %v", c.name, h.Caps, c.want)
		}
		if !slices.Contains(h.Caps, proto.CapAIHosts) {
			t.Errorf("%s: the hello claims %v, without ai-hosts", c.name, h.Caps)
		}
	}
	for _, c := range []struct {
		name string
		pass *guard.Pass
	}{{"kitty", kitty}, {"an ordinary terminal", realPass(t)}} {
		seen := recordClient(t, nil)
		if err := m.Enter(c.pass, mux.Entry{Target: &session.Target{Session: "s1"}}); err != nil {
			t.Fatal(err)
		}
		if len(*seen) != 1 || (*seen)[0].Graphics != c.pass.Answer().Graphics {
			t.Errorf("%s: the client options are %+v, want Graphics %v", c.name, *seen, c.pass.Answer().Graphics)
		}
	}

	// Without 24-bit colour the window cannot carry an image's id in a
	// placeholder's foreground: it neither claims graphics nor draws them,
	// so its server does not answer the kitty query of the panes it
	// shows.
	for name, env := range map[string][]string{
		"256 colours":       {"TERM=xterm-256color", "CLICOLOR_FORCE=1"},
		"truecolor, no tty": {"TERM=xterm-kitty", "COLORTERM=truecolor"},
	} {
		m := openDevtools(t, f, inTerminal, "", Deps{Env: env})
		if h := m.interactiveHello("v", kitty); slices.Contains(h.Caps, proto.CapGraphics) {
			t.Errorf("kitty with %s: the hello claims %v", name, h.Caps)
		}
		seen := recordClient(t, nil)
		if err := m.Enter(kitty, mux.Entry{Target: &session.Target{Session: "s1"}}); err != nil {
			t.Fatal(err)
		}
		if len(*seen) != 1 || (*seen)[0].Graphics {
			t.Errorf("kitty with %s: the client options are %+v, want no Graphics", name, *seen)
		}
	}
}

// trueColorEnv is the environment of a terminal of 24-bit colour, taken
// for one on the output (CLICOLOR_FORCE), as colorprofile.Detect reads it.
var trueColorEnv = []string{"TERM=xterm-kitty", "COLORTERM=truecolor", "CLICOLOR_FORCE=1"}

func TestDevtoolsFocusPaneMovesFromThePane(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	f.set(func(f *fakeServer) { f.moved = true })
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	moved, err := m.FocusPane("right")
	if err != nil || !moved {
		t.Fatalf("FocusPane = %v, %v", moved, err)
	}
	wantRequests(t, f, `pane.focus {"direction":"right","pane":"p1"}`)

	outside := openDevtools(t, f, inTerminal, "p1", Deps{})
	if _, err := outside.FocusPane("left"); err == nil {
		t.Fatal("FocusPane outside a pane did not fail")
	}
	if got := f.Requests(); len(got) != 1 {
		t.Fatalf("FocusPane outside a pane sent %q", got[1:])
	}
}

func TestDevtoolsJumpShowsThePaneOfTheAgent(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	if err := m.Jump(hub.Item{Kind: hub.KindAgent, SessionID: "s2", Tab: "t2", Pane: "p2"}); err != nil {
		t.Fatal(err)
	}
	wantRequests(t, f, `ui.switch {"pane":"p2","session":"s2","tab":"t2"}`)
}

// launchID is the id of the conversation the launch tests open, and
// launchState the state directory of devtools ai of their caller, which
// their servers announce unless a test says otherwise.
const (
	launchID    = "0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"
	launchState = "/home/me/.local/state/devtools/ai"
)

func TestAnOlderServerWithoutAiLaunchIsRefusedBeforeAnythingIsSent(t *testing.T) {
	for _, c := range []mux.Context{inDevtools, inTerminal} {
		t.Run(whereName(c.Where), func(t *testing.T) {
			f := newFakeServer(t, paneSnapshot) // its welcome announces nothing
			m := openDevtools(t, f, c, "p1", Deps{})
			if !m.Caps().Has(mux.CapAILaunch) {
				t.Fatal("the devtools backend lacks ai-launch in its static set")
			}
			for _, call := range []struct {
				name string
				do   func() error
			}{
				{"CanLaunch", func() error { return m.CanLaunch(t.Context(), launchState) }},
				{"Launch", func() error {
					pane, err := m.Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, launchState)
					if pane != "" {
						t.Errorf("a refused Launch returned the pane %q", pane)
					}
					return err
				}},
			} {
				u, ok := errAs[*mux.ErrUnsupported](call.do())
				if !ok || u.Backend != mux.Devtools || u.Capability != mux.CapAILaunch {
					t.Fatalf("%s against an older server = %v, want *ErrUnsupported{devtools, ai-launch}", call.name, u)
				}
			}
			// Each said its hello, claiming ai-launch, and sent nothing.
			hellos := f.Hellos()
			if len(hellos) != 2 {
				t.Fatalf("%d hellos, want 2", len(hellos))
			}
			for _, h := range hellos {
				if !slices.Contains(h.Caps, proto.CapAILaunch) || h.Kind != proto.KindOneshot {
					t.Fatalf("the hello was %+v, want a one-shot claiming ai-launch", h)
				}
			}
			wantRequests(t, f)
		})
	}
}

func TestLaunchSendsAiLaunchWithTheCallersPaneAndReturnsThePane(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	f.set(func(f *fakeServer) { f.caps, f.launched, f.aiState = []string{proto.CapAILaunch}, "p7", launchState })

	// Inside a devtools pane: the hello and the request name the pane,
	// and the placement goes as asked.
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	if err := m.CanLaunch(t.Context(), launchState); err != nil {
		t.Fatalf("CanLaunch = %v", err)
	}
	for _, where := range []mux.Placement{mux.PlacementTab, mux.PlacementSplit} {
		pane, err := m.Launch(t.Context(), "/work/proj/feat", launchID, where, launchState)
		if err != nil || pane != "p7" {
			t.Fatalf("Launch(%s) = %q, %v; want p7", where, pane, err)
		}
	}
	for i, h := range f.Hellos() {
		if h.Pane != "p1" || len(h.Ancestors) == 0 || !slices.Contains(h.Caps, proto.CapAILaunch) {
			t.Fatalf("hello %d was %+v, want the pane p1 with the ancestors, claiming ai-launch", i+1, h)
		}
	}
	wantRequests(t, f,
		`ai.launch {"conversation":"`+launchID+`","dir":"/work/proj/feat","pane":"p1","placement":"tab"}`,
		`ai.launch {"conversation":"`+launchID+`","dir":"/work/proj/feat","pane":"p1","placement":"split"}`,
	)

	// Outside a pane there is no pane to name or to split: a tab in the
	// session of dir.
	g := newFakeServer(t, paneSnapshot)
	g.set(func(f *fakeServer) { f.caps, f.aiState = []string{proto.CapAILaunch}, launchState })
	out := openDevtools(t, g, inTerminal, "p1", Deps{})
	if pane, err := out.Launch(t.Context(), "/work/proj/main", launchID, mux.PlacementSplit, launchState); err != nil || pane != "p9" {
		t.Fatalf("Launch outside a pane = %q, %v; want p9", pane, err)
	}
	if h := g.Hellos(); len(h) != 1 || h[0].Pane != "" {
		t.Fatalf("the hellos outside a pane were %+v", h)
	}
	wantRequests(t, g, `ai.launch {"conversation":"`+launchID+`","dir":"/work/proj/main","placement":"tab"}`)

	// A pane the server does not take as the caller's: the hello is said
	// again without it, and the conversation opens in a tab.
	r := newFakeServer(t, paneSnapshot)
	r.set(func(f *fakeServer) {
		f.caps, f.refuse, f.aiState = []string{proto.CapAILaunch}, proto.CodeNoPane, launchState
	})
	refused := openDevtools(t, r, inDevtools, "p1", Deps{})
	if pane, err := refused.Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementSplit, launchState); err != nil || pane != "p9" {
		t.Fatalf("Launch from a refused pane = %q, %v; want p9", pane, err)
	}
	wantRequests(t, r, `ai.launch {"conversation":"`+launchID+`","dir":"/work/proj/feat","placement":"tab"}`)
}

func TestAServerOfAnotherStateDirectoryIsRefusedBeforeAnythingIsSent(t *testing.T) {
	// The caller keeps its conversations, and the spec it is about to
	// write, in launchState; a server whose launched panes look elsewhere
	// (DEVTOOLS_AI_STATE of the service, another XDG_STATE_HOME), or that
	// does not say where, would start a host that never finds them.
	for _, state := range []string{"/home/me/elsewhere/ai", ""} {
		f := newFakeServer(t, paneSnapshot)
		f.set(func(f *fakeServer) { f.caps, f.launched, f.aiState = []string{proto.CapAILaunch}, "p7", state })
		m := openDevtools(t, f, inDevtools, "p1", Deps{})
		if u, ok := errAs[*mux.ErrUnsupported](m.CanLaunch(t.Context(), launchState)); !ok || u.Capability != mux.CapAILaunch {
			t.Fatalf("CanLaunch against a server of %q = %v, want *ErrUnsupported", state, u)
		}
		pane, err := m.Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, launchState)
		if u, ok := errAs[*mux.ErrUnsupported](err); !ok || pane != "" || u.Capability != mux.CapAILaunch {
			t.Fatalf("Launch against a server of %q = %q, %v; want *ErrUnsupported", state, pane, err)
		}
		wantRequests(t, f)
	}

	// Two names of one directory are the same state directory.
	tmp := testkit.ShortTempDir(t)
	real := filepath.Join(tmp, "state", "ai")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(filepath.Join(tmp, "state"), link); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer(t, paneSnapshot)
	f.set(func(f *fakeServer) { f.caps, f.launched, f.aiState = []string{proto.CapAILaunch}, "p7", real })
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	if err := m.CanLaunch(t.Context(), filepath.Join(link, "ai")); err != nil {
		t.Fatalf("CanLaunch through a link to the server's state directory = %v", err)
	}
}

func TestALaunchCanceledWhileTheServerHoldsTheWelcomeSendsNoRequest(t *testing.T) {
	// The spawn's tool call is canceled while the server has the hello and
	// has not answered it yet. The welcome that comes afterwards must not
	// lead to an ai.launch: the spawner has given up and removes the spec,
	// and a pane opened now would run a host that finds nothing to start.
	f := newFakeServer(t, paneSnapshot)
	hold := make(chan struct{})
	f.set(func(f *fakeServer) {
		f.caps, f.launched, f.aiState, f.hold = []string{proto.CapAILaunch}, "p7", launchState, hold
	})
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	ctx, cancel := context.WithCancel(t.Context())
	type result struct {
		pane string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		pane, err := m.Launch(ctx, "/work/proj/feat", launchID, mux.PlacementTab, launchState)
		done <- result{pane, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.Hellos()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the launch said no hello")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	close(hold)
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the canceled launch did not return")
	}
	if !errors.Is(r.err, context.Canceled) || r.pane != "" {
		t.Fatalf("the canceled Launch = %q, %v; want context.Canceled and no pane", r.pane, r.err)
	}
	// Give a request that was sent all the same the time to arrive.
	time.Sleep(100 * time.Millisecond)
	wantRequests(t, f)

	// A ctx that has ended already says no hello at all.
	if _, err := m.Launch(ctx, "/work/proj/feat", launchID, mux.PlacementTab, launchState); !errors.Is(err, context.Canceled) {
		t.Fatalf("Launch with an ended ctx = %v, want context.Canceled", err)
	}
	if n := len(f.Hellos()); n != 1 {
		t.Fatalf("%d hellos, want the first launch's alone", n)
	}
	wantRequests(t, f)
}

func TestLaunchCarriesThePathOfTheCallerAndNothingElseOfItsEnvironment(t *testing.T) {
	f := newFakeServer(t, paneSnapshot)
	f.set(func(f *fakeServer) { f.caps, f.launched, f.aiState = []string{proto.CapAILaunch}, "p7", launchState })
	const path = "/Users/me/.local/bin:/etc/profiles/per-user/me/bin:/usr/bin:/bin"
	m := openDevtools(t, f, inDevtools, "p1", Deps{Env: []string{"PATH=" + path, "ANTHROPIC_API_KEY=secret", "HOME=/Users/me"}})
	if pane, err := m.Launch(t.Context(), "/work/proj/feat", launchID, mux.PlacementTab, launchState); err != nil || pane != "p7" {
		t.Fatalf("Launch = %q, %v; want p7", pane, err)
	}
	wantRequests(t, f, `ai.launch {"conversation":"`+launchID+`","dir":"/work/proj/feat","pane":"p1","path":"`+path+`","placement":"tab"}`)
}

func TestALaunchIntoAWorktreeAsksTheServerWithoutThePane(t *testing.T) {
	// A conversation spawned into another worktree opens in a tab of that
	// worktree's session, not beside the caller: from a pane the hello
	// still names it, but the request names none, so the server opens the
	// tab in the session of dir, opening one when there is none.
	f := newFakeServer(t, paneSnapshot)
	f.set(func(f *fakeServer) { f.caps, f.launched, f.aiState = []string{proto.CapAILaunch}, "p7", launchState })
	m := openDevtools(t, f, inDevtools, "p1", Deps{})
	const dir = "/work/proj/spawn-review"
	if pane, err := m.Launch(t.Context(), dir, launchID, mux.PlacementWorktree, launchState); err != nil || pane != "p7" {
		t.Fatalf("Launch into a worktree = %q, %v; want p7", pane, err)
	}
	if h := f.Hellos(); len(h) != 1 || h[0].Pane != "p1" {
		t.Fatalf("the hellos were %+v, want one naming the pane p1", h)
	}
	wantRequests(t, f, `ai.launch {"conversation":"`+launchID+`","dir":"`+dir+`","placement":"tab"}`)

	// Outside a pane it is the same request.
	g := newFakeServer(t, paneSnapshot)
	g.set(func(f *fakeServer) { f.caps, f.aiState = []string{proto.CapAILaunch}, launchState })
	out := openDevtools(t, g, inTerminal, "p1", Deps{})
	if pane, err := out.Launch(t.Context(), dir, launchID, mux.PlacementWorktree, launchState); err != nil || pane != "p9" {
		t.Fatalf("Launch into a worktree outside a pane = %q, %v; want p9", pane, err)
	}
	wantRequests(t, g, `ai.launch {"conversation":"`+launchID+`","dir":"`+dir+`","placement":"tab"}`)
}
