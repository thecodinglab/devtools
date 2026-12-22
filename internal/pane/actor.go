package pane

import (
	"bytes"
	"sync/atomic"
	"time"

	"devtools/internal/graphics"
	"devtools/internal/platform"
	"devtools/internal/vt"
)

// actor holds what only the pane's actor goroutine touches: the terminal
// and the state its callbacks record. The callbacks run inside Write and
// Resize on this goroutine; they copy what they were handed into the actor
// and return, and the actor acts on it after the call (3.2.1).
type actor struct {
	p    *Pane
	term vt.Term

	exited      bool
	spawnFailed bool // or restored exited: Exited is reported once at the start
	notifiedFg  int
	fgTimer     *time.Timer
	fgC         <-chan time.Time // the wait of fgLooks that runs, nil when none does
	fgStep      int              // which one it is
	fgStirred   bool             // something happened during the first
	sizeGen     uint64

	// frozen for a live upgrade (handover.go): no input, no exit report,
	// and resizes wait for Thaw.
	frozen      bool
	resizeLater bool

	// recorded by the callbacks during one Write or Resize
	events   []Event
	title    *string
	cwd      *string
	recorded bool

	// synchronized output (mode 2026)
	syncSince time.Time
	pending   []snapReq
	syncTimer *time.Timer
	syncC     <-chan time.Time

	// a bracketed paste that is open (pasteHeld): the bytes put while it
	// is, and the timer that lets them go when its chunks stop coming
	pasting    bool
	held       []byte
	pasteTimer *time.Timer
	pasteC     <-chan time.Time

	// counters for the tests
	parsed  atomic.Int64 // chunks parsed
	resizes atomic.Int64 // resizes applied to the terminal
}

type snapReq struct {
	top      int64
	scrolled bool
	reply    chan Snap
}

func newActor(p *Pane) *actor {
	a := &actor{p: p}
	a.term = vt.New(a.options())
	return a
}

// graphicsMax is vt.Options.GraphicsMax of a pane with an image store:
// the longest kitty command whose payload is the bound of the whole store
// (graphics.StoreMax) in base64, with room for its keys (at most 32, each
// a letter, '=', at most eleven characters and a comma, after the 'G'
// and before the ';'). A transmit in one command up to the store's bound
// thus reaches the store, which refuses what is over the bound of one
// image itself; a longer command is dropped whole by the terminal. The
// buffer is let go after a command past 64 KiB (internal/vt), so a pane
// holds it only while such a command arrives, and its capacity past
// those 64 KiB is held in the budget the images share
// (Budget.HoldBuffer), with the buffers of
// the transmits in chunks: an unfinished command, which a program may
// leave so for as long as it likes, is bounded across every pane of the
// server, and one that finds no room is dropped whole.
const graphicsMax = (graphics.StoreMax+2)/3*4 + 512

// options are the terminal options of the pane, with the callbacks that
// record into the actor. A pane with an image store hands every kitty
// graphics command to it, on this goroutine, inside Write; its reply goes
// into the terminal's reply queue at that point of the stream, so a
// query's answer comes before the answer to a DA1 written after it.
func (a *actor) options() vt.Options {
	o := a.p.o
	vo := vt.Options{
		Cols:    o.Cols,
		Rows:    o.Rows,
		History: o.History,
		Colors:  o.Colors,
		OnTitle: func(s string) {
			a.title, a.recorded = &s, true
		},
		OnCwd: func(s string) {
			a.cwd, a.recorded = &s, true
		},
		OnClipboard: func(b []byte) {
			a.events = append(a.events, Event{Kind: Clipboard, Clipboard: append([]byte(nil), b...)})
			a.recorded = true
		},
		OnBell: func() {
			a.events = append(a.events, Event{Kind: Bell})
			a.recorded = true
		},
		OnAgent: func(r vt.AgentReport) {
			a.events = append(a.events, Event{Kind: AgentReport, Agent: r})
			a.recorded = true
		},
		OnReflow: o.OnReflow,
	}
	if st := a.p.store; st != nil {
		b := a.p.o.Graphics
		vo.OnGraphics = st.Handle
		vo.GraphicsMax = graphicsMax
		vo.GraphicsHold = func(n int) bool { return b.HoldBuffer(int64(n)) }
		vo.GraphicsFree = func(n int) { b.FreeBuffer(int64(n)) }
	}
	return vo
}

