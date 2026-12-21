package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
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

func TestCtrlCInterruptsAndASecondCtrlCDropsTheQueue(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		clk := newClock()
		r.m.now = clk.now
		r.startTurn(t)
		typeText(t, r.m, "second")
		press(t, r.m, keyEnter)
		r.waitCalls(t, harness.CallSend, 2)
		r.queue(conv.Queued{Ref: "ref-2", Text: "second"})
		waitUntil(t, r.m, "the queue", func() bool { return len(r.m.st.Queue) == 1 })

		// esc never interrupts: it only leaves insert mode
		press(t, r.m, keyEsc)
		press(t, r.m, keyEsc)
		if n := len(r.calls(harness.CallInterrupt)); n != 0 || !r.m.vim.normal {
			t.Fatalf("esc interrupted the turn %d times, normal mode %v", n, r.m.vim.normal)
		}

		typeText(t, r.m, "ikept")
		press(t, r.m, keyCtrlC)
		calls := r.waitCalls(t, harness.CallInterrupt, 1)
		if calls[0].CancelQueued {
			t.Fatalf("the first ctrl+c dropped the queue")
		}
		if got := r.m.comp.Text(); got != "kept" {
			t.Fatalf("the interrupt changed the draft to %q", got)
		}
		clk.advance(time.Second)
		press(t, r.m, keyCtrlC)
		calls = r.waitCalls(t, harness.CallInterrupt, 2)
		if !calls[1].CancelQueued {
			t.Fatalf("the second ctrl+c kept the queue")
		}
		r.queue()
		waitUntil(t, r.m, "the empty queue", func() bool {
			rows := strings.Split(screenText(r.m), "\n")
			return len(r.m.st.Queue) == 0 && !strings.Contains(rows[len(rows)-1], "queued") && strings.Contains(strings.Join(rows, "\n"), "dropped")
		})

		// A ctrl+c long after the last is a first one again.
		clk.advance(3 * time.Second)
		press(t, r.m, keyCtrlC)
		if calls := r.waitCalls(t, harness.CallInterrupt, 3); calls[2].CancelQueued {
			t.Fatalf("a ctrl+c after the window dropped the queue")
		}
	})
}

func TestCtrlCOnAnIdleViewClearsTheDraftAndThenQuitsButNotRightAfterAnInterrupt(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		clk := newClock()
		r.m.now = clk.now
		r.startTurn(t)
		press(t, r.m, keyCtrlC)
		r.waitCalls(t, harness.CallInterrupt, 1)
		r.push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
		r.status(conv.Idle)
		waitUntil(t, r.m, "the idle view", func() bool { return !r.m.busy() })

		if r.m.Update(keyCtrlC); r.m.quitting {
			t.Fatal("a ctrl+c right after an interrupt quit the view")
		}
		clk.advance(max(escWindow, quitGuard) + time.Millisecond)
		typeText(t, r.m, "draft")
		if r.m.Update(keyCtrlC); r.m.quitting || !r.m.comp.Empty() {
			t.Fatalf("the first ctrl+c on a draft quit %v or kept %q", r.m.quitting, r.m.comp.Text())
		}
		if r.m.Update(keyCtrlC); !r.m.quitting {
			t.Fatal("a ctrl+c on an empty idle view did not quit")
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
			row := []rune(rows[rect.Y])
			got = append(got, strings.TrimSpace(string(row[rect.X:min(rect.X+rect.W, len(row))])))
		}
		var want []string
		for _, d := range decisions {
			want = append(want, ui.AIDecision(d))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the dialog offers %q, want %q", got, want)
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

// ctrl+o opens the fold of the newest turn, which shows its tool card; a
// click on the card's header opens the card, and a second ctrl+o folds
// the turn away again, the card with it.
func TestCtrlOOpensTheFoldOfTheNewestTurn(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		code := 0
		r.push(harness.Event{Item: &harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Run the tests."}})
		r.push(harness.Event{Item: &harness.Item{
			ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...",
			Output: "ok  \tdevtools/internal/ui\t0.4s\nok  \tdevtools/internal/widget\t1.2s\n", ExitCode: &code, Duration: 2 * time.Second,
		}})
		r.push(harness.Event{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "The tests pass."}})
		waitUntil(t, r.m, "the fold line", func() bool { return strings.Contains(screenText(r.m), ui.AI("fold-commands", "1")) })
		if s := screenText(r.m); strings.Contains(s, "go test ./...") || !strings.Contains(s, "The tests pass.") {
			t.Fatalf("the turn does not show its result alone before ctrl+o:\n%s", s)
		}
		press(t, r.m, keyCtrlO)
		if s := screenText(r.m); !strings.Contains(s, "go test ./...") || strings.Contains(s, "devtools/internal/widget") {
			t.Fatalf("ctrl+o did not open the fold with the card closed in it:\n%s", s)
		}
		x, y := cellOf(t, r.m, "go test ./...")
		mouse(r.m, widget.Press, x, y)
		mouse(r.m, widget.Release, x, y)
		if s := screenText(r.m); !strings.Contains(s, "devtools/internal/widget") {
			t.Fatalf("a click on the header did not open the card:\n%s", s)
		}
		press(t, r.m, keyCtrlO)
		if s := screenText(r.m); strings.Contains(s, "go test ./...") || strings.Contains(s, "devtools/internal/widget") {
			t.Fatalf("a second ctrl+o did not fold the turn away:\n%s", s)
		}
	})
}

// fakeHarnesses lists the models of both harnesses as the probes of the
// command do.
func fakeHarnesses(context.Context) (map[harness.Name]harness.Info, error) {
	return map[harness.Name]harness.Info{
		harness.Claude: {Version: "2.1.336", LoggedIn: true, Models: []harness.Model{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-5-5"}}},
		harness.Codex: {Version: "0.174.0", LoggedIn: true, Models: []harness.Model{
			{ID: "gpt-6-sol", Efforts: []string{"low", "medium", "high"}}, {ID: "gpt-6-astra", Efforts: []string{"high"}},
		}},
	}, nil
}

// switchModel returns a view at 80x24 of a fake conversation of Claude
// Code whose harnesses are listed by fakeHarnesses.
func switchModel(t *testing.T) (*aitest.Conversation, *Model) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	m.o.Harnesses = fakeHarnesses
	return c, m
}

// runTurn starts a turn of the fake conversation as a host would show it.
func runTurn(t *testing.T, c *aitest.Conversation, m *Model) {
	t.Helper()
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	feed(m)
	if !m.turnRuns() {
		t.Fatalf("the turn does not run")
	}
}

// toastSays reports whether a notice on screen says text.
func toastSays(m *Model, text string) bool {
	return slices.ContainsFunc(m.toasts, func(t toast) bool { return strings.Contains(t.text, text) })
}

// command types text into the composer and sends it with enter.
func command(t *testing.T, m *Model, text string) {
	t.Helper()
	typeText(t, m, text)
	press(t, m, keyEnter)
}

func TestACommandTheSwitchDroppedIsANotice(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeCommandDropped, Text: "/compact"}})
	feed(m)
	if want := ui.AI("command-dropped", "/compact"); !toastSays(m, want) {
		t.Fatalf("the notices %+v do not say %q", m.toasts, want)
	}
}

