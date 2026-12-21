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
	// noImages makes the welcome that of a host from before images,
	// which does not say that it reads them.
	noImages bool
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
			h.write(proto.OKReply(m.ID, Welcome{Version: Version, Conversation: "c", Gen: 1, Harness: harness.Claude, Images: !h.noImages}))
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

// TestARemoteTellsALostConnectionFromAnEndTheHostSaid ends a remote view in
// each way it ends: its connection drops, the host says the conversation
// ended (in an event, in the snapshot of a resync or in the first
// snapshot), or the view closes it. Each leaves the snapshot ended; only
// the drop is Lost.
func TestARemoteTellsALostConnectionFromAnEndTheHostSaid(t *testing.T) {
	ended := func(t *testing.T, r *Remote) {
		t.Helper()
		select {
		case <-r.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the conversation did not end")
		}
		if s := r.Snapshot(); s.Status != conv.Ended {
			t.Fatalf("the final snapshot is %s", s.Status)
		}
	}
	endTheHost := func(h *scriptedHost) {
		h.mu.Lock()
		h.st.Seq++
		h.st.Status = conv.Ended
		h.mu.Unlock()
	}
	for _, tc := range []struct {
		name string
		lost bool
		end  func(h *scriptedHost, r *Remote)
	}{
		{"the connection drops", true, func(h *scriptedHost, r *Remote) { h.conn.Close() }},
		{"the host says so", false, func(h *scriptedHost, r *Remote) {
			endTheHost(h)
			h.write(EncodeEvent(conv.Event{Seq: 1, Kind: conv.KindStatus, Status: conv.Ended}))
		}},
		{"a resync says so", false, func(h *scriptedHost, r *Remote) {
			endTheHost(h)
			h.write(EncodeEvent(conv.Event{Kind: conv.KindResync}))
		}},
		{"the view closes it", false, func(h *scriptedHost, r *Remote) { r.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, cl := newScripted(t, nil)
			r := open(t, cl)
			if r.Lost() {
				t.Fatal("a conversation that goes on is lost")
			}
			tc.end(h, r)
			ended(t, r)
			if r.Lost() != tc.lost {
				t.Fatalf("Lost = %v, want %v", r.Lost(), tc.lost)
			}
			// A Close after the end changes nothing of it.
			r.Close()
			if r.Lost() != tc.lost {
				t.Fatalf("after Close, Lost = %v, want %v", r.Lost(), tc.lost)
			}
		})
	}
	t.Run("the first snapshot says so", func(t *testing.T) {
		h, cl := newScripted(t, nil)
		endTheHost(h)
		r := open(t, cl)
		ended(t, r)
		if r.Lost() {
			t.Fatal("a conversation the host had ended is lost")
		}
	})
}

func TestTheErrorsOfTheHostAreTheConversationsOwn(t *testing.T) {
	for code, want := range map[string]error{
		CodeEnded: conv.ErrEnded, CodeNoItem: conv.ErrNoItem, CodeSameHarness: conv.ErrSameHarness,
		CodeNoHarness: conv.ErrNoHarness, CodeSwitching: conv.ErrSwitching,
		CodeNotInstalled: harness.ErrNotInstalled, CodeTooOld: harness.ErrTooOld,
	} {
		if got := convError(&Error{Code: code, Text: "x"}); !errors.Is(got, want) {
			t.Errorf("the code %s is %v, want %v", code, got, want)
		}
	}
	if got := convError(ErrClosed); !errors.Is(got, conv.ErrEnded) {
		t.Errorf("the end of the connection is %v", got)
	}
	var we *Error
	if got := convError(&Error{Code: proto.CodeInternal, Text: "x"}); !errors.As(got, &we) || errors.Is(got, errors.ErrUnsupported) {
		t.Errorf("an internal error is %v", got)
	}
	// A call the harness does not offer, or a request the host does not
	// know, is errors.ErrUnsupported, and still the host's err.
	for _, code := range []string{CodeNotOffered, proto.CodeUnsupported} {
		got := convError(&Error{Code: code, Text: "codex: running /review: unsupported operation"})
		if !errors.Is(got, errors.ErrUnsupported) || !errors.As(got, &we) || we.Code != code {
			t.Errorf("the code %s is %v, want errors.ErrUnsupported", code, got)
		}
	}
}

