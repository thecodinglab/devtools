package host

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
	"devtools/internal/proto"
)

// notices are those the server got on c, in order.
func (c *fakeServerConn) notices() []proto.AIHostNotice {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.told)
}

// allNotices are those the server got on all its connections, in the order
// of the connections.
func allNotices(s *fakeServer) []proto.AIHostNotice {
	var out []proto.AIHostNotice
	for _, c := range s.connections() {
		out = append(out, c.notices()...)
	}
	return out
}

// says is n in one word each, for a comparison.
func says(ns []proto.AIHostNotice) string {
	var out []string
	for _, n := range ns {
		s := n.Event + ":" + n.Turn
		if n.Again {
			s += ":again"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func turnStarts(f *harness.Fake, id string, ref harness.TurnRef) {
	f.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
}

func turnEnds(f *harness.Fake, id string, ref harness.TurnRef, status harness.TurnStatus) {
	f.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: status}})
}

// oneTurn sends a message and ends its turn with status.
func oneTurn(t *testing.T, h *Host, f *harness.Fake, status harness.TurnStatus) {
	t.Helper()
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "Session expiry"})
	if err != nil {
		t.Fatal(err)
	}
	turnStarts(f, "t-"+string(ref), ref)
	turnEnds(f, "t-"+string(ref), ref, status)
	waitFor(t, "the end of the turn", func() bool { return h.Conversation().Snapshot().Status == conv.Idle })
}

func TestAHostInAPaneTellsEachQuestionFailureAndEndOnceAndThenHangsUp(t *testing.T) {
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts, proto.CapAINotices)
	f := newFakes()
	o := options(t, f)
	o.Notices, o.InPane = srv.path, true
	h := start(t, o)
	fake := f.claude.Started()[0]
	time.Sleep(50 * time.Millisecond)
	if n := len(srv.connections()); n != 0 {
		t.Fatalf("a host with nothing to tell dialled %d times", n)
	}

	oneTurn(t, h, fake, harness.TurnOK)
	waitFor(t, "the first notice", func() bool { return len(allNotices(srv)) == 1 })
	c := srv.connections()[0]
	waitFor(t, "the end of the connection", c.isEnded)
	n := c.notices()[0]
	if n.Event != proto.NoticeDone || n.Turn != "turn-1" || n.Conversation != h.ID() || n.Title != "Session expiry" || n.Cwd != o.Cwd ||
		n.Harness != "claude" || n.Spawned || n.Again || time.Since(time.UnixMilli(n.At)) > time.Minute || !strings.HasPrefix(n.Notice, "t-") || len(n.Notice) != 34 {
		t.Fatalf("the notice is %+v", n)
	}
	if hello := c.hello; !slices.Equal(hello.Caps, []string{proto.CapAINotices}) || hello.Kind != proto.KindOneshot || c.count(proto.TypeAIHost) != 0 {
		t.Fatalf("a host in a pane said hello with %+v and %q", hello, c.types)
	}

	// A turn the user interrupted is told to nobody.
	oneTurn(t, h, fake, harness.TurnInterrupted)
	oneTurn(t, h, fake, harness.TurnFailed)
	waitFor(t, "the failure", func() bool { return len(allNotices(srv)) == 2 })

	// A question, its answer and the end of its turn.
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "more"})
	if err != nil {
		t.Fatal(err)
	}
	turnStarts(fake, "t4", ref)
	fake.Push(harness.Event{Request: &harness.Request{ID: "q", Serial: 1, Kind: harness.RequestApproval, Decisions: []string{"allow"}}})
	waitFor(t, "the question", func() bool { return strings.Contains(says(allNotices(srv)), "question") })
	tok := h.Conversation().Snapshot().Requests[0].Token
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q"}})
	turnEnds(fake, "t4", ref, harness.TurnOK)
	waitFor(t, "the last notice", func() bool { return strings.HasSuffix(says(allNotices(srv)), "done:turn-4") })
	// Each connection sends the last turn again before what is new.
	want := "done:turn-1 failed:turn-3 failed:turn-3:again question:turn-4 done:turn-4"
	if got := says(allNotices(srv)); got != want {
		t.Fatalf("the server was told\n%s\nwant\n%s", got, want)
	}
	if q := allNotices(srv)[3]; q.Notice != "q-"+tok {
		t.Fatalf("the question's id is %q, its token %q", q.Notice, tok)
	}
	time.Sleep(60 * time.Millisecond)
	for i, c := range srv.connections() {
		if !c.isEnded() {
			t.Fatalf("the connection %d goes on with nothing to tell", i)
		}
	}
}

