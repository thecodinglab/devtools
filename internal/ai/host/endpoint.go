package host

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// helloTimeout bounds the wait for a peer's ai.hello.
const helloTimeout = 10 * time.Second

// maxToolCalls bounds the ai.tool requests of one connection that run at
// once; one more is refused. The MCP process opens a connection per call,
// so it never has more than one on a connection.
const maxToolCalls = 16

// interruptWait bounds how long an ai.interrupt waits for the harness to
// take it (and before that for a switch that swaps the harness, or for a
// message about to go): a harness that never answers is reported as an
// error rather than holding the connection's requests for good. It is a
// variable for the tests only.
var interruptWait = 30 * time.Second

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
	pumps   map[chan struct{}]struct{} // closed by each event pump when it returns
	wg      sync.WaitGroup
}

// pumpDrain bounds how long close lets the event pumps write what their
// queues still hold before it ends the connections: the host's last
// events, its status ended among them, so that a view sees how the
// conversation ended rather than only that its connection did. A pump
// whose peer does not read is cut off by the end of its connection. It is
// short: close comes after the harness has been stopped, and the stop
// sequence must stay within what a pane allows (section 2).
const pumpDrain = 100 * time.Millisecond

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
		pumps: map[chan struct{}]struct{}{},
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

// close ends every connection and waits for their handlers. The host has
// ended every subscription before, so each event pump returns once it
// has written what its queue holds; close gives them pumpDrain for it, all
// of them together: once it has passed, it waits for no pump, and a pump
// still blocked in a write to a peer that does not read ends with the
// connection it closes.
func (e *endpoint) close() {
	e.mu.Lock()
	e.closing = true
	pumps := make([]chan struct{}, 0, len(e.pumps))
	for done := range e.pumps {
		pumps = append(pumps, done)
	}
	e.mu.Unlock()
	drain, stop := context.WithTimeout(context.Background(), pumpDrain)
	defer stop()
wait:
	for _, done := range pumps {
		select {
		case <-done:
		case <-drain.Done():
			break wait
		}
	}
	e.mu.Lock()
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

	// role is the role its hello was accepted as: a view's connection takes
	// every request but ai.tool, a tool's only ai.tool. cred is the
	// credential a tool's hello was accepted with: the connection belongs
	// to that harness session, and each ai.tool checks that the session
	// still runs the conversation, so that a connection kept open across a
	// switch or a resume runs no call for the session after it. calls are its
	// ai.tool requests and its ai.switch that run, each on a goroutine of
	// its own under ctx, which ends when the connection does; handle waits
	// for them before it lets the endpoint close.
	role    string
	cred    string
	calls   sync.WaitGroup
	running atomic.Int32
	// reads counts the ai.agent requests that run, each on a goroutine of
	// its own under ctx too, at most wire.MaxAgentReads (startAgent).
	reads atomic.Int32

	// sends holds the ai.send requests and the control calls (ai.model,
	// ai.compact, ai.command, ai.complete) that wait for the sender, which
	// runs them one at a time, in the order they came, off the read loop:
	// either waits in the host for a switch to end, and the switch may wait
	// for an answer or an interrupt that this connection sends after it. It
	// holds at most wire.MaxQueuedSends - 1 besides the one that runs; nil
	// until the first of them. Only handle sends on it.
	sends chan queuedCall

	// cancels holds the cancel of each ai.send, control call, ai.switch
	// and ai.agent that waits or runs, by its request id, for ai.cancel.
	cmu     sync.Mutex
	cancels map[uint64]context.CancelFunc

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

// errTextMax bounds the text of an error reply, cut on a character
// boundary: an error may echo what the request carried (a command's name,
// say, up to nearly proto.MaxMessage), and its reply must still fit the
// wire, or the sender would end the connection over an error the client
// should simply get. Even with every byte escaped by JSON, six bytes for
// one, the text stays far below proto.MaxMessage. The code is kept whole.
const errTextMax = 4 << 10

func (p *peer) fail(id uint64, code, text string) error {
	return p.write(proto.ErrReply(id, code, conv.CutText(text, errTextMax)))
}

// handle serves one connection: ai.hello first, then requests one at a
// time, in order, except ai.tool, ai.switch, ai.send and the control
// calls, which run off this loop so that an answer or an interrupt that a
// turn a switch waits for needs gets through, also while a message or a
// control call of this connection waits for that switch; and ai.agent,
// which waits for the harness to read a transcript (startAgent).
//
// The requests are read by a goroutine of their own (read), one ahead of
// the one answered, so that the end of the connection is seen while a
// request is answered too: it ends ctx, and with it every call of the
// connection, the one this loop waits for among them (an ai.interrupt
// whose harness does not answer, say), so that a peer that gave up is
// released at once. A connection thus holds at most two requests read,
// each of at most proto.MaxMessage bytes; a peer that writes a third
// before the first is answered waits, and its close is seen once one is.
func (e *endpoint) handle(c *net.UnixConn) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &peer{e: e, c: c, ctx: ctx}
	reading := make(chan struct{})
	close(reading) // no reader until the hello is taken
	defer func() {
		cancel()
		c.Close()
		<-reading
		if p.sub != nil {
			p.sub.Close()
		}
		p.pump.Wait()
		p.calls.Wait()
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
	reqs := make(chan proto.Msg)
	reading = make(chan struct{})
	go p.read(reqs, reading, cancel)
	for m := range reqs {
		if err := p.request(m); err != nil {
			return
		}
	}
}

// read reads the requests of the connection and hands them to handle on
// reqs, one at a time, until the connection ends or ctx does; then it
// ends ctx with cancel, which gives up every call of the connection, and
// closes reqs and done. Messages that are no request are dropped: only
// requests are sent to a host.
func (p *peer) read(reqs chan<- proto.Msg, done chan struct{}, cancel context.CancelFunc) {
	defer close(done)
	defer close(reqs)
	defer cancel()
	for {
		m, err := proto.ReadMsg(p.c)
		if err != nil {
			return
		}
		if m.ID == 0 {
			continue
		}
		select {
		case reqs <- m:
		case <-p.ctx.Done():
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
	case hl.Role == wire.RoleTool:
		// The devtools MCP process of the harness that runs now: only its
		// credential is taken, never one of a session before.
		if !p.e.h.credentialOK(hl.Credential) {
			p.fail(m.ID, wire.CodeCredential, "the credential is not the one of the harness that runs this conversation now")
			return false
		}
	case hl.Credential != "":
		p.fail(m.ID, proto.CodeInvalid, "a view says hello without a credential")
		return false
	case hl.Role != wire.RoleView:
		p.fail(m.ID, proto.CodeInvalid, "no role "+hl.Role)
		return false
	}
	p.role, p.cred = hl.Role, hl.Credential
	p.e.mu.Lock()
	closing := p.e.closing
	p.e.mu.Unlock()
	if closing {
		p.fail(m.ID, wire.CodeEnded, "the host is stopping")
		return false
	}
	h := p.e.h
	h.mu.Lock()
	name, spawnTurn := h.harness, h.spawnTurn
	h.mu.Unlock()
	err := p.write(proto.OKReply(m.ID, wire.Welcome{
		Version: wire.Version, Conversation: h.id, Gen: h.gen, Harness: name, SpawnTurn: spawnTurn, Images: true,
		Features: []string{wire.FeatureStateLimit, wire.FeatureClientID, wire.FeatureRequestToken},
	}))
	return err == nil
}

// request answers one request; an error ends the connection.
func (p *peer) request(m proto.Msg) error {
	cv := p.e.conv
	switch {
	case m.T == wire.TypeHello:
		return p.fail(m.ID, wire.CodeHello, "ai.hello comes once")
	case p.role == wire.RoleTool && m.T == wire.TypeTool:
		return p.startTool(m)
	case p.role == wire.RoleTool:
		return p.fail(m.ID, proto.CodeUnsupported, "a tool's connection takes ai.tool only")
	case m.T == wire.TypeTool:
		return p.fail(m.ID, proto.CodeUnsupported, "ai.tool needs the hello of a tool, with its credential")
	}
	switch m.T {
	case wire.TypeState:
		var r wire.State
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.write(wire.FitStateWithin(m.ID, cv.Snapshot(), r))
	case wire.TypeWatch:
		if p.sub == nil {
			p.sub = cv.Subscribe()
			done := make(chan struct{})
			p.e.mu.Lock()
			p.e.pumps[done] = struct{}{}
			p.e.mu.Unlock()
			p.pump.Add(1)
			go p.events(p.sub, done)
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
		cs, ok := cv.(conv.ClientSender)
		if !ok && r.Client != "" {
			return p.fail(m.ID, proto.CodeUnsupported, "the conversation knows no message by its sender's id")
		}
		in, err := r.Input()
		if err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startSend(m.ID, r.Client != "", func(ctx context.Context) (proto.Msg, error) {
			var ref harness.TurnRef
			var err error
			if r.Client != "" {
				ref, err = cs.SendClient(ctx, in, r.Client)
			} else {
				ref, err = cv.Send(ctx, in)
			}
			if err != nil {
				return proto.Msg{}, err
			}
			return proto.OKReply(m.ID, wire.SendReply{Ref: ref}), nil
		})
	case wire.TypeModel:
		var r wire.Model
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			return proto.OKReply(m.ID, nil), cv.SetModel(ctx, r.Model, r.Effort)
		})
	case wire.TypeCompact:
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			return proto.OKReply(m.ID, nil), cv.Compact(ctx)
		})
	case wire.TypeCommand:
		var r wire.Command
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		if r.Name == "" {
			return p.fail(m.ID, proto.CodeInvalid, "ai.command names no command")
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			return proto.OKReply(m.ID, nil), cv.Command(ctx, r.Name, r.Args)
		})
	case wire.TypeUnqueue:
		var r wire.Unqueue
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		uq, ok := cv.(conv.Unqueuer)
		if !ok {
			return p.fail(m.ID, proto.CodeUnsupported, "the conversation takes no queued message back")
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			in, err := uq.Unqueue(ctx, r.Ref)
			if err != nil {
				return proto.Msg{}, err
			}
			return wire.UnqueueReplyMsg(m.ID, in), nil
		})
	case wire.TypeStopAgent:
		var r wire.StopAgent
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		as, ok := cv.(conv.AgentStopper)
		if !ok {
			return p.fail(m.ID, proto.CodeUnsupported, "the conversation stops no agent")
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			return proto.OKReply(m.ID, nil), as.StopAgent(ctx, r.Item)
		})
	case wire.TypeComplete:
		var r wire.Complete
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			paths, err := cv.Complete(ctx, r.Prefix)
			if err != nil {
				return proto.Msg{}, err
			}
			// cv cut the paths already (local.Complete); the reply drops
			// the last of them should its JSON still not fit the wire.
			return wire.CompleteReplyMsg(m.ID, paths), nil
		})
	case wire.TypeCancel:
		var r wire.Cancel
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		p.cmu.Lock()
		cancel := p.cancels[r.Request]
		p.cmu.Unlock()
		if cancel != nil {
			cancel()
		}
		return p.write(proto.OKReply(m.ID, nil))
	case wire.TypeAnswer:
		var r wire.Answer
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		a := harness.Answer{Answers: r.Answers, Decision: r.Decision, Content: r.Content, Message: r.Message}
		var err error
		if r.Token != "" {
			ta, ok := cv.(conv.TokenAnswerer)
			if !ok {
				return p.fail(m.ID, proto.CodeUnsupported, "the conversation knows no question by its token")
			}
			err = ta.AnswerToken(p.ctx, r.Token, a)
		} else {
			err = cv.Answer(p.ctx, r.Request, a)
		}
		if err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, nil))
	case wire.TypeInterrupt:
		var r wire.Interrupt
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		// The wait is bounded, beside the end of the connection, which
		// read sees meanwhile: a harness that does not answer the
		// interrupt leaves the turn as it was, and the peer is told so.
		ctx, stop := context.WithTimeout(p.ctx, interruptWait)
		err := cv.Interrupt(ctx, r.CancelQueued)
		stop()
		if err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, nil))
	case wire.TypeTitle:
		var r wire.Title
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		// The rename reaches no harness: the owner takes it at once,
		// here on the reader, as an interrupt is taken.
		if err := cv.SetTitle(p.ctx, r.Title); err != nil {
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
	case wire.TypeAgent:
		var r wire.Agent
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startAgent(m.ID, r)
	case wire.TypeTurn:
		var r wire.Turn
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		reply, err := p.e.h.Turn(p.ctx, r.Turn)
		if err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, reply))
	case wire.TypeNotify:
		// A child's host notes the end of its turn (notify.go): the
		// answer is the owner's, at once; the note, when queued, goes to
		// the harness off this loop.
		var r wire.Notify
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		reply, err := p.e.h.takeNote(p.ctx, r.Child, r.Turn, r.Asking)
		if err != nil {
			return p.failWith(m.ID, err)
		}
		return p.write(proto.OKReply(m.ID, reply))
	case wire.TypeSwitch:
		var r wire.Switch
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startSwitch(m.ID, r)
	case wire.TypeRewind:
		var r wire.Rewind
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			return proto.OKReply(m.ID, nil), p.e.conv.Rewind(ctx, conv.RewindTo{Item: r.Item, Interrupt: r.Interrupt})
		})
	case wire.TypeFork:
		var r wire.Fork
		if err := m.Decode(&r); err != nil {
			return p.fail(m.ID, proto.CodeInvalid, err.Error())
		}
		return p.startCall(m.ID, func(ctx context.Context) (proto.Msg, error) {
			id, err := p.e.conv.Fork(ctx, conv.ForkAt{Item: r.Item})
			return proto.OKReply(m.ID, wire.ForkReply{Conversation: id}), err
		})
	}
	return p.fail(m.ID, proto.CodeUnsupported, "no request "+m.T)
}

