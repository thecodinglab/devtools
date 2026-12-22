package tui

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ui"
)

// later presses k and returns its commands unrun: the call it made is on
// its way until the test runs it, and what is on the screen meanwhile is
// the view's alone. Calls are ordered, so the tests run them in the order
// they were made.
func later(t *testing.T, m *Model, k tea.KeyPressMsg) func() {
	t.Helper()
	_, cmd := m.Update(k)
	return func() { t.Helper(); exec(t, m, cmd) }
}

// sendLater types text and sends it, its call on its way.
func sendLater(t *testing.T, m *Model, text string) func() {
	t.Helper()
	typeText(t, m, text)
	return later(t, m, keyEnter)
}

// transcriptText is what the screen shows of the transcript.
func transcriptText(t *testing.T, m *Model) string {
	t.Helper()
	s := strings.Split(screenText(m), "\n")
	r, ok := m.p.Rect(keyTranscript)
	if !ok {
		t.Fatal("the transcript is not drawn")
	}
	return strings.Join(s[r.Y:r.Y+r.H], "\n")
}

// shows fails unless the transcript shows text n times.
func shows(t *testing.T, m *Model, when, text string, n int) {
	t.Helper()
	if s := transcriptText(t, m); strings.Count(s, text) != n {
		t.Fatalf("%s the transcript shows %q %d times, want %d:\n%s", when, text, strings.Count(s, text), n, s)
	}
}

// bar is the status bar.
func bar(m *Model) string {
	rows := strings.Split(strings.TrimRight(screenText(m), "\n"), "\n")
	return rows[len(rows)-1]
}

func started(c *aitest.Conversation, id string, ref harness.TurnRef) {
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
}

func endedTurn(c *aitest.Conversation, id string, ref harness.TurnRef, status harness.TurnStatus) {
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: status}})
}

func status(c *aitest.Conversation, s conv.Status) {
	c.Push(conv.Event{Kind: conv.KindStatus, Status: s})
}

func TestAMessageSentShowsInTheTranscriptBeforeTheHostHasIt(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	run := sendStarted(t, m, "Hello there.")
	shows(t, m, "before the send", "Hello there.", 1)
	if !m.comp.Empty() || !strings.Contains(bar(m), "working") {
		t.Fatalf("the composer holds %q, the bar says %q", m.comp.Text(), bar(m))
	}
	before := transcriptText(t, m)

	// The host's item takes its place, in the same rows, whether it comes
	// before the send has returned or after.
	status(c, conv.Working)
	started(c, "t1", "ref-1")
	item(c, harness.Item{ID: "x1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Hello there."})
	feed(m)
	shows(t, m, "with the item", "Hello there.", 1)
	row := func(s string) int {
		return slices.IndexFunc(strings.Split(s, "\n"), func(l string) bool { return strings.Contains(l, "Hello") })
	}
	if a, b := row(before), row(transcriptText(t, m)); a != b {
		t.Fatalf("the message moved from row %d to %d", a, b)
	}
	run()
	shows(t, m, "after the send", "Hello there.", 1)
	if n := len(m.echoes); n != 0 {
		t.Fatalf("%d echoes stayed", n)
	}
}

func TestTheEchoIsToldByTheRefWhenTheTextIsAnother(t *testing.T) {
	for _, early := range []bool{true, false} {
		c := aitest.NewConversation(fakeState(harness.Codex))
		m := newModel(t, c, 80, 24, nil)
		run := sendStarted(t, m, "as typed")
		if !early {
			run()
		}
		started(c, "t1", "ref-1")
		item(c, harness.Item{ID: "x1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "as rewritten"})
		feed(m)
		if early {
			run()
		}
		shows(t, m, "in the end", "as typed", 0)
		shows(t, m, "in the end", "as rewritten", 1)
	}
}

func TestTwoMessagesOfOneTextAreTwoEchoes(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	first := sendStarted(t, m, "again")
	second := sendLater(t, m, "again")
	shows(t, m, "at first", "again", 1)
	if q := m.queueShown(); len(q) != 1 || q[0].Text != "again" {
		t.Fatalf("the second is not listed as queued: %+v", q)
	}
	status(c, conv.Working)
	started(c, "t1", "ref-1")
	item(c, harness.Item{ID: "ref-1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "again"})
	feed(m)
	first()
	if len(m.echoes) != 1 || len(m.queueShown()) != 1 {
		t.Fatalf("the item of the first took %d echoes along", 2-len(m.echoes))
	}
	second()
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "ref-2", Text: "again"}}})
	feed(m)
	if q := m.queueShown(); len(q) != 1 || q[0].Ref != "ref-2" || len(m.echoes) != 0 {
		t.Fatalf("the queue shows %+v, %d echoes", q, len(m.echoes))
	}
}