func TestAnMCPFailureTheSnapshotHoldsIsToldOnceWhenTheViewStarts(t *testing.T) {
	// The harness told the failure before the view subscribed: only the
	// snapshot holds it.
	const failure = "MCP client for `devtools` failed to start"
	st := fakeState(harness.Codex)
	st.MCPFailed = failure
	c := aitest.NewConversation(st)
	m := newModel(t, c, 80, 24, nil)
	want := ui.AI("mcp-failed", string(harness.Codex), failure)
	count := func() int {
		n := 0
		for _, t := range m.toasts {
			if t.text == want {
				n++
			}
		}
		return n
	}
	if count() != 1 {
		t.Fatalf("the notices %+v do not say %q once", m.toasts, want)
	}
	// A resync whose snapshot holds the same failure does not tell it
	// again; one that holds a new failure does.
	m.Update(eventsMsg{events: []conv.Event{{Kind: conv.KindResync}}})
	if count() != 1 {
		t.Fatalf("a resync told the same failure again: %+v", m.toasts)
	}
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeMCPFailed, Text: "again"}})
	drain(m.sub, nil) // dropped, as a full queue drops them
	m.Update(eventsMsg{events: []conv.Event{{Kind: conv.KindResync}}})
	if !toastSays(m, ui.AI("mcp-failed", string(harness.Codex), "again")) {
		t.Fatalf("the failure a resync brought is not told: %+v", m.toasts)
	}
}

func TestSlashHarnessWithANameSwitchesWithoutAPicker(t *testing.T) {
	c, m := switchModel(t)
	command(t, m, "/harness codex gpt-6-sol")
	if m.picker != nil || m.ask != nil {
		t.Fatalf("a switch with a name opened the picker or the dialog")
	}
	sw := convCalls(c, "Switch")
	if want := (conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-sol"}); len(sw) != 1 || sw[0].Switch != want {
		t.Fatalf("the switches are %+v, want one to %+v", sw, want)
	}
	if !m.comp.Empty() || len(convCalls(c, "Send")) != 0 {
		t.Fatalf("the command was sent, or left in the composer (%q)", m.comp.Text())
	}
	if m.switching {
		t.Fatalf("the switch is still on its way after it returned")
	}

	command(t, m, "/harness codex")
	if sw := convCalls(c, "Switch"); len(sw) != 2 || sw[1].Switch != (conv.SwitchTo{Harness: harness.Codex}) {
		t.Fatalf("a switch without a model is %+v", sw[len(sw)-1])
	}
	for _, bad := range []string{"/harness gemini", "/harness codex gpt-6-sol extra", "/harness claude"} {
		command(t, m, bad)
	}
	if n := len(convCalls(c, "Switch")); n != 2 {
		t.Fatalf("an unknown harness, too many words or the harness that runs made a switch: %d switches", n)
	}
	for _, want := range []string{"There is no harness gemini.", "Use /harness to choose", "The conversation runs on Claude Code already."} {
		if !toastSays(m, want) {
			t.Fatalf("the notices %+v do not say %q", m.toasts, want)
		}
	}
}

func TestSlashHarnessAloneOpensThePickerAndEnterSwitches(t *testing.T) {
	c, m := switchModel(t)
	command(t, m, "/harness")
	if m.picker == nil {
		t.Fatalf("the picker did not open")
	}
	s := screenText(m)
	for _, want := range []string{"Switch harness", "Claude Code", "runs now", "Codex", "gpt-6-sol", "gpt-6-astra"} {
		if !strings.Contains(s, want) {
			t.Fatalf("the picker does not show %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "claude-sonnet-5-5") {
		t.Fatalf("the picker offers a model of the harness that runs:\n%s", s)
	}
	if n := len(c.Calls()); n != 0 {
		t.Fatalf("opening the picker made %d calls", n)
	}
	// The harness that runs cannot be chosen: up from Codex goes around
	// it to Codex's last model.
	press(t, m, keyUp)
	if to, _ := m.picker.choose(m.picker.sel); to.Model != "gpt-6-astra" {
		t.Fatalf("up highlights %+v", to)
	}
	press(t, m, keyDown)
	press(t, m, keyDown)
	press(t, m, keyEnter)
	if m.picker != nil {
		t.Fatalf("the picker stayed open after enter")
	}
	sw := convCalls(c, "Switch")
	if want := (conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-sol"}); len(sw) != 1 || sw[0].Switch != want {
		t.Fatalf("the switches are %+v, want one to %+v", sw, want)
	}
}

func TestEscClosesThePickerWithoutSwitching(t *testing.T) {
	c, m := switchModel(t)
	runTurn(t, c, m)
	command(t, m, "/harness")
	if m.picker == nil {
		t.Fatalf("the picker did not open")
	}
	press(t, m, keyDown)
	press(t, m, keyEsc)
	if m.picker != nil {
		t.Fatalf("esc did not close the picker")
	}
	for _, method := range []string{"Switch", "Interrupt", "Send"} {
		if n := len(convCalls(c, method)); n != 0 {
			t.Fatalf("esc on the picker made %d calls of %s", n, method)
		}
	}
	if s := screenText(m); strings.Contains(s, "Switch harness") {
		t.Fatalf("the picker is still drawn:\n%s", s)
	}
}

func TestASwitchWhileATurnRunsAsksWhetherToWaitOrInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keys      []tea.KeyPressMsg
		interrupt bool
	}{
		{"wait", nil, false},
		{"interrupt", []tea.KeyPressMsg{keyRight}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m := switchModel(t)
			runTurn(t, c, m)
			command(t, m, "/harness codex gpt-6-sol")
			if m.ask == nil {
				t.Fatalf("a switch while a turn runs did not ask")
			}
			if s := screenText(m); !strings.Contains(s, "Wait for the turn") || !strings.Contains(s, "Interrupt it") {
				t.Fatalf("the dialog does not offer both:\n%s", s)
			}
			if n := len(convCalls(c, "Switch")); n != 0 {
				t.Fatalf("the switch was made before the answer")
			}
			for _, k := range tc.keys {
				press(t, m, k)
			}
			press(t, m, keyEnter)
			if m.ask != nil {
				t.Fatalf("the dialog stayed open")
			}
			want := conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-sol", Interrupt: tc.interrupt}
			if sw := convCalls(c, "Switch"); len(sw) != 1 || sw[0].Switch != want {
				t.Fatalf("the switches are %+v, want one to %+v", sw, want)
			}
			if n := len(convCalls(c, "Interrupt")); n != 0 {
				t.Fatalf("the view interrupted by itself; the switch does")
			}
		})
	}
	t.Run("esc", func(t *testing.T) {
		c, m := switchModel(t)
		runTurn(t, c, m)
		command(t, m, "/harness codex")
		press(t, m, keyEsc)
		if m.ask != nil || len(convCalls(c, "Switch")) != 0 || len(convCalls(c, "Interrupt")) != 0 {
			t.Fatalf("esc on the dialog did not cancel the switch alone: %+v", c.Calls())
		}
	})
}

func TestOtherSlashTextIsSentToTheHarnessUnchanged(t *testing.T) {
	c, m := switchModel(t)
	texts := []string{"/compacting", "/harnesses", "/review the /harness command", " /harness codex", "/models gpt-6-sol"}
	for _, text := range texts {
		command(t, m, text)
	}
	var got []string
	for _, call := range convCalls(c, "Send") {
		got = append(got, call.Input.Text)
	}
	if !slices.Equal(got, texts) {
		t.Fatalf("sent %q, want %q", got, texts)
	}
	if m.picker != nil || len(convCalls(c, "Switch")) != 0 {
		t.Fatalf("slash text other than /harness switched or opened the picker")
	}
}

func TestAFailedListingShowsTheHarnessesWithoutModels(t *testing.T) {
	c, m := switchModel(t)
	calls := 0
	m.o.Harnesses = func(ctx context.Context) (map[harness.Name]harness.Info, error) {
		calls++
		all, _ := fakeHarnesses(ctx)
		return map[harness.Name]harness.Info{harness.Claude: all[harness.Claude]}, errors.New("codex: not logged in")
	}
	command(t, m, "/harness")
	if s := screenText(m); !strings.Contains(s, "Codex") || strings.Contains(s, "gpt-6-sol") {
		t.Fatalf("the picker after a failed listing:\n%s", s)
	}
	if !toastSays(m, "The models could not be listed: codex: not logged in") {
		t.Fatalf("the failure is not a notice: %+v", m.toasts)
	}
	press(t, m, keyEnter)
	if sw := convCalls(c, "Switch"); len(sw) != 1 || sw[0].Switch != (conv.SwitchTo{Harness: harness.Codex}) {
		t.Fatalf("the harness's own row switched to %+v", sw)
	}
	command(t, m, "/harness")
	if calls != 2 {
		t.Fatalf("the picker listed %d times; a failed listing is tried again", calls)
	}
}

