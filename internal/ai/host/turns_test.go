package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// turnOf asks h how the turn of ref stands, failing the test on an error.
func turnOf(t *testing.T, h *Host, ref harness.TurnRef) wire.TurnReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := h.Turn(ctx, ref)
	if err != nil {
		t.Fatalf("the turn of %q: %v", ref, err)
	}
	return r
}

// turnBecomes waits up to five seconds for the turn of ref to stand as
// want, and returns the reply that does: the owner folds a pushed event
// in after Push has returned.
func turnBecomes(t *testing.T, h *Host, ref harness.TurnRef, want wire.TurnState) wire.TurnReply {
	t.Helper()
	var r wire.TurnReply
	waitFor(t, fmt.Sprintf("the turn of %q becoming %s", ref, want), func() bool {
		r = turnOf(t, h, ref)
		return r.Status == want
	})
	return r
}

// pausedTranscript writes a copy of the transcript at path with a pause
// after its first harness line that holds marker, and returns the copy's
// path: the turn streams, then stands still long enough to be asked about.
func pausedTranscript(t *testing.T, path, marker string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "< ") && strings.Contains(l, marker) {
			lines = append(lines[:i+1], append([]string{`# {"pause":"1500ms"}`}, lines[i+1:]...)...)
			out := filepath.Join(t.TempDir(), filepath.Base(path))
			if err := os.WriteFile(out, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Fatalf("%s has no harness line with %s", path, marker)
	return ""
}

func TestATurnsStatusFollowsItFromSentToIdleWithItsFinalMessage(t *testing.T) {
	for _, c := range []struct {
		name   harness.Name
		path   string
		marker string
		opts   func(*Options)
	}{
		{harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), `"text_delta"`, nil},
		{harness.Codex, filepath.Join("..", "harness", "codex", "testdata", "text-turn.ndjson"), `"item/agentMessage/delta"`,
			func(o *Options) { o.Model, o.Effort = "gpt-6-luna", "low" }},
	} {
		t.Run(string(c.name), func(t *testing.T) {
			opts, tr, _ := fakeHarness(t, c.name, pausedTranscript(t, c.path, c.marker), "")
			if c.opts != nil {
				c.opts(&opts)
			}
			h := start(t, opts)
			cv := h.Conversation()
			sub := cv.Subscribe()
			defer sub.Close()
			ctx := context.Background()
			ref, err := cv.Send(ctx, harness.Input{Text: firstMessage(t, tr)})
			if err != nil {
				t.Fatal(err)
			}
			if r := turnOf(t, h, ref); r.Status != wire.TurnWorking || r.Turn != ref || r.FinalMessage != "" {
				t.Fatalf("right after the send the turn stands %+v", r)
			}

			// While the answer streams, and the harness stands still in the
			// middle of it, the turn is working.
			next(t, sub, "a delta", func(ev conv.Event) bool { return ev.Harness != nil && ev.Harness.Delta != nil })
			if r := turnOf(t, h, ref); r.Status != wire.TurnWorking || r.FinalMessage != "" || r.TurnStatus != "" {
				t.Fatalf("while the answer streams the turn stands %+v", r)
			}

			next(t, sub, "the turn's end", turnEnded)
			r := turnOf(t, h, ref)
			final := ""
			for _, it := range cv.Snapshot().Items {
				if it.Type == harness.ItemAgent && it.Phase == harness.PhaseFinal {
					final = it.Text
				}
			}
			if final == "" || r.Status != wire.TurnIdle || r.TurnStatus != harness.TurnOK || r.FinalMessage != final || r.FinalTruncated {
				t.Fatalf("after the turn it stands %+v, want idle with %q", r, final)
			}
			if r.Usage == nil || r.Usage.Out == 0 {
				t.Fatalf("the turn's usage is %+v", r.Usage)
			}
			// The endpoint answers the same, and so does the latest turn.
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cl := dial(t, h)
			for _, ask := range []harness.TurnRef{ref, ""} {
				got, err := cl.Turn(ctx, ask)
				if err != nil || got.Status != wire.TurnIdle || got.Turn != ref || got.FinalMessage != final {
					t.Fatalf("ai.turn of %q = %+v, %v", ask, got, err)
				}
			}
		})
	}
}

