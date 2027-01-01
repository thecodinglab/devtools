package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/proto"
	"devtools/internal/testkit"
)

// clientID returns a version 7 UUID of the time ms, in milliseconds since
// 1970, and the number n.
func clientID(ms int64, n int) string {
	return fmt.Sprintf("%08x-%04x-7000-8000-%012x", ms>>16, ms&0xffff, n)
}

// helperClient is a host in a process of its own, so that a test can kill
// it: it starts or resumes the conversation of its arguments, sends a
// message under a client id over its own endpoint, kills itself with
// SIGKILL at the step named, and otherwise prints what the message got.
// Its harness appends a line to a file for each message it gets.
const helperClient = "ai-host-client"

// clientRun is the argument of helperClient, as JSON. Step is one of the
// steps of client.go or "inside", between the harness's write of the
// message and its return.
type clientRun struct {
	State, Cwd, ID, Client, Step, Sent string
	Resume                             bool
	Prepared                           bool // the message is the prepared conversation's: it goes in Start
}

func runClient(args []string) int {
	var r clientRun
	if len(args) != 1 || json.Unmarshal([]byte(args[0]), &r) != nil {
		return 2
	}
	kill := func(step string) {
		if step == r.Step {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {} // the signal ends the process here, never a step later
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := Start(ctx, Options{
		ID: r.ID, Resume: r.Resume, Dir: store.At(r.State), Cwd: r.Cwd, Machine: "test", MCPCommand: testMCPCommand,
		Drivers: map[harness.Name]func([]string) harness.Driver{
			harness.Claude: func([]string) harness.Driver {
				return sentDriver{path: r.Sent, inside: func() { kill("inside") }}
			},
		},
		Log:  func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) },
		step: kill,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { h.Stop(); <-h.Done() }()
	if r.Prepared {
		fmt.Println("started")
		return 0
	}
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer cl.Close()
	if _, err := cl.Hello(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	kill("before")
	ref, err := cl.SendClient(ctx, harness.Input{Text: "once"}, r.Client)
	if err != nil {
		fmt.Printf("err %s\n", codeOf(err))
		return 0
	}
	kill("replied")
	fmt.Printf("ref %s\n", ref)
	return 0
}

// run runs the helper and returns what it printed.
func (r clientRun) run(t *testing.T) (string, error) {
	t.Helper()
	arg, _ := json.Marshal(r)
	argv, env := testkit.HelperCommand(helperClient, string(arg))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(testkit.CleanEnv(t.TempDir(), env...), EnvInhibit+"=0")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Logf("the host said:\n%s", stderr.String())
	}
	return strings.TrimSpace(string(out)), err
}

// runKilled runs the helper, which must end at its Step.
func (r clientRun) runKilled(t *testing.T) {
	t.Helper()
	_, err := r.run(t)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the host ended with %v, not killed at %q", err, r.Step)
	}
}

// sent is how many messages the harnesses of the helper got.
func (r clientRun) sent(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(r.Sent)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(b), "once\n")
}

// sentDriver is a driver whose session appends a line to the file path for
// each message it gets, and calls inside after it.
type sentDriver struct {
	path   string
	inside func()
}

func (sentDriver) Name() harness.Name { return harness.Claude }

func (sentDriver) Probe(context.Context, harness.Spawner) (harness.Info, error) {
	return harness.Info{}, nil
}

func (d sentDriver) Start(context.Context, harness.Spawner, harness.Options) (harness.Session, error) {
	return &sentSession{Fake: harness.NewFake(harness.SessionInfo{Harness: harness.Claude}), d: d}, nil
}

type sentSession struct {
	*harness.Fake
	d sentDriver
}

func (s *sentSession) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	f, err := os.OpenFile(s.d.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(in.Text + "\n"); err != nil {
		return "", err
	}
	s.d.inside()
	return s.Fake.Send(ctx, in)
}

