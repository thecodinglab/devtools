package host

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/proto"
)

// What a host tells the devtools server of its machine for a user who is
// away (ai.notice, proto.AIHostNotice): one notice for each question, each
// turn that failed and each that finished. The server decides who is told.
//
// The owner goroutine makes the notices as it folds the events in
// (noteQuestions, noteTurnEnd) and hands them to the list below; the
// connection to the server (register.go) sends them in their order, one
// request at a time, and marks each once the server has answered it. The
// connection is the registration's where the host has one. A host in a
// pane, whose pane tells the server the rest, has one only for as long as
// there is something to send: the server drops a connection that does not
// ping, and a conversation that has nothing to say need not wake anybody.
//
// What was sent is sent again, marked so (Again), on each connection that
// comes up: the questions still open and the last turn. So a notice whose
// answer was lost is not lost with it, and one the server knows is dropped
// there by its id.

// noticeMax bounds the notices a host keeps for a server it cannot reach;
// the oldest goes for one more.
const noticeMax = 128

// said is one notice of the list.
type said struct {
	n     proto.AIHostNotice
	open  bool // a question that is still open
	done  bool // the server has answered it
	tries int  // the connections begun, or tried, while it was in the list
	sent  bool // written to a server at least once
}

// notices is the list of the notices of a host. A nil *notices takes
// nothing: a host without a socket to report to.
type notices struct {
	kick func() // the connection looks at the list again

	mu   sync.Mutex
	list []*said // in the order they happened
}

// add appends n.
func (q *notices) add(n proto.AIHostNotice) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.list = append(q.list, &said{n: n, open: n.Event == proto.NoticeQuestion})
	q.prune()
	q.mu.Unlock()
	q.kick()
}

// resolved says that the question of the notice id is no longer open: one
// not sent yet need not be, and none is sent again.
func (q *notices) resolved(id string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.list {
		if s.n.Notice == id && s.open {
			s.open = false
			if !s.sent {
				s.done = true
			}
		}
	}
	q.prune()
}

// prune forgets what is neither to be sent nor to be sent again: all but
// the notices without an answer, the open questions and the last turn. mu
// is held.
func (q *notices) prune() {
	last := -1
	for i, s := range q.list {
		if s.n.Event != proto.NoticeQuestion {
			last = i
		}
	}
	i := -1
	q.list = slices.DeleteFunc(q.list, func(s *said) bool {
		i++
		return s.done && !s.open && i != last
	})
	if n := len(q.list) - noticeMax; n > 0 {
		q.list = slices.Delete(q.list, 0, n)
	}
}

// waiting reports whether a notice waits for the server's answer.
func (q *notices) waiting() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.ContainsFunc(q.list, func(s *said) bool { return !s.done })
}

// begin says that a connection is tried.
func (q *notices) begin() {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.list {
		s.tries++
	}
}

// next returns the first notice of the list that is not among those of the
// connection, told, and adds it there, or false when there is none. A
// notice goes with Again when it was sent before, or has waited for a
// server since a connection before this one.
func (q *notices) next(told map[*said]bool) (*said, proto.AIHostNotice, bool) {
	if q == nil {
		return nil, proto.AIHostNotice{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.list {
		if told[s] {
			continue
		}
		told[s] = true
		n := s.n
		n.Again = s.sent || s.tries > 1
		s.sent = true
		return s, n, true
	}
	return nil, proto.AIHostNotice{}, false
}

// answered notes that the server has answered s.
func (q *notices) answered(s *said) {
	q.mu.Lock()
	defer q.mu.Unlock()
	s.done = true
	q.prune()
}

// noteQuestions reports the requests that have opened since it ran last,
// and that others are no longer open. Owner goroutine; updateStatus calls
// it after everything that may change them.
func (h *Host) noteQuestions() {
	if h.notices == nil {
		return
	}
	for id := range h.asked {
		if !slices.ContainsFunc(h.st.Requests, func(r harness.Request) bool { return r.Token == id }) {
			delete(h.asked, id)
			h.notices.resolved("q-" + id)
		}
	}
	if h.ended || h.isStopping() {
		return
	}
	for _, r := range h.st.Requests {
		if r.Token == "" || h.asked[r.Token] {
			continue
		}
		h.asked[r.Token] = true
		h.notice(proto.NoticeQuestion, "q-"+r.Token, h.turns.running())
	}
}

// noteTurnEnd reports the end of a turn, as the record has it: one that
// finished or failed, or whose harness ended before it did. A turn the
// user interrupted, and one that ends since the host is being stopped, are
// nothing to tell. Owner goroutine.
func (h *Host) noteTurnEnd(t *store.LastTurn) {
	if h.notices == nil || t == nil || h.ended || h.isStopping() {
		return
	}
	event := proto.NoticeFailed
	switch {
	case t.Ended || t.Status == harness.TurnFailed:
	case t.Status == harness.TurnOK:
		event = proto.NoticeDone
	default:
		return
	}
	sum := sha256.Sum256([]byte(h.id + "\x00" + string(t.Ref)))
	// A turn may cover several messages. The newest names it: whoever asks
	// ai.turn for the latest turn, to see whether this one still is, gets
	// that ref.
	newest := t.Ref
	if n := len(t.Also); n > 0 {
		newest = t.Also[n-1]
	}
	h.notice(event, "t-"+hex.EncodeToString(sum[:16]), newest)
}

// notice reports one event of the conversation as it stands.
func (h *Host) notice(event, id string, turn harness.TurnRef) {
	n := proto.AIHostNotice{
		Conversation: h.id,
		Event:        event,
		Notice:       id,
		Turn:         cutBytes(string(turn), proto.MaxNoticeTurn),
		At:           h.now().UnixMilli(),
		Title:        cutBytes(h.st.Title, proto.MaxAIHostTitle),
		Cwd:          h.rec.Cwd,
		Harness:      string(h.st.Harness),
		Spawned:      h.rec.Origin == store.OriginSpawn,
	}
	if err := n.Check(); err != nil {
		h.logf("a notice of %s to the devtools server: %v", h.id, err)
		return
	}
	h.notices.add(n)
}

// running returns the public ref of the message whose turn runs, "" when
// none does or no message started it.
func (lg *ledger) running() harness.TurnRef {
	if lg.cur == nil {
		return ""
	}
	first := (*turnMsg)(nil)
	for _, m := range lg.cur.msgs {
		if !m.gone && (first == nil || m.seq < first.seq) {
			first = m
		}
	}
	if first == nil {
		return ""
	}
	return first.pub
}

// noticeFlush bounds how long the end of a host waits for its last
// notices, that of the harness's crash say, to reach the server.
const noticeFlush = 2 * time.Second
