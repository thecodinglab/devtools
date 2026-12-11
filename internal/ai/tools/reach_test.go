package tools_test

// The tests of a host that runs but answers badly, or not at all: a
// conversation it runs is never taken for one that has ended, and a wait
// answers for the turn it pinned, keeps what it read, and is not held up by
// one host that does not answer.

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// fakeHost plays a host of a conversation that this test process runs: its
// record, its run file with this process's pid and start time, so that it
// counts as running, and an endpoint that answers a view's hello and
// ai.watch, gives every ai.turn to the test's turn, and keeps every ai.send
// and ai.interrupt it gets, answering a send with the turn "sent-<n>" of its
// n-th message, or as setTake says. Only one fakeHost runs at a time, as a
// pid has one run file. It ends with the test, or with stop.
type fakeHost struct {
	t  *testing.T
	w  *spawnWorld
	id string

	mu sync.Mutex
	// turn answers ai.turn of the ref with the reply to write, or nil to
	// leave it unanswered.
	turn       func(id uint64, ref harness.TurnRef) *proto.Msg
	sends      []wire.Send
	interrupts []wire.Interrupt
	take       string // how a send or an interrupt is answered after it is kept: takeOK and so on
	conns      []net.Conn
	ln         net.Listener
}

// How a fakeHost answers each ai.send and ai.interrupt, once it has kept
// it: as done (the default), with an error reply, not at all, or by
// closing the connection, as a host whose answer is lost does.
const (
	takeOK     = ""
	takeRefuse = "refuse"
	takeMute   = "mute"
	takeClose  = "close"
)

// setTake sets how the host answers the next sends and interrupts.
func (f *fakeHost) setTake(take string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.take = take
}

// newFakeHost starts a fakeHost of a new conversation that was not
// spawned. With endpoint false it has no endpoint: its run file names no
// socket, as that of a host whose socket path does not fit.
func newFakeHost(w *spawnWorld, endpoint bool, turn func(id uint64, ref harness.TurnRef) *proto.Msg) *fakeHost {
	w.t.Helper()
	return newFakeHostOf(w, store.NewID(), "", endpoint, turn)
}

// newFakeHostOf starts a fakeHost of the conversation id, whose record
// names parent as its parent ("" for none) and replaces any record of id
// there was.
func newFakeHostOf(w *spawnWorld, id, parent string, endpoint bool, turn func(id uint64, ref harness.TurnRef) *proto.Msg) *fakeHost {
	t := w.t
	t.Helper()
	f := &fakeHost{t: t, w: w, id: id, turn: turn}
	now := time.Now()
	if err := w.dir.WriteRecord(&store.Record{ID: f.id, Parent: parent, Origin: store.OriginTUI, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	key := store.Key(f.id)
	rf := store.RunFile{ID: f.id, Key: key, Gen: 1, HostStart: start}
	if endpoint {
		if rf.Socket, err = w.dir.Sockets().Path(key, 1); err != nil {
			t.Fatal(err)
		}
		if f.ln, err = net.Listen("unix", rf.Socket); err != nil {
			t.Fatal(err)
		}
		go f.serve()
	}
	if err := w.dir.WriteRunFile(os.Getpid(), rf); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.stop)
	return f
}

// serve accepts the connections of the endpoint until it is closed.
func (f *fakeHost) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, c)
		f.mu.Unlock()
		go f.conn(c)
	}
}

// conn answers the requests of one connection: hello, ai.watch, ai.turn,
// ai.send and ai.interrupt.
func (f *fakeHost) conn(c net.Conn) {
	defer c.Close()
	var wmu sync.Mutex
	write := func(m proto.Msg) {
		wmu.Lock()
		defer wmu.Unlock()
		proto.WriteMsg(c, m)
	}
	for {
		m, err := proto.ReadMsg(c)
		if err != nil {
			return
		}
		switch m.T {
		case wire.TypeHello:
			write(proto.OKReply(m.ID, wire.Welcome{Version: wire.Version, Conversation: f.id, Gen: 1, Harness: harness.Codex}))
		case wire.TypeWatch:
			write(proto.OKReply(m.ID, nil))
		case wire.TypeTurn:
			var req wire.Turn
			if err := m.Decode(&req); err != nil {
				return
			}
			f.mu.Lock()
			turn := f.turn
			f.mu.Unlock()
			if r := turn(m.ID, req.Turn); r != nil {
				write(*r)
			}
		case wire.TypeSend:
			var req wire.Send
			if err := m.Decode(&req); err != nil {
				return
			}
			f.mu.Lock()
			f.sends = append(f.sends, req)
			ref := harness.TurnRef(fmt.Sprintf("sent-%d", len(f.sends)))
			take := f.take
			f.mu.Unlock()
			if !answer(take, m.ID, write) {
				return
			}
			if take == takeOK {
				write(proto.OKReply(m.ID, wire.SendReply{Ref: ref}))
			}
		case wire.TypeInterrupt:
			var req wire.Interrupt
			if err := m.Decode(&req); err != nil {
				return
			}
			f.mu.Lock()
			f.interrupts = append(f.interrupts, req)
			take := f.take
			f.mu.Unlock()
			if !answer(take, m.ID, write) {
				return
			}
			if take == takeOK {
				write(proto.OKReply(m.ID, nil))
			}
		}
	}
}

