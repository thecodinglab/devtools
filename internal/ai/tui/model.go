package tui

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The model of a view: the conversation's state as the events have it,
// the transcript's entries, the composer, the card of a waiting request,
// the toasts, and the painter and canvas of the frames. Everything here
// runs on bubbletea's goroutine; calls into the conversation (send and
// steer, answer, interrupt, set the model, compact) run as commands on
// goroutines of their own, so a host or a harness that is slow to answer
// never stalls the screen. bubbletea starts each command on a goroutine
// of its own, in no particular order, so every call waits for the one
// made before it (Model.call): they reach the conversation in the order of
// the keys that made them, so a steer never overtakes a message sent
// before it, and a ctrl+c that drops the queue comes after the message sent
// before it.
//
// A switch of harness is such a call too, and it may wait for a whole
// turn. While it runs, answers and interrupts take a lane beside it: they
// wait for the calls made before the switch and for each other, not for
// the switch, so the approval a turn asks for can be answered and the
// turn interrupted while the switch waits for its end (the host lets them
// reach the outgoing harness until it is being closed). A message sent
// meanwhile waits for the switch and goes to the new harness, unless a
// second ctrl+c drops the queue before the switch has returned: the view
// holds that message, the host does not, so the ctrl+c drops it in the
// view.

// escWindow is how long after a ctrl+c that interrupted a second one also
// drops the queued messages (section 8, Interrupt).
const escWindow = 2 * time.Second

// harnessesWait bounds the listing of the harnesses' models
// (Options.Harnesses); past it the picker shows them without models.
const harnessesWait = 30 * time.Second

// envDebug is the variable that shows the debug notices of a harness.
var envDebug = "DEVTOOLS_AI_DEBUG"

// action is what a key does.
type action uint8

const (
	actNone action = iota
	actSend
	actNewline
	actInterrupt
	actExpand
	actQuit
	actEOF
	actLeft
	actRight
	actUp
	actDown
	actHome
	actEnd
	actBackspace
	actDelete
	actKillToStart
	actKillWord
	actKillLine
	actPageUp
	actPageDown
	actTab
	actBackTab
	actSpace
	actChildren
	actTranscript
	actSearch
	actSelectUp
	actSelectDown
	actSteer
	actImage
	actKeys
	actArchive
	actAgents
	actUnqueue
	actDropQueued
)

// bindings are the keys of the view, by bubbletea's names. ctrl+j, and
// ctrl+h, ctrl+k and ctrl+l with it, move the focus between the panes of
// devtools and are never bound; ctrl+s sends the composer's text into the
// running turn (queue.go). ctrl+t gives the keys to the children sidebar
// and back (sidebar.go), ctrl+g to the running agents over the composer
// (agentstrip.go). alt+up puts the line cursor in the transcript,
// where shift+up and shift+down extend a selection (select.go), ctrl+r
// opens the search (search.go), ctrl+v attaches the clipboard's image
// to the message, or inserts its text (chips.go), alt+e pulls the message
// queued last back into the composer and alt+x drops it (queue.go), or, in
// the picker of /resume, deletes the highlighted conversation (pickpreview.go), and
// f1 opens the list of every key over whatever has the keys (keys.go).
// esc leaves insert mode for normal mode, whose keys are vim's (vim.go),
// or closes what is open, and never interrupts: ctrl+c does (ctrlC).
var bindings = map[string]action{
	"enter": actSend, "shift+enter": actNewline, "alt+enter": actNewline,
	"esc": actInterrupt, "ctrl+o": actExpand, "ctrl+c": actQuit, "ctrl+d": actEOF,
	"left": actLeft, "ctrl+b": actLeft, "right": actRight, "ctrl+f": actRight,
	"up": actUp, "ctrl+p": actUp, "down": actDown, "ctrl+n": actDown,
	"home": actHome, "ctrl+a": actHome, "end": actEnd, "ctrl+e": actEnd,
	"backspace": actBackspace, "delete": actDelete, "ctrl+u": actKillToStart,
	"ctrl+w": actKillWord, "alt+backspace": actKillWord, "alt+d": actKillLine,
	"pgup": actPageUp, "pgdown": actPageDown, "tab": actTab, "shift+tab": actBackTab, "space": actSpace,
	"ctrl+t": actChildren, "alt+up": actTranscript, "ctrl+r": actSearch,
	"shift+up": actSelectUp, "shift+down": actSelectDown, "ctrl+s": actSteer,
	"ctrl+v": actImage, "f1": actKeys, "ctrl+x": actArchive, "ctrl+g": actAgents,
	"alt+e": actUnqueue, "alt+x": actDropQueued,
}

// op names a call into the conversation whose result comes back as a
// doneMsg.
type op uint8

const (
	opSend op = iota
	opAnswer
	opInterrupt
	opSwitch
	opModel
	opCompact
	opRewind
	opFork
	opTitle
	opItem
	opUnqueue
	opStopAgent
)

// doneMsg is the result of a call into the conversation.
type doneMsg struct {
	op      op
	err     error
	cancel  bool            // an interrupt that dropped the queue
	dropped bool            // a send held behind a switch that a second ctrl+c dropped; never shown
	to      harness.Name    // the harness of a switch
	ref     harness.TurnRef // the ref a send returned, or of the message an unqueue takes back
	steer   uint64          // a send with delivery Steer: the number of its steeredMsg; 0 for any other
	send    uint64          // a send: its number among the view's sends (Model.sends); an unqueue: that of the echo taken back
	guess   uint64          // a /title or a /model: the number of its guess
	back    *draftSnap      // a send of the composer's draft: the draft, which a failure puts back (putBack)
	text    string          // a fork: the text of the message it cut before; a stop: the agent's title
	fork    string          // a fork: the id of the new conversation
	id      string          // a read of an item whole: the item's id; an answer: its request's; a stop: the agent's item's; a rewind: the message's
	item    *harness.Item   // and the item read, nil when it failed
	in      *harness.Input  // an unqueue: the message taken back, nil when it failed
	edit    bool            // an unqueue that puts the message into the composer, not one that drops it
}

// heldSends are the sends made while a switch is on its way, which wait
// for it in Model.call. A second ctrl+c drops them: those that have not
// started then are never made, and its interrupt waits for those that have
// before it drops the host's queue, so no message of the batch reaches
// the incoming harness after the notice that the queue was dropped. Once
// dropped, no send of the batch starts, so the WaitGroup gains no count
// after its Wait has begun.
type heldSends struct {
	mu      sync.Mutex
	dropped bool
	started sync.WaitGroup
}

// start reports whether a held send may be made, counting it as started
// when it may; the caller then calls started.Done when it has returned.
func (h *heldSends) start() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dropped {
		return false
	}
	h.started.Add(1)
	return true
}

// drop keeps every held send that has not started from starting.
func (h *heldSends) drop() {
	h.mu.Lock()
	h.dropped = true
	h.mu.Unlock()
}

// infosMsg is the result of Options.Harnesses: the harnesses' models, and
// why some or all of them could not be listed.
type infosMsg struct {
	infos map[harness.Name]harness.Info
	err   error
}

// The states of the listing of the harnesses' models.
const (
	infosNone    = iota // not listed, or the last listing failed
	infosListing        // the listing runs
	infosListed         // the listing succeeded; it is not made again
)

