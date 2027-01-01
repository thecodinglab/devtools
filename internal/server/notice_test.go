package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
	"devtools/internal/vt"
)

// fakePush is a PushRunner that notes its jobs and answers as told.
type fakePush struct {
	mu      sync.Mutex
	jobs    []proto.PushJob
	running int
	most    int
	hold    chan struct{} // while set, a program waits for it to close, or for its context
	res     proto.PushResult
	err     error
}

func newFakePush() *fakePush { return &fakePush{res: proto.PushResult{Sent: 1}} }

func (p *fakePush) run(ctx context.Context, job proto.PushJob) (proto.PushResult, error) {
	p.mu.Lock()
	p.jobs = append(p.jobs, job)
	p.running++
	p.most = max(p.most, p.running)
	hold, res, err := p.hold, p.res, p.err
	p.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	p.mu.Lock()
	p.running--
	p.mu.Unlock()
	return res, err
}

func (p *fakePush) option(o *Options) { o.Push = p.run }

func (p *fakePush) set(hold chan struct{}, res proto.PushResult, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hold, p.res, p.err = hold, res, err
}

func (p *fakePush) list() []proto.PushJob {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.jobs)
}

// ids is the notices of the jobs so far, in their order.
func (p *fakePush) ids() []string {
	var out []string
	for _, j := range p.list() {
		out = append(out, j.Notice)
	}
	return out
}

func (p *fakePush) wait(t *testing.T, n int) []proto.PushJob {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, strconv.Itoa(n)+" pushes", func() bool { return len(p.list()) >= n })
	return p.list()
}

// pushTimes sets the times of the rules for one test.
func pushTimes(t *testing.T, recent, wait time.Duration) {
	t.Helper()
	r, w := deskRecent, deskWait
	deskRecent, deskWait = recent, wait
	t.Cleanup(func() { deskRecent, deskWait = r, w })
}

func writeWanted(t *testing.T, state string, w proto.PushWanted) {
	t.Helper()
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	writeWantedText(t, state, string(b))
}

func writeWantedText(t *testing.T, state, text string) {
	t.Helper()
	dir := mkdir(t, filepath.Join(state, proto.PhoneDirName))
	if err := os.WriteFile(filepath.Join(dir, proto.PushWantedName), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// quiet waits until every notice is decided and every program ended.
func (ts *testServer) quiet() {
	ts.t.Helper()
	testkit.Eventually(ts.t, 5*time.Second, "the notices are decided", func() bool {
		idle := false
		ts.do(func(c *core) {
			idle = len(c.notices.open) == 0 && !c.notices.reading && len(c.notices.readers) == 0 &&
				len(c.pushes.queue) == 0 && len(c.pushes.running) == 0
		})
		return idle
	})
}

func noticeOf(conv, event, id string) proto.AIHostNotice {
	n := proto.AIHostNotice{
		Conversation: conv, Event: event, Notice: id, At: time.Now().UnixMilli(),
		Title: "fix the flaky test", Cwd: "/home/me/dev", Harness: proto.AIHarnessClaude,
	}
	if event != proto.NoticeQuestion {
		n.Turn = "turn-1"
	}
	return n
}

func tell(t *testing.T, c *prototest.Client, n proto.AIHostNotice) bool {
	t.Helper()
	var res proto.AIHostNoticeResult
	if err := ok(t, c, n).Msg.Decode(&res); err != nil {
		t.Fatal(err)
	}
	return res.Known
}

func TestANoticeIsPushedOnce(t *testing.T) {
	p := newFakePush()
	ts := newTestServer(t, p.option)
	writeWanted(t, ts.state, proto.PushWanted{Notify: true, Follow: []string{hostID(2)}})
	c := ts.oneshot()
	if !slices.Contains(c.Welcome().Caps, proto.CapAINotices) {
		t.Fatalf("welcome.caps %v lacks %s", c.Welcome().Caps, proto.CapAINotices)
	}
	q := noticeOf(aiConv, proto.NoticeQuestion, "q-1")
	if tell(t, c, q) {
		t.Fatal("a new notice was known")
	}
	job := p.wait(t, 1)[0]
	want := proto.PushJob{
		Kind: proto.PushNotice, Event: proto.NoticeQuestion, Notice: "q-1", Conversation: aiConv, Agent: proto.AgentAI,
		Status: proto.StatusBlocked, Since: q.At, Title: q.Title, Cwd: q.Cwd, At: q.At, Waits: 1,
	}
	if job != want {
		t.Fatalf("the job is %+v,\nwant %+v", job, want)
	}
	// A host that connects again reports it again.
	q.Again = true
	if !tell(t, ts.oneshot(), q) || !tell(t, c, q) {
		t.Fatal("a repeated notice was not known")
	}
	// A failure is told as a question is, a done of a followed conversation
	// alone, and none of a spawned one.
	tell(t, c, noticeOf(hostID(1), proto.NoticeFailed, "t-1"))
	tell(t, c, noticeOf(hostID(1), proto.NoticeDone, "t-2"))
	tell(t, c, noticeOf(hostID(2), proto.NoticeDone, "t-3"))
	child := noticeOf(hostID(2), proto.NoticeDone, "t-4")
	child.Spawned = true
	tell(t, c, child)
	child = noticeOf(hostID(3), proto.NoticeQuestion, "q-2")
	child.Spawned = true
	tell(t, c, child)
	ts.quiet()
	ids := p.ids()
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"q-1", "q-2", "t-1", "t-3"}) {
		t.Fatalf("the pushes %v", ids)
	}
	for _, j := range p.list() {
		if j.Notice == "t-3" && (j.Turn != "turn-1" || j.Status != proto.StatusDone) {
			t.Fatalf("the job of a done is %+v", j)
		}
	}
}