func TestAFailedSwitchIsANotice(t *testing.T) {
	c, m := switchModel(t)
	c.FailNext("Switch", errors.New("codex could not be started"))
	command(t, m, "/harness codex")
	if !toastSays(m, "Not switched: codex could not be started") {
		t.Fatalf("the failure is not a notice: %+v", m.toasts)
	}
	c.FailNext("Switch", conv.ErrSwitching)
	command(t, m, "/harness codex")
	if !toastSays(m, "A switch of harness is running already.") {
		t.Fatalf("a switch that runs already is not a notice: %+v", m.toasts)
	}
}

// heldSwitch is a fake conversation whose Switch waits until release is
// closed, as a switch that waits for a turn does.
type heldSwitch struct {
	*aitest.Conversation
	release chan struct{}
}

func (h *heldSwitch) Switch(ctx context.Context, to conv.SwitchTo) error {
	select {
	case <-h.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return h.Conversation.Switch(ctx, to)
}

// within runs cmd and its batches on another goroutine and hands the
// model the messages that come back within five seconds, failing the test
// otherwise.
func within(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	got := make(chan tea.Msg, 1)
	go func() { got <- cmd() }()
	select {
	case msg := <-got:
		exec(t, m, func() tea.Msg { return msg })
	case <-time.After(5 * time.Second):
		t.Fatalf("the call is held")
	}
}

func TestAnswersAndInterruptsAreNotHeldBehindASwitchThatWaits(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	h := &heldSwitch{Conversation: c, release: make(chan struct{})}
	clk := newClock()
	m := newModel(t, h, 80, 24, clk)
	runTurn(t, c, m)
	command(t, m, "/harness codex")
	_, sw := m.Update(keyEnter) // wait for the turn
	if !m.switching {
		t.Fatalf("the switch is not on its way")
	}
	switched := make(chan tea.Msg, 1)
	go func() { switched <- sw() }()

	// The approval comes a while after the typing: enter answers it at once
	// (card.guard).
	clk.advance(typedWithin + time.Millisecond)
	c.PushHarness(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval, Text: "rm -rf build", Decisions: []string{"accept", "decline"}}})
	feed(m)
	_, cmd := m.Update(keyEnter)
	within(t, m, cmd)
	if a := convCalls(c, "Answer"); len(a) != 1 || a[0].Answer.Decision != "accept" {
		t.Fatalf("the answer did not reach the conversation while the switch waits: %+v", a)
	}
	_, cmd = m.Update(keyCtrlC)
	within(t, m, cmd)
	if n := len(convCalls(c, "Interrupt")); n != 1 {
		t.Fatalf("the interrupt did not reach the conversation while the switch waits")
	}

	// A message sent now waits for the switch and goes after it.
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "a1"}})
	feed(m)
	typeText(t, m, "next")
	_, send := m.Update(keyEnter)
	sent := make(chan tea.Msg, 1)
	go func() { sent <- send() }()
	select {
	case <-sent:
		t.Fatalf("a message went past the switch that waits")
	case <-time.After(50 * time.Millisecond):
	}
	close(h.release)
	m.Update(<-switched)
	m.Update(<-sent)
	if m.switching {
		t.Fatalf("the switch is still on its way after it returned")
	}
	var order []string
	for _, call := range c.Calls() {
		order = append(order, call.Method)
	}
	if want := []string{"Answer", "Interrupt", "Switch", "Send"}; !slices.Equal(order, want) {
		t.Fatalf("the calls reached the conversation as %q, want %q", order, want)
	}
}

func TestADividerGoesBeforeTheFirstItemOfEachSegment(t *testing.T) {
	tr := newTranscript(newStyles(ui.Theme{}, 0), time.Now, newImageStore())
	st := conv.State{
		Items:   []harness.Item{{ID: "a", Type: harness.ItemUser}, {ID: "b", Type: harness.ItemUser}, {ID: "c", Type: harness.ItemUser}},
		Omitted: 1,
		Segments: []conv.Segment{
			{Harness: harness.Claude, AtItem: 0}, {Harness: harness.Codex, Model: "gpt-6-sol", AtItem: 0},
			{Harness: harness.Claude, AtItem: 2}, {Harness: harness.Codex, AtItem: 4},
		},
	}
	tr.sync(&st)
	var keys []string
	for i := range tr.Len() {
		keys = append(keys, tr.Key(i))
	}
	want := []string{keyOmitted, keyDivider + "0/1", "a", keyDivider + "2/0", "b", "c", keyDivider + "4/0"}
	if !slices.Equal(keys, want) {
		t.Fatalf("the rows are %q, want %q", keys, want)
	}
	if l := tr.dividerLabel(1); l != "Codex takes over with gpt-6-sol" {
		t.Fatalf("the divider says %q", l)
	}
	if tr.Version(1) == tr.Version(3) {
		t.Fatalf("two dividers of different labels have one version")
	}
}

func TestTheDividerOfASwitchNamesTheModelTheHarnessReportsLater(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, newClock())
	userSaid(c, "u1", "Hello.")
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 1}})
	feed(m)
	if l := m.tr.dividerLabel(1); l != "Codex takes over" {
		t.Fatalf("the divider before the model is known says %q", l)
	}
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th-1", Model: "gpt-6-sol"}})
	feed(m)
	if l := m.tr.dividerLabel(1); l != "Codex takes over with gpt-6-sol" {
		t.Fatalf("the divider after the session reported its model says %q", l)
	}
}

func TestALaterModelDoesNotRenameTheModelThatTookOverAtASwitch(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, newClock())
	userSaid(c, "u1", "Hello.")
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 1}})
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th-1", Model: "gpt-6-sol", Effort: "medium"}})
	feed(m)
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th-1", Model: "gpt-6-luna", Effort: "medium"}})
	feed(m)
	if l := m.tr.dividerLabel(1); l != "Codex takes over with gpt-6-sol" {
		t.Fatalf("after /model the divider of the switch says %q", l)
	}
	rows := strings.Split(screenText(m), "\n")
	if bar := rows[len(rows)-1]; !strings.Contains(bar, "gpt-6-luna") {
		t.Fatalf("the status bar does not show the model set later: %q", bar)
	}
}

func TestASecondEscDropsTheMessageHeldBehindASwitchThatWaits(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	h := &heldSwitch{Conversation: c, release: make(chan struct{})}
	clk := newClock()
	m := newModel(t, h, 80, 24, clk)
	runTurn(t, c, m)
	command(t, m, "/harness codex")
	_, sw := m.Update(keyEnter) // wait for the turn
	switched := make(chan tea.Msg, 1)
	go func() { switched <- sw() }()

	// A message sent while the switch waits is held behind it, and both
	// ctrl+cs go past it.
	typeText(t, m, "held")
	_, send := m.Update(keyEnter)
	sent := make(chan tea.Msg, 1)
	go func() { sent <- send() }()
	_, cmd := m.Update(keyCtrlC)
	within(t, m, cmd)
	clk.advance(time.Second)
	_, cmd = m.Update(keyCtrlC)
	within(t, m, cmd)
	if calls := convCalls(c, "Interrupt"); len(calls) != 2 || !calls[1].CancelQueued {
		t.Fatalf("the ctrl+cs made %+v", calls)
	}
	if !toastSays(m, ui.AI("queue-dropped")) {
		t.Fatalf("the second ctrl+c does not say that the queue was dropped: %+v", m.toasts)
	}

	// A message sent after the second ctrl+c is not dropped by it.
	typeText(t, m, "after")
	_, later := m.Update(keyEnter)
	sentLater := make(chan tea.Msg, 1)
	go func() { sentLater <- later() }()

	close(h.release)
	m.Update(<-switched)
	m.Update(<-sent)
	m.Update(<-sentLater)
	var texts []string
	for _, call := range convCalls(c, "Send") {
		texts = append(texts, call.Input.Text)
	}
	if !slices.Equal(texts, []string{"after"}) {
		t.Fatalf("after the switch the conversation got %q, want only the message sent after the second ctrl+c", texts)
	}
	if m.pending != 0 || toastSays(m, "Not sent") {
		t.Fatalf("the dropped message is still pending (%d) or a failure: %+v", m.pending, m.toasts)
	}
}

