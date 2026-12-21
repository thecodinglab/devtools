package harness

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Fake is a scriptable in-memory Session for the tests of the host and the
// TUI. A test pushes events, which Events delivers numbered as a driver's
// would be, and reads back every call the code under test made. It is
// safe for concurrent use.
//
// It holds messages as a driver does: a Send with Queue while a turn it
// pushed runs (started and not ended) is held until a pushed turn starts
// with its ref, Withdraw takes it back, or an Interrupt that cancels the
// queue drops it. With SetAdvance it starts the first held message itself
// when the pushed end of a turn leaves none running, in the same step, as
// the drivers do.
//
// It implements Reviewer as codex's session does: Review records the
// target and returns the next ref of Send, which a test pushes as the
// review's turn, and refuses a review while a pushed turn runs. A test
// that plays a harness without reviews, or a codex too old for them,
// makes it fail with FailNext(CallReview, errors.ErrUnsupported).
type Fake struct {
	em *Emitter

	mu       sync.Mutex
	info     SessionInfo
	calls    []Call
	fail     map[string]error
	complete func(prefix string) []string
	turns    int
	ended    bool
	running  map[string]bool // the turns pushed started and not ended
	held     []Held
	advance  bool
	commands bool   // Compact and Command are held as slash commands, as claude's driver holds them
	noCtx    bool   // calls do not look at their context
	mute     bool   // Interrupt is recorded and then waits for its context: the harness does not answer it
	onTake   func() // OnWithdraw: runs as Withdraw returns
}

// Call is one recorded call of a Fake's methods. Method is the method's
// name; the fields its arguments set are filled, the others are zero.
type Call struct {
	Method       string
	Input        Input        // Send
	Ref          TurnRef      // Send: the ref it returned
	Refs         []TurnRef    // Withdraw: the refs it was given, nil for all
	CancelQueued bool         // Interrupt
	RequestID    string       // Answer
	Answer       Answer       // Answer
	Model        string       // SetModel
	Effort       string       // SetModel
	Name, Args   string       // Command
	Prefix       string       // Complete
	Review       ReviewTarget // Review; Ref is the ref it returned
}

// The names of the methods of a Session, as Call.Method and FailNext spell
// them.
const (
	CallSend      = "Send"
	CallInterrupt = "Interrupt"
	CallWithdraw  = "Withdraw"
	CallAnswer    = "Answer"
	CallSetModel  = "SetModel"
	CallCompact   = "Compact"
	CallCommand   = "Command"
	CallComplete  = "Complete"
	CallReview    = "Review"
	CallClose     = "Close"
)

// NewFake returns a Fake that reports info. Its events are stamped with
// the fixed time of FakeTime, so a test can compare them whole.
func NewFake(info SessionInfo) *Fake {
	return &Fake{em: NewEmitter(func() time.Time { return FakeTime }), info: info, fail: map[string]error{}, running: map[string]bool{}}
}

// FakeTime is the At of every event of a Fake.
var FakeTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var (
	_ Session  = (*Fake)(nil)
	_ Reviewer = (*Fake)(nil)
)

// Push delivers an event as the harness would have sent it; Seq, At and
// Kind are filled. It blocks while the buffer of Events is full and
// returns false once the Fake has ended. A turn's start or end is noted
// for the held messages; with SetAdvance, the end of the last running
// turn starts the first held message, whose start Push delivers after the
// end, as a turn of the id "held-" and its ref.
func (f *Fake) Push(ev Event) bool {
	var next *Held
	f.mu.Lock()
	if t := ev.Turn; t != nil {
		if t.Phase == TurnStarted {
			f.running[t.ID] = true
			f.held = slices.DeleteFunc(f.held, func(h Held) bool { return h.Ref != "" && h.Ref == t.Ref })
		} else {
			delete(f.running, t.ID)
			if f.advance && len(f.running) == 0 && len(f.held) > 0 {
				h := f.held[0]
				f.held = f.held[1:]
				next = &h
				f.running["held-"+string(h.Ref)] = true
			}
		}
	}
	f.mu.Unlock()
	if !f.em.Emit(ev) {
		return false
	}
	if next != nil {
		return f.em.Emit(Event{Turn: &Turn{ID: "held-" + string(next.Ref), Ref: next.Ref, Phase: TurnStarted}})
	}
	return true
}

// OnWithdraw makes fn run as each Withdraw returns, after it took the
// messages back: a test gives up a call there, while the driver held
// them. fn must not call the Fake.
func (f *Fake) OnWithdraw(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onTake = fn
}

// SetAdvance makes the Fake start the first held message when the end of
// a turn leaves none running, as the drivers do.
func (f *Fake) SetAdvance(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.advance = on
}

