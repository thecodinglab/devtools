// Package host runs one conversation of devtools ai (section 2 of
// docs/ai-plan.md, "Host and views"): it owns the harness process, the
// conversation's record, lock, run file and item log, and its unix
// endpoint, and serves the conversation to views through
// conv.Conversation, in process (Conversation) and over the endpoint.
//
// Start does, in this order:
//
//  1. registers for SIGHUP and SIGTERM, before anything is started: a Go
//     program that has not called signal.Notify for SIGHUP dies of a
//     hangup and would leave its harness behind (P0). Until Start returns,
//     such a signal cuts the start short (watchStart);
//  2. takes the conversation's lock, waiting up to store.ResumeWait on a
//     resume for a host that is still stopping;
//  3. ends a leftover harness named by an old run file of the conversation,
//     after checking its start time and its argv, and removes that host's
//     socket and run file;
//  4. bumps the endpoint generation past every one seen, writes the record
//     and its own run file, and listens on the unix endpoint, accepting
//     only peers of its own uid;
//  5. starts the harness through internal/ai/proc, with DEVTOOLS_AI_STATE in
//     its environment, resuming the last segment's harness session on a
//     resume. The run file is written again with the harness's pid, start
//     time and argv as soon as the process exists, before the driver's
//     handshake, so that a host killed during the handshake leaves a run
//     file that names its harness.
//
// One goroutine owns the conversation's state: it folds the harness's
// events in, writes the record and the item log, and pushes the events to
// every subscriber's bounded queue. Calls into the harness (send, answer,
// interrupt) run on the caller's goroutine, never on the owner's, so a
// harness that stops reading its stdin cannot stop the events.
//
// The stop sequence (Stop, a signal, or the harness ending by itself)
// first stops accepting ai.hello and removes the socket, then ends the
// harness with proc.Stop within its budget, then writes the record a last
// time, removes the run file and releases the lock, last, so that a host
// waiting for the lock finds everything in order. It runs once; a SIGTERM
// that arrives while it runs keeps it running instead of starting it over.
//
// One host runs per process: the run file is named by the process's pid.
// Keep-awake inside a pane stays the server's; outside one, the host's own
// keep-awake lock is P3, as are going headless on a hangup outside
// devtools and the idle exit.
package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/store"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// Options says which conversation a host runs and how.
type Options struct {
	// ID is the conversation's id; "" starts a new conversation with a new
	// id. With Resume it names the conversation to resume.
	ID     string
	Resume bool

	// Harness is the harness of a new conversation; "" is claude. A
	// resume takes the harness of the record's last segment.
	Harness harness.Name
	// Cwd is the working directory of the harness; "" is the host's for a
	// new conversation and the record's on a resume.
	Cwd string
	// Model and Effort of a new conversation; "" is the harness's default.
	// A resume takes the last segment's model unless Model is set.
	Model, Effort string
	// Machine names this machine in the record; "" is the hostname.
	Machine string

	// Dir is the state directory; the zero value is store.Resolve().
	Dir store.Dir
	// Env is the environment the harness starts with, before
	// DEVTOOLS_AI_STATE is added; nil is the host's own.
	Env []string
	// Drivers makes the driver of a harness for an environment; nil, or a
	// harness missing from it, is the real driver.
	Drivers map[harness.Name]func(env []string) harness.Driver

	// InPane is set when the host runs inside a devtools pane
	// (DEVTOOLS_PANE is set; InPane reads it).
	InPane bool
	// Signals delivers SIGHUP and SIGTERM; nil registers for them with
	// signal.Notify. Tests send on a channel of their own.
	Signals <-chan os.Signal
	// Budget bounds the two waits of the harness's stop sequence; zero is
	// proc.DefaultBudget.
	Budget proc.Budget

	// Sockets overrides where the endpoint goes; nil is Dir.Sockets().
	Sockets *store.Sockets
	// OwnUID and PeerUID check a peer of the endpoint; nil is getuid and
	// platform.PeerUID.
	OwnUID  func() uint32
	PeerUID func(*net.UnixConn) (uint32, error)

	// Now stamps the record and the item log; nil is time.Now.
	Now func() time.Time
	// Log receives one line per thing the host could not do but went on
	// without (a record it could not write, no endpoint); nil drops them.
	Log func(format string, args ...any)
}

