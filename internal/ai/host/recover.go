package host

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/store"
)

// What the host does about a harness that goes wrong while the
// conversation runs (section 8 of docs/ai-plan.md, "A harness that goes
// wrong"). All of it is the host's, on the owner goroutine, so that every
// view, a remote one and none at all (a headless host) included, sees the
// same, and none of it ever ends the harness by itself:
//
//   - The stall watch. While the conversation is working (a turn runs or is
//     about to, and no question waits for the user), the host notes when
//     the harness last sent anything: every event of its session, and every
//     frame its driver counted (a session that offers Frames, as both real
//     drivers do), which takes in what makes no event, such as claude's
//     heartbeat of a tool that runs, every 30 seconds. When the harness has
//     sent nothing for StallAfter, five minutes by default, it tells the
//     views with a notice of code harness.NoticeStalled, which the state
//     keeps (conv.State.Stall); a long command that prints nothing may
//     trip it, which is why it only warns. A harness that retries a request
//     to the model's API (harness.NoticeRetry, harness.StatusRetrying)
//     sends a notice with each retry, so it is not silent; when it has
//     retried for RetryStallAfter, fifteen minutes by default, without
//     anything else coming between (an item, a delta, another status, the
//     end of the turn), the notice is harness.NoticeRetryStalled instead,
//     since such a retry may never succeed. Either warning is cleared,
//     with a notice of code harness.NoticeStallCleared, as soon as what it
//     said no longer holds: the harness sends something, stops retrying,
//     or the conversation stops working. The watch ticks a tenth of the
//     shorter threshold, at most every stallTick.
//
//   - The interrupt that does not stop the turn. An interrupt asked while a
//     turn runs, or is about to, starts a wait of InterruptWait, five
//     seconds by default; the harness's own answer to the interrupt is
//     bounded by it too, so that a harness that never answers does not
//     hold the caller, and the view's calls behind it, for longer. When the
//     turn still runs after the wait, the host tells the views with a
//     notice of code harness.NoticeStuck, and the next interrupt, from any
//     view, ends the harness's process instead of asking again (endStuck):
//     through the driver (harness.Killer), so that the end is the driver's
//     own and no crash, and otherwise by killing its process or closing its
//     session. The messages the driver held are taken back first and go to
//     the harness that is started again, as a switch hands them over,
//     unless that interrupt drops the queue. The turn ends interrupted,
//     whatever the driver says of it (a turn its harness's exit cut
//     short), and the host starts the harness again as below, outside the
//     bound of automatic restarts, with a notice of code
//     harness.NoticeRestarted. The end of the turn ends the wait and the
//     offer.
//
//   - The harness that exits unexpectedly. The driver says so with its
//     exited notice (claude.NoticeExited, codex.NoticeExited), which it
//     sends only for a crash: never for an exit it caused itself or that
//     closing stdin explains (the EOF rule of each driver). When the events
//     of such a session end, the host starts the same harness again
//     (restart) instead of stopping, at most restartMax times within
//     restartWindow; past that, and when the start fails, it stops as it
//     did before, and the views show the conversation ended by the crash.
//     The new session resumes the old one, as a resume of the conversation
//     would (carryFor), or, when that session cannot be resumed (a claude
//     that crashed before it stored its first turn), starts a new session
//     with the conversation's items carried. It is a segment of its own in
//     the record, marked Restarted, of which a view draws no divider, and
//     the views get a notice of code harness.NoticeResumed with how the
//     harness ended. The message whose turn the exit cut short is never
//     sent again, since what it did may have happened already, nor are the
//     messages the dead driver held, which it can no longer hand back:
//     both end cut short, and a view puts their text back into its
//     composer (tui). Meanwhile every call waits for the restart, as it
//     waits for a switch.