func TestAQuestionDuringATurnMakesItNeedsYouUntilAnswered(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	fake := f.claude.Started()[0]
	ref, err := c.Send(ctx, harness.Input{Text: "Which indentation?"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	turnBecomes(t, h, ref, wire.TurnWorking)
	q := harness.Request{ID: "q1", Kind: harness.RequestQuestion, Title: "Indentation", Questions: []harness.Question{{
		ID: "indent", Header: "Indentation", Text: "Tabs or spaces?", Options: []harness.Option{{Label: "Tabs"}, {Label: "Spaces"}},
	}}}
	fake.Push(harness.Event{Request: &q})
	r := turnBecomes(t, h, ref, wire.TurnNeedsYou)
	if p := r.PendingQuestion; p == nil || p.Kind != harness.RequestQuestion || p.Title != "Indentation" ||
		len(p.Questions) != 1 || p.Questions[0].Text != "Tabs or spaces?" || len(p.Questions[0].Options) != 2 {
		t.Fatalf("the pending question is %+v", r.PendingQuestion)
	}
	if err := c.Answer(ctx, "q1", harness.Answer{Answers: map[string][]string{"indent": {"Spaces"}}}); err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	if r := turnBecomes(t, h, ref, wire.TurnWorking); r.PendingQuestion != nil {
		t.Fatalf("after the answer the turn still has %+v pending", r.PendingQuestion)
	}
	fake.Push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "spaces"}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if r := turnBecomes(t, h, ref, wire.TurnIdle); r.FinalMessage != "spaces" || r.PendingQuestion != nil {
		t.Fatalf("the ended turn stands %+v", r)
	}

	// A request that comes between turns blocks the conversation: a
	// message whose turn has not started needs the user too, and an
	// ended turn stays idle.
	ref2, err := c.Send(ctx, harness.Input{Text: "and then?"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Request: &harness.Request{ID: "e1", Kind: harness.RequestElicitation, Text: "Sign in?"}})
	r = turnBecomes(t, h, ref2, wire.TurnNeedsYou)
	if r.PendingQuestion == nil || r.PendingQuestion.Text != "Sign in?" {
		t.Fatalf("the blocked turn has %+v pending", r.PendingQuestion)
	}
	if r := turnOf(t, h, ref); r.Status != wire.TurnIdle {
		t.Fatalf("the earlier turn stands %s while the conversation is blocked", r.Status)
	}
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "e1"}})
	turnBecomes(t, h, ref2, wire.TurnWorking)
}

func TestAStatusForAnEarlierTurnNeverReturnsALaterTurnsAnswer(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	fake := f.claude.Started()[0]
	answer := func(id string, ref harness.TurnRef, text string) {
		fake.Push(harness.Event{Item: &harness.Item{ID: "a-" + id, Turn: id, Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: text}})
		fake.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	}
	first, err := c.Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
	// The second is queued while the first runs.
	second, err := c.Send(ctx, harness.Input{Text: "second", Delivery: harness.Queue})
	if err != nil || second == first {
		t.Fatalf("the second send = %q, %v", second, err)
	}
	if r := turnOf(t, h, second); r.Status != wire.TurnWorking || r.Turn != second {
		t.Fatalf("the queued message's turn stands %+v", r)
	}
	answer("t1", first, "the first answer")
	turnBecomes(t, h, first, wire.TurnIdle)
	if r := turnOf(t, h, second); r.Status != wire.TurnWorking || r.FinalMessage != "" {
		t.Fatalf("after the first turn the second stands %+v", r)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: second, Phase: harness.TurnStarted}})
	answer("t2", second, "the second answer")
	if r := turnBecomes(t, h, second, wire.TurnIdle); r.FinalMessage != "the second answer" {
		t.Fatalf("the second turn stands %+v", r)
	}
	if r := turnOf(t, h, first); r.Status != wire.TurnIdle || r.Turn != first || r.FinalMessage != "the first answer" {
		t.Fatalf("after the second turn ended the first stands %+v", r)
	}
	if r := turnOf(t, h, ""); r.Turn != second || r.FinalMessage != "the second answer" {
		t.Fatalf("the latest turn is %+v", r)
	}
}

