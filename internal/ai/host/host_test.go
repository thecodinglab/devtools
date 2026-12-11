package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/agent/resume"
	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
	"devtools/internal/testkit"
)

func TestTheRunDirectoryIs0700AndTheSocket0600(t *testing.T) {
	o := options(t, newFakes())
	h := start(t, o)
	if h.Socket() == "" || filepath.Dir(h.Socket()) != o.Dir.Run() {
		t.Fatalf("the socket is %q, want one in %s", h.Socket(), o.Dir.Run())
	}
	if want := store.SocketName(store.Key(h.ID()), h.Gen()); filepath.Base(h.Socket()) != want {
		t.Fatalf("the socket is named %s, want %s", filepath.Base(h.Socket()), want)
	}
	fi, err := os.Stat(o.Dir.Run())
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the run directory has mode %v (%v)", fi.Mode(), err)
	}
	fi, err = os.Lstat(h.Socket())
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the socket has mode %v (%v)", fi.Mode(), err)
	}
	rf, err := store.ReadRunFile(o.Dir.RunPath(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if rf.ID != h.ID() || rf.Socket != h.Socket() || rf.Gen != h.Gen() || rf.Key != store.Key(h.ID()) {
		t.Fatalf("the run file says %+v", rf)
	}
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	if rec.EndpointGen != h.Gen() || rec.Origin != store.OriginTUI || rec.Cwd != o.Cwd || len(rec.Segments) != 1 || rec.Segments[0].Harness != harness.Claude {
		t.Fatalf("the record says %+v", rec)
	}

	stop(t, h)
	if _, err := os.Lstat(h.Socket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the socket outlived the host")
	}
	if _, err := os.Stat(o.Dir.RunPath(os.Getpid())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the run file outlived the host")
	}
	if rec, _ := o.Dir.ReadRecord(h.ID()); rec.StatusLast != string(conv.Ended) {
		t.Fatalf("the record's last status is %q", rec.StatusLast)
	}
}

func TestNoEndpointWhenEvenTheFallbackIsTooLong(t *testing.T) {
	o := options(t, newFakes())
	o.Sockets = &store.Sockets{
		Run: filepath.Join(t.TempDir(), strings.Repeat("r", 110)), FallbackRoot: testkit.ShortTempDir(t),
		FallbackSub: strings.Repeat("f", 110), Max: store.MaxSocketPath, UID: os.Getuid(),
	}
	h := start(t, o)
	if h.Socket() != "" {
		t.Fatalf("the host listens at %s", h.Socket())
	}
	rf, err := store.ReadRunFile(o.Dir.RunPath(os.Getpid()))
	if err != nil || rf.Socket != "" {
		t.Fatalf("the run file names the socket %q (%v)", rf.Socket, err)
	}
	// The conversation runs all the same.
	if _, err := h.Conversation().Send(context.Background(), harness.Input{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
}

func TestAPeerOfAnotherUidIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		uid  func(*net.UnixConn) (uint32, error)
		ok   bool
	}{
		{"another uid", func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()) + 1, nil }, false},
		{"no uid", func(*net.UnixConn) (uint32, error) { return 0, errors.New("no credentials") }, false},
		{"this uid", func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()), nil }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := options(t, newFakes())
			o.PeerUID = c.uid
			h := start(t, o)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cl, err := wire.Dial(ctx, h.Socket())
			if err != nil {
				t.Fatal(err)
			}
			defer cl.Close()
			w, err := cl.Hello(ctx)
			if c.ok {
				if err != nil || w.Conversation != h.ID() || w.Gen != h.Gen() || w.Harness != harness.Claude {
					t.Fatalf("Hello = %+v, %v", w, err)
				}
				return
			}
			if !errors.Is(err, wire.ErrClosed) {
				t.Fatalf("Hello of a refused peer = %+v, %v; want the connection closed", w, err)
			}
		})
	}
}