func TestAMessageSentDuringATurnIsListedAsQueuedAtOnce(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	runTurn(t, c, m)
	run := sendLater(t, m, "and then this")
	if s := screenText(m); !strings.Contains(s, "and then this") || !strings.Contains(bar(m), "1 queued") {
		t.Fatalf("the message is not listed as queued:\n%s", s)
	}
	shows(t, m, "while queued", "and then this", 0)
	run()
	if n := len(m.queueShown()); n != 1 {
		t.Fatalf("after the send the list holds %d", n)
	}
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "ref-1", Text: "and then this"}}})
	feed(m)
	if n := len(m.queueShown()); n != 1 {
		t.Fatalf("with the host's queue the list holds %d", n)
	}
}

func TestASendThatFailsTakesItsMessageOutOfTheTranscript(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	c.FailNext(aitest.ConvSend, errFake)
	run := sendLater(t, m, "Hello there.")
	shows(t, m, "before the send", "Hello there.", 1)
	run()
	shows(t, m, "after the failure", "Hello there.", 0)
	if m.comp.Text() != "Hello there." || !toastSays(m, "Not sent") || strings.Contains(bar(m), "working") {
		t.Fatalf("the composer holds %q, the bar says %q, notices %+v", m.comp.Text(), bar(m), m.toasts)
	}
}

func TestAnEchoWhoseMessageNeverComesGoes(t *testing.T) {
	for name, end := range map[string]func(c *aitest.Conversation){
		"the end of its turn": func(c *aitest.Conversation) {
			started(c, "t1", "ref-1")
			endedTurn(c, "t1", "ref-1", harness.TurnFailed)
		},
		"a notice that it was refused": func(c *aitest.Conversation) {
			c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: "held_failed", Ref: "ref-1"}})
		},
		"a notice that it was dropped": func(c *aitest.Conversation) {
			c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeDropped, Ref: "ref-1"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := aitest.NewConversation(fakeState(harness.Claude))
			m := newModel(t, c, 80, 24, nil)
			sendLater(t, m, "Hello there.")()
			shows(t, m, "after the send", "Hello there.", 1)
			end(c)
			feed(m)
			shows(t, m, "at the end", "Hello there.", 0)
		})
	}
	// So does the conversation idle for a while; an idle that was on its
	// way as the message was sent is not its end.
	c := aitest.NewConversation(fakeState(harness.Claude))
	clk := newClock()
	m := newModel(t, c, 80, 24, clk)
	status(c, conv.Idle)
	sendLater(t, m, "Hello there.")()
	feed(m)
	shows(t, m, "after an earlier idle", "Hello there.", 1)
	if !m.guessesLeave() {
		t.Fatal("no tick ends the echo")
	}
	clk.advance(echoIdle)
	m.Update(tickMsg{})
	shows(t, m, "after a long idle", "Hello there.", 0)
}

func TestAResyncTakesTheEchoOfAMessageTheSnapshotHolds(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u0", "Hello there.")
	feed(m)
	run := sendStarted(t, m, "Hello there.")
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	shows(t, m, "after a resync without it", "Hello there.", 2)
	userSaid(c, "ref-1", "Hello there.")
	drain(m.sub, nil)
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	run()
	shows(t, m, "after a resync with it", "Hello there.", 2)
	if len(m.echoes) != 0 {
		t.Fatal("the echo stayed")
	}
}

func TestAnEchoIsNoMessageToRewindOrForkAtButUpRecallsIt(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "First.")
	feed(m)
	sendLater(t, m, "Second.")
	press(t, m, keyUp)
	if m.comp.Text() != "Second." {
		t.Fatalf("up recalled %q", m.comp.Text())
	}
	m.comp.Reset()
	press(t, m, keyLineUp)
	press(t, m, keyR)
	press(t, m, keyR)
	if m.rewinding.item != "" || !toastSays(m, ui.AI("cut-no-message")) {
		t.Fatalf("r on a message on its way rewinds to before %q: %+v", m.rewinding.item, m.toasts)
	}
}

func TestAnAnsweredCardGoesAtOnceAndComesBackAsItWasWhenTheAnswerFails(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 30, nil)
	for _, id := range []string{"a1", "a2"} {
		c.PushHarness(harness.Event{Request: &harness.Request{ID: id, Kind: harness.RequestApproval, Title: "Run " + id, Decisions: []string{"allow", "deny"}}})
	}
	status(c, conv.Blocked)
	feed(m)
	c.FailNext(aitest.ConvAnswer, errFake)
	press(t, m, keyRight)
	run := later(t, m, keyEnter)
	if m.card == nil || m.card.req.ID != "a2" || m.card.waiting != 0 {
		t.Fatalf("after the answer the card is %+v, want a2's", m.card)
	}
	press(t, m, keyRight)
	run()
	if m.card == nil || m.card.req.ID != "a1" || m.card.sel != 1 || m.card.waiting != 1 || !toastSays(m, "socket closed") {
		t.Fatalf("after the failure the card is %+v, want a1's on deny; notices %+v", m.card, m.toasts)
	}
	press(t, m, keyEnter)
	if m.card == nil || m.card.req.ID != "a2" || m.card.sel != 1 {
		t.Fatalf("the card put aside lost its choice: %+v", m.card)
	}
	later(t, m, keyEnter)
	if m.card != nil || !strings.Contains(bar(m), "working") {
		t.Fatalf("every request answered, the card is %+v, the bar says %q", m.card, bar(m))
	}
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "a1"}})
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "a2"}})
	feed(m)
	if m.card != nil || len(m.answered)+len(m.aside) != 0 {
		t.Fatalf("resolved, the card is %+v, answered %v, aside %v", m.card, m.answered, m.aside)
	}
}

