package host

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// The turn ledger (section 7 of docs/ai-plan.md, "Turn semantics"): what
// became of the turn of every ref a Send returned, for ai.turn and the
// spawn tools that read it (conversation_status, conversation_wait). It
// belongs to the host, not to a live, so a switch of harness keeps it, and
// it is owned by the owner goroutine, which folds the harness's events in.
//
// Refs. A driver's ref names a message within its session only: the real
// drivers make uuids, but the fake drivers of the tests count from turn-1
// in every session. So the ledger knows a message by its segment and the
// driver's ref, and gives it a public ref, the one Send returns and
// ai.turn takes: the driver's ref, unless the ledger knows that ref as
// another message's already, when a suffix "~2", "~3" and so on makes it
// one the ledger does not know. A public ref names one message for as
// long as the ledger knows it; one the ledger has forgotten may come
// again, which only the counting refs of the fakes ever do.
//
// Outcomes. Every message maps to an outcome, which several messages may
// share:
//
//   - from the Send until its turn starts, an outcome of its own, working:
//     the message is queued, held by the driver or on its way;
//   - from the start of its turn, the turn's outcome, which the turn's id
//     names too, so that the turn's items find it;
//   - the Ref and Covers of a turn's end are the messages the turn
//     completed. A claude message steered into a running turn is in its
//     Covers and maps to the turn's outcome from then on: it shares the
//     turn's result. A claude turn that ends without its Ref did not
//     complete the message it started for, which claude runs later: that
//     message goes back to working until a turn of its own, and the
//     turn's result goes to Covers alone;
//   - a message a switch took back from the outgoing harness and handed to
//     the next one maps to the outcome of its new ref there, and so does
//     every public ref that mapped to it before, however often it is
//     handed over.
//
// An outcome's final message is the harness's own final text when the
// turn's end carries one (claude's result.result), else the turn's last
// agent item of phase final; either is cut to wire.FinalMax. Its usage is
// the last usage event during it; its requests those that opened while it
// ran and are not resolved yet. Usage and requests carry no turn: they go
// to the turn that runs, the one started last and not ended. Items carry
// their turn's id.
//
// A turn that the driver ended because its harness exited (Turn.Exited)
// is cut short, not ended: the harness never completed it. So is every
// turn that had not ended when its segment, or the host, ended.
//
// Bounds. The ledger keeps the newest ledgerMax public refs. A message
// older than those is forgotten once its outcome has ended, and an
// outcome with it once it has no message left: until then both stay, so
// that a turn's result is whole when it ends and goes into the record.
// The messages kept beyond ledgerMax are those whose turn has not ended,
// which the end of their segment ends.

// ledgerMax bounds the public refs the ledger keeps.
const ledgerMax = 256

// requestsMax bounds the waiting requests an outcome keeps; only the first
// is reported, and a harness opens one or two at a time.
const requestsMax = 64

// refShown bounds the bytes of a ref an error names.
const refShown = 128

// ErrNoTurn is the error of ai.turn for a ref the host does not keep, or
// for the latest turn of a conversation that has had none.
var ErrNoTurn = errors.New("host: no turn of that ref")

// turnPhase is where an outcome of the ledger is.
type turnPhase int

const (
	turnSent    turnPhase = iota // sent, queued or held; its turn has not started
	turnRunning                  // its turn runs
	turnDone                     // its turn ended; status says how
	turnCut                      // the harness ended before its turn did
)

// recordSeg is the segment of a message read from the record: no session
// that runs gives refs of it.
const recordSeg = -1

// segRef names a message by the segment whose session gave it its
// driver's ref, and that ref.
type segRef struct {
	seg int
	ref harness.TurnRef
}

// turnMsg is a message of the ledger.
type turnMsg struct {
	seq  int             // the order the ledger learned of its messages in
	key  segRef          // ref "" for a turn no message started, and for the record's
	pub  harness.TurnRef // its public ref
	out  *turnOut
	kept bool // pub is among the newest ledgerMax, in order
	gone bool // forgotten: no lookup finds it any more
}