func TestAMessageRepeatedAfterItsHostWasKilledAtAnyStepGoesAtMostOnce(t *testing.T) {
	for _, c := range []struct {
		step   string
		before int    // the messages the harness got from the host that was killed
		want   string // what the repeat gets
		after  int    // the messages the harnesses got in all
	}{
		{"before", 0, "ref ", 1},
		{stepAdmitted, 0, "ref ", 1},
		{stepPending, 0, "ref ", 1},
		{stepPended, 0, "err " + wire.CodeUncertain, 0},
		{"inside", 1, "err " + wire.CodeUncertain, 1},
		{stepReturned, 1, "err " + wire.CodeUncertain, 1},
		{stepSettled, 1, "ref turn-1", 1},
		{"replied", 1, "ref turn-1", 1},
	} {
		t.Run(c.step, func(t *testing.T) {
			t.Parallel()
			r := clientRun{
				State: shortDir(t).Root(), Cwd: t.TempDir(), ID: store.NewID(), Client: clientID(time.Now().UnixMilli(), 1),
				Step: c.step, Sent: filepath.Join(t.TempDir(), "sent"),
			}
			r.runKilled(t)
			if n := r.sent(t); n != c.before {
				t.Fatalf("the harness got the message %d times before the repeat, want %d", n, c.before)
			}
			// Twice: the answer of a repeat is the answer of the next one.
			r.Resume, r.Step = true, ""
			for range 2 {
				out, err := r.run(t)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(out, c.want) {
					t.Fatalf("the repeat got %q, want %q", out, c.want)
				}
				if n := r.sent(t); n != c.after {
					t.Fatalf("the harness got the message %d times, want %d", n, c.after)
				}
			}
		})
	}
}

// slowSession is a fake whose Send waits for release after it took the
// message, and then returns err when it is set.
type slowSession struct {
	*harness.Fake
	took    chan struct{}
	release chan error
}

func (s *slowSession) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	s.took <- struct{}{}
	select {
	case err := <-s.release:
		if err != nil {
			return "", err
		}
	case <-ctx.Done():
		return "", harness.MaybeSent(ctx.Err())
	}
	return s.Fake.Send(context.Background(), in)
}

// slowHost starts a host on a slowSession.
func slowHost(t *testing.T) (*Host, *slowSession) {
	t.Helper()
	s := &slowSession{
		Fake: harness.NewFake(harness.SessionInfo{Harness: harness.Claude}),
		took: make(chan struct{}, 8), release: make(chan error, 8),
	}
	o := options(t, newFakes())
	o.Drivers = map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func([]string) harness.Driver { return sessionDriver{s} },
	}
	return start(t, o), s
}

// sessionDriver starts the session it holds.
type sessionDriver struct{ s harness.Session }

func (sessionDriver) Name() harness.Name { return harness.Claude }

func (sessionDriver) Probe(context.Context, harness.Spawner) (harness.Info, error) {
	return harness.Info{}, nil
}

func (d sessionDriver) Start(context.Context, harness.Spawner, harness.Options) (harness.Session, error) {
	return d.s, nil
}

func TestARepeatOnAnotherConnectionJoinsTheMessageUnderWay(t *testing.T) {
	h, s := slowHost(t)
	id := clientID(time.Now().UnixMilli(), 1)
	type answer struct {
		ref harness.TurnRef
		err error
	}
	answers := make(chan answer, 3)
	send := func(cl *wire.Client) {
		ref, err := cl.SendClient(context.Background(), harness.Input{Text: "once"}, id)
		answers <- answer{ref, err}
	}
	first := dial(t, h)
	go send(first)
	<-s.took
	// The connection of the first is lost while the harness has the message:
	// the message goes on, and the repeats get its ref.
	first.Close()
	if a := <-answers; a.err == nil {
		t.Fatal("the closed connection got an answer")
	}
	go send(dial(t, h))
	go send(dial(t, h))
	time.Sleep(50 * time.Millisecond) // both wait; one that did not would have the harness take it
	s.release <- nil
	for range 2 {
		if a := <-answers; a.err != nil || a.ref != "turn-1" {
			t.Fatalf("a repeat got %q, %v", a.ref, a.err)
		}
	}
	if n := len(s.took); n != 0 || len(sends(s.Fake)) != 1 {
		t.Fatalf("the harness got the message %d times more and holds %q", n, sends(s.Fake))
	}
	r, err := h.dir.ReadRecord(h.ID())
	if err != nil || !slices.Equal(r.Clients, []store.Client{{ID: id, Ref: "turn-1"}}) {
		t.Fatalf("the record keeps %+v (%v)", r.Clients, err)
	}
}