func TestAQueuedMessageLeavesTheListAtOnceAndComesBackWhenItsCallFails(t *testing.T) {
	texts := func(m *Model) string {
		var out []string
		for _, q := range m.queueShown() {
			out = append(out, q.Text)
		}
		return strings.Join(out, ",")
	}
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	queued(t, c, m, "one", "two")
	c.FailNext(aitest.ConvUnqueue, errFake)
	run := later(t, m, keyAltX)
	if got := texts(m); got != "one" {
		t.Fatalf("after alt+x the list holds %q", got)
	}
	run()
	if got := texts(m); got != "one,two" {
		t.Fatalf("after the failure the list holds %q", got)
	}

	// A second ctrl+c drops them all, a message on its way with them.
	send := sendLater(t, m, "three")
	first := later(t, m, keyCtrlC)
	run = later(t, m, keyCtrlC)
	if got := texts(m); got != "" {
		t.Fatalf("after ctrl+c ctrl+c the list holds %q", got)
	}
	send()
	first()
	c.FailNext(aitest.ConvInterrupt, errFake)
	run()
	if got := texts(m); got != "one,two,three" {
		t.Fatalf("after the failure the list holds %q", got)
	}
	press(t, m, keyCtrlC)
	press(t, m, keyCtrlC)
	if got := texts(m); got != "" {
		t.Fatalf("after the drop the list holds %q", got)
	}
}

// sendStarted types text and sends it: the call is made, its end still on
// its way.
func sendStarted(t *testing.T, m *Model, text string) func() {
	t.Helper()
	typeText(t, m, text)
	return startedKey(t, m, keyEnter)
}

// startedKey makes the call of the command k gives, and returns what takes its
// end into the view.
func startedKey(t *testing.T, m *Model, k tea.KeyPressMsg) func() {
	t.Helper()
	_, cmd := m.Update(k)
	var msgs []tea.Msg
	var run func(cmd tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			for _, c := range msg {
				run(c)
			}
		case doneMsg:
			msgs = append(msgs, msg)
		}
	}
	run(cmd)
	return func() {
		t.Helper()
		for _, msg := range msgs {
			_, next := m.Update(msg)
			exec(t, m, next)
		}
	}
}

func TestAltEOnAMessageOnItsWayTakesItBackUnderTheRefOfItsSend(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	typeText(t, m, "a typo")
	send := startedKey(t, m, keyEnter)
	take := later(t, m, keyAltE)
	if n := len(m.queueShown()); n != 0 {
		t.Fatalf("the list holds %d", n)
	}
	send()
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "ref-1", Text: "a typo"}}})
	feed(m)
	if n := len(m.queueShown()); n != 0 {
		t.Fatalf("the host's queue lists the message being taken back")
	}
	take()
	if calls := convCalls(c, aitest.ConvUnqueue); len(calls) != 1 || calls[0].Ref != "ref-1" || m.comp.Text() != "a typo" {
		t.Fatalf("took back %+v, the composer holds %q", calls, m.comp.Text())
	}
	if n := len(m.queueShown()); n != 0 || len(m.unqueuing) != 0 {
		t.Fatalf("after it the list holds %d, kept out %v", n, m.unqueuing)
	}
}

func TestAMessageTakenBackBeforeItsSendStartedIsNeverSent(t *testing.T) {
	for _, edit := range []bool{true, false} {
		c := aitest.NewConversation(fakeState(harness.Claude))
		m := newModel(t, c, 100, 30, nil)
		runTurn(t, c, m)
		send := sendLater(t, m, "a typo")
		k, want := keyAltX, ""
		if edit {
			k, want = keyAltE, "a typo"
		}
		press(t, m, k)
		if m.comp.Text() != want || len(m.echoes) != 0 || len(m.queueShown()) != 0 || len(m.unsent) != 0 {
			t.Fatalf("edit %v: the composer holds %q, %d echoes, %d unsent", edit, m.comp.Text(), len(m.echoes), len(m.unsent))
		}
		send()
		if n := len(convCalls(c, aitest.ConvSend)); n != 0 {
			t.Fatalf("edit %v: %d sends were made", edit, n)
		}
		if m.comp.Text() != want || m.pending != 0 {
			t.Fatalf("edit %v: after the send the composer holds %q, %d pending", edit, m.comp.Text(), m.pending)
		}
	}
}

