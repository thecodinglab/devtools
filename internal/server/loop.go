package server

import (
	"path/filepath"
	"time"

	"devtools/internal/agent"
	"devtools/internal/pane"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/server/persist"
	"devtools/internal/session"
	"devtools/internal/vt"
)

// The state loop (3.2.3). One goroutine owns the model, the connection
// registry, the panes, sizing and timers; everything else reaches them by
// posting a function into its mailbox. It blocks on nothing but the
// mailbox: sending is queueing onto a lane, closing a pane happens on a
// goroutine of its own, and so does reading the process table.

// core is the state the loop owns. It is the Core of the extensions.
type core struct {
	s *Server

	model *model.State
	known *proto.State // the model as the deltas describe it, for classifying changes and lookups

	panes    map[string]paneRef   // running and exited panes, by id
	handles  map[string]*handle   // the same panes as connections see them (view.go)
	gen      uint64               // the number of the last pane object started
	helloEnv map[string]string    // display variables of the newest local interactive hellos (3.2.1)
	colors   map[string]vt.Colors // per session, the colours its panes were last given (size.go)
	seen     map[string]bool      // panes a focused connection displays (focus.go)
	ticks    uint64               // the order of interactions (size.go)
	lent     map[string]before    // per session whose size a visitor has, what it had before (fit.go)

	reg registry
	out deltas

	observer Observer // extensionObserver() at New; tests of the core set their own

	// The process scan (scan.go).
	procs func(root, pgid int) ([]platform.Proc, error)
	scans map[string]*paneScan // by pane

	installed string // welcome.installed: the version of another build installed, "" none (update.go)

	saveDirty bool // a change since the last save was handed to the saver
	saveArmed bool // a save is scheduled
	final     bool // the stop took the state: nothing is saved any more

	held bool // a live upgrade holds the model (upgrade.go)

	searches aiSearches // the searches of ai.search that run (aisearch.go)
	// reserved are the conversations ai.open started whose host was not
	// seen yet, by id, at most maxReserved (aiopen.go).
	reserved map[string]*reservation
	notices  notices // what was reported for the user, and what is told of it (notice.go)
	pushes   pushes  // the programs that send it (push.go)

	// hosts are the conversations of devtools ai outside devtools, by id,
	// at most proto.MaxAIHosts (aihost.go); never saved.
	hosts map[string]*aiHost
}

// paneRef is one pane object with the cancel of its watch and the number
// of the start that made it.
type paneRef struct {
	p      Pane
	cancel func()
	gen    uint64
}

// procGroup reads the processes of a foreground group; the tests of the core
// replace it before they start a server.
var procGroup = platform.ProcGroup

func newCore(s *Server, m *model.State) *core {
	c := &core{
		s:        s,
		model:    m,
		known:    proto.NewState(m.Snapshot()),
		panes:    map[string]paneRef{},
		handles:  map[string]*handle{},
		helloEnv: map[string]string{},
		colors:   map[string]vt.Colors{},
		seen:     map[string]bool{},
		lent:     map[string]before{},
		observer: extensionObserver(),
		procs:    procGroup,
		scans:    map[string]*paneScan{},
		reserved: map[string]*reservation{},
	}
	c.reg.init()
	stateOf(c).aiState = aiStateDir(s.o)
	c.restoreReserved()
	c.loadNotices()
	return c
}

// loop runs the functions of the mailbox, in order, until quit. After each
// it brings what follows from the state up to date: sizes and colours,
// displayed sets, focus and what the user sees (sync).
//
// While a live upgrade holds the model (core.held) the loop takes only the
// handover's own functions (hmail), and neither the mailbox nor sync: the
// model, the panes and their sizes stay exactly as the payload says, and
// what was posted meanwhile runs after a rollback, or never.
func (s *Server) loop() {
	defer s.wg.Done()
	defer s.core.endScans()
	for {
		if s.core.held {
			select {
			case f := <-s.hmail:
				f(s.core)
			case <-s.quit:
				return
			}
			continue
		}
		select {
		case f := <-s.mail:
			f(s.core)
			s.core.sync()
		case f := <-s.hmail:
			f(s.core)
		case <-s.quit:
			return
		}
	}
}

// onLoop runs f on the loop through the handover's mailbox and waits for
// it; false when the loop ended first.
func (s *Server) onLoop(f func(*core)) bool {
	done := make(chan struct{})
	select {
	case s.hmail <- func(c *core) { f(c); close(done) }:
	case <-s.quit:
		return false
	}
	select {
	case <-done:
		return true
	case <-s.quit:
		return false
	}
}