// Model is the bubbletea model of a view of one conversation.
type Model struct {
	o      Options
	conv   conv.Conversation
	sub    *conv.Sub
	ctx    context.Context
	cancel context.CancelFunc
	pace   *pacer
	now    func() time.Time
	term   *terminal

	st     conv.State
	look   ui.ThemeOptions
	theme  ui.Theme
	styles *styles
	gen    uint64
	p      *widget.Painter
	canvas *screen.Canvas
	w, h   int
	scroll *widget.Scroll
	tr     *transcript
	comp   composer
	card   *card
	toasts []toast
	debug  bool

	// harnessGone is set once the harness exited, until a turn starts or
	// a card comes: the requests it leaves are gone, not answered
	// (syncCard). putAway is the request whose gone card was put away
	// (putAwayCard), shown no more.
	harnessGone bool
	putAway     string

	escAt    time.Time     // when a ctrl+c interrupted; zero once a second one came or the window passed
	stopAt   time.Time     // when a ctrl+c last interrupted, for quitGuard
	vim      vimState      // the mode of the composer and its commands (vim.go)
	lastCall chan struct{} // closed when the call into the conversation made last has returned
	// The lane beside a switch: beforeSwitch is closed when the call made
	// before the running switch has returned, lastSide when the answer or
	// interrupt made last beside a switch has.
	beforeSwitch, lastSide chan struct{}
	switching              bool       // a switch of harness is on its way
	held                   *heldSends // the sends made since the switch began; nil when none or no switch
	// A switch's progress, of this view's or another's: the toast that it
	// began or summarizes (switchToast), which the next step replaces, and
	// whether it waits for the summary of the outgoing harness
	// (summarizing), which the status bar says until the segment comes or
	// the summary failed.
	switchToast string
	summarizing bool

	picker     *harnessPicker // the harness picker, nil when closed
	models     *modelPicker   // the model picker of /model, nil when closed
	modelWaits []modelWait    // the /model commands that wait for the listing of the models, in order
	ask        *switchAsk     // the dialog of a switch while a turn runs, nil when closed
	resume     *convPicker    // the conversation picker of /resume, nil when closed
	searches   *searchGroup   // the searches of every /resume, which Close waits for
	picked     *index.Result  // the conversation /resume chose, which ends the view
	forkedTo   *Forked        // the conversation a fork made, which ends the view (rewind.go)
	stopArm    struct {       // the agent a first x armed a stop of (agentstop.go), and when
		id string
		at time.Time
	}
	rewindArm struct { // the message a first r armed a rewind to before, and when
		id string
		at time.Time
	}
	infos      map[harness.Name]harness.Info
	infosState int
	help       *keysView // the list of every key (keys.go), nil when closed
	typedAt    time.Time // when a key or a paste last changed or sent the composer's text: the guard of a card (card.guard)
	pending    int       // sends on their way
	sends      uint64    // the number of the last send made
	// outgoing is the draft a send of the composer emptied, which the
	// next send made (sendText) takes along, so that a failure puts it
	// back (putBack); nil for a send of no draft, the first message of
	// Options.Prompt.
	outgoing *draftSnap
	// unsent are the sends of a draft on their way, by their number among
	// the view's sends, until they return (done) or a second ctrl+c drops
	// them; those that have not started as the view closes stay in the
	// draft written then (flushDraft).
	unsent     map[uint64]*unsentSend
	hist       history       // the walk through the messages sent (history.go)
	draft      draftState    // the writing of the draft to its file (draft.go)
	draftDelay time.Duration // how long after its last change the draft is written

	// The steered messages the view lists (queue.go): the list, the
	// number of the last steer, the turn events seen, and the refs of the
	// last of them.
	steered   []steeredMsg
	steerSeq  uint64
	turnEpoch uint64
	turnLog   []turnSeen
	// unqueuing holds the refs of the queued messages a call is taking
	// back (queue.go, unqueue) or dropping (hideQueue): they are not
	// listed, and a second press takes the one before.
	unqueuing map[harness.TurnRef]bool

	// What the view shows ahead of the host (optimistic.go): the messages
	// on their way, and the turn started last, whose ref tells their
	// items; the cards answered whose request the state still holds, and
	// those put aside for another while theirs waits (syncCard), by
	// request; that an interrupt is on its way or its turn has not ended;
	// the title, the model and the effort asked for; the rewind on its
	// way; and the agents asked to stop, by item (agentstop.go).
	echoes         []*echo
	begun          harness.Turn
	answered       map[string]*card
	aside          map[string]*card
	interrupting   bool
	interrupts     int       // interrupts on their way
	interruptIdle  time.Time // since when nothing runs though interruptOf has not ended, zero when not
	interruptOf    string    // the turn that ran when it was interrupted, "" for one about to start
	guess          guesses
	rewinding      rewindCut
	agentsStopping map[string]time.Time // by item, when the run asked to stop began

	// A /compact on its way or running (compactState): set when it is
	// asked for, with the turn that ran then and the refs of the messages
	// queued before it, whose turns do not end it, and the number of the
	// last send made before it.
	compacting    bool
	compactBefore string
	compactAhead  []harness.TurnRef
	compactSends  uint64
	compactItem   string // the compaction item that runs, "" none

	// The children sidebar (sidebar.go). bg is the group of the polls of
	// Options.Children and of the attaches, which Close waits for; conns
	// holds the conversations the attaches opened until they are closed.
	// A nested Model shares both with the top view.
	bg             *searchGroup
	conns          *connSet
	id             string   // the conversation's id, whose children the polls list
	kids           Children // Options.Children for id, once the first poll was asked for
	children       []Child
	childrenListed int  // the children the last poll listed, those cut to maxChildren too
	childrenFailed bool // the last poll failed, and said so
	childrenSeen   bool // a poll has listed the children: the next one tells of those that start to wait (childWaitToasts)
	side           sidebar
	strip          agentStrip         // the running agents over the composer (agentstrip.go)
	child          *childView         // the child shown in place, nil for the parent
	childGen       uint64             // the generation of the last child shown
	attachSeq      uint64             // the number of the last attach
	attachCancel   context.CancelFunc // cancels the attach pending; nil when none is
	// nested marks the Model of a child shown in place of its parent's
	// conversation: it draws a header naming parent, the title of the
	// parent's conversation, and a quit goes back to the parent.
	nested bool
	parent string

	// stripSecs are the seconds the running agents over the composer had
	// run at the last frame (agentstrip.go), which the tick compares.
	stripSecs int64
	// seenRows is the reach of the transcript (transcript.reach) at the
	// last frame that followed its bottom: the rows past it came while the
	// reader was scrolled up, and the pill over the composer counts them,
	// also when as many went from the front.
	seenRows int
	// How the conversation ended, for its last row (progress.go): its
	// harness exited unexpectedly (crashed), with the text of the driver's
	// notice and of its toast, and the error of the turn the exit cut;
	// or the events ended without the status ended (lost).
	crashed                        bool
	crashText, crashToast, exitErr string
	lost                           bool
	// A harness that goes wrong while the conversation runs (recover.go):
	// the texts of the messages the exit of a harness cut short, which go
	// back into the composer when the host has started it again (cutBack);
	// the queue as it was before the last change, which still holds the
	// messages the exit dropped (prevQueue); and the toasts of a stall and
	// of an interrupt that did not stop the turn, which go when what they
	// say no longer holds.
	cutBack                []string
	exits                  exitCuts
	prevQueue              []conv.Queued
	stallToast, stuckToast string

	// limitAt is the reset of the usage limit the timer of checkLimit is
	// set for (limit.go), the zero time while none is.
	limitAt time.Time

	// The views of agents (agentview.go): ro is set in the nested Model of
	// an agent's view, which is read-only; crumbs are the titles of the
	// views above a nested one, the top's first, and waiting says that one
	// of them waits for an answer, both handed down at every frame; agents
	// are the subagent items of the conversation as the sidebar lists them.
	ro      *agentView
	crumbs  []string
	waiting bool
	agents  []harness.Item

	// The selection of the transcript (select.go): the press held in it,
	// and the line cursor of the keyboard; the search (search.go), nil
	// while its bar is closed, and the generation of its last query,
	// which grows across the bar's closing and opening, as the counts
	// the entries keep do not go with the bar.
	drag      dragState
	lines     lineMode
	find      *search
	searchGen uint64

	// The menus of the composer: the palette of / (palette.go), nil
	// while closed, and the completion of an @ mention (complete.go),
	// whose call waits completeDelay after the last change of its
	// prefix. menuAt is the anchor the last tree gave the open menu.
	pal           *palette
	compl         completion
	completeDelay time.Duration
	menuAt        [2]int

	// imgs holds the images of the transcript (image.go), shared with
	// the children shown in place; noColor: the terminal's colour profile
	// has no colour, so images are drawn as their chips.
	imgs    *imageStore
	noColor bool

	dirty    bool
	cached   string
	cursor   *tea.Cursor
	renders  int // frames painted, for the tests
	ticking  bool
	mode2027 bool

	ended, gone, quitting bool
}

// New returns the model of a view of o.Conv in theme t, built from look.
// It subscribes before it takes the snapshot, so no event falls between
// the two; the events the snapshot holds already are skipped.
func New(o Options, look ui.ThemeOptions, t ui.Theme) *Model {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	ctx := o.Context
	if ctx == nil {
		ctx = context.Background()
	}
	m := &Model{o: o, conv: o.Conv, now: now, look: look, theme: t, scroll: widget.NewScroll(), comp: composer{multi: true, want: -1}, completeDelay: completeDebounce, draftDelay: draftDebounce}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.searches = &searchGroup{}
	m.bg = &searchGroup{}
	m.conns = &connSet{}
	m.pace = newPacer(now)
	m.styles = newStyles(t, 0)
	m.p = widget.NewPainter(t)
	m.imgs = o.imgs
	if m.imgs == nil {
		m.imgs = newImageStore()
		m.imgs.startKitty(o)
	}
	m.tr = newTranscript(m.styles, now, m.imgs)
	for _, kv := range o.Env {
		if v, ok := strings.CutPrefix(kv, envDebug+"="); ok && v != "" {
			m.debug = true
		}
	}
	if m.conv != nil {
		m.sub = m.conv.Subscribe()
		m.st = m.conv.Snapshot()
		_, m.tr.agents = m.conv.(conv.AgentReader)
	}
	m.tr.attach = o.Attach != nil
	m.id = m.st.ID
	m.ended = m.st.Status == conv.Ended
	m.tr.sync(&m.st)
	m.listAgents()
	// A compaction that runs already says so: its start is among the
	// events the snapshot holds, which the view skips.
	m.compactItem = runningCompaction(&m.st)
	m.syncCard()
	m.tellMCPFailed("")
	if o.Draft != "" {
		// A fork's draft takes precedence over the one written for the
		// conversation, and is written in its place (draft.go).
		m.comp.Replace(o.Draft)
	} else {
		m.loadDraft()
	}
	m.dirty = true
	return m
}

// Close ends the model's subscription and the calls in flight, and frees
// the Docs of streaming code blocks; it closes the child shown, and its
// connection. The top view then closes every connection an attach of any
// level opened, and waits up to attachWait for the polls of the children
// and the attaches to return (each is bounded by its own context, which
// Close has cancelled), then up to searchCleanupWait for the searches of
// /resume. A nested Model leaves those to the top view, whose group and
// set it shares, so that leaving a child never waits on the screen's
// goroutine.
func (m *Model) Close() {
	m.flushDraft()
	m.closeResume()
	m.cancel()
	m.cancelAttach()
	m.leaveChild()
	if m.sub != nil {
		m.sub.Close()
	}
	m.tr.close()
	if m.nested {
		return
	}
	m.conns.close()
	m.bg.wait(attachWait)
	m.searches.wait(searchCleanupWait)
}

// Init starts the batches of events, the watch of the terminal and the
// first message, and asks the terminal for its background colour and,
// outside a devtools pane, whether it draws kitty graphics (kitty.go).
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.waitEvents(), tea.RequestBackgroundColor, m.pollChildren(0), m.probeKitty(), m.checkLimit()}
	if m.term != nil {
		cmds = append(cmds, m.term.wait(m.ctx))
	}
	if t := strings.TrimSpace(m.o.Prompt); t != "" {
		cmds = append(cmds, m.sendText(m.o.Prompt, nil, harness.Queue))
	}
	return tea.Batch(cmds...)
}