func TestTheSameTextOfAnotherViewIsNotTakenForTheOneSentHere(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	typeText(t, m, "go on")
	send := startedKey(t, m, keyEnter) // ref-1
	take := later(t, m, keyAltX)
	// The other view's comes first, and is hidden for this one's until the
	// send says which was which.
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "other", Text: "go on"}}})
	feed(m)
	send()
	if q := m.queueShown(); len(q) != 1 || q[0].Ref != "other" {
		t.Fatalf("the list holds %+v, want the other view's", q)
	}
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "other", Text: "go on"}, {Ref: "ref-1", Text: "go on"}}})
	feed(m)
	take()
	if q := m.queueShown(); len(q) != 1 || q[0].Ref != "other" {
		t.Fatalf("in the end the list holds %+v, want the other view's", q)
	}
	if calls := convCalls(c, aitest.ConvUnqueue); len(calls) != 1 || calls[0].Ref != "ref-1" {
		t.Fatalf("took back %+v", calls)
	}

	// An item: the echo comes back once the ref shows it was another's.
	m = newModel(t, aitest.NewConversation(fakeState(harness.Claude)), 80, 24, nil)
	c = m.conv.(*aitest.Conversation)
	typeText(t, m, "Hello there.")
	send = startedKey(t, m, keyEnter)
	userSaid(c, "other", "Hello there.")
	feed(m)
	shows(t, m, "before the send returned", "Hello there.", 1)
	send()
	shows(t, m, "after it", "Hello there.", 2)
	userSaid(c, "ref-1", "Hello there.")
	feed(m)
	shows(t, m, "in the end", "Hello there.", 2)
	if len(m.echoes) != 0 {
		t.Fatal("the echo stayed")
	}
}

func TestADropToldBeforeTheSendReturnedLeavesNoEcho(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	typeText(t, m, "never mind")
	send := startedKey(t, m, keyEnter)
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeDropped, Ref: "ref-1"}})
	feed(m)
	send()
	if len(m.echoes) != 0 || len(m.queueShown()) != 0 {
		t.Fatalf("the list holds %+v", m.queueShown())
	}
}

func TestAResyncTakesAnEchoThatLeftTheQueueMeanwhile(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	sendLater(t, m, "never mind")()
	if len(m.queueShown()) != 1 {
		t.Fatal("not listed")
	}
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	if q := m.queueShown(); len(q) != 0 {
		t.Fatalf("the list holds %+v", q)
	}
}

func TestCtrlCSaysInterruptingUntilTheTurnHasEnded(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	word := ui.AI("status-interrupting")
	runTurn(t, c, m)
	run := later(t, m, keyCtrlC)
	if !strings.Contains(bar(m), word) {
		t.Fatalf("the bar says %q", bar(m))
	}
	run()
	if !strings.Contains(bar(m), word) {
		t.Fatalf("while the turn runs on the bar says %q", bar(m))
	}
	endedTurn(c, "t1", "", harness.TurnInterrupted)
	feed(m)
	if strings.Contains(bar(m), word) {
		t.Fatalf("after the turn the bar says %q", bar(m))
	}
}

func TestATitleAndAModelShowAtOnceAndGoWhenTheirCallFails(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	clk := newClock()
	m := newModel(t, c, 100, 30, clk)
	c.Push(conv.Event{Kind: conv.KindTitle, Title: "Old"})
	feed(m)
	c.FailNext(aitest.ConvSetTitle, errFake)
	run := sendLater(t, m, "/title New")
	if got := m.View().WindowTitle; got != "New" {
		t.Fatalf("the title is %q", got)
	}
	run()
	if got := m.View().WindowTitle; got != "Old" {
		t.Fatalf("after the failure the title is %q", got)
	}

	run = sendLater(t, m, "/model sonnet low")
	if b := bar(m); !strings.Contains(b, "sonnet") || !strings.Contains(b, "low") {
		t.Fatalf("the bar says %q", b)
	}
	// The harness reports the model it resolved, then the effort.
	info := harness.SessionInfo{Harness: harness.Claude, Model: "claude-sonnet-5-5", Effort: "high"}
	c.PushHarness(harness.Event{Session: &info})
	feed(m)
	if b := bar(m); !strings.Contains(b, "claude-sonnet-5-5") || !strings.Contains(b, "low") {
		t.Fatalf("with the model reported the bar says %q", b)
	}
	run()
	// A call that changed nothing leaves the state's value after a while.
	clk.advance(guessLife)
	m.Update(tickMsg{})
	if b := bar(m); !strings.Contains(b, "high") || m.guessesLeave() {
		t.Fatalf("the guess of the effort stayed: %q", b)
	}
}

func TestARewindShowsAtOnceAndIsTakenBackWhenItFails(t *testing.T) {
	for _, fails := range []bool{true, false} {
		c, m, _ := twoTurns(t)
		if fails {
			c.FailNext(aitest.ConvRewind, errFake)
		}
		press(t, m, keyLineUp)
		press(t, m, keyR)
		run := later(t, m, keyR)
		shows(t, m, "from the second r on", "Second answer.", 0)
		shows(t, m, "from the second r on", "First answer.", 1)
		if m.comp.Text() != "Second question." || m.lines.on {
			t.Fatalf("the composer holds %q, the line cursor on %v", m.comp.Text(), m.lines.on)
		}
		run()
		if fails {
			shows(t, m, "after the failure", "Second answer.", 1)
			if !m.comp.Empty() {
				t.Fatalf("after the failure the composer holds %q", m.comp.Text())
			}
			continue
		}
		shows(t, m, "before the host's cut", "Second answer.", 0)
		c.Push(conv.Event{Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: "u2"}})
		feed(m)
		shows(t, m, "after the host's cut", "Second answer.", 0)
		if m.rewinding.item != "" || m.tr.cutAt != "" {
			t.Fatal("the cut stayed")
		}
	}
}