// heldSend is a fake conversation whose Send waits until release is
// closed, as a send still on its way to the host does.
type heldSend struct {
	*aitest.Conversation
	release chan struct{}
}

func (h *heldSend) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	select {
	case <-h.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return h.Conversation.Send(ctx, in)
}

func TestASwitchRightAfterASendAsksWhetherToWaitOrInterrupt(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	h := &heldSend{Conversation: c, release: make(chan struct{})}
	m := newModel(t, h, 80, 24, nil)
	typeText(t, m, "hello")
	_, send := m.Update(keyEnter)
	sent := make(chan tea.Msg, 1)
	go func() { sent <- send() }()
	// The host may have started the turn of the send by the time the
	// switch reaches it; the events have not said so yet.
	typeText(t, m, "/harness codex")
	m.Update(keyEnter)
	if m.ask == nil || m.switching {
		t.Fatalf("a switch made while a send is on its way did not ask (switching %v)", m.switching)
	}
	close(h.release)
	m.Update(<-sent)
	_, cmd := m.Update(keyRight)
	exec(t, m, cmd)
	press(t, m, keyEnter)
	if sw := convCalls(c, "Switch"); len(sw) != 1 || sw[0].Switch != (conv.SwitchTo{Harness: harness.Codex, Interrupt: true}) {
		t.Fatalf("the switches are %+v", sw)
	}
}

func TestAPasteUnderThePickerOrTheDialogReachesNoEditor(t *testing.T) {
	question := &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "name", Text: "Which name?", Other: true, Options: []harness.Option{{Label: "a"}}},
	}}
	for _, tc := range []struct {
		name string
		open func(t *testing.T, c *aitest.Conversation, m *Model)
	}{
		{"picker", func(t *testing.T, c *aitest.Conversation, m *Model) {
			command(t, m, "/harness")
			if m.picker == nil {
				t.Fatalf("the picker did not open")
			}
		}},
		{"dialog", func(t *testing.T, c *aitest.Conversation, m *Model) {
			runTurn(t, c, m)
			command(t, m, "/harness codex")
			if m.ask == nil {
				t.Fatalf("the dialog did not open")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m := switchModel(t)
			tc.open(t, c, m)
			m.Update(tea.PasteMsg{Content: "pasted"})
			if !m.comp.Empty() {
				t.Fatalf("the paste reached the composer: %q", m.comp.Text())
			}
			// A question that arrives while the overlay is open does not
			// take the paste either.
			c.PushHarness(harness.Event{Request: question})
			feed(m)
			m.Update(tea.PasteMsg{Content: "pasted"})
			if m.card == nil || m.card.other.Text() != "" || !m.comp.Empty() {
				t.Fatalf("the paste reached the question's answer (%v) or the composer (%q)", m.card != nil && m.card.other.Text() != "", m.comp.Text())
			}
		})
	}
}

func TestThePickerSaysAHarnessRowTakesTheModelUsedLast(t *testing.T) {
	st := fakeState(harness.Claude)
	m := newModel(t, aitest.NewConversation(st), 80, 24, nil)
	m.o.Harnesses = fakeHarnesses
	command(t, m, "/harness")
	if s := screenText(m); !strings.Contains(s, ui.AI("picker-default")) || strings.Contains(s, ui.AI("picker-last")) {
		t.Fatalf("a harness the conversation has not run on does not say its default model:\n%s", s)
	}

	// The conversation ran on Codex with gpt-6-astra, then on Claude
	// again: Codex's row switches with no model, which the host takes as
	// gpt-6-astra, not Codex's default.
	st.Segments = []conv.Segment{{Harness: harness.Claude}, {Harness: harness.Codex, Model: "gpt-6-astra", AtItem: 0}, {Harness: harness.Claude, AtItem: 0}}
	m = newModel(t, aitest.NewConversation(st), 80, 24, nil)
	m.o.Harnesses = fakeHarnesses
	command(t, m, "/harness")
	if s := screenText(m); strings.Contains(s, ui.AI("picker-default")) || !strings.Contains(s, ui.AI("picker-last")) {
		t.Fatalf("a harness the conversation ran on promises its default model:\n%s", s)
	}
	if to, ok := m.picker.choose(m.picker.sel); !ok || to != (conv.SwitchTo{Harness: harness.Codex}) {
		t.Fatalf("the harness's row switches to %+v", to)
	}
}

// keyCtrlS steers.
var keyCtrlS = tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}

// queueRows returns the rows of the list above the composer as the screen
// shows them, trimmed; none when it is not shown.
func queueRows(m *Model) []string {
	s := strings.Split(screenText(m), "\n")
	r, ok := m.p.Rect(keyQueue)
	if !ok {
		return nil
	}
	var out []string
	for y := r.Y; y < r.Y+r.H && y < len(s); y++ {
		out = append(out, strings.TrimSpace(s[y]))
	}
	return out
}

func TestCtrlSSteersWhileATurnRunsAndEnterQueues(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		r.startTurn(t)
		typeText(t, r.m, "after this turn")
		press(t, r.m, keyEnter)
		typeText(t, r.m, "use the new lexer")
		press(t, r.m, keyCtrlS)
		send := r.waitCalls(t, harness.CallSend, 3)
		if send[1].Input.Text != "after this turn" || send[1].Input.Delivery != harness.Queue {
			t.Fatalf("enter sent %+v, want it queued", send[1].Input)
		}
		if send[2].Input.Text != "use the new lexer" || send[2].Input.Delivery != harness.Steer {
			t.Fatalf("ctrl+s sent %+v, want it steered", send[2].Input)
		}
		if !r.m.comp.Empty() {
			t.Fatalf("ctrl+s left %q in the composer", r.m.comp.Text())
		}
		r.queue(conv.Queued{Ref: "ref-2", Text: "after this turn"})
		waitUntil(t, r.m, "the list of the queued and the steered message", func() bool {
			rows := queueRows(r.m)
			return len(rows) == 2 && strings.Contains(rows[0], "steered") && strings.Contains(rows[0], "use the new lexer") &&
				strings.Contains(rows[1], "queued") && strings.Contains(rows[1], "after this turn")
		})
		// The host queues the steered message nowhere: the count is the
		// queued one's alone.
		if n := len(r.m.st.Queue); n != 1 {
			t.Fatalf("the queue holds %d messages, want the queued one alone: %+v", n, r.m.st.Queue)
		}
		rows := strings.Split(screenText(r.m), "\n")
		if bar := rows[len(rows)-1]; !strings.Contains(bar, "1 queued") {
			t.Fatalf("the status bar does not count the queued message: %q", bar)
		}
	})
}