// sync brings sizes, colours, displayed sets, focus reports and seen panes
// in line with the model and the connections. It runs after every function
// of the mailbox, never inside one, so no delta it causes can come between
// the parts of another. Applying a size can change what else is due, so it
// runs until nothing changes, at most a few rounds.
func (c *core) sync() {
	for range 4 {
		rev := c.out.rev
		c.syncSizes()
		c.syncViews()
		c.syncFocus()
		c.syncSeen()
		if c.out.rev == rev {
			return
		}
	}
}

// post hands f to the loop and waits while the mailbox is full; it gives up
// when the loop has ended. The readers of connections post with it, which is
// what keeps the requests of one connection in order (W6).
func (s *Server) post(f func(*core)) {
	select {
	case s.mail <- f:
	case <-s.quit:
	}
}

// postSoon hands f to the loop without blocking the caller: when the mailbox
// is full the hand-over waits on a goroutine of its own. For callers that
// must return quickly (pane notifications, timers, Core.Post).
func (s *Server) postSoon(f func(*core)) {
	select {
	case s.mail <- f:
	default:
		go s.post(f)
	}
}

// after runs f on the loop once d has passed.
func (c *core) after(d time.Duration, f func(*core)) {
	s := c.s
	time.AfterFunc(d, func() { s.postSoon(f) })
}

// apply carries out the result of one model operation, in the order of
// 3.2.3: the effects Spawn, Resize and Kill (a new pane exists before anyone
// is told), then the state delta into every interactive connection's
// control queue, with the displayed set of every viewer whose set it changes
// (broadcast), then Ended. The reply to the request that caused it is queued
// by the caller after apply returned (W2). A change caused by a request is
// sent at once (now); one caused by a pane or an extension may be cosmetic
// and wait for CosmeticDelay (4.2.2).
func (c *core) apply(r model.Result, now bool) {
	for _, e := range r.Effects {
		switch e.Kind {
		case model.Spawn:
			c.spawn(e)
		case model.Resize:
			if ref, ok := c.panes[e.Pane]; ok {
				if h := c.handles[e.Pane]; h != nil {
					h.setCols(e.Cols)
				}
				ref.p.Resize(e.Cols, e.Rows)
			}
		case model.Kill:
			c.kill(e.Pane)
		}
	}
	if len(r.Changes) > 0 {
		c.publish(r.Changes, now)
		c.changed(r.Changes)
		for _, ch := range r.Changes {
			if ch.Kind == proto.KindAgent {
				c.keepAwake()
				break
			}
		}
	}
	for _, e := range r.Effects {
		if e.Kind == model.Ended {
			c.ended(e.Session, e.Dir)
		}
	}
	for _, ch := range r.Changes {
		if ch.Op == proto.OpDel && ch.Kind == proto.KindPane {
			c.forgetScan(ch.ID)
			c.endReserved(ch.ID)
			delete(c.seen, ch.ID)
			if c.observer != nil {
				c.observer.Gone(c, ch.ID)
			}
		}
	}
}

// --- panes ---

// paneEnv builds a pane's environment; pane.Env, replaced by the tests of
// the core, whose panes are fakes.
var paneEnv = pane.Env

// defaultColors are the colours of hello.colors when a hello carries none
// (4.2.1).
var defaultColors = vt.Colors{Fg: "#d0d0d0", Bg: "#000000", Dark: true}

// spawn starts the program of a pane (effect Spawn) with the colours of its
// session's size owner. An exited pane that is spawned again keeps its id
// and its handle, so its viewers' frames go on; its old pane object is
// closed.
func (c *core) spawn(e model.Effect) {
	if old, ok := c.panes[e.Pane]; ok {
		c.release(old)
	}
	h := c.handles[e.Pane]
	if h == nil {
		h = newHandle(e.Pane)
		c.handles[e.Pane] = h
	}
	h.setCols(e.Cols)
	o := c.s.o
	po, gen := c.paneOptions(h, e.Pane, e.Dir, e.Session, e.Cols, e.Rows)
	po.GraphicsViewers = c.expectGraphics(h, e.Session)
	po.Env = withAIState(paneEnv(o.Env, c.helloEnvCopy(), e.Pane, c.s.socketPath()), stateOf(c).aiState)
	po.Argv, po.Arg0 = c.shell()
	if e.Resume != nil {
		c.startResumed(&po, e)
	}
	c.attach(h, o.NewPane(po), gen)
}

// paneOptions are the options of a new pane object of the pane id, with
// the number of the start that makes it: its size, colours, history, the
// handle's reflow and the notifications to the loop.
func (c *core) paneOptions(h *handle, id, dir, session string, cols, rows int) (pane.Options, uint64) {
	o := c.s.o
	po := pane.Options{
		ID:        id,
		Dir:       dir,
		Cols:      cols,
		Rows:      rows,
		History:   o.History,
		Colors:    c.colorsFor(session),
		OnReflow:  h.onReflow,
		KillGrace: o.KillGrace,
		SyncHold:  o.SyncHold,
		Graphics:  c.s.graphics,
	}
	c.gen++
	s, gen := c.s, c.gen
	po.Notify = func(ev pane.Event) {
		if ev.Pane == "" {
			ev.Pane = id
		}
		s.postSoon(func(c *core) { c.paneEvent(ev, gen) })
	}
	return po, gen
}

