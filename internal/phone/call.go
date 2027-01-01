package phone

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// requestWait is how long a call waits for its request after the ready
// line.
const requestWait = 30 * time.Second

// handlers are the methods this build has, which info names.
func (o *Options) handlers() map[string]Handler {
	hs := map[string]Handler{
		phonewire.MethodInfo:        o.info,
		phonewire.MethodItems:       o.items,
		phonewire.MethodPushSet:     o.pushSet,
		phonewire.MethodPushTest:    o.pushTest,
		phonewire.MethodPushStatus:  o.pushStatus,
		phonewire.MethodAIStart:     o.aiStart,
		phonewire.MethodWorktreeAdd: o.worktreeAdd,
		phonewire.MethodImagePut:    o.imagePut,
		phonewire.MethodImageGet:    o.imageGet,
	}
	if o.Review != nil {
		hs[phonewire.MethodWorktreeDiff] = o.worktreeDiff
	}
	if o.Plan != nil {
		hs[phonewire.MethodWorktreePlan] = o.worktreePlan
	}
	if o.Merge != nil {
		hs[phonewire.MethodWorktreeMerge] = o.worktreeMerge
	}
	return hs
}

// call serves one method: the ready line, one request, one reply. The app
// going away ends nothing (docs/mobile-protocol.md, section 8), so a
// broken pipe and a hangup end nothing: a merge runs to its end.
func (o *Options) call(dev phonewire.Device, method string, stdin io.Reader, stdout io.Writer) (code int, result string) {
	// Taken and dropped rather than ignored, which git would inherit.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE, syscall.SIGHUP)
	if ready(stdout) != nil {
		return 1, "ended"
	}
	type read struct {
		m   proto.Msg
		err error
	}
	got := make(chan read, 1)
	go func() {
		m, err := proto.ReadMsg(stdin)
		got <- read{m, err}
	}()
	var m proto.Msg
	select {
	case r := <-got:
		if r.err != nil {
			return 1, "no request"
		}
		m = r.m
	case <-time.After(requestWait):
		return 1, "silent"
	}
	reply, after, err := o.answer(Caller{Device: dev, In: stdin, Out: stdout}, method, m)
	id := max(m.ID, 1)
	if err != nil {
		var ce *CallError
		if !errors.As(err, &ce) {
			ce = &CallError{proto.CodeInternal, err.Error()}
			if errors.Is(err, context.DeadlineExceeded) {
				ce.Text = "the machine did not finish in time"
			}
		}
		if proto.WriteMsg(stdout, proto.ErrReply(id, ce.Code, cut(ce.Text, maxErrText))) != nil {
			return 1, ce.Code + " unread"
		}
		return 0, ce.Code
	}
	if err := proto.WriteMsg(stdout, proto.OKReply(id, reply)); err != nil {
		return 1, "ok unread"
	}
	if after != nil {
		if err := after(stdout); err != nil {
			return 1, "ok cut short"
		}
	}
	return 0, "ok"
}

// maxErrText bounds the text of an err: what git or a hook said is at most
// 4 KiB (devgit.MergeError).
const maxErrText = 5 << 10

// answer runs the method within its time. A handler that does not return
// by then is left behind: the process ends with the reply. Only a merge is
// waited for to its end. It looks at ctx until main is about to move, and
// what became of it after that must be kept (keepMerge) and told.
func (o *Options) answer(c Caller, method string, m proto.Msg) (any, func(io.Writer) error, error) {
	if m.T != method {
		return nil, nil, &CallError{proto.CodeInvalid, "the request is not the method of the channel"}
	}
	h, ok := o.handlers()[method]
	if !ok {
		return nil, nil, &CallError{proto.CodeUnsupported, "this build of devtools does not know " + method}
	}
	seconds := 30
	for _, x := range phonewire.Methods {
		if x.Name == method {
			seconds = x.Seconds
		}
	}
	ctx, cancel := withTime(seconds)
	defer cancel()
	type result struct {
		ok    any
		after func(io.Writer) error
		err   error
	}
	done := make(chan result, 1)
	go func() {
		ok, after, err := h(ctx, c, m)
		done <- result{ok, after, err}
	}()
	select {
	case r := <-done:
		return r.ok, r.after, r.err
	case <-ctx.Done():
	}
	if method == phonewire.MethodWorktreeMerge {
		r := <-done
		return r.ok, r.after, r.err
	}
	// A handler that looks at ctx says itself what became of it.
	select {
	case r := <-done:
		return r.ok, r.after, r.err
	case <-time.After(5 * time.Second):
		return nil, nil, ctx.Err()
	}
}

// decode reads the request m into v.
func decode(m proto.Msg, v any) error {
	if err := m.Decode(v); err != nil {
		return invalid("the request cannot be read")
	}
	return nil
}

func invalid(text string) error { return &CallError{proto.CodeInvalid, text} }