func TestCtrlSWithNoTurnRunningSendsNormally(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		typeText(t, r.m, "hello there")
		press(t, r.m, keyCtrlS)
		send := r.waitCalls(t, harness.CallSend, 1)
		if send[0].Input.Text != "hello there" || send[0].Input.Delivery != harness.Queue {
			t.Fatalf("ctrl+s with no turn sent %+v", send[0].Input)
		}
		if len(r.m.steered) != 0 || queueRows(r.m) != nil {
			t.Fatalf("a message sent with no turn running is listed as steered: %+v", r.m.steered)
		}
		press(t, r.m, keyCtrlS)
		if n := len(r.calls(harness.CallSend)); n != 1 {
			t.Fatalf("ctrl+s on an empty composer sent: %d sends", n)
		}
	})
}

func TestTheQueuedMessagesAreListedAboveTheComposerAndASecondEscDropsThem(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		clk := newClock()
		r.m.now = clk.now
		r.startTurn(t)
		texts := []string{"second", "third\nwith a second line", "fourth", "fifth"}
		var q []conv.Queued
		for i, text := range texts {
			r.m.comp.Insert(text)
			press(t, r.m, keyEnter)
			r.waitCalls(t, harness.CallSend, i+2)
			q = append(q, conv.Queued{Ref: harness.TurnRef("ref-" + itoa(i+2)), Text: text})
		}
		r.queue(q...)
		waitUntil(t, r.m, "the list of the queued messages", func() bool {
			rows := queueRows(r.m)
			return len(rows) == maxQueueRows && strings.Contains(rows[0], "second") &&
				strings.Contains(rows[1], "third with a second line") && strings.Contains(rows[2], "and 2 more")
		})
		list, _ := r.m.p.Rect(keyQueue)
		box, _ := r.m.p.Rect(keyComposer)
		if list.Y+list.H != box.Y {
			t.Fatalf("the list at %+v is not right above the composer at %+v", list, box)
		}

		press(t, r.m, keyCtrlC)
		clk.advance(time.Second)
		press(t, r.m, keyCtrlC)
		if calls := r.waitCalls(t, harness.CallInterrupt, 2); !calls[1].CancelQueued {
			t.Fatalf("the second ctrl+c kept the queue")
		}
		r.queue()
		waitUntil(t, r.m, "the list gone", func() bool { return queueRows(r.m) == nil && len(r.m.st.Queue) == 0 })
	})
}

func TestASteeredMessageIsListedUntilItsTurnCoversItOrRunsAsItsOwn(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	runTurn(t, c, m)
	steer := func(text string) {
		t.Helper()
		typeText(t, m, text)
		press(t, m, keyCtrlS)
	}
	steer("covered")
	steer("its own")
	if len(m.steered) != 2 || m.steered[0].ref != "ref-1" || m.steered[1].ref != "ref-2" {
		t.Fatalf("the steered messages are %+v", m.steered)
	}
	// The turn covers the first: claude took it in after a tool result.
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK, Covers: []harness.TurnRef{"ref-1"}}})
	feed(m)
	if rows := queueRows(m); len(rows) != 1 || !strings.Contains(rows[0], "its own") {
		t.Fatalf("after the turn that covers the first the list is %q", rows)
	}
	// No tool call took the second in: it runs as its own turn, and is no
	// longer said to be steered.
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: "ref-2", Phase: harness.TurnStarted}})
	feed(m)
	if rows := queueRows(m); rows != nil {
		t.Fatalf("a steer that runs as its own turn is still listed: %q", rows)
	}

	// The events of the turn may come before the send returns its ref.
	typeText(t, m, "early")
	cmd := m.key(keyCtrlS)
	done := cmd()
	if len(m.steered) != 1 || m.steered[0].ref != "" {
		t.Fatalf("a steer on its way is not listed: %+v", m.steered)
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: "ref-2", Phase: harness.TurnEnded, Status: harness.TurnOK, Covers: []harness.TurnRef{"ref-3"}}})
	feed(m)
	m.Update(done)
	if len(m.steered) != 0 {
		t.Fatalf("a steer covered before its send returned is still listed: %+v", m.steered)
	}

	// A failed steer goes at once.
	c.FailNext(aitest.ConvSend, errors.New("the harness has gone"))
	steer("failed")
	if len(m.steered) != 0 || !toastSays(m, "Not sent: the harness has gone") {
		t.Fatalf("a failed steer is listed (%+v), or not told: %+v", m.steered, m.toasts)
	}

	// A Codex steer whose turn never covers it goes once the conversation
	// is idle.
	cx, mx := codexModel(t)
	runTurn(t, cx, mx)
	typeText(t, mx, "lost")
	press(t, mx, keyCtrlS)
	cx.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(mx)
	if len(mx.steered) != 0 {
		t.Fatalf("a codex steer is listed once the conversation is idle: %+v", mx.steered)
	}
}

func TestAClaudeSteerThatRunsAsItsOwnTurnStaysListedThroughIdle(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	runTurn(t, c, m)
	typeText(t, m, "use the new lexer")
	press(t, m, keyCtrlS)
	if len(m.steered) != 1 {
		t.Fatalf("the steer is not listed: %+v", m.steered)
	}
	ref := m.steered[0].ref
	// The result ends the turn without covering the steer, which claude
	// runs next as a turn of its own; the host is idle in between, and the
	// start may come in the same batch.
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(m)
	if rows := queueRows(m); len(rows) != 1 || !strings.Contains(rows[0], "use the new lexer") {
		t.Fatalf("the steer is not listed while the host is idle before its turn: %q", rows)
	}
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: ref, Phase: harness.TurnStarted}})
	feed(m)
	if rows := queueRows(m); rows != nil {
		t.Fatalf("the steer is still listed once it runs as its own turn: %q", rows)
	}

	// A steer whose send returns while the host is idle stays listed
	// too, and one that claude cancels ends as a turn of its ref.
	typeText(t, m, "and the parser")
	cmd := m.key(keyCtrlS)
	done := cmd()
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(m)
	m.Update(done)
	if len(m.steered) != 1 || m.steered[0].ref == "" {
		t.Fatalf("a steer that returned while idle is not listed under its ref: %+v", m.steered)
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: string(m.steered[0].ref), Ref: m.steered[0].ref, Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
	feed(m)
	if len(m.steered) != 0 {
		t.Fatalf("a steer claude cancelled is still listed: %+v", m.steered)
	}
}

func TestASteerReachesTheHarnessAsSteerAndTheDriverKeepsHoldingTheQueue(t *testing.T) {
	c, f := hostConv(t)
	f.SetAdvance(true)
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "first")
	press(t, m, keyEnter)
	waitUntil(t, m, "the first send", func() bool { return len(fakeCalls(f, harness.CallSend)) == 1 })
	first := fakeCalls(f, harness.CallSend)[0].Ref
	f.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnStarted}})
	waitUntil(t, m, "the turn's start", func() bool { return m.st.Turn == "t1" })

	typeText(t, m, "queued")
	press(t, m, keyEnter)
	typeText(t, m, "steered")
	press(t, m, keyCtrlS)
	waitUntil(t, m, "both sends", func() bool { return len(fakeCalls(f, harness.CallSend)) == 3 })
	sends := fakeCalls(f, harness.CallSend)
	if sends[1].Input.Delivery != harness.Queue || sends[2].Input.Delivery != harness.Steer {
		t.Fatalf("the harness got %+v and %+v", sends[1].Input, sends[2].Input)
	}
	// The driver holds the queued message, and only that one; the host
	// lists only that one in its queue.
	if held := f.Held(); len(held) != 1 || held[0].Input.Text != "queued" {
		t.Fatalf("the driver holds %+v", held)
	}
	waitUntil(t, m, "the queued message in the host's queue", func() bool {
		return len(m.st.Queue) == 1 && m.st.Queue[0].Text == "queued" && len(m.steered) == 1 && m.steered[0].ref == sends[2].Ref
	})
	if q := c.Snapshot().Queue; len(q) != 1 {
		t.Fatalf("the host queued %+v", q)
	}

	// The end of the turn covers the steer, and the driver starts the
	// queued message: the queue and the list empty.
	f.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: first, Phase: harness.TurnEnded, Status: harness.TurnOK, Covers: []harness.TurnRef{sends[2].Ref}}})
	waitUntil(t, m, "the queued message's turn", func() bool {
		return len(m.st.Queue) == 0 && len(m.steered) == 0 && queueRows(m) == nil && m.st.Turn == "held-"+string(sends[1].Ref)
	})
	if held := f.Held(); len(held) != 0 {
		t.Fatalf("the driver still holds %+v after the turn", held)
	}
}

