package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// A rig is a view over a conversation for the tests of the keys, run twice:
// over the local conversation of a host whose harness is a harness.Fake,
// and over an aitest.Conversation standing in for a remote one. The host
// works out the status and the queue by itself; over the fake conversation
// the rig pushes what a host would.
type rig struct {
	m *Model
	c conv.Conversation
	// push delivers an event of the harness.
	push func(harness.Event)
	// hostless: the conversation is the fake one, and the rig plays the
	// host's part.
	fake *aitest.Conversation
	// calls returns the calls that reached the harness (or the fake
	// conversation), of one method.
	calls func(method string) []harness.Call
}

// eachRig runs test over a host and over the fake conversation.
func eachRig(t *testing.T, test func(t *testing.T, r *rig)) {
	t.Run("host", func(t *testing.T) {
		c, f := hostConv(t)
		r := &rig{c: c, push: func(ev harness.Event) { f.Push(ev) }}
		r.calls = func(method string) []harness.Call { return fakeCalls(f, method) }
		r.m = newModel(t, c, 80, 24, nil)
		test(t, r)
	})
	t.Run("fake", func(t *testing.T) {
		c := aitest.NewConversation(fakeState(harness.Claude))
		r := &rig{c: c, fake: c, push: c.PushHarness}
		r.calls = func(method string) []harness.Call {
			var out []harness.Call
			for _, call := range convCalls(c, method) {
				out = append(out, harness.Call{Method: call.Method, Input: call.Input, RequestID: call.RequestID, Answer: call.Answer, CancelQueued: call.CancelQueued})
			}
			return out
		}
		r.m = newModel(t, c, 80, 24, nil)
		test(t, r)
	})
}

// waitCalls waits until n calls of method reached the harness and returns
// them.
func (r *rig) waitCalls(t *testing.T, method string, n int) []harness.Call {
	t.Helper()
	var calls []harness.Call
	waitUntil(t, r.m, itoa(n)+" calls of "+method, func() bool {
		calls = r.calls(method)
		return len(calls) >= n
	})
	return calls
}

// status sets the status as a host would; a host works it out itself.
func (r *rig) status(s conv.Status) {
	if r.fake != nil {
		r.fake.Push(conv.Event{Kind: conv.KindStatus, Status: s})
	}
}

// queue sets the queue as a host would.
func (r *rig) queue(q ...conv.Queued) {
	if r.fake != nil {
		r.fake.Push(conv.Event{Kind: conv.KindQueue, Queue: q})
	}
}

// startTurn sends a first message from the composer and starts its turn.
func (r *rig) startTurn(t *testing.T) {
	t.Helper()
	typeText(t, r.m, "first")
	press(t, r.m, keyEnter)
	send := r.waitCalls(t, harness.CallSend, 1)[0]
	ref := send.Ref
	if ref == "" {
		ref = "ref-1"
	}
	r.status(conv.Working)
	r.push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	waitUntil(t, r.m, "the turn's start", func() bool { return r.m.st.Turn == "t1" && r.m.st.Status == conv.Working })
}

// composerText is what the screen shows in the composer's box.
func composerText(m *Model) string {
	rows := strings.Split(screenText(m), "\n")
	r, ok := m.p.Rect(keyComposerText)
	if !ok {
		return ""
	}
	var out []string
	for y := r.Y; y < r.Y+r.H && y < len(rows); y++ {
		row := []rune(rows[y])
		line := ""
		if r.X < len(row) {
			line = string(row[r.X:min(r.X+r.W, len(row))])
		}
		out = append(out, strings.TrimRight(line, " "))
	}
	return strings.Join(out, "\n")
}

func TestTypingAndEnterSendsTheMessage(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		typeText(t, r.m, "hello there")
		if got := composerText(r.m); got != "hello there" {
			t.Fatalf("the composer shows %q", got)
		}
		press(t, r.m, keyEnter)
		send := r.waitCalls(t, harness.CallSend, 1)
		if send[0].Input.Text != "hello there" || send[0].Input.Delivery != harness.Queue {
			t.Fatalf("sent %+v", send[0].Input)
		}
		if !r.m.comp.Empty() {
			t.Fatalf("the composer kept %q", r.m.comp.Text())
		}
		press(t, r.m, keyEnter)
		if n := len(r.calls(harness.CallSend)); n != 1 {
			t.Fatalf("enter on an empty composer sent: %d sends", n)
		}
	})
}