// The defaults of Options.StallAfter, Options.RetryStallAfter and
// Options.InterruptWait.
const (
	DefaultStallAfter      = 5 * time.Minute
	DefaultRetryStallAfter = 15 * time.Minute
	DefaultInterruptWait   = 5 * time.Second
)

// The bound of automatic restarts: at most restartMax within
// restartWindow. A harness that crashes again and again is not started
// for ever.
const (
	restartMax    = 3
	restartWindow = 10 * time.Minute
)

// stallTick bounds the period of the stall watch.
const stallTick = 15 * time.Second

// watchdog is the host's watch over the harness the conversation runs on,
// owned by the owner goroutine; see the comment at the top of the file.
// Its times are the monotonic clock's, never Options.Now, which stamps
// the record.
type watchdog struct {
	tick     *time.Ticker // runs while the conversation works; nil otherwise
	heard    time.Time    // when the harness last sent an event or a frame
	frames   int64        // the frames its driver had counted then
	retrying time.Time    // when the harness began to retry; zero while it does not
	shown    string       // the code of the warning that stands, "" for none

	stopT *time.Timer // the wait of an interrupt; nil when none runs
	stuck bool        // the wait passed with the turn running: the next interrupt ends the harness

	restarts []time.Time // the automatic restarts within restartWindow
}

// frameCount returns the frames the driver of s has read, known and
// unknown, and false for a session that does not count them.
func frameCount(s harness.Session) (int64, bool) {
	fc, ok := s.(interface{ Frames() harness.FrameCounts })
	if !ok {
		return 0, false
	}
	c := fc.Frames()
	return c.Known + c.Unknown, true
}

// stopWatch stops the timers of the watch, as the owner ends.
func (w *watchdog) stopWatch() {
	if w.tick != nil {
		w.tick.Stop()
		w.tick = nil
	}
	if w.stopT != nil {
		w.stopT.Stop()
		w.stopT = nil
	}
}

// heard notes an event of the live the conversation runs on: the harness
// sent something, and maybe began or ended a retry. A warning that no
// longer holds is cleared at once.
func (h *Host) heard(ev harness.Event) {
	w := &h.watch
	now := time.Now()
	w.heard = now
	switch {
	case ev.Notice != nil && ev.Notice.Code == harness.NoticeRetry,
		ev.Status != nil && ev.Status.State == harness.StatusRetrying:
		if w.retrying.IsZero() {
			w.retrying = now
		}
	case ev.Status != nil, ev.Item != nil, ev.Delta != nil, ev.Turn != nil:
		w.retrying = time.Time{}
	}
	if w.shown != "" {
		h.checkStall(now)
	}
}

// watchStatus starts the stall watch when the conversation has begun to
// work and stops it, clearing its warning, when it no longer does; and
// once no turn runs it ends the wait of an interrupt and its offer. It
// runs at every updateStatus, and changes nothing while neither changed.
func (h *Host) watchStatus() {
	w := &h.watch
	working := h.st.Status == conv.Working
	switch {
	case working && w.tick == nil:
		w.heard, w.retrying = time.Now(), time.Time{}
		if h.cur != nil && h.cur.session() != nil {
			w.frames, _ = frameCount(h.cur.session())
		}
		w.tick = time.NewTicker(h.stallPeriod())
	case !working && w.tick != nil:
		w.tick.Stop()
		w.tick = nil
		w.retrying = time.Time{}
		h.checkStall(time.Now())
	}
	if !h.turnRuns() {
		if w.stopT != nil {
			w.stopT.Stop()
			w.stopT = nil
		}
		w.stuck = false
	}
}

// stallPeriod is the period of the stall watch: a tenth of the shorter
// threshold, at most stallTick and at least a millisecond.
func (h *Host) stallPeriod() time.Duration {
	return min(max(min(h.stallAfter, h.retryStallAfter)/10, time.Millisecond), stallTick)
}

