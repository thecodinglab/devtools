package host

import (
	"context"
	"fmt"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
)

// Conversation returns the conversation in process: the Conversation of
// the view that runs in the host's own process, and the one the endpoint
// serves to its clients. Nothing of it goes over a socket.
//
// Every subscription counts as something attached to the host, for the
// idle exit of a headless host (idle.go): the local view's until the view
// closes it, and each ai.watch of the endpoint until its connection ends.
// The count is the owner's map of subscribers, so it never races the
// owner's other state.
func (h *Host) Conversation() conv.Conversation { return local{h} }

// local is the in-process conv.Conversation of a host. Its state lives on
// the owner goroutine; every method hands that goroutine a closure. Calls
// into the harness run on the caller's goroutine.
type local struct{ h *Host }

var _ conv.Conversation = local{}

func (l local) Subscribe() *conv.Sub {
	h := l.h
	var sub *conv.Sub
	sub = conv.NewSub(conv.QueueSize, func() {
		h.do(context.Background(), func() {
			delete(h.subs, sub)
			h.checkIdle()
		})
	})
	err := h.do(context.Background(), func() {
		if h.ended {
			sub.End()
			return
		}
		h.subs[sub] = struct{}{}
		h.checkIdle()
	})
	if err != nil {
		sub.End()
	}
	return sub
}

func (l local) Snapshot() conv.State {
	h := l.h
	var s conv.State
	if h.do(context.Background(), func() { s = h.st.Clone() }) != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.final != nil {
			s = h.final.Clone()
		}
	}
	return s
}

// callKind tells session what a call into the harness is. While a switch
// runs, a message waits for its end, so that it reaches the new harness
// after the messages the switch hands over; an answer or an interrupt
// goes to the outgoing harness while the switch waits for its turn to end
// (the turn may wait for the answer), and waits only once the switch has
// begun to close that harness.
type callKind int

const (
	callSend callKind = iota
	callOther
)

// session returns the harness's session for a call into it, or ErrEnded
// once the host is stopping. pre runs on the owner goroutine first, in
// the same step that picks the session.
func (l local) session(ctx context.Context, kind callKind, pre func()) (harness.Session, error) {
	h := l.h
	for {
		var s harness.Session
		var wait chan struct{}
		err := h.do(ctx, func() {
			select {
			case <-h.stopping:
				return
			default:
			}
			if h.ended {
				return
			}
			if sw := h.sw; sw != nil && (kind == callSend || sw.swapping) {
				wait = sw.done
				return
			}
			s = h.cur.session()
			if pre != nil {
				pre()
			}
		})
		if err != nil {
			return nil, err
		}
		if wait != nil {
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-h.stopping:
				return nil, conv.ErrEnded
			}
		}
		if s == nil {
			return nil, conv.ErrEnded
		}
		return s, nil
	}
}

func (l local) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	if !in.Delivery.Valid() {
		return "", fmt.Errorf("host: no delivery %q", in.Delivery)
	}
	h := l.h
	var wasIdle bool
	s, err := l.session(ctx, callSend, func() { wasIdle = h.beginSend() })
	if err != nil {
		return "", err
	}
	return h.deliver(ctx, s, in, wasIdle, nil)
}

// beginSend is the owner's part of a message before it goes to the
// harness: it counts the call in flight and reports whether nothing ran.
func (h *Host) beginSend() (wasIdle bool) {
	wasIdle = len(h.running) == 0 && !h.awaitTurn
	h.inflight++
	h.updateStatus()
	return wasIdle
}

// deliver sends in to the session s, on the caller's goroutine, and then
// gives the owner its part of the outcome; beginSend came before. was is
// the message a switch took back from the outgoing harness, nil for a new
// message: from now on its refs answer for the turn of the ref s returns,
// or for a failed turn when s refused it.
//
// It returns the ledger's public ref of the message (turns.go), which is
// the ref s returned unless an earlier session gave that ref too; the
// ref s returned when the host has ended meanwhile.
func (h *Host) deliver(ctx context.Context, s harness.Session, in harness.Input, wasIdle bool, was *takenMsg) (harness.TurnRef, error) {
	ref, err := s.Send(ctx, in)
	pub := ref
	h.do(context.Background(), func() {
		h.inflight--
		switch {
		case err == nil && was != nil:
			h.sent(ref, in, wasIdle)
			var grew bool
			pub, grew = h.turns.handoff(was.seg, was.Ref, h.cur.seg, ref)
			if grew {
				// The new harness ran the message to its end before its Send
				// returned: the record's last turn answers for its refs too.
				h.noteLastTurn(h.turns.last)
				h.writeRecord()
			}
		case err == nil:
			h.sent(ref, in, wasIdle)
			pub = h.turns.sent(h.cur.seg, ref)
		case was != nil:
			h.turns.drop(was.seg, was.Ref, harness.TurnFailed, conv.CutText("the message did not reach the harness: "+err.Error(), wire.TurnErrMax))
		}
		h.updateStatus()
	})
	if err != nil {
		return ref, err
	}
	return pub, nil
}

func (l local) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	s, err := l.session(ctx, callOther, nil)
	if err != nil {
		return err
	}
	return s.Answer(ctx, requestID, a)
}

func (l local) Interrupt(ctx context.Context, cancelQueued bool) error {
	s, err := l.session(ctx, callOther, nil)
	if err != nil {
		return err
	}
	if err := s.Interrupt(ctx, cancelQueued); err != nil {
		return err
	}
	if cancelQueued {
		// The driver tells the messages it dropped, each with a notice of
		// code harness.NoticeDropped, which the ledger folds in: the queue
		// the views see does not hold them all (a codex message sent while
		// a turn/start is in flight is held whatever its delivery). The
		// messages a switch took back from the driver are the queue's too:
		// they are dropped with it, here.
		h := l.h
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
	return nil
}

// Switch moves the conversation to another harness (switch.go).
func (l local) Switch(ctx context.Context, to conv.SwitchTo) error { return l.h.switchTo(ctx, to) }

func (l local) Item(ctx context.Context, id string) (harness.Item, error) {
	h := l.h
	var it harness.Item
	var ok bool
	if err := h.do(ctx, func() { it, ok = h.st.Find(id) }); err != nil {
		h.mu.Lock()
		if h.final != nil {
			it, ok = h.final.Find(id)
		}
		h.mu.Unlock()
	}
	if !ok {
		return harness.Item{}, conv.ErrNoItem
	}
	return it, nil
}