func TestShiftEnterAndAltEnterInsertANewline(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		typeText(t, r.m, "one")
		press(t, r.m, keyShiftEnter)
		typeText(t, r.m, "two")
		press(t, r.m, keyAltEnter)
		typeText(t, r.m, "three")
		if got := r.m.comp.Text(); got != "one\ntwo\nthree" {
			t.Fatalf("the composer holds %q", got)
		}
		if got := composerText(r.m); got != "one\ntwo\nthree" {
			t.Fatalf("the composer shows %q", got)
		}
		if n := len(r.calls(harness.CallSend)); n != 0 {
			t.Fatalf("a newline sent: %d sends", n)
		}
		press(t, r.m, keyEnter)
		if send := r.waitCalls(t, harness.CallSend, 1); send[0].Input.Text != "one\ntwo\nthree" {
			t.Fatalf("sent %q", send[0].Input.Text)
		}
	})
}

func TestTypingDuringATurnQueuesAndShowsTheCount(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		r.startTurn(t)
		if !r.m.comp.Empty() {
			t.Fatalf("the composer is not empty after the send")
		}
		typeText(t, r.m, "second")
		press(t, r.m, keyEnter)
		send := r.waitCalls(t, harness.CallSend, 2)
		if send[1].Input.Text != "second" || send[1].Input.Delivery != harness.Queue {
			t.Fatalf("sent %+v", send[1].Input)
		}
		r.queue(conv.Queued{Ref: "ref-2", Text: "second"})
		waitUntil(t, r.m, "the count of the queue", func() bool {
			return strings.Contains(screenText(r.m), "1 queued")
		})
		typeText(t, r.m, "third")
		press(t, r.m, keyEnter)
		r.waitCalls(t, harness.CallSend, 3)
		r.queue(conv.Queued{Ref: "ref-2", Text: "second"}, conv.Queued{Ref: "ref-3", Text: "third"})
		waitUntil(t, r.m, "the count of the queue", func() bool {
			return strings.Contains(screenText(r.m), "2 queued")
		})
	})
}

func TestEscInterruptsAndASecondEscDropsTheQueue(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		clk := newClock()
		r.m.now = clk.now
		r.startTurn(t)
		typeText(t, r.m, "second")
		press(t, r.m, keyEnter)
		r.waitCalls(t, harness.CallSend, 2)
		r.queue(conv.Queued{Ref: "ref-2", Text: "second"})
		waitUntil(t, r.m, "the queue", func() bool { return len(r.m.st.Queue) == 1 })

		press(t, r.m, keyEsc)
		calls := r.waitCalls(t, harness.CallInterrupt, 1)
		if calls[0].CancelQueued {
			t.Fatalf("the first esc dropped the queue")
		}
		clk.advance(time.Second)
		press(t, r.m, keyEsc)
		calls = r.waitCalls(t, harness.CallInterrupt, 2)
		if !calls[1].CancelQueued {
			t.Fatalf("the second esc kept the queue")
		}
		r.queue()
		waitUntil(t, r.m, "the empty queue", func() bool {
			rows := strings.Split(screenText(r.m), "\n")
			return len(r.m.st.Queue) == 0 && !strings.Contains(rows[len(rows)-1], "queued") && strings.Contains(strings.Join(rows, "\n"), "dropped")
		})

		// An esc long after the last is a first one again.
		clk.advance(3 * time.Second)
		press(t, r.m, keyEsc)
		if calls := r.waitCalls(t, harness.CallInterrupt, 3); calls[2].CancelQueued {
			t.Fatalf("an esc after the window dropped the queue")
		}
	})
}

