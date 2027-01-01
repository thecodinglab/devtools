package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// A message under the sender's own id (section 6 of
// docs/mobile-protocol.md; conv.ClientSender).
//
// A phone may lose its connection after the host took a message and before
// the reply came. It then asks again under the same id, on another
// connection, and maybe of another host of the conversation: the message
// must not go twice, and the phone must learn how it went. The steps:
//
//  1. The owner goroutine admits the id (admitClient): an id under way
//     joins the call that runs, one the record keeps gets its ref, or
//     ErrUncertain when it has none, one older than what the record let go
//     is ErrClientTooOld, and any other is new and begins a call.
//  2. The call runs as any Send does, up to the moment before the harness
//     gets the message. Until then it can fail, or its caller can give up,
//     and nothing has been sent.
//  3. The owner writes the id into the record without a ref: pending
//     (pendClient). When that write fails, the message is refused.
//  4. The message goes to the harness, under the lifetime of the host: from
//     here on the end of the caller's connection no longer ends the call.
//  5. The owner writes the ref beside the id, or takes the id out again
//     when the harness refused the message for certain (settleClient).
//     When it cannot be told (harness.ErrMaybeSent), the id stays pending.
//
// So a host that is killed before 3 has written leaves nothing, and the
// message goes when it is asked for again; one killed after that and
// before 5 has written leaves the id pending, which the next host answers
// with ErrUncertain; one killed after 5 leaves the ref.
//
// The record keeps the newest wire.MaxClients ids. An older one is let go
// for each new one, and the time in it kept (Record.ClientsDropped), below
// which an unknown id may be one that was let go.

// clientSend is a call of SendClient under way, owned by the owner
// goroutine but for what the comments say.
type clientSend struct {
	id string
	// gone is closed on the owner goroutine as the message is about to go
	// to the harness; nothing takes it back after that.
	gone chan struct{}
	// done is closed when the call has ended; ref and err are set before.
	done chan struct{}
	ref  harness.TurnRef
	err  error
}

var (
	_ conv.ClientSender  = local{}
	_ conv.TokenAnswerer = local{}
)

// SendClient is Send under the sender's own id of the message.
func (l local) SendClient(ctx context.Context, in harness.Input, client string) (harness.TurnRef, error) {
	h := l.h
	if _, ok := wire.ClientTime(client); !ok && client != h.id {
		return "", conv.ErrBadClient
	}
	for {
		if err := ctx.Err(); err != nil {
			return h.unadmitted(client, err) // do may run a call whose context has ended
		}
		var op *clientSend
		var begins bool
		var ref harness.TurnRef
		var err error
		if derr := h.do(ctx, func() { op, begins, ref, err = h.admitClient(client) }); derr != nil {
			return h.unadmitted(client, derr)
		}
		if op == nil {
			return ref, err
		}
		if begins {
			h.step(stepAdmitted)
			go func() {
				op.ref, op.err = l.send(ctx, in, nil, op)
				h.do(context.Background(), func() { delete(h.sending, client) })
				close(op.done)
			}()
		}
		select {
		case <-op.done:
		case <-ctx.Done():
			if !begins {
				// Whoever began it still waits, or the harness has it: that it
				// was not sent cannot be said.
				select {
				case <-op.done:
				default:
					return "", fmt.Errorf("%w: %w", conv.ErrUncertain, ctx.Err())
				}
				break
			}
			// The call ends by itself soon when the message has not gone;
			// once it has, the harness may take its time to answer, and the
			// caller hears that its message may have been sent.
			select {
			case <-op.done:
			case <-op.gone:
				select {
				case <-op.done:
				default:
					return "", fmt.Errorf("%w: %w", conv.ErrUncertain, ctx.Err())
				}
			}
		}
		if !begins && op.gaveUp() {
			continue // whoever began it gave up before the message went: it is this call's now
		}
		return op.ref, op.err
	}
}

// gaveUp reports whether the call, which has ended, sent nothing because
// its own caller gave up.
func (op *clientSend) gaveUp() bool {
	select {
	case <-op.gone:
		return false
	default:
		return errors.Is(op.err, context.Canceled) || errors.Is(op.err, context.DeadlineExceeded)
	}
}

// admitClient says what becomes of a message of the id client: the call
// under way for it, and whether it begins with this one; or no call, and
// the ref or the error that answers it. Owner goroutine.
func (h *Host) admitClient(client string) (op *clientSend, begins bool, ref harness.TurnRef, err error) {
	if op := h.sending[client]; op != nil {
		return op, false, "", nil
	}
	if ref, err, known := clientIn(&h.rec, client); known {
		return nil, false, ref, err
	}
	op = &clientSend{id: client, gone: make(chan struct{}), done: make(chan struct{})}
	h.sending[client] = op
	return op, true, "", nil
}

// clientIn is what the record r says of a message of the id client: its
// ref, or the error that answers it; known false when it says nothing.
func clientIn(r *store.Record, client string) (ref harness.TurnRef, err error, known bool) {
	for _, c := range r.Clients {
		if c.ID != client {
			continue
		}
		if c.Ref == "" {
			return "", conv.ErrUncertain, true
		}
		return c.Ref, nil, true
	}
	if at, ok := wire.ClientTime(client); ok && client != r.ID && at.UnixMilli() <= r.ClientsDropped {
		return "", conv.ErrClientTooOld, true
	}
	return "", nil, false
}

