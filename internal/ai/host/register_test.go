package host

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
	"devtools/internal/testkit"
)

// fakeServer is a devtools server as far as a host's registration sees
// one: it listens on a unix socket, answers a hello with a welcome
// listing caps, ai.host with ok (or with refuseWith, when set) and a ping
// with a pong, and records what each connection sent.
type fakeServer struct {
	t    *testing.T
	path string
	caps []string
	ln   net.Listener

	mu         sync.Mutex
	conns      []*fakeServerConn
	refuseWith string // an err code to answer ai.host with; "" answers ok
	refuseTold string // the same for ai.notice
}

// fakeServerConn is one connection the fake accepted.
type fakeServerConn struct {
	nc    net.Conn
	ended chan struct{} // closed when the host closed it, or the fake did

	mu      sync.Mutex
	hello   proto.Hello
	reports []proto.AIHostReport
	told    []proto.AIHostNotice
	types   []string // every message type after the hello, in order
}

// newFakeServer listens at a fresh short path with caps.
func newFakeServer(t *testing.T, caps ...string) *fakeServer {
	t.Helper()
	path := filepath.Join(testkit.ShortTempDir(t), "server.sock")
	s := &fakeServer{t: t, path: path, caps: caps}
	s.listen()
	t.Cleanup(s.stop)
	return s
}

// listen starts listening at the fake's path, again after stop.
func (s *fakeServer) listen() {
	s.t.Helper()
	ln, err := net.Listen("unix", s.path)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			c := &fakeServerConn{nc: nc, ended: make(chan struct{})}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
}

// stop closes the listener and every connection, as a server that ends
// does, and removes the socket.
func (s *fakeServer) stop() {
	s.mu.Lock()
	ln, conns := s.ln, slices.Clone(s.conns)
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	for _, c := range conns {
		c.nc.Close()
		<-c.ended
	}
	os.Remove(s.path)
}

// serve answers one connection until it ends.
func (s *fakeServer) serve(c *fakeServerConn) {
	defer close(c.ended)
	defer c.nc.Close()
	m, err := proto.ReadMsg(c.nc)
	if err != nil || m.T != proto.TypeHello {
		return
	}
	var h proto.Hello
	if m.Decode(&h) != nil {
		return
	}
	c.mu.Lock()
	c.hello = h
	c.mu.Unlock()
	s.mu.Lock()
	caps := s.caps
	s.mu.Unlock()
	if proto.WriteMsg(c.nc, proto.Encode(proto.Welcome{Gen: h.Gen, Caps: caps, Client: "c1"})) != nil {
		return
	}
	for {
		m, err := proto.ReadMsg(c.nc)
		if err != nil {
			return
		}
		c.mu.Lock()
		c.types = append(c.types, m.T)
		c.mu.Unlock()
		var reply proto.Msg
		switch m.T {
		case proto.TypePing:
			reply = proto.Encode(proto.Pong{})
		case proto.TypeAIHost:
			var q proto.AIHostReport
			if m.Decode(&q) != nil {
				return
			}
			c.mu.Lock()
			c.reports = append(c.reports, q)
			c.mu.Unlock()
			s.mu.Lock()
			code := s.refuseWith
			s.mu.Unlock()
			reply = proto.OKReply(m.ID, nil)
			if code != "" {
				reply = proto.ErrReply(m.ID, code, "refused by the test")
			}
		case proto.TypeAINotice:
			var q proto.AIHostNotice
			if m.Decode(&q) != nil || q.Check() != nil {
				return
			}
			c.mu.Lock()
			c.told = append(c.told, q)
			c.mu.Unlock()
			s.mu.Lock()
			code := s.refuseTold
			s.mu.Unlock()
			reply = proto.OKReply(m.ID, proto.AIHostNoticeResult{})
			if code != "" {
				reply = proto.ErrReply(m.ID, code, "refused by the test")
			}
		default:
			continue
		}
		if proto.WriteMsg(c.nc, reply) != nil {
			return
		}
	}
}

// refuse makes the fake answer ai.host with an err of code.
func (s *fakeServer) refuse(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseWith = code
}

// refuseNotices makes the fake answer ai.notice with an err of code, or
// with ok for "".
func (s *fakeServer) refuseNotices(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseTold = code
}

// setCaps makes caps those of the next welcomes.
func (s *fakeServer) setCaps(caps ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.caps = caps
}