// InPane reports whether this process runs inside a devtools pane.
func InPane() bool { return os.Getenv(proto.EnvPane) != "" }

// Errors of Start.
var (
	// ErrBusy: another host runs the conversation (store.ErrBusy).
	ErrBusy = store.ErrBusy
	// ErrNoRecord: a resume of a conversation that has no record.
	ErrNoRecord = errors.New("host: the conversation has no record")
	// ErrStopped: a SIGHUP or a SIGTERM came while the host started. The
	// harness, if it had started, is killed, and nothing of the host runs.
	ErrStopped = errors.New("host: stopped by a signal while starting")
)

// eventsGrace bounds each of the waits of the stop sequence after the
// harness has been stopped: for its session to close, again after its
// pipes have been closed, and for its events to end. The driver ends them
// when it has read the harness's stdout and stderr to their end, which
// follows the reap at once unless another process holds a pipe: a helper
// the harness started that outlived it, in its group or out of it. Then
// closeSession closes the pipes' read ends, which ends the driver's
// reads, so the lock is released within a bound however long the helper
// lives.
const eventsGrace = 2 * time.Second

// maxTitle bounds the title taken from the first message, in runes.
const maxTitle = 80

// recentRefs bounds the refs of turns seen starting or ending, which a
// Send that returns after its turn started looks at.
const recentRefs = 64

// Host is a running conversation.
type Host struct {
	o      Options
	dir    store.Dir
	id     string
	key    string
	gen    uint64
	pid    int
	start  int64 // platform.StartTime of pid, for the run file; 0 unknown
	now    func() time.Time
	logf   func(format string, args ...any)
	budget proc.Budget

	harness harness.Name // the harness of the running segment
	lock    *store.Lock
	items   *store.ItemLog
	sp      *spawner
	sess    harness.Session
	ep      *endpoint
	socket  string
	ctx     context.Context // the harness's lifetime
	cancel  context.CancelFunc
	sigStop func()

	cmds       chan func()
	quit       chan struct{} // closed by the stop sequence: the owner ends
	ownerDone  chan struct{} // closed when the owner goroutine has ended
	eventsDone chan struct{} // closed when the harness's events have ended

	// Owned by the owner goroutine once Start has returned.
	rec       store.Record
	st        conv.State
	seq       uint64
	subs      map[*conv.Sub]struct{}
	running   map[string]bool
	awaitTurn bool // a message was sent with nothing running; its turn has not started
	inflight  int  // calls of Send in progress
	recent    []harness.TurnRef
	ended     bool
	logFull   bool

	mu    sync.Mutex
	final *conv.State // the last state, once the owner has ended

	stopOnce sync.Once
	stopping chan struct{} // closed when the stop sequence begins
	done     chan struct{} // closed when it has ended
	exit     error         // how the harness ended; set before done is closed
}

