package tui

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// What the user does shows at once, before the conversation has said that
// it happened. A call into it may take long: a message that starts a turn
// waits for the snapshot of its worktree (up to two seconds,
// host/turnbase.go) and then for the harness to report it, a rewind for a
// new session of the harness, and any call for the ones made before it
// (Model.call). The view shows what the call is expected to do from the key
// on, and takes it back should the call fail:
//
//   - A message sent is an echo: at the end of the transcript when nothing
//     ran, its mark muted until the harness has the message, else among the
//     queued messages above the composer. The status bar says working.
//   - An answered card goes, and the next request's comes in its place; it
//     comes back as it was when the answer fails (Model.answered).
//   - A queued message taken back (alt+e, alt+x) or dropped (a second
//     ctrl+c) leaves the list (Model.unqueuing, echo.hidden).
//   - A first ctrl+c has the status bar say interrupting until the turn has
//     ended (Model.interrupting).
//   - /title and /model show the new title, model and effort (guess).
//   - A rewind cuts the transcript and puts the message into the composer
//     (rewindCut, rewind.go); an agent asked to stop says stopping
//     (agentstop.go); a conversation archived or deleted in the picker
//     leaves its list (picker.go, pickpreview.go).
//
// None of it is put into Model.st, which holds what the host said and
// nothing else, so that a resync, which replaces it, neither loses nor
// doubles anything. A switch of harness and a fork are not shown ahead:
// the first may wait for a whole turn, and says that it does, and the
// second ends the view.
//
// An echo stands until what it stands for has come: the user item of the
// message, or its entry in the host's queue. Send returns the message's
// ref, but the events of the message mostly come before Send returns, so
// it is told by its text too: the oldest echo of the text of a user item,
// or of a queued message, the view did not hold before. That is a guess,
// since another view may have sent the same text: the echo is taken then,
// not shown but kept, until its send returns the ref that settles whether
// the message was its own (echoSent). An echo whose message comes as
// neither goes with the end of its turn, with a notice of the driver that
// names it (it was dropped, or refused), or once the conversation has been idle for echoIdle after its
// send returned. A send that fails takes its echo away, and its message
// goes back into the composer (putBack); one that has not started can
// still be taken back for good (echo.gate).

// guessLife is how long a guess outlives its call: the event that says
// what the call did is on its way by then, but the frame that takes it in
// may come after the call's return. Past it the view shows what the host
// says, which may be another value than the one asked for: a title cut, an
// alias of the model in use.
const guessLife = 500 * time.Millisecond

// echoIdle is how long the conversation is idle, after the send of an echo
// has returned, until the echo goes: nothing of its message comes any more.
// An idle on its way as the message was sent, before the turn it starts,
// is shorter.
const echoIdle = 2 * time.Second

// queueCutMin is the length from which the text of a queued message may be
// one the wire cut (wire.QueueTextMax and its share of a message), which
// then tells its echo by its start.
const queueCutMin = 1 << 10

// echo is a message of this view on its way to the harness.
type echo struct {
	send   uint64       // its number among the view's sends
	item   harness.Item // the user item it stands for, of an id of its own
	label  string       // its text in the list of the queued messages
	queued bool         // listed with the queued messages, not in the transcript
	held   *heldSends   // the batch behind a switch it is one of, nil for none
	epoch  uint64       // the turn events seen when it was sent (Model.turnEpoch)
	ref    harness.TurnRef
	sent   bool      // its send has returned, under ref
	idle   time.Time // since when the conversation is idle, once sent; zero when not
	hidden bool      // being taken back or dropped: not shown
	// taken says that a message of its text has come, which stands in its
	// place while the ref of its send is not known: by is that message's
	// ref, "" when it cannot be told, and inQueue that it is queued.
	taken, inQueue bool
	left           bool // queued, and out of the host's queue since: not shown
	by             harness.TurnRef
	// gate is decided once: the send has started (gateSent), or was
	// taken back before it did, and is never made (gateTaken).
	gate atomic.Int32
	// got is ref for the calls made after the send (unqueue): the send's
	// call writes it, and they read it once that call has returned.
	got harness.TurnRef
}