// turnOut is the outcome of a turn, or of a message whose turn has not
// started.
type turnOut struct {
	seg   int    // the segment whose session runs it; recordSeg for the record's
	id    string // the harness's id of the turn, once it started
	phase turnPhase

	status   harness.TurnStatus
	err      string
	final    string
	finalCut bool
	usage    *harness.Usage
	requests []waiting  // in the order they opened
	msgs     []*turnMsg // the messages that map to it, known or forgotten

	// withdrawn is set for a message that was taken back or dropped before
	// its turn started: it is no turn the conversation had (latest).
	withdrawn bool
}

// waiting is a request that waits during a turn, cut as ai.turn reports it.
type waiting struct {
	id string
	p  wire.Pending
}

// pending is r as ai.turn reports it, with the id and the token to answer
// it by.
func pending(r harness.Request) wire.Pending {
	p := wire.CutPending(r)
	p.Request, p.Token = r.ID, r.Token
	return p
}

// turnKey names a turn by its segment and the harness's id of it.
type turnKey struct {
	seg int
	id  string
}

// ledger maps refs to the outcomes of their turns; see the comment above.
type ledger struct {
	byRef map[harness.TurnRef]*turnMsg // the known messages by public ref
	byKey map[segRef]*turnMsg          // the known messages by segment and driver's ref
	order []harness.TurnRef            // the kept public refs, oldest first
	byID  map[turnKey]*turnOut
	live  map[*turnOut]bool // the outcomes whose turn has not ended
	cur   *turnOut          // the turn that runs, the one started last
	reqs  map[string]*turnOut
	last  *turnOut // the outcome the record's LastTurn was made from
	seq   int
}

func newLedger() *ledger {
	return &ledger{
		byRef: map[harness.TurnRef]*turnMsg{}, byKey: map[segRef]*turnMsg{}, byID: map[turnKey]*turnOut{},
		live: map[*turnOut]bool{}, reqs: map[string]*turnOut{},
	}
}

// mint returns a public ref for a message whose driver's ref is base:
// base itself unless a known message has it. The loop ends within as many
// rounds as there are known messages.
func (lg *ledger) mint(base harness.TurnRef) harness.TurnRef {
	if lg.byRef[base] == nil {
		return base
	}
	for n := 2; ; n++ {
		if p := harness.TurnRef(fmt.Sprintf("%s~%d", base, n)); lg.byRef[p] == nil {
			return p
		}
	}
}

// newOut returns a new outcome of segment seg, whose turn has not started.
func (lg *ledger) newOut(seg int) *turnOut {
	o := &turnOut{seg: seg}
	lg.live[o] = true
	return o
}

// add makes a new message of key, with a public ref minted from base, map
// to o, keeps that ref as the newest, and lets go of the oldest beyond
// ledgerMax.
func (lg *ledger) add(key segRef, base harness.TurnRef, o *turnOut) *turnMsg {
	lg.seq++
	m := &turnMsg{seq: lg.seq, key: key, pub: lg.mint(base), out: o, kept: true}
	o.msgs = append(o.msgs, m)
	lg.byRef[m.pub] = m
	if key.ref != "" {
		lg.byKey[key] = m
	}
	lg.order = append(lg.order, m.pub)
	for len(lg.order) > ledgerMax {
		old := lg.byRef[lg.order[0]]
		lg.order = lg.order[1:]
		if old == nil {
			continue
		}
		old.kept = false
		if !lg.live[old.out] {
			lg.forget(old)
		}
	}
	return m
}

// forget drops m from every lookup, and its outcome once none of its
// messages is known.
func (lg *ledger) forget(m *turnMsg) {
	m.gone = true
	if lg.byRef[m.pub] == m {
		delete(lg.byRef, m.pub)
	}
	if lg.byKey[m.key] == m {
		delete(lg.byKey, m.key)
	}
	if !slices.ContainsFunc(m.out.msgs, func(x *turnMsg) bool { return !x.gone }) {
		lg.dropOut(m.out)
	}
}

// dropOut drops o from every lookup.
func (lg *ledger) dropOut(o *turnOut) {
	if o.id != "" && lg.byID[turnKey{o.seg, o.id}] == o {
		delete(lg.byID, turnKey{o.seg, o.id})
	}
	lg.clearRequests(o)
	delete(lg.live, o)
	if lg.cur == o {
		lg.cur = nil
	}
}