// Update handles one message, then does what the images of the frame
// need (Model.images). Once the view quits, what the user types, pastes
// or clicks is dropped: the program may still run while the frees of its
// images go out (Model.quit), and nothing typed then may act.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.quitting {
		switch msg.(type) {
		case tea.KeyPressMsg, tea.PasteMsg, tea.MouseMsg:
			return m, nil
		}
	}
	cmd := m.update(msg)
	return m, tea.Batch(cmd, m.ensureTick(), m.images(), m.afterUpdate())
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.dirty = true
		m.syncSidebar()
		follow := m.followResume()
		if m.child != nil {
			return tea.Batch(follow, m.toChild(msg))
		}
		return follow
	case tea.ColorProfileMsg:
		m.look.Colors = profileColors(msg.Profile)
		m.noColor = noColor(msg.Profile)
		m.retheme()
		if m.child != nil {
			return m.toChild(msg)
		}
	case tea.BackgroundColorMsg:
		m.look.Known, m.look.Dark = true, msg.IsDark()
		m.retheme()
		if m.child != nil {
			return m.toChild(msg)
		}
	case tea.ModeReportMsg:
		if reports2027(msg) && !m.mode2027 {
			m.mode2027, m.p.Mode2027, m.styles.mode2027, m.dirty = true, true, true, true
		}
		if m.child != nil {
			return m.toChild(msg)
		}
	case childrenMsg:
		return m.listedChildren(msg)
	case attachedMsg:
		return m.attached(msg)
	case childMsg:
		return m.childMessage(msg)
	case eventsMsg:
		return m.events(msg)
	case tickMsg:
		m.ticking = false
		m.tick()
	case limitMsg:
		return m.checkLimit()
	case draftDueMsg:
		return m.draftDue(msg)
	case dragMsg:
		return m.dragTick()
	case searchMsg:
		return m.searchRun()
	case goneMsg:
		m.gone, m.quitting = true, true
		return tea.Quit
	case doneMsg:
		if msg.op == opFork {
			return m.forked(msg)
		}
		m.done(msg)
	case infosMsg:
		return m.listed(msg)
	case completedMsg:
		m.completed(msg)
	case clipboardMsg:
		return m.pasted(msg)
	case imageLoadedMsg:
		m.imageLoaded(msg)
	case kittyTickMsg:
		return m.kittyTick(msg)
	case kittyEncodedMsg:
		m.imgs.encoded(msg)
	case tea.RawMsg:
		if _, ok := msg.Msg.(kittyOutput); ok {
			return m.imgs.written()
		}
	case uv.KittyGraphicsEvent:
		m.kittyAnswer(msg)
	case tea.TerminalVersionMsg:
		m.terminalVersion(msg.Name)
	case uv.PrimaryDeviceAttributesEvent:
		return m.deviceAttributes()
	case uv.DarkColorSchemeEvent, uv.LightColorSchemeEvent:
		return m.paneReported()
	case kittyReprobeMsg:
		return m.kittyReprobeTick()
	case tea.ResumeMsg:
		m.resumed()
	case pickDueMsg:
		if m.resume != nil && msg.p == m.resume {
			return m.resume.due(msg)
		}
	case pickResultsMsg:
		if m.resume != nil && msg.p == m.resume && m.resume.results(msg) {
			m.dirty = true
			return m.followResume()
		}
	case pickPreviewMsg:
		if m.resume != nil && msg.p == m.resume && m.resume.previewDone(msg) {
			m.dirty = true
		}
	case pickRemovedMsg:
		if m.resume != nil && msg.p == m.resume {
			m.resume.removedDone(msg)
			m.dirty = true
			return m.followResume()
		}
	case pickArchivedMsg:
		if m.resume != nil && msg.p == m.resume {
			m.resume.archivedDone(msg)
			m.dirty = true
			return m.followResume()
		}
	case tea.KeyPressMsg:
		m.rewinding.moved = true
		return m.key(msg)
	case tea.PasteMsg:
		switch {
		case m.child != nil:
			return m.toChild(msg)
		case m.help != nil:
			// The list of every key lies over everything, /resume too, and
			// takes a paste as it takes every key: nothing under it is
			// edited.
			return nil
		case m.resume != nil:
			m.resume.query.Insert(msg.Content)
			m.dirty = true
			return m.resume.changed()
		case m.picker != nil || m.models != nil || m.ask != nil || m.side.overlay:
			// The pickers, the dialog and the overlay of the agents of a
			// narrow screen are modal: a paste reaches neither the
			// composer nor a question under them.
			return nil
		case m.find != nil:
			// The search bar has the keys: a paste is typed into its
			// query, never into the draft or a question's answer.
			m.find.field.Insert(msg.Content)
			m.dirty = true
			return m.searchQuery()
		case m.card != nil && m.card.isQuestion() && m.card.hasField():
			m.card.sel = m.card.fieldIndex()
			m.card.other.Insert(msg.Content)
		case m.lines.on || m.side.focused:
			// The transcript or the sidebar has the keys: a paste edits
			// nothing, as typing there does not.
			return nil
		case !m.ended && m.ro == nil:
			// A paste of nothing but the paths of image files attaches
			// them (chips.go); any other paste is text.
			m.edited()
			return m.pasteEdit(func() tea.Cmd {
				if paths, ok := pastedImages(msg.Content); ok {
					return m.addChips(paths)
				}
				m.comp.Insert(msg.Content)
				m.dirty = true
				return m.composerChanged()
			})
		}
		m.dirty = true
	case tea.MouseMsg:
		if m.child != nil {
			return m.toChild(msg)
		}
		if _, motion := msg.(tea.MouseMotionMsg); !motion {
			m.rewinding.moved = true
		}
		return m.mouse(msg)
	}
	return nil
}

// View returns the frame; it paints only when something changed since the
// last one.
//
// While a child is shown in place, the frame is the child's, under the
// header that names the parent; the window title and the status reported
// to the pane stay the parent's.
func (m *Model) View() tea.View {
	cached, cursor := m.frame()
	v := tea.NewView(cached)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = m.title()
	v.ProgramStatus = m.programStatus()
	v.Cursor = cursor
	return v
}

// frame paints what changed and returns the frame and its cursor: the
// parent's, or that of the child shown in place, which is in turn its
// own or its child's.
func (m *Model) frame() (string, *tea.Cursor) {
	if cv := m.child; cv != nil {
		if t := m.titleShown(); cv.m.parent != t {
			cv.m.parent, cv.m.dirty = t, true
		}
		m.handDown(cv.m, cv.id)
		return cv.m.frame()
	}
	m.roCursor()
	if m.dirty {
		m.render()
	}
	return m.cached, m.cursor
}

// title is the window title (OSC 2): the conversation's title, without
// its control characters.
func (m *Model) title() string {
	t := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, m.titleShown())
	if strings.TrimSpace(t) == "" {
		return ui.AI("title")
	}
	return t
}

// programStatus is the OSC 7501 report of the conversation's status:
// working, blocked on a question, or idle; idle again once the view quits,
// so a pane does not keep a status nobody updates.
func (m *Model) programStatus() *tea.ProgramStatus {
	s := &tea.ProgramStatus{State: tea.ProgramStateIdle}
	if m.quitting {
		return s
	}
	switch m.st.Status {
	case conv.Working:
		s.State = tea.ProgramStateWorking
	case conv.Blocked:
		s.State, s.Kind = tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion
	}
	return s
}

// retheme builds the theme anew; a theme that changed gets a new painter
// and new styles, and every entry is built again.
func (m *Model) retheme() {
	t, err := ui.NewTheme(m.look)
	if err != nil || t == m.theme {
		return
	}
	m.theme = t
	m.gen++
	m.styles = newStyles(t, m.gen)
	m.styles.mode2027 = m.mode2027
	m.p = widget.NewPainter(t)
	m.p.Mode2027 = m.mode2027
	m.tr.restyle(m.styles)
	m.dirty = true
}

// events applies one batch of events and asks for the next.
func (m *Model) events(msg eventsMsg) tea.Cmd {
	resync, segments, session := false, false, false
	touched := map[string]bool{}
	// The requests before the batch: one of an agent that came with it is a
	// toast wherever the user is (agentWaitToasts).
	asked := slices.Clone(m.st.Requests)
	for _, ev := range msg.events {
		if ev.Kind == conv.KindResync {
			resync = true
			continue
		}
		if ev.Seq != 0 && ev.Seq <= m.st.Seq {
			continue
		}
		if ev.Seq != 0 {
			m.st.Seq = ev.Seq
		}
		switch ev.Kind {
		case conv.KindHarness:
			if ev.Harness != nil {
				before := lastModel(&m.st)
				prev := m.st.Session
				if it := ev.Harness.Item; it != nil {
					if _, had := m.st.Find(it.ID); !had {
						m.itemArrived(*it, ev.Truncated)
					}
				}
				m.st.Apply(*ev.Harness)
				if ev.Harness.Session != nil {
					m.modelNote(prev, m.st.Session)
				}
				m.st.NoteCut(ev)
				m.harnessEvent(*ev.Harness, touched)
				session = session || ev.Harness.Session != nil
				// A session that reports its model names it in the
				// divider of its segment.
				segments = segments || lastModel(&m.st) != before
			}
		case conv.KindStatus:
			m.st.Status = ev.Status
			switch ev.Status {
			case conv.Idle:
				m.idleSteers()
			}
		case conv.KindTitle:
			m.st.Title = ev.Title
		case conv.KindQueue:
			m.prevQueue = m.st.Queue
			m.st.Queue = slices.Clone(ev.Queue)
			m.queueArrived(m.prevQueue, m.st.Queue)
			m.compactQueued()
		case conv.KindRewind:
			// Items leave the transcript: the view takes the snapshot
			// again, as after a resync, which holds the cut.
			if ev.Rewind != nil {
				m.st.Rewind(ev.Rewind.Item)
			}
			resync = true
		case conv.KindSegment:
			if ev.Segment != nil {
				m.segment(*ev.Segment)
				segments = true
			}
		}
	}
	if resync && m.conv != nil {
		before, was := m.st.MCPFailed, m.st
		m.st = m.conv.Snapshot()
		m.snapshotArrived(&was)
		m.tr.sync(&m.st)
		m.cutHeld()
		m.tellMCPFailed(before)
		m.compactItem = runningCompaction(&m.st)
		m.compactQueued()
	} else if segments || m.st.Omitted != m.tr.omitted || len(m.st.Items) != len(m.tr.items) || m.st.Turn != m.tr.turn {
		// A turn that began or ended moves the end of its rail (linkRail).
		m.tr.sync(&m.st)
	} else {
		m.tr.items, m.tr.cut = m.st.Items, m.st.Cut
		regroup := false
		for id := range touched {
			if it, ok := m.st.Find(id); ok {
				if e := m.tr.entries[id]; e == nil || !foldSame(e.item, it) {
					regroup = true
				}
				m.tr.put(it)
			}
		}
		if regroup {
			// An item that changed in place what its turn's fold says
			// of it (a command that finished), or whether it is a step.
			m.tr.layoutRows()
		}
		// an item that changed its turn in place moves the rail
		m.tr.linkRail()
	}
	m.settle()
	m.keepLines()
	m.listAgents()
	if m.models != nil && (resync || session) {
		// The marks of the model and the effort in use follow the session.
		m.models.fill(&m.st, m.infos, m.infosState == infosListing)
	}
	m.syncCard()
	m.dirty = true
	if msg.ended {
		// The host says that the conversation ends (its status ended)
		// before it ends the events; events that end without it lost
		// their way: a connection that broke. A conversation that knows
		// whether its connection broke (Lost) says so whatever its status.
		m.endRow(connLost(m.conv, m.st.Status))
		m.ended = true
		m.st.Status = conv.Ended
		// A request of an ended conversation can no longer be answered:
		// its card stays grayed, saying so, and takes no answer.
		m.syncCard()
		m.picker, m.ask, m.models = nil, nil, nil
		m.dropModels()
		m.steered, m.compactItem = nil, ""
		m.echoes, m.interrupting = nil, false
		m.syncEchoes()
		m.endCut()
		m.endCompact()
		m.closeMenus()
		m.closeResume()
		if m.nested {
			// A child that ends stays shown, saying so, until esc.
			return m.searchKick()
		}
		if m.o.quitAtEnd {
			return m.quit()
		}
		// The view stays, saying so, until ctrl+c or ctrl+d.
		return m.searchKick()
	}
	return tea.Batch(m.waitEvents(), m.searchKick(), m.checkLimit(), m.agentWaitToasts(asked))
}

// modelNote adds a quiet note under the last item when the session that
// runs reports another model or effort than it did, as a /model or a
// harness's own command sets them in the middle of a segment, which no
// switch's divider marks: "gpt-6-sol, high effort from here on". It is
// the same session when its id and harness are those reported before; a
// session's first report, after a switch or a restart (whose id the view
// does not know yet, segment), and an effort reported where none was, are
// no change. The note is this view's: a view that opens later, or takes a
// snapshot, has none of it.
func (m *Model) modelNote(prev, now harness.SessionInfo) {
	if prev.ID == "" || prev.ID != now.ID || prev.Harness != now.Harness || now.Model == "" {
		return
	}
	model := prev.Model != "" && prev.Model != now.Model
	effort := prev.Effort != "" && now.Effort != "" && prev.Effort != now.Effort
	if !model && !effort {
		return
	}
	m.tr.addQuiet(failAnchor(&m.st, ""), ui.AI("model-set", now.Model, now.Effort))
	m.dirty = true
}

