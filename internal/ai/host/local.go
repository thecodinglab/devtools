package host

import (
	"context"
	"fmt"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// Conversation returns the conversation in process: the Conversation of
// the view that runs in the host's own process, and the one the endpoint
// serves to its clients. Nothing of it goes over a socket.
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
		h.do(context.Background(), func() { delete(h.subs, sub) })
	})
	err := h.do(context.Background(), func() {
		if h.ended {
			sub.End()
			return
		}
		h.subs[sub] = struct{}{}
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

// session returns the harness's session for a call into it, or ErrEnded
// once the host is stopping. pre runs on the owner goroutine first.
func (l local) session(ctx context.Context, pre func()) (harness.Session, error) {
	h := l.h
	var s harness.Session
	err := h.do(ctx, func() {
		select {
		case <-h.stopping:
			return
		default:
		}
		if h.ended {
			return
		}
		s = h.sess
		if pre != nil {
			pre()
		}
	})
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, conv.ErrEnded
	}
	return s, nil
}

func (l local) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	if !in.Delivery.Valid() {
		return "", fmt.Errorf("host: no delivery %q", in.Delivery)
	}
	h := l.h
	var wasIdle bool
	s, err := l.session(ctx, func() {
		wasIdle = len(h.running) == 0 && !h.awaitTurn
		h.inflight++
		h.updateStatus()
	})
	if err != nil {
		return "", err
	}
	ref, err := s.Send(ctx, in)
	h.do(context.Background(), func() {
		h.inflight--
		if err == nil {
			h.sent(ref, in, wasIdle)
		}
		h.updateStatus()
	})
	return ref, err
}

func (l local) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	s, err := l.session(ctx, nil)
	if err != nil {
		return err
	}
	return s.Answer(ctx, requestID, a)
}

func (l local) Interrupt(ctx context.Context, cancelQueued bool) error {
	s, err := l.session(ctx, nil)
	if err != nil {
		return err
	}
	if err := s.Interrupt(ctx, cancelQueued); err != nil {
		return err
	}
	if cancelQueued {
		h := l.h
		h.do(context.Background(), func() {
			if len(h.st.Queue) > 0 {
				h.st.Queue = nil
				h.emitQueue()
				h.updateStatus()
			}
		})
	}
	return nil
}

// Switch is P2 (section 5, "Switching harness").
func (l local) Switch(ctx context.Context, to harness.Name, model string) error {
	return conv.ErrUnsupported
}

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