// clearRequests drops the requests that wait during o.
func (lg *ledger) clearRequests(o *turnOut) {
	for _, w := range o.requests {
		if lg.reqs[w.id] == o {
			delete(lg.reqs, w.id)
		}
	}
	o.requests = nil
}

// end ends o in phase, turnDone or turnCut, with status and err, and
// forgets its messages that are no longer kept.
func (lg *ledger) end(o *turnOut, phase turnPhase, status harness.TurnStatus, err string) {
	o.phase, o.status, o.err, o.withdrawn = phase, status, err, false
	lg.clearRequests(o)
	delete(lg.live, o)
	if lg.cur == o {
		lg.cur = nil
	}
	lg.settle(o)
}

// settle forgets the messages of o, which has ended, that are no longer
// kept.
func (lg *ledger) settle(o *turnOut) {
	for _, m := range slices.Clone(o.msgs) {
		if !m.kept && !m.gone {
			lg.forget(m)
		}
	}
}

// move makes every message of from map to to, and drops from, an outcome
// whose turn has not started.
func (lg *ledger) move(from, to *turnOut) {
	if from == to {
		return
	}
	for _, m := range from.msgs {
		m.out = to
	}
	to.msgs = append(to.msgs, from.msgs...)
	from.msgs = nil
	lg.dropOut(from)
	if !lg.live[to] {
		lg.settle(to)
	}
}

// msg returns the known message of the driver's ref ref of segment seg,
// nil for none.
func (lg *ledger) msg(seg int, ref harness.TurnRef) *turnMsg {
	if ref == "" {
		return nil
	}
	return lg.byKey[segRef{seg, ref}]
}

// sent notes the ref a Send to the session of segment seg returned, and
// returns the message's public ref. Its turn may have started, or even
// ended, already: the events can come before the Send returns.
func (lg *ledger) sent(seg int, ref harness.TurnRef) harness.TurnRef {
	if ref == "" {
		return ""
	}
	if m := lg.msg(seg, ref); m != nil {
		return m.pub
	}
	return lg.add(segRef{seg, ref}, ref, lg.newOut(seg)).pub
}

// handoff notes that the message of the driver's ref was, of segment
// from, which a switch took back, reached the session of segment to
// under ref, and returns the message's public ref. Every public ref of
// the message's outcome follows it. It reports whether the outcome the
// record holds gained refs: the next harness may have run the message to
// its end before its Send returned.
func (lg *ledger) handoff(from int, was harness.TurnRef, to int, ref harness.TurnRef) (harness.TurnRef, bool) {
	mo := lg.msg(from, was)
	if mo == nil || ref == "" {
		return lg.sent(to, ref), false
	}
	mn := lg.msg(to, ref)
	switch {
	case mn == nil:
		// Nothing of the new ref has come yet: the message goes on under it.
		delete(lg.byKey, mo.key)
		mo.key = segRef{to, ref}
		lg.byKey[mo.key] = mo
		if mo.out.phase == turnSent {
			mo.out.seg = to
		}
		return mo.pub, false
	case mn.out != mo.out && mo.out.phase == turnSent:
		lg.move(mo.out, mn.out)
		return mo.pub, mn.out == lg.last
	}
	return mo.pub, false
}

// drop ends the message of the driver's ref ref of segment seg, whose turn
// will never start, with status and err. A message whose turn started is
// left alone. One the ledger does not know yet gets its outcome all the
// same: the driver may drop a message before the host has had its part
// of the Send, which then finds the outcome.
func (lg *ledger) drop(seg int, ref harness.TurnRef, status harness.TurnStatus, err string) {
	if ref == "" {
		return
	}
	m := lg.msg(seg, ref)
	if m == nil {
		m = lg.add(segRef{seg, ref}, ref, lg.newOut(seg))
	}
	if m.out.phase == turnSent {
		lg.end(m.out, turnDone, status, err)
		m.out.withdrawn = status == harness.TurnInterrupted
	}
}