// lastModel is the model of the last segment of s, "" without one.
func lastModel(s *conv.State) string {
	if n := len(s.Segments); n > 0 {
		return s.Segments[n-1].Model
	}
	return ""
}

// segment folds in the start of a harness session: the conversation runs
// on seg's harness from here on. The session the state holds is the
// outgoing one's, so until the new harness reports its own the status bar
// shows seg's harness and model, and no effort.
func (m *Model) segment(seg conv.Segment) {
	if seg.Restarted {
		// The host started the harness again: its exit's toast goes, and
		// the notice of the restart says what happened (restarted).
		m.dropToast(m.crashToast)
	}
	m.dropToast(m.stallToast)
	m.stallToast = ""
	// The switch is done: what said it runs goes, and its divider says
	// what it carried.
	m.dropToast(m.switchToast)
	m.switchToast, m.summarizing = "", false
	m.st.AddSegment(seg)
	m.st.Session = harness.SessionInfo{Harness: seg.Harness, Model: seg.Model, Cwd: m.st.Session.Cwd}
	if m.picker != nil {
		m.picker.fill(&m.st, m.infos, m.infosState == infosListing)
	}
	if m.models != nil {
		m.models.fill(&m.st, m.infos, m.infosState == infosListing)
	}
	// The messages steered into the outgoing harness and its compaction
	// went with it, and so did an exit of it.
	m.steered, m.compactItem, m.interrupting = nil, "", false
	m.forgetCards()
	m.endCompact()
	m.forgetExit()
}

// harnessEvent does what an event of the harness means beyond the state:
// it marks the items it changed, follows the turns for the steered
// messages and a compaction, and turns notices and the end of a turn that
// went wrong into toasts: a retry of the harness into the retry toast,
// which replaces the one before, a notice of level error into an error,
// which stays until clicked.
func (m *Model) harnessEvent(ev harness.Event, touched map[string]bool) {
	h := string(m.st.Harness)
	switch {
	case ev.Item != nil:
		touched[ev.Item.ID] = true
		if ev.Item.Type == harness.ItemCompaction {
			m.compaction(*ev.Item)
		}
		if ev.Item.State != harness.ItemRunning {
			// The same agent may run again later (Claude Code resumes one).
			delete(m.agentsStopping, ev.Item.ID)
		}
	case ev.Resolved != nil:
		delete(m.answered, ev.Resolved.ID)
		delete(m.aside, ev.Resolved.ID)
		if m.card != nil && m.card.req.ID == ev.Resolved.ID {
			m.card.over = true
		}
	case ev.Delta != nil:
		touched[ev.Delta.Item] = true
	case ev.Turn != nil:
		m.noteTurn(ev.Turn)
		if ev.Turn.Phase == harness.TurnStarted {
			m.begun = *ev.Turn
			// The conversation goes on: an exit noted before it was
			// not its end, and the requests that leave now are no
			// exited harness's (syncCard).
			m.forgetExit()
			m.harnessGone = false
			m.tr.turnBegan(ev.Turn.ID)
		}
		if ev.Turn.Phase != harness.TurnEnded {
			return
		}
		m.tr.turnTook(ev.Turn.ID, ev.Turn.Duration)
		m.compactTurnEnded(ev.Turn)
		m.turnEnded(ev.Turn)
		m.dropEchoes(func(e *echo) bool {
			return e.ref != "" && (e.ref == ev.Turn.Ref || slices.Contains(ev.Turn.Covers, e.ref))
		})
	case ev.Notice != nil:
		n := ev.Notice
		if n.Ref != "" {
			// The driver dropped the message, or its harness refused
			// it: no turn comes of it, whatever the code, as the host
			// takes it.
			m.noteGone(n.Ref)
			m.dropEchoes(func(e *echo) bool { return e.ref == n.Ref })
		}
		if n.Code == harness.NoticeStallCleared {
			m.dropToast(m.stallToast)
			m.stallToast = ""
			return
		}
		if n.Level == harness.NoticeDebug && !m.debug {
			return
		}
		kind := toastNotice
		if n.Level == harness.NoticeError {
			kind = toastError
		}
		switch n.Code {
		case harness.NoticeRetry:
			m.toast(retryText(h, n.Attempt, n.MaxRetries, n.Text), toastRetry)
		case harness.NoticeProvisional:
			m.toast(ui.AI("provisional", h), kind)
		case harness.NoticeLineTooLong, harness.NoticeBadFrame, harness.NoticeInvalidEvent:
			m.toast(ui.AI("unreadable", h), kind)
		case harness.NoticeMCPFailed:
			m.toast(ui.AI("mcp-failed", h, n.Text), kind)
		case harness.NoticeCommandDropped:
			m.toast(ui.AI("command-dropped", n.Text), kind)
		case harness.NoticeStalled, harness.NoticeRetryStalled:
			m.dropToast(m.stallToast)
			m.stallToast = stallText(n, h)
			m.toast(m.stallToast, toastRetry)
		case harness.NoticeStuck:
			m.dropToast(m.stuckToast)
			m.interrupting = false
			m.stuckToast = ui.AI("interrupt-stuck", h)
			m.toast(m.stuckToast, toastError)
		case harness.NoticeResumed, harness.NoticeRestarted:
			m.harnessGone = true
			m.restarted(n)
		case harness.NoticeSummarizing:
			// The switch waits for the outgoing harness's summary, up to
			// a minute and a half: the toast and the status bar say so.
			m.dropToast(m.switchToast)
			m.switchToast, m.summarizing = ui.AI("summarizing", n.Text), true
			m.toast(m.switchToast, toastNotice)
		case harness.NoticeSummaryFailed:
			m.dropToast(m.switchToast)
			m.switchToast, m.summarizing = "", false
			m.toast(ui.AI("summary-failed", n.Text), toastError)
		default:
			text := ui.AI("harness-notice", h, n.Text)
			if n.Code == noticeExited && n.Level == harness.NoticeError {
				m.harnessGone = true
				m.exitedNotice(n, text)
			}
			m.toast(text, kind)
		}
	}
}

// tellMCPFailed tells the failure of the devtools tools that a snapshot
// holds, unless it is before, the failure the view held already: the
// notice itself may have come before the view subscribed, or among the
// events a resync dropped. A notice the view reads as an event is told by
// harnessEvent.
func (m *Model) tellMCPFailed(before string) {
	if f := m.st.MCPFailed; f != "" && f != before {
		m.toast(ui.AI("mcp-failed", string(m.st.Harness), f), toastNotice)
	}
}

// syncCard shows the card of the oldest waiting request, keeping the
// state of a card whose request still waits; an ended conversation has
// none, whatever requests its last state still holds. The card counts the
// requests that wait behind it (card.waiting), which come one at a time
// as the ones before them are answered.
//
// A card whose request leaves unanswered by this view goes, as one
// another view answered does, unless the request can no longer be
// answered at all: the conversation ended, or the harness that asked
// exited since the last turn started (harnessGone), which took its
// requests with it. That card stays, gone (card.gone), grayed and saying
// why, until it is put away (putAwayCard) or a request that waits takes
// its place. The request of a card put away is shown no more.
//
// A card answered goes at once, while its answer is on its way, and comes
// back as it was should the answer fail (answerFailed); the card that was
// shown in its place meanwhile is put aside with what was chosen in it.
func (m *Model) syncCard() {
	open := func(id string) bool {
		return slices.ContainsFunc(m.st.Requests, func(r harness.Request) bool { return r.ID == id })
	}
	for _, cards := range []map[string]*card{m.answered, m.aside} {
		maps.DeleteFunc(cards, func(id string, _ *card) bool { return !m.ended && !open(id) })
	}
	if c := m.card; c != nil && c.over && c.gone == "" && !m.ended && open(c.req.ID) {
		m.card, m.dirty = nil, true
	}
	if c := m.card; c != nil && c.gone == "" &&
		(m.ended || !open(c.req.ID)) {
		switch {
		case m.ended:
			c.gone = ui.AI("card-gone-ended")
		case m.harnessGone:
			c.gone = ui.AI("card-gone-exited", string(c.harness))
		}
		if c.gone != "" {
			c.declining = false
			m.dirty = true
		}
	}
	reqs := m.openRequests()
	if m.ended {
		reqs = nil
	}
	if m.putAway != "" {
		reqs = slices.DeleteFunc(slices.Clone(reqs), func(r harness.Request) bool { return r.ID == m.putAway })
	}
	if len(reqs) == 0 {
		if m.card != nil && m.card.gone == "" {
			m.card, m.dirty = nil, true
		}
		return
	}
	r := reqs[0]
	waiting := len(reqs) - 1
	if m.card != nil && m.card.req.ID == r.ID {
		m.card.req = r
		if m.card.waiting != waiting {
			m.card.waiting, m.dirty = waiting, true
		}
		return
	}
	if c := m.card; c != nil && c.gone == "" && open(c.req.ID) {
		if m.aside == nil {
			m.aside = map[string]*card{}
		}
		m.aside[c.req.ID] = c
	}
	if c := m.aside[r.ID]; c != nil {
		m.card = c
		m.card.req = r
		delete(m.aside, r.ID)
	} else {
		m.card = newCard(r, m.st.Harness)
	}
	m.card.waiting = waiting
	m.harnessGone = false
	if it, ok := m.st.Find(r.Agent); ok && r.Agent != "" && it.Type == harness.ItemSubagent {
		m.card.agent = agentTitle(it)
	}
	m.card.guard(m.now(), m.typedAt)
	// The card takes the keys: a menu of the composer must not keep
	// them, nor open under it.
	m.closeMenus()
	m.dirty = true
}

// tick moves the animation on: the spinners and elapsed times of running
// cards, the toasts whose time is up, and the running agents over the
// composer, which repaint when a second of their times changed.
func (m *Model) tick() {
	if m.expireToasts(m.now()) {
		m.dirty = true
	}
	if m.expireGuesses(m.now()) {
		m.dirty = true
	}
	if m.tr.tick() || m.agentRuns() {
		m.dirty = true
	}
	if m.stripShown() && m.runningSecs() != m.stripSecs {
		m.dirty = true
	}
}