func TestNothingIsRunWhileNoDeviceWantsIt(t *testing.T) {
	for name, write := range map[string]func(state string){
		"no file":   func(string) {},
		"off":       func(s string) { writeWanted(t, s, proto.PushWanted{Follow: []string{aiConv}}) },
		"no JSON":   func(s string) { writeWantedText(t, s, `{"notify":tr`) },
		"too large": func(s string) { writeWantedText(t, s, `{"notify":true}`+strings.Repeat(" ", proto.MaxPushWanted)) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newFakePush()
			ts := newTestServer(t, p.option)
			write(ts.state)
			c := ts.oneshot()
			for i, e := range []string{proto.NoticeQuestion, proto.NoticeFailed, proto.NoticeDone} {
				tell(t, c, noticeOf(aiConv, e, "n-"+strconv.Itoa(i)))
			}
			ts.quiet()
			if jobs := p.list(); len(jobs) != 0 {
				t.Fatalf("the pushes %+v", jobs)
			}
		})
	}
}

// No device takes notifications here: the activity rings by itself for a
// question and a failure, and shows a done without a notice.
func TestAQuestionAndAFailureAreToldToTheLiveActivityOfTheirConversationAlone(t *testing.T) {
	p := newFakePush()
	ts := newTestServer(t, p.option)
	writeWanted(t, ts.state, proto.PushWanted{Activities: []string{aiConv}})
	c := ts.oneshot()
	tell(t, c, noticeOf(aiConv, proto.NoticeQuestion, "q-1"))
	tell(t, c, noticeOf(hostID(1), proto.NoticeQuestion, "q-2"))
	tell(t, c, noticeOf(aiConv, proto.NoticeFailed, "t-1"))
	tell(t, c, noticeOf(hostID(1), proto.NoticeFailed, "t-2"))
	tell(t, c, noticeOf(aiConv, proto.NoticeDone, "t-3"))
	ts.quiet()
	if ids := p.ids(); !slices.Equal(ids, []string{"q-1", "t-1"}) {
		t.Fatalf("the pushes %v", ids)
	}
}

func TestNoticesThatAreRefused(t *testing.T) {
	p := newFakePush()
	ts := newTestServer(t, p.option)
	good := noticeOf(aiConv, proto.NoticeQuestion, "q-1")
	refused := func(what string, c *prototest.Client, n proto.AIHostNotice, code string) {
		t.Helper()
		if r := c.Request(n); r.OK || r.Code != code {
			t.Errorf("%s: %+v, want %s", what, r, code)
		}
	}
	h := prototest.Oneshot("")
	h.Remote = true
	refused("over a bridge", prototest.Dial(t, ts.socket, h), good, proto.CodeInvalid)
	refused("of a window", ts.interactive(), good, proto.CodeInvalid)
	c := ts.oneshot()
	bad := good
	bad.Event = "progress"
	refused("another event", c, bad, proto.CodeInvalid)
	bad = good
	bad.Conversation = "latest"
	refused("no conversation id", c, bad, proto.CodeInvalid)
	bad = good
	bad.Notice = "q 1"
	refused("no notice id", c, bad, proto.CodeInvalid)

	ok(t, c, hostReport(hostID(5), proto.StatusBlocked))
	refused("another conversation than the host's", c, good, proto.CodeInvalid)
	if tell(t, c, noticeOf(hostID(5), proto.NoticeQuestion, "q-1")) {
		t.Error("a refused notice was remembered")
	}

	without := newTestServer(t)
	c = without.oneshot()
	if slices.Contains(c.Welcome().Caps, proto.CapAINotices) {
		t.Errorf("a server that can push nothing announces %s", proto.CapAINotices)
	}
	refused("a server that cannot push", c, good, proto.CodeUnsupported)
}