func TestASteeredClaudeMessageSharesItsTurnsResult(t *testing.T) {
	t.Run("fake driver", func(t *testing.T) {
		f := newFakes()
		h := start(t, options(t, f))
		c := h.Conversation()
		ctx := context.Background()
		fake := f.claude.Started()[0]
		first, err := c.Send(ctx, harness.Input{Text: "run the tests"})
		if err != nil {
			t.Fatal(err)
		}
		fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
		turnBecomes(t, h, first, wire.TurnWorking)
		steered, err := c.Send(ctx, harness.Input{Text: "and then commit", Delivery: harness.Steer})
		if err != nil {
			t.Fatal(err)
		}
		if r := turnOf(t, h, steered); r.Status != wire.TurnWorking {
			t.Fatalf("the steered message stands %+v", r)
		}
		fake.Push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Tested and committed."}})
		fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnEnded, Status: harness.TurnOK, Covers: []harness.TurnRef{steered}}})
		r := turnBecomes(t, h, steered, wire.TurnIdle)
		if r.Turn != steered || r.FinalMessage != "Tested and committed." || r.TurnStatus != harness.TurnOK {
			t.Fatalf("the steered message stands %+v", r)
		}
		rec, err := h.dir.ReadRecord(h.ID())
		if err != nil || rec.LastTurn == nil || rec.LastTurn.Ref != first || len(rec.LastTurn.Also) != 1 || rec.LastTurn.Also[0] != steered {
			t.Fatalf("the record's last turn is %+v (%v)", rec.LastTurn, err)
		}
	})
	t.Run("fake claude", func(t *testing.T) {
		opts, tr, _ := fakeHarness(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "steer-plain-during-tool.ndjson"), "")
		h := start(t, opts)
		c := h.Conversation()
		sub := c.Subscribe()
		defer sub.Close()
		ctx := context.Background()
		first, err := c.Send(ctx, harness.Input{Text: firstMessage(t, tr)})
		if err != nil {
			t.Fatal(err)
		}
		next(t, sub, "the command", func(ev conv.Event) bool {
			return ev.Harness != nil && ev.Harness.Item != nil && ev.Harness.Item.Type == harness.ItemCommand && ev.Harness.Item.Command != ""
		})
		steered, err := c.Send(ctx, harness.Input{Text: "New instruction: after the command finishes, reply with only the word STEERED.", Delivery: harness.Steer})
		if err != nil {
			t.Fatal(err)
		}
		next(t, sub, "the turn's end", turnEnded)
		for _, ref := range []harness.TurnRef{first, steered} {
			if r := turnOf(t, h, ref); r.Status != wire.TurnIdle || r.Turn != ref || r.FinalMessage != "STEERED" {
				t.Fatalf("the turn of %q stands %+v", ref, r)
			}
		}
	})
}

func TestAFinalMessageLongerThan16KiBIsCutAndMarked(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h := start(t, o)
	ctx := context.Background()
	fake := f.claude.Started()[0]
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "write a lot"})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("ü", 10<<10) // 20 KiB
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: long}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	r := turnBecomes(t, h, ref, wire.TurnIdle)
	if !r.FinalTruncated || len(r.FinalMessage) > wire.FinalMax || len(r.FinalMessage) < wire.FinalMax-1 || !strings.HasPrefix(long, r.FinalMessage) {
		t.Fatalf("the final message keeps %d bytes, truncated %v", len(r.FinalMessage), r.FinalTruncated)
	}
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil || rec.LastTurn == nil || !rec.LastTurn.FinalTruncated || rec.LastTurn.Final != r.FinalMessage {
		t.Fatalf("the record keeps the final message cut %v (%v)", rec.LastTurn != nil && rec.LastTurn.FinalTruncated, err)
	}
	// A short one is neither cut nor marked.
	ref2, _ := h.Conversation().Send(ctx, harness.Input{Text: "and briefly?"})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: ref2, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Item: &harness.Item{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Briefly."}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: ref2, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if r := turnBecomes(t, h, ref2, wire.TurnIdle); r.FinalTruncated || r.FinalMessage != "Briefly." {
		t.Fatalf("a short final message stands %+v", r)
	}
}

func TestTheLedgerKeepsTheNewest256Turns(t *testing.T) {
	lg := newLedger()
	const n = ledgerMax + 44
	ref := func(i int) harness.TurnRef { return harness.TurnRef(fmt.Sprintf("r%d", i)) }
	for i := range n {
		lg.sent(0, ref(i))
		id := fmt.Sprintf("t%d", i)
		lg.apply(0, harness.Event{Turn: &harness.Turn{ID: id, Ref: ref(i), Phase: harness.TurnStarted}})
		lg.apply(0, harness.Event{Item: &harness.Item{ID: "a", Turn: id, Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "answer " + id}})
		lg.apply(0, harness.Event{Turn: &harness.Turn{ID: id, Ref: ref(i), Phase: harness.TurnEnded, Status: harness.TurnOK}})
	}
	for i := range n {
		r, err := lg.reply(ref(i), conv.Idle, nil)
		if i < n-ledgerMax {
			if !errors.Is(err, ErrNoTurn) {
				t.Fatalf("the turn of %s, older than the newest %d, = %+v, %v", ref(i), ledgerMax, r, err)
			}
			continue
		}
		if err != nil || r.FinalMessage != fmt.Sprintf("answer t%d", i) {
			t.Fatalf("the turn of %s = %+v, %v", ref(i), r, err)
		}
	}
	if len(lg.byRef) != ledgerMax || len(lg.byID) != ledgerMax || len(lg.order) != ledgerMax {
		t.Fatalf("the ledger holds %d refs, %d turns and %d in order", len(lg.byRef), len(lg.byID), len(lg.order))
	}
}

