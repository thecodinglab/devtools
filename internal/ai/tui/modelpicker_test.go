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

// codexModel returns a view at 80x24 of a fake conversation of Codex on
// gpt-6-sol at medium effort, whose harnesses fakeHarnesses lists.
func codexModel(t *testing.T) (*aitest.Conversation, *Model) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	m.o.Harnesses = fakeHarnesses
	return c, m
}

// clickKey clicks the left button on the first cell of the element of the
// hit map key, and runs what the click starts.
func clickKey(t *testing.T, m *Model, key string) {
	t.Helper()
	m.View()
	r, ok := m.p.Rect(key)
	if !ok {
		t.Fatalf("no element %q on the screen:\n%s", key, screenText(m))
	}
	_, cmd := m.Update(tea.MouseClickMsg{X: r.X, Y: r.Y, Button: tea.MouseLeft})
	exec(t, m, cmd)
}

// setModels returns the SetModel calls of c.
func setModels(c *aitest.Conversation) []aitest.ConvCall { return convCalls(c, aitest.ConvSetModel) }

func TestTheModelPickerSetsModelAndEffortOnTheConversation(t *testing.T) {
	c, m := codexModel(t)
	command(t, m, "/model")
	p := m.models
	if p == nil {
		t.Fatalf("/model did not open the model picker:\n%s", screenText(m))
	}
	if len(p.rows) != 2 || p.rows[p.sel].model != "gpt-6-sol" {
		t.Fatalf("the picker lists %+v with %d highlighted, want both models of codex and the one in use highlighted", p.rows, p.sel)
	}
	s := screenText(m)
	if !strings.Contains(s, "Model of Codex") || !strings.Contains(s, ui.AI("model-current")) || strings.Contains(s, "claude-opus") {
		t.Fatalf("the picker does not show the models of the harness that runs, the one in use marked:\n%s", s)
	}
	if got, _, _ := p.choose(p.sel); got != "gpt-6-sol" || p.rows[p.sel].efforts[p.rows[p.sel].effort] != "medium" {
		t.Fatalf("the model in use does not start on its effort: %+v", p.rows[p.sel])
	}

	// Right and left move the effort of the highlighted model, stopping
	// at the ends; the other model keeps its own.
	press(t, m, keyRight)
	press(t, m, keyRight)
	if _, e, _ := p.choose(p.sel); e != "high" {
		t.Fatalf("right twice from medium chose %q", e)
	}
	press(t, m, keyLeft)
	press(t, m, keyLeft)
	press(t, m, keyLeft)
	if _, e, _ := p.choose(p.sel); e != "low" {
		t.Fatalf("left past the first chose %q", e)
	}
	press(t, m, keyDown)
	if _, e, _ := p.choose(p.sel); e != "" {
		t.Fatalf("a model that does not take the effort in use starts on %q, want none", e)
	}
	press(t, m, keyRight)
	press(t, m, keyEnter)
	calls := setModels(c)
	if len(calls) != 1 || calls[0].Model != "gpt-6-astra" || calls[0].Effort != "high" {
		t.Fatalf("enter set %+v, want gpt-6-astra at high", calls)
	}
	if m.models != nil {
		t.Fatalf("the picker stayed open after enter")
	}

	// The status bar follows the session's report.
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, Model: "gpt-6-astra", Effort: "high"}})
	feed(m)
	rows := strings.Split(screenText(m), "\n")
	if bar := rows[len(rows)-1]; !strings.Contains(bar, "gpt-6-astra") || !strings.Contains(bar, ui.AI("effort", "high")) {
		t.Fatalf("the status bar does not show the new model and effort: %q", bar)
	}

	// A click on an effort sets its model with it; esc closes the picker
	// and sets nothing.
	command(t, m, "/model")
	clickKey(t, m, keyModelRow+"0"+keyModelEffort+"0")
	if calls := setModels(c); len(calls) != 2 || calls[1].Model != "gpt-6-sol" || calls[1].Effort != "low" {
		t.Fatalf("a click on the first effort of the first model set %+v", calls)
	}
	command(t, m, "/model")
	press(t, m, keyEsc)
	if m.models != nil || len(setModels(c)) != 2 {
		t.Fatalf("esc did not close the picker alone")
	}
}

