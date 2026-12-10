package wire

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// scriptedHost is the host's end of a connection, played by the test: it
// answers ai.hello, ai.watch and ai.state itself, from a state the test
// changes with emit, and hands every other request to handle.
type scriptedHost struct {
	t    *testing.T
	conn net.Conn
	wmu  sync.Mutex

	mu     sync.Mutex
	st     conv.State
	states int // the ai.state requests answered
	handle func(m proto.Msg) proto.Msg
}

// newScripted connects a Client to a scripted host and returns both; the
// connection is closed when the test ends.
func newScripted(t *testing.T, handle func(m proto.Msg) proto.Msg) (*scriptedHost, *Client) {
	t.Helper()
	a, b := net.Pipe()
	h := &scriptedHost{t: t, conn: a, handle: handle, st: conv.State{ID: "c", Status: conv.Idle, Harness: harness.Claude}}
	go h.serve()
	cl := NewClient(b)
	t.Cleanup(func() { a.Close(); cl.Close() })
	return h, cl
}

func (h *scriptedHost) write(m proto.Msg) {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	proto.WriteMsg(h.conn, m)
}

func (h *scriptedHost) serve() {
	for {
		m, err := proto.ReadMsg(h.conn)
		if err != nil {
			return
		}
		switch m.T {
		case TypeHello:
			h.write(proto.OKReply(m.ID, Welcome{Version: Version, Conversation: "c", Gen: 1, Harness: harness.Claude}))
		case TypeWatch:
			h.write(proto.OKReply(m.ID, nil))
		case TypeState:
			h.mu.Lock()
			h.states++
			st := h.st.Clone()
			h.mu.Unlock()
			h.write(FitState(m.ID, st))
		default:
			if h.handle == nil {
				h.write(proto.ErrReply(m.ID, proto.CodeUnsupported, m.T))
				continue
			}
			h.write(h.handle(m))
		}
	}
}

// emit numbers a title event, folds it into the host's state and then
// sends it, as a host emits before it streams.
func (h *scriptedHost) emit(title string) uint64 {
	h.mu.Lock()
	h.st.Seq++
	h.st.Title = title
	ev := conv.Event{Seq: h.st.Seq, Kind: conv.KindTitle, Title: title}
	h.mu.Unlock()
	h.write(EncodeEvent(ev))
	return ev.Seq
}

func (h *scriptedHost) stateRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.states
}

// open opens the conversation of cl.
func open(t *testing.T, cl *Client) *Remote {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := OpenConversation(ctx, cl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// eventually polls cond every 5 ms for up to five seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 5s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// nextOf returns the next event of sub within five seconds.
func nextOf(t *testing.T, sub *conv.Sub) conv.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ev, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("no event: %v", err)
	}
	return ev
}

func TestARemoteSubscriberThatFallsBehindResyncsFromTheRemotesOwnSnapshot(t *testing.T) {
	h, cl := newScripted(t, nil)
	r := open(t, cl)
	slow := r.Subscribe()
	defer slow.Close()
	fast := r.Subscribe()
	defer fast.Close()
	if n := h.stateRequests(); n != 1 {
		t.Fatalf("opening took %d snapshots", n)
	}

	// fast reads every event as it comes; slow reads none.
	var mu sync.Mutex
	var got []conv.Event
	go func() {
		for {
			ev, err := fast.Next(context.Background())
			if err != nil {
				return
			}
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		}
	}()

	// More events than a subscriber's queue holds: slow's queue overflows,
	// and it alone is told to resync, from the snapshot the Remote folded
	// itself, without a second ai.state.
	n := conv.QueueSize + 100
	var last uint64
	for i := range n {
		last = h.emit("title " + strconv.Itoa(i))
	}
	eventually(t, "the snapshot of the last event", func() bool { return r.Snapshot().Seq == last })
	if s := r.Snapshot(); s.Title != "title "+strconv.Itoa(n-1) {
		t.Fatalf("the snapshot's title is %q", s.Title)
	}
	if k := h.stateRequests(); k != 1 {
		t.Fatalf("a subscriber that fell behind took %d snapshots of the host", k)
	}

	// fast lost nothing: every event, in order, and no resync.
	eventually(t, "fast to read every event", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= n
	})
	mu.Lock()
	for i, ev := range got {
		if ev.Kind != conv.KindTitle || ev.Seq != uint64(i+1) || ev.Title != "title "+strconv.Itoa(i) {
			mu.Unlock()
			t.Fatalf("fast got %+v as its event %d", ev, i)
		}
	}
	mu.Unlock()

	// slow is told to resync first; after it, the events go on from where
	// the snapshot is.
	if ev := nextOf(t, slow); ev.Kind != conv.KindResync {
		t.Fatalf("the subscriber that fell behind got %+v first", ev)
	}
	snap := r.Snapshot()
	seq := h.emit("after")
	for {
		ev := nextOf(t, slow)
		if ev.Kind == conv.KindResync || ev.Seq <= snap.Seq {
			continue
		}
		if ev.Seq != seq || ev.Title != "after" {
			t.Fatalf("after the resync the subscriber got %+v, want seq %d", ev, seq)
		}
		break
	}
}