func TestAiTurnOfAnUnknownRefIsAnErrOfCodeNoTurn(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl := dial(t, h)
	for _, ref := range []harness.TurnRef{"no-such-turn", "", harness.TurnRef(strings.Repeat("r", 1<<20))} {
		if r, err := cl.Turn(ctx, ref); codeOf(err) != wire.CodeNoTurn {
			t.Fatalf("ai.turn of a ref of %d bytes = %+v, %v; want an err of code %s", len(ref), r, err, wire.CodeNoTurn)
		}
	}
	// The connection goes on.
	ref, err := cl.Send(ctx, harness.Input{Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := cl.Turn(ctx, ref); err != nil || r.Status != wire.TurnWorking {
		t.Fatalf("ai.turn of the sent message = %+v, %v", r, err)
	}
}

func TestTheLastTurnIsAnsweredFromTheRecordAfterTheHostRestarts(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h := start(t, o)
	ctx := context.Background()
	fake := f.claude.Started()[0]
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "what is it?"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "It is 42."}})
	fake.Push(harness.Event{Usage: &harness.Usage{In: 10, Out: 3}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	turnBecomes(t, h, ref, wire.TurnIdle)
	stop(t, h)

	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	want := store.LastTurn{Ref: ref, Status: harness.TurnOK, Final: "It is 42.", Usage: &harness.Usage{In: 10, Out: 3}}
	if lt := rec.LastTurn; lt == nil || lt.Ref != want.Ref || lt.Status != want.Status || lt.Final != want.Final || lt.Ended ||
		lt.Usage == nil || *lt.Usage != *want.Usage {
		t.Fatalf("the record's last turn is %+v", rec.LastTurn)
	}

	// The host starts again and answers for that turn from the record.
	o.ID, o.Resume = h.ID(), true
	h2 := start(t, o)
	cl := dial(t, h2)
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, ask := range []harness.TurnRef{ref, ""} {
		r, err := cl.Turn(cctx, ask)
		if err != nil || r.Status != wire.TurnIdle || r.Turn != ref || r.TurnStatus != harness.TurnOK || r.FinalMessage != "It is 42." ||
			r.Usage == nil || r.Usage.Out != 3 {
			t.Fatalf("after the restart ai.turn of %q = %+v, %v", ask, r, err)
		}
	}

	// A turn the host stopped in the middle of is recorded as ended, and
	// answered so after the next start.
	ref2, err := h2.Conversation().Send(ctx, harness.Input{Text: "and then?"})
	if err != nil {
		t.Fatal(err)
	}
	// The fake counts its refs from turn-1 again, as it did before the
	// restart: the host returns another ref than the record's, and the
	// fake's events carry its own.
	fake2 := lastFake(t, f.claude)
	given := fake2.Calls()[len(fake2.Calls())-1].Ref
	if given != ref || ref2 == ref {
		t.Fatalf("the fake gave %q and the host returned %q after the restart; the record has %q", given, ref2, ref)
	}
	fake2.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: given, Phase: harness.TurnStarted}})
	turnBecomes(t, h2, ref2, wire.TurnWorking)
	stop(t, h2)
	rec, err = o.Dir.ReadRecord(h.ID())
	if err != nil || rec.LastTurn == nil || rec.LastTurn.Ref != ref2 || !rec.LastTurn.Ended {
		t.Fatalf("the record's last turn after a stop mid-turn is %+v (%v)", rec.LastTurn, err)
	}
	h3 := start(t, o)
	if r := turnOf(t, h3, ref2); r.Status != wire.TurnEnded || r.Turn != ref2 {
		t.Fatalf("after the next start the cut turn stands %+v", r)
	}
}