// stallTicked is a tick of the stall watch: the frames the driver counted
// since the last tick count as heard, and the warnings are looked at.
func (h *Host) stallTicked() {
	now := time.Now()
	if s := h.cur.session(); s != nil {
		if n, ok := frameCount(s); ok && n != h.watch.frames {
			h.watch.frames, h.watch.heard = n, now
		}
	}
	h.checkStall(now)
}

// checkStall works out the warning that should stand now, and tells the
// views of a change: the warning that stood cleared, the new one shown.
func (h *Host) checkStall(now time.Time) {
	w := &h.watch
	want := ""
	if w.tick != nil {
		switch {
		case !w.retrying.IsZero():
			if now.Sub(w.retrying) >= h.retryStallAfter {
				want = harness.NoticeRetryStalled
			}
		case now.Sub(w.heard) >= h.stallAfter:
			want = harness.NoticeStalled
		}
	}
	if want == w.shown {
		return
	}
	if w.shown != "" {
		h.hostNotice(harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeStallCleared})
	}
	w.shown = want
	switch want {
	case harness.NoticeStalled:
		h.logf("the %s of %s has sent nothing for %v", h.cur.name, h.id, h.stallAfter)
		h.hostNotice(harness.Notice{Level: harness.NoticeWarn, Code: want, Text: h.stallAfter.String()})
	case harness.NoticeRetryStalled:
		h.logf("the %s of %s has retried for %v", h.cur.name, h.id, h.retryStallAfter)
		h.hostNotice(harness.Notice{Level: harness.NoticeWarn, Code: want, Text: h.retryStallAfter.String()})
	}
}

// hostNotice folds a notice of the host's own about the harness into the
// state and passes it on to the views, as an event of the harness.
func (h *Host) hostNotice(n harness.Notice) {
	ev := harness.Event{Kind: harness.KindNotice, Notice: &n, At: h.now()}
	h.st.Apply(ev)
	h.emit(conv.Event{Kind: conv.KindHarness, Harness: &ev})
}

// turnRuns reports whether a turn runs or is about to start: what an
// interrupt stops.
func (h *Host) turnRuns() bool { return len(h.running) > 0 || h.awaitTurn }

// askStop is the owner's part of an interrupt before it reaches the
// harness. It reports whether the interrupt is to end the harness instead
// (the wait of an earlier one passed with the turn running), and starts
// the wait of InterruptWait otherwise when a turn runs and none waits.
func (h *Host) askStop() (end bool) {
	w := &h.watch
	if !h.turnRuns() {
		return false
	}
	if w.stuck {
		return true
	}
	if w.stopT == nil {
		w.stopT = time.NewTimer(h.interruptWait)
	}
	return false
}

// markStuck ends the wait of an interrupt: when the turn still runs, the
// next interrupt ends the harness, and the views are told so. It reports
// whether the interrupt has settled either way, the turn ended or the
// offer made.
func (h *Host) markStuck() bool {
	w := &h.watch
	if w.stopT != nil {
		w.stopT.Stop()
		w.stopT = nil
	}
	if !h.turnRuns() {
		return true
	}
	if !w.stuck {
		w.stuck = true
		h.logf("the %s of %s did not stop within %v of an interrupt", h.cur.name, h.id, h.interruptWait)
		h.hostNotice(harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeStuck, Text: h.interruptWait.String()})
	}
	return true
}