// Start starts a host as o says; see the package comment for the steps.
// ctx bounds the start only: the host runs until Stop, a signal or the end
// of its harness.
func Start(ctx context.Context, o Options) (_ *Host, err error) {
	h := &Host{
		o:          o,
		pid:        os.Getpid(),
		now:        o.Now,
		logf:       o.Log,
		budget:     o.Budget,
		cmds:       make(chan func()),
		quit:       make(chan struct{}),
		ownerDone:  make(chan struct{}),
		eventsDone: make(chan struct{}),
		subs:       map[*conv.Sub]struct{}{},
		running:    map[string]bool{},
		stopping:   make(chan struct{}),
		done:       make(chan struct{}),
	}
	if h.now == nil {
		h.now = time.Now
	}
	h.start, _ = platform.StartTime(h.pid)
	if h.logf == nil {
		h.logf = func(string, ...any) {}
	}
	if h.budget == (proc.Budget{}) {
		h.budget = proc.DefaultBudget
	}

	// 1. The signals, before anything else is started. Until Start
	// returns, a signal cancels h.ctx, the harness's lifetime, and Start
	// returns ErrStopped; so does the end of ctx, with ctx's error.
	sigs := o.Signals
	h.sigStop = func() {}
	if sigs == nil {
		ch := make(chan os.Signal, 4)
		signal.Notify(ch, syscall.SIGHUP, syscall.SIGTERM)
		sigs = ch
		h.sigStop = func() { signal.Stop(ch) }
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	stopWatch := context.AfterFunc(ctx, h.cancel)
	defer stopWatch()
	w := h.watchStart(sigs)
	defer w.end()
	cut := func() error {
		if sig := w.end(); sig != nil {
			return fmt.Errorf("%w (%v)", ErrStopped, sig)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	defer func() {
		if err != nil {
			h.release()
		}
	}()

	h.dir = o.Dir
	if h.dir.Root() == "" {
		if h.dir, err = store.Resolve(); err != nil {
			return nil, err
		}
	}
	if err := h.dir.Make(); err != nil {
		return nil, err
	}
	h.id = o.ID
	switch {
	case h.id == "" && o.Resume:
		return nil, errors.New("host: a resume needs the conversation's id")
	case h.id == "":
		h.id = store.NewID()
	case !store.Valid(h.id):
		return nil, fmt.Errorf("host: %q is not a conversation id", h.id)
	}
	h.key = store.Key(h.id)

	// 2. The lock.
	wait := time.Duration(0)
	if o.Resume {
		wait = store.ResumeWait
	}
	if h.lock, err = h.dir.LockWait(h.id, wait); err != nil {
		return nil, err
	}
	if h.ctx.Err() != nil {
		return nil, cut()
	}

	// The record: read on a resume, new otherwise.
	seg, err := h.loadRecord()
	if err != nil {
		return nil, err
	}

	// 3. Leftovers of an earlier host of this conversation.
	if err := h.endLeftovers(); err != nil {
		return nil, err
	}
	if h.ctx.Err() != nil {
		return nil, cut()
	}

	// 4. The generation, the record, the run file and the endpoint.
	h.gen++
	h.rec.EndpointGen = h.gen
	h.rec.StatusLast = string(conv.Idle)
	h.rec.Updated = h.now()
	if err := h.dir.WriteRecord(&h.rec); err != nil {
		return nil, err
	}
	sockets := h.dir.Sockets()
	if o.Sockets != nil {
		sockets = *o.Sockets
	}
	if h.socket, err = sockets.Path(h.key, h.gen); err != nil {
		h.logf("no endpoint for %s: %v", h.id, err)
		h.socket = ""
	}
	if err := h.writeRunFile(); err != nil {
		return nil, err
	}
	if h.socket != "" {
		if h.ep, err = listen(h, h.socket); err != nil {
			h.logf("no endpoint for %s: %v", h.id, err)
			h.ep, h.socket = nil, ""
			if err := h.writeRunFile(); err != nil {
				return nil, err
			}
		}
	}

	// The history a view draws, from the item log of earlier runs.
	if o.Resume {
		entries, err := h.dir.ReadItems(h.id, store.ReadBack)
		if err != nil {
			h.logf("the item log of %s: %v", h.id, err)
		}
		for _, e := range entries {
			h.st.Put(e.Item)
		}
		h.st.History = len(h.st.Items)
	}
	if h.items, err = h.dir.OpenItemLog(h.id); err != nil {
		h.logf("the item log of %s: %v", h.id, err)
		h.items = nil
	}

	// 5. The harness. The spawner writes the run file as soon as the
	// process exists; the driver's handshake comes after.
	env := o.Env
	if env == nil {
		env = os.Environ()
	}
	env = append(slices.Clone(env), h.dir.Env())
	h.sp = &spawner{started: func() {
		if err := h.writeRunFile(); err != nil {
			h.logf("the run file of %s: %v", h.id, err)
		}
	}}
	cwd := h.rec.Cwd
	h.sess, err = h.driver(seg.Harness, env).Start(h.ctx, h.sp, harness.Options{
		Cwd:    cwd,
		Resume: seg.HarnessSession,
		Model:  seg.Model,
		Effort: o.Effort,
	})
	if h.ctx.Err() != nil {
		return nil, cut() // release closes a session that started
	}
	if err != nil {
		return nil, fmt.Errorf("host: starting %s: %w", seg.Harness, err)
	}
	w.end() // a signal from here on waits in sigs for watchSignals

	h.harness = seg.Harness
	h.st.ID = h.id
	h.st.Harness = seg.Harness
	h.st.Session = h.sess.Info()
	h.st.Title = h.rec.Title
	h.st.Status = conv.Idle
	go h.own(h.sess.Events())
	go h.watchSignals(sigs)
	if h.ep != nil {
		go h.ep.serve()
	}
	return h, nil
}

// loadRecord reads the record on a resume, or makes the record of a new
// conversation, and returns the segment the harness starts: the last one.
func (h *Host) loadRecord() (store.Segment, error) {
	o := h.o
	if o.Resume {
		r, err := h.dir.ReadRecord(h.id)
		if errors.Is(err, os.ErrNotExist) {
			return store.Segment{}, fmt.Errorf("%w: %s", ErrNoRecord, h.id)
		}
		if err != nil {
			return store.Segment{}, err
		}
		h.rec = *r
		seg, ok := h.rec.Last()
		if !ok || !seg.Harness.Valid() {
			return store.Segment{}, fmt.Errorf("host: the record of %s has no harness to resume", h.id)
		}
		if o.Model != "" {
			seg.Model = o.Model
		}
		if o.Cwd != "" {
			h.rec.Cwd = o.Cwd
		}
		h.gen = h.rec.EndpointGen
		return seg, nil
	}
	name := o.Harness
	if name == "" {
		name = harness.Claude
	}
	if !name.Valid() {
		return store.Segment{}, fmt.Errorf("host: no harness %q", name)
	}
	cwd := o.Cwd
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return store.Segment{}, fmt.Errorf("host: %w", err)
		}
		cwd = wd
	}
	machine := o.Machine
	if machine == "" {
		machine, _ = os.Hostname()
	}
	now := h.now()
	seg := store.Segment{Harness: name, Model: o.Model}
	h.rec = store.Record{
		ID: h.id, Machine: machine, Cwd: cwd, Origin: store.OriginTUI,
		Created: now, Updated: now, StatusLast: string(conv.Idle),
		Segments: []store.Segment{seg},
	}
	if r, err := h.dir.ReadRecord(h.id); err == nil {
		// A conversation started again under the id of one that exists
		// (a spawn retried): keep counting its generations.
		h.gen = r.EndpointGen
	}
	return seg, nil
}

// endLeftovers handles the run files an earlier host of this conversation
// left: it ends the harness a run file names when it is still the process
// the run file recorded, by its start time and its command line
// (proc.EndLeftover), removes that host's socket by its own generation's
// name, and removes the run file. The lock is held, so every such host is
// gone. The generation is taken past every one seen.
func (h *Host) endLeftovers() error {
	runs, err := h.dir.RunFiles(h.id)
	if err != nil {
		return err
	}
	for _, r := range runs {
		h.gen = max(h.gen, r.Gen)
		if r.HarnessPid > 0 && len(r.HarnessArgv) > 0 {
			switch ended, err := proc.EndLeftover(r.HarnessPid, r.HarnessStart, r.HarnessArgv, h.budget); {
			case err != nil:
				h.logf("the leftover harness %d of %s: %v", r.HarnessPid, h.id, err)
			case ended:
				h.logf("ended the leftover harness %d of %s", r.HarnessPid, h.id)
			case r.HarnessStart == 0:
				h.logf("the leftover harness %d of %s has no recorded start time and is left alone", r.HarnessPid, h.id)
			}
		}
		if r.Socket != "" && r.Key == h.key && filepath.IsAbs(r.Socket) && filepath.Base(r.Socket) == store.SocketName(h.key, r.Gen) {
			if err := store.RemoveSocket(filepath.Dir(r.Socket), h.key, r.Gen); err != nil {
				h.logf("the stale socket of %s: %v", h.id, err)
			}
		}
		if r.Pid != h.pid {
			if err := h.dir.RemoveRunFile(r.Pid); err != nil {
				h.logf("the stale run file of %s: %v", h.id, err)
			}
		}
	}
	return nil
}

// writeRunFile writes this host's run file as things stand.
func (h *Host) writeRunFile() error {
	rf := store.RunFile{ID: h.id, Key: h.key, Gen: h.gen, Socket: h.socket, HostStart: h.start}
	if h.sp != nil {
		if p, start := h.sp.processStart(); p != nil {
			rf.HarnessPid, rf.HarnessStart, rf.HarnessArgv = p.Pid(), start, p.Argv()
		}
	}
	return h.dir.WriteRunFile(h.pid, rf)
}

// driver returns the driver of the harness name for env.
func (h *Host) driver(name harness.Name, env []string) harness.Driver {
	if mk, ok := h.o.Drivers[name]; ok && mk != nil {
		return mk(env)
	}
	if name == harness.Codex {
		d := codex.New()
		d.Env = env
		return d
	}
	d := claude.New()
	d.Env = env
	return d
}

// release gives back what a failed Start took.
func (h *Host) release() {
	if h.cancel != nil {
		h.cancel() // kills a harness that started (proc)
	}
	if h.sess != nil {
		h.closeSession(h.sp.process())
	}
	if h.ep != nil {
		h.ep.stopAccepting()
		h.ep.close()
	}
	if h.items != nil {
		h.items.Close()
	}
	if h.lock != nil {
		h.dir.RemoveRunFile(h.pid)
		h.lock.Release()
	}
	h.sigStop()
}

// ID returns the conversation's id.
func (h *Host) ID() string { return h.id }

// Gen returns the generation of this host's endpoint.
func (h *Host) Gen() uint64 { return h.gen }

// Socket returns the path of the endpoint, "" when the conversation has
// none.
func (h *Host) Socket() string { return h.socket }

// HarnessPid returns the harness's pid, 0 when the driver started no
// process (a test's fake driver).
func (h *Host) HarnessPid() int {
	if p := h.sp.process(); p != nil {
		return p.Pid()
	}
	return 0
}

// Done is closed when the host has stopped.
func (h *Host) Done() <-chan struct{} { return h.done }

// Exit returns how the harness ended, once Done is closed: nil for exit
// code 0, a *harness.ExitError otherwise.
func (h *Host) Exit() error {
	<-h.done
	return h.exit
}

// Stop starts the stop sequence and returns at once; Done says when it
// has ended. A second Stop, during the sequence or after it, does
// nothing: the sequence is never started over.
func (h *Host) Stop() {
	h.stopOnce.Do(func() {
		close(h.stopping)
		go h.stop()
	})
}

// stop is the stop sequence.
func (h *Host) stop() {
	// 1. No more views: refuse ai.hello and remove the socket, first.
	if h.ep != nil {
		h.ep.stopAccepting()
	}
	// 2. The harness: EOF, SIGTERM and SIGKILL within the budget.
	var exit error
	p := h.sp.process()
	if p != nil {
		exit = proc.Stop(p, h.budget)
	}
	h.closeSession(p)
	select {
	case <-h.eventsDone:
	case <-time.After(eventsGrace):
		h.logf("the events of the harness of %s did not end within %v", h.id, eventsGrace)
	}
	// 3. The last state, to every view, and the record.
	h.do(context.Background(), func() {
		h.ended = true
		h.updateStatus()
		final := h.st.Clone()
		h.mu.Lock()
		h.final = &final
		h.mu.Unlock()
		for sub := range h.subs {
			sub.End()
		}
		clear(h.subs)
	})
	close(h.quit)
	<-h.ownerDone
	if h.ep != nil {
		h.ep.close()
	}
	// 4. The files, and the lock last.
	h.items.Close()
	if err := h.dir.RemoveRunFile(h.pid); err != nil {
		h.logf("the run file of %s: %v", h.id, err)
	}
	h.lock.Release()
	h.sigStop()
	h.cancel()
	h.exit = exit
	close(h.done)
}

// closeSession closes the harness's session within bounds: it waits
// eventsGrace for Session.Close, which returns once the driver has read
// the harness's stdout and stderr to their end; then it closes the read
// ends of the pipes of p, the harness's process (nil when the driver
// started none), which ends those reads, and waits eventsGrace again. A
// session still not closed is left to its goroutine: the host goes on
// stopping and releases the lock.
func (h *Host) closeSession(p *proc.Process) {
	closed := make(chan struct{})
	go func() {
		h.sess.Close()
		close(closed)
	}()
	t := time.NewTimer(eventsGrace)
	defer t.Stop()
	select {
	case <-closed:
		return
	case <-t.C:
	}
	h.logf("the output of the harness of %s did not end within %v; closing its pipes", h.id, eventsGrace)
	if p != nil {
		p.Close()
	}
	t.Reset(eventsGrace)
	select {
	case <-closed:
	case <-t.C:
		h.logf("the session of the harness of %s did not close", h.id)
	}
}

// do runs fn on the owner goroutine and waits for it. It returns
// conv.ErrEnded when the owner has ended, without running fn.
func (h *Host) do(ctx context.Context, fn func()) error {
	ran := make(chan struct{})
	select {
	case h.cmds <- func() { fn(); close(ran) }:
	case <-h.ownerDone:
		return conv.ErrEnded
	case <-ctx.Done():
		return ctx.Err()
	}
	<-ran
	return nil
}

// own is the owner goroutine: it folds the harness's events in and runs
// what do hands it, until the stop sequence closes quit.
func (h *Host) own(events <-chan harness.Event) {
	defer close(h.ownerDone)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
				close(h.eventsDone)
				h.Stop() // the harness ended by itself, or is being stopped
				continue
			}
			h.apply(ev)
		case fn := <-h.cmds:
			fn()
		case <-h.quit:
			return
		}
	}
}