// The program that sends asks ai.turn whether the turn of the notice is
// still the last, by its ref: that of the newest message it covered.
func TestTheEndOfATurnOfSeveralMessagesIsToldAsTheLastTurn(t *testing.T) {
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAINotices)
	f := newFakes()
	o := options(t, f)
	o.Notices, o.InPane = srv.path, true
	h := start(t, o)
	fake := f.claude.Started()[0]
	ctx := context.Background()
	first, err := h.Conversation().Send(ctx, harness.Input{Text: "one"})
	if err != nil {
		t.Fatal(err)
	}
	turnStarts(fake, "t1", first)
	var covers []harness.TurnRef
	for _, text := range []string{"two", "three"} {
		ref, err := h.Conversation().Send(ctx, harness.Input{Text: text, Delivery: harness.Steer})
		if err != nil {
			t.Fatal(err)
		}
		covers = append(covers, ref)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Covers: covers, Phase: harness.TurnEnded, Status: harness.TurnOK, Final: "all three"}})
	waitFor(t, "the notice", func() bool { return len(allNotices(srv)) == 1 })
	n := allNotices(srv)[0]
	latest, err := h.Turn(ctx, "")
	if err != nil || string(latest.Turn) != n.Turn || latest.FinalMessage != "all three" {
		t.Fatalf("the notice names the turn %q, the last is %+v (%v)", n.Turn, latest, err)
	}
	// Without the host the record is asked for the same ref.
	r, err := h.dir.ReadRecord(h.ID())
	if err != nil || r.LastTurn == nil || !slices.Contains(append(r.LastTurn.Also, r.LastTurn.Ref), harness.TurnRef(n.Turn)) {
		t.Fatalf("the record's last turn is %+v (%v)", r.LastTurn, err)
	}
	// One more message is another turn.
	if _, err := h.Conversation().Send(ctx, harness.Input{Text: "four"}); err != nil {
		t.Fatal(err)
	}
	if latest, err := h.Turn(ctx, ""); err != nil || string(latest.Turn) == n.Turn {
		t.Fatalf("after a message the last turn is still %q (%v)", latest.Turn, err)
	}
}

// A message that was taken back never ran: the turn before it stays the
// last one, and its end is told as that.
func TestAMessageTakenBackIsNotTheLastTurn(t *testing.T) {
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAINotices)
	f := newFakes()
	o := options(t, f)
	o.Notices, o.InPane = srv.path, true
	h := start(t, o)
	fake := f.claude.Started()[0]
	ctx := context.Background()
	a, err := h.Conversation().Send(ctx, harness.Input{Text: "A"})
	if err != nil {
		t.Fatal(err)
	}
	turnStarts(fake, "t1", a)
	waitFor(t, "the turn", func() bool { return h.Conversation().Snapshot().Turn == "t1" })
	b, err := h.Conversation().Send(ctx, harness.Input{Text: "B", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := h.Turn(ctx, ""); err != nil || r.Turn != b {
		t.Fatalf("while B waits the last turn is %+v (%v)", r, err)
	}
	if _, err := h.Conversation().(conv.Unqueuer).Unqueue(ctx, b); err != nil {
		t.Fatal(err)
	}
	if r, err := h.Turn(ctx, ""); err != nil || r.Turn != a || r.Status != wire.TurnWorking {
		t.Fatalf("once B was taken back the last turn is %+v (%v)", r, err)
	}
	turnEnds(fake, "t1", a, harness.TurnOK)
	waitFor(t, "the notice", func() bool { return len(allNotices(srv)) == 1 })
	if r, err := h.Turn(ctx, ""); err != nil || string(r.Turn) != allNotices(srv)[0].Turn || r.TurnStatus != harness.TurnOK {
		t.Fatalf("the notice names %q, the last turn is %+v (%v)", allNotices(srv)[0].Turn, r, err)
	}
	if r, err := h.Turn(ctx, b); err != nil || r.Status != wire.TurnIdle || r.TurnStatus != harness.TurnInterrupted {
		t.Fatalf("B itself is %+v (%v)", r, err)
	}
}

func TestAfterAReconnectTheOpenQuestionsAndTheLastTurnAreToldAgain(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts, proto.CapAINotices)
	f := newFakes()
	o := options(t, f)
	o.Register, o.Notices = srv.path, srv.path
	h := start(t, o)
	fake := f.claude.Started()[0]
	oneTurn(t, h, fake, harness.TurnOK)
	oneTurn(t, h, fake, harness.TurnOK)
	turnStarts(fake, "t3", "")
	for i := range 2 {
		fake.Push(harness.Event{Request: &harness.Request{ID: fmt.Sprintf("q%d", i), Serial: uint64(i + 1), Kind: harness.RequestQuestion}})
	}
	waitFor(t, "the questions", func() bool { return len(allNotices(srv)) == 4 })
	if c := srv.connections(); len(c) != 1 || c[0].count(proto.TypeAIHost) == 0 {
		t.Fatalf("the registration and the notices took %d connections", len(c))
	}
	first := allNotices(srv)
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q0"}})
	waitFor(t, "the answer", func() bool { return len(h.Conversation().Snapshot().Requests) == 1 })

	srv.stop()
	// Told while no server runs: it is new to the server all the same.
	fake.Push(harness.Event{Request: &harness.Request{ID: "q2", Serial: 3, Kind: harness.RequestQuestion}})
	time.Sleep(60 * time.Millisecond)
	srv.listen()
	waitFor(t, "the reconnect", func() bool { return len(srv.connections()) == 2 && len(srv.connections()[1].notices()) == 3 })
	time.Sleep(30 * time.Millisecond)
	again := srv.connections()[1].notices()
	if len(again) != 3 || again[0].Notice != first[1].Notice || again[1].Notice != first[3].Notice || again[2].Event != proto.NoticeQuestion {
		t.Fatalf("told again: %s", says(again))
	}
	for i, n := range again {
		if !n.Again {
			t.Errorf("the notice %d is not marked as told again", i)
		}
	}
	if again[0].At != first[1].At {
		t.Error("a notice told again has another time")
	}
}

