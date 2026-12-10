package server

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"devtools/internal/agent"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/session"
	"devtools/internal/testkit"
)

// fakeImage writes an executable file under dir that stands for the
// running image of a server (a fake pane never runs it) and returns its
// identity, as boot takes Options.Self.
func fakeImage(t *testing.T, dir string) platform.Identity {
	t.Helper()
	exe := filepath.Join(mkdir(t, filepath.Join(dir, "store", "x-devtools", "bin")), "devtools")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := platform.FileIdentity(exe)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// launchServer is a server that knows its running image, was started
// through a profile's link that points nowhere by now, and has a
// configured shell, which a launched pane must not run.
func launchServer(t *testing.T) *testServer {
	t.Helper()
	tmp := testkit.ShortTempDir(t)
	self := fakeImage(t, tmp)
	return newTestServer(t, func(o *Options) {
		o.Self = self
		o.Program = filepath.Join(tmp, "profile", "bin", "devtools")
		o.Shell = []string{"/bin/configured-shell", "-l"}
	})
}

// launchExe is the program a launched pane of ts runs: the file of its
// running image.
func launchExe(ts *testServer) string { return ts.s.o.Self.Path }

// launch sends ai.launch on c and fails the test unless it is answered ok.
func launch(t *testing.T, c *prototest.Client, q proto.AILaunch) proto.AILaunchResult {
	t.Helper()
	var res proto.AILaunchResult
	if err := ok(t, c, q).Msg.Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res.Session == "" || res.Tab == "" || res.Pane == "" {
		t.Fatalf("ai.launch answered %+v", res)
	}
	return res
}

// canonical is the session key of an existing directory: on macOS the
// temporary directories are behind the link /tmp.
func canonical(t *testing.T, dir string) string {
	t.Helper()
	key, err := session.Key(dir)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// noFallbackToTheShell fails the test unless the pane object of a
// launched pane runs the conversation id as its leader, with the argument
// vector the server built and DEVTOOLS_AI_STATE of the server.
func noFallbackToTheShell(t *testing.T, ts *testServer, f *fakePane, id string) {
	t.Helper()
	if want := []string{launchExe(ts), "ai", "resume", id}; !reflect.DeepEqual(f.o.Argv, want) || f.o.Arg0 != "" {
		t.Fatalf("the launched pane runs %q as %q, want %q as itself", f.o.Argv, f.o.Arg0, want)
	}
	want := proto.EnvAIState + "=" + filepath.Join(ts.state, "ai")
	var got []string
	for _, kv := range f.o.Env {
		if strings.HasPrefix(kv, proto.EnvAIState+"=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("the launched pane's environment has %q, want %q", got, want)
	}
}

func TestTheWelcomeAnnouncesAiLaunch(t *testing.T) {
	ts := launchServer(t)
	for _, c := range []*prototest.Client{ts.interactive(), ts.oneshot()} {
		if n := countOf(c.Welcome().Caps, proto.CapAILaunch); n != 1 {
			t.Fatalf("welcome.caps %v has %s %d times, want once", c.Welcome().Caps, proto.CapAILaunch, n)
		}
	}

	// The running image is the program when the server was not told one.
	self := selfExecutable
	t.Cleanup(func() { selfExecutable = self })
	image := fakeImage(t, testkit.ShortTempDir(t)).Path
	selfExecutable = func() (string, error) { return image, nil }
	if caps := newTestServer(t).oneshot().Welcome().Caps; !slices.Contains(caps, proto.CapAILaunch) {
		t.Fatalf("a server that knows its running image does not announce ai-launch: %v", caps)
	}

	// A server that knows no program of its own neither announces nor
	// launches.
	selfExecutable = func() (string, error) { return "", errors.New("unknown") }
	none := newTestServer(t)
	c := none.oneshot()
	if slices.Contains(c.Welcome().Caps, proto.CapAILaunch) {
		t.Fatalf("welcome.caps %v has ai-launch without a program", c.Welcome().Caps)
	}
	r := c.Request(proto.AILaunch{Dir: none.dir, ID: aiConv, Placement: proto.PlacementTab})
	if r.OK || r.Code != proto.CodeUnsupported {
		t.Fatalf("ai.launch without a program answered %s %s (%s), want unsupported", r.Msg.T, r.Code, r.Text)
	}
	if snap := none.stateGet(c); len(snap.Sessions) != 0 || none.panes.started() != 0 {
		t.Fatalf("a refused launch opened %+v and started %d panes", snap.Sessions, none.panes.started())
	}
}

func TestAiLaunchRefusesAnInvalidIdAndChangesNothing(t *testing.T) {
	ts := launchServer(t)
	c := ts.interactive()
	s, _, p := ts.open(c)
	ts.view(c, s, 120, 40)
	ts.pane(p)
	before := ts.stateGet(c)
	started := ts.panes.started()
	other := mkdir(t, filepath.Join(filepath.Dir(ts.dir), "other"))
	for _, q := range []proto.AILaunch{
		{Dir: other, ID: "", Placement: proto.PlacementTab},
		{Dir: other, ID: strings.ToUpper(aiConv), Placement: proto.PlacementTab},
		{Dir: other, ID: "6f1c2b9e-3d4a-1f5b-8c6d-7e8f9a0b1c2d", Placement: proto.PlacementTab}, // version 1
		{Dir: other, ID: "6f1c2b9e3d4a4f5b8c6d7e8f9a0b1c2d", Placement: proto.PlacementTab},
		{Dir: other, ID: "../../etc/passwd", Placement: proto.PlacementTab},
		{Dir: other, ID: aiConv + "; rm -rf ~", Placement: proto.PlacementTab},
		{Dir: other, ID: "--help", Placement: proto.PlacementTab},
		{Dir: ts.dir, ID: "not-an-id", Placement: proto.PlacementTab, Pane: p},
		{Dir: ts.dir, ID: "not-an-id", Placement: proto.PlacementSplit, Pane: p},
		// What the request itself gets wrong is refused the same way.
		{Dir: other, ID: aiConv, Placement: "window"},
		{Dir: other, ID: aiConv, Placement: proto.PlacementSplit},
		{Dir: "work", ID: aiConv, Placement: proto.PlacementTab},
	} {
		r := c.Request(q)
		if r.OK || r.Code != proto.CodeInvalid || r.Text == "" {
			t.Fatalf("ai.launch %+v answered %s %s (%s), want invalid with a text", q, r.Msg.T, r.Code, r.Text)
		}
	}
	after := ts.stateGet(c)
	after.Rev = before.Rev
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused launch changed the state\n got: %+v\nwant: %+v", after, before)
	}
	if n := ts.panes.started(); n != started {
		t.Fatalf("a refused launch started %d panes", n-started)
	}
	if savedResume(t, ts, p) != nil {
		t.Fatal("a refused launch left a resume record")
	}
}

func TestAiLaunchFromAPaneOpensATabInTheSessionOfItsWorktree(t *testing.T) {
	ts := launchServer(t)
	w := ts.interactive()
	s, tab, p := ts.open(w)
	ts.view(w, s, 120, 40)
	ts.pane(p)
	from := len(w.Received())

	// The caller is a program in pane p; the conversation's directory is
	// below the worktree, and gets no session of its own.
	sub := mkdir(t, filepath.Join(ts.dir, "sub"))
	c := paneCaller(ts, p)
	res := launch(t, c, proto.AILaunch{Dir: sub, ID: aiConv, Placement: proto.PlacementTab, Pane: p})
	st := w.WaitState("the launched pane is in the state", func(st proto.State) bool { _, ok := st.Panes[res.Pane]; return ok })
	if res.Session != s || len(st.Sessions) != 1 {
		t.Fatalf("launched into %s, want the caller's session %s; sessions %+v", res.Session, s, st.Sessions)
	}
	nt := st.Tabs[res.Tab]
	if nt.Session != s || nt.Index != 2 || !reflect.DeepEqual(nt.Panes, []string{res.Pane}) {
		t.Fatalf("the new tab is %+v", nt)
	}
	if st.Sessions[s].Current != tab || st.Tabs[tab].Focused != p {
		t.Fatalf("the launch switched the window: session %+v, tab %+v", st.Sessions[s], st.Tabs[tab])
	}
	if np := st.Panes[res.Pane]; np.State != proto.PaneRunning || np.Cwd != canonical(t, sub) {
		t.Fatalf("the launched pane is %+v", np)
	}
	noFallbackToTheShell(t, ts, ts.pane(res.Pane), aiConv)
	if ms, _ := messagesOf(w, from, proto.TypeViewOK); len(ms) != 0 {
		t.Fatalf("the window got %d view.ok", len(ms))
	}

	// A caller pane that is not the connection's is no-pane, and changes
	// nothing.
	r := c.Request(proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementTab, Pane: "p99"})
	if r.OK || r.Code != proto.CodeNoPane {
		t.Fatalf("a launch from no pane answered %s %s (%s)", r.Msg.T, r.Code, r.Text)
	}
}

func TestAiLaunchSplitSplitsTheCallersPane(t *testing.T) {
	ts := launchServer(t)
	w := ts.interactive()
	s, tab, p := ts.open(w)
	ts.view(w, s, 16, 40) // room for one split side by side, not for two
	caller := ts.pane(p)
	c := paneCaller(ts, p)
	res := launch(t, c, proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementSplit, Pane: p})
	st := w.WaitState("the launched pane is in the state", func(st proto.State) bool { _, ok := st.Panes[res.Pane]; return ok })
	got := st.Tabs[tab]
	if res.Session != s || res.Tab != tab || got.Split != proto.SplitRight || !reflect.DeepEqual(got.Panes, []string{p, res.Pane}) {
		t.Fatalf("result %+v, tab %+v", res, got)
	}
	if got.Focused != p {
		t.Fatalf("the split took the focus from the caller: %+v", got)
	}
	f := ts.pane(res.Pane)
	noFallbackToTheShell(t, ts, f, aiConv)
	if size := caller.lastResize(); size != [2]int{8, 40} || f.o.Cols != 7 || f.o.Rows != 40 {
		t.Fatalf("the caller runs at %v, the launched pane started at %dx%d", size, f.o.Cols, f.o.Rows)
	}

	// Where the caller is too narrow to share its width, the pane goes
	// below it.
	res2 := launch(t, paneCaller(ts, res.Pane), proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementSplit, Pane: res.Pane})
	st = w.WaitState("the second launched pane is in the state", func(st proto.State) bool { _, ok := st.Panes[res2.Pane]; return ok })
	want := proto.Node{Split: proto.SplitRight, Nodes: []proto.Node{
		{Pane: p, Weight: 1},
		{Split: proto.SplitDown, Weight: 1, Nodes: []proto.Node{{Pane: res.Pane, Weight: 1}, {Pane: res2.Pane, Weight: 1}}},
	}}
	if got := st.Tabs[tab].Layout; !reflect.DeepEqual(got, want) {
		t.Fatalf("the second split has the layout %+v, want %+v", got, want)
	}
}