// shown reports whether the view shows the message as an echo.
func (e *echo) shown() bool { return !e.hidden && !e.taken && !e.left }

const (
	gateSent  = 1
	gateTaken = 2
)

// addEcho shows the message of send number send from now on: with the
// queued messages when queued is set, else in the transcript.
func (m *Model) addEcho(send uint64, text string, images []harness.Image, queued bool, held *heldSends) *echo {
	label := text
	if label == "" {
		label = m.comp.labels()
	}
	e := &echo{
		send: send, label: label, queued: queued, held: held, epoch: m.turnEpoch,
		item: harness.Item{
			ID: keyEcho + strconv.FormatUint(send, 10), Type: harness.ItemUser, State: harness.ItemDone,
			Text: text, Images: len(images), ImagePaths: harness.ImagePaths(images),
		},
	}
	m.echoes = append(m.echoes, e)
	m.syncEchoes()
	return e
}

// dropEchoes takes away the echoes that gone reports.
func (m *Model) dropEchoes(gone func(e *echo) bool) {
	n := len(m.echoes)
	m.echoes = slices.DeleteFunc(m.echoes, gone)
	if len(m.echoes) != n {
		m.dirty = true
	}
}

// syncEchoes shows the echoes of the transcript as they now are.
func (m *Model) syncEchoes() {
	var items []harness.Item
	for _, e := range m.echoes {
		if !e.queued && e.shown() {
			items = append(items, e.item)
		}
	}
	if m.tr.setEchoes(items) {
		m.keepLines()
		m.dirty = true
	}
}

// arrived finds the echo of a message that has come from the host, nil for
// none, and takes it away: the one sent under one of refs, else the oldest
// of its text whose send has started and whose ref does not say otherwise. by is the message's own ref,
// "" when it cannot be told, and queued says that it came into the queue.
// An echo found by its text alone is only taken (echo.taken). cut says that
// text may be the start of the message alone, as the wire cuts one.
func (m *Model) arrived(text string, cut, queued bool, by harness.TurnRef, refs ...harness.TurnRef) *echo {
	i := slices.IndexFunc(m.echoes, func(e *echo) bool {
		return e.ref != "" && slices.Contains(refs, e.ref) || e.taken && e.by != "" && slices.Contains(refs, e.by)
	})
	if i < 0 {
		got := strings.TrimSpace(text)
		i = slices.IndexFunc(m.echoes, func(e *echo) bool {
			sent := strings.TrimSpace(e.item.Text)
			return !e.taken && e.gate.Load() == gateSent && (e.ref == "" || by == "") && (sent == got || cut && got != "" && strings.HasPrefix(sent, got))
		})
	}
	if i < 0 {
		return nil
	}
	e := m.echoes[i]
	m.dirty = true
	if e.sent {
		m.echoes = slices.Delete(m.echoes, i, i+1)
	} else {
		e.taken, e.by, e.inQueue = true, by, queued
	}
	return e
}

// itemArrived is arrived for item it, which the view did not hold before.
func (m *Model) itemArrived(it harness.Item, cut bool) {
	if it.Type != harness.ItemUser || conv.IsNote(it) || len(m.echoes) == 0 {
		return
	}
	// A user item of Claude Code has its ref for an id; one of Codex is
	// told by the turn it is in.
	id := harness.TurnRef(it.ID)
	refs, by := []harness.TurnRef{id}, harness.TurnRef("")
	if it.Turn != "" && it.Turn == m.begun.ID && m.begun.Ref != "" {
		by = m.begun.Ref
		refs = append(refs, by)
	}
	if h, _, _ := sessionLook(&m.st); h == harness.Claude {
		by = id
	}
	if e := m.arrived(it.Text, cut, false, by, refs...); e != nil && !e.queued {
		m.rekeyRow(e.item.ID, it.ID)
	}
}

// rekeyRow has the row of key was, which is about to be the row now, keep
// what stands on it: the line cursor, the selection and the scroll.
func (m *Model) rekeyRow(was, now string) {
	for _, k := range []*string{&m.lines.key, &m.lines.akey} {
		if *k == was {
			*k = now
		}
	}
	m.scroll.Rekey(was, now)
	m.p.RekeySelection(was, now)
}