// SetCommandsAsMessages makes Compact and Command behave as claude's
// driver: while a turn pushed runs, each is held as a message, marked as
// its command (Held.Command, Compact as "compact"), under the next ref of
// Send.
func (f *Fake) SetCommandsAsMessages(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = on
}

// SetIgnoreContext makes every call go on whatever its context, as a
// driver's call may that changes only the driver's own state: one made
// with an ended context is recorded and takes effect.
func (f *Fake) SetIgnoreContext(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noCtx = on
}

// SetInterruptUnanswered makes Interrupt behave as a driver's whose
// harness never answers the interrupt: it is recorded, and then it waits
// for its context to end, whatever SetIgnoreContext says, and returns
// the context's error, dropping nothing.
func (f *Fake) SetInterruptUnanswered(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mute = on
}

// End closes Events as a harness that exits does. Every method then
// returns ErrClosed.
func (f *Fake) End() {
	f.mu.Lock()
	f.ended = true
	f.mu.Unlock()
	f.em.Close()
}

// FailNext makes the next call of method (CallSend ...) return err
// instead of being recorded.
func (f *Fake) FailNext(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[method] = err
}

// SetComplete sets what Complete answers; without it Complete answers
// nothing.
func (f *Fake) SetComplete(fn func(prefix string) []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.complete = fn
}

// SetInfo replaces what Info reports.
func (f *Fake) SetInfo(info SessionInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.info = info
}

// Calls returns a copy of every recorded call, in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// record checks the context (unless SetIgnoreContext), the end and a
// scripted failure, then records c. The lock is held by the caller.
func (f *Fake) record(ctx context.Context, c Call) error {
	if err := ctx.Err(); err != nil && !f.noCtx {
		return err
	}
	if f.ended {
		return ErrClosed
	}
	if err, ok := f.fail[c.Method]; ok {
		delete(f.fail, c.Method)
		return err
	}
	f.calls = append(f.calls, c)
	return nil
}

// Events returns the pushed events.
func (f *Fake) Events() <-chan Event { return f.em.Events() }

// Send records the input and returns the refs "turn-1", "turn-2" and so on.
func (f *Fake) Send(ctx context.Context, in Input) (TurnRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := TurnRef(fmt.Sprintf("turn-%d", f.turns+1))
	if err := f.record(ctx, Call{Method: CallSend, Input: in, Ref: ref}); err != nil {
		return "", err
	}
	f.turns++
	if in.Delivery == Queue && len(f.running) > 0 {
		f.held = append(f.held, Held{Ref: ref, Input: in})
	}
	return ref, nil
}

// Interrupt records the call; cancelQueued drops the held messages, each
// with a notice of code NoticeDropped that names it, as the drivers do.
// With SetInterruptUnanswered it then waits for ctx instead.
func (f *Fake) Interrupt(ctx context.Context, cancelQueued bool) error {
	f.mu.Lock()
	if err := f.record(ctx, Call{Method: CallInterrupt, CancelQueued: cancelQueued}); err != nil {
		f.mu.Unlock()
		return err
	}
	if f.mute {
		f.mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	var dropped []Held
	if cancelQueued {
		dropped, f.held = f.held, nil
	}
	f.mu.Unlock()
	for _, h := range dropped {
		f.em.Emit(Event{Notice: &Notice{Level: NoticeDebug, Code: NoticeDropped, Ref: h.Ref}})
	}
	return nil
}

// Withdraw records the call and takes the held messages back, or those of
// refs alone, the others kept held in order.
func (f *Fake) Withdraw(refs ...TurnRef) ([]Held, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fn := f.onTake; fn != nil {
		defer fn()
	}
	if err := f.record(context.Background(), Call{Method: CallWithdraw, Refs: slices.Clone(refs)}); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		out := f.held
		f.held = nil
		return out, nil
	}
	var out, kept []Held
	for _, h := range f.held {
		if slices.Contains(refs, h.Ref) {
			out = append(out, h)
		} else {
			kept = append(kept, h)
		}
	}
	f.held = kept
	return out, nil
}

// Held returns the messages the Fake holds, in order.
func (f *Fake) Held() []Held {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.held)
}