func TestSlashCompactCallsCompactAndShowsCompacting(t *testing.T) {
	compacting := ui.AI("status-compacting")

	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	command(t, m, "/compact")
	if n := len(convCalls(c, aitest.ConvCompact)); n != 1 || len(convCalls(c, aitest.ConvSend)) != 0 {
		t.Fatalf("/compact made %+v", c.Calls())
	}
	if !statusBarSays(m, compacting) {
		t.Fatalf("the status bar does not say compacting:\n%s", screenText(m))
	}
	item(c, harness.Item{ID: "k1", Turn: "t1", Type: harness.ItemCompaction, State: harness.ItemRunning})
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("compacting")) || !statusBarSays(m, compacting) {
		t.Fatalf("the compaction's divider does not show while it runs:\n%s", s)
	}
	item(c, harness.Item{ID: "k1", Turn: "t1", Type: harness.ItemCompaction, State: harness.ItemDone, Trigger: harness.CompactManual})
	feed(m)
	if statusBarSays(m, compacting) {
		t.Fatalf("the status bar still says compacting after the compaction:\n%s", screenText(m))
	}
	command(t, m, "/compact keep the tests")
	if !toastSays(m, ui.AI("compact-usage")) || len(convCalls(c, aitest.ConvCompact)) != 1 {
		t.Fatalf("/compact with words is not refused: %+v", m.toasts)
	}

	// While a turn runs Claude Code's driver holds it: the turn that ran
	// does not end it, the next one does.
	runTurn(t, c, m)
	command(t, m, "/compact")
	if n := len(convCalls(c, aitest.ConvCompact)); n != 2 {
		t.Fatalf("a /compact during a turn of Claude Code was not made: %d calls", n)
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if !statusBarSays(m, compacting) {
		t.Fatalf("the end of the turn before ended the compaction")
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnStarted}})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if statusBarSays(m, compacting) {
		t.Fatalf("the end of the compaction's turn did not end it")
	}

	// A harness that does not offer it says so.
	c.FailNext(aitest.ConvCompact, errors.ErrUnsupported)
	command(t, m, "/compact")
	if statusBarSays(m, compacting) || !toastSays(m, ui.AI("not-offered", "claude", cmdCompact)) {
		t.Fatalf("a refused /compact still says compacting, or is not told: %+v", m.toasts)
	}

	// Codex compacts only between turns.
	cx, mx := codexModel(t)
	runTurn(t, cx, mx)
	command(t, mx, "/compact")
	if len(convCalls(cx, aitest.ConvCompact)) != 0 || !toastSays(mx, ui.AI("compact-busy", "codex")) || statusBarSays(mx, compacting) {
		t.Fatalf("a /compact of codex during a turn was made, or not refused: %+v", mx.toasts)
	}
	cx.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	cx.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(mx)
	command(t, mx, "/compact")
	if len(convCalls(cx, aitest.ConvCompact)) != 1 || !statusBarSays(mx, compacting) {
		t.Fatalf("a /compact of codex between turns was not made")
	}
}

// statusBarSays reports whether the last row of m's screen says word.
func statusBarSays(m *Model, word string) bool {
	rows := strings.Split(screenText(m), "\n")
	return strings.Contains(rows[len(rows)-1], word)
}

func TestTheTurnOfAMessageQueuedBeforeACompactDoesNotEndIt(t *testing.T) {
	compacting := ui.AI("status-compacting")
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	runTurn(t, c, m)
	// Messages queued before the /compact: one the host's queue lists, from
	// this view or another, and one of this view whose send returns its ref
	// after the /compact was asked for.
	command(t, m, "first")
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "ref-1", Text: "first"}, {Ref: "other", Text: "from elsewhere"}}})
	feed(m)
	typeText(t, m, "second")
	_, send := m.Update(keyEnter)
	sent := send()
	command(t, m, "/compact")
	m.Update(sent)
	if !statusBarSays(m, compacting) {
		t.Fatalf("the status bar does not say compacting:\n%s", screenText(m))
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	for i, ref := range []harness.TurnRef{"ref-1", "other", "ref-2"} {
		id := "q" + itoa(i)
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
		c.Push(conv.Event{Kind: conv.KindQueue, Queue: nil})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
		feed(m)
		if !statusBarSays(m, compacting) {
			t.Fatalf("the end of the turn of %s, queued before the /compact, ended it:\n%s", ref, screenText(m))
		}
	}
	// The /compact's own turn, whose ref the view never saw, ends it.
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "k", Ref: "compact", Phase: harness.TurnStarted}})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "k", Ref: "compact", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if statusBarSays(m, compacting) {
		t.Fatalf("the end of the compaction's turn did not end it")
	}
}

func TestAViewAttachedDuringACompactionSaysCompacting(t *testing.T) {
	st := fakeState(harness.Claude)
	st.Status = conv.Working
	st.Turn = "t1"
	st.Items = []harness.Item{{ID: "k1", Turn: "t1", Type: harness.ItemCompaction, State: harness.ItemRunning}}
	c := aitest.NewConversation(st)
	m := newModel(t, c, 80, 24, nil)
	if !statusBarSays(m, ui.AI("status-compacting")) {
		t.Fatalf("a view attached while a compaction runs does not say compacting:\n%s", screenText(m))
	}
	item(c, harness.Item{ID: "k1", Turn: "t1", Type: harness.ItemCompaction, State: harness.ItemDone, Trigger: harness.CompactAuto})
	feed(m)
	if statusBarSays(m, ui.AI("status-compacting")) {
		t.Fatalf("the status bar still says compacting after the compaction")
	}
}

func TestTheDividerOfACompactionSaysHowItEnded(t *testing.T) {
	for _, c := range []struct {
		it   harness.Item
		want string
	}{
		{harness.Item{Type: harness.ItemCompaction, State: harness.ItemRunning}, "Compacting the conversation…"},
		{harness.Item{Type: harness.ItemCompaction, State: harness.ItemDeclined}, "Conversation not compacted"},
		{harness.Item{Type: harness.ItemCompaction, State: harness.ItemFailed}, "Compacting the conversation failed"},
		{harness.Item{Type: harness.ItemCompaction, State: harness.ItemDone}, "Conversation compacted"},
	} {
		if got := compactionLabel(c.it); got != c.want {
			t.Errorf("a compaction %s says %q, want %q", c.it.State, got, c.want)
		}
	}
}