// outOf returns the outcome of the turn t of segment seg: that of the
// message of its ref while it has not ended, else the turn's by its id,
// else that of the message of its ref. The message's comes first, since
// claude may cancel a message whose uuid named an earlier turn that did
// not complete it.
func (lg *ledger) outOf(seg int, t harness.Turn) *turnOut {
	m := lg.msg(seg, t.Ref)
	if m != nil && lg.live[m.out] {
		return m.out
	}
	if t.ID != "" {
		if o := lg.byID[turnKey{seg, t.ID}]; o != nil {
			return o
		}
	}
	if m != nil {
		return m.out
	}
	return nil
}

// adopt returns a new outcome for the turn t of segment seg, which the
// ledger has no outcome for, with a message of its ref, or of its id when
// no message started it; nil when it has neither.
func (lg *ledger) adopt(seg int, t harness.Turn) *turnOut {
	base := t.Ref
	if base == "" {
		base = harness.TurnRef(t.ID)
	}
	if base == "" {
		return nil
	}
	o := lg.newOut(seg)
	lg.add(segRef{seg, t.Ref}, base, o)
	return o
}

// refOf returns the driver's ref of a message that maps to the turn id of
// segment seg, "" when the ledger knows none: the Ref of an end of that
// turn that the host makes itself, so that the end completes the message
// (ended).
func (lg *ledger) refOf(seg int, id string) harness.TurnRef {
	o := lg.byID[turnKey{seg, id}]
	if o == nil {
		return ""
	}
	for _, m := range o.msgs {
		if m.key.seg == seg && m.key.ref != "" && !m.gone {
			return m.key.ref
		}
	}
	return ""
}

// hasMessage reports whether a message the driver gave a ref maps to o.
func (o *turnOut) hasMessage() bool {
	return slices.ContainsFunc(o.msgs, func(m *turnMsg) bool { return m.key.ref != "" && !m.gone })
}

// apply folds an event of the session of segment seg in. It returns the
// outcome of a turn that has just ended, for the record.
func (lg *ledger) apply(seg int, ev harness.Event) *turnOut {
	switch {
	case ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted:
		t := ev.Turn
		var o *turnOut
		if m := lg.msg(seg, t.Ref); m != nil && m.out.phase == turnSent {
			o = m.out
		} else if o = lg.adopt(seg, *t); o == nil {
			return nil
		}
		o.id, o.phase = t.ID, turnRunning
		if t.ID != "" {
			lg.byID[turnKey{seg, t.ID}] = o
		}
		lg.cur = o
	case ev.Turn != nil:
		return lg.ended(seg, *ev.Turn)
	case ev.Item != nil:
		it := ev.Item
		if it.Type != harness.ItemAgent || it.Phase != harness.PhaseFinal || it.State == harness.ItemRunning {
			return nil
		}
		o := lg.byID[turnKey{seg, it.Turn}]
		if o == nil || it.Turn == "" {
			o = lg.cur
		}
		if o != nil {
			o.final, o.finalCut = wire.CutFinal(it.Text)
		}
	case ev.Usage != nil:
		if lg.cur != nil {
			u := *ev.Usage
			if u.CostUSD != nil {
				c := *u.CostUSD
				u.CostUSD = &c
			}
			lg.cur.usage = &u
		}
	case ev.Request != nil:
		o := lg.cur
		if o == nil {
			return nil // the conversation's status says blocked; reply sees it
		}
		w := waiting{id: ev.Request.ID, p: pending(*ev.Request)}
		if i := slices.IndexFunc(o.requests, func(x waiting) bool { return x.id == w.id }); i >= 0 {
			o.requests[i] = w
		} else if len(o.requests) < requestsMax {
			o.requests = append(o.requests, w)
		}
		lg.reqs[w.id] = o
	case ev.Resolved != nil:
		if o := lg.reqs[ev.Resolved.ID]; o != nil {
			o.requests = slices.DeleteFunc(o.requests, func(x waiting) bool { return x.id == ev.Resolved.ID })
			delete(lg.reqs, ev.Resolved.ID)
		}
	case ev.Notice != nil && ev.Notice.Ref != "":
		// The driver dropped a message it held: its turn never starts.
		n := ev.Notice
		if n.Code == harness.NoticeDropped {
			lg.drop(seg, n.Ref, harness.TurnInterrupted, "")
		} else {
			lg.drop(seg, n.Ref, harness.TurnFailed, conv.CutText("the harness refused the message: "+n.Code+" "+n.Text, wire.TurnErrMax))
		}
	}
	return nil
}