// done takes the result of a call into the conversation.
func (m *Model) done(msg doneMsg) {
	switch msg.op {
	case opSend:
		m.pending = max(m.pending-1, 0)
		delete(m.unsent, msg.send)
		m.echoSent(msg)
		m.compactSent(msg.send, msg.ref)
		if msg.steer != 0 {
			m.steerSent(msg.steer, msg.ref, msg.err)
		}
		if msg.err != nil && !msg.dropped {
			m.toast(ui.AI("not-sent", msg.err.Error()), toastError)
			if msg.back != nil {
				m.putBack(*msg.back)
			}
		}
	case opAnswer:
		if msg.err != nil {
			m.answerFailed(msg.id, msg.err)
		}
	case opInterrupt:
		m.interrupts = max(m.interrupts-1, 0)
		if msg.cancel {
			m.queueDropped(msg.err)
		}
		if msg.err != nil {
			m.interrupting = false
		}
		switch {
		case msg.err != nil:
			m.toast(ui.AI("not-interrupted", msg.err.Error()), toastError)
		case msg.cancel:
			m.toast(ui.AI("queue-dropped"), toastNotice)
		}
	case opSwitch:
		m.switching, m.held, m.summarizing = false, nil, false
		if msg.err != nil {
			m.dropToast(m.switchToast)
			m.toast(switchError(msg.err, msg.to), toastError)
		}
	case opModel:
		m.guessDone(msg.guess, msg.err)
		if msg.err != nil {
			m.toast(m.notOffered(msg.err, cmdModel, ui.AI("not-set", msg.err.Error())), toastError)
		}
	case opCompact:
		if msg.err != nil {
			m.endCompact()
			m.toast(m.notOffered(msg.err, cmdCompact, ui.AI("not-compacted", msg.err.Error())), toastError)
		}
	case opRewind:
		m.rewound(msg)
	case opTitle:
		m.titled(msg)
	case opItem:
		m.tr.setLoading(msg.id, false)
		if msg.err != nil {
			m.toast(ui.AI("not-loaded", msg.err.Error()), toastError)
		} else if msg.item != nil {
			m.wholeItem(*msg.item)
		}
	case opUnqueue:
		m.unqueued(msg)
	case opStopAgent:
		m.agentStopped(msg)
	}
	m.settle()
	m.dirty = true
}

// answerFailed brings back the card of the request id, whose answer
// failed. A request no longer open can never be answered: its card says
// so, grayed, rather than take another answer that fails the same way; it
// takes no other card's place, and a toast says it then, as it says every
// other failure.
func (m *Model) answerFailed(id string, err error) {
	c := m.answered[id]
	delete(m.answered, id)
	if c != nil && errors.Is(err, conv.ErrEnded) && m.card == nil {
		c.gone, c.declining = ui.AI("card-gone", err.Error()), false
		m.card = c
		return
	}
	if c != nil {
		if m.aside == nil {
			m.aside = map[string]*card{}
		}
		m.aside[id] = c
	}
	m.toast(ui.AI("not-answered", err.Error()), toastError)
	m.syncCard()
}

// toggleWhole shows the card of item id whole, or as before when it is
// shown whole (transcript.showWhole); a card that comes whole reads the
// rest of an item the connection cut (loadWhole).
func (m *Model) toggleWhole(id string) tea.Cmd {
	if !m.tr.showWhole(id) {
		return nil
	}
	m.dirty = true
	if e := m.tr.entries[id]; e != nil && e.whole {
		return m.loadWhole(id)
	}
	return nil
}

// moreWhole is a click on a line of the card of item id that says what the
// card leaves out (keyMore): the card is shown whole, and the rest of an
// item the connection cut is read.
func (m *Model) moreWhole(id string) tea.Cmd {
	if e := m.tr.entries[id]; e != nil && !(e.expanded && e.whole) {
		m.tr.showWhole(id)
		m.dirty = true
	}
	return m.loadWhole(id)
}

// loadWhole reads the whole item id from the conversation, when its card
// is held cut to fit the wire, no read of it is on its way, and it no
// longer runs: the deltas of a running item that come after the read
// would be folded into the whole item twice. The card says that it loads
// until the read returns (done, opItem).
func (m *Model) loadWhole(id string) tea.Cmd {
	e := m.tr.entries[id]
	if m.conv == nil || e == nil || !e.cut || e.loading || e.item.State == harness.ItemRunning {
		return nil
	}
	m.tr.setLoading(id, true)
	m.dirty = true
	c, ctx := m.conv, m.ctx
	return func() tea.Msg {
		it, err := c.Item(ctx, id)
		if err != nil {
			return doneMsg{op: opItem, id: id, err: err}
		}
		return doneMsg{op: opItem, id: id, item: &it}
	}
}

// wholeItem puts the whole item it, read by loadWhole, in place of the cut
// one the state holds, unless the item has gone or runs again meanwhile;
// a later event that cuts it marks it cut again (conv.State.NoteCut).
func (m *Model) wholeItem(it harness.Item) {
	cur, ok := m.st.Find(it.ID)
	if !ok || cur.State == harness.ItemRunning || it.State == harness.ItemRunning {
		return
	}
	m.st.Put(it)
	delete(m.st.Cut, it.ID)
	m.tr.items, m.tr.cut = m.st.Items, m.st.Cut
	if e := m.tr.entries[it.ID]; e == nil || !foldSame(e.item, it) {
		m.tr.put(it)
		m.tr.layoutRows()
		m.tr.linkRail()
		return
	}
	m.tr.put(it)
}

// switchError is the notice of a switch that failed; a harness that is
// not installed or is too old is told with what to do (HarnessProblem).
func switchError(err error, to harness.Name) string {
	if text := HarnessProblem(err, to); text != "" {
		return text
	}
	switch {
	case errors.Is(err, conv.ErrSameHarness):
		return ui.AI("same-harness", string(to))
	case errors.Is(err, conv.ErrSwitching):
		return ui.AI("switching-already")
	case errors.Is(err, conv.ErrNoHarness):
		return ui.AI("no-harness", string(to))
	}
	return ui.AI("not-switched", err.Error())
}

// listed takes the harnesses' models. A failure is a notice, and the next
// opening of a picker lists them again; the harnesses that were listed
// keep their models. The /model commands that waited for the listing are
// checked now, and their calls go on.
func (m *Model) listed(msg infosMsg) tea.Cmd {
	m.infosState = infosListed
	if msg.infos != nil {
		m.infos = msg.infos
	}
	if msg.err != nil {
		m.infosState = infosNone
		m.toast(ui.AI("no-models", msg.err.Error()), toastError)
	}
	if m.picker != nil {
		m.picker.fill(&m.st, m.infos, false)
	}
	if m.models != nil {
		m.models.fill(&m.st, m.infos, false)
	}
	m.dirty = true
	m.decideModels()
	return nil
}

// listInfos is the command that lists the harnesses' models, nil when
// there is nothing to list with or a listing runs or has succeeded. It is
// bounded by harnessesWait even when Options.Harnesses does not heed its
// context: the goroutine it runs on is then left to end by itself.
func (m *Model) listInfos() tea.Cmd {
	f := m.o.Harnesses
	if f == nil || m.infosState != infosNone {
		return nil
	}
	m.infosState = infosListing
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, harnessesWait)
		defer cancel()
		got := make(chan infosMsg, 1)
		go func() {
			infos, err := f(ctx)
			got <- infosMsg{infos: infos, err: err}
		}()
		select {
		case msg := <-got:
			return msg
		case <-ctx.Done():
			return infosMsg{err: ctx.Err()}
		}
	}
}

// openPicker opens the harness picker and lists the models when they are
// not listed yet.
func (m *Model) openPicker() tea.Cmd {
	cmd := m.listInfos()
	m.picker = newPicker(&m.st, m.infos, m.infosState == infosListing)
	m.dirty = true
	return cmd
}

// turnRuns reports whether a turn runs, which a switch waits for or
// interrupts.
func (m *Model) turnRuns() bool {
	return m.st.Status == conv.Working || m.st.Status == conv.Blocked || m.st.Turn != ""
}

// busyWord is what the status bar says the conversation is busy with
// besides its status: an interrupt whose turn has not ended, a compaction
// asked for or running, or the summary a switch waits for; "" for none.
func (m *Model) busyWord() string {
	switch {
	case m.interrupting:
		return ui.AI("status-interrupting")
	case m.compacting || m.compactItem != "":
		return ui.AI("status-compacting")
	case m.summarizing:
		return ui.AI("status-summarizing")
	}
	return ""
}

// requestSwitch asks for a switch: refused at once when one is on its way
// or the harness runs already, asked about when a turn runs, else made. A
// send still on its way counts as a turn that runs: the switch waits for
// it in Model.call, and by the time the switch reaches the host the send
// may have started a turn that the events have not shown yet, which the
// host would then wait for without the user having chosen to.
func (m *Model) requestSwitch(to conv.SwitchTo) tea.Cmd {
	switch {
	case m.switching:
		m.toast(ui.AI("switching-already"), toastNotice)
		return nil
	case to.Harness == m.st.Harness:
		m.toast(ui.AI("same-harness", string(to.Harness)), toastNotice)
		return nil
	case m.turnRuns() || m.pending > 0:
		m.ask = &switchAsk{to: to}
		m.dirty = true
		return nil
	}
	return m.switchTo(to)
}

// switchTo makes the switch through the conversation. Its result is a
// notice only when it failed: the divider and the status bar show one that
// worked.
func (m *Model) switchTo(to conv.SwitchTo) tea.Cmd {
	m.switching = true
	m.dropToast(m.switchToast)
	m.switchToast = ui.AI("switching", string(to.Harness))
	m.toast(m.switchToast, toastNotice)
	c := m.conv
	return m.call(opSwitch, func(ctx context.Context) doneMsg {
		return doneMsg{op: opSwitch, err: c.Switch(ctx, to), to: to.Harness}
	})
}

// slash runs the /harness command with its arguments: none opens the
// picker, a harness's name and optionally a model switch.
func (m *Model) slash(args []string) tea.Cmd {
	switch {
	case len(args) == 0:
		return m.openPicker()
	case len(args) > 2:
		m.toast(ui.AI("harness-usage"), toastNotice)
		return nil
	case !harness.Name(args[0]).Valid():
		m.toast(ui.AI("no-harness", args[0]), toastError)
		return nil
	}
	to := conv.SwitchTo{Harness: harness.Name(args[0])}
	if len(args) == 2 {
		to.Model = args[1]
	}
	return m.requestSwitch(to)
}

// openResume opens the conversation picker of /resume over the view, and
// starts its first search; without a Search it is a notice instead.
func (m *Model) openResume() tea.Cmd {
	if m.o.Search == nil {
		m.toast(ui.AI("no-search"), toastNotice)
		return nil
	}
	m.picker, m.ask = nil, nil
	m.resume = newConvPicker(m.ctx, m.o.Search, m.searches, m.o.Scopes, m.o.DefaultScope, m.o.Home, m.now)
	m.resume.archive, m.resume.preview, m.resume.remove = m.o.Archive, m.o.Preview, m.o.Remove
	m.dirty = true
	return m.resume.start()
}

// followResume reads the preview of the result the picker of /resume
// highlights, drawn as wide as the view leaves it (follow); nil when the
// picker is closed.
func (m *Model) followResume() tea.Cmd {
	if m.resume == nil {
		return nil
	}
	m.resume.w = max(m.w-4, 1)
	return m.resume.follow()
}

// closeResume closes the conversation picker and cancels its search.
func (m *Model) closeResume() {
	if m.resume != nil {
		m.resume.close()
		m.resume, m.dirty = nil, true
	}
}