// answer answers the request id as take says, but for takeOK, which the
// caller answers itself, and reports whether the connection goes on.
func answer(take string, id uint64, write func(proto.Msg)) bool {
	switch take {
	case takeRefuse:
		write(proto.ErrReply(id, proto.CodeInternal, "the fake host refuses it"))
	case takeClose:
		return false
	}
	return true
}

// setTurn replaces how the host answers ai.turn, and tells every watcher
// that the status changed, so that it asks again.
func (f *fakeHost) setTurn(turn func(id uint64, ref harness.TurnRef) *proto.Msg) {
	f.mu.Lock()
	f.turn = turn
	conns := append([]net.Conn(nil), f.conns...)
	f.mu.Unlock()
	for _, c := range conns {
		proto.WriteMsg(c, wire.EncodeEvent(conv.Event{Kind: conv.KindStatus, Status: conv.Working}))
	}
}

// got returns the messages and the interrupts the host has got.
func (f *fakeHost) got() ([]wire.Send, []wire.Interrupt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sends), slices.Clone(f.interrupts)
}

// stop ends the host: its endpoint, its connections and its run file.
func (f *fakeHost) stop() {
	if f.ln != nil {
		f.ln.Close()
	}
	f.mu.Lock()
	for _, c := range f.conns {
		c.Close()
	}
	f.mu.Unlock()
	f.w.dir.RemoveRunFile(os.Getpid())
}

// reply is the ok reply to the ai.turn of id.
func reply(id uint64, r wire.TurnReply) *proto.Msg {
	m := proto.OKReply(id, r)
	return &m
}

// never leaves an ai.turn unanswered.
func never(uint64, harness.TurnRef) *proto.Msg { return nil }

func TestAHostWithoutAnEndpointIsUnavailableUntilItEndsAndThenEnded(t *testing.T) {
	w := newSpawnWorld(t)
	f := newFakeHost(w, false, never)
	ref := refArg(f.id)
	v, _, _ := w.status(`{"ref":` + ref + `}`)
	if v["status"] != "unavailable" || v["live"] != false || !strings.Contains(v["note"].(string), "no endpoint") {
		t.Fatalf("the status of a running host without an endpoint is %v, want unavailable", v)
	}
	// A wait until done does not take it for ended: it runs to its timeout.
	v, convs, _, _ := w.waitFor(waitArgs([]string{f.id}, "", "done", 1))
	if v["timed_out"] != true || convs[0]["status"] != "unavailable" {
		t.Fatalf("the wait for a running host without an endpoint returned %v", v)
	}
	// Once the host has ended, the wait sees it and answers from the
	// record, before its timeout.
	go func() {
		time.Sleep(700 * time.Millisecond)
		f.stop()
	}()
	v, convs, _, took := w.waitFor(waitArgs([]string{f.id}, "", "done", 30))
	if v["timed_out"] != false || convs[0]["status"] != "ended" || convs[0]["live"] != false {
		t.Fatalf("the wait for a host that ended returned %v", v)
	}
	if took > 10*time.Second {
		t.Errorf("the wait for a host that ended took %v", took)
	}
}

func TestAHostWhoseTurnRequestFailsIsUnavailableNotEnded(t *testing.T) {
	w := newSpawnWorld(t)
	f := newFakeHost(w, true, func(id uint64, _ harness.TurnRef) *proto.Msg {
		m := proto.ErrReply(id, proto.CodeInternal, "the ledger is broken")
		return &m
	})
	ref := refArg(f.id)
	v, _, _ := w.status(`{"ref":` + ref + `}`)
	if v["status"] != "unavailable" || !strings.Contains(v["note"].(string), "the ledger is broken") {
		t.Fatalf("the status of a host whose ai.turn fails is %v, want unavailable", v)
	}
	v, convs, _, _ := w.waitFor(waitArgs([]string{f.id}, "", "done", 1))
	if v["timed_out"] != true || convs[0]["status"] != "unavailable" {
		t.Fatalf("the wait for a host whose ai.turn fails returned %v", v)
	}
}

