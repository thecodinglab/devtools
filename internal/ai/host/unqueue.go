package host

import (
	"context"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// Taking one queued message back (conv.Unqueuer). A view pulls the
// message it queued last back into its composer to edit it, or drops it,
// before its turn starts. The message is the driver's: the host lists it
// in its queue (State.Queue), but the driver holds it and starts it as
// the running turn ends. So it is taken back from the driver the way a
// switch of harness takes the queue (Session.Withdraw, switch.go step 2),
// given the one ref: in the same step that would start it, so that a turn
// ending at the same moment either starts it, and the withdraw finds
// nothing, or never does. Nothing is sent twice.
//
// The call counts as a control call in flight (beginControl), so that a
// switch that comes meanwhile waits for it before it takes the queue, and
// it is refused with conv.ErrSwitching while a switch runs, which holds
// the queue itself (Host.taken). A ref the driver does not hold, whose
// turn started or that was steered into the running turn, is
// conv.ErrNotQueued. A message taken back leaves the queue the views see,
// and its turn ends in the ledger as interrupted, as a message the driver
// drops does: it never ran.
//
// A caller that gives up before the withdraw takes nothing back. One that
// gives up while the driver takes the message back, as a view that quits
// or loses its connection then, would get it nowhere: the host hands it
// to the driver again (requeue), at the end of the queue, and its turn
// goes on under the ref its first Send returned. Past that check the
// message is the caller's: a reply lost on its way to a caller that was
// still there loses the message, a window no call without a second round
// trip closes.

// Unqueue takes the queued message of ref back from the harness
// (conv.Unqueuer) and returns it as it was sent, its images by their
// paths without their bytes.
func (l local) Unqueue(ctx context.Context, ref harness.TurnRef) (harness.Input, error) {
	h := l.h
	if ref == "" {
		return harness.Input{}, conv.ErrNotQueued
	}
	var m controlMark
	var seg int
	var refused error
	s, err := l.session(ctx, callOther, func() <-chan struct{} {
		if h.sw != nil {
			refused = conv.ErrSwitching
			return nil
		}
		m = h.beginControl(false)
		seg = h.cur.seg
		return nil
	})
	if err != nil {
		return harness.Input{}, err
	}
	if refused != nil {
		return harness.Input{}, refused
	}
	// A call given up by now takes nothing back.
	var held []harness.Held
	if err = ctx.Err(); err == nil {
		held, err = s.Withdraw(ref)
	}
	if err == nil && len(held) == 0 {
		err = conv.ErrNotQueued
	}
	if err == nil && ctx.Err() != nil {
		// Given up while the driver took the message back: nobody would
		// get it, so it goes back to the driver's queue.
		h.requeue(s, takenMsg{held[0], seg, s.Info().Harness}, m)
		return harness.Input{}, ctx.Err()
	}
	h.do(context.Background(), func() {
		if err == nil {
			h.dequeue(ref)
			h.turns.drop(seg, ref, harness.TurnInterrupted, "")
		}
		h.endControl(m, err)
	})
	if err != nil {
		return harness.Input{}, err
	}
	in := held[0].Input
	in.Delivery = harness.Queue
	if len(in.Images) > 0 {
		images := make([]harness.Image, len(in.Images))
		for i, im := range in.Images {
			images[i] = harness.Image{Path: im.Path, MediaType: im.MediaType}
		}
		in.Images = images
	}
	return in, nil
}

// requeue hands the message t, which Unqueue took back from the session
// s for a caller that gave up meanwhile, to s again, at the end of its
// queue, as a switch hands a message it took back to the next harness
// (redeliver): it leaves the queue the views see under its old ref and
// comes back under the new one, and the ledger's public ref of its turn
// stays the one its first Send returned (turns.handoff). mark is the
// Unqueue's control call: it ends in the step that counts the message as
// on its way again, so that a switch never finds it in neither place. A
// slash command goes back as a control call that may start a turn, as
// recommand sends one.
func (h *Host) requeue(s harness.Session, t takenMsg, mark controlMark) {
	var wasIdle bool
	var cmd controlMark
	if h.do(context.Background(), func() {
		h.dequeue(t.Ref)
		if t.Command != "" {
			cmd = h.beginControl(true)
		} else {
			wasIdle = h.beginSend()
		}
		h.endControl(mark, nil)
	}) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), redeliverWait)
	defer cancel()
	if t.Command != "" {
		err := s.Command(ctx, t.Command, t.Args)
		h.do(context.Background(), func() { h.endControl(cmd, err) })
		if err != nil {
			h.logf("a queued /%s of %s taken back for a caller that gave up did not go back: %v", t.Command, h.id, err)
		}
		return
	}
	in := t.Input
	in.Delivery = harness.Queue
	if _, err := h.deliver(ctx, s, in, wasIdle, &t, 0, nil, nil, nil); err != nil {
		h.logf("a queued message of %s taken back for a caller that gave up did not go back: %v", h.id, err)
	}
}

var _ conv.Unqueuer = local{}