func TestASecondHostForTheSameConversationIsRefusedAndResumeWaitsUpToTwoSecondsForTheLock(t *testing.T) {
	o := options(t, newFakes())
	a := start(t, o)

	// A second host of a running conversation is refused at once.
	ob := o
	ob.ID = a.ID()
	begin := time.Now()
	if _, err := Start(context.Background(), ob); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second host = %v, want ErrBusy", err)
	}
	if el := time.Since(begin); el > 500*time.Millisecond {
		t.Fatalf("the refusal took %v", el)
	}

	// A resume waits for a host that is still stopping.
	ob.Resume = true
	time.AfterFunc(300*time.Millisecond, a.Stop)
	begin = time.Now()
	b, err := Start(context.Background(), ob)
	if err != nil {
		t.Fatalf("the resume after the stop = %v", err)
	}
	t.Cleanup(func() { stop(t, b) })
	if el := time.Since(begin); el < 250*time.Millisecond || el >= store.ResumeWait {
		t.Fatalf("the resume started after %v, want after the stop at 300 ms", el)
	}
	if b.Gen() != a.Gen()+1 {
		t.Fatalf("the resumed host has generation %d after %d", b.Gen(), a.Gen())
	}

	// And gives up after two seconds.
	begin = time.Now()
	if _, err := Start(context.Background(), ob); !errors.Is(err, ErrBusy) {
		t.Fatalf("a resume of a running conversation = %v, want ErrBusy", err)
	}
	if el := time.Since(begin); el < store.ResumeWait || el > store.ResumeWait+time.Second {
		t.Fatalf("the resume gave up after %v, want %v", el, store.ResumeWait)
	}
}

// startLeftover starts the helper harness as proc starts a harness, in a
// session of its own, and ends it when the test ends.
func startLeftover(t *testing.T) *proc.Process {
	t.Helper()
	argv, env := testkit.HelperCommand(helperHarness)
	p, err := proc.Start(context.Background(), argv, testkit.CleanEnv(t.TempDir(), env...), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Kill()
		p.Wait()
		p.Close()
	})
	return p
}

// deadPid is the pid in the name of a run file whose host is gone.
const deadPid = 99999998

func TestALeftoverHarnessFromTheRunFileIsEndedOnlyWhenItsArgvMatches(t *testing.T) {
	for _, c := range []struct {
		name    string
		argv    func(p *proc.Process) []string
		noStart bool // the run file has no start time
		ended   bool
	}{
		{"matching", func(p *proc.Process) []string { return p.Argv() }, false, true},
		{"another argv", func(p *proc.Process) []string { return append(p.Argv(), "--other") }, false, false},
		{"another program", func(p *proc.Process) []string { return []string{"claude"} }, false, false},
		// The argv alone does not name a process: every Codex has the
		// argv of every other.
		{"matching without a start time", func(p *proc.Process) []string { return p.Argv() }, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			leftover := startLeftover(t)
			var born int64
			if !c.noStart {
				var err error
				if born, err = platform.StartTime(leftover.Pid()); err != nil {
					t.Fatal(err)
				}
			}
			o := options(t, newFakes())
			o.ID = store.NewID()
			if err := o.Dir.Make(); err != nil {
				t.Fatal(err)
			}
			if err := o.Dir.WriteRunFile(deadPid, store.RunFile{
				ID: o.ID, Key: store.Key(o.ID), Gen: 4,
				HarnessPid: leftover.Pid(), HarnessStart: born, HarnessArgv: c.argv(leftover),
			}); err != nil {
				t.Fatal(err)
			}
			h := start(t, o)
			if h.Gen() != 5 {
				t.Fatalf("the host took generation %d after the run file's 4", h.Gen())
			}
			if _, err := os.Stat(o.Dir.RunPath(deadPid)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the stale run file is still there")
			}
			select {
			case <-leftover.Exited():
				if !c.ended {
					t.Fatal("a process with another command line was ended")
				}
			case <-time.After(2 * time.Second):
				if c.ended {
					t.Fatal("the leftover harness is still running")
				}
			}
		})
	}
}