// startTool starts one ai.tool on a goroutine of its own, under the
// connection's ctx, and returns at once, so that the read loop goes on
// and sees the connection close. At most maxToolCalls run at once. A call
// is refused with the code credential once the harness session whose
// credential opened the connection no longer runs the conversation; a
// call it started before goes on until it ends or the connection does.
func (p *peer) startTool(m proto.Msg) error {
	var t wire.Tool
	if err := m.Decode(&t); err != nil {
		return p.fail(m.ID, proto.CodeInvalid, err.Error())
	}
	if !p.e.h.credentialOK(p.cred) {
		return p.fail(m.ID, wire.CodeCredential, "the harness session of this connection no longer runs this conversation")
	}
	if p.running.Add(1) > maxToolCalls {
		p.running.Add(-1)
		return p.fail(m.ID, proto.CodeInternal, "too many tool calls at once on one connection")
	}
	p.calls.Add(1)
	go func() {
		defer p.calls.Done()
		defer p.running.Add(-1)
		reply, err := p.e.h.runTool(p.ctx, t)
		if p.ctx.Err() != nil {
			return // the connection has ended: the call was cancelled, and nobody reads
		}
		if err != nil {
			code := proto.CodeInternal
			if errors.Is(err, tools.ErrBadArguments) || errors.Is(err, tools.ErrUnknownTool) {
				code = proto.CodeInvalid
			}
			err = p.fail(m.ID, code, err.Error())
		} else if err = p.write(proto.OKReply(m.ID, reply)); errors.Is(err, proto.ErrTooLarge) {
			// tools.MaxResult keeps the results of the tools within the
			// wire; a runner that does not is told as an error, which
			// fits, and WriteMsg wrote nothing of the reply.
			err = p.fail(m.ID, proto.CodeInternal, "the result of "+cutName(t.Name)+" is larger than the wire takes")
		}
		if err != nil {
			p.c.Close() // the read loop ends with it
		}
	}()
	return nil
}