// queueArrived is arrived for the messages of queue that was did not hold.
// A message being taken back or dropped while its echo stood for it stays
// out of the list; one that has left the queue is no longer kept out.
func (m *Model) queueArrived(was, queue []conv.Queued) {
	holds := func(l []conv.Queued, ref harness.TurnRef) bool {
		return slices.ContainsFunc(l, func(q conv.Queued) bool { return q.Ref == ref })
	}
	for _, q := range queue {
		if holds(was, q.Ref) {
			continue
		}
		if e := m.arrived(q.Text, len(q.Text) >= queueCutMin, true, q.Ref, q.Ref); e != nil && e.hidden && !e.taken {
			m.hideQueued(q.Ref)
		}
	}
	for ref := range m.unqueuing {
		if !holds(queue, ref) {
			delete(m.unqueuing, ref)
		}
	}
}

// snapshotArrived is itemArrived and queueArrived for a snapshot that
// took the place of the state was.
func (m *Model) snapshotArrived(was *conv.State) {
	if len(m.echoes) > 0 {
		for _, it := range m.st.Items {
			if _, had := was.Find(it.ID); !had {
				m.itemArrived(it, m.st.Cut[it.ID])
			}
		}
	}
	m.queueArrived(was.Queue, m.st.Queue)
	// A message whose send has returned is in the queue of the snapshot,
	// taken after it, unless it has left the queue since: another view
	// took it back, or its turn has begun. Its text is kept until the
	// echo's end, should the harness exit before the message comes.
	for _, e := range m.echoes {
		if e.sent && e.queued {
			e.left, m.dirty = true, true
		}
	}
	if len(was.Segments) != len(m.st.Segments) || was.Session.ID != "" && was.Session.ID != m.st.Session.ID {
		m.forgetCards()
	}
	another := func(id string, c *card) bool {
		return slices.ContainsFunc(m.st.Requests, func(r harness.Request) bool { return r.ID == id && !reflect.DeepEqual(r, c.req) })
	}
	maps.DeleteFunc(m.answered, another)
	maps.DeleteFunc(m.aside, another)
	if m.card != nil && another(m.card.req.ID, m.card) {
		m.card.over = true
	}
	maps.DeleteFunc(m.agentsStopping, func(id string, _ time.Time) bool {
		it, ok := m.st.Find(id)
		return !ok || !m.agentStops(it)
	})
}

// forgetCards forgets the cards answered and those put aside: the harness
// that asked is gone, and the next one may give its requests the same ids.
func (m *Model) forgetCards() {
	clear(m.answered)
	clear(m.aside)
	if m.card != nil {
		m.card.over = true
	}
}

// echoSent takes the outcome of the send of an echo: a failure takes it
// away, and so does a message that has come already, or whose turn has
// ended, under the ref the send returned. An echo taken by a message that
// turns out to be another's shows again. A message whose turn the harness
// exited in before its send returned goes back into the composer with the
// others the exit cut short (recover.go).
func (m *Model) echoSent(msg doneMsg) {
	i := slices.IndexFunc(m.echoes, func(e *echo) bool { return e.send == msg.send })
	if i < 0 {
		return
	}
	e := m.echoes[i]
	e.ref, e.sent = msg.ref, true
	mine := e.taken && (e.by == "" || e.by == msg.ref)
	if msg.err != nil || msg.dropped || mine || m.refArrived(msg.ref, e.epoch) {
		m.echoes = slices.Delete(m.echoes, i, i+1)
		m.dirty = true
		if msg.err != nil || msg.dropped {
			return
		}
		if e.hidden && slices.ContainsFunc(m.st.Queue, func(q conv.Queued) bool { return q.Ref == msg.ref }) {
			m.hideQueued(msg.ref)
		}
		if !mine {
			m.cutLate(msg.ref, e)
		}
		return
	}
	if e.taken {
		e.taken, e.inQueue, e.by, m.dirty = false, false, "", true
	}
}

