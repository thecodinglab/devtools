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
//     a SIGTERM, or a SIGHUP inside a pane, cuts the start short, and a
//     SIGHUP outside one makes a start that succeeds go headless
//     (watchStart);
//  2. takes the conversation's lock, waiting up to store.ResumeWait on a
//     resume for a host that is still stopping;
//  3. ends a leftover harness named by an old run file of the conversation,
//     after checking its start time and its argv, and removes that host's
//     socket and run file, and the files its harness sessions left in
//     <state>/ai/mcp;
//  4. bumps the endpoint generation past every one seen, writes the record
//     and its own run file, and listens on the unix endpoint, accepting
//     only peers of its own uid. The record of a new conversation is
//     discarded again (store.Discard) when the start fails after it, so
//     that a conversation whose harness did not start leaves no record;
//  5. starts the harness through internal/ai/proc, with DEVTOOLS_AI_STATE in
//     its environment and the devtools MCP server injected with a new
//     credential (mcp.go), as every harness session the host starts gets
//     it. A resume starts the last segment's harness: its own
//     session when the segment has had a turn, and otherwise what a switch
//     to that harness would start (switch.go), so that a catch-up or a
//     preamble the segment never delivered is computed again. The run
//     file is written again with the harness's pid, start time and argv as soon as the process
//     exists, before the driver's handshake, so that a host killed during
//     the handshake leaves a run file that names its harness.
//
// A resume of an id that has no record but a spawn spec starts the
// conversation another one spawned (spawned.go): at step 2 it takes the
// spec under the quota lock and writes the record and the run file before
// letting that lock go, and once the harness runs, before the endpoint
// answers a hello, it sends the spec's prompt as the first message. A
// resume of a spawned conversation's record takes a place of the quota
// again at step 4 (spawn.Admit): the count, and the record and run file,
// under the quota lock, refused with the errors of the limits.
//
// One goroutine owns the conversation's state: it folds the harness's
// events in, writes the record and the item log, and pushes the events to
// every subscriber's bounded queue. Calls into the harness (send, answer,
// interrupt) run on the caller's goroutine, never on the owner's, so a
// harness that stops reading its stdin cannot stop the events. The owner
// also keeps the turn ledger (turns.go), what became of the turn of every
// ref a Send returned, which ai.turn reads; the last turn that ended goes
// into the record as well, so that it outlives the host.
//
// A host runs one harness session at a time, but not one for its whole
// life: a switch of harness (switch.go) closes the session and starts
// another. Each harness session is a live. The owner reads the events of
// the live the conversation runs on, and knows by it which segment an
// event belongs to; a switch marks the outgoing live retired before it
// closes it, so that the end of its events is not the end of the host.
// The events of a live the owner does not read (one a switch started but
// the stop sequence kept from running, one whose events did not end in
// time) are drained, so that no driver blocks on them.
//
// The stop sequence (Stop, a signal, or the harness ending by itself)
// first stops accepting ai.hello and removes the socket, then ends every
// harness that runs with proc.Stop within its budget, in parallel: the
// live one and, during a switch, the outgoing one being closed or the
// incoming one being started, so that a hangup in the middle of a switch
// still ends whichever harness is live. Then it writes the record a last
// time, removes the run file and releases the lock, last, so that a host
// waiting for the lock finds everything in order. It runs once; a SIGTERM
// that arrives while it runs keeps it running instead of starting it over.
//
// One host runs per process: the run file is named by the process's pid.
//
// Outside a devtools pane a hangup does not end the host: it goes
// headless (headless.go). It tells its local view to let go of the
// terminal, waits for that at most headlessWait, moves its standard input
// to /dev/null and its standard output and error to the conversation's log
// (<state>/ai/log/<id>.log) with dup2, and logs there from then on, its
// harness, endpoint and record running on. It stays in its session, which
// has lost its terminal; it needs no setsid. A headless host ends after
// Options.IdleExit in which no turn ran, no request waited and nothing was
// attached (idle.go). Outside a pane the host also holds its own keep-awake
// lock while its conversation is working (awake.go); inside one the
// server's lock covers the working status, and the host's own covers
// what the status does not show: background agents past their turn and a
// switch's hidden summary. Outside a pane the host also registers its
// conversation with the devtools server of the machine, when one runs, so
// that the hub lists it (register.go); inside one the pane's tracker
// reports it.
package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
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
	// MCPCommand is the program of the devtools MCP server injected into
	// every harness session, run as `<MCPCommand> ai mcp`; "" is this
	// process's executable (os.Executable). Tests name the test binary.
	MCPCommand string
	// Limits are the limits on the conversations this one spawns (the
	// config's ai-spawn line in the CLI); the zero value is the machine's
	// defaults. They are the default tools' (defaultTools); a ToolRunner
	// of Tools has its own.
	Limits spawn.Limits
	// Tools runs the devtools tools that the MCP server of the harness
	// calls over the endpoint (ai.tool), for this conversation at its
	// depth; nil is an index of Dir and the user's home without workspace
	// roots, with Limits (defaultTools).
	Tools ToolRunner
	// Drivers makes the driver of a harness for an environment; nil, or a
	// harness missing from it, is the real driver.
	Drivers map[harness.Name]func(env []string) harness.Driver

	// InPane is set when the host runs inside a devtools pane
	// (DEVTOOLS_PANE is set; InPane reads it). Inside a pane a hangup
	// stops the host, and it holds a keep-awake lock of its own only for
	// the work its status does not show (keepAwake): the server's lock
	// follows the working status the view reports; outside one a hangup
	// makes it go headless, and it holds the lock while its conversation
	// is working.
	InPane bool
	// Headless starts the host headless, with no view (devtools ai host):
	// it moves its standard input, output and error as a hangup outside a
	// pane would, before it takes the lock, and a hangup does nothing.
	Headless bool
	// OnHeadless is called once when the host goes headless after a
	// hangup or GoHeadless, before its descriptors move: it makes the
	// local view let go of the terminal and returns once the view has, or
	// once ctx ends, after at most headlessWait. The host stops waiting at
	// the end of ctx whatever OnHeadless does. A hangup during Start does
	// not call it: no view runs before Start returns, and the caller
	// finds Headless closed instead. nil: there is no view.
	OnHeadless func(ctx context.Context)
	// MoveStdio moves the descriptors 0, 1 and 2 of the process when the
	// host goes headless: /dev/null onto 0 and log onto 1 and 2 (log is
	// nil when the log could not be opened: /dev/null onto all three).
	// nil is the real move with dup2; tests that run in the test runner's
	// own process pass a stand-in.
	MoveStdio func(log *os.File) error
	// IdleExit is how long a headless host goes on with nothing to do
	// before it ends; zero is DefaultIdleExit.
	IdleExit time.Duration
	// Register is the socket of the devtools server a host outside a pane
	// registers its conversation with, so that the hub lists it
	// (register.go); "" registers nothing, and a host with InPane never
	// registers. The CLI sets it to proto.SocketPath() outside a pane
	// unless DEVTOOLS_AI_REGISTER is 0; tests leave it empty, so that no
	// host of theirs reaches a real server.
	Register string
	// Notices is the socket of the devtools server the host tells what a
	// user who is away may have to know, its questions and the ends of its
	// turns (notice.go), inside a pane as outside; "" tells nothing. A host
	// that registers tells it on the same connection, so the two name one
	// server. The CLI sets it to proto.SocketPath() unless
	// DEVTOOLS_AI_REGISTER is 0, and tests leave it empty.
	Notices string
	// Inhibit takes a hold on the machine's sleep, held while the
	// conversation works (keepAwake); nil is platform.InhibitSleep.
	// DEVTOOLS_INHIBIT_SLEEP=0 in the host's environment turns the hold
	// off, injected or not.
	Inhibit func(who, why string) (SleepHold, error)
	// Signals delivers SIGHUP and SIGTERM; nil registers for them with
	// signal.Notify. Tests send on a channel of their own.
	Signals <-chan os.Signal
	// Budget bounds the two waits of the harness's stop sequence; zero is
	// proc.DefaultBudget.
	Budget proc.Budget
	// SummaryWait bounds the hidden turn in which a switch asks the
	// outgoing harness for a summary of the oldest turns; zero is
	// DefaultSummaryWait.
	SummaryWait time.Duration
	// StallAfter is how long a turn may run with nothing at all from its
	// harness, no event and no frame, before the views are warned
	// (harness.NoticeStalled); RetryStallAfter how long the harness may
	// retry a request to its API before they are (harness.NoticeRetryStalled);
	// InterruptWait how long an interrupt may take to end the turn before
	// the next one ends the harness instead (harness.NoticeStuck). Zero is
	// DefaultStallAfter, DefaultRetryStallAfter and DefaultInterruptWait
	// (recover.go).
	StallAfter, RetryStallAfter, InterruptWait time.Duration

	// Live finds the endpoint of the host that runs the conversation id,
	// for the note a conversation spawned with notify sends its parent at
	// the end of a turn (notify.go); nil is Dir.Live. Tests that run a
	// parent's host and a child's in one process, whose run files share
	// the process's pid and so its name, point it at the parent's socket.
	Live func(id string) (string, bool)

	// Sockets overrides where the endpoint goes; nil is Dir.Sockets().
	Sockets *store.Sockets
	// OwnUID and PeerUID check a peer of the endpoint, and the server the
	// host registers with (register.go); nil is getuid and
	// platform.PeerUID.
	OwnUID  func() uint32
	PeerUID func(*net.UnixConn) (uint32, error)

	// Snapshot writes the files of the git worktree that holds dir into
	// a tree object of its repository and returns the tree's id and the
	// worktree's top level as git names it, touching nothing else of the
	// repository but its objects (devgit.SnapshotTop, which the CLI sets). A message that starts a turn while nothing
	// runs is held until the snapshot of the conversation's directory has
	// been taken, at most snapshotWait, and the record keeps the tree as
	// the base of that turn (store.Record.TurnBase; turnbase.go). nil
	// takes no snapshots.
	Snapshot func(ctx context.Context, dir string) (tree, top string, err error)

	// Now stamps the record and the item log; nil is time.Now.
	Now func() time.Time
	// Log receives one line per thing the host could not do but went on
	// without (a record it could not write, no endpoint); nil drops them.
	// Once the host is headless its lines go to its log file instead.
	Log func(format string, args ...any)

	// step, when set, is called at each step of a message under a client
	// id (client.go): a test kills the host there.
	step func(name string)
}