// Somebody at the desk has a minute to see it there.
func TestANoticeWaitsWhileSomebodyIsAtTheDesk(t *testing.T) {
	pushTimes(t, time.Hour, 400*time.Millisecond)
	p := newFakePush()
	ts := newTestServer(t, p.option)
	conv := func(n int) string { return hostID(n) }
	writeWanted(t, ts.state, proto.PushWanted{Notify: true, Follow: []string{conv(3), conv(4), conv(5)}})
	host := func(n int, status string) *prototest.Client {
		c := ts.oneshot()
		ok(t, c, hostReport(conv(n), status))
		return c
	}
	s, _, pane := ts.open(ts.oneshot())

	// The input of a phone, in whatever view, is no input at the desk. The
	// window that opened the session left long ago.
	win := ts.interactive()
	ts.view(win, s, 100, 30)
	ts.do(func(c *core) { c.notices.desk = time.Time{} })
	ph := ts.phone()
	watch(ph, s, pane)
	ph.Key(pane, "l", 0, "l")
	ts.view(ph, s, 50, 40)
	ph.Key(pane, "s", 0, "s")
	ts.sync(ph)
	first := host(9, proto.StatusBlocked)
	tell(t, first, noticeOf(conv(9), proto.NoticeQuestion, "q-9"))
	ts.quiet()
	if ids := p.ids(); !slices.Equal(ids, []string{"q-9"}) {
		t.Fatalf("with a phone alone the pushes are %v", ids)
	}

	win.Key(pane, "a", 0, "a")
	ts.sync(win)
	started := time.Now()
	open1 := host(1, proto.StatusBlocked) // a question that stays open
	tell(t, open1, noticeOf(conv(1), proto.NoticeQuestion, "q-1"))
	answered := host(2, proto.StatusBlocked)
	tell(t, answered, noticeOf(conv(2), proto.NoticeQuestion, "q-2"))
	ok(t, answered, hostReport(conv(2), proto.StatusWorking))
	ended := host(3, proto.StatusIdle)
	tell(t, ended, noticeOf(conv(3), proto.NoticeDone, "t-3"))
	goesOn := host(4, proto.StatusIdle)
	tell(t, goesOn, noticeOf(conv(4), proto.NoticeDone, "t-4"))
	ok(t, goesOn, hostReport(conv(4), proto.StatusWorking))
	twice := host(5, proto.StatusIdle) // a second turn ended: the last is told
	tell(t, twice, noticeOf(conv(5), proto.NoticeDone, "t-5"))
	tell(t, twice, noticeOf(conv(5), proto.NoticeDone, "t-6"))
	if n := len(p.list()); n != 1 {
		t.Fatalf("%d pushes while somebody is at the desk", n-1)
	}
	ts.quiet()
	if d := time.Since(started); d < 400*time.Millisecond {
		t.Fatalf("the notices were decided after %v", d)
	}
	ids := p.ids()[1:]
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"q-1", "t-3", "t-6"}) {
		t.Fatalf("after the wait the pushes are %v", ids)
	}
}