func TestTheLedgerKeepsItsTurnsAcrossASwitchOfHarness(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	claude := lastFake(t, f.claude)
	first, _ := c.Send(ctx, harness.Input{Text: "first"})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
	claude.Push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "one"}})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	turnBecomes(t, h, first, wire.TurnIdle)
	second, _ := c.Send(ctx, harness.Input{Text: "second"})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: second, Phase: harness.TurnStarted}})
	turnBecomes(t, h, second, wire.TurnWorking)
	// The third waits in the queue; the switch takes it back and hands it
	// to codex, under a ref of codex's.
	third, err := c.Send(ctx, harness.Input{Text: "third", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the queue taken back", func() bool { return len(claude.Held()) == 0 })
	claude.Push(harness.Event{Item: &harness.Item{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "two"}})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: second, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	codex := lastFake(t, f.codex)
	var given harness.TurnRef
	for _, call := range codex.Calls() {
		if call.Method == harness.CallSend && call.Input.Text == "third" {
			given = call.Ref
		}
	}
	if given == "" || given == third {
		t.Fatalf("codex got the third message under %q", given)
	}
	if r := turnOf(t, h, third); r.Status != wire.TurnWorking {
		t.Fatalf("the handed-over message stands %+v", r)
	}
	codex.Push(harness.Event{Turn: &harness.Turn{ID: string(given), Ref: given, Phase: harness.TurnStarted}})
	codex.Push(harness.Event{Item: &harness.Item{ID: "a3", Turn: string(given), Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "three"}})
	codex.Push(harness.Event{Turn: &harness.Turn{ID: string(given), Ref: given, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if r := turnBecomes(t, h, third, wire.TurnIdle); r.Turn != third || r.FinalMessage != "three" {
		t.Fatalf("the handed-over message stands %+v", r)
	}
	if r := turnOf(t, h, second); r.Status != wire.TurnIdle || r.FinalMessage != "two" {
		t.Fatalf("the turn before the switch stands %+v", r)
	}
}

func TestDroppedQueuedMessagesStandIdleAndInterrupted(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	fake := f.claude.Started()[0]
	first, _ := c.Send(ctx, harness.Input{Text: "first"})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
	turnBecomes(t, h, first, wire.TurnWorking)
	queued, err := c.Send(ctx, harness.Input{Text: "queued", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Interrupt(ctx, true); err != nil {
		t.Fatal(err)
	}
	if r := turnBecomes(t, h, queued, wire.TurnIdle); r.TurnStatus != harness.TurnInterrupted || r.FinalMessage != "" {
		t.Fatalf("the dropped message stands %+v", r)
	}
	if r := turnOf(t, h, first); r.Status != wire.TurnWorking {
		t.Fatalf("the running turn stands %+v before the harness ends it", r)
	}
}

// fakeAnswer pushes a whole turn of id for ref on f: its start, its final
// answer and its end.
func fakeAnswer(f *harness.Fake, id string, ref harness.TurnRef, text string) {
	f.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
	f.Push(harness.Event{Item: &harness.Item{ID: "a-" + id, Turn: id, Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: text}})
	f.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
}

func TestARefOfAnEarlierHarnessIsNeverAnsweredByALaterHarnessWithTheSameDriverRef(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	claude := lastFake(t, f.claude)
	first, err := c.Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	fakeAnswer(claude, "t1", first, "the claude answer")
	turnBecomes(t, h, first, wire.TurnIdle)
	switchTo(t, h, conv.SwitchTo{Harness: harness.Codex})

	// The fake codex counts its refs from turn-1 again, as the fake claude
	// did: the ref the host returns is another all the same.
	codex := lastFake(t, f.codex)
	second, err := c.Send(ctx, harness.Input{Text: "second"})
	if err != nil {
		t.Fatal(err)
	}
	given := codex.Calls()[len(codex.Calls())-1].Ref
	if given != first || second == first {
		t.Fatalf("codex gave %q and the host returned %q for the second message; the first is %q", given, second, first)
	}
	fakeAnswer(codex, "c1", given, "the codex answer")
	if r := turnBecomes(t, h, second, wire.TurnIdle); r.Turn != second || r.FinalMessage != "the codex answer" {
		t.Fatalf("the second message's turn stands %+v", r)
	}
	if r := turnOf(t, h, first); r.Turn != first || r.FinalMessage != "the claude answer" {
		t.Fatalf("after the codex turn the first message's turn stands %+v", r)
	}
}

func TestAClaudeMessageItsResultDidNotCoverStaysWorkingUntilItsOwnTurn(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	fake := lastFake(t, f.claude)
	first, err := c.Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "u1", Ref: first, Phase: harness.TurnStarted}})
	turnBecomes(t, h, first, wire.TurnWorking)
	steered, err := c.Send(ctx, harness.Input{Text: "steered", Delivery: harness.Steer})
	if err != nil {
		t.Fatal(err)
	}
	// The result covers the steered message only: the driver ends the turn
	// without the first message's ref, which claude runs later.
	fake.Push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "u1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "the steered answer"}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "u1", Phase: harness.TurnEnded, Status: harness.TurnOK, Covers: []harness.TurnRef{steered}}})
	if r := turnBecomes(t, h, steered, wire.TurnIdle); r.FinalMessage != "the steered answer" {
		t.Fatalf("the steered message stands %+v", r)
	}
	if r := turnOf(t, h, first); r.Status != wire.TurnWorking || r.FinalMessage != "" {
		t.Fatalf("the first message, which the result did not cover, stands %+v", r)
	}
	fakeAnswer(fake, "u9", first, "the first answer")
	if r := turnBecomes(t, h, first, wire.TurnIdle); r.FinalMessage != "the first answer" {
		t.Fatalf("the first message after its own turn stands %+v", r)
	}
	if r := turnOf(t, h, steered); r.FinalMessage != "the steered answer" {
		t.Fatalf("the steered message after the first's turn stands %+v", r)
	}
}

// eagerDriver starts Fakes whose Send calls onSend with the ref it
// returns before it returns: the harness's events of that message can be
// folded in before the host has its part of the Send.
type eagerDriver struct {
	*harness.FakeDriver
	onSend func(*harness.Fake, harness.TurnRef)
}

func (d eagerDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	s, err := d.FakeDriver.Start(ctx, sp, o)
	if err != nil {
		return nil, err
	}
	return eagerSession{s.(*harness.Fake), d.onSend}, nil
}

type eagerSession struct {
	*harness.Fake
	onSend func(*harness.Fake, harness.TurnRef)
}

func (s eagerSession) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	ref, err := s.Fake.Send(ctx, in)
	if err == nil && s.onSend != nil {
		s.onSend(s.Fake, ref)
	}
	return ref, err
}

// untilHarness waits up to five seconds for an event of the harness on
// sub that pred takes, and reports whether one came. It may run off the
// test's goroutine.
func untilHarness(sub *conv.Sub, pred func(harness.Event) bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		ev, err := sub.Next(ctx)
		if err != nil {
			return false
		}
		if ev.Harness != nil && pred(*ev.Harness) {
			return true
		}
	}
}

func TestARefusalFoldedInBeforeItsSendReturnsLeavesTheMessageFailed(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	sub := make(chan *conv.Sub, 1)
	folded := make(chan bool, 1)
	o.Drivers[harness.Codex] = func([]string) harness.Driver {
		return eagerDriver{f.codex, func(fake *harness.Fake, ref harness.TurnRef) {
			// Codex refuses the held message's turn/start, and the host
			// folds the notice in, before the Send has returned.
			s := <-sub
			fake.Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: "held_failed", Text: "the thread is busy", Ref: ref}})
			folded <- untilHarness(s, func(ev harness.Event) bool { return ev.Notice != nil && ev.Notice.Ref == ref })
		}}
	}
	o.Harness = harness.Codex
	h := start(t, o)
	c := h.Conversation()
	s := c.Subscribe()
	defer s.Close()
	sub <- s
	ref, err := c.Send(context.Background(), harness.Input{Text: "refused"})
	if err != nil {
		t.Fatal(err)
	}
	if !<-folded {
		t.Fatal("the host did not fold the refusal in")
	}
	if r := turnBecomes(t, h, ref, wire.TurnIdle); r.TurnStatus != harness.TurnFailed || !strings.Contains(r.Err, "the thread is busy") {
		t.Fatalf("the refused message stands %+v", r)
	}
	if q := c.Snapshot().Queue; len(q) != 0 {
		t.Fatalf("the refused message is queued: %+v", q)
	}
}