func TestAStaleSocketCleanupNeverRemovesItsReplacement(t *testing.T) {
	o := options(t, newFakes())
	o.ID = store.NewID()
	if err := o.Dir.Make(); err != nil {
		t.Fatal(err)
	}
	key := store.Key(o.ID)
	// A host killed at generation 1 left its socket and run file.
	stale := filepath.Join(o.Dir.Run(), store.SocketName(key, 1))
	l, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if err := o.Dir.WriteRunFile(deadPid, store.RunFile{ID: o.ID, Key: key, Gen: 1, Socket: stale}); err != nil {
		t.Fatal(err)
	}

	h := start(t, o)
	if h.Gen() != 2 || h.Socket() == stale {
		t.Fatalf("the new host listens at %s, generation %d", h.Socket(), h.Gen())
	}
	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the stale socket was not removed")
	}
	// The old host's cleanup, late, removes its own generation only.
	if err := store.RemoveSocket(o.Dir.Run(), key, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatalf("the replacement's socket is gone: %v", err)
	}
	defer cl.Close()
	if _, err := cl.Hello(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAResumedConversationStartsTheLastSegmentsHarnessSession(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.ID = store.NewID()
	if err := o.Dir.Make(); err != nil {
		t.Fatal(err)
	}
	rec := &store.Record{
		ID: o.ID, Cwd: o.Cwd, Origin: store.OriginTUI, Title: "earlier", EndpointGen: 7, Turns: 3,
		Segments: []store.Segment{
			{Harness: harness.Claude, HarnessSession: "claude-session", Model: "haiku"},
			{Harness: harness.Codex, HarnessSession: "codex-thread", Model: "gpt-6-luna", Took: "gpt-6-sol", FromTurn: 2},
		},
	}
	if err := o.Dir.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	log, err := o.Dir.OpenItemLog(o.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []harness.Item{
		{ID: "u1", Type: harness.ItemUser, State: harness.ItemDone, Text: "first"},
		{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "answer"},
	} {
		if err := log.Append(store.Entry{Item: it}); err != nil {
			t.Fatal(err)
		}
	}
	log.Close()

	o.Resume = true
	o.Cwd = ""
	h := start(t, o)
	if n := len(f.claude.Options()); n != 0 {
		t.Fatalf("the resume started claude %d times", n)
	}
	opts := f.codex.Options()
	if len(opts) != 1 || opts[0].Resume != "codex-thread" || opts[0].Model != "gpt-6-luna" || opts[0].Cwd != rec.Cwd {
		t.Fatalf("the resume started codex with %+v", opts)
	}
	s := h.Conversation().Snapshot()
	if s.Harness != harness.Codex || s.Title != "earlier" || s.History != 2 || len(s.Items) != 2 || s.Items[1].Text != "answer" {
		t.Fatalf("the resumed snapshot is %+v", s)
	}
	if h.Gen() != 8 {
		t.Fatalf("the resumed host took generation %d after 7", h.Gen())
	}
	// The divider of a segment names the model that took over, not the one
	// set later, which the harness resumes with.
	if len(s.Segments) != 2 || s.Segments[0].Model != "haiku" || s.Segments[1].Model != "gpt-6-sol" || !s.Segments[1].Reported {
		t.Fatalf("the resumed segments are %+v", s.Segments)
	}
	if _, err := Start(context.Background(), Options{Dir: o.Dir, ID: store.NewID(), Resume: true, Signals: o.Signals}); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("a resume without a record = %v", err)
	}
}

func TestTheHarnessGetsTheStateDirectoryInItsEnvironment(t *testing.T) {
	o := options(t, newFakes())
	var got []string
	o.Drivers[harness.Claude] = func(env []string) harness.Driver {
		got = env
		return &harness.FakeDriver{Harness: harness.Claude}
	}
	start(t, o)
	if v, ok := testkit.LookupEnv(got, store.EnvState); !ok || v != o.Dir.Root() {
		t.Fatalf("the harness's environment has %s=%q", store.EnvState, v)
	}
	if _, ok := testkit.LookupEnv(got, "HOME"); !ok {
		t.Fatal("the harness's environment lost the host's")
	}
}

func TestTheHarnessEndingByItselfStopsTheHost(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h := start(t, o)
	sub := h.Conversation().Subscribe()
	defer sub.Close()
	f.claude.Started()[0].End()
	next(t, sub, "the ended status", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Ended })
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop")
	}
	if _, err := h.Conversation().Send(context.Background(), harness.Input{Text: "x"}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Send after the end = %v", err)
	}
	if s := h.Conversation().Snapshot(); s.Status != conv.Ended {
		t.Fatalf("the final snapshot says %s", s.Status)
	}
	// The lock is free for the next host.
	l, err := o.Dir.Lock(h.ID())
	if err != nil {
		t.Fatalf("the lock after the end: %v", err)
	}
	l.Release()
}