func TestAWaitWithoutATurnStaysOnTheTurnItFirstRead(t *testing.T) {
	w := newSpawnWorld(t)
	// A conversation a user started, its turn A running; "" is its latest.
	var mu sync.Mutex
	latest := harness.TurnRef("turn-a")
	turns := map[harness.TurnRef]wire.TurnReply{"turn-a": {Status: wire.TurnWorking, Turn: "turn-a"}}
	answer := func(id uint64, ref harness.TurnRef) *proto.Msg {
		mu.Lock()
		defer mu.Unlock()
		if ref == "" {
			ref = latest
		}
		r, ok := turns[ref]
		if !ok {
			m := proto.ErrReply(id, wire.CodeNoTurn, "no turn")
			return &m
		}
		return reply(id, r)
	}
	f := newFakeHost(w, true, answer)
	type result struct {
		v     map[string]any
		convs []map[string]any
	}
	done := make(chan result, 1)
	go func() {
		v, convs, _, _ := w.waitFor(waitArgs([]string{f.id}, "", "done", 30))
		done <- result{v, convs}
	}()
	time.Sleep(500 * time.Millisecond)
	// A turn B is queued and ends at once, before A: the latest is B now.
	mu.Lock()
	latest = "turn-b"
	turns["turn-b"] = wire.TurnReply{Status: wire.TurnIdle, Turn: "turn-b", TurnStatus: harness.TurnOK, FinalMessage: "the answer of B"}
	mu.Unlock()
	f.setTurn(answer)
	select {
	case r := <-done:
		t.Fatalf("the wait returned before turn A ended: %v", r.v)
	case <-time.After(time.Second):
	}
	mu.Lock()
	turns["turn-a"] = wire.TurnReply{Status: wire.TurnIdle, Turn: "turn-a", TurnStatus: harness.TurnOK, FinalMessage: "the answer of A"}
	mu.Unlock()
	f.setTurn(answer)
	select {
	case r := <-done:
		if r.v["timed_out"] != false || r.convs[0]["turn"] != "turn-a" || r.convs[0]["final_message"] != "the answer of A" {
			t.Fatalf("the wait returned %v, want turn A's answer", r.v)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the wait did not return once turn A ended")
	}
}

func TestAWaitForAConversationWithNoTurnSaysSo(t *testing.T) {
	w := newSpawnWorld(t)
	f := newFakeHost(w, true, func(id uint64, _ harness.TurnRef) *proto.Msg {
		m := proto.ErrReply(id, wire.CodeNoTurn, "no turn")
		return &m
	})
	v, convs, _, _ := w.waitFor(waitArgs([]string{f.id}, "", "done", 30))
	if v["timed_out"] != false || convs[0]["status"] != "unknown" || !strings.Contains(convs[0]["note"].(string), "no turn yet") {
		t.Fatalf("the wait for a conversation with no turn returned %v", v)
	}
}

func TestAWaitKeepsAnAnswerItReadAfterTheChildMovesOnAndEnds(t *testing.T) {
	w := newSpawnWorld(t)
	answered := w.spawn("reply 0 the answer of the spawn")
	holding := w.spawn("hold")
	type result struct {
		v     map[string]any
		convs []map[string]any
	}
	done := make(chan result, 1)
	go func() {
		v, convs, _, _ := w.waitFor(waitArgs([]string{answered.id, holding.id}, "", "done", 8))
		done <- result{v, convs}
	}()
	// The wait reads the spawn's answer; then the child has another turn,
	// which ends, and stops: its record keeps only the newer turn.
	w.waitStatus(`{"ref":`+refArg(answered.id)+`}`, "idle")
	time.Sleep(500 * time.Millisecond)
	newer := w.send(answered.id, "reply 0 a newer answer")
	w.waitStatus(`{"ref":`+refArg(answered.id)+`,"turn":"`+string(newer)+`"}`, "idle")
	w.end(answered.id)
	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the wait did not return")
	}
	c := r.convs[0]
	if c["status"] != "idle" || c["turn"] != answered.turn || c["final_message"] != "the answer of the spawn" || c["live"] != false {
		t.Fatalf("the child that moved on and ended is reported %v, want the spawn's answer, no longer live", c)
	}
	if r.v["timed_out"] != true || r.convs[1]["status"] != "working" {
		t.Fatalf("the wait returned %v", r.v)
	}
}

func TestAWaitUntilAnyIsNotHeldUpByAHostThatDoesNotAnswer(t *testing.T) {
	w := newSpawnWorld(t)
	quick := w.spawn("reply 0 quick")
	w.waitStatus(`{"ref":`+refArg(quick.id)+`}`, "idle")
	silent := newFakeHost(w, true, never)
	v, convs, _, took := w.waitFor(waitArgs([]string{quick.id, silent.id}, "", "any", 30))
	if v["timed_out"] != false || convs[0]["status"] != "idle" || convs[0]["final_message"] != "quick" {
		t.Fatalf("the wait until any returned %v", v)
	}
	if convs[1]["status"] != "unavailable" || convs[1]["note"] == nil {
		t.Errorf("the host that does not answer is reported %v, want unavailable with a note", convs[1])
	}
	if took > 10*time.Second {
		t.Errorf("the wait until any took %v with one ref done at once", took)
	}
}