// run is the actor's loop. It is the only caller of the terminal.
func (a *actor) run() {
	p := a.p
	defer close(p.actorDone)
	defer a.term.Close()
	// The images go with the pane: an exited pane keeps those of its last
	// screen until Close (or Abandon) ends the actor, and then gives their
	// bytes back to the budget.
	if p.store != nil {
		defer p.store.Close()
	}
	defer func() {
		if a.fgTimer != nil {
			a.fgTimer.Stop()
		}
	}()
	if a.spawnFailed {
		p.notify(Event{Kind: Exited})
	}
	a.stirFg() // a pane taken over in a live upgrade may have been between two looks
	for {
		var in chan input
		if !a.exited && !a.frozen && !p.out.full() {
			in = p.in
		}
		exitc := p.exitc
		if a.frozen {
			exitc = nil
		}
		select {
		case b := <-p.chunks:
			a.write(b)
			p.ack <- struct{}{}
		case ev := <-in:
			a.input(ev)
			a.stirFg() // a line typed with the echo off shows nothing
		case <-p.room:
		case <-p.ops.signal:
			for _, op := range p.ops.take() {
				op(a)
			}
		case ex := <-exitc:
			// A chunk the reader already holds is output from before the
			// exit report: it is parsed first. Bounded, because a process
			// the child left behind may keep writing.
			for n := 0; n < 16; n++ {
				select {
				case b := <-p.chunks:
					a.write(b)
					p.ack <- struct{}{}
					continue
				default:
				}
				break
			}
			a.exit(ex)
		case <-a.pasteC:
			a.pasteC, a.pasteTimer = nil, nil
			a.endPaste()
		case <-a.syncC:
			a.syncC, a.syncTimer = nil, nil
			a.flushPending()
		case <-a.fgC:
			a.fgDue()
		case <-p.stir:
			a.stirFg()
		case <-p.poke:
			a.checkFg()
		case <-p.quit:
			if a.syncTimer != nil {
				a.syncTimer.Stop()
			}
			a.endPaste()
			a.flushPending()
			for _, op := range p.ops.take() {
				op(a)
			}
			return
		}
	}
}

// write parses one chunk of output, moves the replies to the writer queue
// before anything else, then acts on what the callbacks recorded and wakes
// the watchers.
func (a *actor) write(b []byte) {
	a.term.Write(b)
	a.replies()
	a.parsed.Add(1)
	a.afterChange()
	a.stirFg()
	if a.p.tell.CompareAndSwap(true, false) {
		a.p.notify(Event{Kind: Output})
	}
}

// replies moves the terminal's replies (DA, DSR, OSC answers) to the writer
// queue; called after every Write and every Resize.
func (a *actor) replies() {
	a.put(a.term.Replies())
}

// afterChange runs after the terminal changed: the synchronized output
// state, the recorded events, the watchers.
func (a *actor) afterChange() {
	a.syncState()
	a.deliver()
	a.p.wakeWatchers()
}

// deliver applies what the callbacks recorded and hands the events to
// Notify, title and directory as one InfoChanged.
func (a *actor) deliver() {
	if !a.recorded {
		return
	}
	p := a.p
	changed := false
	p.mu.Lock()
	if a.title != nil && *a.title != p.info.Title {
		p.info.Title, changed = *a.title, true
	}
	if a.cwd != nil && *a.cwd != p.info.Cwd {
		p.info.Cwd, changed = *a.cwd, true
	}
	p.mu.Unlock()
	events := a.events
	a.events, a.title, a.cwd, a.recorded = nil, nil, nil, false
	if changed {
		p.notify(Event{Kind: InfoChanged})
	}
	for _, e := range events {
		p.notify(e)
	}
}