// TestASubscriberThatFallsBehindCostsTheOthersNoEvent is the race of a
// second ai.state against the events still on the way: a snapshot taken
// for one subscriber that holds events the others have not been given yet
// must not make the Remote drop those events for them.
func TestASubscriberThatFallsBehindCostsTheOthersNoEvent(t *testing.T) {
	h, cl := newScripted(t, nil)
	r := open(t, cl)
	slow := r.Subscribe()
	defer slow.Close()
	fast := r.Subscribe()
	defer fast.Close()
	// Fill slow's queue to one short of full, reading fast along.
	for i := range conv.QueueSize {
		h.emit("t" + strconv.Itoa(i))
		nextOf(t, fast)
	}
	// The host moves on to a question before it writes the events of it:
	// an ai.state now would hold them.
	h.mu.Lock()
	h.st.Seq++
	h.st.Title = "overflow"
	over := conv.Event{Seq: h.st.Seq, Kind: conv.KindTitle, Title: "overflow"}
	h.st.Seq++
	h.st.Status = conv.Blocked
	blocked := conv.Event{Seq: h.st.Seq, Kind: conv.KindStatus, Status: conv.Blocked}
	h.mu.Unlock()
	h.write(EncodeEvent(over))
	if ev := nextOf(t, fast); ev.Seq != over.Seq {
		t.Fatalf("fast got %+v, want the event that overflowed slow", ev)
	}
	time.Sleep(50 * time.Millisecond) // a second ai.state, if any, is answered
	h.write(EncodeEvent(blocked))
	if ev := nextOf(t, fast); ev.Seq != blocked.Seq || ev.Status != conv.Blocked {
		t.Fatalf("fast got %+v, want the status blocked", ev)
	}
}

func TestAResyncFromTheHostMakesTheRemoteTakeTheStateAgain(t *testing.T) {
	h, cl := newScripted(t, nil)
	r := open(t, cl)
	sub := r.Subscribe()
	defer sub.Close()

	// The host dropped events of this connection: it changed its state and
	// sends a resync in their place.
	h.mu.Lock()
	h.st.Seq, h.st.Title = 40, "after the drop"
	h.mu.Unlock()
	h.write(EncodeEvent(conv.Event{Kind: conv.KindResync}))
	if ev := nextOf(t, sub); ev.Kind != conv.KindResync {
		t.Fatalf("the subscriber got %+v, want a resync", ev)
	}
	if s := r.Snapshot(); s.Seq != 40 || s.Title != "after the drop" || h.stateRequests() != 2 {
		t.Fatalf("after the resync the snapshot is seq %d %q, after %d snapshots", s.Seq, s.Title, h.stateRequests())
	}
	// An event the snapshot holds already is not passed on again.
	h.write(EncodeEvent(conv.Event{Seq: 40, Kind: conv.KindTitle, Title: "old"}))
	seq := h.emit("new")
	if ev := nextOf(t, sub); ev.Seq != seq || ev.Title != "new" || seq != 41 {
		t.Fatalf("after the resync the subscriber got %+v", ev)
	}
}