// connections is the connections accepted so far.
func (s *fakeServer) connections() []*fakeServerConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.conns)
}

// last is the newest report of c, false when it has none.
func (c *fakeServerConn) last() (proto.AIHostReport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reports) == 0 {
		return proto.AIHostReport{}, false
	}
	return c.reports[len(c.reports)-1], true
}

// count is how many messages of type typ c sent after its hello.
func (c *fakeServerConn) count(typ string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.types {
		if t == typ {
			n++
		}
	}
	return n
}

// isEnded reports whether c has ended.
func (c *fakeServerConn) isEnded() bool {
	select {
	case <-c.ended:
		return true
	default:
		return false
	}
}

// fastRegister shortens the timings of the registration for one test.
func fastRegister(t *testing.T) {
	t.Helper()
	min, max, ping := registerRetryMin, registerRetryMax, registerPing
	registerRetryMin, registerRetryMax, registerPing = 10*time.Millisecond, 40*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { registerRetryMin, registerRetryMax, registerPing = min, max, ping })
}

// waitReport waits until the newest report of the fake's newest
// connection satisfies ok, and returns it.
func waitReport(t *testing.T, s *fakeServer, what string, ok func(proto.AIHostReport) bool) proto.AIHostReport {
	t.Helper()
	var got proto.AIHostReport
	waitFor(t, what, func() bool {
		cs := s.connections()
		if len(cs) == 0 {
			return false
		}
		r, has := cs[len(cs)-1].last()
		got = r
		return has && ok(r)
	})
	return got
}

func TestAHostOutsideAPaneRegistersAndSendsEachStatusChange(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAgents, proto.CapAIHosts)
	f := newFakes()
	o := options(t, f)
	o.Register = srv.path
	h := start(t, o)
	fake := f.claude.Started()[0]

	first := waitReport(t, srv, "the registration of the idle conversation", func(r proto.AIHostReport) bool { return true })
	want := proto.AIHostReport{ID: h.ID(), Cwd: o.Cwd, Harness: "claude", Status: proto.StatusIdle, Since: first.Since, Pid: os.Getpid()}
	if first != want || first.Since <= 0 {
		t.Fatalf("the first report is %+v, want %+v", first, want)
	}
	c := srv.connections()[0]
	c.mu.Lock()
	hello := c.hello
	c.mu.Unlock()
	if hello.Kind != proto.KindOneshot || hello.Pane != "" || !slices.Contains(hello.Caps, proto.CapAIHosts) || hello.Gen != proto.Gen {
		t.Fatalf("the hello is %+v, want a one-shot with no pane claiming %s", hello, proto.CapAIHosts)
	}

	// A message: the title, and working while its turn runs.
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "Fix the login bug\nwith more words"})
	if err != nil {
		t.Fatal(err)
	}
	working := waitReport(t, srv, "the title and working", func(r proto.AIHostReport) bool {
		return r.Status == proto.StatusWorking && r.Title == "Fix the login bug"
	})
	if working.Since < first.Since {
		t.Fatalf("since went back from %d to %d", first.Since, working.Since)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion}})
	waitReport(t, srv, "blocked on the question", func(r proto.AIHostReport) bool { return r.Status == proto.StatusBlocked })
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	waitReport(t, srv, "working once answered", func(r proto.AIHostReport) bool { return r.Status == proto.StatusWorking })
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	idle := waitReport(t, srv, "idle after the turn", func(r proto.AIHostReport) bool {
		return r.Status == proto.StatusIdle && r.Title == "Fix the login bug"
	})
	if idle.Since < working.Since {
		t.Fatalf("since went back from %d to %d", working.Since, idle.Since)
	}

	// All of it on one connection, kept open with pings.
	waitFor(t, "pings", func() bool { return c.count(proto.TypePing) >= 3 })
	if n := len(srv.connections()); n != 1 {
		t.Fatalf("the host dialled %d times, want once", n)
	}
	if c.isEnded() {
		t.Fatal("the connection ended while the host runs")
	}
}

