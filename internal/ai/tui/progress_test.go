package tui

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// hostEnds ends c as a host that stops does: it says that the
// conversation has ended, then ends the events. aitest's End alone ends
// them without a word, as a connection that breaks does.
func hostEnds(c *aitest.Conversation) {
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Ended})
	c.End()
}

// statusLine is the last row of the model's frame: the status bar.
func statusLine(m *Model) string {
	rows := strings.Split(screenText(m), "\n")
	return rows[len(rows)-1]
}

// tickBy moves the clock on by d and hands the model a tick.
func tickBy(m *Model, clk *clock, d time.Duration) {
	clk.advance(d)
	m.Update(tickMsg{})
}

func TestTheStatusBarCountsTheTurnAndSaysWhatItDoesNow(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, clk)
	userSaid(c, "u1", "Run the tests.")
	runTurn(t, c, m)
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord("working")+" 0s") || !strings.Contains(got, ui.AI("activity-thinking")) {
		t.Fatalf("the bar of a turn that just began: %q", got)
	}

	// The bar counts on its own, with nothing of the transcript running.
	if !m.animating() {
		t.Fatal("a turn that only thinks does not keep the tick running")
	}
	m.View()
	tickBy(m, clk, 900*time.Millisecond)
	if m.dirty {
		t.Fatal("a tick within the same second repaints the bar")
	}
	tickBy(m, clk, 2*time.Minute+13*time.Second+100*time.Millisecond)
	if !m.dirty || !strings.Contains(statusLine(m), ui.AgentWord("working")+" 2m 14s") {
		t.Fatalf("the bar after 2m14s: dirty %v, %q", m.dirty, statusLine(m))
	}

	// What runs: the newest card of the turn, a message that streams,
	// reasoning.
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./...\ngo vet ./..."})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AI("tool-command")+" go test ./...") {
		t.Fatalf("the bar of a running command: %q", got)
	}
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./..."})
	item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning, Text: "All"})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AI("activity-writing")) {
		t.Fatalf("the bar of a message that streams: %q", got)
	}
	item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "All pass."})
	item(c, harness.Item{ID: "r1", Turn: "t1", Type: harness.ItemReasoning, State: harness.ItemRunning})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AI("activity-thinking")) {
		t.Fatalf("the bar of running reasoning: %q", got)
	}

	// The turn's end takes it all away, and the tick stops.
	item(c, harness.Item{ID: "r1", Turn: "t1", Type: harness.ItemReasoning, State: harness.ItemDone})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(m)
	if got := statusLine(m); strings.Contains(got, "2m") || strings.Contains(got, ui.AI("activity-thinking")) {
		t.Fatalf("the bar after the turn: %q", got)
	}
	if m.animating() {
		t.Fatal("the tick runs on after the turn")
	}
}

func TestAnAgentInTheBackgroundOfAnEarlierTurnIsNotTheActivity(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, nil)
	item(c, harness.Item{ID: "s1", Turn: "t0", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "Map the lexer",
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a1", Background: true}})
	runTurn(t, c, m)
	if got := statusLine(m); strings.Contains(got, "Map the lexer") || !strings.Contains(got, ui.AI("activity-thinking")) {
		t.Fatalf("the bar names the agent of the earlier turn: %q", got)
	}
}

func TestTheActivityGoesEarlyOnANarrowBar(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, clk)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./..."})
	feed(m)
	tickBy(m, clk, 42*time.Second)
	got := statusLine(m)
	if strings.Contains(got, "go test") || !strings.Contains(got, ui.AgentWord("working")+" 42s") || !strings.Contains(got, ui.AI("harness", "claude")) {
		t.Fatalf("the narrow bar: %q", got)
	}
}

func TestAViewThatAttachedDuringATurnCountsFromItsItemsEarliestStart(t *testing.T) {
	clk := newClock()
	st := fakeState(harness.Claude)
	st.Status, st.Turn = conv.Working, "t1"
	st.Items = []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Build it."},
		{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "make"},
	}
	c := aitest.NewConversation(st)
	m := newModel(t, c, 160, 30, clk)
	// No item of the turn says when it started: no time rather than one
	// counted from the attach.
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord("working")+"  ") || strings.Contains(got, "0s") {
		t.Fatalf("the bar without a start: %q", got)
	}
	if m.animating() {
		t.Fatal("a bar without a time ticks")
	}
	item(c, harness.Item{ID: "c2", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "make test", Started: clk.now().Add(-95 * time.Second)})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord("working")+" 1m 35s") {
		t.Fatalf("the bar of an item started 95s ago: %q", got)
	}
	// An item of an earlier start moves it back; one ahead of the clock
	// never makes it negative.
	item(c, harness.Item{ID: "c3", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "make lint", Started: clk.now().Add(-3 * time.Minute)})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord("working")+" 3m 00s") {
		t.Fatalf("the bar after an earlier start: %q", got)
	}
	st.Items = []harness.Item{{ID: "c9", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "make", Started: clk.now().Add(time.Hour)}}
	ahead := newModel(t, aitest.NewConversation(st), 160, 30, clk)
	if got := statusLine(ahead); !strings.Contains(got, ui.AgentWord("working")+" 0s") {
		t.Fatalf("the bar of a start ahead of the clock: %q", got)
	}
}