// InPane reports whether this process runs inside a devtools pane.
func InPane() bool { return os.Getenv(proto.EnvPane) != "" }

// Errors of Start.
var (
	// ErrBusy: another host runs the conversation (store.ErrBusy). Start
	// returns it as a *BusyError, which names the conversation.
	ErrBusy = store.ErrBusy
	// ErrNoRecord: a resume of a conversation that has no record.
	ErrNoRecord = errors.New("host: the conversation has no record")
	// ErrStopped: a SIGTERM, or a SIGHUP inside a pane, came while the
	// host started. The harness, if it had started, is killed, and nothing
	// of the host runs. A SIGHUP outside a pane does not stop a start.
	ErrStopped = errors.New("host: stopped by a signal while starting")
)

// StartError is the error of a harness that did not start: Start's, for
// the harness the conversation starts or resumes on, and Switch's, for
// the harness it was to switch to. Harness names it, since a resume does
// not say which harness its record runs on; Err is the driver's or the
// spawner's, which tells a harness that is not installed
// (harness.ErrNotInstalled) or too old (harness.ErrTooOld) from one
// that failed otherwise.
type StartError struct {
	Harness harness.Name
	Err     error
}

func (e *StartError) Error() string {
	return fmt.Sprintf("host: starting %s: %v", e.Harness, e.Err)
}

func (e *StartError) Unwrap() error { return e.Err }

// BusyError is the error of a Start refused because another host runs
// the conversation; it matches ErrBusy. ID is the conversation's id.
type BusyError struct{ ID string }

func (e *BusyError) Error() string {
	return "host: another host runs the conversation " + e.ID
}