// resumeOutcome does what a key or a click did to the conversation
// picker: a choice ends the view with it, a cancel closes the picker.
func (m *Model) resumeOutcome(cmd tea.Cmd, out pickOutcome) tea.Cmd {
	m.dirty = true
	switch out {
	case pickChosen:
		r, ok := m.resume.chosen()
		if !ok {
			return nil
		}
		if words, _, remote := remotePick(r); remote {
			// A conversation of another machine is resumed there, not
			// here: the picker stays open, and a toast says where.
			m.toast(words, toastNotice)
			return nil
		}
		m.picked = &r
		m.closeResume()
		return m.quit()
	case pickCanceled:
		m.closeResume()
		return nil
	}
	return cmd
}

// busy reports whether a turn runs or messages wait: what a ctrl+c
// interrupts.
func (m *Model) busy() bool {
	return m.st.Status == conv.Working || m.st.Status == conv.Blocked || m.st.Turn != "" || len(m.st.Queue) > 0 || m.pending > 0
}

// sendText sends text as a message, which shows at once as an echo unless
// it is steered (optimistic.go). Sent with enter (delivery Queue)
// while a turn runs it is queued by the harness's driver until the turn
// ends; the host counts it in the queue, which the status bar shows and
// the list above the composer holds. Sent with ctrl+s (delivery Steer)
// while a turn runs, or a send is on its way that may start one, it goes
// into the running turn, and the view lists it as steered (queue.go).
// Sent while a switch is on its way it is held in the view until the
// switch returns, one of m.held, which a second ctrl+c drops; it is queued
// then, whichever key sent it. images are the message's, by path; the
// host reads them. The draft the send emptied (m.outgoing) goes along, and
// comes back into the composer should the send fail (putBack), or into
// the draft written as the view closes should the send not have started
// by then (m.unsent).
func (m *Model) sendText(text string, images []harness.Image, d harness.Delivery) tea.Cmd {
	queued := m.switching || m.busy()
	if !m.interruptIdle.IsZero() {
		// What was interrupted has not begun; the turn of this message is
		// none of it.
		m.interrupting, m.interruptIdle = false, time.Time{}
	}
	m.pending++
	m.sends++
	send := m.sends
	back := m.outgoing
	m.outgoing = nil
	c := m.conv
	var held *heldSends
	if m.switching {
		if m.held == nil {
			m.held = &heldSends{}
		}
		held = m.held
		d = harness.Queue
	}
	var un *unsentSend
	if back != nil {
		un = &unsentSend{back: *back, held: held}
		if m.unsent == nil {
			m.unsent = map[uint64]*unsentSend{}
		}
		m.unsent[send] = un
	}
	var id uint64
	if d == harness.Steer {
		m.steerSeq++
		id = m.steerSeq
		shown := text
		if shown == "" {
			shown = m.comp.labels()
		}
		m.steer(id, shown)
	}
	var e *echo
	if d != harness.Steer {
		e = m.addEcho(send, text, images, queued, held)
	}
	return m.call(opSend, func(ctx context.Context) doneMsg {
		if e != nil && !e.gate.CompareAndSwap(0, gateSent) {
			// Taken back before it was made (unqueue).
			return doneMsg{op: opSend, dropped: true, send: send}
		}
		if held != nil {
			if !held.start() {
				return doneMsg{op: opSend, dropped: true, send: send}
			}
			defer held.started.Done()
		}
		if un != nil && !un.start() {
			// The view closed, and kept the message in its draft.
			return doneMsg{op: opSend, err: context.Canceled, dropped: true, send: send}
		}
		ref, err := c.Send(ctx, harness.Input{Text: text, Images: images, Delivery: d})
		if e != nil && err == nil {
			e.got = ref
		}
		return doneMsg{op: opSend, err: err, ref: ref, steer: id, send: send, back: back}
	})
}

// delivery is the delivery of a message sent now with ctrl+s (steer) or
// enter: Steer while a turn runs or a send is on its way that may start
// one, Queue otherwise, which the driver sends at once when no turn runs.
func (m *Model) delivery(steer bool) harness.Delivery {
	if steer && (m.turnRuns() || m.pending > 0) {
		return harness.Steer
	}
	return harness.Queue
}

// call returns the command of a call into the conversation: it waits until
// the call made before it has returned, then makes its own. While a switch
// is on its way an answer or an interrupt waits instead for the call made
// before the switch and the one made last beside it; every other call
// waits for the one made last beside a switch too. The view's end ends
// the wait, and the call is not made then.
func (m *Model) call(o op, f func(ctx context.Context) doneMsg) tea.Cmd {
	done, ctx := make(chan struct{}), m.ctx
	var waits [2]chan struct{}
	if m.switching && (o == opAnswer || o == opInterrupt) {
		waits = [2]chan struct{}{m.beforeSwitch, m.lastSide}
		m.lastSide = done
	} else {
		waits = [2]chan struct{}{m.lastCall, m.lastSide}
		if o == opSwitch {
			m.beforeSwitch = m.lastCall
		}
		m.lastCall = done
	}
	return func() tea.Msg {
		defer close(done)
		for _, prev := range waits {
			if prev == nil {
				continue
			}
			select {
			case <-prev:
			case <-ctx.Done():
				return doneMsg{op: o, err: ctx.Err()}
			}
		}
		return f(ctx)
	}
}

// interrupt is ctrl+c while a turn runs (ctrlC): the first interrupts the
// running turn, a second within escWindow also drops the queued messages,
// those the view holds behind a switch among them: it waits for the held
// sends that have started, so that the host's queue it drops holds them.
func (m *Model) interrupt() tea.Cmd {
	if m.ro != nil {
		// An agent's view stops nothing.
		return nil
	}
	now := m.now()
	second := !m.escAt.IsZero() && now.Sub(m.escAt) <= escWindow
	if !second && !m.busy() {
		return nil
	}
	if second {
		m.escAt = time.Time{}
	} else {
		m.escAt = now
	}
	m.stopAt = now
	var held *heldSends
	if second && m.held != nil {
		held, m.held = m.held, nil
		held.drop()
		for n, un := range m.unsent {
			if un.held == held {
				// Dropped as asked: no draft keeps it.
				delete(m.unsent, n)
			}
		}
	}
	if m.turnRuns() || m.pending > 0 {
		m.interrupting, m.interruptOf, m.dirty = true, m.st.Turn, true
	}
	if second {
		m.hideQueue(held)
		m.syncEchoes()
		m.dirty = true
	}
	if second && m.compactItem == "" {
		// A /compact the driver held went with the queue.
		m.endCompact()
	}
	c := m.conv
	m.interrupts++
	m.interruptIdle = time.Time{}
	return m.call(opInterrupt, func(ctx context.Context) doneMsg {
		if held != nil {
			held.started.Wait()
		}
		err := c.Interrupt(ctx, second)
		return doneMsg{op: opInterrupt, err: err, cancel: second}
	})
}

// answer sends the answer of the card's request, and puts the card away
// for the next one's (syncCard).
func (m *Model) answer(a harness.Answer) tea.Cmd {
	if m.card == nil {
		return nil
	}
	c, id := m.conv, m.card.req.ID
	if m.answered == nil {
		m.answered = map[string]*card{}
	}
	m.answered[id], m.card = m.card, nil
	m.syncCard()
	m.dirty = true
	return m.call(opAnswer, func(ctx context.Context) doneMsg {
		return doneMsg{op: opAnswer, id: id, err: c.Answer(ctx, id, a)}
	})
}

// expand opens or closes the fold of the newest turn that has one
// (fold.go).
func (m *Model) expand() {
	if key := m.tr.newestFold(); key != "" && m.tr.toggleFold(key) {
		m.dirty = true
	}
}

// key handles a key press: an open picker or dialog takes every key, and
// an open menu of the composer (the palette, the completion's popup) every
// key but those that edit the composer's text; else the search bar while
// a query is typed, the transcript's line cursor, then the keys of the
// whole view, then those of the card while a request waits, then the
// composer's in its mode (vim.go). A card closes the menus when it comes,
// so they never take its keys. esc never interrupts: ctrl+c does
// (ctrlC).
func (m *Model) key(msg tea.KeyPressMsg) tea.Cmd {
	act := bindings[msg.String()]
	if m.child != nil {
		return m.childKey(msg)
	}
	// The list of every key lies over everything and takes every key
	// while it is open; f1 opens it from anywhere, over what had the keys,
	// which has them again once it closes.
	if m.help != nil {
		return m.keysKey(act, msg)
	}
	if act == actKeys {
		m.openKeys()
		return nil
	}
	if act == actInterrupt && m.attachCancel != nil && m.resume == nil && m.picker == nil && m.models == nil && m.ask == nil {
		// esc while an attach is pending backs out of it, and does
		// nothing else: the child never takes the view over later. The
		// list it was opened from gives the keys back, and the overlay of
		// a narrow screen closes with it: an overlay left on the screen
		// without the keys would let enter answer a card under it.
		m.cancelAttach()
		m.side.focused, m.side.overlay, m.strip.focused, m.dirty = false, false, false, true
		return nil
	}
	m.roCursor()
	m.syncStrip() // a list no longer shown (the conversation ended) has no keys
	switch {
	case m.resume != nil:
		return m.resumeOutcome(m.resume.key(act, msg, m.resume.rowsFit(max(m.w-4, 1), max(m.h-2, 1))))
	case m.picker != nil:
		return m.pickerKey(pickAct(act, msg))
	case m.models != nil:
		return m.modelsKey(pickAct(act, msg))
	case m.ask != nil:
		return m.askKey(pickAct(act, msg))
	case m.side.focused || m.side.overlay:
		// The overlay of the agents on a narrow screen is modal: while it
		// is shown it has the keys, whatever else said that it has them.
		if cmd, ok := m.sidebarKey(act, msg); ok {
			return cmd
		}
	case m.strip.focused:
		if cmd, ok := m.stripKey(act, msg); ok {
			return cmd
		}
	case m.menuOpen() && m.card == nil && !m.ended:
		if cmd, ok := m.menuKey(act); ok {
			return cmd
		}
	case act == actAgents:
		m.focusStrip()
		return nil
	case act == actChildren:
		m.vim.keys = ""
		switch {
		case m.sidebarAvailable():
			m.side.hidden, m.side.wanted, m.side.focused, m.dirty = false, true, true, true
		case m.sideRows() > 0 && m.w < sidebarMinScreen:
			// Too narrow for the sidebar: the same list in the middle.
			m.side.overlay, m.side.focused, m.dirty = true, true, true
		}
		m.syncSidebar()
		return nil
	}
	if m.find != nil && m.find.typing {
		if cmd, ok := m.searchKey(act, msg); ok {
			return cmd
		}
	} else if m.lines.on {
		if cmd, ok := m.lineKey(act, msg); ok {
			return cmd
		}
	}
	switch act {
	case actTranscript:
		m.vim.keys = ""
		return m.enterLines()
	case actSearch:
		if !m.vim.normal || m.lines.on || m.card != nil || m.ended || m.ro != nil {
			return m.openSearch()
		}
	case actQuit:
		return m.ctrlC()
	case actExpand:
		m.expand()
		return nil
	case actEOF:
		// ctrl+d edits nothing once the conversation has ended: a draft
		// left in the composer then does not keep it from quitting. In
		// normal mode it scrolls (normalKey); an answer typed into a card
		// keeps it from quitting as a draft does.
		if m.ended || m.comp.Empty() && (m.card == nil || m.card.other.Empty()) && (!m.vim.normal || m.card != nil || m.ro != nil) {
			return m.quit()
		}
	case actHome, actEnd:
		if m.jumpKey(act, msg) {
			return nil
		}
	case actUnqueue, actDropQueued:
		if m.ro == nil && m.card == nil && !m.ended {
			return m.unqueue(act == actUnqueue)
		}
		return nil
	case actPageUp, actPageDown:
		n := max(m.h/2, 1)
		if act == actPageUp {
			n = -n
		}
		m.scroll.ScrollBy(n)
		m.dirty = true
		return nil
	}
	if m.ro != nil {
		return m.readOnlyKey(act, msg)
	}
	if m.card != nil {
		return m.cardKey(act, msg)
	}
	if m.ended {
		return m.endedKey(msg)
	}
	if m.vim.normal {
		return m.normalKey(act, msg)
	}
	return m.composerKey(act, msg)
}