func TestAiLaunchFromAOneShotOpensADetachedSessionForTheDirectory(t *testing.T) {
	ts := launchServer(t)
	w := ts.interactive()
	s, tab, p := ts.open(w)
	ts.view(w, s, 120, 40)
	ts.pane(p)
	from := len(w.Received())
	other := mkdir(t, filepath.Join(filepath.Dir(ts.dir), "other"))

	c := ts.oneshot()
	res := launch(t, c, proto.AILaunch{Dir: other, ID: aiConv, Placement: proto.PlacementTab})
	st := w.WaitState("the launched pane is in the state", func(st proto.State) bool { _, ok := st.Panes[res.Pane]; return ok })
	sess := st.Sessions[res.Session]
	if res.Session == s || sess.Dir != canonical(t, other) || sess.Shown != 0 || sess.Current != res.Tab || len(sess.Tabs) != 1 {
		t.Fatalf("the launch opened %+v", sess)
	}
	if got := st.Tabs[res.Tab].Panes; !reflect.DeepEqual(got, []string{res.Pane}) {
		t.Fatalf("the new session's tab has the panes %v, want only the launched one", got)
	}
	if st.Panes[res.Pane].State != proto.PaneRunning {
		t.Fatalf("the launched pane is %+v", st.Panes[res.Pane])
	}
	noFallbackToTheShell(t, ts, ts.pane(res.Pane), aiConv)

	// No window switched: the window's session and tab are as they were
	// and it got no view message.
	if st.Sessions[s].Current != tab {
		t.Fatalf("the window's session is %+v", st.Sessions[s])
	}
	for _, typ := range []string{proto.TypeViewOK, proto.TypeViewEnded} {
		if ms, _ := messagesOf(w, from, typ); len(ms) != 0 {
			t.Fatalf("the window got %d %s", len(ms), typ)
		}
	}
	for _, m := range w.Received()[from:] {
		var f proto.Frame
		if m.T == proto.TypeFrame && m.Decode(&f) == nil && f.Pane == res.Pane {
			t.Fatalf("the window got a frame of the launched pane: %+v", f)
		}
	}

	// A second launch for the directory goes into the same session, in a
	// tab of its own that does not become current.
	again := launch(t, c, proto.AILaunch{Dir: other, ID: "0b5e8c4d-1a2f-4c3b-9d8e-7f6a5b4c3d2e", Placement: proto.PlacementTab})
	st = w.WaitState("the second launched pane is in the state", func(st proto.State) bool { _, ok := st.Panes[again.Pane]; return ok })
	if again.Session != res.Session || again.Tab == res.Tab || st.Sessions[res.Session].Current != res.Tab {
		t.Fatalf("the second launch: %+v; session %+v", again, st.Sessions[res.Session])
	}

	// A directory that does not exist is no-dir.
	r := c.Request(proto.AILaunch{Dir: filepath.Join(other, "gone"), ID: aiConv, Placement: proto.PlacementTab})
	if r.OK || r.Code != proto.CodeNoDir {
		t.Fatalf("a launch into a missing directory answered %s %s (%s)", r.Msg.T, r.Code, r.Text)
	}
}