// A Claude Code started without devtools ai: its question is told though a
// focused window displays the pane, the end of its turn is not, since
// nobody can follow it.
func TestThePlainClaudeInADisplayedPaneIsTold(t *testing.T) {
	pushTimes(t, time.Hour, 200*time.Millisecond) // the window is at the desk
	p := newFakePush()
	ts := newTestServer(t, p.option, func(o *Options) { o.ProcInterval = 50 * time.Millisecond })
	writeWanted(t, ts.state, proto.PushWanted{Notify: true})
	w := ts.interactive()
	s, _, pane := ts.open(ts.oneshot())
	ts.view(w, s, 80, 24)
	f := runClaude(t, ts, w, pane, fakePidBase+9700)
	says := func(state string) vt.AgentReport { return vt.AgentReport{State: state} }
	f.report(says("working"))
	waitStatus(w, pane, proto.StatusWorking)
	f.report(says("blocked"))
	asked := waitStatus(w, pane, proto.StatusBlocked)
	job := p.wait(t, 1)[0]
	if job.Event != proto.NoticeQuestion || job.Pane != pane || job.Agent != proto.AgentClaude || job.Conversation != "" ||
		job.Status != proto.StatusBlocked || job.Since != asked.Since || job.Waits != 1 || !strings.HasPrefix(job.Notice, "p-") || len(job.Notice) != 34 {
		t.Fatalf("the job is %+v for the agent %+v", job, asked)
	}
	f.report(says("working"))
	waitStatus(w, pane, proto.StatusWorking)
	f.report(says("idle"))
	w.WaitState("the turn ended", func(st proto.State) bool {
		return st.Agents[pane].Status == proto.StatusIdle || st.Agents[pane].Status == proto.StatusDone
	})
	ts.quiet()
	if n := len(p.list()); n != 1 {
		t.Fatalf("%d pushes, want the question alone", n)
	}
	// devtools ai in a pane reports for itself.
	f = runAI(t, ts, w, pane, fakePidBase+9750)
	f.report(aiReport("blocked"))
	waitStatus(w, pane, proto.StatusBlocked)
	ts.quiet()
	if n := len(p.list()); n != 1 {
		t.Fatalf("%d pushes, the server spoke for devtools ai", n)
	}
}

func TestOneProgramRunsForAConversationAndFourInAll(t *testing.T) {
	p := newFakePush()
	hold := make(chan struct{})
	p.set(hold, proto.PushResult{Sent: 1}, nil)
	ts := newTestServer(t, p.option)
	writeWanted(t, ts.state, proto.PushWanted{Notify: true})
	c := ts.oneshot()
	for _, id := range []string{"q-1", "q-2", "q-3"} {
		tell(t, c, noticeOf(aiConv, proto.NoticeQuestion, id))
	}
	p.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	if ids := p.ids(); !slices.Equal(ids, []string{"q-1"}) {
		t.Fatalf("the programs of one conversation at once: %v", ids)
	}
	for i := range 6 {
		tell(t, c, noticeOf(hostID(i+1), proto.NoticeQuestion, "r-"+strconv.Itoa(i)))
	}
	p.wait(t, maxPushAtOnce)
	time.Sleep(50 * time.Millisecond)
	if n := len(p.list()); n != maxPushAtOnce {
		t.Fatalf("%d programs run", n)
	}
	// While one runs the server does not hand itself over.
	if r := c.Request(proto.ServerUpgrade{Force: true}); r.OK {
		t.Fatalf("an upgrade during a push: %+v", r)
	}
	close(hold)
	ts.quiet()
	p.mu.Lock()
	most := p.most
	p.mu.Unlock()
	var mine []string
	for _, id := range p.ids() {
		if strings.HasPrefix(id, "q-") {
			mine = append(mine, id)
		}
	}
	if most > maxPushAtOnce || len(p.ids()) != 9 || !slices.Equal(mine, []string{"q-1", "q-2", "q-3"}) {
		t.Fatalf("%d at once, the pushes %v", most, p.ids())
	}
}

func TestThePushKeepsTheMachineAwake(t *testing.T) {
	old := pushAwake
	pushAwake = 700 * time.Millisecond
	t.Cleanup(func() { pushAwake = old })
	p, f := newFakePush(), &fakeInhibitor{}
	ts := newTestServer(t, p.option, func(o *Options) { o.InhibitSleep = f.start })
	writeWanted(t, ts.state, proto.PushWanted{Notify: true})
	c := ts.oneshot()
	for i, r := range []struct {
		res proto.PushResult
		err error
	}{
		{proto.PushResult{Skipped: proto.PushSkipAnswered}, nil},
		{proto.PushResult{Error: "no answer"}, nil},
		{proto.PushResult{Sent: 1}, errors.New("exit status 1")},
	} {
		p.set(nil, r.res, r.err)
		tell(t, c, noticeOf(aiConv, proto.NoticeQuestion, "n-"+strconv.Itoa(i)))
		ts.quiet()
		settled(&ts.s.sleep)
		heldAs(t, f, 0, false)
	}
	p.set(nil, proto.PushResult{Sent: 1}, nil)
	tell(t, c, noticeOf(aiConv, proto.NoticeQuestion, "q-1"))
	ts.quiet()
	settled(&ts.s.sleep)
	heldAs(t, f, 1, true)
	testkit.Eventually(t, 5*time.Second, "the hold ends", func() bool { _, on := f.held(); return !on })
}