// scrolledUp is a view of a transcript taller than its screen, scrolled
// up a page.
func scrolledUp(t *testing.T, w, h int, clk *clock) (*aitest.Conversation, *Model) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, w, h, clk)
	for i := range 20 {
		userSaid(c, "u"+itoa(i), "Another thing to do, number "+itoa(i)+".")
		item(c, harness.Item{ID: "a" + itoa(i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done with number " + itoa(i) + "."})
	}
	feed(m)
	m.View()
	press(t, m, keyMsg(t, "pgup"))
	m.View()
	return c, m
}

func TestThePillCountsTheRowsBelowAndEndGoesToThem(t *testing.T) {
	c, m := scrolledUp(t, 100, 30, nil)
	if strings.Contains(screenText(m), ui.AI("new-below", "1")) || m.newRows() != 0 {
		t.Fatalf("a pill before anything came:\n%s", screenText(m))
	}
	userSaid(c, "n1", "Something new.")
	item(c, harness.Item{ID: "n2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "And more."})
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("new-below", "2")) {
		t.Fatalf("no pill for two new rows:\n%s", s)
	}
	// end in an empty composer goes down, and the pill goes.
	press(t, m, keyMsg(t, "end"))
	if s := screenText(m); !m.scroll.Following() || strings.Contains(s, ui.AI("new-below", "2")) || !strings.Contains(s, "And more.") {
		t.Fatalf("after end: following %v\n%s", m.scroll.Following(), s)
	}
	// home goes to the top.
	press(t, m, keyMsg(t, "home"))
	if s := screenText(m); m.scroll.Following() || !strings.Contains(s, "number 0.") {
		t.Fatalf("after home: following %v\n%s", m.scroll.Following(), s)
	}

	// A click on the pill goes down too.
	userSaid(c, "n3", "The last one.")
	feed(m)
	clickKey(t, m, keyJump)
	if s := screenText(m); !m.scroll.Following() || !strings.Contains(s, "The last one.") {
		t.Fatalf("after a click on the pill: following %v\n%s", m.scroll.Following(), s)
	}
}

func TestHomeAndEndInAComposerWithTextMoveItsCursor(t *testing.T) {
	_, m := scrolledUp(t, 100, 30, nil)
	typeText(t, m, "draft")
	press(t, m, keyMsg(t, "home"))
	if m.comp.cur != 0 || m.scroll.Following() {
		t.Fatalf("home in a draft: cursor %d, following %v", m.comp.cur, m.scroll.Following())
	}
	press(t, m, keyMsg(t, "end"))
	if m.comp.cur != len("draft") || m.scroll.Following() {
		t.Fatalf("end in a draft: cursor %d, following %v", m.comp.cur, m.scroll.Following())
	}
	// ctrl+e, end's alias, stays the composer's even when it is empty.
	press(t, m, keyMsg(t, "ctrl+u"))
	press(t, m, keyMsg(t, "ctrl+e"))
	if m.scroll.Following() {
		t.Fatal("ctrl+e in the empty composer went to the bottom")
	}
}

func TestAFailedTurnLeavesARowAtItsEnd(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	userSaid(c, "u1", "Fix the lexer.")
	runTurn(t, c, m)
	item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Reading it first."})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "rate limited"}})
	feed(m)
	want := ui.AI("turn-failed", "rate limited")
	if !toastSays(m, "rate limited") {
		t.Fatal("the failure has no toast")
	}
	m.toasts = nil
	m.dirty = true
	s := screenText(m)
	if !strings.Contains(s, want) || strings.Index(s, want) < strings.Index(s, "Reading it first.") {
		t.Fatalf("the row of the failure is not after the turn's last item:\n%s", s)
	}
	if !m.tr.entries["a1"].down || !m.tr.fails[0].up {
		t.Fatal("the row does not hang on the turn's rail")
	}

	// The next turn goes after it, and the row stays where it was.
	userSaid(c, "u2", "Try again.")
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnStarted}})
	item(c, harness.Item{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "It passes now."})
	feed(m)
	s = screenText(m)
	if i := strings.Index(s, want); i < 0 || i > strings.Index(s, "Try again.") {
		t.Fatalf("the row moved:\n%s", s)
	}

	// A resync keeps it.
	c.Push(conv.Event{Kind: conv.KindResync})
	feed(m)
	if !strings.Contains(screenText(m), want) {
		t.Fatalf("a resync dropped the row:\n%s", screenText(m))
	}
}