// TestTheRunFileTheHostWritesIsWhatTheServersResumerReads checks the two
// ends of the run file: what the host writes for its own pid is what
// resume.AI of the devtools server reads, with the same state directory,
// to bring the conversation back in a pane after a restart; and once the
// host has stopped there is nothing to read.
func TestTheRunFileTheHostWritesIsWhatTheServersResumerReads(t *testing.T) {
	o := options(t, newFakes())
	h := start(t, o)
	r := resume.AI{State: o.Dir.Root()}
	// The server reads the start time of the pane's process as the host
	// read its own.
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	id, ok := r.Lookup(resume.Process{Pid: os.Getpid(), Start: start, Args: []string{"devtools", "ai"}})
	if !ok || id != h.ID() {
		t.Fatalf("resume.AI read %q, %v from the run file of the host of %s", id, ok, h.ID())
	}
	if !r.Valid(h.ID()) {
		t.Fatalf("resume.AI does not take the id %s the host made", h.ID())
	}
	if got := r.Command(h.ID()); !slices.Equal(got, []string{"devtools", "ai", "resume", h.ID()}) {
		t.Fatalf("resume.AI resumes with %q", got)
	}
	stop(t, h)
	if id, ok := r.Lookup(resume.Process{Pid: os.Getpid(), Start: start}); ok {
		t.Fatalf("after the stop resume.AI still read %q", id)
	}
}

// adoptHost starts a host of a new conversation that adopts session of
// the harness name, played by the fake from the transcript at path, in
// the session's cwd (the transcript's, the test's own directory) with
// Options.Cwd left empty: the conversation's cwd must come from the
// session.
func adoptHost(t *testing.T, name harness.Name, path, session string) (*Host, Options, string, *aitest.Transcript) {
	t.Helper()
	o, tr, _ := fakeHarness(t, name, path, "")
	cwd := o.Cwd
	o.Harness, o.Cwd = "", ""
	o.Adopt = &Adopt{Harness: name, Session: session, Cwd: cwd, Title: "Fix the\x1b[2J lexer\nfor tabs"}
	return start(t, o), o, cwd, tr
}

// checkAdopted checks the record of a conversation that adopted session
// of name in cwd: a new id of its own, one segment, adopted, holding the
// session, the conversation's cwd the session's, and the title the
// session's without its control characters.
func checkAdopted(t *testing.T, o Options, h *Host, name harness.Name, session, cwd string) {
	t.Helper()
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	if h.ID() == session || !store.Valid(h.ID()) {
		t.Fatalf("the adopting conversation has the id %q", h.ID())
	}
	if len(rec.Segments) != 1 || rec.Segments[0].Harness != name || rec.Segments[0].HarnessSession != session || !rec.Segments[0].Adopted {
		t.Fatalf("the record holds the segments %+v, want one adopted segment of %s session %s", rec.Segments, name, session)
	}
	if rec.Cwd != cwd || rec.Title != "Fix the [2J lexer for tabs" {
		t.Fatalf("the record has cwd %q and title %q, want %q and the session's title", rec.Cwd, rec.Title, cwd)
	}
	if s := h.Conversation().Snapshot(); s.Harness != name || s.Session.ID != session || s.Session.Cwd != cwd {
		t.Fatalf("the conversation runs on %s session %q in %q", s.Harness, s.Session.ID, s.Session.Cwd)
	}
}