// cutName is a tool's name as an error says it, at most 64 bytes: the
// name comes from the harness, and a name of no tool is refused before it
// runs, but the error must fit the wire whatever it is.
func cutName(name string) string { return conv.CutText(name, 64) }

// track makes a context of the request id under the connection's, which
// ai.cancel of that id ends, and returns it with its cancel, which also
// forgets it. The ids of a connection's requests are the client's, each
// used once (wire.Client numbers them); a client that reuses one may find
// ai.cancel of it ending nothing.
func (p *peer) track(id uint64) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(p.ctx)
	p.cmu.Lock()
	if p.cancels == nil {
		p.cancels = map[uint64]context.CancelFunc{}
	}
	p.cancels[id] = cancel
	p.cmu.Unlock()
	return ctx, func() {
		cancel()
		p.cmu.Lock()
		delete(p.cancels, id)
		p.cmu.Unlock()
	}
}

// queuedCall is an ai.send or a control call that waits for the sender:
// run makes the call under ctx and returns its ok reply, which is sent
// when it returns no error. known: it is a message under its sender's own
// id, whose run says what an earlier one of the id came to when its context
// has ended (Host.unadmitted), and sends nothing then.
type queuedCall struct {
	id     uint64
	known  bool
	run    func(ctx context.Context) (proto.Msg, error)
	ctx    context.Context
	cancel context.CancelFunc
}