// refArrived reports whether the message of ref, sent after epoch turn
// events, has come from the host, or its turn has ended.
func (m *Model) refArrived(ref harness.TurnRef, epoch uint64) bool {
	if ref == "" {
		return false
	}
	if it, ok := m.st.Find(string(ref)); ok && it.Type == harness.ItemUser {
		return true
	}
	if m.begun.Ref == ref && slices.ContainsFunc(m.st.Items, func(it harness.Item) bool {
		return it.Type == harness.ItemUser && it.Turn == m.begun.ID
	}) {
		return true
	}
	return slices.ContainsFunc(m.st.Queue, func(q conv.Queued) bool { return q.Ref == ref }) ||
		slices.ContainsFunc(m.turnLog, func(t turnSeen) bool { return t.ended && t.ref == ref && t.epoch > epoch })
}

// settle follows a batch of events or the end of a call: an echo whose send
// has returned counts how long the conversation is idle (echoIdle). An
// interrupt is done once its turn does not run any more; one of a turn that
// was about to start, once that has ended (turnEnded), or has not come
// for echoIdle.
func (m *Model) settle() {
	idle := m.st.Status == conv.Idle && !m.turnRuns()
	for _, e := range m.echoes {
		switch {
		case !idle || !e.sent:
			e.idle = time.Time{}
		case e.idle.IsZero():
			e.idle = m.now()
		}
	}
	if !m.interrupting || !idle || m.pending > 0 || m.interrupts > 0 {
		m.interruptIdle = time.Time{}
	} else if m.interruptIdle.IsZero() {
		// The turn about to start as it was interrupted may still come.
		m.interruptIdle = m.now()
	}
	other := m.interruptOf != "" && m.st.Turn != "" && m.st.Turn != m.interruptOf
	if m.interrupting && (other || m.interruptOf != "" && !m.turnRuns()) {
		m.interrupting, m.dirty = false, true
	}
	m.syncEchoes()
}

// hiddenRef reports whether the queued message of ref is kept out of the
// list: it is being taken back or dropped, itself or by its echo.
func (m *Model) hiddenRef(ref harness.TurnRef) bool {
	return m.unqueuing[ref] || slices.ContainsFunc(m.echoes, func(e *echo) bool {
		return e.hidden && e.taken && e.inQueue && e.by == ref
	})
}

// hideQueued keeps the queued message of ref out of the list from now on.
func (m *Model) hideQueued(ref harness.TurnRef) {
	if m.unqueuing == nil {
		m.unqueuing = map[harness.TurnRef]bool{}
	}
	m.unqueuing[ref] = true
}

// leaveQueue takes the messages kept out of the list out of the queue the
// state holds too, as the host has: its event says the same, a frame later
// at the most.
func (m *Model) leaveQueue(gone func(ref harness.TurnRef) bool) {
	m.st.Queue = slices.DeleteFunc(slices.Clone(m.st.Queue), func(q conv.Queued) bool { return gone(q.Ref) })
}

// hideQueue is a second ctrl+c: every message queued now leaves the list,
// and those held behind a switch, which are never sent, for good.
func (m *Model) hideQueue(held *heldSends) {
	for _, q := range m.st.Queue {
		m.hideQueued(q.Ref)
	}
	m.dropEchoes(func(e *echo) bool { return held != nil && e.held == held })
	for _, e := range m.echoes {
		e.hidden = e.hidden || e.queued
	}
}

// queueDropped takes the outcome of the interrupt that dropped the queue:
// the messages it hid are gone, or, when it failed, listed again.
func (m *Model) queueDropped(err error) {
	if err == nil {
		m.leaveQueue(m.hiddenRef)
		m.dropEchoes(func(e *echo) bool { return e.hidden })
	}
	clear(m.unqueuing)
	for _, e := range m.echoes {
		e.hidden = false
	}
}

// queueShown are the queued messages as the view shows them: the host's
// queue without those being taken back or dropped, then the messages on
// their way to it.
func (m *Model) queueShown() []conv.Queued {
	var out []conv.Queued
	for _, q := range m.st.Queue {
		if !m.hiddenRef(q.Ref) {
			out = append(out, q)
		}
	}
	for _, e := range m.echoes {
		if e.queued && e.shown() {
			out = append(out, conv.Queued{Ref: e.ref, Text: e.label})
		}
	}
	return out
}