func TestAnEchoKeepsTheImagesItsItemTakesOver(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	images := []harness.Image{{Path: "/tmp/none.png"}}
	m.sendText("look", images, harness.Queue)()
	if m.imgs.refs["/tmp/none.png"] != 1 {
		t.Fatalf("the echo holds %d", m.imgs.refs["/tmp/none.png"])
	}
	m.imgs.meta["/tmp/none.png"] = &imageMeta{}
	item(c, harness.Item{ID: "u1", Type: harness.ItemUser, State: harness.ItemDone, Text: "look", Images: 1, ImagePaths: []string{"/tmp/none.png"}})
	feed(m)
	if m.imgs.refs["/tmp/none.png"] != 1 || m.imgs.meta["/tmp/none.png"] == nil {
		t.Fatalf("the image was let go between the echo and its item: %d", m.imgs.refs["/tmp/none.png"])
	}
}

func TestAMessageTheCrashCutBeforeItCameGoesBackIntoTheComposer(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	sendLater(t, m, "Hello there.")()
	started(c, "t1", "ref-1")
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: "ref-1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Exited: true}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeResumed}})
	feed(m)
	shows(t, m, "after the crash", "Hello there.", 0)
	if m.comp.Text() != "Hello there." {
		t.Fatalf("the composer holds %q", m.comp.Text())
	}
}

func TestAMessageWhoseSendReturnsAfterTheCrashGoesBackOnce(t *testing.T) {
	for _, resumedFirst := range []bool{true, false} {
		c := aitest.NewConversation(fakeState(harness.Codex))
		m := newModel(t, c, 80, 24, nil)
		typeText(t, m, "Hello there.")
		send := startedKey(t, m, keyEnter)
		started(c, "t1", "ref-1")
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: "ref-1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Exited: true}})
		resumed := harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeResumed}}
		if resumedFirst {
			c.PushHarness(resumed)
		}
		feed(m)
		send()
		if !resumedFirst {
			c.PushHarness(resumed)
			feed(m)
		}
		shows(t, m, "after the crash", "Hello there.", 0)
		if m.comp.Text() != "Hello there." {
			t.Fatalf("resumed first %v: the composer holds %q", resumedFirst, m.comp.Text())
		}
	}
}

func TestARequestOfTheNextHarnessUnderAnIDAnsweredBeforeHasItsCard(t *testing.T) {
	ask := harness.Event{Request: &harness.Request{ID: "0", Kind: harness.RequestApproval, Title: "Run it", Decisions: []string{"allow", "deny"}}}
	for name, between := range map[string]conv.Event{
		"resolved":      {Kind: conv.KindHarness, Harness: &harness.Event{Resolved: &harness.Resolved{ID: "0"}}},
		"a new segment": {Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, Restarted: true}},
	} {
		c := aitest.NewConversation(fakeState(harness.Codex))
		m := newModel(t, c, 80, 30, nil)
		c.PushHarness(ask)
		feed(m)
		press(t, m, keyEnter)
		if m.card != nil || len(m.answered) != 1 {
			t.Fatalf("%s: answered, the card is %+v", name, m.card)
		}
		// All in one batch.
		c.Push(between)
		c.PushHarness(ask)
		feed(m)
		if m.card == nil || m.card.req.ID != "0" {
			t.Fatalf("%s: the new request has no card", name)
		}
	}
}

func TestTheEndOfAnotherTurnDoesNotEndInterrupting(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	press(t, m, keyCtrlC)
	endedTurn(c, "steered", "steered", harness.TurnInterrupted)
	feed(m)
	if !m.interrupting {
		t.Fatal("the end of a message steered in ended interrupting")
	}
	// The turn queued next begins in the batch that ends the interrupted.
	endedTurn(c, "t1", "", harness.TurnInterrupted)
	started(c, "t2", "q1")
	feed(m)
	if m.interrupting {
		t.Fatal("the next turn is interrupting")
	}
}

func TestARewindAtASteeredMessageCutsItsWholeTurn(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	for _, it := range []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, Text: "First question."},
		{ID: "a1", Turn: "t1", Type: harness.ItemAgent, Text: "First answer."},
		{ID: "u2", Turn: "t2", Type: harness.ItemUser, Text: "Second question."},
		{ID: "a2", Turn: "t2", Type: harness.ItemAgent, Text: "Second answer."},
		{ID: "s1", Turn: "t2", Type: harness.ItemUser, Text: "Steered in."},
		{ID: "a3", Turn: "t2", Type: harness.ItemAgent, Text: "Last answer."},
	} {
		it.State = harness.ItemDone
		item(c, it)
	}
	feed(m)
	it, _ := m.st.Find("s1")
	m.startCut(it)
	for _, gone := range []string{"Second question.", "Second answer.", "Last answer."} {
		shows(t, m, "after the rewind", gone, 0)
	}
	shows(t, m, "after the rewind", "First answer.", 1)
	if m.comp.Text() != "Steered in." {
		t.Fatalf("the composer holds %q", m.comp.Text())
	}
	// The host names the turn's first message, not the one chosen.
	c.Push(conv.Event{Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: "u2"}})
	feed(m)
	if m.rewinding.item != "" || m.tr.cutAt != "" || len(m.tr.cutTurns) != 0 {
		t.Fatalf("the cut stayed: %+v", m.rewinding)
	}
}