func TestAHostReRegistersAfterTheServerRestarts(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts)
	f := newFakes()
	o := options(t, f)
	o.Register = srv.path
	h := start(t, o)
	waitReport(t, srv, "the registration", func(r proto.AIHostReport) bool { return r.Status == proto.StatusIdle })

	// The server ends; the conversation starts working while there is
	// none, and a new server comes up at the same socket.
	srv.stop()
	end := working(f.claude.Started()[0])
	defer end()
	waitFor(t, "working", func() bool { return h.Conversation().Snapshot().Status == conv.Working })
	time.Sleep(50 * time.Millisecond) // a few dials that find no server
	srv.listen()
	r := waitReport(t, srv, "the registration with the new server", func(r proto.AIHostReport) bool {
		return r.Status == proto.StatusWorking
	})
	if r.ID != h.ID() {
		t.Fatalf("the new server got %+v", r)
	}
	if cs := srv.connections(); !cs[0].isEnded() || cs[len(cs)-1].isEnded() {
		t.Fatal("the old connection is open or the new one is not")
	}
}

func TestAHostInAPaneOrWithoutARegisterPathNeverDials(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts)

	f := newFakes()
	o := options(t, f)
	o.Register, o.InPane = srv.path, true
	h := start(t, o)
	end := working(f.claude.Started()[0])
	waitFor(t, "working", func() bool { return h.Conversation().Snapshot().Status == conv.Working })
	end()
	if h.reg != nil {
		t.Fatal("a host in a pane has a registration")
	}

	f = newFakes()
	o = options(t, f)
	h = start(t, o)
	end = working(f.claude.Started()[0])
	waitFor(t, "working", func() bool { return h.Conversation().Snapshot().Status == conv.Working })
	end()
	if h.reg != nil {
		t.Fatal("a host without a register path has a registration")
	}

	time.Sleep(100 * time.Millisecond)
	if n := len(srv.connections()); n != 0 {
		t.Fatalf("the server was dialled %d times", n)
	}
}

func TestAServerWithoutAiHostsIsLeftAloneAfterItsWelcome(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAgents)
	f := newFakes()
	o := options(t, f)
	o.Register = srv.path
	var logged []string
	var lmu sync.Mutex
	o.Log = func(format string, args ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, format)
	}
	h := start(t, o)
	waitFor(t, "the hello", func() bool { return len(srv.connections()) == 1 })
	c := srv.connections()[0]
	waitFor(t, "the host closes the connection", c.isEnded)

	// Status changes and many retry delays later: still nothing.
	end := working(f.claude.Started()[0])
	waitFor(t, "working", func() bool { return h.Conversation().Snapshot().Status == conv.Working })
	end()
	time.Sleep(200 * time.Millisecond)
	if n := len(srv.connections()); n != 1 {
		t.Fatalf("the older server was dialled %d times, want once", n)
	}
	c.mu.Lock()
	types := slices.Clone(c.types)
	c.mu.Unlock()
	if len(types) != 0 {
		t.Fatalf("the older server was sent %q after its welcome", types)
	}
	if n := countLogged(&lmu, &logged, "regist"); n != 0 {
		t.Fatalf("an older server was logged %d times", n)
	}
}

func TestARefusedReportIsLoggedOnceAndNotSentAgain(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts)
	srv.refuse(proto.CodeInvalid)
	f := newFakes()
	o := options(t, f)
	o.Register = srv.path
	var logged []string
	var lmu sync.Mutex
	o.Log = func(format string, args ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, format)
	}
	start(t, o)
	waitFor(t, "the refused connection ends", func() bool {
		cs := srv.connections()
		return len(cs) == 1 && cs[0].isEnded()
	})
	time.Sleep(150 * time.Millisecond)
	if n := len(srv.connections()); n != 1 {
		t.Fatalf("a refusing server was dialled %d times, want once", n)
	}
	if n := countLogged(&lmu, &logged, "refused the registration"); n != 1 {
		t.Fatalf("the refusal was logged %d times, want once", n)
	}

	// A server at its limit is asked again later.
	srv2 := newFakeServer(t, proto.CapAIHosts)
	srv2.refuse(proto.CodeLimit)
	f = newFakes()
	o = options(t, f)
	o.Register = srv2.path
	start(t, o)
	waitFor(t, "a second try at a full server", func() bool { return len(srv2.connections()) >= 2 })
}

