package host

import (
	"context"
	"errors"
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
// begun to close that harness. A control call (SetModel, Compact, Command,
// Complete) waits for the end of the switch as a message does: what it
// sets or asks is for the harness the conversation goes on with, and a
// claude command goes in as a message.
type callKind int

const (
	callSend callKind = iota
	callOther
	callControl
)

// session returns the harness's session for a call into it, or ErrEnded
// once the host is stopping. pre runs on the owner goroutine first, in
// the same step that picks the session; a channel it returns is waited
// for, as the end of a switch is, before the step is taken again, pre
// with it.
func (l local) session(ctx context.Context, kind callKind, pre func() <-chan struct{}) (harness.Session, error) {
	h := l.h
	for {
		var s harness.Session
		var wait <-chan struct{}
		err := h.do(ctx, func() {
			select {
			case <-h.stopping:
				return
			default:
			}
			if h.ended {
				return
			}
			if sw := h.sw; sw != nil && (kind != callOther || sw.swapping) {
				wait = sw.done
				return
			}
			s = h.cur.session()
			if pre != nil {
				if wait = pre(); wait != nil {
					s = nil
				}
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

// Send hands a message to the harness. Its images are read first, from
// their paths, on the caller's goroutine (readImages, images.go): a
// message with an image that cannot be read, or that is no image, is
// refused before anything of it is counted or sent, and so is one whose
// images the host has no room for beside those it holds already
// (reserveImages). They then go as the harness of the session takes them
// (imagesFor): Codex gets the host's copy of each by its path. A message
// that begins a turn from idle waits, at most snapshotWait, for the
// snapshot of its turn's base before it goes, and one that comes
// meanwhile waits for it to have gone (turnbase.go).
func (l local) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	return l.send(ctx, in, nil, nil)
}

// send is Send, and with review set the start of that review instead of
// the message (the first turn of a spawned review, spawned.go): the
// review goes through every step of a message from idle, its turn's base
// included, and only its call into the harness differs (deliver), which
// sends in as a message when the session does not review. in is
// then the review's text, which titles a conversation that has no title,
// and no image. op, nil for a message without one, is the call of its
// sender's own id (client.go), which deliver writes into the record.
func (l local) send(ctx context.Context, in harness.Input, review *harness.ReviewTarget, op *clientSend) (harness.TurnRef, error) {
	if !in.Delivery.Valid() {
		return "", fmt.Errorf("host: no delivery %q", in.Delivery)
	}
	in, err := readImages(in)
	if err != nil {
		return "", fmt.Errorf("host: %w", err)
	}
	h := l.h
	n := imageBytes(in)
	var wasIdle, reserved bool
	var full int64    // the bound of the images, when they are past it
	var crowded error // the queue is full: the message is refused
	var name harness.Name
	var claim *baseClaim
	var behind claimWait
	var dropped error
	s, err := l.session(ctx, callSend, func() <-chan struct{} {
		if wait, err := h.behindClaim(&behind); wait != nil || err != nil {
			dropped = err
			return wait
		}
		if in.Delivery == harness.Queue {
			if crowded = h.queueRoom(in.Text); crowded != nil {
				return nil
			}
		}
		if !h.reserveImages(n) {
			full = h.imageMax
			return nil
		}
		reserved = true
		name, wasIdle = h.cur.name, h.beginSend()
		claim = h.claimBase(wasIdle && (review != nil || !isCommand(name, in.Text)))
		return nil
	})
	switch {
	case dropped != nil:
		return "", dropped
	case crowded != nil:
		return "", crowded
	case full > 0:
		return "", fmt.Errorf("host: the messages that wait hold %d MiB of images already: send this one once they have gone", full>>20)
	case err != nil:
		if reserved {
			h.do(context.Background(), func() {
				h.sendingImages -= n
				h.settleBase(claim, "", false)
			})
		}
		return "", err
	}
	unsend := func() {
		h.do(context.Background(), func() {
			h.sendingImages -= n
			h.inflight--
			h.settleBase(claim, "", false)
			h.updateStatus()
		})
	}
	if in, err = h.imagesFor(name, in); err != nil {
		unsend()
		return "", fmt.Errorf("host: %w", err)
	}
	if claim != nil {
		var cut bool
		if wasIdle, cut = h.takeBase(ctx, claim); cut {
			unsend()
			return "", errCut
		}
	}
	return h.deliver(ctx, s, in, wasIdle, nil, n, claim, review, op)
}

// The messages that wait behind a running turn (section 4, "The user's
// queue") are held, text and all, by the driver until their turn starts,
// and a turn may wait for hours, on a question to the user say, while a
// sender that is a program (conversation_send of a parent, over the
// wire) may go on sending. The host refuses a queued message, with an
// error the sender sees, when maxWaiting messages wait already, those of
// the queue and those of the calls of Send on their way together, or
// when the text of the queue and its own would be more than
// queuedTextMax bytes. A message leaves the count when it leaves the
// queue: its turn started, or it was dropped. The bound is the owner's
// count, as that of the images is: the messages a driver holds that the
// queue does not list and those a switch hands over are not counted
// against it, and the text of the calls on their way (each at most
// proto.MaxMessage) is above queuedTextMax. A steered message is not
// held by the host and is not bounded here.
const (
	maxWaiting    = 32
	queuedTextMax = 16 << 20
)

// queueRoom returns nil when a message of the text may join the queue,
// and the error that refuses it otherwise. Owner goroutine.
func (h *Host) queueRoom(text string) error {
	if n := len(h.st.Queue) + h.inflight; n >= maxWaiting {
		return fmt.Errorf("host: %d messages wait already: send this one once they have gone", n)
	}
	held := len(text)
	for _, q := range h.st.Queue {
		held += len(q.Text)
	}
	if held > queuedTextMax {
		return fmt.Errorf("host: the messages that wait hold %d MiB of text already: send this one once they have gone", (held-len(text))>>20)
	}
	return nil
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
// gives the owner its part of the outcome; beginSend came before, and
// reserveImages counted the reserved bytes of images as on their way: they
// are counted from now on only as those of a queued message, when in is
// one (noteQueuedImages). was is
// the message a switch took back from the outgoing harness, nil for a new
// message: from now on its refs answer for the turn of the ref s returns,
// or for a failed turn when s refused it. claim is the Send's part in the
// base of its turn, nil for none: let go here, and its snapshot written
// into the record under the message's public ref once s took it
// (settleBase).
//
// review, nil for a message, starts that review in place of the message
// (harness.Reviewer). A session that does not offer reviews, or whose
// harness answers errors.ErrUnsupported, as one too old for them does,
// gets in as a message instead, in this same call: the message goes on
// the claim and the snapshot already taken for the review, within the
// same ctx, and the base is never taken twice for one turn. A review
// that started is a turn about to start, whatever the host saw before:
// the harness starts it at once, and it never waits in the queue.
//
// op, nil for a message without a client id, is written into the record as
// pending first, and the message goes only when that write succeeds; the
// call into the harness then runs under the lifetime of the host, and how
// it went is written beside the id (client.go).
//
// It returns the ledger's public ref of the message (turns.go), which is
// the ref s returned unless an earlier session gave that ref too; the
// ref s returned when the host has ended meanwhile.
func (h *Host) deliver(ctx context.Context, s harness.Session, in harness.Input, wasIdle bool, was *takenMsg, reserved int64, claim *baseClaim, review *harness.ReviewTarget, op *clientSend) (harness.TurnRef, error) {
	var ref harness.TurnRef
	var err error
	send := review == nil
	if op != nil {
		if err = h.pendClient(ctx, op); err != nil {
			send = false
		}
		ctx = h.ctx
	}
	if review != nil {
		if r, ok := s.(harness.Reviewer); ok {
			ref, err = r.Review(ctx, *review)
		} else {
			err = fmt.Errorf("host: the session of %s does not review: %w", s.Info().Harness, errors.ErrUnsupported)
		}
		switch {
		case err == nil:
			wasIdle = true
		case errors.Is(err, errors.ErrUnsupported):
			h.logf("%s: the harness does not review (%v); the review goes as a message", h.id, err)
			send = true
		}
	}
	if send {
		ref, err = s.Send(ctx, in)
		if op != nil {
			h.step(stepReturned)
		}
	}
	pub := ref
	h.do(context.Background(), func() {
		h.inflight--
		h.sendingImages -= reserved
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
		h.settleBase(claim, pub, err == nil)
		if op != nil {
			h.settleClient(op, pub, err)
		}
		h.updateStatus()
	})
	if op != nil && errors.Is(err, harness.ErrMaybeSent) {
		return "", fmt.Errorf("%w: %w", conv.ErrUncertain, err)
	}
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

// Interrupt stops the running turn, or the one about to start: first the
// message of a Send that holds the claim of its turn's base (cutClaim,
// turnbase.go), which the harness has not seen yet, and then whatever
// the harness runs or is about to.
//
// The harness's answer is waited for at most InterruptWait (recover.go):
// one that does not answer within it is no error once the turn has ended
// or the views have been told that it did not stop (harness.NoticeStuck),
// after which the next Interrupt ends the harness's process instead of
// asking again (endStuck), and the host starts it again. That holds for
// every caller alike, a view's ctrl+c, a remote view, a parent's
// conversation_interrupt: each means the turn to stop, asking did not
// stop it, and ending the process, with the session resumed, is the stop
// left. conversation_interrupt's description says so.
func (l local) Interrupt(ctx context.Context, cancelQueued bool) error {
	h := l.h
	if err := h.cutClaim(ctx, cancelQueued); err != nil {
		return err
	}
	var end bool
	s, err := l.session(ctx, callOther, func() <-chan struct{} {
		end = h.askStop()
		return nil
	})
	if err != nil {
		return err
	}
	if end {
		return h.endStuck(ctx, cancelQueued)
	}
	wait, cancel := context.WithTimeout(ctx, h.interruptWait)
	err = s.Interrupt(wait, cancelQueued)
	cancel()
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		settled := false
		h.do(context.Background(), func() { settled = h.markStuck() })
		if settled {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	if cancelQueued {
		// The driver tells the messages it dropped, each with a notice of
		// code harness.NoticeDropped, which the ledger folds in: the queue
		// the views see does not hold them all (a codex message sent while
		// a turn/start is in flight is held whatever its delivery). The
		// messages a switch took back from the driver are the queue's too:
		// they are dropped with it, here.
		h.dropQueue()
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

// control returns the session for a control call (callControl) and counts
// the call in h.controls until the returned done runs with the call's
// error, so that a switch that comes meanwhile waits for it before it
// takes the messages back from the outgoing driver: a claude command is a
// message on its way to the harness, as a Send in progress is
// (harness.Session.Withdraw). The count changes no status: a control call
// is not work the conversation does.
//
// startsTurn marks a call that may start a turn, Compact and Command: a
// claude command goes in as a user message, whose turn the driver starts
// as it writes it, and a codex compaction runs as a turn of its own. Such
// a call that succeeds with nothing running leaves a turn about to start,
// as a Send does (beginControl), so that a switch waits for it although
// its start has not been folded in yet.
//
// A call that may start a turn waits, as a Send does, while another Send
// holds the claim of its turn's base (behindClaim, turnbase.go), so that
// it never starts its turn ahead of that Send's message.
//
// A ctx that has ended by the time the session is picked calls nothing:
// a call ai.cancel gave up while it waited is never made.
func (l local) control(ctx context.Context, startsTurn bool) (harness.Session, func(error), error) {
	h := l.h
	var m controlMark
	var behind claimWait
	var dropped error
	s, err := l.session(ctx, callControl, func() <-chan struct{} {
		if startsTurn {
			if wait, err := h.behindClaim(&behind); wait != nil || err != nil {
				dropped = err
				return wait
			}
		}
		m = h.beginControl(startsTurn)
		return nil
	})
	if dropped != nil {
		return nil, nil, dropped
	}
	if err != nil {
		return nil, nil, err
	}
	done := func(err error) { h.do(context.Background(), func() { h.endControl(m, err) }) }
	if err := ctx.Err(); err != nil {
		done(err)
		return nil, nil, err
	}
	return s, done, nil
}

// controlMark is what beginControl saw of the turns as a control call
// began.
type controlMark struct {
	startsTurn bool
	wasIdle    bool   // no turn ran and none was about to start
	starts     uint64 // h.started then
}

// beginControl is the owner's part of a control call before it goes to
// the harness: it counts the call in flight and notes the turns.
func (h *Host) beginControl(startsTurn bool) controlMark {
	h.controls++
	return controlMark{startsTurn: startsTurn, wasIdle: len(h.running) == 0 && !h.awaitTurn, starts: h.started}
}

// endControl is the owner's part of a control call that has returned
// with err. A call that may start a turn and succeeded with nothing
// running leaves a turn about to start, unless a turn has started since
// it began, which may be the call's own: a command has no ref to tell
// (Send's turn is told by its ref, h.recent), so the start of another
// message's turn meanwhile also counts, and the command then runs behind
// that turn, which running covers. The wait ends with the next turn that
// starts.
func (h *Host) endControl(m controlMark, err error) {
	h.controls--
	if err == nil && m.startsTurn && m.wasIdle && h.started == m.starts {
		h.awaitTurn = true
	}
	// Wakes a switch that waits for the calls in flight (waitUntil).
	h.updateStatus()
}

func (l local) SetModel(ctx context.Context, model, effort string) (err error) {
	s, done, err := l.control(ctx, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.SetModel(ctx, model, effort)
}

func (l local) Compact(ctx context.Context) (err error) {
	s, done, err := l.control(ctx, true)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.Compact(ctx)
}

func (l local) Command(ctx context.Context, name, args string) (err error) {
	s, done, err := l.control(ctx, true)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.Command(ctx, name, args)
}

// Complete returns the harness's completions cut to their bounds
// (conv.CutCompletions), here in the host, so that a local view and the
// wire get the same, whatever the harness returned.
func (l local) Complete(ctx context.Context, prefix string) ([]string, error) {
	s, done, err := l.control(ctx, false)
	if err != nil {
		return nil, err
	}
	paths, err := s.Complete(ctx, prefix)
	done(err)
	if err != nil {
		return nil, err
	}
	return conv.CutCompletions(paths), nil
}

func (l local) Rewind(ctx context.Context, to conv.RewindTo) error { return l.h.rewind(ctx, to) }

// SetTitle renames the conversation (Host.setTitle). It reaches no
// harness, so it waits for no switch and no turn.
func (l local) SetTitle(ctx context.Context, title string) error { return l.h.setTitle(ctx, title) }

func (l local) Fork(ctx context.Context, at conv.ForkAt) (string, error) {
	return l.h.forkConv(ctx, at)
}