// ctrlC is ctrl+c outside what it closes: while a turn runs it interrupts
// it, the draft kept, and a second one within escWindow drops the queued
// messages too; when nothing runs it clears a draft, and quits on an
// empty one, but not within quitGuard after an interrupt. A view that has
// ended quits at once, but not within quitGuard after an interrupt
// either: its conversation may have ended between the two.
func (m *Model) ctrlC() tea.Cmd {
	now := m.now()
	if m.ro == nil && !m.ended && (m.busy() || !m.escAt.IsZero() && now.Sub(m.escAt) <= escWindow) {
		return m.interrupt()
	}
	if m.ro == nil && (!m.comp.Empty() || m.vim.stash != nil) {
		if m.vim.stash != nil {
			m.restoreDraft()
		} else {
			m.vim.pushUndo(m.comp.snap())
			// The completion of a mention cleared away stops with it, so
			// that an answer still on its way opens no popup.
			m.comp.Reset()
		}
		m.dirty = true
		return m.composerChanged()
	}
	if !m.stopAt.IsZero() && now.Sub(m.stopAt) < quitGuard {
		return nil
	}
	return m.quit()
}

// endedKey handles a key of a view whose conversation has ended: k goes
// up into the transcript, / searches it, ? lists the keys; nothing is
// typed.
func (m *Model) endedKey(msg tea.KeyPressMsg) tea.Cmd {
	switch typed(msg) {
	case "k":
		return m.enterLines()
	case "/":
		return m.openSearch()
	case "?":
		m.openKeys()
	}
	return nil
}

// pickAct is the action of a key in a picker or a dialog without a query
// to type: h, j, k and l move as the arrows do.
func pickAct(act action, msg tea.KeyPressMsg) action {
	if act != actNone {
		return act
	}
	switch typed(msg) {
	case "h":
		return actLeft
	case "j":
		return actDown
	case "k":
		return actUp
	case "l":
		return actRight
	}
	return act
}

// composerKey handles a key of the composer in insert mode (and enter
// and ctrl+s in normal mode): enter sends, or runs a command of the view,
// and ctrl+s steers the text into the running turn (sendText); esc goes
// to normal mode (vim.go); the others edit. A / typed into the empty
// composer opens the palette, and every change of the text keeps the
// palette and the completion of an @ mention in step with it
// (composerChanged). A sent draft begins a new one, in insert mode; a
// command line of : gives the draft it put aside back.
func (m *Model) composerKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	before := m.comp
	w := m.composerWidth()
	switch act {
	case actInterrupt:
		m.toNormal()
		return m.composerChanged()
	case actSend, actSteer:
		text, images := m.comp.message()
		if strings.TrimSpace(text) == "" && len(images) == 0 {
			return nil
		}
		m.edited()
		d := m.delivery(act == actSteer)
		sent := m.comp.snap()
		m.outgoing = &sent
		var cmd tea.Cmd
		if len(images) > 0 {
			// A message with images goes to the harness as it is, even one
			// whose text names a command of the view; it names its chips.
			m.scroll.ScrollToBottom()
			cmd = m.sendText(text, images, d)
		}
		m.closeMenus()
		m.comp.Reset()
		m.vim.normal = false
		m.vim.forget()
		m.restoreDraft()
		m.dirty = true
		if len(images) > 0 {
			return cmd
		}
		cmd = m.runText(text, d)
		m.outgoing = nil // a command of the view sent nothing
		return cmd
	case actImage:
		return m.pasteClipboard()
	case actNewline:
		m.comp.Newline()
	case actLeft:
		m.comp.Left()
	case actRight:
		m.comp.Right()
	case actUp:
		// Up past the first line of an empty draft, or of a message
		// recalled, walks back through the messages sent (history.go);
		// down past the last line of one walks forward.
		if !m.comp.Up(w) && (m.comp.Empty() || m.hist.on) && m.recall(-1) {
			m.edited()
			m.dirty = true
			return nil
		}
	case actDown:
		if !m.comp.Down(w) && m.hist.on && m.recall(1) {
			m.edited()
			m.dirty = true
			return nil
		}
	case actHome:
		m.comp.Home()
	case actEnd:
		m.comp.End()
	case actBackspace:
		m.comp.Backspace()
	case actDelete:
		m.comp.Delete()
	case actKillToStart:
		m.comp.KillToStart()
	case actKillWord:
		m.comp.KillWord()
	case actKillLine:
		m.comp.KillLine()
	case actSpace:
		m.comp.Insert(" ")
	default:
		t := typed(msg)
		if t == "" {
			return nil
		}
		if t == "/" && m.comp.Empty() {
			m.pal = &palette{}
		}
		m.comp.Insert(t)
	}
	if m.comp.s == before.s && m.comp.cur == before.cur {
		return nil
	}
	if m.comp.s != before.s {
		m.edited()
	}
	if m.vim.stash != nil && m.comp.Empty() {
		// The command line of : was deleted: the draft comes back.
		m.restoreDraft()
	}
	m.dirty = true
	return m.composerChanged()
}

// pickerKey handles a key while the picker is open: up and down (tab and
// shift+tab too) move, enter switches to the highlighted row, esc and
// ctrl+c close it.
func (m *Model) pickerKey(act action) tea.Cmd {
	p := m.picker
	switch act {
	case actInterrupt, actQuit:
		m.picker = nil
	case actUp, actBackTab:
		p.move(-1)
	case actDown, actTab:
		p.move(1)
	case actSend:
		to, ok := p.choose(p.sel)
		if !ok {
			return nil
		}
		m.picker = nil
		m.dirty = true
		return m.requestSwitch(to)
	default:
		return nil
	}
	m.dirty = true
	return nil
}

// askKey handles a key while the dialog of a switch is open: left and
// right (tab and shift+tab too) move, enter takes the highlighted button,
// esc and ctrl+c cancel the switch.
func (m *Model) askKey(act action) tea.Cmd {
	a := m.ask
	switch act {
	case actInterrupt, actQuit:
		m.ask = nil
	case actLeft, actBackTab, actUp:
		a.sel = (a.sel + askButtons - 1) % askButtons
	case actRight, actTab, actDown:
		a.sel = (a.sel + 1) % askButtons
	case actSend:
		return m.askChoose(a.sel)
	default:
		return nil
	}
	m.dirty = true
	return nil
}

// askChoose takes button i of the dialog: the switch is made, waiting for
// the turn or interrupting it.
func (m *Model) askChoose(i int) tea.Cmd {
	to, ok := m.ask.choose(i)
	if !ok {
		return nil
	}
	m.ask = nil
	m.dirty = true
	return m.switchTo(to)
}

// typed is the text a key types: its text when no ctrl or alt is held.
func typed(msg tea.KeyPressMsg) string {
	if msg.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModSuper) != 0 {
		return ""
	}
	return msg.Text
}

// cardKey handles a key while the card of a request has the keys: h, j,
// k and l move as the arrows do, the digits 1 to 9 choose the option (or
// the decision) of their number, enter answers, [ and shift+tab go back
// to the question before, and in the field of an answer of one's own every
// letter is typed, and esc goes back to the choices. ctrl+x opens the line
// of a decline (declineKey). A card whose request is gone takes no answer,
// but esc, enter, space and ctrl+x, which put it away.
func (m *Model) cardKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	c := m.card
	if act == actNone && typed(msg) == "" {
		return nil
	}
	if c.gone != "" {
		switch act {
		case actInterrupt, actSend, actSpace, actArchive:
			m.putAwayCard()
		}
		return nil
	}
	if c.declining {
		return m.declineKey(act, msg)
	}
	switch {
	case act == actArchive:
		if !c.canDecline() {
			m.toast(ui.AI("card-no-decline"), toastNotice)
			return nil
		}
		c.declining, m.dirty = true, true
		c.reason.Reset()
		return nil
	case act == actBackTab && c.back(), !c.onField() && typed(msg) == "[" && c.back():
		m.dirty = true
		return nil
	case !c.onField() && typed(msg) == "[":
		return nil
	}
	if t := typed(msg); !c.onField() && len(t) == 1 && t[0] >= '1' && t[0] <= '9' {
		n := int(t[0] - '0')
		if c.isQuestion() && n <= len(c.question().Options) || !c.isQuestion() && n <= len(c.req.Decisions) {
			if c.guarded(m.now()) {
				// A digit typed for the composer as the card came
				// chooses nothing, as an enter does not.
				return nil
			}
			m.dirty = true
			if a, ok := c.pick(n); ok {
				return m.answer(a)
			}
			return nil
		}
	}
	if !c.onField() {
		act = pickAct(act, msg)
	} else if act == actInterrupt {
		act = actUp
	}
	if (act == actSend || act == actSpace && !c.onField()) && c.guarded(m.now()) {
		// An enter or a space typed for the composer just as the card
		// came answers nothing; a space typed into the field of an
		// answer of one's own is text.
		return nil
	}
	m.dirty = true
	if c.onField() {
		switch act {
		case actSend:
			if a, ok := c.enter(); ok {
				return m.answer(a)
			}
			return nil
		case actUp, actBackTab:
			c.move(-1)
		case actDown, actTab:
			c.move(1)
		default:
			editField(&c.other, act, msg)
		}
		return nil
	}
	switch act {
	case actSend:
		if a, ok := c.enter(); ok {
			return m.answer(a)
		}
	case actUp, actLeft, actBackTab:
		c.move(-1)
	case actDown, actRight, actTab:
		c.move(1)
	case actSpace:
		if c.isQuestion() && c.question().Multi && c.sel < len(c.question().Options) {
			c.toggle(c.sel)
		} else if a, ok := c.choose(c.sel); ok {
			return m.answer(a)
		}
	default:
		if t := typed(msg); t != "" && c.isQuestion() && c.hasField() {
			c.sel = c.fieldIndex()
			c.other.Insert(t)
		}
	}
	return nil
}