func TestAConversationThatContinuesAnotherOpensWithADividerNamingIt(t *testing.T) {
	for _, c := range []struct {
		id, ref, want string
	}{
		{conv.ContinuedID, "claude:00000000-0000-4000-8000-000000000001", ui.AI("continued-from", "claude:00000000-0000-4000-8000-000000000001")},
		{conv.ForkedID, "codex:thread-9", ui.AI("forked-from", "codex:thread-9")},
	} {
		st := fakeState(harness.Codex)
		st.Items = []harness.Item{
			{ID: c.id, Type: harness.ItemCompaction, State: harness.ItemDone, Text: c.ref},
			{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Go on with the parser."},
		}
		m := newModel(t, aitest.NewConversation(st), 80, 24, nil)
		s := screenText(m)
		if !strings.Contains(s, c.want) || strings.Contains(s, ui.AI("compacted")) {
			t.Errorf("a conversation opened by %s does not show %q:\n%s", c.id, c.want, s)
		}
		if at, user := strings.Index(s, c.want), strings.Index(s, "Go on with the parser."); at < 0 || user < at {
			t.Errorf("the divider of %s is not above the first message:\n%s", c.id, s)
		}
	}
}

func TestANoteDevtoolsQueuedShowsUnderItsLabelWithoutItsMark(t *testing.T) {
	st := fakeState(harness.Claude)
	st.Items = []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone,
			Text: conv.NoteMark + "The conversation c1 that you spawned has finished its turn."},
		{ID: "u2", Turn: "t2", Type: harness.ItemUser, State: harness.ItemDone, Text: "Go on with the parser."},
	}
	m := newModel(t, aitest.NewConversation(st), 100, 24, nil)
	s := screenText(m)
	label := ui.AI("note-from-devtools")
	if strings.Count(s, label) != 1 || strings.Contains(s, strings.TrimSpace(conv.NoteMark)) {
		t.Fatalf("the note is not shown once under its label, without its mark:\n%s", s)
	}
	at, note, user := strings.Index(s, label), strings.Index(s, "The conversation c1"), strings.Index(s, "Go on with the parser.")
	if at < 0 || note < at || user < note {
		t.Fatalf("the label is not above the note, or the user's message is labelled:\n%s", s)
	}
}

// A view that attaches while a command runs, after a resume or from a
// parent's sidebar, counts its elapsed time from when the host saw the
// command start (Item.Started), not from when the view first saw it.
func TestARunningCardOfAViewThatAttachedLateCountsFromTheItemsStart(t *testing.T) {
	clk := newClock()
	st := fakeState(harness.Claude)
	st.Status, st.Turn = conv.Working, "t1"
	st.Items = []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Run the slow command."},
		{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "sleep 30", Started: clk.now().Add(-7 * time.Second)},
	}
	c := aitest.NewConversation(st)
	m := newModel(t, c, 80, 24, clk)
	feed(m)
	m.tr.setFold("t1", true) // the card is a step of the turn: its fold shows it
	card := func() string {
		for _, row := range strings.Split(screenText(m), "\n") {
			if strings.Contains(row, header("Run", "sleep 30")) {
				return row
			}
		}
		t.Fatalf("no card of the command:\n%s", screenText(m))
		return ""
	}
	if row := card(); !strings.Contains(row, "7.0s") {
		t.Fatalf("the card of a command that started 7s before the attach says %q", row)
	}
	clk.advance(2 * time.Second)
	m.Update(tickMsg{})
	if row := card(); !strings.Contains(row, "9.0s") {
		t.Fatalf("2s later the card says %q", row)
	}
	// A later snapshot of the item, its start kept, counts on from it.
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "sleep 30", Output: "x", Started: clk.now().Add(-9 * time.Second)})
	feed(m)
	clk.advance(time.Second)
	m.Update(tickMsg{})
	if row := card(); !strings.HasSuffix(row, " 10s") {
		t.Fatalf("after an update the card says %q", row)
	}
}

func TestEnterAndSpaceTypedForTheComposerDoNotAnswerACardThatJustCame(t *testing.T) {
	approval := func(id string) *harness.Request {
		return &harness.Request{ID: id, Kind: harness.RequestApproval, Title: "Run a command", Text: "git push --force origin main",
			Decisions: []string{"accept", "decline"}}
	}
	t.Run("typing just before", func(t *testing.T) {
		clk := newClock()
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 80, 24, clk)
		typeText(t, m, "push it")
		clk.advance(600 * time.Millisecond)
		c.PushHarness(harness.Event{Request: approval("a1")})
		feed(m)
		clk.advance(100 * time.Millisecond)
		press(t, m, keySpace)
		press(t, m, keyEnter)
		if a := convCalls(c, "Answer"); len(a) != 0 {
			t.Fatalf("a key typed 100ms after the card came answered it: %+v", a)
		}
		if m.comp.Text() != "push it" || m.card == nil || m.card.sent {
			t.Fatalf("the draft is %q, the card %+v", m.comp.Text(), m.card)
		}
		// The arrows work meanwhile; once the guard is over, enter answers
		// with the button they chose.
		press(t, m, keyRight)
		clk.advance(cardGuard - 100*time.Millisecond)
		press(t, m, keyEnter)
		if a := convCalls(c, "Answer"); len(a) != 1 || a[0].Answer.Decision != "decline" {
			t.Fatalf("enter after the guard answered %+v", a)
		}
		if m.comp.Text() != "push it" {
			t.Errorf("the draft became %q", m.comp.Text())
		}
	})
	t.Run("typing long before", func(t *testing.T) {
		clk := newClock()
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 80, 24, clk)
		typeText(t, m, "push it")
		clk.advance(typedWithin + time.Millisecond)
		c.PushHarness(harness.Event{Request: approval("a1")})
		feed(m)
		press(t, m, keyEnter)
		if a := convCalls(c, "Answer"); len(a) != 1 || a[0].Answer.Decision != "accept" {
			t.Fatalf("enter on a card that came a while after the typing answered %+v", a)
		}
	})
	t.Run("a message sent just before", func(t *testing.T) {
		clk := newClock()
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 80, 24, clk)
		clk.advance(5 * time.Second)
		typeText(t, m, "go")
		clk.advance(2 * time.Second)
		press(t, m, keyEnter) // sends: the enter counts as typing
		clk.advance(300 * time.Millisecond)
		c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
			{ID: "x", Text: "Which one?", Options: []harness.Option{{Label: "First"}, {Label: "Second"}}},
		}}})
		feed(m)
		clk.advance(cardGuard - time.Millisecond)
		press(t, m, keyEnter)
		press(t, m, keySpace)
		if a := convCalls(c, "Answer"); len(a) != 0 {
			t.Fatalf("an enter inside the guard answered the question: %+v", a)
		}
		clk.advance(time.Millisecond)
		press(t, m, keySpace)
		if a := convCalls(c, "Answer"); len(a) != 1 || a[0].Answer.Answers["x"][0] != "First" {
			t.Fatalf("space after the guard answered %+v", a)
		}
	})
}

func TestTheClipboardAndThePaletteStartTheGuardOfACardAsTypingDoes(t *testing.T) {
	approval := &harness.Request{ID: "a1", Kind: harness.RequestApproval, Title: "Run a command", Text: "git push --force origin main",
		Decisions: []string{"accept", "decline"}}
	// guarded checks that enter and space do nothing on the card that
	// came 100ms ago, and that enter takes its first button once the
	// guard is over.
	guarded := func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		t.Helper()
		c.PushHarness(harness.Event{Request: approval})
		feed(m)
		clk.advance(100 * time.Millisecond)
		press(t, m, keySpace)
		press(t, m, keyEnter)
		if a := convCalls(c, aitest.ConvAnswer); len(a) != 0 {
			t.Fatalf("a key 100ms after the card came answered it: %+v", a)
		}
		clk.advance(cardGuard - 100*time.Millisecond)
		press(t, m, keyEnter)
		if a := convCalls(c, aitest.ConvAnswer); len(a) != 1 || a[0].Answer.Decision != "accept" {
			t.Fatalf("enter after the guard answered %+v", a)
		}
	}
	t.Run("text from the clipboard", func(t *testing.T) {
		clk := newClock()
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 80, 24, clk)
		m.o.Clipboard = fakeClipboard{types: []string{"UTF8_STRING"}, data: map[string][]byte{"UTF8_STRING": []byte("push it")}}
		clk.advance(5 * time.Second)
		_, cmd := m.Update(keyCtrlV)
		clk.advance(2 * time.Second) // a slow clipboard
		exec(t, m, cmd)
		if m.comp.Text() != "push it" {
			t.Fatalf("the clipboard's text became %q", m.comp.Text())
		}
		clk.advance(300 * time.Millisecond)
		guarded(t, c, m, clk)
	})
	t.Run("a command sent from the palette", func(t *testing.T) {
		clk := newClock()
		st := fakeState(harness.Claude)
		st.Session.Commands = []harness.Command{{Name: "lint-docs", Description: "Lint the docs"}}
		c := aitest.NewConversation(st)
		m := newModel(t, c, 100, 30, clk)
		typeText(t, m, "/lint")
		if m.pal == nil {
			t.Fatal("the palette is not open")
		}
		clk.advance(2 * time.Second) // a pause before enter
		press(t, m, keyEnter)
		if sent := convCalls(c, aitest.ConvSend); len(sent) != 1 || sent[0].Input.Text != "/lint-docs" {
			t.Fatalf("the palette sent %+v", sent)
		}
		clk.advance(300 * time.Millisecond)
		guarded(t, c, m, clk)
	})
}