func TestAiLaunchStartsThePaneAtOnceWithTheServerBuiltArgvAndAResumeRecord(t *testing.T) {
	ts := launchServer(t)
	c := ts.oneshot()
	res := launch(t, c, proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementTab})

	// The pane object exists when the answer comes: no display started it.
	f := ts.panes.get(res.Pane)
	if f == nil {
		t.Fatal("ai.launch answered before the pane was started")
	}
	if ts.panes.started() != 1 {
		t.Fatalf("%d pane objects were started, want only the launched one", ts.panes.started())
	}
	noFallbackToTheShell(t, ts, f, aiConv)
	if f.o.Dir != canonical(t, ts.dir) || f.o.Cols != 120 || f.o.Rows != 40 {
		t.Fatalf("the pane started in %s at %dx%d", f.o.Dir, f.o.Cols, f.o.Rows)
	}

	// The pane keeps the record, so a restart resumes the conversation.
	waitSavedAI(t, ts, res.Pane, aiConv)
	if r := savedResume(t, ts, res.Pane); r.Kind != string(agent.AI) {
		t.Fatalf("state.json resumes %+v", r)
	}
}

// envOf returns the values of name in env, in order.
func envOf(env []string, name string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestAiLaunchRunsTheRunningImageAndNotTheProfilesLink(t *testing.T) {
	// The profile's link points at another build by now (a switch or a
	// rollback while the server runs), which may lack `ai`: the running
	// image still answers ai.launch, so it is what a launched pane runs.
	tmp := testkit.ShortTempDir(t)
	self := fakeImage(t, filepath.Join(tmp, "running"))
	other := fakeImage(t, filepath.Join(tmp, "installed"))
	link := filepath.Join(mkdir(t, filepath.Join(tmp, "profile", "bin")), "devtools")
	if err := os.Symlink(other.Path, link); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, func(o *Options) { o.Self, o.Program = self, link })
	c := ts.oneshot()
	if !slices.Contains(c.Welcome().Caps, proto.CapAILaunch) {
		t.Fatalf("welcome.caps %v lacks ai-launch", c.Welcome().Caps)
	}
	res := launch(t, c, proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementTab})
	if argv := ts.pane(res.Pane).o.Argv; len(argv) == 0 || argv[0] != self.Path {
		t.Fatalf("the launched pane runs %q, want the running image %s", argv, self.Path)
	}

	// Once the running image is gone (its store path collected), the
	// server neither announces ai-launch nor launches, whatever the link
	// points at: the caller starts the conversation headless.
	if err := os.Remove(self.Path); err != nil {
		t.Fatal(err)
	}
	c = ts.oneshot()
	if slices.Contains(c.Welcome().Caps, proto.CapAILaunch) || c.Welcome().AIState != "" {
		t.Fatalf("a server whose image is gone announces %v and %q", c.Welcome().Caps, c.Welcome().AIState)
	}
	started := ts.panes.started()
	if r := c.Request(proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementTab}); r.OK || r.Code != proto.CodeUnsupported {
		t.Fatalf("ai.launch without the running image answered %s %s (%s), want unsupported", r.Msg.T, r.Code, r.Text)
	}
	if n := ts.panes.started(); n != started {
		t.Fatalf("a refused launch started %d panes", n-started)
	}

	// A file put in its place is not the running image either.
	if err := os.WriteFile(self.Path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if caps := ts.oneshot().Welcome().Caps; slices.Contains(caps, proto.CapAILaunch) {
		t.Fatalf("a server whose image was replaced announces %v", caps)
	}
}