// declineKey handles a key while the line of a decline is open: enter
// declines the request (card.decline), esc and ctrl+x go back to the
// buttons, and where the harness takes a reason the other keys edit it.
// enter is guarded as on the buttons.
func (m *Model) declineKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	c := m.card
	m.dirty = true
	switch act {
	case actSend:
		if c.guarded(m.now()) {
			return nil
		}
		a := c.decline()
		c.declining = false
		return m.answer(a)
	case actInterrupt, actArchive:
		c.declining = false
		return nil
	}
	if c.takesReason() {
		editField(&c.reason, act, msg)
	}
	return nil
}

// editField edits the one-line field f of a card with the key of act, or
// types the text of msg: the moves, the deletions and text, and nothing
// for any other key.
func editField(f *composer, act action, msg tea.KeyPressMsg) {
	switch act {
	case actLeft:
		f.Left()
	case actRight:
		f.Right()
	case actHome:
		f.Home()
	case actEnd:
		f.End()
	case actBackspace:
		f.Backspace()
	case actDelete:
		f.Delete()
	case actKillToStart:
		f.KillToStart()
	case actKillWord:
		f.KillWord()
	case actSpace:
		f.Insert(" ")
	default:
		if t := typed(msg); t != "" {
			f.Insert(t)
		}
	}
}

// putAwayCard puts away the card of a request that is gone: its request is
// shown no more, and one that waits behind it comes in its place.
func (m *Model) putAwayCard() {
	if m.card == nil {
		return
	}
	m.putAway = m.card.req.ID
	m.card, m.dirty = nil, true
	m.syncCard()
}

// mouse routes a mouse event through the hit map of the last frame: the
// wheel scrolls the transcript; a press in the transcript starts a
// selection, or a click on a card's header, which opens or closes the
// card when the button is let go without a motion between (select.go);
// a click on a row of the sidebar opens the child and one on a button of
// the request's card chooses it, and both, like every press outside the
// transcript, clear the selection. A click on a toast dismisses it.
func (m *Model) mouse(msg tea.MouseMsg) tea.Cmd {
	ev, ok := mouseEvent(msg)
	if !ok {
		return nil
	}
	res := m.p.Handle(ev)
	if res.Handled {
		m.dirty = true
		return nil
	}
	if m.drag.held && ev.Action != widget.Press {
		return m.dragMouse(ev)
	}
	if ev.Action != widget.Press || ev.Button != widget.ButtonLeft {
		return nil
	}
	if i, ok := toastOf(res.Target); ok && !res.Outside {
		// The toasts lie over everything, a modal picker too.
		m.dismissToast(i)
		return nil
	}
	if m.help != nil {
		// The list of every key closes with a click outside it.
		if res.Outside {
			m.help, m.dirty = nil, true
		}
		return nil
	}
	if m.picker != nil || m.models != nil || m.ask != nil || m.resume != nil {
		return m.overlayClick(res)
	}
	if m.side.overlay {
		return m.agentsClick(res)
	}
	if m.menuOpen() && m.card == nil {
		return m.menuClick(res)
	}
	if res.Target == keyJump {
		m.jumpBottom()
		return nil
	}
	if m.inTranscript(ev, res) {
		return m.pressTranscript(ev, res)
	}
	m.drag.held = false
	m.leaveLines()
	m.clearSelection()
	if i, ok := sideRowOf(res.Target); ok {
		return m.openChild(i)
	}
	if i, ok := agentRowOf(res.Target); ok {
		return m.openSideAgent(i)
	}
	if i, ok := stripRowOf(res.Target); ok {
		return m.openStripAgent(i)
	}
	if m.card != nil && m.card.gone == "" && !m.card.declining {
		if res.Target == keyField {
			m.card.sel, m.dirty = m.card.fieldIndex(), true
			return nil
		}
		if i, ok := buttonOf(res.Target); ok {
			m.dirty = true
			if a, ok := m.card.choose(i); ok {
				return m.answer(a)
			}
		}
	}
	return nil
}

// overlayClick handles a click while a picker or the dialog is open: a
// result of the conversation picker is chosen and a scope searched; a row
// of the harness picker switches to it; a model or an effort of the model
// picker is set; a click outside any picker closes it; a button of the
// dialog is taken, a click outside it does nothing.
func (m *Model) overlayClick(res widget.Result) tea.Cmd {
	if m.resume != nil {
		if res.Outside {
			m.closeResume()
			return nil
		}
		return m.resumeOutcome(m.resume.click(res.Target))
	}
	if m.models != nil {
		return m.modelsClick(res)
	}
	if p := m.picker; p != nil {
		if res.Outside {
			m.picker, m.dirty = nil, true
			return nil
		}
		if i, ok := pickerRowOf(res.Target); ok {
			if to, ok := p.choose(i); ok {
				m.picker, m.dirty = nil, true
				return m.requestSwitch(to)
			}
		}
		return nil
	}
	if i, ok := askButtonOf(res.Target); ok && !res.Outside {
		return m.askChoose(i)
	}
	return nil
}

// composerWidth is the width of the composer's text: the main column less
// the padding on both sides and the prompt mark.
func (m *Model) composerWidth() int { return max(m.mainWidth()-4, 1) }

// tree builds the element tree of a frame and its overlays: the
// transcript, the card of a waiting request, the list of the queued and
// steered messages, the composer and the status bar, one under the
// other, with the children sidebar on the right of all but the status bar
// while it is shown, and the header over them in the view of a child;
// then a picker or the dialog of a switch in the middle, or else the open
// menu of the composer (the palette, the popup of a completion) right
// above it, and the toasts over everything.
func (m *Model) tree() (*widget.Element, []widget.Overlay) {
	st := m.styles
	m.tr.setSize(m.mainWidth(), m.h)
	tr := &widget.Element{Key: keyTranscript, Scroll: m.scroll, Items: m.tr, H: widget.Fill(1), Pad: widget.PadXY(1, 0)}
	if m.ro != nil {
		if note := m.agentNote(); note != "" {
			tr = m.noteElement(note)
		}
	}
	kids := []*widget.Element{tr}
	if j := m.pillElement(); j != nil && tr.Scroll != nil {
		kids = append(kids, j)
	}
	if m.card != nil {
		kids = append(kids, m.card.element(m.mainWidth()-4, m.h/2, st))
	}
	if m.find != nil {
		kids = append(kids, m.searchElement())
	}
	if s := m.stripElement(); s != nil {
		kids = append(kids, s)
	}
	if q := m.queueElement(); q != nil {
		kids = append(kids, q)
	}
	if m.ro != nil {
		// An agent's view takes no message: its bar in place of the
		// composer and the status bar.
		kids = append(kids, m.agentBar())
	} else {
		kids = append(kids, m.composerElement(), statusBar(m.shown(), m.barStatus(), m.o.Place, m.modeWord(), m.mainWidth(), m.busyWord(), m.now(), st))
	}
	// The reading column, the status bar under it, across the area beside the sidebar.
	col := widget.Col(kids...)
	col.W, col.H = widget.Fixed(m.mainWidth()), widget.Fill(1)
	area := widget.RowOf(col)
	area.W, area.H, area.Justify = widget.Fill(1), widget.Fill(1), widget.AlignCenter
	kids = []*widget.Element{area}
	if m.sidebarShown() {
		h := m.h
		if m.nested {
			h--
		}
		body := widget.RowOf(area, m.sidebarElement(sidebarWidth(m.w), h))
		body.H = widget.Fill(1)
		kids = []*widget.Element{body}
	}
	if m.nested {
		header := m.headerElement()
		if m.ro != nil {
			header = m.agentHeader()
		}
		kids = append([]*widget.Element{header}, kids...)
	}
	root := widget.Col(kids...)
	root.W, root.H = widget.Fill(1), widget.Fill(1)
	var overlays []widget.Overlay
	switch {
	case m.help != nil:
		overlays = append(overlays, widget.Overlay{El: m.help.element(max(m.w, 1), max(m.h, 1), st), Modal: true})
	case m.resume != nil:
		overlays = append(overlays, widget.Overlay{El: m.resume.element(max(m.w-4, 1), max(m.h-2, 1), st), Modal: true})
	case m.picker != nil:
		overlays = append(overlays, widget.Overlay{El: m.picker.element(m.w-4, m.h-2, st), Modal: true})
	case m.models != nil:
		overlays = append(overlays, widget.Overlay{El: m.models.element(m.w-4, m.h-2, st), Modal: true})
	case m.ask != nil:
		overlays = append(overlays, widget.Overlay{El: m.ask.element(m.w-4, st), Modal: true})
	case m.side.overlay:
		overlays = append(overlays, m.agentsOverlay())
	default:
		if o, ok := m.menuOverlay(); ok {
			m.menuAt = [2]int{o.X, o.Y}
			overlays = append(overlays, o)
		}
	}
	if t := m.toastElement(); t != nil {
		overlays = append(overlays, widget.Overlay{El: t, Place: widget.PlaceTopRight})
	}
	return root, overlays
}

// composerElement is the composer: the next message of the user, drawn as
// the messages sent are, the prompt mark and the text on the band of the
// raised ground where the theme has one; a rule over it where it has
// none, else a blank line, and a blank line under it. It names no keys:
// the list of every key does (? and f1). The text is at most a third of
// the screen high with the lines over and under it. The mark stands in
// the column of the transcript's rail, so the next message starts where
// the turns above it start.
func (m *Model) composerElement() *widget.Element {
	st := m.styles
	w := m.composerWidth()
	lines := m.comp.height(w, composerMaxLines(m.h))
	placeholder := ui.AI("placeholder")
	switch {
	case m.ended && m.lost:
		placeholder = ui.AI("placeholder-lost")
	case m.ended:
		placeholder = ui.AI("placeholder-ended")
	case m.busy():
		placeholder = ui.AI("placeholder-busy")
	}
	band := st.userGround
	band.Link = ""
	on := func(s screen.Style) screen.Style {
		if band.Bg.Kind != 0 {
			s.Bg = band.Bg
		}
		return s
	}
	text := m.comp.element(keyComposerText, w, lines, placeholder, on(st.ink), on(st.comment), on(st.accent), st.mode2027)
	mark := st.accent
	if m.card != nil || m.ended {
		mark = st.comment
	}
	row := widget.RowOf(gutter(st.theme.Glyph(ui.GlyphPrompt), on(mark)), text)
	under := &widget.Element{H: widget.Fixed(1)}
	row.Style = band
	over := &widget.Element{H: widget.Fixed(1)}
	if band.Bg.Kind == 0 {
		over = ruleElement(st)
		over.Pad = widget.Insets{}
	}
	box := widget.Col(over, row, under)
	box.Key = keyComposer
	box.Pad = widget.PadXY(1, 0)
	box.H = widget.Fixed(lines + 2)
	return box
}

// composerMaxLines is the most lines the composer's text takes on a screen
// h high: a third of it, less the lines over and under it.
func composerMaxLines(h int) int { return max(h/3-2, 1) }