func TestAnsweringAQuestionCardSendsTheChosenLabels(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		r.push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
			{ID: "lang", Header: "Language", Text: "Which language?", Options: []harness.Option{{Label: "Go"}, {Label: "Rust"}, {Label: "Zig"}}},
			{ID: "parts", Header: "Parts", Text: "Which parts?", Multi: true, Other: true, Options: []harness.Option{{Label: "Parser"}, {Label: "Printer"}, {Label: "Tests"}}},
		}}})
		r.status(conv.Blocked)
		waitUntil(t, r.m, "the question card", func() bool { return strings.Contains(screenText(r.m), "Which language?") })

		press(t, r.m, keyDown)
		press(t, r.m, keyEnter)
		waitUntil(t, r.m, "the second question", func() bool { return strings.Contains(screenText(r.m), "Which parts?") })
		if n := len(r.calls(harness.CallAnswer)); n != 0 {
			t.Fatalf("the first of two questions answered the request: %d answers", n)
		}
		press(t, r.m, keySpace)
		press(t, r.m, keyDown)
		press(t, r.m, keyDown)
		press(t, r.m, keySpace)
		typeText(t, r.m, "docs")
		if !r.m.card.onField() {
			t.Fatalf("typing did not go to the free-text field")
		}
		press(t, r.m, keyEnter)
		a := r.waitCalls(t, harness.CallAnswer, 1)[0]
		if a.RequestID != "q1" {
			t.Fatalf("answered %q", a.RequestID)
		}
		want := map[string][]string{"lang": {"Rust"}, "parts": {"Parser", "Tests", "docs"}}
		if len(a.Answer.Answers) != 2 || !slices.Equal(a.Answer.Answers["lang"], want["lang"]) || !slices.Equal(a.Answer.Answers["parts"], want["parts"]) {
			t.Fatalf("the answer is %+v, want %+v", a.Answer.Answers, want)
		}
		if a.Answer.Decision != "" {
			t.Fatalf("a question was answered with a decision %q", a.Answer.Decision)
		}
	})
}

func TestAnApprovalDialogOffersExactlyTheHarnessesOptions(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		decisions := []string{"accept", "acceptForSession", "decline", "cancel"}
		r.push(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval, Title: "Run a command", Text: "rm -rf build", Decisions: decisions}})
		r.status(conv.Blocked)
		waitUntil(t, r.m, "the approval dialog", func() bool { return r.m.card != nil && strings.Contains(screenText(r.m), "rm -rf build") })

		var got []string
		rows := strings.Split(screenText(r.m), "\n")
		for i := 0; ; i++ {
			rect, ok := r.m.p.Rect(keyCard + keyButton + itoa(i))
			if !ok {
				break
			}
			got = append(got, strings.TrimSpace(string([]rune(rows[rect.Y])[rect.X:rect.X+rect.W])))
		}
		if !slices.Equal(got, decisions) {
			t.Fatalf("the dialog offers %q, want %q", got, decisions)
		}
		s := screenText(r.m)
		for _, d := range []string{"allow", "deny", "Yes", "No"} {
			if strings.Contains(s, " "+d+" ") {
				t.Fatalf("the dialog offers %q, which the harness did not:\n%s", d, s)
			}
		}
		press(t, r.m, keyRight)
		press(t, r.m, keyEnter)
		a := r.waitCalls(t, harness.CallAnswer, 1)[0]
		if a.RequestID != "a1" || a.Answer.Decision != "acceptForSession" || a.Answer.Answers != nil {
			t.Fatalf("answered %q with %+v", a.RequestID, a.Answer)
		}
	})
}

func TestCtrlOExpandsAToolCard(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		code := 0
		r.push(harness.Event{Item: &harness.Item{
			ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...",
			Output: "ok  \tdevtools/internal/ui\t0.4s\nok  \tdevtools/internal/widget\t1.2s\n", ExitCode: &code, Duration: 2 * time.Second,
		}})
		waitUntil(t, r.m, "the tool card", func() bool { return strings.Contains(screenText(r.m), "go test ./...") })
		if s := screenText(r.m); strings.Contains(s, "devtools/internal/widget") {
			t.Fatalf("the card is open before ctrl+o:\n%s", s)
		}
		press(t, r.m, keyCtrlO)
		if s := screenText(r.m); !strings.Contains(s, "devtools/internal/widget") {
			t.Fatalf("ctrl+o did not open the card:\n%s", s)
		}
		press(t, r.m, keyCtrlO)
		if s := screenText(r.m); strings.Contains(s, "devtools/internal/widget") {
			t.Fatalf("a second ctrl+o did not close the card:\n%s", s)
		}
	})
}