// attach makes p the pane object of its handle.
func (c *core) attach(h *handle, p Pane, gen uint64) {
	c.s.track(p)
	cancel := p.Watch(h.wake)
	ref := paneRef{p: p, cancel: cancel, gen: gen}
	c.panes[h.id] = ref
	c.startScan(h.id, ref)
	h.swap(p)
}

// shell is the shell of a new pane: Options.Shell, or $SHELL of the
// server's environment as a login shell (argv[0] is "-" and its base name,
// 3.2.1).
func (c *core) shell() (argv []string, arg0 string) {
	if len(c.s.o.Shell) > 0 {
		return append([]string(nil), c.s.o.Shell...), ""
	}
	shell := "/bin/sh"
	for _, kv := range c.s.o.Env {
		if len(kv) > 6 && kv[:6] == "SHELL=" {
			shell = kv[6:]
		}
	}
	return []string{shell}, "-" + filepath.Base(shell)
}

func (c *core) helloEnvCopy() map[string]string {
	m := make(map[string]string, len(c.helloEnv))
	for k, v := range c.helloEnv {
		m[k] = v
	}
	return m
}

// kill closes a pane's program (effect Kill) and forgets the pane object
// and its handle.
func (c *core) kill(id string) {
	if ref, ok := c.panes[id]; ok {
		delete(c.panes, id)
		c.forgetScan(id)
		c.release(ref)
	}
	if h := c.handles[id]; h != nil {
		delete(c.handles, id)
		h.end()
	}
}

// release cancels a pane's watch and closes it on a goroutine of its own:
// Close waits for the child, the loop does not.
func (c *core) release(ref paneRef) {
	if ref.cancel != nil {
		ref.cancel()
	}
	p, s := ref.p, c.s
	go func() {
		p.Close()
		s.untrack(p)
	}()
}

// closePanes closes every pane without waiting; for halt.
func (c *core) closePanes() {
	for id := range c.panes {
		c.kill(id)
	}
}

// --- Core ---

var _ Core = (*core)(nil)

// State is the model at the revision of the last delta queued, with the
// hosts of ai.host (aihost.go); what a connection is sent of it is
// snapshotFor.
func (c *core) State() proto.Snapshot {
	snap := c.model.Snapshot()
	snap.Rev = c.out.rev
	snap.Hosts = c.hostList()
	return snap
}

func (c *core) Conns() []Conn {
	list := c.reg.list()
	out := make([]Conn, len(list))
	for i, cn := range list {
		out[i] = cn
	}
	return out
}

func (c *core) Reply(cn Conn, id uint64, result any) {
	if x, ok := cn.(*conn); ok {
		c.send(x, proto.OKReply(id, result))
	}
}

func (c *core) Fail(cn Conn, id uint64, code, text string) {
	if x, ok := cn.(*conn); ok {
		c.send(x, proto.ErrReply(id, code, session.Sanitize(text, session.MaxText)))
	}
}

func (c *core) PaneSession(paneID string) (string, bool) {
	p, ok := c.known.Panes[paneID]
	if !ok {
		return "", false
	}
	return p.Session, true
}

func (c *core) OpenSession(dir, label string) (string, bool, string) {
	id, created, err := c.openSession(dir, label)
	if err != nil {
		return "", false, err.Code
	}
	return id, created, ""
}

func (c *core) CloseSession(sessionID string) bool {
	if _, ok := c.known.Sessions[sessionID]; !ok {
		return false
	}
	c.apply(c.model.CloseSession(sessionID), true)
	return true
}

func (c *core) PutAgent(paneID string, a proto.Agent) {
	c.apply(c.model.PutAgent(paneID, a), false)
}

func (c *core) DelAgent(paneID string) {
	c.apply(c.model.DelAgent(paneID), false)
}

func (c *core) SetResume(paneID, kind, id string) {
	var r *persist.Resume
	if kind != "" {
		r = &persist.Resume{Kind: kind, ID: id}
	}
	if kind == string(agent.AI) {
		c.endReserved(paneID)
	}
	if c.model.SetResume(paneID, r) {
		c.unsaved()
	}
}

func (c *core) After(d time.Duration, f func(Core)) {
	c.after(d, func(c *core) { f(c) })
}

func (c *core) Post(f func(Core)) {
	c.s.postSoon(func(c *core) { f(c) })
}
