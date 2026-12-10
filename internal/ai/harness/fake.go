package harness

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Fake is a scriptable in-memory Session for the tests of the host and the
// TUI. A test pushes events, which Events delivers numbered as a driver's
// would be, and reads back every call the code under test made. It is
// safe for concurrent use.
type Fake struct {
	em *Emitter

	mu       sync.Mutex
	info     SessionInfo
	calls    []Call
	fail     map[string]error
	complete func(prefix string) []string
	turns    int
	ended    bool
}

// Call is one recorded call of a Fake's methods. Method is the method's
// name; the fields its arguments set are filled, the others are zero.
type Call struct {
	Method       string
	Input        Input   // Send
	Ref          TurnRef // Send: the ref it returned
	CancelQueued bool    // Interrupt
	RequestID    string  // Answer
	Answer       Answer  // Answer
	Model        string  // SetModel
	Effort       string  // SetModel
	Name, Args   string  // Command
	Prefix       string  // Complete
}

// The names of the methods of a Session, as Call.Method and FailNext spell
// them.
const (
	CallSend      = "Send"
	CallInterrupt = "Interrupt"
	CallAnswer    = "Answer"
	CallSetModel  = "SetModel"
	CallCompact   = "Compact"
	CallCommand   = "Command"
	CallComplete  = "Complete"
	CallClose     = "Close"
)

// NewFake returns a Fake that reports info. Its events are stamped with
// the fixed time of FakeTime, so a test can compare them whole.
func NewFake(info SessionInfo) *Fake {
	return &Fake{em: NewEmitter(func() time.Time { return FakeTime }), info: info, fail: map[string]error{}}
}

// FakeTime is the At of every event of a Fake.
var FakeTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var _ Session = (*Fake)(nil)

// Push delivers an event as the harness would have sent it; Seq, At and
// Kind are filled. It blocks while the buffer of Events is full and
// returns false once the Fake has ended.
func (f *Fake) Push(ev Event) bool { return f.em.Emit(ev) }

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

// record checks the context, the end and a scripted failure, then records
// c. The lock is held by the caller.
func (f *Fake) record(ctx context.Context, c Call) error {
	if err := ctx.Err(); err != nil {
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
	return ref, nil
}

func (f *Fake) Interrupt(ctx context.Context, cancelQueued bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.record(ctx, Call{Method: CallInterrupt, CancelQueued: cancelQueued})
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
	return f.record(ctx, Call{Method: CallCompact})
}

func (f *Fake) Command(ctx context.Context, name, args string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.record(ctx, Call{Method: CallCommand, Name: name, Args: args})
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
type FakeDriver struct {
	Harness   Name
	ProbeInfo Info
	ProbeErr  error
	StartErr  error

	mu      sync.Mutex
	started []*Fake
	options []Options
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
	f := NewFake(SessionInfo{Harness: d.Harness, ID: o.Resume, Cwd: o.Cwd, Model: o.Model, Effort: o.Effort})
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