// apply folds one event of the harness in and passes it on.
func (h *Host) apply(ev harness.Event) {
	h.st.Apply(ev)
	switch {
	case ev.Session != nil:
		seg := &h.rec.Segments[len(h.rec.Segments)-1]
		if ev.Session.ID != "" && ev.Session.ID != seg.HarnessSession || ev.Session.Model != "" && ev.Session.Model != seg.Model {
			if ev.Session.ID != "" {
				seg.HarnessSession = ev.Session.ID
			}
			if ev.Session.Model != "" {
				seg.Model = ev.Session.Model
			}
			h.writeRecord()
		}
	case ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted:
		h.running[ev.Turn.ID] = true
		h.awaitTurn = false
		h.seen(ev.Turn.Ref)
		h.dequeue(ev.Turn.Ref)
	case ev.Turn != nil:
		delete(h.running, ev.Turn.ID)
		h.seen(ev.Turn.Ref)
		h.dequeue(ev.Turn.Ref)
		for _, r := range ev.Turn.Covers {
			h.seen(r)
			h.dequeue(r)
		}
	case ev.Item != nil && ev.Item.State != harness.ItemRunning:
		h.logItem(*ev.Item)
	case ev.Notice != nil && ev.Notice.Ref != "":
		// The driver dropped a message it held: its turn never starts.
		h.seen(ev.Notice.Ref)
		h.dequeue(ev.Notice.Ref)
	}
	h.emit(conv.Event{Kind: conv.KindHarness, Harness: &ev})
	h.updateStatus()
}