func TestAdoptingAClaudeSessionStartsANewConversationThatResumesIt(t *testing.T) {
	// The session the fake reports is the one it resumes, as claude
	// --resume keeps the session's id.
	const session = "00000000-0000-4000-8000-000000000004"
	path := filepath.Join("testdata", "switch", "claude-1.ndjson")
	h, o, cwd, tr := adoptHost(t, harness.Claude, path, session)
	rf, err := store.ReadRunFile(o.Dir.RunPath(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.Index(rf.HarnessArgv, "--resume"); i < 0 || i+1 >= len(rf.HarnessArgv) || rf.HarnessArgv[i+1] != session {
		t.Fatalf("claude started with %q, want --resume %s", rf.HarnessArgv, session)
	}
	if slices.Contains(rf.HarnessArgv, "--append-system-prompt-file") {
		t.Fatalf("the adopted session got instructions: %q", rf.HarnessArgv)
	}
	checkAdopted(t, o, h, harness.Claude, session, cwd)

	// A turn runs on the adopted session.
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	if _, err := c.Send(context.Background(), harness.Input{Text: firstMessage(t, tr)}); err != nil {
		t.Fatal(err)
	}
	if end := next(t, sub, "the turn's end", turnEnded); end.Harness.Turn.Status != harness.TurnOK {
		t.Fatalf("the turn ended %s (%s)", end.Harness.Turn.Status, end.Harness.Turn.Err)
	}
	stop(t, h)

	// A resume before any turn of devtools still resumes the session:
	// the adopted segment had turns of its own.
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	if rec.Turns != 1 {
		t.Fatalf("the record counts %d turns after one", rec.Turns)
	}
	rec.Turns = 0
	if !hasTurns(rec, 0, nil) {
		t.Fatal("an adopted segment without a turn of devtools counts as one never run")
	}
}

func TestAdoptingACodexThreadStartsANewConversationThatResumesIt(t *testing.T) {
	// thread/resume is the only start the transcript takes: a thread/start
	// would fail the fake, which the test's end reports.
	const thread = "019a7c2e-4b1d-7f00-9e3a-2c5d8b6f1a90"
	h, o, cwd, _ := adoptHost(t, harness.Codex, filepath.Join("testdata", "adopt", "codex.ndjson"), thread)
	checkAdopted(t, o, h, harness.Codex, thread, cwd)
	stop(t, h)
	if err := h.Exit(); err != nil {
		t.Fatalf("the adopted codex ended with %v", err)
	}
}

func TestAnAdoptOfABadSessionOrWithAResumeIsRefused(t *testing.T) {
	o := options(t, newFakes())
	for _, a := range []*Adopt{
		{Harness: harness.Claude, Session: "--dangerously-skip-permissions"},
		{Harness: harness.Claude, Session: "../x"},
		{Harness: harness.Claude, Session: ""},
		{Harness: harness.Codex, Session: "a b"},
		{Harness: "gemini", Session: "abc"},
	} {
		o.Adopt = a
		if h, err := Start(context.Background(), o); err == nil {
			stop(t, h)
			t.Errorf("an adopt of %+v started", a)
		}
	}
	o.Adopt = &Adopt{Harness: harness.Claude, Session: "abc"}
	o.ID, o.Resume = store.NewID(), true
	if h, err := Start(context.Background(), o); err == nil {
		stop(t, h)
		t.Error("a resume that adopts started")
	}
}

// recordsNaming returns the ids of the records that have a segment of
// session of harness name.
func recordsNaming(t *testing.T, d store.Dir, name harness.Name, session string) []string {
	t.Helper()
	list, err := d.Records()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range list.Records {
		for _, s := range r.Segments {
			if s.Harness == name && s.HarnessSession == session {
				ids = append(ids, r.ID)
				break
			}
		}
	}
	return ids
}

func TestASessionAdoptedTwiceIsOneConversation(t *testing.T) {
	const session = "00000000-0000-4000-8000-000000000005"
	o := options(t, newFakes())
	o.Adopt = &Adopt{Harness: harness.Claude, Session: session, Title: "Port the lexer"}
	a := start(t, o)

	// A second adoption while the first runs is the first conversation,
	// busy: no second record names the session, no second claude resumes
	// it.
	begin := time.Now()
	_, err := Start(context.Background(), o)
	var busy *BusyError
	if !errors.Is(err, ErrBusy) || !errors.As(err, &busy) || busy.ID != a.ID() {
		t.Fatalf("a second adoption of %s while %s runs it = %v, want busy naming %s", session, a.ID(), err, a.ID())
	}
	if el := time.Since(begin); el < store.ResumeWait {
		t.Fatalf("the second adoption gave up after %v, before the %v a resume waits", el, store.ResumeWait)
	}
	if ids := recordsNaming(t, o.Dir, harness.Claude, session); len(ids) != 1 || ids[0] != a.ID() {
		t.Fatalf("the records naming %s are %q, want only %s", session, ids, a.ID())
	}

	// While an adoption of the session starts, another is refused at
	// once, before it looks for the conversation that holds it.
	stop(t, a)
	held, err := o.Dir.LockAdoption(harness.Claude, session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Start(context.Background(), o); !errors.Is(err, ErrBusy) || !errors.As(err, &busy) || busy.ID != "" {
		t.Fatalf("an adoption while another starts = %v, want busy naming no conversation", err)
	}
	held.Release()

	// Adopted again once the first has stopped, the session is the
	// first conversation resumed, on the same session.
	b := start(t, o)
	if b.ID() != a.ID() {
		t.Fatalf("the session adopted again is conversation %s, want %s resumed", b.ID(), a.ID())
	}
	if s := b.Conversation().Snapshot(); s.Session.ID != session {
		t.Fatalf("the resumed conversation runs on session %q", s.Session.ID)
	}
	if ids := recordsNaming(t, o.Dir, harness.Claude, session); len(ids) != 1 {
		t.Fatalf("the records naming %s are %q", session, ids)
	}
}

func TestAFailedAdoptionLeavesNoRecordClaimingTheSession(t *testing.T) {
	const session = "00000000-0000-4000-8000-000000000006"
	f := newFakes()
	f.claude.StartErr = errors.New("claude: executable file not found in $PATH")
	o := options(t, f)
	o.Adopt = &Adopt{Harness: harness.Claude, Session: session}
	if h, err := Start(context.Background(), o); err == nil {
		stop(t, h)
		t.Fatal("the adoption started without its harness")
	}
	if ids := recordsNaming(t, o.Dir, harness.Claude, session); len(ids) != 0 {
		t.Fatalf("after the failed adoption the records %q name %s", ids, session)
	}
	if left, _ := filepath.Glob(filepath.Join(o.Dir.Conversations(), "*.items.ndjson")); len(left) != 0 {
		t.Fatalf("the failed adoption left the item logs %q", left)
	}
	if left, _ := os.ReadDir(o.Dir.Run()); len(left) != 0 {
		t.Fatalf("the failed adoption left %d files in the run directory", len(left))
	}

	// Once the harness starts, the session is adopted after all.
	f.claude.StartErr = nil
	h := start(t, o)
	if ids := recordsNaming(t, o.Dir, harness.Claude, session); len(ids) != 1 || ids[0] != h.ID() {
		t.Fatalf("after the adoption the records naming %s are %q", session, ids)
	}

	// A resume that fails keeps its record: the conversation exists.
	stop(t, h)
	f.claude.StartErr = errors.New("claude: gone")
	if _, err := Start(context.Background(), Options{ID: h.ID(), Resume: true, Dir: o.Dir, Drivers: f.drivers(), Signals: o.Signals, Env: o.Env, Log: t.Logf, MCPCommand: testMCPCommand}); err == nil {
		t.Fatal("the resume started without its harness")
	}
	if _, err := o.Dir.ReadRecord(h.ID()); err != nil {
		t.Fatalf("a failed resume lost the record: %v", err)
	}
}

// calledWith returns the calls of f of the method.
func calledWith(f *harness.Fake, method string) []harness.Call {
	var out []harness.Call
	for _, c := range f.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func TestSetModelReachesTheHarnessThatRunsWithModelAndEffort(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	if err := h.Conversation().SetModel(context.Background(), "claude-opus-5-5", "high"); err != nil {
		t.Fatal(err)
	}
	got := calledWith(f.claude.Started()[0], harness.CallSetModel)
	if len(got) != 1 || got[0].Model != "claude-opus-5-5" || got[0].Effort != "high" {
		t.Fatalf("claude got the SetModel calls %+v", got)
	}
}

func TestCompactAndCommandReachTheHarnessAndFailAfterTheEnd(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	claude := f.claude.Started()[0]
	if err := c.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, "review", "main"); err != nil {
		t.Fatal(err)
	}
	if n := len(calledWith(claude, harness.CallCompact)); n != 1 {
		t.Fatalf("claude got %d Compact calls", n)
	}
	if got := calledWith(claude, harness.CallCommand); len(got) != 1 || got[0].Name != "review" || got[0].Args != "main" {
		t.Fatalf("claude got the Command calls %+v", got)
	}
	// A harness's own failure is the caller's, as it was.
	boom := errors.New("claude: the control request failed")
	claude.FailNext(harness.CallCompact, boom)
	if err := c.Compact(ctx); !errors.Is(err, boom) {
		t.Fatalf("a Compact the harness refused = %v", err)
	}

	sub := c.Subscribe()
	defer sub.Close()
	claude.End()
	next(t, sub, "the ended status", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Ended })
	<-h.Done()
	for name, call := range map[string]func() error{
		"SetModel": func() error { return c.SetModel(ctx, "m", "") },
		"Compact":  func() error { return c.Compact(ctx) },
		"Command":  func() error { return c.Command(ctx, "review", "") },
		"Complete": func() error { _, err := c.Complete(ctx, "x"); return err },
	} {
		if err := call(); !errors.Is(err, conv.ErrEnded) {
			t.Errorf("%s after the end = %v, want ErrEnded", name, err)
		}
	}
}

func TestACallMadeDuringASwitchReachesTheNewHarness(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	claude := f.claude.Started()[0]
	ref, err := c.Send(ctx, harness.Input{Text: "long"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})

	switched := make(chan error, 1)
	go func() { switched <- c.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the switch to wait", func() bool { return aSwitchRuns(t, h) })
	set, completed := make(chan error, 1), make(chan error, 1)
	go func() { set <- c.SetModel(ctx, "gpt-6-luna", "low") }()
	go func() { _, err := c.Complete(ctx, "internal/"); completed <- err }()
	time.Sleep(100 * time.Millisecond) // both calls reach the host and wait
	if n := len(calledWith(claude, harness.CallSetModel)) + len(calledWith(claude, harness.CallComplete)); n != 0 {
		t.Fatalf("the outgoing harness got %d calls made during the switch", n)
	}

	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	for what, ch := range map[string]chan error{"the switch": switched, "SetModel": set, "Complete": completed} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s = %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not end after the turn", what)
		}
	}
	codex := f.codex.Started()[0]
	if got := calledWith(codex, harness.CallSetModel); len(got) != 1 || got[0].Model != "gpt-6-luna" || got[0].Effort != "low" {
		t.Fatalf("codex got the SetModel calls %+v", got)
	}
	if got := calledWith(codex, harness.CallComplete); len(got) != 1 || got[0].Prefix != "internal/" {
		t.Fatalf("codex got the Complete calls %+v", got)
	}
	if n := len(calledWith(claude, harness.CallSetModel)) + len(calledWith(claude, harness.CallComplete)); n != 0 {
		t.Fatalf("the outgoing harness got %d calls made during the switch", n)
	}
}

func TestCompleteCutsTheHarnessesPathsToTheirBounds(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	long := strings.Repeat("a", conv.MaxCompletionPath-1) + "é" // the cut falls inside the é
	f.claude.Started()[0].SetComplete(func(prefix string) []string {
		paths := []string{long, prefix + "\x1b[31mred\x00.go\u202e", "\x07\x7f\u0085"}
		for i := len(paths); i < 500; i++ {
			paths = append(paths, fmt.Sprintf("%sf%03d.go", prefix, i))
		}
		return paths
	})
	got, err := h.Conversation().Complete(context.Background(), "dir/")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != conv.MaxCompletions {
		t.Fatalf("Complete returned %d paths, want %d", len(got), conv.MaxCompletions)
	}
	if got[0] != long[:conv.MaxCompletionPath-1] {
		t.Fatalf("the long path came back with %d bytes, want it cut before its last character", len(got[0]))
	}
	// The path of nothing but control characters is left out.
	if got[1] != "dir/[31mred.go" || got[2] != "dir/f003.go" {
		t.Fatalf("the paths after the long one are %q", got[1:3])
	}
	if last := got[len(got)-1]; last != "dir/f200.go" {
		t.Fatalf("the last path is %q", last)
	}
}

func TestAControlCallWithAnEndedContextNeverReachesTheHarness(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	claude := f.claude.Started()[0]
	// As codex's SetModel, the harness's calls do not look at the context.
	claude.SetIgnoreContext(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The owner may take a call whose context has ended: each is made
	// many times, so that a gate that let one through would be seen.
	for range 50 {
		for name, call := range map[string]func() error{
			"SetModel": func() error { return c.SetModel(ctx, "m", "high") },
			"Compact":  func() error { return c.Compact(ctx) },
			"Command":  func() error { return c.Command(ctx, "review", "") },
			"Complete": func() error { _, err := c.Complete(ctx, "x"); return err },
		} {
			if err := call(); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s with an ended context = %v", name, err)
			}
		}
	}
	for _, call := range claude.Calls() {
		if call.Method != harness.CallSend {
			t.Fatalf("a call with an ended context reached the harness: %+v", call)
		}
	}
	if s := c.Snapshot().Status; s != conv.Idle {
		t.Fatalf("after the given-up calls the status is %s, want idle", s)
	}
}