func TestARemoteSetsTheModelCompactsRunsCommandsAndCompletesThroughItsHost(t *testing.T) {
	got := make(chan proto.Msg, 8)
	_, cl := newScripted(t, func(m proto.Msg) proto.Msg {
		got <- m
		switch m.T {
		case TypeComplete:
			// More than the bound, from a host that did not cut them.
			paths := make([]string, conv.MaxCompletions+10)
			for i := range paths {
				paths[i] = "f\x1b" + strconv.Itoa(i)
			}
			return proto.OKReply(m.ID, CompleteReply{Paths: paths})
		case TypeCommand:
			return proto.ErrReply(m.ID, CodeNotOffered, "codex: running /review: unsupported operation")
		}
		return proto.OKReply(m.ID, nil)
	})
	r := open(t, cl)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.SetModel(ctx, "gpt-6-luna", "low"); err != nil {
		t.Fatal(err)
	}
	var md Model
	if m := <-got; m.T != TypeModel || m.Decode(&md) != nil || md != (Model{Model: "gpt-6-luna", Effort: "low"}) {
		t.Fatalf("the host got %s", m.Body)
	}
	if err := r.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if m := <-got; m.T != TypeCompact {
		t.Fatalf("the host got %s", m.Body)
	}
	if err := r.Command(ctx, "review", "main"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("a command the harness does not offer = %v", err)
	}
	<-got
	paths, err := r.Complete(ctx, "f")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != conv.MaxCompletions || paths[0] != "f0" {
		t.Fatalf("Complete = %d paths, the first %q", len(paths), paths[0])
	}
	r.Close()
	if err := r.SetModel(ctx, "m", ""); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("SetModel after the end = %v", err)
	}
	if _, err := r.Complete(ctx, "f"); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Complete after the end = %v", err)
	}
}

func TestARemoteViewSendsImagePathsOverTheWire(t *testing.T) {
	got := make(chan proto.Msg, 4)
	_, cl := newScripted(t, func(m proto.Msg) proto.Msg {
		got <- m
		return proto.OKReply(m.ID, SendReply{Ref: "ref-1"})
	})
	r := open(t, cl)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// The paths go, never the bytes: the host reads the files itself.
	ref, err := r.Send(ctx, harness.Input{Text: "what is this?", Delivery: harness.Steer, Images: []harness.Image{
		{Path: "/w/shot.png", MediaType: "image/png", Data: []byte("\x89PNG")},
		{Path: "/w/photo one.jpg"},
	}})
	if err != nil || ref != "ref-1" {
		t.Fatalf("Send = %q, %v", ref, err)
	}
	m := <-got
	if strings.Contains(string(m.Body), "PNG") || strings.Contains(string(m.Body), "image/png") {
		t.Fatalf("the bytes of an image went over the wire: %s", m.Body)
	}
	var s Send
	if m.T != TypeSend || m.Decode(&s) != nil {
		t.Fatalf("the host got %s", m.Body)
	}
	in, err := s.Input()
	if err != nil {
		t.Fatal(err)
	}
	if in.Text != "what is this?" || in.Delivery != harness.Steer || len(in.Images) != 2 ||
		in.Images[0].Path != "/w/shot.png" || in.Images[0].Data != nil || in.Images[1].Path != "/w/photo one.jpg" {
		t.Fatalf("the host takes %+v from %s", in, m.Body)
	}

	// What a Send cannot carry is refused before it goes, not cut.
	nine := make([]harness.Image, harness.MaxImages+1)
	for i := range nine {
		nine[i].Path = "/w/" + strconv.Itoa(i) + ".png"
	}
	for name, images := range map[string][]harness.Image{
		"an image without a path": {{Data: []byte("\x89PNG")}},
		"too many images":         nine,
		"a path too long":         {{Path: "/" + strings.Repeat("a", harness.MaxImagePath)}},
	} {
		if _, err := r.Send(ctx, harness.Input{Text: "x", Images: images}); !errors.Is(err, ErrImagePaths) {
			t.Errorf("%s: Send = %v, want ErrImagePaths", name, err)
		}
	}
	select {
	case m := <-got:
		t.Fatalf("a refused message reached the host: %s", m.Body)
	default:
	}
	// The host refuses a Send that holds more than the bounds, from a
	// client that did not keep them.
	paths := make([]string, harness.MaxImages+1)
	for i := range paths {
		paths[i] = "/w/a.png"
	}
	for _, s := range []Send{{Text: "x", Images: paths}, {Text: "x", Images: []string{""}}, {Text: "x", Images: []string{strings.Repeat("a", harness.MaxImagePath+1)}}} {
		if _, err := s.Input(); !errors.Is(err, ErrImagePaths) {
			t.Errorf("a Send of %d paths gives %v", len(s.Images), err)
		}
	}
}