func TestATurnTheHarnessExitCutHasNoRowOfItsOwn(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "exit status 2", Exited: true}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: noticeExited}})
	hostEnds(c)
	feed(m)
	s := screenText(m)
	if strings.Contains(s, ui.AI("turn-failed", "exit status 2")) || len(m.tr.fails) != 0 {
		t.Fatalf("the cut turn has a row of a failed turn:\n%s", s)
	}
	// The notice said no reason: the turn's error is it.
	if !strings.Contains(s, ui.AI("ended-crash", "codex", "exit status 2")) {
		t.Fatalf("the last row does not give the reason of the turn:\n%s", s)
	}
}

func TestTheViewStaysWhenItsConversationEnds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		end         func(c *aitest.Conversation)
		row         string
		placeholder string
		lost        bool
	}{
		{"crashed", func(c *aitest.Conversation) {
			c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: noticeExited, Text: "signal: killed"}})
			hostEnds(c)
		}, ui.AI("ended-crash", "claude", "signal: killed"), ui.AI("placeholder-ended"), false},
		{"clean", hostEnds, ui.AI("ended-clean"), ui.AI("placeholder-ended"), false},
		{"lost", func(c *aitest.Conversation) { c.End() }, ui.AI("ended-lost"), ui.AI("placeholder-lost"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := aitest.NewConversation(fakeState(harness.Claude))
			m := newModel(t, c, 100, 30, nil)
			userSaid(c, "u1", "Fix the lexer.")
			item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Fixed."})
			feed(m)
			typeText(t, m, "a draft")
			tc.end(c)
			feed(m)
			if m.quitting || !m.ended || m.lost != tc.lost {
				t.Fatalf("after the end: quitting %v, ended %v, lost %v", m.quitting, m.ended, m.lost)
			}
			s := screenText(m)
			for _, want := range []string{"Fixed.", tc.row, ui.AI("status-ended"), "a draft"} {
				if !strings.Contains(s, want) {
					t.Errorf("the ended view does not show %q:\n%s", want, s)
				}
			}
			if strings.Index(s, tc.row) < strings.Index(s, "Fixed.") {
				t.Errorf("the last row is not last:\n%s", s)
			}
			if toastSays(m, "signal: killed") {
				t.Error("the toast of the exit stays beside the row")
			}
			// Nothing can be typed; ctrl+c clears the draft, then quits.
			typeText(t, m, "x")
			if composerText(m) != "a draft" {
				t.Fatalf("typing into an ended view: %q", composerText(m))
			}
			press(t, m, keyMsg(t, "ctrl+c"))
			if m.quitting || !m.comp.Empty() {
				t.Fatalf("the first ctrl+c: quitting %v, draft %q", m.quitting, composerText(m))
			}
			if s := screenText(m); !strings.Contains(s, tc.placeholder) {
				t.Fatalf("the empty composer of the ended view:\n%s", s)
			}
			press(t, m, keyMsg(t, "ctrl+c"))
			if !m.quitting {
				t.Fatal("the second ctrl+c did not quit")
			}
		})
	}
}

// lostConv is a fake conversation over a connection that knows when the
// connection broke (Lost), as a remote conversation does.
type lostConv struct {
	*aitest.Conversation
	lost atomic.Bool
}

func (c *lostConv) Lost() bool { return c.lost.Load() }

func TestAConversationThatLostItsConnectionEndsLostWhateverItsStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lost       bool
		end        func(c *aitest.Conversation)
		row, other string
	}{
		// The last status the view had said ended, as a host that stops
		// says it; Lost says otherwise when the connection broke.
		{"lost", true, hostEnds, ui.AI("ended-lost"), ui.AI("ended-clean")},
		{"not lost", false, hostEnds, ui.AI("ended-clean"), ui.AI("ended-lost")},
		// The events end while the view had a live status: closed by the
		// view itself, which Lost tells from a connection that broke.
		{"closed while live", false, (*aitest.Conversation).End, ui.AI("ended-clean"), ui.AI("ended-lost")},
		{"lost while live", true, (*aitest.Conversation).End, ui.AI("ended-lost"), ui.AI("ended-clean")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &lostConv{Conversation: aitest.NewConversation(fakeState(harness.Claude))}
			m := newModel(t, c, 100, 30, nil)
			userSaid(c.Conversation, "u1", "Fix the lexer.")
			c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
			feed(m)
			c.lost.Store(tc.lost)
			tc.end(c.Conversation)
			feed(m)
			s := screenText(m)
			if !m.ended || m.lost != tc.lost || !strings.Contains(s, tc.row) || strings.Contains(s, tc.other) {
				t.Fatalf("ended %v, lost %v:\n%s", m.ended, m.lost, s)
			}
			if tc.lost && !strings.Contains(s, ui.AI("placeholder-lost")) {
				t.Fatalf("the composer of a lost view does not say so:\n%s", s)
			}
			if strings.Contains(s, "ctrl+") {
				t.Fatalf("the ended view names a key:\n%s", s)
			}
		})
	}
}