func TestARemoteItemReadRestartsWhenTheItemChangesBetweenChunks(t *testing.T) {
	// Two snapshots of an item of two chunks: the host answers the second
	// chunk of the first with changed, the item being the second now.
	before := harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemRunning, Output: strings.Repeat("a", ItemChunk+100)}
	after := before
	after.State, after.Output = harness.ItemDone, strings.Repeat("b", ItemChunk+200)
	var mu sync.Mutex
	var asked []string
	current := before
	h, cl := newScripted(t, func(m proto.Msg) proto.Msg {
		var it Item
		if err := m.Decode(&it); err != nil || m.T != TypeItem {
			return proto.ErrReply(m.ID, proto.CodeInvalid, "not an ai.item")
		}
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, strconv.FormatInt(it.Offset, 10))
		j, _ := EncodeItem(current)
		if it.Offset > 0 && it.Sum != j.Sum {
			return proto.ErrReply(m.ID, CodeChanged, "the item has changed")
		}
		chunk, err := j.Chunk(it.Offset)
		if err != nil {
			return proto.ErrReply(m.ID, proto.CodeInvalid, err.Error())
		}
		if it.Offset == 0 && current.Output == before.Output {
			current = after // it changes once its first chunk has gone
		}
		return proto.OKReply(m.ID, chunk)
	})
	_ = h
	r := open(t, cl)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := r.Item(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != after.Output || got.State != harness.ItemDone {
		t.Fatalf("the item read has %d bytes of output, state %s", len(got.Output), got.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"0", strconv.Itoa(ItemChunk), "0", strconv.Itoa(ItemChunk)}; strings.Join(asked, " ") != strings.Join(want, " ") {
		t.Fatalf("the chunks asked for were at %v, want %v", asked, want)
	}
}

func TestARemoteConversationEndsWhenItsConnectionDoes(t *testing.T) {
	h, cl := newScripted(t, nil)
	r := open(t, cl)
	sub := r.Subscribe()
	seq := h.emit("last")
	h.conn.Close()
	select {
	case <-r.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the conversation did not end with its connection")
	}
	// What the sub held comes first, then its end.
	if ev := nextOf(t, sub); ev.Seq != seq {
		t.Fatalf("the sub gave %+v before its end", ev)
	}
	if _, err := sub.Next(context.Background()); err == nil {
		t.Fatal("the sub goes on after the end")
	}
	if s := r.Snapshot(); s.Status != conv.Ended || s.Title != "last" {
		t.Fatalf("the final snapshot is %s %q", s.Status, s.Title)
	}
	if _, err := r.Subscribe().Next(context.Background()); err == nil {
		t.Fatal("a Sub after the end is not ended")
	}
	ctx := context.Background()
	if _, err := r.Send(ctx, harness.Input{Text: "x"}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Send after the end = %v", err)
	}
	if err := r.Answer(ctx, "q", harness.Answer{}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Answer after the end = %v", err)
	}
	if err := r.Interrupt(ctx, false); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Interrupt after the end = %v", err)
	}
	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Switch after the end = %v", err)
	}
	if _, err := r.Item(ctx, "x"); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Item after the end = %v", err)
	}
}

func TestTheErrorsOfTheHostAreTheConversationsOwn(t *testing.T) {
	for code, want := range map[string]error{
		CodeEnded: conv.ErrEnded, CodeNoItem: conv.ErrNoItem, CodeSameHarness: conv.ErrSameHarness,
		CodeNoHarness: conv.ErrNoHarness, CodeSwitching: conv.ErrSwitching,
	} {
		if got := convError(&Error{Code: code, Text: "x"}); !errors.Is(got, want) {
			t.Errorf("the code %s is %v, want %v", code, got, want)
		}
	}
	if got := convError(ErrClosed); !errors.Is(got, conv.ErrEnded) {
		t.Errorf("the end of the connection is %v", got)
	}
	var we *Error
	if got := convError(&Error{Code: proto.CodeInternal, Text: "x"}); !errors.As(got, &we) {
		t.Errorf("an internal error is %v", got)
	}
}