// endStuck ends the harness that did not stop after an interrupt, as the
// interrupt that came after the offer asks. The messages its driver
// holds are taken back first, for the harness started again, unless
// cancelQueued drops them as an interrupt does. The end of its events
// then starts it again (liveEnded, restart). A turn that ended meanwhile
// leaves the harness alone.
func (h *Host) endStuck(ctx context.Context, cancelQueued bool) error {
	var l *live
	if err := h.do(ctx, func() {
		if !h.watch.stuck || !h.turnRuns() || h.cur.ended || h.cur.killed {
			return
		}
		l = h.cur
		l.killed = true
		h.watch.stuck = false
	}); err != nil {
		return err
	}
	if l == nil {
		return nil
	}
	if cancelQueued {
		h.dropQueue()
	} else if err := h.withdraw(l); err != nil {
		h.logf("taking the queue of %s back before ending its %s: %v", h.id, l.name, err)
	}
	h.logf("ending the %s of %s, which did not stop after an interrupt", l.name, h.id)
	var err error
	sess := l.session()
	if k, ok := sess.(harness.Killer); ok {
		err = k.Kill()
	} else if p := l.sp.process(); p != nil {
		err = p.Kill()
	} else {
		err = sess.Close()
	}
	if err != nil && !errors.Is(err, harness.ErrClosed) {
		h.logf("ending the %s of %s: %v", l.name, h.id, err)
	}
	return nil
}

// dropQueue drops the messages the views see queued and those a switch
// took back from the driver, which are the queue's too: the host's part
// of an interrupt that cancels the queue, the driver dropping its own.
func (h *Host) dropQueue() {
	h.do(context.Background(), func() {
		for _, m := range h.taken {
			h.turns.drop(m.seg, m.Ref, harness.TurnInterrupted, "")
		}
		h.taken = nil
		if len(h.st.Queue) > 0 {
			h.st.Queue = nil
			h.emitQueue()
			h.updateStatus()
		}
	})
}

// isExited reports whether n is a driver's notice of a harness that
// exited unexpectedly.
func isExited(n *harness.Notice) bool {
	return n.Level == harness.NoticeError && (n.Code == claude.NoticeExited || n.Code == codex.NoticeExited)
}

// exitEvent looks at an event of l for its end: the exited notice of a
// crash marks l crashed, and of a live the host ended itself the notice is
// dropped (reported is false) and a turn the exit cut short ends
// interrupted, as the user asked.
func (h *Host) exitEvent(l *live, ev *harness.Event) (reported bool) {
	switch {
	case ev.Notice != nil && isExited(ev.Notice):
		if l.killed {
			return false
		}
		l.crashed, l.exitText = true, ev.Notice.Text
	case ev.Turn != nil && ev.Turn.Exited && l.killed:
		t := *ev.Turn
		t.Status, t.Err, t.Class, t.Exited = harness.TurnInterrupted, "", harness.ErrOther, false
		ev.Turn = &t
	}
	return true
}

// restartable reports whether the harness of l, whose events have ended,
// is started again rather than the host stopped: the host ended it, or it
// crashed and the bound of automatic restarts allows one more, which is
// counted. Never during the stop sequence or a switch, which handle the
// end of a harness themselves.
func (h *Host) restartable(l *live) bool {
	if h.ended || h.isStopping() || h.sw != nil || !l.killed && !l.crashed {
		return false
	}
	if l.killed {
		return true
	}
	now := time.Now()
	w := &h.watch
	w.restarts = slices.DeleteFunc(w.restarts, func(t time.Time) bool { return now.Sub(t) >= restartWindow })
	if len(w.restarts) >= restartMax {
		h.logf("the %s of %s exited unexpectedly again, after %d restarts within %v: not starting it again", l.name, h.id, restartMax, restartWindow)
		return false
	}
	w.restarts = append(w.restarts, now)
	return true
}