func TestAHandOverWhoseTurnEndsBeforeItsSendReturnsIsRecordedUnderTheOriginalRef(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	sub := make(chan *conv.Sub, 1)
	folded := make(chan bool, 1)
	o.Drivers[harness.Codex] = func([]string) harness.Driver {
		return eagerDriver{f.codex, func(fake *harness.Fake, ref harness.TurnRef) {
			// The handed-over message runs to its end, and the host folds
			// it in, before the Send of the hand-over has returned.
			s := <-sub
			fakeAnswer(fake, "c1", ref, "three")
			folded <- untilHarness(s, func(ev harness.Event) bool {
				return ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded && ev.Turn.Ref == ref
			})
		}}
	}
	h := start(t, o)
	c := h.Conversation()
	ctx := context.Background()
	claude := lastFake(t, f.claude)
	first, _ := c.Send(ctx, harness.Input{Text: "first"})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
	turnBecomes(t, h, first, wire.TurnWorking)
	third, err := c.Send(ctx, harness.Input{Text: "third", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	s := c.Subscribe()
	defer s.Close()
	sub <- s
	done := make(chan error, 1)
	go func() { done <- c.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the queue taken back", func() bool { return len(claude.Held()) == 0 })
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !<-folded {
		t.Fatal("the host did not fold the handed-over turn in")
	}
	if r := turnBecomes(t, h, third, wire.TurnIdle); r.FinalMessage != "three" {
		t.Fatalf("the handed-over message stands %+v", r)
	}
	rec, err := h.dir.ReadRecord(h.ID())
	if err != nil || rec.LastTurn == nil || rec.LastTurn.Final != "three" ||
		rec.LastTurn.Ref != third && !slices.Contains(rec.LastTurn.Also, third) {
		t.Fatalf("the record's last turn is %+v (%v), without the original ref %q", rec.LastTurn, err, third)
	}
}

// exitingTranscript writes a copy of the transcript at path that ends
// after its first harness line holding marker with the harness's exit
// with code 1, and returns the copy's path: the harness ends mid-turn.
func exitingTranscript(t *testing.T, path, marker string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "< ") && strings.Contains(l, marker) {
			lines = append(lines[:i+1:i+1], `# {"exit":1}`)
			out := filepath.Join(t.TempDir(), filepath.Base(path))
			if err := os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Fatalf("%s has no harness line with %s", path, marker)
	return ""
}

// startsOnce is the real driver of a harness that starts once and never
// again: the host's restart of it after its exit fails (recover.go), and
// the host stops. starts counts the starts of every driver made for a
// host, which makes one per start.
type startsOnce struct {
	harness.Driver
	starts *atomic.Int32
}

func (d startsOnce) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	if d.starts.Add(1) > 1 {
		return nil, errors.New("startsOnce: not again")
	}
	return d.Driver.Start(ctx, sp, o)
}

// TestATurnTheHarnessExitedDuringIsRecordedAsEnded runs the real drivers
// against a fake that exits in the middle of a turn, and a harness that
// then cannot be started again: the host stops, and its record says that
// the turn ended with the harness.
func TestATurnTheHarnessExitedDuringIsRecordedAsEnded(t *testing.T) {
	for _, c := range []struct {
		name   harness.Name
		path   string
		marker string
		opts   func(*Options)
	}{
		{harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), `"text_delta"`, nil},
		{harness.Codex, filepath.Join("..", "harness", "codex", "testdata", "text-turn.ndjson"), `"item/agentMessage/delta"`,
			func(o *Options) { o.Model, o.Effort = "gpt-6-luna", "low" }},
	} {
		t.Run(string(c.name), func(t *testing.T) {
			opts, tr, _ := fakeHarness(t, c.name, exitingTranscript(t, c.path, c.marker), "")
			if c.opts != nil {
				c.opts(&opts)
			}
			var starts atomic.Int32
			opts.Drivers = map[harness.Name]func([]string) harness.Driver{c.name: func(env []string) harness.Driver {
				return startsOnce{Driver: (&Host{}).driver(c.name, env), starts: &starts}
			}}
			h := start(t, opts)
			ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: firstMessage(t, tr)})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-h.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the host did not stop after its harness exited")
			}
			rec, err := opts.Dir.ReadRecord(h.ID())
			if err != nil || rec.LastTurn == nil || rec.LastTurn.Ref != ref || !rec.LastTurn.Ended || rec.LastTurn.Status != "" {
				t.Fatalf("the record's last turn is %+v (%v), want %q ended", rec.LastTurn, err, ref)
			}
		})
	}
}