// unadmitted answers a message of the id client that was not looked at,
// since its caller gave up or the host ended, which err says. err means to
// the sender that nothing was sent, so what an earlier message of the id
// came to is said in its place.
func (h *Host) unadmitted(client string, err error) (ref harness.TurnRef, _ error) {
	var cerr error
	var known bool
	if h.do(context.Background(), func() {
		if h.sending[client] != nil {
			cerr, known = conv.ErrUncertain, true
			return
		}
		ref, cerr, known = clientIn(&h.rec, client)
	}) != nil {
		// The owner has ended: what went is in the record on disk, written
		// before it did.
		r, rerr := h.dir.ReadRecord(h.id)
		switch {
		case rerr == nil:
			ref, cerr, known = clientIn(r, client)
		case !errors.Is(rerr, os.ErrNotExist):
			cerr, known = conv.ErrUncertain, true
		}
	}
	switch {
	case !known:
		return "", err
	case cerr != nil:
		return "", fmt.Errorf("%w: %w", cerr, err)
	}
	return ref, nil
}

// clientAt returns the index of the id in the record, -1 for none. Owner
// goroutine.
func (h *Host) clientAt(client string) int {
	return slices.IndexFunc(h.rec.Clients, func(c store.Client) bool { return c.ID == client })
}

// pendClient writes the id of op into the record as pending, the step
// before its message goes to the harness, and lets the oldest id go when
// the record keeps its number already. An error refuses the message: the
// record says nothing of it then, or, when only the disk knows, that it
// may have been sent.
func (h *Host) pendClient(ctx context.Context, op *clientSend) error {
	h.step(stepPending)
	var err error
	if derr := h.do(ctx, func() {
		kept, dropped := h.rec.Clients, h.rec.ClientsDropped
		h.rec.Clients = append(slices.Clone(kept), store.Client{ID: op.id})
		h.dropClients()
		if err = h.saveRecord(); err != nil {
			h.rec.Clients, h.rec.ClientsDropped = kept, dropped
			err = fmt.Errorf("host: the message is not sent, since the record cannot be written: %w", err)
			return
		}
		close(op.gone)
	}); derr != nil {
		return derr
	}
	if err == nil {
		h.step(stepPended)
	}
	return err
}

// dropClients lets the oldest ids go while the record keeps more than
// wire.MaxClients: those of the least time, never the newest entry, one
// under way, or the conversation's own id, which has no time to compare.
// Owner goroutine.
func (h *Host) dropClients() {
	for len(h.rec.Clients) > wire.MaxClients {
		oldest, at := -1, int64(0)
		for i, c := range h.rec.Clients[:len(h.rec.Clients)-1] {
			t, ok := wire.ClientTime(c.ID)
			if !ok || c.ID == h.id || h.sending[c.ID] != nil {
				continue
			}
			if ms := t.UnixMilli(); oldest < 0 || ms < at {
				oldest, at = i, ms
			}
		}
		if oldest < 0 {
			return // all but one are under way, which queueRoom and the harness bound
		}
		h.rec.Clients = slices.Delete(h.rec.Clients, oldest, oldest+1)
		h.rec.ClientsDropped = max(h.rec.ClientsDropped, at)
	}
}

// settleClient writes how the message of op went: its ref, or nothing of
// it when the harness certainly does not have it. Owner goroutine.
func (h *Host) settleClient(op *clientSend, ref harness.TurnRef, err error) {
	select {
	case <-op.gone:
	default:
		return // it never went, and the record says nothing of it
	}
	i := h.clientAt(op.id)
	switch {
	case i < 0:
	case err == nil:
		h.rec.Clients[i].Ref = ref
		if err := h.saveRecord(); err != nil {
			h.logf("the record of %s: %v", h.id, err)
			return
		}
		h.step(stepSettled)
		if op.id == h.id {
			h.preparedDone()
		}
	case errors.Is(err, harness.ErrMaybeSent):
		// It stays pending.
	default:
		h.rec.Clients = slices.Delete(h.rec.Clients, i, i+1)
		h.writeRecord()
	}
}

// The steps of a message under a client id at which a test kills the host
// (Options.step).
const (
	stepAdmitted = "admitted" // the owner admitted the id
	stepPending  = "pending"  // about to write it as pending
	stepPended   = "pended"   // written as pending; the harness gets the message next
	stepReturned = "returned" // the harness took the message; its ref is not written
	stepSettled  = "settled"  // the ref is written; no reply yet
)

// step tells a test that the host is at name.
func (h *Host) step(name string) {
	if h.o.step != nil {
		h.o.step(name)
	}
}

// AnswerToken answers the open request of token. The owner looks for it in
// the same step that picks the session, so the request is one of that
// session, and the answer carries the request's serial: the driver, which
// may have seen the request resolved and its id used again before the owner
// has, answers that request or none (harness.ErrNoRequest).
func (l local) AnswerToken(ctx context.Context, token string, a harness.Answer) error {
	h := l.h
	var req harness.Request
	var open bool
	s, err := l.session(ctx, callOther, func() <-chan struct{} {
		i := slices.IndexFunc(h.st.Requests, func(r harness.Request) bool { return token != "" && r.Token == token })
		if open = i >= 0; open {
			req = h.st.Requests[i]
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !open {
		return conv.ErrSuperseded
	}
	a.Serial = req.Serial
	err = s.Answer(ctx, req.ID, a)
	if errors.Is(err, harness.ErrNoRequest) || errors.Is(err, harness.ErrClosed) {
		return conv.ErrSuperseded // answered or withdrawn meanwhile, or its harness has gone
	}
	return err
}
