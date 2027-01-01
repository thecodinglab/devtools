package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/agent"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
	"devtools/internal/vt"
)

// aiConv is a conversation id of devtools ai: a version 4 UUID in lower
// case.
const aiConv = "6f1c2b9e-3d4a-4f5b-8c6d-7e8f9a0b1c2d"

// aiGroup is the foreground group of a pane that runs the host of devtools
// ai with args: the host alone, as the leader of group pgid. Its harness
// runs in a session of its own and is never part of it.
func aiGroup(pgid int, args ...string) []platform.Proc {
	return []platform.Proc{{Pid: pgid, PPid: pgid - 1, Pgid: pgid, Name: "devtools", Args: append([]string{"devtools", "ai"}, args...)}}
}

// runAI puts devtools ai into the foreground of pane p as the leader of
// process group pgid and waits until w's state holds the agent.
func runAI(t *testing.T, ts *testServer, w *prototest.Client, p string, pgid int, args ...string) *fakePane {
	t.Helper()
	f := ts.pane(p)
	setProcs(t, append(aiGroup(pgid, args...), group(f.Info().Shell, "zsh")...)...)
	f.setFg(pgid)
	w.WaitState("the pane runs devtools ai", func(st proto.State) bool { return st.Agents[p].Kind == proto.AgentAI })
	return f
}

// writeAIRun writes the run file of the host with this pid into the state
// directory of devtools ai of ts, <state>/ai/run/<pid>.json, in the shape
// internal/ai/store writes, with the start time the fake table gives the
// pid (fakeStart).
func writeAIRun(t *testing.T, ts *testServer, pid int, id string) {
	t.Helper()
	start, _ := fakeStart(pid)
	writeAIRunAt(t, filepath.Join(ts.state, "ai"), pid, start, id)
}