// startCall hands the call of the request id to the sender, which it
// starts with the first, and returns at once; the sender answers it. A
// call beyond wire.MaxQueuedSends is refused at once.
func (p *peer) startCall(id uint64, run func(ctx context.Context) (proto.Msg, error)) error {
	return p.startSend(id, false, run)
}

// startSend is startCall for a message, known as queuedCall says.
func (p *peer) startSend(id uint64, known bool, run func(ctx context.Context) (proto.Msg, error)) error {
	if p.sends == nil {
		p.sends = make(chan queuedCall, wire.MaxQueuedSends-1)
		p.calls.Add(1)
		go p.sender()
	}
	ctx, cancel := p.track(id)
	select {
	case p.sends <- queuedCall{id: id, known: known, run: run, ctx: ctx, cancel: cancel}:
		return nil
	default:
		cancel()
		if known {
			if reply, err := run(ctx); err == nil {
				return p.write(reply)
			} else if !errors.Is(err, context.Canceled) || errors.Is(err, conv.ErrUncertain) || errors.Is(err, conv.ErrClientTooOld) {
				return p.failWith(id, err)
			}
		}
		return p.fail(id, proto.CodeInternal, "too many messages and calls wait on one connection")
	}
}

// sender runs the messages and control calls of the connection one at a
// time, in the order they came, each under its own context, which
// ai.cancel of its id ends, until the connection ends; the calls that
// still wait then are dropped, as nobody reads their replies. A call that
// ai.cancel gave up while it waited is answered with its context's error
// and not made: Host.do may pick a ready call over an ended context, and
// a driver's control call, such as codex's SetModel, may change the
// session without looking at its context. A message under its sender's own
// id is asked for all the same (queuedCall.known).
func (p *peer) sender() {
	defer p.calls.Done()
	for {
		var q queuedCall
		select {
		case q = <-p.sends:
		case <-p.ctx.Done():
			return
		}
		var reply proto.Msg
		err := q.ctx.Err()
		if err == nil || q.known {
			reply, err = q.run(q.ctx)
		}
		q.cancel()
		if p.ctx.Err() != nil {
			return
		}
		if err != nil {
			err = p.failWith(q.id, err)
		} else {
			err = p.write(reply)
		}
		if err != nil {
			p.c.Close() // the read loop ends with it
			return
		}
	}
}