func TestAMessageWhoseHarnessEndedOverItStaysUncertainAndARefusedOneMayGoAgain(t *testing.T) {
	h, s := slowHost(t)
	cl := dial(t, h)
	now := time.Now().UnixMilli()
	lost, refused := clientID(now, 1), clientID(now, 2)
	ctx := context.Background()

	s.release <- harness.MaybeSent(harness.ErrClosed)
	for range 2 {
		if _, err := cl.SendClient(ctx, harness.Input{Text: "lost"}, lost); codeOf(err) != wire.CodeUncertain {
			t.Fatalf("a message the harness may have got: %v", err)
		}
	}
	<-s.took
	s.release <- errors.New("the harness does not take it")
	if _, err := cl.SendClient(ctx, harness.Input{Text: "refused"}, refused); err == nil || codeOf(err) == wire.CodeUncertain {
		t.Fatalf("a message the harness refused: %v", err)
	}
	<-s.took
	s.release <- nil
	if ref, err := cl.SendClient(ctx, harness.Input{Text: "refused"}, refused); err != nil || ref != "turn-1" {
		t.Fatalf("the refused message again: %q, %v", ref, err)
	}
	<-s.took
	if len(s.took) != 0 {
		t.Fatal("the harness got a message more than it was sent")
	}
}

func TestACancelledMessageIsUncertainOnlyOnceTheHarnessHasIt(t *testing.T) {
	h, s := slowHost(t)
	id := clientID(time.Now().UnixMilli(), 1)
	cs := h.Conversation().(conv.ClientSender)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := cs.SendClient(ctx, harness.Input{Text: "once"}, id)
		errc <- err
	}()
	<-s.took
	cancel()
	if err := <-errc; !errors.Is(err, conv.ErrUncertain) {
		t.Fatalf("cancelled after the harness took it: %v", err)
	}
	s.release <- nil
	if ref, err := cs.SendClient(context.Background(), harness.Input{Text: "once"}, id); err != nil || ref != "turn-1" {
		t.Fatalf("asked again: %q, %v", ref, err)
	}
}