// input encodes one input event for the program's modes at this moment and
// queues the bytes.
func (a *actor) input(ev input) {
	var b []byte
	switch ev.kind {
	case inKey:
		b = a.term.EncodeKey(ev.key)
	case inMouse:
		b = a.term.EncodeMouse(ev.mouse)
	case inPaste:
		a.paste(ev)
		return
	case inFocus:
		b = a.term.EncodeFocus(ev.focused)
	}
	a.put(b)
}

// pasteHold is how long a bracketed paste stays open without its next
// chunk before the bytes held for it go out anyway: a window that went
// away in the middle of a paste never sends its last chunk.
const pasteHold = 2 * time.Second

// heldMax bounds the bytes held while a paste is open; past it they go out
// and the paste holds nothing more.
const heldMax = 64 << 10

// bracketOpen is the opening bracket of a paste in mode 2004.
var bracketOpen = []byte("\x1b[200~")

// paste writes one chunk of a paste. Between the opening bracket and the
// closing one the program reads everything as pasted text, and the chunks
// come in separate inputs, so whatever else would go to the program in
// between (the terminal's replies, a colour scheme report of a flip that
// the paste itself may cause by making its window the owner, a focus
// report, a key from another window) is held and goes out after the
// closing bracket (put). A paste in one chunk opens nothing.
func (a *actor) paste(ev input) {
	b := a.term.EncodePaste(ev.text, ev.first, ev.last)
	a.p.out.put(b)
	switch {
	case ev.first && !ev.last && bytes.HasPrefix(b, bracketOpen):
		a.pasting = true
	case ev.last && !ev.first:
		a.endPaste()
		return
	}
	if !a.pasting {
		return
	}
	if a.pasteTimer == nil {
		a.pasteTimer = time.NewTimer(pasteHold)
		a.pasteC = a.pasteTimer.C
	} else {
		a.pasteTimer.Reset(pasteHold)
	}
}

// put queues bytes for the program, or holds them while a paste is open.
func (a *actor) put(b []byte) {
	if len(b) == 0 {
		return
	}
	if !a.pasting {
		a.p.out.put(b)
		return
	}
	a.held = append(a.held, b...)
	if len(a.held) > heldMax {
		a.endPaste()
	}
}

// endPaste ends the hold of a paste: the held bytes go out.
func (a *actor) endPaste() {
	if a.pasteTimer != nil {
		a.pasteTimer.Stop()
		a.pasteTimer, a.pasteC = nil, nil
	}
	a.pasting = false
	if len(a.held) > 0 {
		a.p.out.put(a.held)
		a.held = nil
	}
}

// resize applies the newest requested size: the terminal first, its
// replies, then the PTY (3.2.1). Older requests that are still queued find
// nothing newer and do nothing. Options.OnReflow runs inside Term.Resize.
func (a *actor) resize() {
	p := a.p
	p.mu.Lock()
	cols, rows, gen := p.size[0], p.size[1], p.sizeGen
	p.mu.Unlock()
	if gen == a.sizeGen {
		return
	}
	if a.frozen {
		a.resizeLater = true
		return
	}
	a.sizeGen = gen
	if c, r := a.term.Size(); c == cols && r == rows {
		return
	}
	a.term.Resize(cols, rows)
	a.resizes.Add(1)
	a.replies()
	if p.master != nil && !a.exited {
		setSize(p.master, cols, rows)
	}
	p.mu.Lock()
	p.lastSize = [2]int{cols, rows}
	p.mu.Unlock()
	a.afterChange()
}

// syncState follows synchronized output: the moment it opened, and the
// snapshots that waited for it once it closed.
func (a *actor) syncState() {
	if a.term.SyncActive() {
		if a.syncSince.IsZero() {
			a.syncSince = time.Now()
		}
		return
	}
	a.syncSince = time.Time{}
	if a.syncTimer != nil {
		a.syncTimer.Stop()
		a.syncTimer, a.syncC = nil, nil
	}
	a.flushPending()
}