func TestAltXTakesTheMessageTheLastRowShows(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	typeText(t, m, "mine")
	startedKey(t, m, keyEnter)
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "ref-1", Text: "mine"}, {Ref: "other", Text: "theirs"}}})
	feed(m)
	press(t, m, keyAltX)
	if calls := convCalls(c, aitest.ConvUnqueue); len(calls) != 1 || calls[0].Ref != "other" {
		t.Fatalf("took back %+v", calls)
	}
}

func TestAResyncForgetsTheCardsOfAnotherSession(t *testing.T) {
	ask := func(title string) harness.Event {
		return harness.Event{Request: &harness.Request{ID: "0", Kind: harness.RequestApproval, Title: title, Decisions: []string{"allow", "deny"}}}
	}
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 30, nil)
	c.PushHarness(ask("Run it"))
	feed(m)
	press(t, m, keyEnter)
	c.PushHarness(ask("Remove it"))
	drain(m.sub, nil)
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	if m.card == nil || m.card.req.Title != "Remove it" {
		t.Fatalf("the new request has no card: %+v", m.card)
	}
}

func TestAMessageAResyncDidNotQueueIsKeptForACrash(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	m.switching = true
	send := sendLater(t, m, "Hello there.")
	m.switching = false
	send()
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	started(c, "t1", "ref-1")
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: "ref-1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Exited: true}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeResumed}})
	feed(m)
	if m.comp.Text() != "Hello there." {
		t.Fatalf("the composer holds %q", m.comp.Text())
	}
}

func TestAnInterruptOfATurnAboutToStartSaysSoUntilItHasEnded(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	clk := newClock()
	m := newModel(t, c, 80, 24, clk)
	send := sendLater(t, m, "Hello there.")
	stop := later(t, m, keyCtrlC)
	send()
	stop()
	if !m.interrupting {
		t.Fatal("the ends of the calls ended it before the turn began")
	}
	status(c, conv.Working)
	started(c, "t1", "ref-1")
	feed(m)
	if !strings.Contains(bar(m), ui.AI("status-interrupting")) {
		t.Fatalf("the bar says %q", bar(m))
	}
	endedTurn(c, "t1", "ref-1", harness.TurnInterrupted)
	status(c, conv.Idle)
	feed(m)
	if m.interrupting {
		t.Fatal("still interrupting")
	}

	// A turn that never comes.
	send = sendLater(t, m, "Hello again.")
	stop = later(t, m, keyCtrlC)
	send()
	stop()
	clk.advance(echoIdle)
	m.Update(tickMsg{})
	if m.interrupting || len(m.echoes) != 0 {
		t.Fatalf("still interrupting %v, %d echoes", m.interrupting, len(m.echoes))
	}
}

func TestTheTextOfAnotherViewDoesNotHideAMessageNotSentYet(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	send := sendLater(t, m, "go on")
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "other", Text: "go on"}}})
	feed(m)
	if n := len(m.queueShown()); n != 2 {
		t.Fatalf("the list holds %d, want both", n)
	}
	press(t, m, keyAltX)
	send()
	if n := len(convCalls(c, aitest.ConvSend)) + len(convCalls(c, aitest.ConvUnqueue)); n != 0 {
		t.Fatalf("%d calls were made for a message never sent", n)
	}
}

func TestACardOfAnEarlierSessionLendsNothingToTheNextOfItsID(t *testing.T) {
	ask := func(id string, d ...string) harness.Event {
		return harness.Event{Request: &harness.Request{ID: id, Kind: harness.RequestApproval, Title: "Run " + id, Decisions: d}}
	}
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 30, nil)
	c.PushHarness(ask("1", "allow", "deny", "never"))
	feed(m)
	press(t, m, keyRight)
	press(t, m, keyRight)
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "1"}})
	c.PushHarness(ask("0", "allow"))
	c.PushHarness(ask("1", "allow"))
	drain(m.sub, nil)
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	if m.card == nil || m.card.req.ID != "0" || len(m.aside) != 0 {
		t.Fatalf("the card is %+v, %d aside", m.card, len(m.aside))
	}
	press(t, m, keyEnter)
	screenText(m)
	if m.card == nil || m.card.req.ID != "1" || m.card.sel != 0 {
		t.Fatalf("the card is %+v", m.card)
	}
}

func TestAMessageSentAfterAnInterruptOfNothingIsNotInterrupting(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, newClock())
	c.FailNext(aitest.ConvSend, errFake)
	send := sendLater(t, m, "Hello there.")
	stop := later(t, m, keyCtrlC)
	send()
	stop()
	press(t, m, keyEnter)
	status(c, conv.Working)
	started(c, "t1", "ref-2")
	feed(m)
	if m.interrupting {
		t.Fatal("the next turn is interrupting")
	}
}