// seen remembers the ref of a turn that started or ended, for a Send that
// returns after it.
func (h *Host) seen(ref harness.TurnRef) {
	if ref == "" {
		return
	}
	h.recent = append(h.recent, ref)
	if len(h.recent) > recentRefs {
		h.recent = h.recent[len(h.recent)-recentRefs:]
	}
}

// dequeue takes the message with this ref out of the queue.
func (h *Host) dequeue(ref harness.TurnRef) {
	if ref == "" {
		return
	}
	n := len(h.st.Queue)
	h.st.Queue = slices.DeleteFunc(h.st.Queue, func(q conv.Queued) bool { return q.Ref == ref })
	if len(h.st.Queue) != n {
		h.emitQueue()
	}
}

func (h *Host) emitQueue() {
	h.emit(conv.Event{Kind: conv.KindQueue, Queue: slices.Clone(h.st.Queue)})
}

// sent is the owner's part of a Send that succeeded.
func (h *Host) sent(ref harness.TurnRef, in harness.Input, wasIdle bool) {
	if h.rec.Title == "" {
		if t := titleOf(in.Text); t != "" {
			h.rec.Title, h.st.Title = t, t
			h.emit(conv.Event{Kind: conv.KindTitle, Title: t})
			h.writeRecord()
		}
	}
	if slices.Contains(h.recent, ref) {
		return // its turn has started already
	}
	switch {
	case wasIdle:
		h.awaitTurn = true
	case in.Delivery == harness.Queue:
		h.st.Queue = append(h.st.Queue, conv.Queued{Ref: ref, Text: in.Text})
		h.emitQueue()
	}
}