// Review records the target and returns the next ref of Send ("turn-3"
// after two Sends). A target that fails ReviewTarget.Check is refused, as
// the drivers refuse it, and so is a review while a turn the test pushed
// runs (started and not ended), with ErrReviewBusy as codex's session
// refuses it; neither is recorded or takes a ref, and a FailNext waits for
// a review that is let through. It holds nothing: a test pushes the
// review's turn with the ref.
func (f *Fake) Review(ctx context.Context, t ReviewTarget) (TurnRef, error) {
	if err := t.Check(); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.running) > 0 && !f.ended {
		return "", ErrReviewBusy
	}
	ref := TurnRef(fmt.Sprintf("turn-%d", f.turns+1))
	if err := f.record(ctx, Call{Method: CallReview, Review: t, Ref: ref}); err != nil {
		return "", err
	}
	f.turns++
	return ref, nil
}

func (f *Fake) Answer(ctx context.Context, requestID string, a Answer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.record(ctx, Call{Method: CallAnswer, RequestID: requestID, Answer: a})
}

func (f *Fake) SetModel(ctx context.Context, model, effort string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.record(ctx, Call{Method: CallSetModel, Model: model, Effort: effort})
}

func (f *Fake) Compact(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record(ctx, Call{Method: CallCompact}); err != nil {
		return err
	}
	f.holdCommand("compact", "")
	return nil
}

func (f *Fake) Command(ctx context.Context, name, args string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record(ctx, Call{Method: CallCommand, Name: name, Args: args}); err != nil {
		return err
	}
	f.holdCommand(name, args)
	return nil
}

// holdCommand holds the slash command name with args while a turn runs,
// when SetCommandsAsMessages is on. The lock is held by the caller.
func (f *Fake) holdCommand(name, args string) {
	if !f.commands || len(f.running) == 0 {
		return
	}
	f.turns++
	text := "/" + name
	if args != "" {
		text += " " + args
	}
	f.held = append(f.held, Held{Ref: TurnRef(fmt.Sprintf("turn-%d", f.turns)), Input: Input{Text: text}, Command: name, Args: args})
}

func (f *Fake) Complete(ctx context.Context, prefix string) ([]string, error) {
	f.mu.Lock()
	err := f.record(ctx, Call{Method: CallComplete, Prefix: prefix})
	complete := f.complete
	f.mu.Unlock()
	if err != nil || complete == nil {
		return nil, err
	}
	// Called without the lock, so that it may look at the Fake.
	return complete(prefix), nil
}

func (f *Fake) Info() SessionInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info
}

// Close records the call and ends the Fake. A second Close returns
// ErrClosed.
func (f *Fake) Close() error {
	f.mu.Lock()
	err := f.record(context.Background(), Call{Method: CallClose})
	if err == nil {
		// Ended under the same lock, so that a Close racing this one
		// finds it ended.
		f.ended = true
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	f.em.Close()
	return nil
}

// FakeDriver is a Driver whose sessions are Fakes, for the tests of the
// host. Probe returns ProbeInfo and ProbeErr; Start returns StartErr, or a
// new Fake reporting the options' cwd and model, which Started then lists.
// It never touches its Spawner.
//
// Options records every Start's options, Fork among them. A Fake started
// with Fork reports a new session id, "fork-1" for the driver's first
// fork and so on, never Resume, as the drivers report the forked
// session's own; Fork without Resume fails with ErrForkWithoutResume, as
// the drivers fail it.
//
// CutErr, when set, is what a Start with Options.Cut returns, as a driver
// returns ErrNoCut for a session it cannot cut there; the options are
// recorded all the same.
type FakeDriver struct {
	Harness   Name
	ProbeInfo Info
	ProbeErr  error
	StartErr  error
	CutErr    error

	mu      sync.Mutex
	started []*Fake
	options []Options
	forks   int
}

var _ Driver = (*FakeDriver)(nil)

func (d *FakeDriver) Name() Name { return d.Harness }

func (d *FakeDriver) Probe(ctx context.Context, sp Spawner) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	return d.ProbeInfo, d.ProbeErr
}

func (d *FakeDriver) Start(ctx context.Context, sp Spawner, o Options) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.options = append(d.options, o)
	if d.StartErr != nil {
		return nil, d.StartErr
	}
	if err := o.CheckFork(); err != nil {
		return nil, err
	}
	if o.Cut != nil && d.CutErr != nil {
		return nil, d.CutErr
	}
	id := o.Resume
	if o.Fork {
		d.forks++
		id = fmt.Sprintf("fork-%d", d.forks)
	}
	f := NewFake(SessionInfo{Harness: d.Harness, ID: id, Cwd: o.Cwd, Model: o.Model, Effort: o.Effort})
	d.started = append(d.started, f)
	return f, nil
}

// Started returns the Fakes Start returned, in order.
func (d *FakeDriver) Started() []*Fake {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*Fake(nil), d.started...)
}

// Options returns the options of every Start, failed ones included.
func (d *FakeDriver) Options() []Options {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Options(nil), d.options...)
}