func TestAMessageHandedOverTwiceAnswersUnderItsFirstRef(t *testing.T) {
	lg := newLedger()
	// Claude holds it, a switch hands it to codex, which holds it too, and
	// the next switch hands it back to claude, where it runs.
	first := lg.sent(0, "r1")
	if pub, _ := lg.handoff(0, "r1", 1, "c1"); pub != first {
		t.Fatalf("the first hand-over returns %q, want %q", pub, first)
	}
	lg.segmentEnded(1, func(ref harness.TurnRef) bool { return ref == "c1" })
	if pub, _ := lg.handoff(1, "c1", 2, "r1"); pub != first {
		t.Fatalf("the second hand-over returns %q, want %q", pub, first)
	}
	if r, err := lg.reply(first, conv.Working, nil); err != nil || r.Status != wire.TurnWorking {
		t.Fatalf("before its turn the message stands %+v, %v", r, err)
	}
	lg.apply(2, harness.Event{Turn: &harness.Turn{ID: "t9", Ref: "r1", Phase: harness.TurnStarted}})
	lg.apply(2, harness.Event{Item: &harness.Item{ID: "a", Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "done"}})
	o := lg.apply(2, harness.Event{Turn: &harness.Turn{ID: "t9", Ref: "r1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if r, err := lg.reply(first, conv.Idle, nil); err != nil || r.Status != wire.TurnIdle || r.Turn != first || r.FinalMessage != "done" {
		t.Fatalf("after its turn the message stands %+v, %v", r, err)
	}
	if lt := lg.record(o); lt == nil || lt.Ref != first || lt.Final != "done" {
		t.Fatalf("the record's last turn is %+v", lt)
	}
}

func TestARunningTurnOlderThanTheKeptRefsKeepsItsResultToTheRecord(t *testing.T) {
	lg := newLedger()
	lg.sent(0, "r0")
	lg.apply(0, harness.Event{Turn: &harness.Turn{ID: "t0", Ref: "r0", Phase: harness.TurnStarted}})
	// More messages queue behind it than the ledger keeps refs for.
	for i := range ledgerMax + 10 {
		lg.sent(0, harness.TurnRef(fmt.Sprintf("q%d", i)))
	}
	lg.apply(0, harness.Event{Item: &harness.Item{ID: "a", Turn: "t0", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "the answer"}})
	lg.apply(0, harness.Event{Usage: &harness.Usage{In: 7, Out: 2}})
	o := lg.apply(0, harness.Event{Turn: &harness.Turn{ID: "t0", Ref: "r0", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	lt := lg.record(o)
	if lt == nil || lt.Ref != "r0" || lt.Final != "the answer" || lt.Usage == nil || lt.Usage.Out != 2 || lt.Status != harness.TurnOK {
		t.Fatalf("the record's last turn is %+v", lt)
	}
	// Ended, it is forgotten: its ref is older than the newest kept.
	if _, err := lg.reply("r0", conv.Idle, nil); !errors.Is(err, ErrNoTurn) {
		t.Fatalf("the ended turn older than the kept refs is answered: %v", err)
	}
	// The queued messages stay, kept or not, until their turns end.
	if n := ledgerMax + 10; len(lg.byRef) != n || len(lg.byKey) != n || len(lg.byID) != 0 || len(lg.live) != n || len(lg.order) != ledgerMax {
		t.Fatalf("the ledger holds %d refs, %d messages, %d turns and %d outcomes not ended",
			len(lg.byRef), len(lg.byKey), len(lg.byID), len(lg.live))
	}
	// The end of their segment cuts them, and forgets those not kept.
	lg.segmentEnded(0, func(harness.TurnRef) bool { return false })
	if len(lg.byRef) != ledgerMax || len(lg.byKey) != ledgerMax || len(lg.live) != 0 {
		t.Fatalf("after the segment the ledger holds %d refs, %d messages and %d outcomes not ended", len(lg.byRef), len(lg.byKey), len(lg.live))
	}
	if r, err := lg.reply(harness.TurnRef(fmt.Sprintf("q%d", ledgerMax+9)), conv.Idle, nil); err != nil || r.Status != wire.TurnEnded {
		t.Fatalf("a kept message of the ended segment stands %+v, %v", r, err)
	}
}

func TestTheHarnessesOwnFinalTextIsTheTurnsFinalMessage(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	fake := lastFake(t, f.claude)
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "ping"})
	if err != nil {
		t.Fatal(err)
	}
	// No agent item: the result's text alone.
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK, Final: "pong"}})
	if r := turnBecomes(t, h, ref, wire.TurnIdle); r.FinalMessage != "pong" || r.FinalTruncated {
		t.Fatalf("the turn stands %+v", r)
	}
	// It wins over the last agent item, and is cut as an item's text is.
	ref2, _ := h.Conversation().Send(context.Background(), harness.Input{Text: "again"})
	long := strings.Repeat("x", wire.FinalMax+1)
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: ref2, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Item: &harness.Item{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "short"}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: ref2, Phase: harness.TurnEnded, Status: harness.TurnOK, Final: long}})
	if r := turnBecomes(t, h, ref2, wire.TurnIdle); !r.FinalTruncated || len(r.FinalMessage) != wire.FinalMax {
		t.Fatalf("the turn keeps %d bytes of its final, truncated %v", len(r.FinalMessage), r.FinalTruncated)
	}
}

func TestAMessageTheDriverDropsOutsideTheQueueStandsIdleAndInterrupted(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	ctx := context.Background()
	fake := lastFake(t, f.claude)
	first, _ := c.Send(ctx, harness.Input{Text: "first"})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
	turnBecomes(t, h, first, wire.TurnWorking)
	// A message of delivery now is not in the queue the views see, but a
	// driver may hold it (codex while a turn/start is in flight); the
	// driver names it when an interrupt drops it.
	now, err := c.Send(ctx, harness.Input{Text: "instead", Delivery: harness.Now})
	if err != nil {
		t.Fatal(err)
	}
	if q := c.Snapshot().Queue; len(q) != 0 {
		t.Fatalf("the message of delivery now is queued: %+v", q)
	}
	if err := c.Interrupt(ctx, true); err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeDropped, Ref: now}})
	if r := turnBecomes(t, h, now, wire.TurnIdle); r.TurnStatus != harness.TurnInterrupted || r.Err != "" {
		t.Fatalf("the dropped message stands %+v", r)
	}
	if r := turnOf(t, h, first); r.Status != wire.TurnWorking {
		t.Fatalf("the running turn stands %+v before the harness ends it", r)
	}
}