func TestDeletingAResultLeavesTheCopyOfAnotherMachine(t *testing.T) {
	r := index.Result{Ref: index.Ref{Source: index.SourceDevtools, ID: "a"}, Title: "a"}
	far := r
	far.Remote, far.Machine = true, "other"
	p := newConvPicker(context.Background(), nil, nil, nil, index.ScopeAll, "", nil)
	p.remove = func(context.Context, index.Result) error { return nil }
	p.results(pickResultsMsg{p: p, gen: p.gen, res: index.Results{Items: []index.Result{r, far}}})
	p.askRemove()
	p.askRemove()
	if len(p.res.Items) != 1 || !p.res.Items[0].Remote {
		t.Fatalf("the list is %+v", p.res.Items)
	}
}

func TestResultsThatComeBackTakeTheirPlaces(t *testing.T) {
	res := func(id string) index.Result {
		return index.Result{Ref: index.Ref{Source: index.SourceDevtools, ID: id}, Title: id}
	}
	p := newConvPicker(context.Background(), nil, nil, nil, index.ScopeAll, "", nil)
	p.archive = func(context.Context, index.Result, bool) error { return errFake }
	p.results(pickResultsMsg{p: p, gen: p.gen, res: index.Results{Items: []index.Result{res("a"), res("b"), res("c")}}})
	a, b := p.toggleArchived(), p.toggleArchived()
	p.archivedDone(a().(pickArchivedMsg))
	p.archivedDone(b().(pickArchivedMsg))
	var got string
	for _, r := range p.res.Items {
		got += r.Ref.ID
	}
	if r, _ := p.chosen(); got != "abc" || r.Ref.ID != "c" {
		t.Fatalf("the list is %q, on %q", got, r.Ref.ID)
	}
}

func TestCutFromLeavesTheTurnAMessageWasSteeredInto(t *testing.T) {
	it := func(id, turn string) harness.Item {
		typ := harness.ItemAgent
		if id[0] == 'u' {
			typ = harness.ItemUser
		}
		return harness.Item{ID: id, Turn: turn, Type: typ}
	}
	// u2 was steered into t1, and ran as t2 after the turn b of its own.
	items := []harness.Item{it("u1", "t1"), it("u2", "t2"), it("a1", "t1"), it("b1", "b"), it("a2", "t2"), it("u3", "t3"), it("u4", "t4"), it("a3", "t3")}
	for _, c := range []struct{ at, turns, from string }{{"u2", "t2 t3 t4", "a2"}, {"u1", "b t1 t2 t3 t4", "a1"}, {"u3", "t3 t4", "a3"}, {"u4", "t4", ""}} {
		i := slices.IndexFunc(items, func(o harness.Item) bool { return o.ID == c.at })
		cut, from := cutFrom(items, items[i], "t4")
		if turns := strings.Join(slices.Sorted(maps.Keys(cut)), " "); turns != c.turns || from != c.from {
			t.Errorf("a rewind at %s cuts %s from %q, want %s from %q", c.at, turns, from, c.turns, c.from)
		}
	}
}

func TestARewindThatFailsGivesTheTranscriptTheKeysBack(t *testing.T) {
	c, m, _ := twoTurns(t)
	c.FailNext(aitest.ConvRewind, errFake)
	press(t, m, keyLineUp)
	was := m.lines
	press(t, m, keyR)
	run := later(t, m, keyR)
	run()
	if m.lines != was || m.p.SelectedText() == "" {
		t.Fatalf("the line cursor is %+v, was %+v; selected %q", m.lines, was, m.p.SelectedText())
	}
	// Not once the user went on in the composer.
	c.FailNext(aitest.ConvRewind, errFake)
	press(t, m, keyR)
	run = later(t, m, keyR)
	typeText(t, m, " more")
	text := m.comp.Text()
	run()
	if m.lines.on || m.comp.Text() != text {
		t.Fatalf("the failure took the keys from the composer, which holds %q", m.comp.Text())
	}
	// Nor once they moved in the transcript.
	c.FailNext(aitest.ConvRewind, errFake)
	press(t, m, keyLineUp)
	press(t, m, keyR)
	run = later(t, m, keyR)
	m.Update(tea.MouseWheelMsg{X: 4, Y: 2, Button: tea.MouseWheelUp})
	run()
	if m.lines.on {
		t.Fatal("the failure took the scroll back")
	}
	// Nor from a draft it held before.
	c.FailNext(aitest.ConvRewind, errFake)
	press(t, m, keyLineUp)
	press(t, m, keyR)
	run = later(t, m, keyR)
	typeText(t, m, " and more")
	run()
	if m.lines.on {
		t.Fatal("the failure took the keys from a draft typed on")
	}
}