func TestAiLaunchPlacesOnlyBesideThePaneTheConnectionWasAdmittedWith(t *testing.T) {
	ts := launchServer(t)
	w := ts.interactive()
	s, _, p := ts.open(w)
	ts.view(w, s, 120, 40)
	ts.pane(p)
	q := ok(t, w, proto.TabNew{Session: s})
	var nt proto.TabNewResult
	if err := q.Msg.Decode(&nt); err != nil {
		t.Fatal(err)
	}
	ts.display(s)
	ts.pane(nt.Pane)
	before := ts.stateGet(w)
	started := ts.panes.started()

	// A one-shot admitted without a pane, and one admitted with another
	// pane, name p: neither may split it or open a tab in its session.
	for _, c := range []*prototest.Client{ts.oneshot(), paneCaller(ts, nt.Pane)} {
		for _, placement := range []string{proto.PlacementTab, proto.PlacementSplit} {
			r := c.Request(proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: placement, Pane: p})
			if r.OK || r.Code != proto.CodeNoPane {
				t.Fatalf("a %s beside a pane not the connection's answered %s %s (%s), want no-pane", placement, r.Msg.T, r.Code, r.Text)
			}
		}
	}
	after := ts.stateGet(w)
	after.Rev = before.Rev
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused launch changed the state\n got: %+v\nwant: %+v", after, before)
	}
	if n := ts.panes.started(); n != started {
		t.Fatalf("a refused launch started %d panes", n-started)
	}

	// The same caller without a pane gets a tab in the session of its
	// directory, as from outside devtools.
	other := mkdir(t, filepath.Join(filepath.Dir(ts.dir), "other"))
	res := launch(t, ts.oneshot(), proto.AILaunch{Dir: other, ID: aiConv, Placement: proto.PlacementTab})
	if res.Session == s {
		t.Fatalf("a launch without a pane went into the session %s of a pane", s)
	}
}