// restart starts the harness of l again, l's events having ended: the
// turns it left running end (interrupted when the host ended it, cut short
// by the exit otherwise) and its open requests with them, every call waits
// from now on as for a switch, and runRestart does the rest off the owner
// goroutine.
func (h *Host) restart(l *live) {
	for _, id := range slices.Sorted(maps.Keys(h.running)) {
		t := harness.Turn{ID: id, Ref: h.turns.refOf(l.seg, id), Phase: harness.TurnEnded, Status: harness.TurnInterrupted}
		if !l.killed {
			t.Status, t.Exited = harness.TurnFailed, true
		}
		h.apply(l, harness.Event{Kind: harness.KindTurn, Turn: &t, At: h.now()})
	}
	for _, r := range slices.Clone(h.st.Requests) {
		h.apply(l, harness.Event{Kind: harness.KindResolved, Resolved: &harness.Resolved{ID: r.ID}, At: h.now()})
	}
	n := harness.Notice{Level: harness.NoticeInfo, Code: harness.NoticeRestarted}
	if l.killed {
		h.logf("starting the %s of %s again, which was ended after an interrupt", l.name, h.id)
	} else {
		n = harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeResumed, Text: l.exitText}
		h.logf("the %s of %s exited unexpectedly (%s): starting it again", l.name, h.id, l.exitText)
	}
	sw := &switching{done: make(chan struct{}), swapping: true, restart: true}
	h.sw = sw
	h.mu.Lock()
	h.switchDone = sw.done
	h.mu.Unlock()
	h.checkIdle()
	go h.runRestart(l, sw, n)
}

// runRestart closes the session of old, whose harness has ended, and
// starts its harness again in a segment of its own: resuming the session
// the conversation's record says it would resume, or, when that start
// fails, a new session with the conversation's items carried. The views
// get n once it runs, with how the old harness ended when its process
// says. When no harness starts, the host stops. The messages taken back
// from the old driver go to the new one, as after a switch. A new harness
// that has ended already by the end of all this, as one that crashes at
// once does, is looked at then, and maybe started again in turn.
func (h *Host) runRestart(old *live, sw *switching, n harness.Notice) {
	defer func() {
		h.do(context.Background(), func() {
			h.sw = nil
			h.checkIdle()
			if c := h.cur; c != old && c.ended && !c.retired.Load() {
				if h.restartable(c) {
					h.restart(c)
				} else {
					h.Stop()
				}
			}
		})
		h.mu.Lock()
		if h.switchDone == sw.done {
			h.switchDone = nil
		}
		h.mu.Unlock()
		close(sw.done)
	}()
	h.closeSession(old)
	if p := old.sp.process(); p != nil && n.Code == harness.NoticeResumed {
		select {
		case <-p.Exited():
			var ee *harness.ExitError
			if errors.As(p.Wait(), &ee) {
				e := *ee
				n.Exit = &e
			}
		default:
		}
	}
	old.cancel()
	h.dropLive(old)

	var rec store.Record
	var effort string
	if err := h.do(context.Background(), func() {
		turns := h.rec.Turns
		h.rec.Segments[old.seg].ToTurn = &turns
		h.writeRecord()
		rec = cloneRecord(&h.rec)
		effort = h.st.Session.Effort
	}); err != nil {
		return
	}
	lr := h.readLog()
	c := h.carryPinned(&rec, lr, old.name)
	opts := harness.Options{Cwd: rec.Cwd, Model: c.model, Effort: effort}
	c.options(&opts)
	l, err := h.startLive(old.name, opts)
	if err != nil && c.resume != "" && !h.isStopping() {
		h.logf("resuming the %s session %s of %s: %v; starting a new session with the conversation carried", old.name, c.resume, h.id, err)
		fresh := cloneRecord(&rec)
		for i := range fresh.Segments {
			if fresh.Segments[i].Harness == old.name {
				fresh.Segments[i].Stale = true
			}
		}
		c = carryFor(&fresh, lr, old.name, h.carried)
		opts = harness.Options{Cwd: rec.Cwd, Model: c.model, Effort: effort}
		c.options(&opts)
		l, err = h.startLive(old.name, opts)
	}
	if err != nil {
		if !h.isStopping() {
			h.logf("starting %s again for %s: %v; the conversation ends", old.name, h.id, err)
			h.Stop()
		}
		return
	}
	if err := h.begin(l, c.model, nil, &n, nil); err != nil {
		return
	}
	h.redeliver(l, "the harness started again")
}