func TestANoticeTheServerRefusesIsDroppedAndTheRegistrationGoesOn(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAIHosts, proto.CapAINotices)
	srv.refuseNotices(proto.CodeInvalid)
	f := newFakes()
	o := options(t, f)
	o.Register, o.Notices = srv.path, srv.path
	h := start(t, o)
	fake := f.claude.Started()[0]
	oneTurn(t, h, fake, harness.TurnOK)
	waitFor(t, "the notice", func() bool { return len(allNotices(srv)) == 1 })
	srv.refuseNotices("")
	oneTurn(t, h, fake, harness.TurnOK)
	waitFor(t, "the next one", func() bool { return len(allNotices(srv)) == 2 })
	waitReport(t, srv, "idle", func(r proto.AIHostReport) bool { return r.Status == proto.StatusIdle })
	if n := len(srv.connections()); n != 1 {
		t.Fatalf("%d connections", n)
	}
}

func TestAServerWithoutNoticesTakesTheRegistrationAloneAndIsAskedAgainLater(t *testing.T) {
	t.Setenv(EnvInhibit, "0")
	fastRegister(t)
	older := registerOlder
	registerOlder = 50 * time.Millisecond
	t.Cleanup(func() { registerOlder = older })

	srv := newFakeServer(t, proto.CapAIHosts)
	f := newFakes()
	o := options(t, f)
	o.Register, o.Notices = srv.path, srv.path
	h := start(t, o)
	oneTurn(t, h, f.claude.Started()[0], harness.TurnOK)
	waitReport(t, srv, "idle", func(r proto.AIHostReport) bool { return r.Status == proto.StatusIdle })
	if n := len(allNotices(srv)); n != 0 || len(srv.connections()) != 1 {
		t.Fatalf("an older server was told %d notices on %d connections", n, len(srv.connections()))
	}

	// In a pane: the server upgrades itself, and hears what still waits.
	srv = newFakeServer(t, proto.CapAIHosts)
	f = newFakes()
	o = options(t, f)
	o.Notices, o.InPane = srv.path, true
	h = start(t, o)
	oneTurn(t, h, f.claude.Started()[0], harness.TurnOK)
	waitFor(t, "a second look", func() bool { return len(srv.connections()) >= 2 })
	srv.setCaps(proto.CapAIHosts, proto.CapAINotices)
	waitFor(t, "the notice", func() bool { return says(allNotices(srv)) == "done:turn-1:again" })
}

func TestTheCrashThatEndsTheHostIsToldBeforeItGoes(t *testing.T) {
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAINotices)
	f := newFakes()
	o := options(t, f)
	o.Notices, o.InPane = srv.path, true
	h := start(t, o)
	fake := f.claude.Started()[0]
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "go"})
	if err != nil {
		t.Fatal(err)
	}
	turnStarts(fake, "t1", ref)
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnFailed, Exited: true}})
	fake.End()
	<-h.Done()
	if got := says(allNotices(srv)); got != "failed:turn-1" {
		t.Fatalf("the server was told %q", got)
	}
}

func TestAHostStoppedByTheUserTellsNothingAndDoesNotWait(t *testing.T) {
	fastRegister(t)
	srv := newFakeServer(t, proto.CapAINotices)
	f := newFakes()
	o := options(t, f)
	o.Notices, o.InPane = srv.path, true
	h := start(t, o)
	fake := f.claude.Started()[0]
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "go"})
	if err != nil {
		t.Fatal(err)
	}
	turnStarts(fake, "t1", ref)
	waitFor(t, "the turn", func() bool { return h.Conversation().Snapshot().Turn == "t1" })
	begin := time.Now()
	stop(t, h)
	if d := time.Since(begin); d > noticeFlush/2 {
		t.Fatalf("the stop took %v", d)
	}
	if n := len(srv.connections()); n != 0 {
		t.Fatalf("the server was dialled %d times", n)
	}
}