// ended folds in the end of the turn t of segment seg and returns its
// outcome, nil when no message maps to it.
func (lg *ledger) ended(seg int, t harness.Turn) *turnOut {
	o := lg.outOf(seg, t)
	if o == nil {
		if o = lg.adopt(seg, t); o == nil {
			return nil
		}
		o.id = t.ID
	}
	if t.Ref == "" && o.hasMessage() {
		// The turn did not complete the message it started for: that
		// message waits for a turn of its own, and the turn's result is
		// its Covers' alone.
		r := &turnOut{seg: seg, id: t.ID, phase: turnRunning, final: o.final, finalCut: o.finalCut, usage: o.usage}
		lg.live[r] = true
		if o.id != "" && lg.byID[turnKey{seg, o.id}] == o {
			delete(lg.byID, turnKey{seg, o.id})
		}
		if t.ID != "" {
			lg.byID[turnKey{seg, t.ID}] = r
		}
		lg.clearRequests(o)
		o.id, o.phase, o.final, o.finalCut, o.usage = "", turnSent, "", false, nil
		if lg.cur == o {
			lg.cur = nil
		}
		o = r
	}
	if t.Final != "" {
		o.final, o.finalCut = wire.CutFinal(t.Final)
	}
	for _, c := range t.Covers {
		switch m := lg.msg(seg, c); {
		case c == "":
		case m == nil:
			lg.add(segRef{seg, c}, c, o)
		case m.out != o && m.out.phase == turnSent:
			lg.move(m.out, o)
		}
	}
	if t.Exited {
		lg.end(o, turnCut, "", "")
	} else {
		lg.end(o, turnDone, t.Status, conv.CutText(t.Err, wire.TurnErrMax))
	}
	if len(o.msgs) == 0 {
		lg.dropOut(o) // a turn that completed no message
		return nil
	}
	return o
}

// segmentEnded cuts short the turns of segment seg that had not ended:
// its session has gone, at a switch. The messages a switch took back
// (keep) are not: the next harness gets them.
func (lg *ledger) segmentEnded(seg int, keep func(harness.TurnRef) bool) {
	for o := range lg.live {
		if o.seg != seg {
			continue
		}
		kept := slices.ContainsFunc(o.msgs, func(m *turnMsg) bool { return m.key.seg == seg && m.key.ref != "" && keep(m.key.ref) })
		if o.phase == turnRunning || o.phase == turnSent && !kept {
			lg.end(o, turnCut, "", "")
		}
	}
	if lg.cur != nil && lg.cur.seg == seg {
		lg.cur = nil
	}
}

// harnessEnded cuts short every turn that had not ended: the host stops.
// It returns the newest of them, nil when none was.
func (lg *ledger) harnessEnded() *turnOut {
	var newest *turnOut
	best := -1
	for o := range lg.live {
		for _, m := range o.msgs {
			if m.seq > best {
				newest, best = o, m.seq
			}
		}
		lg.end(o, turnCut, "", "")
	}
	lg.cur = nil
	return newest
}

// latest returns the newest kept ref, "" when there is none. A message
// that was taken back is passed over, as the turn before it stays the last
// one, unless there is nothing else.
func (lg *ledger) latest() harness.TurnRef {
	for _, ref := range slices.Backward(lg.order) {
		if m := lg.byRef[ref]; m != nil && !m.out.withdrawn {
			return ref
		}
	}
	if n := len(lg.order); n > 0 {
		return lg.order[n-1]
	}
	return ""
}