// holding reports whether a snapshot has to wait: synchronized output is
// open and opened less than SyncHold ago.
func (a *actor) holding() bool {
	return !a.syncSince.IsZero() && a.term.SyncActive() && time.Since(a.syncSince) < a.p.o.SyncHold
}

// snapshot answers a snapshot request, or parks it while the program holds
// synchronized output open, at most SyncHold from the moment it opened.
func (a *actor) snapshot(r snapReq) {
	if !a.holding() {
		r.reply <- a.snap(r.top, r.scrolled)
		return
	}
	a.pending = append(a.pending, r)
	if a.syncTimer == nil {
		a.syncTimer = time.NewTimer(time.Until(a.syncSince.Add(a.p.o.SyncHold)))
		a.syncC = a.syncTimer.C
	}
}

func (a *actor) flushPending() {
	for _, r := range a.pending {
		r.reply <- a.snap(r.top, r.scrolled)
	}
	a.pending = nil
}

// snap reads what a viewer shows. Scrolled, top is clamped to [first, base]
// and the rows are the lines from top on; live, they are the screen's rows.
func (a *actor) snap(top int64, scrolled bool) Snap {
	t := a.term
	cols, rows := t.Size()
	first, base := t.Range()
	s := Snap{
		Cols: cols, Rows: rows,
		Lines:    make([]string, rows),
		Cursor:   t.Cursor(),
		Modes:    t.Modes(),
		Scrolled: scrolled,
		First:    first, Base: base,
		Top: base,
	}
	if scrolled {
		s.Top = min(max(top, first), base)
		for i := range rows {
			s.Lines[i], _ = t.Line(s.Top + int64(i))
		}
		return s
	}
	for i := range rows {
		s.Lines[i] = t.Row(i)
	}
	return s
}

// exit records how the program ended and reports it, exactly once.
func (a *actor) exit(ex Exit) {
	p := a.p
	a.exited = true
	p.mu.Lock()
	p.info.State = "exited"
	p.info.Exit = &ex
	p.mu.Unlock()
	close(p.exited)
	p.notify(Event{Kind: Exited})
}

// stirFg says that something happened after which the foreground group may
// change: it is looked at now and after each wait of fgLooks. While the
// first wait runs, only that is noted.
func (a *actor) stirFg() {
	if a.p.master == nil || a.exited {
		return
	}
	a.fgStirred = true
	if a.fgC != nil && a.fgStep == 0 {
		return
	}
	a.fgStirred = false
	a.checkFg()
	a.armFg(0)
}

// fgDue is a wait of fgLooks that ran out: a look, and then the next wait,
// or the first again when something happened meanwhile.
func (a *actor) fgDue() {
	a.fgC = nil
	a.checkFg()
	step := a.fgStep + 1
	if a.fgStirred {
		step = 0
	}
	a.fgStirred = false
	if step < len(fgLooks) && !a.exited {
		a.armFg(step)
	}
}

// armFg starts the wait step of fgLooks.
func (a *actor) armFg(step int) {
	a.fgStep = step
	if a.fgTimer == nil {
		a.fgTimer = time.NewTimer(fgLooks[step])
	} else {
		a.fgTimer.Reset(fgLooks[step])
	}
	a.fgC = a.fgTimer.C
}

// checkFg reads the foreground process group of the PTY and reports a
// change as InfoChanged.
func (a *actor) checkFg() {
	p := a.p
	if p.master == nil || a.exited {
		return
	}
	fg, err := platform.ForegroundGroup(p.master)
	p.mu.Lock()
	if err == nil {
		p.info.Fg = fg
	} else {
		fg = p.info.Fg
	}
	p.mu.Unlock()
	if fg != a.notifiedFg {
		a.notifiedFg = fg
		p.notify(Event{Kind: InfoChanged})
	}
}