// titleOf makes a title of a first message: its first line that is not
// blank, cut to maxTitle runes.
func titleOf(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxTitle {
			line = string([]rune(line)[:maxTitle])
		}
		return line
	}
	return ""
}

// logItem appends a final item to the item log.
func (h *Host) logItem(it harness.Item) {
	if h.items == nil || h.logFull {
		return
	}
	err := h.items.Append(store.Entry{Segment: len(h.rec.Segments) - 1, At: h.now(), Item: it})
	if errors.Is(err, store.ErrLogFull) {
		h.logFull = true
		h.logf("the item log of %s is full", h.id)
	} else if err != nil {
		h.logf("the item log of %s: %v", h.id, err)
	}
}

// emit numbers ev and pushes it to every subscriber.
func (h *Host) emit(ev conv.Event) {
	h.seq++
	ev.Seq = h.seq
	h.st.Seq = h.seq
	for sub := range h.subs {
		sub.Push(ev)
	}
}

// updateStatus works the status out, and passes a change on to the views
// and the record.
func (h *Host) updateStatus() {
	s := conv.Idle
	switch {
	case h.ended:
		s = conv.Ended
	case len(h.st.Requests) > 0:
		s = conv.Blocked
	case len(h.running) > 0 || h.awaitTurn || h.inflight > 0 || len(h.st.Queue) > 0:
		s = conv.Working
	}
	if s == h.st.Status {
		return
	}
	h.st.Status = s
	h.emit(conv.Event{Kind: conv.KindStatus, Status: s})
	h.rec.StatusLast = string(s)
	h.writeRecord()
}