// startSwitch makes the switch r the conversation's, or refuses it at
// once, and runs the rest of it on a goroutine of its own, which answers
// the request once the new harness runs: a switch waits for the running
// turn, which may wait for an answer this connection sends. The switch
// waits under a context of its own, bounded by r.WaitMS, which the end of
// the connection and an ai.cancel of id end, so either gives up a switch
// that still waits for the turn. A request read after it is answered
// meanwhile; a Send waits for the switch in the host, off the read loop,
// so that it reaches the new harness.
func (p *peer) startSwitch(id uint64, r wire.Switch) error {
	run, err := p.e.h.claimSwitch(p.ctx, conv.SwitchTo{Harness: r.Harness, Model: r.Model, Interrupt: r.Interrupt})
	if err != nil {
		return p.failWith(id, err)
	}
	ctx, cancel := p.track(id)
	p.calls.Add(1)
	go func() {
		defer p.calls.Done()
		defer cancel()
		if r.WaitMS > 0 {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, time.Duration(r.WaitMS)*time.Millisecond)
			defer stop()
		}
		err := run(ctx)
		if p.ctx.Err() != nil {
			return // the connection has ended, and nobody reads
		}
		if err != nil {
			err = p.failWith(id, err)
		} else {
			err = p.write(proto.OKReply(id, nil))
		}
		if err != nil {
			p.c.Close() // the read loop ends with it
		}
	}()
	return nil
}

