package server

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"devtools/internal/proto"
)

// The ssh agent. With an `ssh-agent <path>` line in the config, boot
// listens on that path (Options.SSHAgent) and the server hands every
// connection made there to the ssh agent of the window the user worked in
// last: the programs of the panes, and whatever else uses that socket,
// sign with the keys of the machine the user sits at, wherever the window
// runs.
//
// A window names its agent in hello.agent: a window of this machine its
// SSH_AUTH_SOCK, a window of another machine the agent its ssh login
// forwards, which devtools bridge puts in. A window of this machine that
// names none, or names this socket itself (a terminal here whose
// SSH_AUTH_SOCK is this socket), gets the fallback agent of
// Options.SSHAgentFallback: the agent of this machine. A window of another
// machine that forwards no agent has none to offer and is passed over.
//
// "Worked in last" is the latest of: the window connected (less what
// hello.idle says, so a window that only reconnects keeps its place), its
// input to this server, the focus it gained, and input.activity, the input
// it sent elsewhere (to another machine, to the hub). Each connection
// tries the agents in that order, the latest first, and takes the first
// one that accepts the connection; then the fallback. The choice is made
// once per connection: an ssh-agent conversation is short, and ssh opens
// one per use.

// The bounds of the agent's connections.
const (
	// agentDial bounds the connect to one agent; a forwarded agent whose
	// login hangs is passed over.
	agentDial = 2 * time.Second
	// agentDrain bounds the rest of a relay once one side ended its
	// writing: an agent that never answers or closes holds no slot for good.
	agentDrain = time.Minute
	// maxAgentConns bounds the agent connections in flight. Agents that
	// forward back to this socket (a chain of ssh logins that ends here)
	// would open connections without end; at this bound the newest is
	// closed, and the chain ends with it.
	maxAgentConns = 64
)

// agentState is what the server keeps of the agent's connections, under
// its own lock: the accept loop and the relays run outside the loop.
type agentState struct {
	mu     sync.Mutex
	conns  map[net.Conn]bool // both ends of every relay, closed at the stop
	n      int               // relays in flight
	closed bool
}

// serveAgent accepts on the agent's listener until the server stops.
func (s *Server) serveAgent(l net.Listener) {
	for {
		nc, err := l.Accept()
		if err != nil {
			if s.stopping.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-s.quit:
				return
			case <-time.After(acceptRetry):
			}
			continue
		}
		if !s.agent.enter(nc) {
			nc.Close()
			continue
		}
		go s.relayAgent(nc)
	}
}

// enter admits a relay of nc; false at the bound or after the stop.
func (a *agentState) enter(nc net.Conn) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.n >= maxAgentConns {
		return false
	}
	if a.conns == nil {
		a.conns = map[net.Conn]bool{}
	}
	a.n++
	a.conns[nc] = true
	return true
}

// add tracks the agent's end of a relay; false after the stop.
func (a *agentState) add(c net.Conn) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.conns[c] = true
	return true
}

// leave ends a relay: its connections are closed and forgotten.
func (a *agentState) leave(cs ...net.Conn) {
	a.mu.Lock()
	a.n--
	for _, c := range cs {
		if c != nil {
			delete(a.conns, c)
			c.Close()
		}
	}
	a.mu.Unlock()
}

// close ends every relay; no new one starts.
func (a *agentState) close() {
	a.mu.Lock()
	a.closed = true
	for c := range a.conns {
		c.Close()
	}
	a.mu.Unlock()
}

// stopAgent closes the agent's listener and every relay. The listener
// removes its socket as it closes.
func (s *Server) stopAgent() {
	if s.o.SSHAgent != nil {
		s.o.SSHAgent.Close()
	}
	s.agent.close()
}