// openRequests are the requests that wait for an answer: those of the
// state this view has not answered.
func (m *Model) openRequests() []harness.Request {
	if len(m.answered) == 0 {
		return m.st.Requests
	}
	return slices.DeleteFunc(slices.Clone(m.st.Requests), func(r harness.Request) bool { return m.answered[r.ID] != nil })
}

// guess is a value of the state a call is about to change, shown in place
// of the one the state holds for as long as the state holds that one.
type guess struct {
	n         uint64    // the number of its call among the view's guesses; 0 for none
	want, was string    // the value asked for, and the state's when it was
	until     time.Time // when it ends, once its call has returned (guessLife)
}

// over is the value to show for now, the state's.
func (g guess) over(now string) string {
	if g.n != 0 && now == g.was {
		return g.want
	}
	return now
}

// guesses are the values shown ahead of the calls that set them, by the
// number of the last one.
type guesses struct {
	n                    uint64
	title, model, effort guess
}

func (g *guesses) all() []*guess { return []*guess{&g.title, &g.model, &g.effort} }

// guessTitle shows title as the conversation's until its call, whose
// number it returns, has set it.
func (m *Model) guessTitle(title string) uint64 {
	m.guess.n++
	m.guess.title = guess{n: m.guess.n, want: title, was: m.st.Title}
	m.dirty = true
	return m.guess.n
}

// guessModel shows model and effort, "" for one left as it is, as the
// session's until their call, whose number it returns, has set them.
func (m *Model) guessModel(model, effort string) uint64 {
	_, wasModel, wasEffort := sessionLook(&m.st)
	m.guess.n++
	if model != "" {
		m.guess.model = guess{n: m.guess.n, want: model, was: wasModel}
	}
	if effort != "" {
		m.guess.effort = guess{n: m.guess.n, want: effort, was: wasEffort}
	}
	m.dirty = true
	return m.guess.n
}

// guessDone takes the end of the call of guess n: a failure takes the
// guess back at once, a success leaves it guessLife.
func (m *Model) guessDone(n uint64, err error) {
	for _, g := range m.guess.all() {
		switch {
		case n == 0 || g.n != n:
		case err != nil:
			*g, m.dirty = guess{}, true
		default:
			g.until = m.now().Add(guessLife)
		}
	}
}

// guessesLeave reports whether a guess, or an echo, waits for its end,
// which the tick has to run for; expireGuesses ends those whose time is up
// at now, and reports whether any did.
func (m *Model) guessesLeave() bool {
	return !m.rewinding.until.IsZero() || !m.interruptIdle.IsZero() || slices.ContainsFunc(m.echoes, func(e *echo) bool { return !e.idle.IsZero() }) || slices.ContainsFunc(m.guess.all(), func(g *guess) bool { return !g.until.IsZero() })
}

func (m *Model) expireGuesses(now time.Time) bool {
	any := false
	for _, g := range m.guess.all() {
		if !g.until.IsZero() && !now.Before(g.until) {
			*g, any = guess{}, true
		}
	}
	if !m.interruptIdle.IsZero() && now.Sub(m.interruptIdle) >= echoIdle {
		m.interrupting, m.interruptIdle, any = false, time.Time{}, true
	}
	if n := len(m.echoes); n > 0 {
		m.dropEchoes(func(e *echo) bool { return !e.idle.IsZero() && now.Sub(e.idle) >= echoIdle })
		if len(m.echoes) != n {
			m.syncEchoes()
			any = true
		}
	}
	if !m.rewinding.until.IsZero() && !now.Before(m.rewinding.until) {
		m.endCut()
		any = true
	}
	return any
}

// titleShown is the conversation's title as the view shows it.
func (m *Model) titleShown() string { return m.guess.title.over(m.st.Title) }

// shown is the state as the status bar shows it: with the queue, the model
// and the effort shown ahead of the host.
func (m *Model) shown() *conv.State {
	s := m.st
	s.Queue = m.queueShown()
	h, model, effort := sessionLook(&m.st)
	s.Harness = h
	s.Session.Harness, s.Session.Model, s.Session.Effort = h, m.guess.model.over(model), m.guess.effort.over(effort)
	return &s
}