// writeAIRunAt writes the run file of the host with pid and start time
// start into the state directory dir of devtools ai.
func writeAIRunAt(t *testing.T, dir string, pid int, start int64, id string) {
	t.Helper()
	run := mkdir(t, filepath.Join(dir, "run"))
	body := `{"id":"` + id + `","key":"abcdefghijkl","gen":1,"socket":"","host_start":` + strconv.FormatInt(start, 10) + `,"harness_pid":0,"harness_start":0,"harness_argv":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(run, strconv.Itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitSavedAI waits until state.json resumes the conversation id of
// devtools ai in pane p, or nothing when id is "".
func waitSavedAI(t *testing.T, ts *testServer, p, id string) {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, "state.json resumes the ai conversation "+strconv.Quote(id)+" in "+p, func() bool {
		r := savedResume(t, ts, p)
		if id == "" {
			return r == nil
		}
		return r != nil && r.Kind == string(agent.AI) && r.ID == id
	})
}

func TestAnAiReportArrivesBeforeTheFirstPoll(t *testing.T) {
	ts := agentServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := claiming(ts, proto.CapAgents)
	ts.view(a, s, 80, 24)
	from := len(a.Received())

	// The view of devtools ai writes its first status with its first
	// frame, which can come before the poll that sees the process: the
	// shell is still the pane's foreground then.
	f := ts.pane(p)
	f.report(vt.AgentReport{State: "blocked", Kind: "question"})
	time.Sleep(150 * time.Millisecond) // three polls of the shell
	if _, ok := a.State().Agents[p]; ok {
		t.Fatal("a report alone made the pane an agent")
	}
	runAI(t, ts, a, p, fakePidBase+9500, "resume", aiConv)
	got := waitStatus(a, p, proto.StatusBlocked)
	if got.Kind != proto.AgentAI {
		t.Fatalf("the agent is %+v", got)
	}

	// The title of an ai pane is the conversation's: it moves nothing.
	f.setTitle("◐ fix the parser")
	f.report(vt.AgentReport{State: "working"})
	waitStatus(a, p, proto.StatusWorking)
	f.setTitle("✳ fix the parser")
	time.Sleep(agent.Debounce + 100*time.Millisecond)
	if st := a.State().Agents[p]; st.Status != proto.StatusWorking || st.Title != "✳ fix the parser" {
		t.Fatalf("after a resting title the agent is %+v", st)
	}
	ts.sync(a)
	evs := agentEvents(t, a, from)
	if len(evs) != 1 || evs[0].Kind != proto.AgentAI || evs[0].Status != proto.StatusBlocked {
		t.Fatalf("event.agent %+v, want once blocked", evs)
	}
}

// The handover hooks of the trackers on their own, on one core; the live
// upgrade of the real server, which carries them in its payload to a new
// server, is TestALiveUpgradeKeepsAnAiPaneThatNeedsTheUser of servertest.
func TestTheTrackerHandoverKeepsAnAiPaneThatNeedsYou(t *testing.T) {
	ts := agentServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := claiming(ts, proto.CapAgents)
	ts.view(a, s, 80, 24)
	f := runAI(t, ts, a, p, fakePidBase+9600)
	f.report(vt.AgentReport{State: "working"})
	waitStatus(a, p, proto.StatusWorking)
	f.report(vt.AgentReport{State: "blocked", Kind: "question"})
	before := waitStatus(a, p, proto.StatusBlocked)
	a.WaitMessage(proto.TypeEventAgent, 0)
	from := len(a.Received())

	// The old image saves the trackers; the new one starts with a set of
	// its own and installs them, as the handover of a live upgrade does
	// (upgrade.go, adopt.go).
	var name string
	var data json.RawMessage
	var err error
	ts.do(func(c *core) { name, data, err = agentObserver{}.SaveHandover(c) })
	if err != nil {
		t.Fatal(err)
	}
	ts.do(func(c *core) {
		st := stateOf(c)
		st.agents = agent.NewSet(agentClock)
		apply, stageErr := agentObserver{}.StageHandover(c, name, data)
		if stageErr != nil {
			err = stageErr
			return
		}
		apply()
	})
	if err != nil {
		t.Fatalf("the trackers of an ai pane did not survive the handover: %v", err)
	}
	ts.do(func(c *core) {
		if st := stateOf(c).agents.All()[p]; st.Kind != agent.AI || st.Status != agent.Blocked {
			err = fmt.Errorf("the imported tracker is %+v", st)
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	// The polls of the new image find the same host: it still needs the
	// user, its time did not move and no bell rings again.
	time.Sleep(300 * time.Millisecond) // six polls
	if got := a.State().Agents[p]; got != before {
		t.Fatalf("after the upgrade the agent is %+v, was %+v", got, before)
	}
	ts.sync(a)
	if evs := agentEvents(t, a, from); len(evs) != 0 {
		t.Fatalf("the upgrade sent event.agent %+v", evs)
	}
	// Its next report is taken as before the upgrade.
	f.report(vt.AgentReport{State: "working"})
	waitStatus(a, p, proto.StatusWorking)
}

func TestAColdRestartBeforeTheFirstResumeLookupStillResumes(t *testing.T) {
	shortGrace(t, 10*time.Second)
	ts := agentServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	pgid := fakePidBase + 9700
	writeAIRun(t, ts, pgid, aiConv)
	runAI(t, ts, a, p, pgid, "fix the parser")
	waitSavedAI(t, ts, p, aiConv)

	restart := func(prev *testServer) *testServer {
		t.Helper()
		prev.s.Shutdown() // the stop saves the state
		next := newTestServer(t, func(o *Options) { o.StateDir = prev.state; o.ProcInterval = 50 * time.Millisecond })
		next.state = prev.state
		return next
	}
	want := []string{"/bin/sh", "-i", "-c", "devtools ai resume " + aiConv + " || true; exec /bin/sh -l"}

	// The first restart starts the pane with the resume of the
	// conversation. Its host has not written its run file yet (it waits up
	// to two seconds for the old host, which got only SIGHUP, to stop), so
	// the first lookup finds nothing.
	setProcs(t)
	next := restart(ts)
	b := next.interactive()
	next.view(b, s, 80, 24)
	if f := next.pane(p); !slices.Equal(f.o.Argv, want) || f.o.Arg0 != "-sh" {
		t.Fatalf("the restored pane runs %q as %q, want %q as -sh", f.o.Argv, f.o.Arg0, want)
	}
	runAI(t, next, b, p, pgid+1, "resume", aiConv)
	time.Sleep(200 * time.Millisecond) // lookups that find no run file
	waitSavedAI(t, next, p, aiConv)

	// A second cold restart before any lookup found the resumed host: the
	// record handed to the start is still saved, and the pane resumes the
	// same conversation again.
	setProcs(t)
	third := restart(next)
	c3 := third.interactive()
	third.view(c3, s, 80, 24)
	if f := third.pane(p); !slices.Equal(f.o.Argv, want) {
		t.Fatalf("after the second restart the pane runs %q, want %q", f.o.Argv, want)
	}
	// Once the resumed host writes its run file the record is its own and
	// the grace does not drop it.
	writeAIRun(t, third, pgid+2, aiConv)
	runAI(t, third, c3, p, pgid+2, "resume", aiConv)
	waitSavedAI(t, third, p, aiConv)
	third.do(func(c *core) {
		if w := stateOf(c).resumes[p]; w == nil || !w.recorded || w.id != aiConv || w.pid != pgid+2 {
			t.Errorf("the pane's watch is %+v", w)
		}
	})
}

// A conversation opened just before a cold restart: the first poll that
// saw its host came before the host wrote its run file, so that lookup
// found nothing and the next is resumeRefresh away. The stop looks again
// before it saves, and the pane comes back with the conversation.
func TestAConversationOpenedJustBeforeAColdRestartIsResumed(t *testing.T) {
	ts := agentServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	pgid := fakePidBase + 9800
	runAI(t, ts, a, p, pgid, "fix the parser")
	testkit.Eventually(t, 5*time.Second, "the first lookup found nothing", func() bool {
		missed := false
		ts.do(func(c *core) {
			w := stateOf(c).resumes[p]
			missed = w != nil && !w.at.IsZero() && !w.running && !w.recorded
		})
		return missed
	})
	writeAIRun(t, ts, pgid, aiConv)
	ts.s.Shutdown() // well within resumeRefresh of the first lookup
	if r := savedResume(t, ts, p); r == nil || r.Kind != string(agent.AI) || r.ID != aiConv {
		t.Fatalf("the stop saved the resume %+v, want the ai conversation %s", r, aiConv)
	}

	setProcs(t)
	next := newTestServer(t, func(o *Options) { o.StateDir = ts.state; o.ProcInterval = 50 * time.Millisecond })
	next.state = ts.state
	b := next.interactive()
	next.view(b, s, 80, 24)
	want := []string{"/bin/sh", "-i", "-c", "devtools ai resume " + aiConv + " || true; exec /bin/sh -l"}
	if f := next.pane(p); !slices.Equal(f.o.Argv, want) {
		t.Fatalf("the restored pane runs %q, want %q", f.o.Argv, want)
	}
}

// DEVTOOLS_AI_STATE set empty is unset, to the server as to the hosts
// (store.Resolve): the panes get the ai directory of the server's state
// directory, where their hosts keep their run files, and the server finds
// them there.
func TestAnEmptyDevtoolsAiStateIsTheServersOwn(t *testing.T) {
	ts := newTestServer(t, func(o *Options) {
		o.ProcInterval = 50 * time.Millisecond
		o.Env = append(o.Env, proto.EnvAIState+"=")
	})
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	want := proto.EnvAIState + "=" + filepath.Join(ts.state, "ai")
	var got []string
	for _, kv := range ts.pane(p).o.Env {
		if strings.HasPrefix(kv, proto.EnvAIState+"=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("the pane's environment has %q, want %q", got, want)
	}
	pgid := fakePidBase + 9900
	writeAIRun(t, ts, pgid, aiConv)
	runAI(t, ts, a, p, pgid, "fix the parser")
	waitSavedAI(t, ts, p, aiConv)
}

func TestTheServerFindsTheRunFilesOfItsAiHosts(t *testing.T) {
	for name, c := range map[string]struct {
		o    Options
		want string
	}{
		"the state directory":          {Options{StateDir: "/s/devtools"}, "/s/devtools/ai"},
		"DEVTOOLS_AI_STATE":            {Options{StateDir: "/s/devtools", Env: []string{"HOME=/h", proto.EnvAIState + "=/elsewhere/ai/"}}, "/elsewhere/ai"},
		"a relative DEVTOOLS_AI_STATE": {Options{StateDir: "/s/devtools", Env: []string{proto.EnvAIState + "=ai"}}, ""},
		"an empty DEVTOOLS_AI_STATE":   {Options{StateDir: "/s/devtools", Env: []string{proto.EnvAIState + "=/x", proto.EnvAIState + "="}}, "/s/devtools/ai"},
		"no state directory":           {Options{}, ""},
	} {
		if got := aiStateDir(c.o); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestAPaneGetsTheStateDirectoryOfDevtoolsAiOfItsServer(t *testing.T) {
	ts := newTestServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	ts.view(a, s, 80, 24)
	want := proto.EnvAIState + "=" + filepath.Join(ts.state, "ai")
	var got []string
	for _, kv := range ts.pane(p).o.Env {
		if strings.HasPrefix(kv, proto.EnvAIState+"=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("the pane's environment has %q, want %q", got, want)
	}
	if env := withAIState([]string{"HOME=/h", proto.EnvAIState + "=/other"}, "/s/ai"); !slices.Equal(env, []string{"HOME=/h", proto.EnvAIState + "=/s/ai"}) {
		t.Fatalf("withAIState replaced nothing: %q", env)
	}
	if env := withAIState([]string{"HOME=/h"}, ""); !slices.Equal(env, []string{"HOME=/h"}) {
		t.Fatalf("withAIState without a directory: %q", env)
	}
}

// writeAIView writes the view file of the process pid, as a devtools ai does
// that shows a conversation whose host is another process.
func writeAIView(t *testing.T, ts *testServer, pid int, id string) {
	t.Helper()
	start, _ := fakeStart(pid)
	body := `{"id":"` + id + `","start":` + strconv.FormatInt(start, 10) + `}` + "\n"
	dir := mkdir(t, filepath.Join(ts.state, "ai", "views"))
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// aiReport is the OSC 7501 report of a host of devtools ai.
func aiReport(state string) vt.AgentReport { return vt.AgentReport{State: state, Kind: "ai"} }