func TestTheWelcomeSaysTheStateDirectoryOfLaunchedPanes(t *testing.T) {
	ts := launchServer(t)
	if got, want := ts.oneshot().Welcome().AIState, filepath.Join(ts.state, "ai"); got != want {
		t.Fatalf("welcome.ai_state = %q, want %q", got, want)
	}

	// DEVTOOLS_AI_STATE of the service decides it for the panes, and so
	// for the welcome.
	tmp := testkit.ShortTempDir(t)
	store := filepath.Join(tmp, "elsewhere", "ai")
	self := fakeImage(t, tmp)
	env := func(v string) func(*Options) {
		return func(o *Options) {
			o.Self = self
			o.Env = append(o.Env, proto.EnvAIState+"="+v)
		}
	}
	moved := newTestServer(t, env(store))
	c := moved.oneshot()
	if got := c.Welcome().AIState; got != store || !slices.Contains(c.Welcome().Caps, proto.CapAILaunch) {
		t.Fatalf("welcome %+v, want ai-launch and ai_state %q", c.Welcome(), store)
	}
	res := launch(t, c, proto.AILaunch{Dir: moved.dir, ID: aiConv, Placement: proto.PlacementTab})
	if got := envOf(moved.pane(res.Pane).o.Env, proto.EnvAIState); !slices.Equal(got, []string{store}) {
		t.Fatalf("the launched pane has %s %q, want %q", proto.EnvAIState, got, store)
	}

	// A server whose hosts would run nowhere it looks (a relative
	// DEVTOOLS_AI_STATE) knows no state directory, and does not launch.
	none := newTestServer(t, env("relative/ai"))
	c = none.oneshot()
	if slices.Contains(c.Welcome().Caps, proto.CapAILaunch) || c.Welcome().AIState != "" {
		t.Fatalf("a server without a state directory of devtools ai welcomes with %+v", c.Welcome())
	}
	if r := c.Request(proto.AILaunch{Dir: none.dir, ID: aiConv, Placement: proto.PlacementTab}); r.OK || r.Code != proto.CodeUnsupported {
		t.Fatalf("ai.launch without a state directory answered %s %s (%s), want unsupported", r.Msg.T, r.Code, r.Text)
	}
}