// relayAgent hands nc to the first agent that accepts, and copies both ways
// until either side ends.
func (s *Server) relayAgent(nc net.Conn) {
	var up net.Conn
	defer func() { s.agent.leave(nc, up) }()
	order := make(chan []string, 1)
	s.post(func(c *core) { order <- c.agentOrder() })
	var agents []string
	select {
	case agents = <-order:
	case <-s.quit:
		return
	}
	up = s.dialAgent(agents)
	if up == nil {
		return
	}
	if !s.agent.add(up) {
		return
	}
	splice(nc, up)
}

// dialAgent connects to the first of agents that accepts, then to the
// fallback; "" in agents stands for the fallback. Nil when none accepts.
func (s *Server) dialAgent(agents []string) net.Conn {
	tried := map[string]bool{}
	for _, path := range append(agents, "") {
		if path == "" || s.ownAgent(path) {
			path = s.o.SSHAgentFallback
		}
		if path == "" || tried[path] || s.ownAgent(path) {
			continue
		}
		tried[path] = true
		c, err := net.DialTimeout("unix", path, agentDial)
		if err == nil {
			return c
		}
		s.log.Info("ssh agent: passed over an agent that does not answer", "agent", path, "err", err.Error())
	}
	s.log.Warn("ssh agent: no agent answers; the connection is closed")
	return nil
}

// ownAgent reports whether path is the socket the server hands the agent
// out on, by name or as the same file (a symlink to it).
func (s *Server) ownAgent(path string) bool {
	own := s.o.SSHAgentPath
	if own == "" {
		return false
	}
	if filepath.Clean(path) == filepath.Clean(own) {
		return true
	}
	a, err := os.Stat(path)
	if err != nil {
		return false
	}
	b, err := os.Stat(own)
	return err == nil && os.SameFile(a, b)
}

// splice copies a to b and b to a. When one side ends its writing the other
// learns it and has agentDrain to answer (an agent may be waiting for the
// user to confirm); then, or when either side fails, both are closed.
func splice(a, b net.Conn) {
	done := make(chan error, 2)
	copyHalf := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- err
	}
	go copyHalf(a, b)
	go copyHalf(b, a)
	if err := <-done; err != nil {
		a.Close()
		b.Close()
	} else {
		deadline := time.Now().Add(agentDrain)
		a.SetDeadline(deadline)
		b.SetDeadline(deadline)
	}
	<-done
}

// agentOrder is the agents of the interactive connections, the one the
// user worked in last first; "" stands for the fallback. On the loop.
func (c *core) agentOrder() []string {
	list := c.reg.list()
	var cs []*conn
	for i := len(list) - 1; i >= 0; i-- { // the newest first among equals
		if cn := list[i]; cn.kind == proto.KindInteractive && !cn.gone {
			cs = append(cs, cn)
		}
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].active.After(cs[j].active) })
	var out []string
	for _, cn := range cs {
		agent := cn.hello.Agent
		if !filepath.IsAbs(agent) {
			agent = ""
		}
		if agent == "" && cn.remote {
			continue // forwards no agent
		}
		out = append(out, agent)
	}
	return out
}

// activeAt is when the window of a hello was last active, as far as the
// hello says: now, less hello.idle.
func activeAt(h proto.Hello, now time.Time) time.Time {
	if h.Idle == nil {
		return now
	}
	return now.Add(-ageOf(*h.Idle))
}

// ageOf is an age of the wire in milliseconds as a duration: none for a
// negative one, at most a year for one that is nonsense or overflows.
func ageOf(ms int64) time.Duration {
	const most = 365 * 24 * time.Hour
	if ms <= 0 {
		return 0
	}
	if ms > int64(most/time.Millisecond) {
		return most
	}
	return time.Duration(ms) * time.Millisecond
}

// worked records input the user typed into the window of cn at t, for the
// ssh agent and for whether somebody is at this machine (notice.go).
func (c *core) worked(cn *conn, t time.Time) {
	cn.activeAt(t)
	c.atDesk(cn)
}

// activeAt records input of the window at t; an older report than what is
// known changes nothing.
func (cn *conn) activeAt(t time.Time) {
	if t.After(cn.active) {
		cn.active = t
	}
}
