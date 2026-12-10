package host

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// helloTimeout bounds the wait for a peer's ai.hello.
const helloTimeout = 10 * time.Second

// endpoint is a host's unix socket (section 2, "Host endpoint"): it
// serves the host's Conversation to wire clients. A peer is accepted only
// when its uid, as the kernel recorded it, is this process's.
type endpoint struct {
	h       *Host
	conv    conv.Conversation
	ln      *net.UnixListener
	path    string
	created os.FileInfo // the socket as listen made it
	ownUID  func() uint32
	peerUID func(*net.UnixConn) (uint32, error)

	mu      sync.Mutex
	closing bool // no more ai.hello: the host is stopping
	conns   map[*net.UnixConn]struct{}
	wg      sync.WaitGroup
}

// listen makes the socket at path, mode 0600, in a directory Sockets.Path
// made 0700.
func listen(h *Host, path string) (*endpoint, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	ln := l.(*net.UnixListener)
	// The socket is removed by stopAccepting, first in the stop sequence
	// and only when it is still the file made here; Close must not unlink
	// a path by name.
	ln.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		os.Remove(path)
		return nil, err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		ln.Close()
		return nil, err
	}
	e := &endpoint{
		h: h, conv: h.Conversation(), ln: ln, path: path, created: fi,
		ownUID: h.o.OwnUID, peerUID: h.o.PeerUID,
		conns: map[*net.UnixConn]struct{}{},
	}
	if e.ownUID == nil {
		e.ownUID = func() uint32 { return uint32(os.Getuid()) }
	}
	if e.peerUID == nil {
		e.peerUID = platform.PeerUID
	}
	return e, nil
}

// serve accepts connections until stopAccepting.
func (e *endpoint) serve() {
	for {
		c, err := e.ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			// EMFILE and the like: wait a little rather than spin.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		uid, err := e.peerUID(c)
		if err != nil || uid != e.ownUID() {
			c.Close()
			continue
		}
		e.mu.Lock()
		if e.closing {
			e.mu.Unlock()
			c.Close()
			continue
		}
		e.conns[c] = struct{}{}
		e.wg.Add(1)
		e.mu.Unlock()
		go e.handle(c)
	}
}

// stopAccepting is the first step of the stop sequence: no more
// connections and no more ai.hello, and the socket removed. The socket is
// removed only while it is the file listen made, so a host never removes
// another's, and with the generation in its name it never is another's.
func (e *endpoint) stopAccepting() {
	e.mu.Lock()
	e.closing = true
	e.mu.Unlock()
	e.ln.Close()
	if fi, err := os.Lstat(e.path); err == nil && os.SameFile(fi, e.created) {
		store.RemoveSocket(filepath.Dir(e.path), e.h.key, e.h.gen)
	}
}

// close ends every connection and waits for their handlers.
func (e *endpoint) close() {
	e.mu.Lock()
	e.closing = true
	for c := range e.conns {
		c.Close()
	}
	e.mu.Unlock()
	e.wg.Wait()
}

// peer is one connection.
type peer struct {
	e    *endpoint
	c    *net.UnixConn
	wmu  sync.Mutex
	ctx  context.Context
	sub  *conv.Sub
	pump sync.WaitGroup

	// pin is the snapshot of the item read in progress (ai.item), kept from
	// its first chunk until its last so that every chunk is of the same
	// snapshot. Requests are answered one at a time, so only handle uses
	// it. It holds at most wire.MaxItem bytes, until the read ends, another
	// read begins or the connection ends.
	pin wire.ItemJSON
}

func (p *peer) write(m proto.Msg) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	return proto.WriteMsg(p.c, m)
}

func (p *peer) fail(id uint64, code, text string) error {
	return p.write(proto.ErrReply(id, code, text))
}

// handle serves one connection: ai.hello first, then requests one at a
// time, in order.
func (e *endpoint) handle(c *net.UnixConn) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &peer{e: e, c: c, ctx: ctx}
	defer func() {
		cancel()
		c.Close()
		if p.sub != nil {
			p.sub.Close()
		}
		p.pump.Wait()
		e.mu.Lock()
		delete(e.conns, c)
		e.mu.Unlock()
		e.wg.Done()
	}()

	c.SetReadDeadline(time.Now().Add(helloTimeout))
	m, err := proto.ReadMsg(c)
	if err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	if !p.hello(m) {
		return
	}
	for {
		m, err := proto.ReadMsg(c)
		if err != nil {
			return
		}
		if m.ID == 0 {
			continue // only requests are read; nothing else is sent to a host
		}
		if err := p.request(m); err != nil {
			return
		}
	}
}