// The app takes any code but uncertain as "it was not sent".
func TestARepeatThatGivesUpIsUncertainOnceTheMessageMayHaveGone(t *testing.T) {
	h, s := slowHost(t)
	id := clientID(time.Now().UnixMilli(), 1)
	first := dial(t, h)
	in := harness.Input{Text: "once"}
	sent := make(chan error, 1)
	go func() { _, err := first.SendClient(context.Background(), in, id); sent <- err }()
	<-s.took

	// It joined the message the harness has, and is cancelled.
	cs := h.Conversation().(conv.ClientSender)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := cs.SendClient(ctx, in, id); !errors.Is(err, conv.ErrUncertain) {
		t.Fatalf("a repeat that joined and gave up: %v", err)
	}
	// Its context has ended before the host looks at it.
	if _, err := cs.SendClient(ctx, in, id); !errors.Is(err, conv.ErrUncertain) {
		t.Fatalf("a repeat that gave up before: %v", err)
	}
	// ai.cancel of one that joined it, and of one that waits behind that
	// call; and one more than a connection may have waiting.
	c := rawView(t, h)
	last := uint64(wire.MaxQueuedSends + 2)
	for i := uint64(2); i <= last; i++ {
		if err := proto.WriteMsg(c, proto.Request(i, wire.Send{Text: "once", Client: id})); err != nil {
			t.Fatal(err)
		}
	}
	for i := uint64(2); i <= last; i++ {
		if err := proto.WriteMsg(c, proto.Request(1000+i, wire.Cancel{Request: i})); err != nil {
			t.Fatal(err)
		}
	}
	replies := rawReplies(t, c, int(2*(last-1)))
	for i := uint64(2); i <= last; i++ {
		if r, _ := proto.AsReply(replies[i]); r.Code != wire.CodeUncertain {
			t.Fatalf("the repeat %d got %+v", i, r)
		}
	}
	s.release <- nil
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	// Once it has a ref, that is the answer, whatever ended meanwhile.
	if ref, err := cs.SendClient(ctx, in, id); err != nil || ref != "turn-1" {
		t.Fatalf("a repeat that gave up after the ref: %q, %v", ref, err)
	}
	stop(t, h)
	if ref, err := cs.SendClient(context.Background(), in, id); err != nil || ref != "turn-1" {
		t.Fatalf("a repeat after the host ended: %q, %v", ref, err)
	}
	if _, err := cs.SendClient(context.Background(), in, clientID(time.Now().UnixMilli(), 2)); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("a new message after the host ended: %v", err)
	}
	if len(sends(s.Fake)) != 1 {
		t.Fatalf("the harness got %q", sends(s.Fake))
	}
}

func TestAMessageWaitingForASwitchGoesToTheCallerThatStillWaits(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	// A switch waits for the turn of a plain message.
	if _, err := h.Conversation().Send(context.Background(), harness.Input{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	fake := f.claude.Started()[0]
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: "turn-1", Phase: harness.TurnStarted}})
	switched := make(chan error, 1)
	go func() {
		switched <- h.Conversation().Switch(context.Background(), conv.SwitchTo{Harness: harness.Codex})
	}()
	waitFor(t, "the switch", func() bool { return aSwitchRuns(t, h) })

	id := clientID(time.Now().UnixMilli(), 1)
	cs := h.Conversation().(conv.ClientSender)
	ctx, cancel := context.WithCancel(context.Background())
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := cs.SendClient(ctx, harness.Input{Text: "once"}, id); first <- err }()
	waitFor(t, "the message under way", func() bool {
		var n int
		h.do(context.Background(), func() { n = len(h.sending) })
		return n == 1
	})
	go func() {
		_, err := cs.SendClient(context.Background(), harness.Input{Text: "once"}, id)
		second <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("given up while it waited: %v", err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: "turn-1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatalf("the caller that waited on: %v", err)
	}
	if got := sends(f.codex.Started()[0]); !slices.Equal(got, []string{"once"}) {
		t.Fatalf("codex got %q", got)
	}
}

func TestAMessageIsNotSentWhenTheRecordCannotBeWritten(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cl := dial(t, h)
	id := clientID(time.Now().UnixMilli(), 1)
	dir := filepath.Dir(h.dir.RecordPath(h.ID()))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if _, err := os.CreateTemp(dir, "x"); err == nil {
		t.Skip("this user writes to a directory without the permission")
	}
	if _, err := cl.SendClient(context.Background(), harness.Input{Text: "once"}, id); codeOf(err) != "internal" {
		t.Fatalf("the message got %v", err)
	}
	if got := sends(f.claude.Started()[0]); len(got) != 0 {
		t.Fatalf("the harness got %q", got)
	}
	os.Chmod(dir, 0o700)
	if _, err := cl.SendClient(context.Background(), harness.Input{Text: "once"}, id); err != nil {
		t.Fatalf("the message asked again once the record can be written: %v", err)
	}
	if st := h.Conversation().Snapshot().Status; st != conv.Working {
		t.Fatalf("the conversation is %s", st)
	}
}