func TestSlashModelWithANameSetsItAndAnUnknownNameIsRefused(t *testing.T) {
	c, m := codexModel(t)
	// The first /model waits for the listing of the models, then is
	// checked against it.
	command(t, m, "/model gpt-6-astra high")
	if calls := setModels(c); len(calls) != 1 || calls[0].Model != "gpt-6-astra" || calls[0].Effort != "high" {
		t.Fatalf("/model gpt-6-astra high set %+v", calls)
	}
	command(t, m, "/model gpt-6-sol")
	if calls := setModels(c); len(calls) != 2 || calls[1].Model != "gpt-6-sol" || calls[1].Effort != "" {
		t.Fatalf("/model gpt-6-sol set %+v, want the model and the effort kept", calls)
	}
	if m.models != nil || !m.comp.Empty() || len(convCalls(c, aitest.ConvSend)) != 0 {
		t.Fatalf("/model with a name opened the picker, was kept or was sent")
	}
	for text, notice := range map[string]string{
		"/model gpt-9":              ui.AI("no-model", "codex", "gpt-9"),
		"/model claude-opus-5-5":    ui.AI("no-model", "codex", "claude-opus-5-5"),
		"/model gpt-6-astra low":    ui.AI("no-effort", "gpt-6-astra", "low", "high"),
		"/model gpt-6-sol high now": ui.AI("model-usage"),
	} {
		command(t, m, text)
		if !toastSays(m, notice) {
			t.Fatalf("%q is not refused with %q: %+v", text, notice, m.toasts)
		}
	}
	if n := len(setModels(c)); n != 2 {
		t.Fatalf("a refused /model set the model: %d calls", n)
	}

	// The harness's refusal is an error toast.
	c.FailNext(aitest.ConvSetModel, errors.ErrUnsupported)
	command(t, m, "/model gpt-6-sol")
	if !toastSays(m, ui.AI("not-offered", "codex", cmdModel)) {
		t.Fatalf("a harness that does not set the model is not told: %+v", m.toasts)
	}

	// Without a listing the harness decides.
	c2 := aitest.NewConversation(fakeState(harness.Claude))
	m2 := newModel(t, c2, 80, 24, nil)
	command(t, m2, "/model claude-haiku-5 low")
	if calls := setModels(c2); len(calls) != 1 || calls[0].Model != "claude-haiku-5" || calls[0].Effort != "low" {
		t.Fatalf("a /model without a listing set %+v", calls)
	}
}

func TestTheModelPickerSaysItListsAndFollowsASwitch(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	release := make(chan struct{})
	m.o.Harnesses = func(ctx context.Context) (map[harness.Name]harness.Info, error) {
		<-release
		return fakeHarnesses(ctx)
	}
	typeText(t, m, "/model")
	_, cmd := m.Update(keyEnter)
	if m.models == nil || !m.models.listing || !strings.Contains(screenText(m), ui.AI("picker-listing")) {
		t.Fatalf("the picker does not say that the models are being listed:\n%s", screenText(m))
	}
	// The model in use is there before the listing has answered.
	if len(m.models.rows) != 1 || m.models.rows[0].model != "gpt-6-sol" {
		t.Fatalf("the picker without a listing holds %+v", m.models.rows)
	}
	close(release)
	exec(t, m, cmd)
	p := m.models
	if p.listing || len(p.rows) != 2 || p.rows[p.sel].model != "gpt-6-sol" {
		t.Fatalf("after the listing the picker holds %+v, %d highlighted", p.rows, p.sel)
	}
	if _, e, _ := p.choose(p.sel); e != "medium" {
		t.Fatalf("the effort in use became %q after the listing", e)
	}
	// A segment of another harness lists that harness's models.
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Claude, Model: "claude-opus-5-5"}})
	feed(m)
	if p.harness != harness.Claude || len(p.rows) != 2 || p.rows[p.sel].model != "claude-opus-5-5" {
		t.Fatalf("after a switch the picker holds %+v of %s", p.rows, p.harness)
	}
}

func TestTheScreenOfTheModelPicker(t *testing.T) {
	tieredScreens(t, "model-picker", harness.Codex, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		m.o.Harnesses = fakeHarnesses
		userSaid(c, "u1", "Hello.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Hello. What should we work on?"})
		feed(m)
		command(t, m, "/model")
		press(t, m, keyRight)
		press(t, m, keyDown)
	})
}