func TestAnExitTheConversationWentOnAfterIsNotItsEnd(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	// The outgoing harness of a switch exits badly; the next one runs a
	// turn, and the conversation ends well later.
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: noticeExited, Text: "exit status 1"}})
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 0}})
	runTurn(t, c, m)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	hostEnds(c)
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("ended-clean")) || strings.Contains(s, "exited unexpectedly") {
		t.Fatalf("the last row after an exit the conversation went on after:\n%s", s)
	}
}

func TestCtrlDQuitsAnEndedViewWithADraft(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	typeText(t, m, "a draft")
	hostEnds(c)
	feed(m)
	press(t, m, keyMsg(t, "ctrl+d"))
	if !m.quitting {
		t.Fatal("ctrl+d did not quit the ended view with a draft")
	}
}

func TestTheScreenOfTheProgressOfATurn(t *testing.T) {
	tieredScreens(t, "status-progress", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Run the tests of the parser.")
		runTurn(t, c, m)
		item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Running them now."})
		item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./parser/...", Cwd: "/src"})
		feed(m)
		clk.advance(2*time.Minute + 14*time.Second)
		m.Update(tickMsg{})
	})
}

func TestTheScreenOfThePillOfNewRows(t *testing.T) {
	tieredScreens(t, "jump-bottom", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		for i := range 20 {
			userSaid(c, "u"+itoa(i), "Another thing to do, number "+itoa(i)+".")
			item(c, harness.Item{ID: "a" + itoa(i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done with number " + itoa(i) + "."})
		}
		feed(m)
		m.View()
		press(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
		m.View()
		for i := range 3 {
			item(c, harness.Item{ID: "n" + itoa(i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "Something new."})
		}
	})
}

func TestTheScreenOfAFailedTurnsRow(t *testing.T) {
	tieredScreens(t, "turn-failed-row", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Fix the failing test.")
		runTurn(t, c, m)
		item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Reading the test first."})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "the API refused the request: overloaded"}})
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
		feed(m)
		m.toasts = nil
		m.dirty = true
	})
}

func TestTheScreenOfAConversationWhoseHarnessCrashed(t *testing.T) {
	tieredScreens(t, "ended-crash", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Refactor the lexer.")
		runTurn(t, c, m)
		item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Starting with the token types."})
		item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemInterrupted, Command: "go build ./lexer"})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "exit status 2", Exited: true}})
		c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: noticeExited, Text: "exit status 2"}})
		hostEnds(c)
	})
}

func TestThePillCountsTheRowsThatCameWhenAsManyWentFromTheFront(t *testing.T) {
	// A transcript at its bound: every read brings ten items and drops as
	// many from the front, so it keeps its length (an agent's transcript,
	// cut to fit, read again while the agent runs).
	doc := func(from int) harness.AgentDoc {
		d := harness.AgentDoc{State: harness.ItemRunning, Omitted: from}
		for i := from; i < from+60; i++ {
			d.Items = append(d.Items, harness.Item{ID: "a" + itoa(i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "Step number " + itoa(i) + " is done."})
		}
		return d
	}
	a := newAgentConv(t.Context(), nil, "s1", "", harness.Item{State: harness.ItemRunning})
	defer a.Close()
	a.take(doc(5), nil)
	m := newModel(t, a, 100, 30, nil)
	feed(m)
	m.View()
	press(t, m, keyMsg(t, "pgup"))
	m.View()
	if m.scroll.Following() || m.newRows() != 0 {
		t.Fatalf("following %v, %d new rows before anything came", m.scroll.Following(), m.newRows())
	}
	a.take(doc(15), nil)
	feed(m)
	m.View()
	if len(m.st.Items) != 60 || m.newRows() != 10 {
		t.Fatalf("%d items held, the pill counts %d new rows, want 10", len(m.st.Items), m.newRows())
	}
	if s := screenText(m); !strings.Contains(s, ui.AI("new-below", "10")) {
		t.Fatalf("no pill for ten new rows:\n%s", s)
	}
	a.take(doc(25), nil)
	feed(m)
	if m.newRows() != 20 {
		t.Fatalf("the pill counts %d new rows, want 20", m.newRows())
	}
}