func TestTheRegistrationEndsWithTheHost(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts)
	f := newFakes()
	o := options(t, f)
	o.Register = srv.path
	h := start(t, o)
	waitReport(t, srv, "the registration", func(r proto.AIHostReport) bool { return true })
	c := srv.connections()[0]

	stop(t, h)
	// The host closed its end before Done: the server sees it within
	// moments, and nothing reports the ended conversation.
	select {
	case <-c.ended:
	case <-time.After(time.Second):
		t.Fatal("the connection outlived the host by a second")
	}
	if r, _ := c.last(); r.Status != proto.StatusIdle {
		t.Fatalf("the last report is %+v", r)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(srv.connections()); n != 1 {
		t.Fatalf("the server was dialled %d times after the end, want once in all", n)
	}
}

func TestAMessageAboveTheBoundEndsTheConnection(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	go func() {
		// A length prefix of 1 MiB, and no body: the reader must refuse it
		// by the prefix alone.
		b.Write([]byte{0, 0x10, 0, 0})
		b.Close()
	}()
	if _, err := readSmall(a); !errors.Is(err, proto.ErrTooLarge) {
		t.Fatalf("a message of 1 MiB read as %v, want %v", err, proto.ErrTooLarge)
	}
	c, d := net.Pipe()
	defer c.Close()
	go func() {
		proto.WriteMsg(d, proto.Encode(proto.Pong{}))
		d.Close()
	}()
	if m, err := readSmall(c); err != nil || m.T != proto.TypePong {
		t.Fatalf("a pong read as %+v, %v", m, err)
	}
	if _, err := readSmall(c); !errors.Is(err, io.EOF) {
		t.Fatalf("the end read as %v, want EOF", err)
	}
}

func TestALongTitleIsCutAtARuneWithinTheBound(t *testing.T) {
	long := strings.Repeat("é", proto.MaxAIHostTitle) // two bytes each
	got := cutBytes(long, proto.MaxAIHostTitle)
	if len(got) > proto.MaxAIHostTitle || !strings.HasPrefix(long, got) || len(got) != proto.MaxAIHostTitle {
		t.Fatalf("cut to %d bytes", len(got))
	}
	odd := "a" + long
	if got := cutBytes(odd, proto.MaxAIHostTitle); len(got) != proto.MaxAIHostTitle-1 || !strings.HasPrefix(odd, got) {
		t.Fatalf("cut through a rune: %d bytes", len(got))
	}
}

func TestAServerOfAnotherUidIsToldNothing(t *testing.T) {
	for _, c := range []struct {
		name  string
		uid   func(*net.UnixConn) (uint32, error)
		again bool   // the host dials again
		log   string // what the one line logged says
	}{
		{"another uid", func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()) + 1, nil }, false, "another user"},
		{"no uid", func(*net.UnixConn) (uint32, error) { return 0, errors.New("no credentials") }, true, "could not be checked"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvInhibit, "0")
			fastRegister(t)
			srv := newFakeServer(t, proto.CapAIHosts)
			f := newFakes()
			o := options(t, f)
			o.Register = srv.path
			o.PeerUID = c.uid
			var logged []string
			var lmu sync.Mutex
			o.Log = func(format string, args ...any) {
				lmu.Lock()
				defer lmu.Unlock()
				logged = append(logged, format)
			}
			h := start(t, o)
			waitFor(t, "a dial", func() bool { return len(srv.connections()) >= 1 })
			end := working(f.claude.Started()[0])
			waitFor(t, "working", func() bool { return h.Conversation().Snapshot().Status == conv.Working })
			end()
			time.Sleep(200 * time.Millisecond) // many retry delays

			// Not even the hello: the id, directory, pid and title of the
			// conversation go only to a server of this user.
			cs := srv.connections()
			for i, sc := range cs {
				sc.mu.Lock()
				hello, reports, types := sc.hello, len(sc.reports), len(sc.types)
				sc.mu.Unlock()
				if hello.Kind != "" || reports != 0 || types != 0 {
					t.Fatalf("connection %d of a server of another uid got the hello %+v, %d reports and %d messages", i, hello, reports, types)
				}
			}
			if !c.again && len(cs) != 1 {
				t.Fatalf("a server of another uid was dialled %d times, want once", len(cs))
			}
			if c.again && len(cs) < 2 {
				t.Fatalf("a server whose uid could not be read was dialled %d times, want again", len(cs))
			}
			if n := countLogged(&lmu, &logged, c.log); n != 1 {
				t.Fatalf("the server was logged %d times as %q, want once: %q", n, c.log, logged)
			}
		})
	}
}