// startAgent reads the transcript of the agent of r.Item, or of r.Sub, on
// a goroutine of its own, and returns at once: the read asks the harness,
// which may take up to agentWait, and the requests read after it, an
// interrupt say, are answered meanwhile. Its context is the connection's,
// which ai.cancel of id ends too (track). At most wire.MaxAgentReads run
// at once; one more is refused. The reply is cut to fit the wire
// (wire.AgentReplyMsg), and nothing of it stays in the host.
func (p *peer) startAgent(id uint64, r wire.Agent) error {
	ar, ok := p.e.conv.(conv.AgentReader)
	if !ok {
		return p.fail(id, proto.CodeUnsupported, "this host reads no agents")
	}
	if p.reads.Add(1) > wire.MaxAgentReads {
		p.reads.Add(-1)
		return p.fail(id, proto.CodeInternal, "too many agent reads at once on one connection")
	}
	ctx, cancel := p.track(id)
	p.calls.Add(1)
	go func() {
		defer p.calls.Done()
		defer p.reads.Add(-1)
		defer cancel()
		doc, err := ar.Agent(ctx, r.Item, r.Sub)
		if p.ctx.Err() != nil {
			return // the connection has ended, and nobody reads
		}
		if err != nil {
			err = p.failWith(id, err)
		} else {
			err = p.write(wire.AgentReplyMsg(id, doc))
		}
		if err != nil {
			p.c.Close() // the read loop ends with it
		}
	}()
	return nil
}

// failWith answers a request that failed with err.
func (p *peer) failWith(id uint64, err error) error {
	switch {
	case errors.Is(err, conv.ErrSuperseded):
		return p.fail(id, wire.CodeSuperseded, err.Error())
	case errors.Is(err, conv.ErrUncertain):
		return p.fail(id, wire.CodeUncertain, err.Error())
	case errors.Is(err, conv.ErrClientTooOld):
		return p.fail(id, wire.CodeClientTooOld, err.Error())
	case errors.Is(err, conv.ErrNoImage):
		return p.fail(id, wire.CodeNoImage, err.Error())
	case errors.Is(err, conv.ErrBadClient):
		return p.fail(id, proto.CodeInvalid, err.Error())
	case errors.Is(err, conv.ErrEnded):
		return p.fail(id, wire.CodeEnded, err.Error())
	case errors.Is(err, conv.ErrNoItem):
		return p.fail(id, wire.CodeNoItem, err.Error())
	case errors.Is(err, conv.ErrSameHarness):
		return p.fail(id, wire.CodeSameHarness, err.Error())
	case errors.Is(err, conv.ErrNoHarness):
		return p.fail(id, wire.CodeNoHarness, err.Error())
	case errors.Is(err, conv.ErrSwitching):
		return p.fail(id, wire.CodeSwitching, err.Error())
	case errors.Is(err, conv.ErrBusy):
		return p.fail(id, wire.CodeBusy, err.Error())
	case errors.Is(err, conv.ErrNotPrompt):
		return p.fail(id, wire.CodeNotPrompt, err.Error())
	case errors.Is(err, conv.ErrNoTitle):
		return p.fail(id, wire.CodeNoTitle, err.Error())
	case errors.Is(err, conv.ErrNotQueued):
		return p.fail(id, wire.CodeNotQueued, err.Error())
	case errors.Is(err, harness.ErrNoAgent):
		return p.fail(id, wire.CodeNoAgent, err.Error())
	case errors.Is(err, ErrNoTurn):
		return p.fail(id, wire.CodeNoTurn, err.Error())
	case errors.Is(err, harness.ErrNoTranscript):
		return p.fail(id, wire.CodeNoTranscript, err.Error())
	case errors.Is(err, harness.ErrNotInstalled):
		return p.fail(id, wire.CodeNotInstalled, err.Error())
	case errors.Is(err, harness.ErrTooOld):
		return p.fail(id, wire.CodeTooOld, err.Error())
	case errors.Is(err, errors.ErrUnsupported):
		return p.fail(id, wire.CodeNotOffered, err.Error())
	}
	return p.fail(id, proto.CodeInternal, err.Error())
}

// events streams the subscription to the peer, cut to fit the wire,
// until it ends or the connection does. An event it cannot write ends the
// connection: a watcher must never be left subscribed to a stream that no
// longer flows, and the client sees the end and connects again.
func (p *peer) events(sub *conv.Sub, done chan struct{}) {
	defer p.pump.Done()
	defer func() {
		p.e.mu.Lock()
		delete(p.e.pumps, done)
		p.e.mu.Unlock()
		close(done)
	}()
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