func TestTheRecordKeepsTheNewestIdsAndRefusesOlderOnes(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cs := h.Conversation().(conv.ClientSender)
	ctx := context.Background()
	send := func(id string) (harness.TurnRef, error) {
		return cs.SendClient(ctx, harness.Input{Text: id, Delivery: harness.Steer}, id)
	}
	fake := f.claude.Started()[0]
	now := time.Now().UnixMilli()
	if _, err := send(h.ID()); err != nil {
		t.Fatalf("the conversation's own id: %v", err)
	}
	for i := range wire.MaxClients + 5 {
		if _, err := send(clientID(now+int64(i), i)); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	n := len(sends(fake))
	// 69 ids and the conversation's own: the six oldest are gone.
	for i := range 6 {
		if _, err := send(clientID(now+int64(i), i)); !errors.Is(err, conv.ErrClientTooOld) {
			t.Fatalf("the id %d let go: %v", i, err)
		}
	}
	if _, err := send(clientID(now-1000, 99)); !errors.Is(err, conv.ErrClientTooOld) {
		t.Fatalf("an unknown id older than one let go: %v", err)
	}
	for i := 6; i < wire.MaxClients+5; i++ {
		if ref, err := send(clientID(now+int64(i), i)); err != nil || ref != harness.TurnRef(fmt.Sprintf("turn-%d", i+2)) {
			t.Fatalf("the id %d kept: %q, %v", i, ref, err)
		}
	}
	if ref, err := send(h.ID()); err != nil || ref != "turn-1" {
		t.Fatalf("the conversation's own id again: %q, %v", ref, err)
	}
	if got := len(sends(fake)); got != n {
		t.Fatalf("the repeats sent %d messages", got-n)
	}
	for _, bad := range []string{"x", store.NewID(), strings.ToUpper(clientID(now, 0xabc))} {
		if _, err := send(bad); !errors.Is(err, conv.ErrBadClient) {
			t.Fatalf("the id %q: %v", bad, err)
		}
	}
	r, err := h.dir.ReadRecord(h.ID())
	if err != nil || len(r.Clients) != wire.MaxClients || r.ClientsDropped != now+5 {
		t.Fatalf("the record keeps %d ids, dropped up to %d (%v)", len(r.Clients), r.ClientsDropped-now, err)
	}
}

// On a connection that has no room for one more call, too.
func TestAnIdThatWasLetGoIsTooOldOnAFullConnection(t *testing.T) {
	h, s := slowHost(t)
	now := time.Now().UnixMilli()
	h.do(context.Background(), func() { h.rec.ClientsDropped = now - 1000 })
	c := rawView(t, h)
	send := func(id uint64, client string) {
		t.Helper()
		if err := proto.WriteMsg(c, proto.Request(id, wire.Send{Text: "x", Client: client})); err != nil {
			t.Fatal(err)
		}
	}
	send(2, clientID(now, 1))
	<-s.took // the sender has it, so the rest waits in the queue
	last := uint64(wire.MaxQueuedSends + 2)
	for i := uint64(3); i < last; i++ {
		send(i, clientID(now, int(i)))
	}
	send(last, clientID(now-2000, 1))
	send(last+1, clientID(now, 99))
	replies := rawReplies(t, c, 2)
	if r, _ := proto.AsReply(replies[last]); r.Code != wire.CodeClientTooOld {
		t.Errorf("an id that was let go: %+v", r)
	}
	if r, _ := proto.AsReply(replies[last+1]); r.Code != proto.CodeInternal {
		t.Errorf("a new one: %+v", r)
	}
	c.Close() // those that wait are dropped with it
	s.release <- nil
}

func TestARequestIsAnsweredByItsTokenAloneAndOnce(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cl := dial(t, h)
	ctx := context.Background()
	fake := f.claude.Started()[0]
	ask := func(serial uint64) string {
		t.Helper()
		sub := h.Conversation().Subscribe()
		defer sub.Close()
		fake.Push(harness.Event{Request: &harness.Request{ID: "q", Serial: serial, Kind: harness.RequestApproval, Decisions: []string{"allow", "deny"}}})
		ev := next(t, sub, "the request", func(ev conv.Event) bool { return ev.Harness != nil && ev.Harness.Request != nil })
		tok := ev.Harness.Request.Token
		st, err := cl.State(ctx)
		if err != nil || len(st.State.Requests) != 1 || st.State.Requests[0].Token != tok || len(tok) != 32 {
			t.Fatalf("the event has the token %q, the state %+v (%v)", tok, st.State.Requests, err)
		}
		return tok
	}
	if _, err := cl.Send(ctx, harness.Input{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: "turn-1", Phase: harness.TurnStarted}})
	old := ask(1)
	if again := ask(1); again != old {
		t.Fatal("the same request said again has another token")
	}
	tr, err := cl.Turn(ctx, "")
	if err != nil || tr.PendingQuestion == nil || tr.PendingQuestion.Request != "q" || tr.PendingQuestion.Token != old {
		t.Fatalf("ai.turn says %+v (%v)", tr.PendingQuestion, err)
	}
	// The harness withdraws it and asks another under the same id.
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q"}})
	tok := ask(2)
	if tok == old {
		t.Fatal("the later request has the token of the earlier one")
	}
	if err := cl.AnswerToken(ctx, "q", old, harness.Answer{Decision: "allow"}); codeOf(err) != wire.CodeSuperseded {
		t.Fatalf("the answer to the request withdrawn: %v", err)
	}
	if err := cl.AnswerToken(ctx, "another", tok, harness.Answer{Decision: "deny"}); err != nil {
		t.Fatal(err)
	}
	var answers []harness.Call
	for _, c := range fake.Calls() {
		if c.Method == harness.CallAnswer {
			answers = append(answers, c)
		}
	}
	if len(answers) != 1 || answers[0].RequestID != "q" || answers[0].Answer.Decision != "deny" || answers[0].Answer.Serial != 2 {
		t.Fatalf("the harness got %+v", answers)
	}
	// The harness knows it is answered before the host does.
	fake.FailNext(harness.CallAnswer, fmt.Errorf("fake: %w", harness.ErrNoRequest))
	if err := cl.AnswerToken(ctx, "q", tok, harness.Answer{Decision: "allow"}); codeOf(err) != wire.CodeSuperseded {
		t.Fatalf("a second answer: %v", err)
	}
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q"}})
	waitFor(t, "the end of the request", func() bool { return len(h.Conversation().Snapshot().Requests) == 0 })
	if err := cl.AnswerToken(ctx, "q", tok, harness.Answer{Decision: "allow"}); codeOf(err) != wire.CodeSuperseded {
		t.Fatalf("an answer after its end: %v", err)
	}
}