// hello answers the first message and reports whether the connection
// goes on.
func (p *peer) hello(m proto.Msg) bool {
	if m.T != wire.TypeHello || m.ID == 0 {
		p.fail(m.ID, wire.CodeHello, "ai.hello comes first")
		return false
	}
	var hl wire.Hello
	if err := m.Decode(&hl); err != nil {
		p.fail(m.ID, proto.CodeInvalid, err.Error())
		return false
	}
	switch {
	case hl.Version != wire.Version:
		p.fail(m.ID, proto.CodeInvalid, "this host speaks version 1 of ai.*")
		return false
	case hl.Credential != "" || hl.Role == wire.RoleTool:
		// P2: the devtools MCP process says hello with the credential the
		// host gave it, and gets the tools.
		p.fail(m.ID, proto.CodeUnsupported, "credentials come with the devtools tools")
		return false
	case hl.Role != wire.RoleView:
		p.fail(m.ID, proto.CodeInvalid, "no role "+hl.Role)
		return false
	}
	p.e.mu.Lock()
	closing := p.e.closing
	p.e.mu.Unlock()
	if closing {
		p.fail(m.ID, wire.CodeEnded, "the host is stopping")
		return false
	}
	h := p.e.h
	err := p.write(proto.OKReply(m.ID, wire.Welcome{
		Version: wire.Version, Conversation: h.id, Gen: h.gen, Harness: h.harness,
	}))
	return err == nil
}

// request answers one request; an error ends the connection.
func (p *peer) request(m proto.Msg) error {
	cv := p.e.conv
	switch m.T {
	case wire.TypeHello:
		return p.fail(m.ID, wire.CodeHello, "ai.hello comes once")
	case wire.TypeState:
		return p.write(wire.FitState(m.ID, cv.Snapshot()))
	case wire.TypeWatch:
		if p.sub == nil {
			p.sub = cv.Subscribe()
			p.pump.Add(1)
			go p.events(p.sub)
		}
		return p.write(proto.OKReply(m.ID, nil))
	case wire.TypeSend:
		var r wire.Send
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		if !r.Delivery.Valid() {
			return p.fail(m.ID, proto.CodeInvalid, "no delivery "+string(r.Delivery))
		}
		ref, err := cv.Send(p.ctx, harness.Input{Text: r.Text, Delivery: r.Delivery})
		if err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, wire.SendReply{Ref: ref}))
	case wire.TypeAnswer:
		var r wire.Answer
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		err := cv.Answer(p.ctx, r.Request, harness.Answer{Answers: r.Answers, Decision: r.Decision, Content: r.Content})
		if err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, nil))
	case wire.TypeInterrupt:
		var r wire.Interrupt
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		if err := cv.Interrupt(p.ctx, r.CancelQueued); err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, nil))
	case wire.TypeItem:
		var r wire.Item
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		j := p.pin
		if r.Offset == 0 || r.ID != j.ID || r.Sum != j.Sum {
			it, err := cv.Item(p.ctx, r.ID)
			if err != nil {
				return p.failWith(m.ID, err)
			}
			if j, err = wire.EncodeItem(it); err != nil {
				return p.fail(m.ID, proto.CodeInternal, err.Error())
			}
			switch {
			case r.Offset > 0 && r.Sum == "":
				return p.fail(m.ID, proto.CodeInvalid, "a later chunk of an item names the sum of its first")
			case r.Offset > 0 && r.Sum != j.Sum:
				return p.fail(m.ID, wire.CodeChanged, "the item "+r.ID+" has changed since its first chunk")
			}
		}
		chunk, err := j.Chunk(r.Offset)
		if err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		p.pin = j
		if j.Last(chunk) {
			p.pin = wire.ItemJSON{}
		}
		return p.write(proto.OKReply(m.ID, chunk))
	case wire.TypeSwitch:
		return p.fail(m.ID, proto.CodeUnsupported, "switching harness comes in P2")
	case wire.TypeTool:
		return p.fail(m.ID, proto.CodeUnsupported, "the devtools tools come in P2")
	}
	return p.fail(m.ID, proto.CodeUnsupported, "no request "+m.T)
}

// failWith answers a request that failed with err.
func (p *peer) failWith(id uint64, err error) error {
	switch {
	case errors.Is(err, conv.ErrEnded):
		return p.fail(id, wire.CodeEnded, err.Error())
	case errors.Is(err, conv.ErrNoItem):
		return p.fail(id, wire.CodeNoItem, err.Error())
	case errors.Is(err, conv.ErrUnsupported):
		return p.fail(id, proto.CodeUnsupported, err.Error())
	}
	return p.fail(id, proto.CodeInternal, err.Error())
}

// events streams the subscription to the peer, cut to fit the wire,
// until it ends or the connection does. An event it cannot write ends the
// connection: a watcher must never be left subscribed to a stream that no
// longer flows, and the client sees the end and connects again.
func (p *peer) events(sub *conv.Sub) {
	defer p.pump.Done()
	for {
		ev, err := sub.Next(p.ctx)
		if err != nil {
			return
		}
		if err := p.write(wire.EncodeEvent(ev)); err != nil {
			p.c.Close()
			return
		}
	}
}
