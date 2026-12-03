package server

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
)

// sshAgentServer is a test server that hands out the ssh agent at sock, with
// the fake agent "fallback" as its fallback.
type sshAgentServer struct {
	*testServer
	dir  string // where the fake agents live
	sock string // the agent socket of the server
}

func newSSHAgentServer(t *testing.T) *sshAgentServer {
	t.Helper()
	dir := testkit.ShortTempDir(t)
	as := &sshAgentServer{dir: dir, sock: filepath.Join(dir, "agent.sock")}
	fallback := as.agent(t, "fallback")
	l, err := net.Listen("unix", as.sock)
	if err != nil {
		t.Fatal(err)
	}
	as.testServer = newTestServer(t, func(o *Options) {
		o.SSHAgent = l
		o.SSHAgentPath = as.sock
		o.SSHAgentFallback = fallback
	})
	return as
}

// agent starts a fake ssh agent: it reads one line and answers
// "<name>:<line>", so a test sees both which agent answered and that the
// request reached it. It returns the agent's socket.
func (as *sshAgentServer) agent(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(as.dir, name+".sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				line, _ := bufio.NewReader(c).ReadString('\n')
				io.WriteString(c, name+":"+line)
			}()
		}
	}()
	return path
}

// ask makes one connection to the server's agent socket and returns the
// name of the agent that answered, "" when the server closed it.
func (as *sshAgentServer) ask(t *testing.T) string {
	t.Helper()
	c, err := net.Dial("unix", as.sock)
	if err != nil {
		t.Fatalf("the agent socket does not answer: %v", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "sign\n"); err != nil {
		return ""
	}
	got, _ := io.ReadAll(c)
	s := string(got)
	if s == "" {
		return ""
	}
	if len(s) < len(":sign\n") || s[len(s)-len(":sign\n"):] != ":sign\n" {
		t.Fatalf("the agent answered %q: the request did not reach it intact", s)
	}
	return s[:len(s)-len(":sign\n")]
}

// window connects an interactive window with the agent and the hello's
// idle, nil for none.
func (as *sshAgentServer) window(t *testing.T, agent string, remote bool, idle *int64) *prototest.Client {
	t.Helper()
	h := prototest.Interactive()
	h.Agent, h.Remote, h.Idle = agent, remote, idle
	c := prototest.Dial(t, as.socket, h)
	as.sync(c)
	return c
}

// later lets the clock move on, so that two events of a test never share
// a time.
func later() { time.Sleep(5 * time.Millisecond) }

func TestTheAgentIsTheFallbackWithoutWindows(t *testing.T) {
	as := newSSHAgentServer(t)
	if got := as.ask(t); got != "fallback" {
		t.Fatalf("agent %q, want the fallback", got)
	}
}

func TestTheAgentIsTheOneOfTheWindowWorkedInLast(t *testing.T) {
	as := newSSHAgentServer(t)
	a := as.window(t, as.agent(t, "a"), false, nil)
	later()
	b := as.window(t, as.agent(t, "b"), true, nil)
	if got := as.ask(t); got != "b" {
		t.Fatalf("agent %q, want b, the window that connected last", got)
	}

	later()
	a.Send(proto.Activity{}) // input to another machine, or the hub
	as.sync(a)
	if got := as.ask(t); got != "a" {
		t.Fatalf("after input.activity of a: agent %q, want a", got)
	}

	later()
	b.Send(proto.Activity{})
	as.sync(b)
	if got := as.ask(t); got != "b" {
		t.Fatalf("after input.activity of b: agent %q, want b", got)
	}

	// a types into a pane of this server
	c := as.oneshot()
	s, _, p := as.open(c)
	as.view(a, s, 80, 24)
	later()
	a.Type(p, "x")
	as.sync(a)
	if got := as.ask(t); got != "a" {
		t.Fatalf("after a typed: agent %q, want a", got)
	}

	// a focus lost is no input
	later()
	b.Send(proto.Focus{Focused: false})
	as.sync(b)
	if got := as.ask(t); got != "a" {
		t.Fatalf("after b lost the focus: agent %q, want a", got)
	}

	a.Close()
	testkit.Eventually(t, 5*time.Second, "the agent of a closed window is no longer handed out", func() bool {
		return as.ask(t) == "b"
	})
}

// A window that connects again keeps its place: hello.idle says how long
// ago its input was.
func TestAWindowThatConnectsAgainKeepsItsPlace(t *testing.T) {
	as := newSSHAgentServer(t)
	zero, hour := int64(0), int64(time.Hour/time.Millisecond)
	as.window(t, as.agent(t, "a"), false, &zero)
	later()
	as.window(t, as.agent(t, "b"), true, &hour)
	if got := as.ask(t); got != "a" {
		t.Fatalf("agent %q, want a: b reconnected, but had no input for an hour", got)
	}
}

// A window of this machine without an agent of its own, or with this
// socket as its agent, is the fallback; one of another machine that
// forwards none is passed over.
func TestAWindowWithoutAnAgent(t *testing.T) {
	t.Run("of this machine", func(t *testing.T) {
		as := newSSHAgentServer(t)
		as.window(t, as.agent(t, "a"), true, nil)
		later()
		as.window(t, "", false, nil)
		if got := as.ask(t); got != "fallback" {
			t.Fatalf("agent %q, want the fallback", got)
		}
	})
	t.Run("with this socket", func(t *testing.T) {
		as := newSSHAgentServer(t)
		as.window(t, as.agent(t, "a"), true, nil)
		later()
		link := filepath.Join(as.dir, "link.sock")
		if err := os.Symlink(as.sock, link); err != nil {
			t.Fatal(err)
		}
		as.window(t, link, false, nil)
		if got := as.ask(t); got != "fallback" {
			t.Fatalf("agent %q, want the fallback, not a loop", got)
		}
	})
	t.Run("of another machine", func(t *testing.T) {
		as := newSSHAgentServer(t)
		as.window(t, as.agent(t, "a"), false, nil)
		later()
		as.window(t, "", true, nil)
		if got := as.ask(t); got != "a" {
			t.Fatalf("agent %q, want a: the remote window forwards none", got)
		}
	})
}

func TestAnAgentThatDoesNotAnswerIsPassedOver(t *testing.T) {
	as := newSSHAgentServer(t)
	as.window(t, as.agent(t, "a"), true, nil)
	later()
	as.window(t, filepath.Join(as.dir, "gone.sock"), true, nil)
	if got := as.ask(t); got != "a" {
		t.Fatalf("agent %q, want a", got)
	}
}

func TestOnlyAServerWithTheAgentClaimsActivity(t *testing.T) {
	as := newSSHAgentServer(t)
	if caps := as.interactive().Welcome().Caps; !slices.Contains(caps, proto.CapActivity) {
		t.Errorf("a server with the agent claims %v, without activity", caps)
	}
	ts := newTestServer(t)
	if caps := ts.interactive().Welcome().Caps; slices.Contains(caps, proto.CapActivity) {
		t.Errorf("a server without the agent claims %v", caps)
	}
}

// input.activity is no input for the size or the automatic upgrade.
func TestActivityIsNoInputForTheServer(t *testing.T) {
	as := newSSHAgentServer(t)
	a := as.window(t, "", false, nil)
	var before time.Time
	as.do(func(c *core) { before = c.reg.list()[0].lastInput })
	later()
	a.Send(proto.Activity{})
	as.sync(a)
	as.do(func(c *core) {
		if cn := c.reg.list()[0]; !cn.lastInput.Equal(before) {
			t.Errorf("input.activity moved the last input from %v to %v", before, cn.lastInput)
		}
	})
}

// The agent socket closes with the server.
func TestTheAgentStopsWithTheServer(t *testing.T) {
	as := newSSHAgentServer(t)
	as.s.halt()
	if c, err := net.Dial("unix", as.sock); err == nil {
		c.Close()
		t.Fatal("the agent socket still answers after the stop")
	}
}

// A window that reconnects sends input.focus and view.set as part of its
// resume; neither is input of the user and neither moves it up.
func TestAResumeIsNoInput(t *testing.T) {
	as := newSSHAgentServer(t)
	hour := int64(time.Hour / time.Millisecond)
	a := as.window(t, as.agent(t, "a"), false, nil)
	later()
	b := as.window(t, as.agent(t, "b"), true, &hour)
	c := as.oneshot()
	s, _, _ := as.open(c)
	later()
	b.Send(proto.Focus{Focused: true})
	as.view(b, s, 80, 24)
	as.sync(b)
	if got := as.ask(t); got != "a" {
		t.Fatalf("agent %q, want a: b only resumed", got)
	}
	_ = a
}

// input.activity says how old its input is: a late report of older input
// does not beat newer input of another window.
func TestALateActivityKeepsItsAge(t *testing.T) {
	as := newSSHAgentServer(t)
	a := as.window(t, as.agent(t, "a"), false, nil)
	b := as.window(t, as.agent(t, "b"), true, nil)
	later()
	b.Send(proto.Activity{})
	as.sync(b)
	a.Send(proto.Activity{Ago: 1000}) // a's input was a second ago, before b's
	as.sync(a)
	if got := as.ask(t); got != "b" {
		t.Fatalf("agent %q, want b, whose input was the newer", got)
	}
}