func TestAModelTypedBeforeTheListingIsNotOvertakenByTheNextMessage(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	release := make(chan struct{})
	m.o.Harnesses = func(ctx context.Context) (map[harness.Name]harness.Info, error) {
		<-release
		return fakeHarnesses(ctx)
	}
	typeText(t, m, "/model gpt-6-astra high")
	_, model := m.Update(keyEnter)
	typeText(t, m, "next")
	_, send := m.Update(keyEnter)
	sent := make(chan tea.Msg, 1)
	go func() { sent <- send() }()
	select {
	case <-sent:
		t.Fatalf("the message went before the /model typed before it: %+v", c.Calls())
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	exec(t, m, model)
	m.Update(<-sent)
	var order []string
	for _, call := range c.Calls() {
		order = append(order, call.Method)
	}
	if want := []string{aitest.ConvSetModel, aitest.ConvSend}; !slices.Equal(order, want) {
		t.Fatalf("the calls reached the conversation as %q, want %q", order, want)
	}
	if calls := setModels(c); calls[0].Model != "gpt-6-astra" || calls[0].Effort != "high" {
		t.Fatalf("the /model set %+v", calls)
	}
}

func TestAModelRefusedAfterTheListingLetsTheNextMessageGo(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	release := make(chan struct{})
	m.o.Harnesses = func(ctx context.Context) (map[harness.Name]harness.Info, error) {
		<-release
		return fakeHarnesses(ctx)
	}
	typeText(t, m, "/model gpt-9")
	_, model := m.Update(keyEnter)
	typeText(t, m, "next")
	_, send := m.Update(keyEnter)
	close(release)
	exec(t, m, model)
	within(t, m, send)
	if len(setModels(c)) != 0 || len(convCalls(c, aitest.ConvSend)) != 1 || !toastSays(m, ui.AI("no-model", "codex", "gpt-9")) {
		t.Fatalf("a refused /model was set, held the message back or was not told: %+v, %+v", c.Calls(), m.toasts)
	}
}

func TestAModelThatDoesNotTakeTheEffortInUseNeedsOneChosen(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	m.o.Harnesses = func(context.Context) (map[harness.Name]harness.Info, error) {
		return map[harness.Name]harness.Info{harness.Codex: {Models: []harness.Model{
			{ID: "gpt-6-sol", Efforts: []string{"low", "medium", "high", "ultra"}}, {ID: "gpt-6-luna", Efforts: []string{"low", "medium", "high"}},
		}}}, nil
	}
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, Model: "gpt-6-sol", Effort: "ultra"}})
	feed(m)
	needed := ui.AI("effort-needed", "gpt-6-luna", "ultra", "low, medium, high")

	// Typed without an effort it is refused; with one it is set.
	command(t, m, "/model gpt-6-luna")
	if len(setModels(c)) != 0 || !toastSays(m, needed) {
		t.Fatalf("/model gpt-6-luna at ultra set %+v, or did not say why not: %+v", setModels(c), m.toasts)
	}
	command(t, m, "/model gpt-6-luna medium")
	if calls := setModels(c); len(calls) != 1 || calls[0].Model != "gpt-6-luna" || calls[0].Effort != "medium" {
		t.Fatalf("/model gpt-6-luna medium set %+v", calls)
	}

	// In the picker enter on it with no effort chosen keeps the picker
	// open; with one chosen it sets both.
	m.toasts = nil
	command(t, m, "/model")
	press(t, m, keyDown)
	if got, e, _ := m.models.choose(m.models.sel); got != "gpt-6-luna" || e != "" {
		t.Fatalf("the highlighted row is %q at %q", got, e)
	}
	press(t, m, keyEnter)
	if m.models == nil || len(setModels(c)) != 1 || !toastSays(m, needed) {
		t.Fatalf("enter on a model without the effort in use closed the picker (%v) or set %+v: %+v", m.models == nil, setModels(c), m.toasts)
	}
	clickKey(t, m, keyModelRow+"1")
	if m.models == nil || len(setModels(c)) != 1 {
		t.Fatalf("a click on the model without the effort in use set %+v", setModels(c))
	}
	press(t, m, keyLeft)
	press(t, m, keyEnter)
	if calls := setModels(c); m.models != nil || len(calls) != 2 || calls[1].Model != "gpt-6-luna" || calls[1].Effort != "high" {
		t.Fatalf("enter with an effort chosen set %+v", calls)
	}
	// A model that takes the effort in use is set with it kept.
	command(t, m, "/model")
	press(t, m, keyEnter)
	if calls := setModels(c); len(calls) != 3 || calls[2].Model != "gpt-6-sol" || calls[2].Effort != "ultra" {
		t.Fatalf("enter on the model in use set %+v", calls)
	}
}

func TestAnOpenModelPickerFollowsTheSessionAndKeepsTheUsersChoice(t *testing.T) {
	c, m := codexModel(t)
	command(t, m, "/model")
	p := m.models
	press(t, m, keyRight) // gpt-6-sol: medium to high, the user's choice
	press(t, m, keyDown)  // gpt-6-astra highlighted
	// Another view sets gpt-6-astra at high.
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, Model: "gpt-6-astra", Effort: "high"}})
	feed(m)
	if m.models != p || p.model != "gpt-6-astra" || p.effort != "high" {
		t.Fatalf("the picker marks %q at %q in use", p.model, p.effort)
	}
	if got, _, _ := p.choose(p.sel); got != "gpt-6-astra" {
		t.Fatalf("the highlight moved to %q", got)
	}
	if _, e, _ := p.choose(0); e != "high" {
		t.Fatalf("the effort chosen for gpt-6-sol became %q", e)
	}
	rows := strings.Split(screenText(m), "\n")
	for _, row := range rows {
		if strings.Contains(row, ui.AI("model-current")) && !strings.Contains(row, "gpt-6-astra") {
			t.Fatalf("a row other than gpt-6-astra's says in use: %q", row)
		}
	}
	// A row the user left alone follows the effort in use.
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, Model: "gpt-6-sol", Effort: "low"}})
	feed(m)
	if _, e, _ := p.choose(0); p.model != "gpt-6-sol" || e != "high" {
		t.Fatalf("after gpt-6-sol at low the picker marks %q and keeps %q chosen", p.model, e)
	}
	press(t, m, keyEsc)
	command(t, m, "/model")
	if _, e, _ := m.models.choose(0); e != "low" {
		t.Fatalf("a picker opened after the change starts gpt-6-sol on %q", e)
	}
}