func TestTheLineCursorOnAnEchoStaysOnItsItem(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "First.")
	feed(m)
	sendStarted(t, m, "Second.")
	press(t, m, keyLineUp)
	if !strings.HasPrefix(m.lines.key, keyEcho) {
		t.Fatalf("the line cursor is on %q", m.lines.key)
	}
	line := m.lines.line
	status(c, conv.Working)
	started(c, "t1", "ref-1")
	item(c, harness.Item{ID: "ref-1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Second."})
	item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning, Text: "Answer."})
	feed(m)
	screenText(m)
	if m.lines.key != "ref-1" || m.lines.line != line || !strings.Contains(m.p.SelectedText(), "Second.") {
		t.Fatalf("the line cursor is on %+v, selected %q", m.lines, m.p.SelectedText())
	}
}

func TestAConversationLeavesThePickerAtOnceAndComesBackWhenItsCallFails(t *testing.T) {
	refs := func(p *convPicker) string {
		var out []string
		for _, r := range p.res.Items {
			out = append(out, r.Ref.ID)
		}
		return strings.Join(out, "")
	}
	res := func(id string) index.Result {
		return index.Result{Ref: index.Ref{Source: index.SourceDevtools, ID: id}, Title: id}
	}
	fail := errors.New("read-only")
	p := newConvPicker(context.Background(), nil, nil, nil, index.ScopeAll, "", nil)
	p.archive = func(context.Context, index.Result, bool) error { return fail }
	p.remove = func(context.Context, index.Result) error { return fail }
	p.results(pickResultsMsg{p: p, gen: p.gen, res: index.Results{Items: []index.Result{res("a"), res("b"), res("c")}}})
	p.move(1)

	cmd := p.toggleArchived()
	if r, _ := p.chosen(); refs(p) != "ac" || r.Ref.ID != "c" {
		t.Fatalf("after ctrl+x the list is %q, on %q", refs(p), r.Ref.ID)
	}
	p.archivedDone(cmd().(pickArchivedMsg))
	if r, _ := p.chosen(); refs(p) != "abc" || r.Ref.ID != "c" {
		t.Fatalf("after the failure the list is %q, on %q", refs(p), r.Ref.ID)
	}

	p.askRemove()
	cmd = p.askRemove()
	if r, _ := p.chosen(); refs(p) != "ab" || r.Ref.ID != "b" {
		t.Fatalf("after alt+x alt+x the list is %q, on %q", refs(p), r.Ref.ID)
	}
	// A search that answers meanwhile does not bring it back.
	p.bump()
	p.results(pickResultsMsg{p: p, gen: p.gen, res: index.Results{Items: []index.Result{res("a"), res("b"), res("c")}}})
	if refs(p) != "ab" {
		t.Fatalf("a search brought back the one being deleted: %q", refs(p))
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		msg = b[0]()
	}
	p.removedDone(msg.(pickRemovedMsg))
	if refs(p) != "abc" {
		t.Fatalf("after the failure the list of the later search is %q", refs(p))
	}
	if p.deleted[res("c").Ref] || !slices.Equal(p.said, []string{ui.AI("not-deleted", "read-only")}) {
		t.Fatalf("after the failure it is kept out %v, the footer says %q", p.deleted, p.said)
	}
}

func TestAnAgentAskedToStopSaysSoAtOnce(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Text: "List files", Run: harness.AgentRun{ID: "ag", Last: "Bash ls"}})
	feed(m)
	c.FailNext(aitest.ConvStopAgent, errFake)
	exec(t, m, m.stopAgentKey("s1"))
	cmd := m.stopAgentKey("s1")
	if s := screenText(m); !strings.Contains(s, ui.AI("agent-stops")) {
		t.Fatalf("the row does not say that the agent stops:\n%s", s)
	}
	exec(t, m, cmd)
	if s := screenText(m); strings.Contains(s, ui.AI("agent-stops")) {
		t.Fatalf("after the failure the row still says so:\n%s", s)
	}

	// One that stopped and runs again later is not stopping.
	press2 := func() { exec(t, m, m.stopAgentKey("s1")); exec(t, m, m.stopAgentKey("s1")) }
	press2()
	if it, _ := m.st.Find("s1"); !m.agentStops(it) {
		t.Fatal("the agent is not stopping")
	}
	item(c, harness.Item{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemInterrupted, Text: "List files", Run: harness.AgentRun{ID: "ag"}})
	item(c, harness.Item{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Text: "List files", Run: harness.AgentRun{ID: "ag"}})
	feed(m)
	if it, _ := m.st.Find("s1"); m.agentStops(it) {
		t.Fatal("the agent run again is stopping")
	}
}

// The real host and the fake one, driven alike.
func TestTheHostsItemTakesTheEchoOnEveryRig(t *testing.T) {
	eachRig(t, func(t *testing.T, r *rig) {
		run := sendLater(t, r.m, "first")
		shows(t, r.m, "before the send", "first", 1)
		run()
		ref := r.waitCalls(t, harness.CallSend, 1)[0].Ref
		if ref == "" {
			ref = "ref-1"
		}
		r.status(conv.Working)
		r.push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
		r.push(harness.Event{Item: &harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "first"}})
		waitUntil(t, r.m, "the item", func() bool { _, ok := r.m.st.Find("u1"); return ok })
		shows(t, r.m, "with the item", "first", 1)
		if len(r.m.echoes) != 0 {
			t.Fatal("the echo stayed")
		}
	})
}