func TestAiLaunchGivesThePaneTheCallersPath(t *testing.T) {
	ts := launchServer(t)
	served := envOf(paneEnv(ts.s.o.Env, nil, "p0", ts.socket), "PATH") // what every pane gets
	c := ts.oneshot()

	// The caller's PATH, with the directory its harness is in, replaces
	// the service's in the launched pane, and nothing else of the caller
	// comes along.
	const path = "/Users/me/.local/bin:/etc/profiles/per-user/me/bin:/usr/bin:/bin"
	res := launch(t, c, proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementTab, Path: path})
	f := ts.pane(res.Pane)
	if got := envOf(f.o.Env, "PATH"); !slices.Equal(got, []string{path}) {
		t.Fatalf("the launched pane has PATH %q, want the caller's %q", got, path)
	}
	noFallbackToTheShell(t, ts, f, aiConv)

	// Without one the pane has the PATH of every pane.
	res = launch(t, c, proto.AILaunch{Dir: ts.dir, ID: aiConv, Placement: proto.PlacementTab})
	if got := envOf(ts.pane(res.Pane).o.Env, "PATH"); !slices.Equal(got, served) {
		t.Fatalf("a launch without a path has PATH %q, want the service's %q", got, served)
	}

	// The PATH is the launched pane's only: a pane opened afterwards has
	// the service's.
	tn := ok(t, ts.interactive(), proto.TabNew{Session: res.Session})
	var nt proto.TabNewResult
	if err := tn.Msg.Decode(&nt); err != nil {
		t.Fatal(err)
	}
	ts.display(res.Session)
	if got := envOf(ts.pane(nt.Pane).o.Env, "PATH"); slices.Contains(got, path) {
		t.Fatalf("a later pane has the caller's PATH %q", got)
	}
}