func TestTheWelcomeNamesTheFeaturesAndTheStateComesWithinItsBounds(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx := context.Background()
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	w, err := cl.Hello(ctx)
	if err != nil || !slices.Equal(w.Features, []string{"state-limit", "client-id", "request-token"}) {
		t.Fatalf("the welcome names %q (%v)", w.Features, err)
	}
	fake := f.claude.Started()[0]
	for i := range 20 {
		fake.Push(harness.Event{Item: &harness.Item{ID: fmt.Sprintf("i%d", i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "t"}})
	}
	waitFor(t, "the items", func() bool { return len(h.Conversation().Snapshot().Items) == 20 })
	st, err := cl.StateWithin(ctx, wire.State{Limit: 5})
	if err != nil || len(st.State.Items) != 5 || st.State.Omitted != 15 || st.State.Items[4].ID != "i19" {
		t.Fatalf("the state holds %d items, %d omitted (%v)", len(st.State.Items), st.State.Omitted, err)
	}
	if st, err := cl.State(ctx); err != nil || len(st.State.Items) != 20 {
		t.Fatalf("the whole state holds %d items (%v)", len(st.State.Items), err)
	}
}

// A repeat is answered by its id before its images are looked at: the
// files a phone uploaded are removed after a while, and so is the copy of a
// client that asks late.
func TestARepeatIsAnsweredThoughItsImagesAreGone(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h := start(t, o)
	cl := dial(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := clientID(time.Now().UnixMilli(), 1)
	path := writeFile(t, filepath.Join(t.TempDir(), "photo.png"), pngBytes)
	in := harness.Input{Text: "look", Delivery: harness.Queue, Images: []harness.Image{{Path: path}}}
	ref, err := cl.SendClient(ctx, in, client)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if again, err := cl.SendClient(ctx, in, client); err != nil || again != ref {
		t.Fatalf("the repeat got %q, %v; the message %q", again, err, ref)
	}
	if got := sends(f.claude.Started()[0]); len(got) != 1 {
		t.Fatalf("the harness got %d messages", len(got))
	}

	// One pending since a host that died, and one of the host after it.
	pending := clientID(time.Now().UnixMilli(), 2)
	stop(t, h)
	r, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	r.Clients = append(r.Clients, store.Client{ID: pending})
	if err := o.Dir.WriteRecord(r); err != nil {
		t.Fatal(err)
	}
	o.ID, o.Resume = h.ID(), true
	cl = dial(t, start(t, o))
	if again, err := cl.SendClient(ctx, in, client); err != nil || again != ref {
		t.Fatalf("the next host answers the repeat with %q, %v; the message %q", again, err, ref)
	}
	if _, err := cl.SendClient(ctx, in, pending); codeOf(err) != wire.CodeUncertain {
		t.Fatalf("a pending one is answered with %v", err)
	}
}

// Nor is a repeat that comes while the first is still on its way refused
// for a file that went meanwhile.
func TestARepeatJoinsTheFirstThoughItsImagesAreGone(t *testing.T) {
	path := writeFile(t, filepath.Join(t.TempDir(), "photo.png"), pngBytes)
	in := harness.Input{Text: "look", Delivery: harness.Queue, Images: []harness.Image{{Path: path}}}
	at, on := make(chan struct{}), make(chan struct{})
	f := newFakes()
	o := options(t, f)
	o.step = func(name string) {
		if name == stepPended {
			close(at)
			<-on
		}
	}
	h := start(t, o)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := clientID(time.Now().UnixMilli(), 1)
	type answer struct {
		ref harness.TurnRef
		err error
	}
	send := func() <-chan answer {
		cl, c := dial(t, h), make(chan answer, 1)
		go func() { ref, err := cl.SendClient(ctx, in, client); c <- answer{ref, err} }()
		return c
	}
	first := send()
	<-at
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	second := send()
	select {
	case a := <-second:
		t.Fatalf("the repeat did not wait for the first: %q, %v", a.ref, a.err)
	case <-time.After(100 * time.Millisecond):
	}
	close(on)
	a, b := <-first, <-second
	if a.err != nil || b.err != nil || a.ref != b.ref {
		t.Fatalf("the first got %q, %v and the repeat %q, %v", a.ref, a.err, b.ref, b.err)
	}
}

// A message whose image is gone was not sent, and its sender hears so: it
// brings the image again and uses the same id.
func TestAMessageWhoseImageIsGoneIsNotSentAndMayComeAgain(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cl := dial(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := clientID(time.Now().UnixMilli(), 1)
	path := filepath.Join(t.TempDir(), "photo.png")
	in := harness.Input{Text: "look", Delivery: harness.Queue, Images: []harness.Image{{Path: path}}}
	if _, err := cl.SendClient(ctx, in, client); codeOf(err) != wire.CodeNoImage {
		t.Fatalf("an image that is not there: %v", err)
	}
	if _, err := h.Conversation().Send(ctx, in); !errors.Is(err, conv.ErrNoImage) {
		t.Fatalf("in process: %v", err)
	}
	if got := sends(f.claude.Started()[0]); len(got) != 0 {
		t.Fatalf("the harness got %d messages", len(got))
	}
	writeFile(t, path, pngBytes)
	if _, err := cl.SendClient(ctx, in, client); err != nil {
		t.Fatal(err)
	}
}
