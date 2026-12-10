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
	texts := []string{"/compact", "/harnesses", "/review the /harness command", " /harness codex", "/model gpt-6-sol"}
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
	m := newModel(t, h, 80, 24, nil)
	runTurn(t, c, m)
	command(t, m, "/harness codex")
	_, sw := m.Update(keyEnter) // wait for the turn
	if !m.switching {
		t.Fatalf("the switch is not on its way")
	}
	switched := make(chan tea.Msg, 1)
	go func() { switched <- sw() }()

	c.PushHarness(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval, Text: "rm -rf build", Decisions: []string{"accept", "decline"}}})
	feed(m)
	_, cmd := m.Update(keyEnter)
	within(t, m, cmd)
	if a := convCalls(c, "Answer"); len(a) != 1 || a[0].Answer.Decision != "accept" {
		t.Fatalf("the answer did not reach the conversation while the switch waits: %+v", a)
	}
	_, cmd = m.Update(keyEsc)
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
	tr := newTranscript(newStyles(ui.Theme{}, 0), time.Now)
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
	// escs go past it.
	typeText(t, m, "held")
	_, send := m.Update(keyEnter)
	sent := make(chan tea.Msg, 1)
	go func() { sent <- send() }()
	_, cmd := m.Update(keyEsc)
	within(t, m, cmd)
	clk.advance(time.Second)
	_, cmd = m.Update(keyEsc)
	within(t, m, cmd)
	if calls := convCalls(c, "Interrupt"); len(calls) != 2 || !calls[1].CancelQueued {
		t.Fatalf("the escs made %+v", calls)
	}
	if !toastSays(m, ui.AI("queue-dropped")) {
		t.Fatalf("the second esc does not say that the queue was dropped: %+v", m.toasts)
	}

	// A message sent after the second esc is not dropped by it.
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
		t.Fatalf("after the switch the conversation got %q, want only the message sent after the second esc", texts)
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