func TestASecondCtrlCAfterTheConversationEndedBetweenThePressesDoesNotQuit(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	clk := newClock()
	m.now = clk.now
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	feed(m)
	if !m.busy() {
		t.Fatal("the turn does not run")
	}
	press(t, m, keyCtrlC)
	if n := len(convCalls(c, "Interrupt")); n != 1 {
		t.Fatalf("ctrl+c interrupted %d times", n)
	}
	c.End()
	feed(m)
	if !m.ended {
		t.Fatal("the view did not end")
	}
	clk.advance(time.Second)
	if m.Update(keyCtrlC); m.quitting {
		t.Fatal("a ctrl+c right after an interrupt quit the view that ended between them")
	}
	clk.advance(quitGuard)
	if m.Update(keyCtrlC); !m.quitting {
		t.Fatal("a ctrl+c long after the interrupt did not quit the view that ended")
	}
}

func TestCtrlDDoesNotQuitOverAnAnswerOrAQueryBeingTyped(t *testing.T) {
	m, _ := askCard(t, harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "x", Text: "Which branch?", Other: true, Options: []harness.Option{{Label: "main"}}},
	}})
	press(t, m, keyDown)
	typeText(t, m, "feature")
	if !m.comp.Empty() || m.card.other.Text() != "feature" {
		t.Fatalf("the answer %q, the composer %q", m.card.other.Text(), m.comp.Text())
	}
	press(t, m, keyMsg(t, "ctrl+d"))
	if m.quitting || m.card == nil || m.card.other.Text() != "feature" {
		t.Fatalf("ctrl+d over a typed answer: quit %v, the answer %v", m.quitting, m.card != nil)
	}
	// Over the choices with the answer typed, too.
	press(t, m, keyUp)
	press(t, m, keyMsg(t, "ctrl+d"))
	if m.quitting {
		t.Fatal("ctrl+d over the choices of a card with a typed answer quit")
	}

	c := aitest.NewConversation(fakeState(harness.Claude))
	m = newModel(t, c, 80, 24, nil)
	press(t, m, keyCtrlR)
	typeText(t, m, "needle")
	press(t, m, keyMsg(t, "ctrl+d"))
	if m.quitting || m.find == nil || m.find.field.Text() != "needle" {
		t.Fatalf("ctrl+d over a typed query: quit %v, the search %v", m.quitting, m.find != nil)
	}
}

func TestTheDividerOfASwitchSaysWhatItCarriedAndWarnsOfAFailedSummary(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, newClock())
	userSaid(c, "u1", "Hello.")
	feed(m)

	// While the switch waits for the summary, the toast and the status
	// bar say so, until the segment comes.
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeInfo, Code: harness.NoticeSummarizing, Text: "3"}})
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("summarizing", "3")) || !statusBarSays(m, ui.AI("status-summarizing")) {
		t.Fatalf("the summary for the switch is not shown:\n%s", s)
	}
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, Model: "gpt-6-sol", AtItem: 1,
		Carried: &harness.Carried{Turns: 12, Summarized: 3, Dropped: 2, Tokens: 38000, Budget: 64000}}})
	feed(m)
	want := "Codex takes over with gpt-6-sol · carried 12 turns (3 summarized, 2 dropped) · 38.0k of 64.0k tokens"
	if l := m.tr.dividerLabel(1); l != want || m.tr.dividerWarns(1) {
		t.Fatalf("the divider says %q, warning %v", l, m.tr.dividerWarns(1))
	}
	if s := screenText(m); !strings.Contains(s, want) || strings.Contains(s, ui.AI("summarizing", "3")) || statusBarSays(m, ui.AI("status-summarizing")) {
		t.Fatalf("the screen does not show the divider alone:\n%s", s)
	}

	// A summary that failed is a notice that stays, and a divider in the
	// warning colour.
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeInfo, Code: harness.NoticeSummarizing, Text: "4"}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeSummaryFailed, Text: "no summary within 1m30s"}})
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Claude, AtItem: 1,
		Carried: &harness.Carried{Turns: 8, Dropped: 4, Tokens: 30000, Budget: 32000, SummaryFailed: true}}})
	feed(m)
	if l := m.tr.dividerLabel(2); !strings.HasSuffix(l, "· the summary failed") || !m.tr.dividerWarns(2) {
		t.Fatalf("the divider of a failed summary says %q, warning %v", l, m.tr.dividerWarns(2))
	}
	if !slices.ContainsFunc(m.toasts, func(o toast) bool {
		return o.kind == toastError && o.text == ui.AI("summary-failed", "no summary within 1m30s")
	}) || statusBarSays(m, ui.AI("status-summarizing")) {
		t.Fatalf("the failed summary is not a notice that stays:\n%s", screenText(m))
	}
}

func TestAModelSetInTheMiddleOfASegmentIsANoteUnderTheLastItem(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 100, 30, newClock())
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th-1", Model: "gpt-6-sol", Effort: "medium"}})
	userSaid(c, "u1", "Hello.")
	feed(m)
	if s := screenText(m); strings.Contains(s, "from here on") {
		t.Fatalf("the first report of the session is a note:\n%s", s)
	}
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th-1", Model: "gpt-6-sol", Effort: "high"}})
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("model-set", "gpt-6-sol", "high")) {
		t.Fatalf("the effort set is no note:\n%s", s)
	}
	// Another session, a switch's, is no change of model.
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Claude, AtItem: 1}})
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "s-1", Model: "claude-opus-5-5"}})
	feed(m)
	if s := screenText(m); strings.Contains(s, ui.AI("model-set", "claude-opus-5-5", "")) {
		t.Fatalf("the switch's session is a note:\n%s", s)
	}
}

func TestAModelSetWithItsEffortIsOneNoteThatNamesTheNewEffort(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, newClock())
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "s-1", Model: "claude-opus-5-5", Effort: "medium"}})
	userSaid(c, "u1", "Hello.")
	feed(m)
	// One /model with an effort: claude reports the model, then the effort.
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "s-1", Model: "claude-sonnet-5-5", Effort: "medium"}})
	feed(m)
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "s-1", Model: "claude-sonnet-5-5", Effort: "high"}})
	feed(m)
	s := screenText(m)
	if !strings.Contains(s, ui.AI("model-set", "claude-sonnet-5-5", "high")) || strings.Contains(s, ui.AI("model-set", "claude-sonnet-5-5", "medium")) {
		t.Fatalf("the model and its effort are not one note naming the new effort:\n%s", s)
	}
	if n := strings.Count(s, "from here on"); n != 1 {
		t.Fatalf("%d notes for one /model:\n%s", n, s)
	}
	// After the next item, a change is a note of its own.
	userSaid(c, "u2", "Go on.")
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "s-1", Model: "claude-sonnet-5-5", Effort: "low"}})
	feed(m)
	if n := strings.Count(screenText(m), "from here on"); n != 2 {
		t.Fatalf("%d notes after a second change below another item:\n%s", n, screenText(m))
	}
}