// Is makes a BusyError match ErrBusy.
func (e *BusyError) Is(target error) bool { return target == ErrBusy }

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

	lock    *store.Lock
	created bool // Start writes the first record of a new conversation, which a failed start discards
	items   *store.ItemLog
	ep      *endpoint
	socket  string
	env     []string        // the harness's environment, DEVTOOLS_AI_STATE included
	cwd     string          // the conversation's directory, the caller's of ai.tool; fixed by Start
	mcpCmd  string          // the program of the injected MCP server, "" for none (mcpCommand)
	tools   ToolRunner      // what ai.tool runs
	ctx     context.Context // the lifetime of every harness of the host
	cancel  context.CancelFunc
	sigStop func()

	summaryWait time.Duration
	// The thresholds of recover.go: Options.StallAfter, RetryStallAfter and
	// InterruptWait, or their defaults.
	stallAfter, retryStallAfter, interruptWait time.Duration
	carryRead                                  int // the bytes of the item log a switch keeps (readLog): carryRead, less in tests

	// A spawned conversation (spawned.go). spec is the spawn spec Start
	// took, nil for every other start; strictMCP is set for a conversation
	// whose record says it was spawned, on every harness start, resumes and
	// switches included. carried is the carried context a spawn with continue_from started with: the spec's,
	// or on a later start the one the store kept (store.ReadCarried); nil
	// for any other conversation. All of them are fixed by Start before any
	// harness starts.
	spec      *store.SpawnSpec
	carried   *store.SpawnCarry
	strictMCP bool
	// prepared is the conversation a phone prepared that this start began,
	// or whose first message a host before this one did not see through
	// (prepared.go); nil for none, and once that message has a ref.
	prepared *store.Prepared
	depth    int // the record's depth: a tool call's Caller.Depth

	cmds      chan func()
	quit      chan struct{} // closed by the stop sequence: the owner ends
	ownerDone chan struct{} // closed when the owner goroutine has ended

	// Owned by the owner goroutine once Start has returned.
	cur *live      // the harness session the conversation runs on
	sw  *switching // the switch in progress, nil when none
	// pending: the last segment of the record is the one a rewind goes on
	// in, written before its session started (rewind.go); begin takes its
	// place.
	pending   bool
	rec       store.Record
	st        conv.State
	seq       uint64
	subs      map[*conv.Sub]struct{}
	running   map[string]bool
	bgAgents  map[string]bool        // the item ids of the background agents that run past their turn (agents.go)
	awaitTurn bool                   // a message or a command was sent with nothing running; its turn has not started
	claim     *baseClaim             // the claim of the Send that began from idle and takes its turn's base, until its part in deliver (turnbase.go)
	drops     uint64                 // the Interrupts that cancelled the queue: a call that waits behind a claim since before one is dropped (claimWait)
	inflight  int                    // calls of Send in progress
	sending   map[string]*clientSend // the calls of SendClient under way, by their id (client.go)
	controls  int                    // control calls in progress (local.control); a switch waits for them as for inflight
	started   uint64                 // the turn starts folded in, which only grows: a control call tells a start meanwhile (endControl)
	taken     []takenMsg             // the messages a switch took back from the outgoing driver, for the next (switch.go)
	recent    []harness.TurnRef
	turns     *ledger // what became of the turn of every ref (turns.go)
	ended     bool
	logFull   bool
	idleWait  chan struct{} // closed and cleared when the status changes, for a switch that waits
	hidden    bool          // a switch's hidden summary turn runs: the machine is kept awake (keepAwake)
	watch     watchdog      // the stall watch, the wait of an interrupt and the restarts (recover.go)

	// The note of a turn to the parent (notify.go), also owned by the
	// owner goroutine: noteRef is the ref of the last turn a note was
	// started for, noting is set while the goroutine of a note runs, and
	// notePending when a turn ended meanwhile, to be noted after it. A
	// resumed host starts with noteRef the record's last turn, which its
	// earlier host was the one to note. As a parent: noted holds, for each
	// child, the ref of the last turn of it this host queued a note of,
	// and notedOrder the children in the order they came, at most
	// maxNoted of them, the oldest let go first; the request a child
	// waits on the user for is kept the same way, under the child's id
	// and askKey. noteAsk is the request of the record's Asking the last
	// note of a request was started for. askRetryFor is the request a busy
	// parent did not queue the note of, and askRetry the wait before it is
	// sent again the next time (askAgain).
	noteRef     harness.TurnRef
	noteAsk     string
	askRetryFor string
	askRetry    time.Duration
	noting      bool
	notePending bool
	noted       map[string]harness.TurnRef
	notedOrder  []string

	// The bytes of images the host holds for messages, owned by the owner
	// goroutine too (images.go, reserveImages): sendingImages those of the calls of Send in
	// progress, queuedImages those of the queued messages that hold
	// images, by their ref in st.Queue. imageMax bounds the two together.
	sendingImages int64
	queuedImages  map[harness.TurnRef]int64
	imageMax      int64

	mu    sync.Mutex
	final *conv.State // the last state, once the owner has ended
	// Under mu: what the stop sequence, the run file and ai.hello read.
	harness    harness.Name    // the harness of the live segment
	spawnTurn  harness.TurnRef // the ref of a spawned conversation's first prompt (Record.SpawnTurn), "" for none
	curLive    *live           // the live the conversation runs on, as install last set it
	lives      []*live         // every harness session that may run: the live one, and during a switch the outgoing or the incoming one
	runSp      *spawner        // the spawner of the newest harness process, which the run file names
	stopped    bool            // the stop sequence has taken the lives; no harness starts after it
	switchDone chan struct{}   // closed when the switch in progress has ended; nil when none runs

	// Set while the goroutine of a snapshot runs, which may be past the
	// wait of its Send: no other snapshot starts until it has ended
	// (turnbase.go).
	snapBusy atomic.Bool

	// Headless mode (headless.go, idle.go, awake.go).
	headlessOnce atomic.Bool             // set by the first hangup or GoHeadless; later ones do nothing
	headlessC    chan struct{}           // closed when the host begins to go headless
	logOut       atomic.Pointer[os.File] // the log file once the host is headless; its lines go there
	logMu        sync.Mutex              // held by detach and closeLog: no descriptor moves after the end
	logShut      bool                    // under logMu: closeLog ran, and a detach from then on does nothing
	idleExit     time.Duration           // Options.IdleExit or DefaultIdleExit
	awake        *awake                  // the keep-awake lock; nil when turned off
	reg          *register               // the registration with the server and the notices to it (register.go); nil without either
	notices      *notices                // what the host tells the server of (notice.go), nil without Options.Notices
	asked        map[string]bool         // owned by the owner goroutine: the tokens of the requests a notice was made for
	since        time.Time               // owned by the owner goroutine: when the status last changed, for the registration
	headless     bool                    // owned by the owner goroutine: the host is headless
	idleT        *time.Timer             // owned by the owner goroutine: runs while the headless host has nothing to do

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
		o:           o,
		pid:         os.Getpid(),
		now:         o.Now,
		logf:        o.Log,
		budget:      o.Budget,
		cmds:        make(chan func()),
		quit:        make(chan struct{}),
		ownerDone:   make(chan struct{}),
		subs:        map[*conv.Sub]struct{}{},
		running:     map[string]bool{},
		bgAgents:    map[string]bool{},
		sending:     map[string]*clientSend{},
		asked:       map[string]bool{},
		turns:       newLedger(),
		imageMax:    queuedImageMax,
		stopping:    make(chan struct{}),
		done:        make(chan struct{}),
		summaryWait: o.SummaryWait,
		carryRead:   carryRead,
		headlessC:   make(chan struct{}),
		idleExit:    o.IdleExit,
	}
	if h.now == nil {
		h.now = time.Now
	}
	h.start, _ = platform.StartTime(h.pid)
	h.logf = h.log
	if h.idleExit <= 0 {
		h.idleExit = DefaultIdleExit
	}
	if h.budget == (proc.Budget{}) {
		h.budget = proc.DefaultBudget
	}
	if h.summaryWait <= 0 {
		h.summaryWait = DefaultSummaryWait
	}
	h.stallAfter, h.retryStallAfter, h.interruptWait = o.StallAfter, o.RetryStallAfter, o.InterruptWait
	if h.stallAfter <= 0 {
		h.stallAfter = DefaultStallAfter
	}
	if h.retryStallAfter <= 0 {
		h.retryStallAfter = DefaultRetryStallAfter
	}
	if h.interruptWait <= 0 {
		h.interruptWait = DefaultInterruptWait
	}

	// 1. The signals, before anything else is started. Until Start
	// returns, a SIGTERM, or a SIGHUP inside a pane, cancels h.ctx, the
	// harness's lifetime, and Start returns ErrStopped; so does the end of
	// ctx, with ctx's error. A SIGHUP outside a pane is kept for the end
	// of the start (watchStart).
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
	started := false
	defer func() {
		if err != nil && !started {
			var se *StartError
			if h.lock != nil && errors.As(err, &se) {
				h.noteFailure(err)
			}
			if h.created && h.lock != nil {
				if derr := h.dir.Discard(h.id); derr != nil {
					h.logf("the record of %s, whose start failed: %v", h.id, derr)
				}
			}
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
	if o.Headless {
		// devtools ai host: headless from the start. A launcher put the
		// descriptors on the log already; they are moved again all the
		// same, so that a host started any other way writes nothing to a
		// terminal it may lose.
		h.headlessOnce.Store(true)
		close(h.headlessC)
		h.headless = true
		h.detach("runs headless")
	}

	// 2. The lock.
	wait := time.Duration(0)
	if o.Resume {
		wait = store.ResumeWait
	}
	if h.lock, err = h.dir.LockWait(h.id, wait); err != nil {
		if errors.Is(err, store.ErrBusy) {
			return nil, &BusyError{ID: h.id}
		}
		return nil, err
	}
	if h.ctx.Err() != nil {
		return nil, cut()
	}

	// The record: read on a resume, new otherwise. A resume of an id
	// without a record that has a spawn spec instead starts the spawned
	// conversation (spawned.go), and from here on is no resume.
	seg, err := h.loadRecord()
	if err != nil {
		return nil, err
	}
	o = h.o
	h.turns.seed(h.rec.LastTurn)
	if lt := h.rec.LastTurn; lt != nil {
		h.noteRef = lt.Ref // noted, or not, by the host that recorded it (notify.go)
	}
	h.strictMCP = h.rec.Origin == store.OriginSpawn
	h.spawnTurn = h.rec.SpawnTurn
	h.depth = h.rec.Depth
	h.loadCarried()

	// 3. Leftovers of an earlier host of this conversation.
	if err := h.endLeftovers(); err != nil {
		return nil, err
	}
	if h.ctx.Err() != nil {
		return nil, cut()
	}

	// 4. The generation, the record, the run file and the endpoint. A
	// spawned conversation that is resumed, not started from its spec,
	// takes a place of the spawn quota again: its record and run file are
	// written under the quota lock, after the count (spawn.Admit).
	publish := func() error {
		h.gen++
		h.rec.EndpointGen = h.gen
		h.rec.StatusLast = string(conv.Idle)
		h.rec.Updated = h.now()
		if err := h.dir.WriteRecord(&h.rec); err != nil {
			return err
		}
		sockets := h.dir.Sockets()
		if o.Sockets != nil {
			sockets = *o.Sockets
		}
		var err error
		if h.socket, err = sockets.Path(h.key, h.gen); err != nil {
			h.logf("no endpoint for %s: %v", h.id, err)
			h.socket = ""
		}
		return h.writeRunFile()
	}
	if h.spec == nil && h.rec.Origin == store.OriginSpawn {
		err = spawn.Admit(h.dir, h.limits(), h.id, h.rec.Parent, publish)
	} else {
		err = publish()
	}
	if err != nil {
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

	// The history a view draws, from the item log of earlier runs, with
	// the segments it falls into.
	var entries []store.Entry
	if o.Resume {
		if entries, err = h.dir.ReadItems(h.id, store.ReadBack); err != nil {
			h.logf("the item log of %s: %v", h.id, err)
		}
		for _, e := range entries {
			h.st.Put(e.Item)
		}
		h.st.History = len(h.st.Items)
	}
	h.st.ID = h.id
	h.st.Title = h.rec.Title
	h.st.Status = conv.Idle
	h.since = h.now()
	for i, sg := range h.rec.Segments {
		at := 0
		for at < len(entries) && entries[at].Segment < i {
			at++
		}
		cs := conv.Segment{Harness: sg.Harness, Model: sg.Model, AtItem: at, Restarted: sg.Restarted, Carried: sg.Carried}
		if sg.Took != "" {
			cs.Model, cs.Reported = sg.Took, true
		}
		h.st.AddSegment(cs)
	}
	if h.items, err = h.dir.OpenItemLog(h.id); err != nil {
		h.logf("the item log of %s: %v", h.id, err)
		h.items = nil
	}
	h.noteContinued()

	// 5. The harness. The spawner writes the run file as soon as the
	// process exists; the driver's handshake comes after. A resume whose
	// last segment had no turn starts what a switch to its harness would.
	env := o.Env
	if env == nil {
		env = os.Environ()
	}
	h.env = append(slices.Clone(env), h.dir.Env())
	h.cwd = h.rec.Cwd
	h.mcpCmd = h.mcpCommand()
	h.tools = o.Tools
	if h.tools == nil {
		h.tools = h.defaultTools()
	}
	last := len(h.rec.Segments) - 1
	opts := harness.Options{Cwd: h.rec.Cwd, Resume: seg.HarnessSession, Model: seg.Model, Effort: o.Effort}
	h.continueOptions(&opts)
	// A segment whose session went on past a rewind is never resumed:
	// one left last by a rewind that could not start the session after
	// it starts as a switch would, and so does one that never reported its
	// session.
	if o.Resume && (!hasTurns(&h.rec, last, usersOf(entries)) || h.rec.Segments[last].Stale || seg.HarnessSession == "") {
		c := h.carryPinned(&h.rec, h.readLog(), seg.Harness)
		c.options(&opts)
		if c.fork {
			h.logf("the fork %s ran no turn: forking %s again from %s", h.id, seg.Harness, c.resume)
		} else {
			h.logf("the last segment of %s had no turn: starting %s with %d items carried", h.id, seg.Harness, len(c.items))
		}
	}
	l, err := h.startLive(seg.Harness, opts)
	if err != nil && opts.Fork && h.rec.Segments[last].Fork != nil && h.ctx.Err() == nil {
		// The segment a rewind or a fork at a message began cannot be
		// forked again from its source: it starts from the conversation's
		// own items instead, and once that has started, for good (the
		// record is written when the session is installed).
		h.logf("forking %s again for %s: %v; starting with the turns before carried", seg.Harness, h.id, err)
		fork := h.rec.Segments[last].Fork
		h.rec.Segments[last].Fork = nil
		opts = harness.Options{Cwd: h.rec.Cwd, Model: seg.Model, Effort: o.Effort}
		carryFor(&h.rec, h.readLog(), seg.Harness, h.carried).options(&opts)
		l, err = h.startLive(seg.Harness, opts)
		if err != nil {
			h.rec.Segments[last].Fork = fork
		}
	}
	if h.ctx.Err() != nil {
		return nil, cut() // release closes a session that started
	}
	if err != nil {
		return nil, &StartError{Harness: seg.Harness, Err: err}
	}
	w.end() // a signal from here on waits in sigs for watchSignals

	h.install(l, last)
	if os.Getenv(EnvInhibit) != "0" {
		h.awake = newAwake(o.Inhibit, h.logf)
	}
	if hosts := !o.InPane && o.Register != ""; hosts || o.Notices != "" {
		path := o.Notices
		if hosts {
			path = o.Register
		}
		h.reg = newRegister(path, hosts, o.Notices != "", h.logf, o.OwnUID, o.PeerUID)
		h.notices = h.reg.notes
		h.report()
	}
	h.checkIdle() // a host headless from the start has nothing to do yet
	go h.own()
	go h.watchSignals(sigs)
	if w.hungUp {
		// The terminal went away while the host started: it goes on
		// headless at once, as after a hangup once started. No view runs
		// yet, so none is told; the caller finds Headless closed.
		h.goHeadless(false, "lost its terminal while starting and goes on headless")
	}
	// A spawned conversation's first message is its spec's prompt, sent
	// before the endpoint answers a hello, so that the spawner's hello
	// finds the turn's ref in the welcome. A prompt the harness does not
	// take ends the host: nothing would ever send it.
	if h.spec != nil {
		if perr := h.sendSpawnPrompt(ctx); perr != nil {
			started = true // the stop sequence releases what Start took
			h.Stop()
			<-h.Done()
			return nil, perr
		}
	}
	// That of a conversation prepared on a phone goes the same way.
	if h.prepared != nil {
		if perr := h.sendPrepared(ctx); perr != nil {
			started = true
			h.noteFailure(perr)
			h.Stop()
			<-h.Done()
			return nil, perr
		}
	}
	if err := h.dir.RemoveStartFailure(h.id); err != nil {
		h.logf("the failed start of %s: %v", h.id, err)
	}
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
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return store.Segment{}, err
		}
		if perr := h.takePrepared(); perr != nil {
			if err != nil {
				return store.Segment{}, perr
			}
			h.logf("the prepared conversation %s: %v", h.id, perr) // its record goes on without
		}
		if err != nil && h.prepared != nil {
			return h.startPrepared(), nil
		}
		if err != nil {
			return h.claimSpawn()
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
	cwd := o.Cwd
	var seg store.Segment
	if !name.Valid() {
		return store.Segment{}, fmt.Errorf("host: no harness %q", name)
	}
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
	seg.Harness, seg.Model = name, o.Model
	h.rec = store.Record{
		ID: h.id, Machine: machine, Cwd: cwd, Origin: store.OriginTUI,
		Created: now, Updated: now, StatusLast: string(conv.Idle),
		Segments: []store.Segment{seg},
	}
	r, err := h.dir.ReadRecord(h.id)
	switch {
	case err == nil:
		// A conversation started again under the id of one that exists
		// (a spawn retried): keep counting its generations, and keep its
		// record should this start fail.
		h.gen = r.EndpointGen
	case errors.Is(err, os.ErrNotExist):
		h.created = true
	}
	return seg, nil
}

// endLeftovers handles the run files an earlier host of this conversation
// left: it ends the harness a run file names when it is still the process
// the run file recorded, by its start time and its command line
// (proc.EndLeftover), removes that host's socket by its own generation's
// name, and removes the run file; then it removes the files the harness
// sessions of such a host left in <state>/ai/mcp. The lock is held, so
// every such host is gone. The generation is taken past every one seen.
func (h *Host) endLeftovers() error {
	runs, err := h.dir.RunFiles(h.id)
	if err != nil {
		return err
	}
	defer func() {
		if n, err := h.dir.RemoveSessionFiles(h.id); err != nil {
			h.logf("the leftover session files of %s: %v", h.id, err)
		} else if n > 0 {
			h.logf("removed %d leftover session files of %s", n, h.id)
		}
	}()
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

// limits are the limits on spawned conversations of Options.Limits, or
// this machine's defaults when they are the zero value, as the default
// tools take them.
func (h *Host) limits() spawn.Limits {
	if h.o.Limits != (spawn.Limits{}) {
		return h.o.Limits
	}
	return spawn.Current(nil)
}

// writeRunFile writes this host's run file as things stand: it names the
// newest harness process, the one a switch started last.
func (h *Host) writeRunFile() error {
	rf := store.RunFile{ID: h.id, Key: h.key, Gen: h.gen, Socket: h.socket, HostStart: h.start}
	h.mu.Lock()
	sp := h.runSp
	h.mu.Unlock()
	if p, start := sp.processStart(); p != nil {
		rf.HarnessPid, rf.HarnessStart, rf.HarnessArgv = p.Pid(), start, p.Argv()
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
	h.mu.Lock()
	h.stopped = true
	lives := slices.Clone(h.lives)
	h.mu.Unlock()
	for _, l := range lives {
		h.closeSession(l)
		l.files.Remove()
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
	h.closeLog()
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
	h.mu.Lock()
	sp := h.runSp
	h.mu.Unlock()
	if p := sp.process(); p != nil {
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
	// 2. Every harness that runs: EOF, SIGTERM and SIGKILL within the
	// budget, all at once, so that the budget holds however many there
	// are. Once stopped is set no harness starts (startLive), and a
	// process a driver spawned after the lives were taken is killed by the
	// end of its live's context.
	h.mu.Lock()
	h.stopped = true
	lives := slices.Clone(h.lives)
	switched := h.switchDone
	h.mu.Unlock()
	exits := make(map[*live]error, len(lives))
	var emu sync.Mutex
	var wg sync.WaitGroup
	for _, l := range lives {
		p := l.sp.process()
		if p == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := proc.Stop(p, h.budget)
			emu.Lock()
			exits[l] = err
			emu.Unlock()
		}()
	}
	wg.Wait()
	for _, l := range lives {
		l.cancel()
	}
	// A switch in progress sees the stop at its next step and ends: its
	// harnesses are stopped already, so none of its steps waits long.
	if switched != nil {
		select {
		case <-switched:
		case <-time.After(2*eventsGrace + time.Second):
			h.logf("the switch of harness of %s did not end within %v", h.id, 2*eventsGrace+time.Second)
		}
	}
	h.mu.Lock()
	cur := h.curLive
	h.mu.Unlock()
	exit := exits[cur]
	for _, l := range lives {
		if l != cur {
			l.drain() // the owner reads only the events of cur
		}
	}
	for _, l := range lives {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.closeSession(l)
		}()
	}
	wg.Wait()
	// Their events end, within one grace for all of them.
	grace, cancel := context.WithTimeout(context.Background(), eventsGrace)
	for _, l := range lives {
		if l.session() == nil {
			continue // its driver never returned a session, so it has no events
		}
		select {
		case <-l.eventsDone:
		case <-grace.Done():
			h.logf("the events of the %s of %s did not end within %v", l.name, h.id, eventsGrace)
		}
	}
	cancel()
	for _, l := range lives {
		if err := l.files.Remove(); err != nil {
			h.logf("the session files of %s: %v", h.id, err)
		}
	}
	// 3. The last state, to every view, and the record.
	h.do(context.Background(), func() {
		h.closeRunning(h.cur) // before the end, so that every view gets it and the item log has it
		h.ended = true
		if o := h.turns.harnessEnded(); o != nil {
			h.noteLastTurn(o) // written with the status ended
		}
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
	h.awake.close()
	h.reg.close() // the server deletes the record as the connection ends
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
	h.closeLog() // before Done: a detach still waiting for its view gives up
	close(h.done)
}

// closeSession closes the session of l within bounds: it waits
// eventsGrace for Session.Close, which returns once the driver has read
// the harness's stdout and stderr to their end; then it closes the read
// ends of the pipes of the harness's process (none when the driver
// started none), which ends those reads, and waits eventsGrace again. A
// session still not closed is left to its goroutine: the host goes on
// stopping and releases the lock. A live whose driver returned no session
// has nothing to close.
func (h *Host) closeSession(l *live) {
	sess := l.session()
	if sess == nil {
		return
	}
	p := l.sp.process()
	closed := make(chan struct{})
	go func() {
		sess.Close()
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

// own is the owner goroutine: it folds the events of the live the
// conversation runs on in, runs what do hands it and the timers of the
// watch of recover.go, until the stop sequence closes quit.
func (h *Host) own() {
	defer close(h.ownerDone)
	defer h.watch.stopWatch()
	for {
		var events <-chan harness.Event
		if c := h.cur; !c.ended {
			events = c.events
		}
		var idle, stall, stopped <-chan time.Time
		if h.idleT != nil {
			idle = h.idleT.C
		}
		if h.watch.tick != nil {
			stall = h.watch.tick.C
		}
		if h.watch.stopT != nil {
			stopped = h.watch.stopT.C
		}
		select {
		case <-stall:
			h.stallTicked()
		case <-stopped:
			h.watch.stopT = nil
			h.markStuck()
		case <-idle:
			h.idleT = nil
			h.logf("%s had nothing to do for %v with nothing attached: ending", h.id, h.idleExit)
			h.Stop()
		case ev, ok := <-events:
			if !ok {
				h.liveEnded(h.cur)
				continue
			}
			h.fromLive(h.cur, ev)
		case fn := <-h.cmds:
			fn()
		case <-h.quit:
			return
		}
	}
}

// liveEnded is the end of the events of l, the live the conversation runs
// on. It is the end of the host, unless a switch is closing l, or the
// harness crashed or was ended by the host after an interrupt, and is
// started again (recover.go).
func (h *Host) liveEnded(l *live) {
	l.ended = true
	l.eventsEnded()
	switch {
	case l.retired.Load():
	case h.sw != nil && h.sw.restart:
		// The restart that made l the live has not ended yet: it looks at
		// l's end once it has (runRestart).
	case h.restartable(l):
		h.restart(l)
	default:
		h.Stop() // the harness ended by itself, or is being stopped
	}
}

// fromLive routes one event of l: to the hidden turn of a switch that
// asked l for a summary, or folded in. A snapshot of an item the
// conversation holds already is folded in even then: no item of the
// hidden turn is one, and the item is the conversation's own, shown to
// the views, such as the card of a background agent that ends while the
// summary is written (agents.go), which closeRunning would otherwise
// take for cut by the switch. An event of the end of l's harness is
// looked at first (exitEvent), and any event of the live the conversation
// runs on counts as heard by the stall watch (recover.go).
func (h *Host) fromLive(l *live, ev harness.Event) {
	if !h.exitEvent(l, &ev) {
		return
	}
	if l == h.cur {
		h.heard(ev)
	}
	if l.hidden != nil && ev.Item != nil {
		if _, ok := h.st.Find(ev.Item.ID); ok {
			h.apply(l, ev)
			return
		}
	}
	if l.hidden != nil {
		select {
		case l.hidden <- ev:
		default: // the summary reads the items' last snapshots; a lost event is no loss
		}
		return
	}
	h.apply(l, ev)
}

// apply folds one event of the harness of l in and passes it on.
//
// An item's final snapshot goes into the item log once: one the state
// holds already, final too, is not logged again (sameFinal). An item may
// come after its turn has ended, a background agent's (agents.go): it is
// folded in as any other, and changes neither the ledger's turn, which
// takes the final message from agent items alone, nor the status.
func (h *Host) apply(l *live, ev harness.Event) {
	var prev harness.Item
	var found bool
	if ev.Item != nil {
		prev, found = h.st.Find(ev.Item.ID)
		it := h.stampStarted(*ev.Item)
		ev.Item = &it
		if h.noteAgent(it) {
			h.keepAwake()
		}
	}
	if ev.Request != nil {
		r := h.tokened(*ev.Request)
		ev.Request = &r
	}
	h.st.Apply(ev)
	if o := h.turns.apply(l.seg, ev); o != nil {
		h.noteLastTurn(o) // written with the count of turns below
		h.noteTurnEnd(h.rec.LastTurn)
	}
	switch {
	case ev.Session != nil:
		h.noteSession(l, *ev.Session)
	case ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted:
		h.running[ev.Turn.ID] = true
		h.awaitTurn = false
		h.started++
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
		h.rec.Turns++
		h.writeRecord()
		h.notifyParent() // the record holds the turn's outcome now
	case ev.Item != nil && ev.Item.State != harness.ItemRunning:
		if !sameFinal(prev, found, *ev.Item) {
			h.logItem(l, *ev.Item)
		}
	case ev.Notice != nil && ev.Notice.Ref != "":
		// The driver dropped a message it held: its turn never starts.
		h.seen(ev.Notice.Ref)
		h.dequeue(ev.Notice.Ref)
	case ev.Usage != nil && ev.Usage.ContextMax > 0:
		if seg := &h.rec.Segments[l.seg]; seg.ContextMax != ev.Usage.ContextMax {
			seg.ContextMax = ev.Usage.ContextMax
			h.writeRecord()
		}
	}
	h.emit(conv.Event{Kind: conv.KindHarness, Harness: &ev})
	h.updateStatus()
}

// tokened returns r with the token of this very request (Request.Token):
// a new one, or the one it has when it is open already and the driver only
// says it again.
func (h *Host) tokened(r harness.Request) harness.Request {
	if i := slices.IndexFunc(h.st.Requests, func(x harness.Request) bool { return x.ID == r.ID && x.Serial == r.Serial }); i >= 0 && r.Serial != 0 {
		r.Token = h.st.Requests[i].Token
		return r
	}
	var b [16]byte
	rand.Read(b[:]) // never fails (crypto/rand)
	r.Token = hex.EncodeToString(b[:])
	return r
}

// noteSession writes what a Session event of l says into l's segment: the
// session's id and model, and the first model it reports as the one that
// took over (store.Segment.Took).
//
// No segment of a fork (store.SpawnFork) takes the session it was forked
// from (Record.ForkedSession), nor a segment that a rewind or a fork at a
// message began the session of its store.Segment.Fork: a driver reports
// the new session, and should one ever report the source instead, the
// segment keeps none rather than one whose resume would continue the
// source conversation.
func (h *Host) noteSession(l *live, info harness.SessionInfo) {
	seg := &h.rec.Segments[l.seg]
	if h.rec.Forked && h.rec.ForkedSession != "" && info.ID == h.rec.ForkedSession {
		h.logf("the fork %s reported the session %s it was forked from; not recorded", h.id, info.ID)
		info.ID = ""
	}
	if seg.Fork != nil && info.ID == seg.Fork.Session {
		h.logf("the segment %d of %s reported the session %s it was forked from; not recorded", l.seg, h.id, info.ID)
		info.ID = ""
	}
	if info.ID != "" && info.ID != seg.HarnessSession || info.Model != "" && (info.Model != seg.Model || seg.Took == "") {
		if info.ID != "" {
			seg.HarnessSession = info.ID
		}
		if info.Model != "" {
			seg.Model = info.Model
			if seg.Took == "" {
				seg.Took = info.Model
			}
		}
		h.writeRecord()
	}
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

// noteLastTurn makes the outcome o of the ledger the record's LastTurn;
// the caller writes the record.
func (h *Host) noteLastTurn(o *turnOut) {
	if lt := h.turns.record(o); lt != nil {
		h.rec.LastTurn = lt
	}
}

// sent is the owner's part of a Send that succeeded, but for the ledger's:
// the title, and the queue the views see. ref is the driver's.
func (h *Host) sent(ref harness.TurnRef, in harness.Input, wasIdle bool) {
	if h.rec.Title == "" {
		if t := titleOf(in.Text); t != "" {
			h.rec.Title, h.st.Title = t, t
			h.emit(conv.Event{Kind: conv.KindTitle, Title: t})
			h.writeRecord()
			h.report()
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
		h.noteQueuedImages(ref, in)
		h.emitQueue()
	}
}

// setTitle renames the conversation (conv.Conversation.SetTitle): the
// record and the state take the title of text made as a first message's is
// (titleOf), without the control characters a view's composer would have
// kept out but the wire might carry, and the views, the record and the
// registration with the server hear of it as of the first title. Once
// set, a first message sent later gives no title of its own (sent). The
// name unchanged changes nothing.
func (h *Host) setTitle(ctx context.Context, text string) error {
	t := titleOf(strings.Map(func(r rune) rune {
		if r != '\n' && (r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0)) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "\uFFFD")))
	if t == "" {
		return conv.ErrNoTitle
	}
	return h.do(ctx, func() {
		if t == h.rec.Title {
			return
		}
		h.rec.Title, h.st.Title = t, t
		h.emit(conv.Event{Kind: conv.KindTitle, Title: t})
		h.writeRecord()
		h.report()
	})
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

// logItem appends a final item of l's segment to the item log.
func (h *Host) logItem(l *live, it harness.Item) {
	if h.items == nil || h.logFull {
		return
	}
	err := h.items.Append(store.Entry{Segment: l.seg, At: h.now(), Item: it})
	if errors.Is(err, store.ErrLogFull) {
		h.logFull = true
		h.logf("the item log of %s is full", h.id)
	} else if err != nil {
		h.logf("the item log of %s: %v", h.id, err)
	}
}

// stampStarted gives a running item the time it started (Item.Started):
// that of its snapshot before, or now when it is new or was not running.
// An item that has ended carries none. A view that attaches while the item
// runs, after a resume or from a parent's sidebar, counts its elapsed time
// from it.
func (h *Host) stampStarted(it harness.Item) harness.Item {
	if it.State != harness.ItemRunning {
		it.Started = time.Time{}
		return it
	}
	if prev, ok := h.st.Find(it.ID); ok && prev.State == harness.ItemRunning && !prev.Started.IsZero() {
		it.Started = prev.Started
	} else if it.Started.IsZero() {
		it.Started = h.now()
	}
	return it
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
// and the record. It runs after everything that may change the status,
// so it also wakes a switch that waits for the turn to end (idleWait).
func (h *Host) updateStatus() {
	defer h.checkIdle()
	defer h.watchStatus()
	h.noteQuestions()
	s := conv.Idle
	switch {
	case h.ended:
		s = conv.Ended
	case len(h.st.Requests) > 0:
		s = conv.Blocked
	case len(h.running) > 0 || h.awaitTurn || h.inflight > 0 || len(h.st.Queue) > 0:
		s = conv.Working
	}
	if h.idleWait != nil {
		// Whatever changed, a switch waiting for the end of the turn looks
		// again.
		close(h.idleWait)
		h.idleWait = nil
	}
	// The request the record says the conversation waits for follows the
	// oldest open one, also while the status stays blocked, and a parent
	// to notify hears of each (notify.go).
	ask := asking(s, h.st.Requests)
	asked := !sameAsking(ask, h.rec.Asking)
	if asked {
		h.rec.Asking = ask
	}
	if s == h.st.Status {
		if asked {
			h.writeRecord()
			h.notifyParent()
		}
		return
	}
	h.st.Status = s
	h.since = h.now()
	h.keepAwake()
	h.report()
	h.emit(conv.Event{Kind: conv.KindStatus, Status: s})
	h.rec.StatusLast = string(s)
	h.writeRecord()
	if asked {
		h.notifyParent()
	}
}

// report hands the registration with the server (register.go) the
// conversation as it stands: its title, directory, harness and status. It
// runs on the owner goroutine, after any of them changes, and never
// blocks. An ended conversation reports nothing: the stop sequence closes
// the registration, which removes the record. A title longer than the
// server takes is cut at a rune, to at most proto.MaxAIHostTitle bytes.
func (h *Host) report() {
	if h.reg == nil {
		return
	}
	switch h.st.Status {
	case conv.Idle, conv.Working, conv.Blocked:
	default:
		return
	}
	h.reg.set(proto.AIHostReport{
		ID:      h.id,
		Title:   cutBytes(h.st.Title, proto.MaxAIHostTitle),
		Cwd:     h.rec.Cwd,
		Harness: string(h.st.Harness),
		Status:  string(h.st.Status),
		Since:   h.since.UnixMilli(),
		Pid:     h.pid,
	})
}

// cutBytes is s cut to at most n bytes, at the start of a rune.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// keepAwake makes the keep-awake lock follow the work of the
// conversation: a working status, or work that runs while the status
// shows none: a hidden turn (a switch's summary, which may take
// SummaryWait) or a background agent past its turn (bgAgents, agents.go).
// Inside a pane the server holds the machine awake while the view
// reports the status working, and sees the conversation idle while only
// the rest runs: the host holds the lock for that rest alone. It runs on
// the owner goroutine, after any of them changes, and never blocks.
func (h *Host) keepAwake() {
	unseen := h.hidden || len(h.bgAgents) > 0
	h.awake.set(unseen || !h.o.InPane && h.st.Status == conv.Working)
}

// writeRecord writes the record, stamped now; a failure is logged, and the
// host goes on.
func (h *Host) writeRecord() {
	if err := h.saveRecord(); err != nil {
		h.logf("the record of %s: %v", h.id, err)
	}
}

// saveRecord writes the record, stamped now.
func (h *Host) saveRecord() error {
	h.rec.Updated = h.now()
	return h.dir.WriteRecord(&h.rec)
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

// process returns the process; nil for a nil spawner or before the
// driver started one.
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

// live is one harness session of the host: the driver's session, the
// spawner of its process, the files written for it and the end of the
// context its process runs under, which the stop sequence and a switch
// that drops it call. The first is started by Start, each next one by a
// switch, which retires the one before.
type live struct {
	name   harness.Name
	cred   string // the credential of its MCP server, "" when it has none
	sp     *spawner
	files  *store.SessionFiles
	cancel context.CancelFunc

	mu     sync.Mutex
	sess   harness.Session // set once the driver's Start has returned it
	events <-chan harness.Event

	// eventsDone is closed once the session's events have been read to
	// their end, by the owner or by drain.
	eventsDone chan struct{}
	doneOnce   sync.Once
	draining   atomic.Bool

	retired atomic.Bool // a switch is past its point of no return and closes it; its end is not the host's

	// Owned by the owner goroutine.
	seg      int                // the index of its segment in the record
	ended    bool               // its events have ended
	hidden   chan harness.Event // set by a switch that asks it for a summary: its events go there, not to the views
	killed   bool               // the host ended its harness after an interrupt (recover.go)
	crashed  bool               // its driver said its harness exited unexpectedly
	exitText string             // the driver's words for that exit
}

// session returns the driver's session, nil before Start returned one.
func (l *live) session() harness.Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sess
}

func (l *live) eventsEnded() { l.doneOnce.Do(func() { close(l.eventsDone) }) }

// drain reads the events of l to their end and drops them, once; for a
// live the owner does not read, so that its driver never blocks on events
// nobody reads.
func (l *live) drain() {
	if l.session() == nil || !l.draining.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for range l.events {
		}
		l.eventsEnded()
	}()
}

// startLive starts a harness session of name with o, through a fresh
// spawner whose process the run file names from then on, files of its own
// (o.Files) and the devtools MCP server with a new credential (o.MCP),
// which the endpoint takes once install has made l the live the
// conversation runs on. It refuses once the stop sequence has begun: the
// sequence has taken the lives it ends, and a harness started after it
// would be left running. Nobody reads the session's events before
// install; the driver buffers what its handshake emits.
func (h *Host) startLive(name harness.Name, o harness.Options) (*live, error) {
	files, err := h.dir.SessionFiles(h.id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(h.ctx)
	l := &live{name: name, files: files, cancel: cancel, eventsDone: make(chan struct{}), seg: -1}
	if o.MCP = h.mcpServers(newCredential()); len(o.MCP) > 0 {
		l.cred = o.MCP[0].Env[wire.EnvCred]
	}
	l.sp = &spawner{started: func() {
		if err := h.writeRunFile(); err != nil {
			h.logf("the run file of %s: %v", h.id, err)
		}
	}}
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		cancel()
		return nil, conv.ErrEnded
	}
	h.lives = append(h.lives, l)
	h.runSp = l.sp
	h.mu.Unlock()

	o.Files = files
	o.StrictMCP = h.strictMCP
	sess, err := h.driver(name, h.env).Start(ctx, l.sp, o)
	if err != nil {
		cancel() // kills a harness that started (proc)
		h.dropLive(l)
		return nil, err
	}
	l.mu.Lock()
	l.sess, l.events = sess, sess.Events()
	l.mu.Unlock()
	return l, nil
}

// dropLive forgets l, whose harness has ended or never started, and
// removes its files.
func (h *Host) dropLive(l *live) {
	h.mu.Lock()
	h.lives = slices.DeleteFunc(h.lives, func(x *live) bool { return x == l })
	h.mu.Unlock()
	if err := l.files.Remove(); err != nil {
		h.logf("the session files of %s: %v", h.id, err)
	}
}

// install makes l the live the conversation runs on and its segment the
// one at index seg of the record. It runs on the owner goroutine, or in
// Start before the owner runs.
func (h *Host) install(l *live, seg int) {
	l.seg = seg
	h.cur = l
	info := l.session().Info()
	h.st.Harness = l.name
	// The session's model, when its start reported one, is also the one
	// that took over in its segment.
	h.st.Apply(harness.Event{Session: &info})
	h.mu.Lock()
	h.harness, h.curLive = l.name, l
	h.mu.Unlock()
	h.noteSession(l, info)
	h.report() // the harness may have changed
	// The stall watch hears the new harness from now on.
	h.watch.heard = time.Now()
	h.watch.frames, _ = frameCount(l.session())
}