func TestARemoteViewRefusesImagesToAHostOlderThanThem(t *testing.T) {
	got := make(chan proto.Msg, 4)
	h, cl := newScripted(t, func(m proto.Msg) proto.Msg {
		got <- m
		return proto.OKReply(m.ID, SendReply{Ref: "ref-1"})
	})
	// The host of a build before images reads a Send without its images,
	// which it does not know, and would send the text alone.
	h.noImages = true
	r := open(t, cl)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := r.Send(ctx, harness.Input{Text: "what is this?", Images: []harness.Image{{Path: "/w/shot.png"}}}); !errors.Is(err, ErrImagesUnsupported) {
		t.Fatalf("Send with an image = %v, want ErrImagesUnsupported", err)
	}
	select {
	case m := <-got:
		t.Fatalf("the message reached the older host: %s", m.Body)
	default:
	}
	// Text alone goes as before.
	if ref, err := r.Send(ctx, harness.Input{Text: "words"}); err != nil || ref != "ref-1" {
		t.Fatalf("Send of text = %q, %v", ref, err)
	}
}

// A remote's snapshot marks the items the host cut to fit (StateReply.Cut,
// Event.Truncated), and an item that comes whole again is no longer
// marked.
func TestARemoteMarksTheItemsTheHostCut(t *testing.T) {
	h, cl := newScripted(t, nil)
	h.mu.Lock()
	h.st.Seq = 1
	h.st.Items = []harness.Item{
		{ID: "big", Type: harness.ItemCommand, State: harness.ItemDone, Output: strings.Repeat("x", 2*StateItemMax)},
		{ID: "small", Type: harness.ItemCommand, State: harness.ItemDone, Output: "ok"},
	}
	h.mu.Unlock()
	r := open(t, cl)
	if s := r.Snapshot(); !s.Cut["big"] || s.Cut["small"] {
		t.Fatalf("the snapshot marks %v as cut", s.Cut)
	}
	sub := r.Subscribe()
	defer sub.Close()
	whole := harness.Item{ID: "big", Type: harness.ItemCommand, State: harness.ItemDone, Output: "short now"}
	h.write(EncodeEvent(conv.Event{Seq: 2, Kind: conv.KindHarness, Harness: &harness.Event{Kind: harness.KindItem, Item: &whole}}))
	nextOf(t, sub)
	cut := harness.Item{ID: "small", Type: harness.ItemCommand, State: harness.ItemDone, Output: "o"}
	h.write(EncodeEvent(conv.Event{Seq: 3, Kind: conv.KindHarness, Truncated: true, Harness: &harness.Event{Kind: harness.KindItem, Item: &cut}}))
	if ev := nextOf(t, sub); !ev.Truncated {
		t.Fatalf("the subscriber got %+v", ev)
	}
	if s := r.Snapshot(); s.Cut["big"] || !s.Cut["small"] {
		t.Fatalf("after the events the snapshot marks %v as cut", s.Cut)
	}
}