func TestTheNoticesOutliveTheServer(t *testing.T) {
	pushTimes(t, time.Hour, 500*time.Millisecond)
	p := newFakePush()
	ts := newTestServer(t, p.option)
	writeWanted(t, ts.state, proto.PushWanted{Notify: true})
	c, win := ts.oneshot(), ts.interactive()
	tell(t, c, noticeOf(aiConv, proto.NoticeQuestion, "q-1"))
	ts.quiet()
	s, _, pane := ts.open(c)
	ts.view(win, s, 80, 24)
	win.Key(pane, "a", 0, "a")
	ts.sync(win)
	tell(t, c, noticeOf(hostID(1), proto.NoticeQuestion, "q-2")) // waits
	ts.s.Shutdown()

	q := newFakePush()
	next := newTestServer(t, q.option, func(o *Options) { o.StateDir = ts.state })
	c = next.oneshot()
	again := noticeOf(aiConv, proto.NoticeQuestion, "q-1")
	again.Again = true
	if !tell(t, c, again) {
		t.Fatal("a restart forgot what was told")
	}
	// One of before the server knew it is remembered and told to nobody.
	old := noticeOf(hostID(2), proto.NoticeQuestion, "q-3")
	old.Again, old.At = true, time.Now().Add(-11*time.Minute).UnixMilli()
	if tell(t, c, old) || !tell(t, c, old) {
		t.Fatal("an old notice is not remembered")
	}
	recent := noticeOf(hostID(2), proto.NoticeQuestion, "q-4")
	recent.Again, recent.At = true, time.Now().Add(-9*time.Minute).UnixMilli()
	tell(t, c, recent)
	next.quiet()
	ids := q.ids()
	slices.Sort(ids)
	if before := p.ids(); !slices.Equal(before, []string{"q-1"}) || !slices.Equal(ids, []string{"q-2", "q-4"}) {
		t.Fatalf("the pushes %v before and %v after the restart", before, ids)
	}
}