// reply answers ai.turn for ref, "" for the latest turn. blocked lists the
// requests the conversation waits on, which make a turn that has not ended
// needs_you even when they came between turns.
func (lg *ledger) reply(ref harness.TurnRef, status conv.Status, blocked []harness.Request) (wire.TurnReply, error) {
	if ref == "" {
		ref = lg.latest()
	}
	m := lg.byRef[ref]
	if m == nil {
		if ref == "" {
			return wire.TurnReply{}, fmt.Errorf("%w: the conversation has had no turn", ErrNoTurn)
		}
		// The ref is the caller's, of any length: the error names at most
		// refShown bytes of it, so that it fits the wire.
		return wire.TurnReply{}, fmt.Errorf("%w: %q", ErrNoTurn, conv.CutText(string(ref), refShown))
	}
	o := m.out
	r := wire.TurnReply{Turn: ref, FinalMessage: o.final, FinalTruncated: o.finalCut}
	if o.usage != nil {
		u := *o.usage
		r.Usage = &u
	}
	switch {
	case o.phase == turnDone:
		r.Status, r.TurnStatus, r.Err = wire.TurnIdle, o.status, o.err
	case o.phase == turnCut || status == conv.Ended:
		r.Status = wire.TurnEnded
	case len(o.requests) > 0:
		r.Status = wire.TurnNeedsYou
		p := o.requests[0].p
		r.PendingQuestion = &p
	case status == conv.Blocked:
		r.Status = wire.TurnNeedsYou
		if len(blocked) > 0 {
			p := pending(blocked[0])
			r.PendingQuestion = &p
		}
	default:
		r.Status = wire.TurnWorking
	}
	return r, nil
}

// record returns o as the record's LastTurn and notes that the record
// holds it, nil for an outcome no message maps to. Its Ref is the public
// ref of its first message, Also those of the others, the newest
// MaxLastRefs of them.
func (lg *ledger) record(o *turnOut) *store.LastTurn {
	if o == nil || len(o.msgs) == 0 {
		return nil
	}
	lg.last = o
	msgs := slices.SortedFunc(slices.Values(o.msgs), func(a, b *turnMsg) int { return a.seq - b.seq })
	lt := &store.LastTurn{
		Ref: msgs[0].pub, Ended: o.phase == turnCut, Status: o.status, Err: o.err,
		Final: o.final, FinalTruncated: o.finalCut,
	}
	for _, m := range msgs[max(1, len(msgs)-store.MaxLastRefs):] {
		lt.Also = append(lt.Also, m.pub)
	}
	if o.usage != nil {
		u := *o.usage
		lt.Usage = &u
	}
	if lt.Ended {
		lt.Status, lt.Err = "", ""
	}
	return lt
}

// seed puts the record's last turn into the ledger, so that a host that
// starts again answers for it. Its refs belong to no session that runs.
func (lg *ledger) seed(lt *store.LastTurn) {
	if lt == nil || lt.Ref == "" {
		return
	}
	final, cut := wire.CutFinal(lt.Final)
	o := &turnOut{
		seg: recordSeg, phase: turnDone, status: lt.Status, err: conv.CutText(lt.Err, wire.TurnErrMax),
		final: final, finalCut: cut || lt.FinalTruncated,
	}
	if lt.Ended {
		o.phase = turnCut
	}
	if lt.Usage != nil {
		u := *lt.Usage
		o.usage = &u
	}
	lg.add(segRef{seg: recordSeg}, lt.Ref, o)
	for _, r := range lt.Also[:min(len(lt.Also), store.MaxLastRefs)] {
		if r != "" && lg.byRef[r] == nil {
			lg.add(segRef{seg: recordSeg}, r, o)
		}
	}
	lg.last = o
}

// Turn answers ai.turn: how the turn of ref stands, "" for the latest
// turn. It runs on the owner goroutine and never waits for the turn. A
// ref the host does not keep is ErrNoTurn; a host whose owner has ended
// is conv.ErrEnded.
func (h *Host) Turn(ctx context.Context, ref harness.TurnRef) (wire.TurnReply, error) {
	var r wire.TurnReply
	var err error
	if derr := h.do(ctx, func() {
		r, err = h.turns.reply(ref, h.st.Status, h.st.Requests)
	}); derr != nil {
		return wire.TurnReply{}, derr
	}
	return r, err
}