// rewindCut is a rewind on its way: the message it goes back to before,
// whose turn is not shown any more nor what came after it, its text when it
// was put into the composer, and where the keys were, for a rewind that
// fails.
type rewindCut struct {
	item, text string
	draft      string    // what the composer held then, the text put in included
	moved      bool      // the user pressed a key or the mouse since
	until      time.Time // when it ends, once its call has returned (guessLife)

	lines  lineMode
	normal bool
	find   *search
	mq     *markQuery
	top    string // the row at the top and its line; "" while following
	line   int
}

// startCut hides the transcript from the turn of the message it on, and
// puts its text into an empty composer, in insert mode.
func (m *Model) startCut(it harness.Item) {
	r := rewindCut{item: it.ID, lines: m.lines, normal: m.vim.normal, find: m.find, mq: m.tr.mq}
	if !m.scroll.Following() {
		r.top, r.line = m.scroll.Top()
	}
	m.toComposer(true)
	if m.comp.Empty() && it.Text != "" && !conv.IsNote(it) {
		m.comp.Replace(it.Text)
		r.text = m.comp.s
	}
	r.draft = m.comp.s
	m.rewinding = r
	m.tr.setCut(cutFrom(m.st.Items, it, m.st.Turn))
	m.dirty = true
}

// cutFrom is where a rewind to before the message it cuts items, as the
// host does (planCut): the message's whole turn goes, from its first
// message on, and all that came after the turn began. It returns the
// turns that go and the first item from which on nothing stays, "" for
// none. A message
// steered in early stands among the items of the turns before its own,
// which stay, but for one the running turn took, the last to begin: its
// turn began at the first item of it that is no message,
// or at the messages right before that one. running is the turn that runs;
// one of messages alone so far has nothing after it.
func cutFrom(items []harness.Item, it harness.Item, running string) (turns map[string]bool, from string) {
	if it.Turn == "" {
		return nil, it.ID
	}
	mine := func(o harness.Item) bool { return o.Turn == it.Turn }
	at := slices.IndexFunc(items, func(o harness.Item) bool { return mine(o) && o.Type != harness.ItemUser })
	switch {
	case at >= 0:
	case it.Turn == running:
		return map[string]bool{it.Turn: true}, ""
	default:
		// Its last message is the nearest to where it began.
		for i, o := range items {
			if mine(o) {
				at = i
			}
		}
	}
	if at < 0 {
		return nil, it.ID
	}
	for at > 0 && mine(items[at-1]) {
		at--
	}
	turns = map[string]bool{}
	for _, o := range items[at:] {
		if o.Turn != "" {
			turns[o.Turn] = true
		}
	}
	if running != "" {
		turns[running] = true
	}
	return turns, items[at].ID
}

// endCut ends the cut that stands: the host has cut the conversation, or
// has not.
func (m *Model) endCut() {
	if m.rewinding.item == "" {
		return
	}
	m.rewinding = rewindCut{}
	m.tr.setCut(nil, "")
	m.keepLines()
	m.dirty = true
}

// cutHeld ends the cut once the message it goes back to before has left
// the conversation: the state holds the host's own cut.
func (m *Model) cutHeld() {
	if _, ok := m.st.Find(m.rewinding.item); !ok {
		m.endCut()
	}
}

// cutDone takes the end of the call of the rewind to before item. A
// failure shows what it hid again and takes the text it put into the
// composer back, unless it was edited. The transcript has the keys again,
// where they were, unless the user did anything meanwhile.
func (m *Model) cutDone(item string, err error) {
	r := m.rewinding
	if r.item != item || item == "" {
		return
	}
	if err == nil {
		m.rewinding.until = m.now().Add(guessLife)
		return
	}
	still := !r.moved && m.comp.s == r.draft
	if r.text != "" && m.comp.s == r.text {
		m.comp.Reset()
	}
	m.endCut()
	if !still {
		return
	}
	if r.normal {
		m.toNormal()
	}
	m.lines, m.find = r.lines, r.find
	if m.tr.mq = r.mq; r.mq != nil {
		m.tr.bumpAll()
	}
	if r.top != "" {
		m.scroll.ScrollToLine(r.top, r.line)
	}
	// The rows are laid out before the row of the cursor is selected.
	m.render()
	m.keepLines()
	if m.lines.on {
		m.selectLines()
	}
	m.dirty = true
}