func TestANoticesFileThatCannotBeReadIsAsGoodAsMissing(t *testing.T) {
	p := newFakePush()
	ts := newTestServer(t, p.option, func(o *Options) {
		if err := os.WriteFile(filepath.Join(mkdir(t, o.StateDir), noticesFileName), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	writeWanted(t, ts.state, proto.PushWanted{Notify: true})
	if tell(t, ts.oneshot(), noticeOf(aiConv, proto.NoticeQuestion, "q-1")) {
		t.Fatal("known")
	}
	p.wait(t, 1)
}

func TestTheServerRemembersABoundedNumberOfNotices(t *testing.T) {
	p := newFakePush()
	ts := newTestServer(t, p.option)
	ts.do(func(c *core) {
		for i := range proto.MaxNoticesKept + 50 {
			c.report(&notice{Event: proto.NoticeFailed, Notice: "t-" + strconv.Itoa(i), Conversation: hostID(i), At: time.Now().UnixMilli()}, false)
		}
		n := &c.notices
		if len(n.ids) != proto.MaxNoticesKept || len(n.known) != proto.MaxNoticesKept || n.known["t-49"] || !n.known["t-50"] {
			t.Errorf("%d ids and %d known", len(n.ids), len(n.known))
		}
		if len(n.open) > maxOpenNotices || len(n.last) > maxNoticeConvs {
			t.Errorf("%d open, %d conversations", len(n.open), len(n.last))
		}
	})
	ts.quiet()
}

func TestALiveActivityFollowsTheStatus(t *testing.T) {
	oldRefresh, oldGone := activityRefresh, hostGone
	activityRefresh, hostGone = 300*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { activityRefresh, hostGone = oldRefresh, oldGone })
	p := newFakePush()
	ts := newTestServer(t, p.option)
	writeWanted(t, ts.state, proto.PushWanted{Activities: []string{aiConv}})
	host, other := ts.oneshot(), ts.oneshot()
	statuses := func() []string {
		var out []string
		for _, j := range p.list() {
			if j.Kind != proto.PushActivity || j.Conversation != aiConv || j.Notice != "" || j.Agent != proto.AgentAI {
				t.Fatalf("the job %+v", j)
			}
			if len(out) == 0 || out[len(out)-1] != j.Status {
				out = append(out, j.Status)
			}
		}
		return out
	}
	ok(t, host, hostReport(aiConv, proto.StatusIdle)) // nothing changed for it
	ok(t, other, hostReport(hostID(1), proto.StatusWorking))
	ok(t, host, hostReport(aiConv, proto.StatusWorking))
	p.wait(t, 1)
	p.wait(t, 3) // it works on
	ok(t, host, hostReport(aiConv, proto.StatusBlocked))
	testkit.Eventually(t, 5*time.Second, "the question", func() bool { return slices.Contains(statuses(), proto.StatusBlocked) })
	n := len(p.list())
	time.Sleep(2 * activityRefresh)
	if got := len(p.list()); got != n {
		t.Fatalf("%d updates while it waits", got-n)
	}
	// A host that connects again within the grace did not end.
	host.Close()
	host = ts.oneshot()
	ok(t, host, hostReport(aiConv, proto.StatusBlocked))
	time.Sleep(2 * hostGone)
	if got := len(p.list()); got != n {
		t.Fatalf("a reconnect told %d updates", got-n)
	}
	host.Close()
	p.wait(t, n+1)
	if got := statuses(); !slices.Equal(got, []string{proto.StatusWorking, proto.StatusBlocked, proto.StatusIdle}) {
		t.Fatalf("the activity showed %v", got)
	}
}

// The program of the production runner: its arguments, its environment and
// its bounds.
func TestPushProgramRunsTheServersOwnImage(t *testing.T) {
	old := pushRun
	t.Cleanup(func() { pushRun = old })
	o := Options{StateDir: "/home/me/.local/state/devtools", Env: []string{
		"HOME=/home/me", "XDG_STATE_HOME=/home/me/.local/state", proto.EnvPane + "=p1", "DEVTOOLS_AI_CRED=secret", proto.PushJobEnv + "=old",
	}}
	job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeQuestion, Notice: "q-1", Conversation: aiConv, At: 1}
	out, fail := []byte(`{"sent":2}`+"\n"), error(nil)
	pushRun = func(_ context.Context, name string, args, env []string, max int) ([]byte, error) {
		if name != o.image() || !slices.Equal(args, []string{"phone", "push"}) || max != proto.MaxPushResult {
			t.Errorf("ran %s %q with %d bytes", name, args, max)
		}
		text, _ := job.Encoded()
		for _, want := range []string{proto.PushJobEnv + "=" + text, proto.EnvAIState + "=" + aiStateDir(o), "XDG_STATE_HOME=/home/me/.local/state"} {
			if !slices.Contains(env, want) {
				t.Errorf("the environment %q lacks %s", env, want)
			}
		}
		for _, e := range env {
			if strings.HasPrefix(e, proto.EnvPane+"=") || strings.HasPrefix(e, "DEVTOOLS_AI_CRED=") || e == proto.PushJobEnv+"=old" {
				t.Errorf("the environment has %s", e)
			}
		}
		return out, fail
	}
	run := PushProgram(o)
	if res, err := run(t.Context(), job); err != nil || res != (proto.PushResult{Sent: 2}) {
		t.Fatalf("%+v, %v", res, err)
	}
	out = []byte("usage: devtools phone")
	if res, err := run(t.Context(), job); err == nil || res.Sent != 0 {
		t.Fatalf("no JSON gave %+v, %v", res, err)
	}
	out, fail = nil, errors.New("exit status 1")
	if _, err := run(t.Context(), job); !errors.Is(err, fail) {
		t.Fatalf("a failure gave %v", err)
	}
	job.Title = strings.Repeat("x", proto.MaxPushJob)
	if _, err := run(t.Context(), job); err == nil || errors.Is(err, fail) {
		t.Fatalf("a job that is too long gave %v", err)
	}
	job.Title = ""
	if _, err := PushProgram(Options{})(t.Context(), job); err == nil {
		t.Fatal("ran without knowing its image")
	}
}