// writeRecord writes the record, stamped now.
func (h *Host) writeRecord() {
	h.rec.Updated = h.now()
	if err := h.dir.WriteRecord(&h.rec); err != nil {
		h.logf("the record of %s: %v", h.id, err)
	}
}

// spawner is the harness.Spawner of a host: proc's, keeping the process
// it started and its start time for the stop sequence and the run file,
// and calling started once the process exists, on the goroutine of the
// driver's Start.
type spawner struct {
	started func()

	mu    sync.Mutex
	p     *proc.Process
	start int64 // platform.StartTime of p, 0 when it could not be read
}

func (s *spawner) Start(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
	p, err := proc.Start(ctx, argv, env, dir)
	if err != nil {
		return nil, err
	}
	// Until proc reaps it, even after it exited, the pid is the harness's;
	// one reaped already has no start time to read, and gets 0.
	start, _ := platform.StartTime(p.Pid())
	s.mu.Lock()
	s.p, s.start = p, start
	s.mu.Unlock()
	if s.started != nil {
		s.started()
	}
	return p, nil
}

func (s *spawner) process() *proc.Process {
	p, _ := s.processStart()
	return p
}

// processStart returns the process and its start time.
func (s *spawner) processStart() (*proc.Process, int64) {
	if s == nil {
		return nil, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.p, s.start
}
