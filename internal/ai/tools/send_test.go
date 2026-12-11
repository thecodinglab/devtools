package tools_test

// The tests of conversation_send and conversation_interrupt: they reach
// only the descendants of their caller, refuse every other conversation
// before anything is dialled, and a send returns the turn its message
// started, which a wait then answers for.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
)

// writeRecord writes the record of the conversation id, whose parent is
// parent ("" for none).
func (w *spawnWorld) writeRecord(id, parent string) {
	w.t.Helper()
	now := time.Now()
	if err := w.dir.WriteRecord(&store.Record{ID: id, Parent: parent, Origin: store.OriginSpawn, Created: now, Updated: now}); err != nil {
		w.t.Fatal(err)
	}
}

// sendArgs are the arguments of a send of text to the conversation id.
func sendArgs(id, text, delivery string) string {
	b, _ := json.Marshal(map[string]any{"ref": json.RawMessage(refArg(id)), "text": text, "delivery": delivery})
	return string(b)
}

func TestSendReachesOnlyDescendants(t *testing.T) {
	w := newSpawnWorld(t)
	// The caller's parent spawned the caller and a sibling; the caller
	// spawned a child, which spawned a grandchild.
	me := w.caller.Conversation
	parent, sibling, child, grandchild := store.NewID(), store.NewID(), store.NewID(), store.NewID()
	w.writeRecord(parent, "")
	w.writeRecord(me, parent)
	w.writeRecord(sibling, parent)
	w.writeRecord(child, me)
	w.writeRecord(grandchild, child)
	external := tools.Caller{Cwd: w.cwd}
	for _, c := range []struct {
		name   string
		caller tools.Caller
		id     string
		parent string
		want   string // "" for accepted, else words of the error
	}{
		{"a child", w.caller, child, me, ""},
		{"a grandchild", w.caller, grandchild, child, ""},
		{"itself", w.caller, me, parent, "never reaches the conversation that calls it"},
		{"its parent", w.caller, parent, "", "is not one of them"},
		{"a sibling", w.caller, sibling, parent, "is not one of them"},
		{"an external caller", external, child, me, "no devtools ai conversation"},
	} {
		f := newFakeHostOf(w, c.id, c.parent, true, never)
		v, _, err := w.runCtx(t.Context(), c.caller, tools.NameSend, sendArgs(c.id, "more work", "queue"))
		sends, _ := f.got()
		switch {
		case c.want == "" && (err != nil || v["turn"] != "sent-1" || v["delivery"] != "queue" || v["machine"] != "box-1" ||
			v["ref"].(map[string]any)["id"] != c.id):
			t.Errorf("the send to %s = %v, %v", c.name, v, err)
		case c.want == "" && (len(sends) != 1 || sends[0].Text != "more work"):
			t.Errorf("the host of %s got %+v", c.name, sends)
		case c.want != "" && (err == nil || errors.Is(err, tools.ErrBadArguments) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("the send to %s = %v, %v; want an error with %q", c.name, v, err, c.want)
		case c.want != "" && len(sends) != 0:
			t.Errorf("the refused send to %s reached its host: %+v", c.name, sends)
		}
		f.stop()
	}
	// A conversation the machine has no record of is refused as unknown.
	if _, _, err := w.run(tools.NameSend, sendArgs(store.NewID(), "x", "queue")); err == nil ||
		!strings.Contains(err.Error(), "there is no conversation") {
		t.Errorf("a send to an unknown conversation = %v", err)
	}
}

func TestSendReturnsTheTurnItStartedAndWaitAnswersForIt(t *testing.T) {
	w := newSpawnWorld(t)
	child := w.spawn("reply 0 the answer of the spawn")
	w.waitStatus(`{"ref":`+refArg(child.id)+`}`, "idle")
	v, res, err := w.run(tools.NameSend, sendArgs(child.id, "reply 300 the answer of the send", "queue"))
	if err != nil {
		t.Fatal(err)
	}
	turn, _ := v["turn"].(string)
	if turn == "" || turn == child.turn || !strings.Contains(res.Text, turn) {
		t.Fatalf("the send returned %v, want a turn other than the spawn's %s", v, child.turn)
	}
	b, _ := json.Marshal(turn)
	_, convs, _, _ := w.waitFor(`{"refs":[` + refArg(child.id) + `],"turn":` + string(b) + `,"until":"done","timeout_s":30}`)
	if convs[0]["status"] != "idle" || convs[0]["turn"] != turn || convs[0]["final_message"] != "the answer of the send" {
		t.Fatalf("the wait for the sent turn = %v", convs[0])
	}
	// The status without a turn still answers for the spawn's.
	s, _, _ := w.status(`{"ref":` + refArg(child.id) + `}`)
	if s["turn"] != child.turn || s["final_message"] != "the answer of the spawn" {
		t.Fatalf("the status of the spawn's turn = %v", s)
	}
}

func TestASteerGoesAsASteerAndAQueueAsAQueue(t *testing.T) {
	w := newSpawnWorld(t)
	child := store.NewID()
	f := newFakeHostOf(w, child, w.caller.Conversation, true, never)
	for _, d := range []string{"steer", "queue"} {
		if v, _, err := w.run(tools.NameSend, sendArgs(child, "go "+d, d)); err != nil || v["delivery"] != d {
			t.Fatalf("the %s send = %v, %v", d, v, err)
		}
	}
	sends, _ := f.got()
	if len(sends) != 2 || sends[0].Delivery != harness.Steer || sends[0].Text != "go steer" ||
		sends[1].Delivery != "" || sends[1].Text != "go queue" {
		t.Fatalf("the host got %+v", sends)
	}
}

func TestInterruptReachesTheHostOfADescendant(t *testing.T) {
	w := newSpawnWorld(t)
	child, sibling := store.NewID(), store.NewID()
	w.writeRecord(child, w.caller.Conversation)
	grandchild := store.NewID()
	f := newFakeHostOf(w, grandchild, child, true, never)
	v, _, err := w.run(tools.NameInterrupt, `{"ref":`+refArg(grandchild)+`}`)
	if err != nil || v["ok"] != true || v["machine"] != "box-1" || v["ref"].(map[string]any)["id"] != grandchild {
		t.Fatalf("the interrupt = %v, %v", v, err)
	}
	sends, interrupts := f.got()
	if len(sends) != 0 || len(interrupts) != 1 || interrupts[0].CancelQueued {
		t.Fatalf("the host got %+v and %+v, want one interrupt that keeps the queue", sends, interrupts)
	}
	f.stop()
	// A conversation that is not a descendant is refused before its host
	// is dialled, and so is every one for an external caller.
	f = newFakeHostOf(w, sibling, "", true, never)
	if _, _, err := w.run(tools.NameInterrupt, `{"ref":`+refArg(sibling)+`}`); err == nil || !strings.Contains(err.Error(), "is not one of them") {
		t.Errorf("the interrupt of a conversation that is no descendant = %v", err)
	}
	if _, _, err := w.runCtx(t.Context(), tools.Caller{Cwd: w.cwd}, tools.NameInterrupt, `{"ref":`+refArg(sibling)+`}`); err == nil {
		t.Error("an external caller interrupted a conversation")
	}
	if _, _, err := w.run(tools.NameInterrupt, `{"ref":`+refArg(w.caller.Conversation)+`}`); err == nil {
		t.Error("the caller interrupted itself")
	}
	if _, interrupts := f.got(); len(interrupts) != 0 {
		t.Errorf("a refused interrupt reached its host: %+v", interrupts)
	}
}

func TestInterruptOfAConversationThatIsNotRunningSaysSo(t *testing.T) {
	w := newSpawnWorld(t)
	stopped := store.NewID()
	w.writeRecord(stopped, w.caller.Conversation)
	for _, c := range []struct{ name, args string }{
		{tools.NameInterrupt, `{"ref":` + refArg(stopped) + `}`},
		{tools.NameSend, sendArgs(stopped, "more", "queue")},
	} {
		if _, _, err := w.run(c.name, c.args); err == nil || !strings.Contains(err.Error(), "is not running") {
			t.Errorf("%s of a conversation no host runs = %v", c.name, err)
		}
	}
	// A host that runs but has no endpoint cannot be reached, and the
	// error says why.
	unreachable := store.NewID()
	newFakeHostOf(w, unreachable, w.caller.Conversation, false, never)
	for _, c := range []struct{ name, args string }{
		{tools.NameInterrupt, `{"ref":` + refArg(unreachable) + `}`},
		{tools.NameSend, sendArgs(unreachable, "more", "steer")},
	} {
		if _, _, err := w.run(c.name, c.args); err == nil || !strings.Contains(err.Error(), "cannot be reached") ||
			!strings.Contains(err.Error(), "no endpoint") {
			t.Errorf("%s of a host without an endpoint = %v", c.name, err)
		}
	}
}

func TestTheSendAndInterruptInputsRefuseUnknownFieldsNullsAnEmptyTextAndDeliveryNow(t *testing.T) {
	w := newSpawnWorld(t)
	child := store.NewID()
	f := newFakeHostOf(w, child, w.caller.Conversation, true, never)
	ref := refArg(child)
	for _, c := range []struct{ name, args string }{
		// Unknown fields, in any case, and nulls.
		{tools.NameSend, `{"ref":` + ref + `,"text":"x","delivery":"queue","images":[]}`},
		{tools.NameSend, `{"ref":` + ref + `,"Text":"x","delivery":"queue"}`},
		{tools.NameSend, `{"ref":` + ref + `,"text":null,"delivery":"queue"}`},
		{tools.NameSend, `{"ref":` + ref + `,"text":"x","delivery":null}`},
		{tools.NameSend, `{"ref":null,"text":"x","delivery":"queue"}`},
		{tools.NameSend, `{"ref":{"source":"devtools","id":"` + child + `","machine":"x"},"text":"x","delivery":"queue"}`},
		{tools.NameInterrupt, `{"ref":` + ref + `,"cancel_queued":true}`},
		{tools.NameInterrupt, `{"ref":null}`},
		// Required fields left out, an empty text, a text too long, and
		// values of the wrong type.
		{tools.NameSend, `{"text":"x","delivery":"queue"}`},
		{tools.NameSend, `{"ref":` + ref + `,"delivery":"queue"}`},
		{tools.NameSend, `{"ref":` + ref + `,"text":"x"}`},
		{tools.NameSend, `{"ref":` + ref + `,"text":"","delivery":"queue"}`},
		{tools.NameSend, `{"ref":` + ref + `,"text":" \n ","delivery":"queue"}`},
		{tools.NameSend, sendArgs(child, strings.Repeat("x", 512<<10+1), "queue")},
		{tools.NameSend, `{"ref":` + ref + `,"text":1,"delivery":"queue"}`},
		{tools.NameInterrupt, `{}`},
		// Deliveries that are not offered.
		{tools.NameSend, sendArgs(child, "x", "now")},
		{tools.NameSend, sendArgs(child, "x", "later")},
		{tools.NameSend, sendArgs(child, "x", "")},
		// Refs of other sources, or ids that are none.
		{tools.NameSend, `{"ref":{"source":"claude","id":"` + child + `"},"text":"x","delivery":"queue"}`},
		{tools.NameInterrupt, `{"ref":{"source":"devtools","id":"../x"}}`},
	} {
		if _, _, err := w.run(c.name, c.args); !errors.Is(err, tools.ErrBadArguments) {
			t.Errorf("%s %.200s = %v, want ErrBadArguments", c.name, c.args, err)
		}
	}
	if sends, interrupts := f.got(); len(sends)+len(interrupts) != 0 {
		t.Fatalf("refused inputs reached the host: %+v, %+v", sends, interrupts)
	}
	// A text at the bound is taken.
	if _, _, err := w.run(tools.NameSend, sendArgs(child, strings.Repeat("x", 512<<10), "queue")); err != nil {
		t.Fatalf("a text of 512 KiB = %v", err)
	}
}

func TestASendOrInterruptWhoseAnswerIsLostSaysItsOutcomeIsUnknown(t *testing.T) {
	w := newSpawnWorld(t)
	child := store.NewID()
	f := newFakeHostOf(w, child, w.caller.Conversation, true, never)
	calls := []struct{ name, args, refused, unknown string }{
		{tools.NameSend, sendArgs(child, "more", "queue"), "did not take the message", "not known whether it took the message"},
		{tools.NameInterrupt, `{"ref":` + refArg(child) + `}`, "did not interrupt its turn", "not known whether it interrupted the turn"},
	}
	for _, take := range []string{takeRefuse, takeMute, takeClose} {
		f.setTake(take)
		for _, c := range calls {
			// The deadline stands for the tool's own, which a host that
			// keeps the request and does not answer outlasts.
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			_, _, err := w.runCtx(ctx, w.caller, c.name, c.args)
			cancel()
			switch {
			case err == nil:
				t.Fatalf("%s answered with %s succeeded", c.name, take)
			case take == takeRefuse && (!strings.Contains(err.Error(), c.refused) || strings.Contains(err.Error(), "not known")):
				t.Errorf("%s refused by its host = %v", c.name, err)
			case take != takeRefuse && (!strings.Contains(err.Error(), c.unknown) || !strings.Contains(err.Error(), "read conversation_status before trying again")):
				t.Errorf("%s whose answer was lost (%s) = %v", c.name, take, err)
			}
		}
	}
	// The host kept every one of them: an error never meant that it had not.
	if sends, interrupts := f.got(); len(sends) != 3 || len(interrupts) != 3 {
		t.Fatalf("the host kept %d sends and %d interrupts, want 3 of each", len(sends), len(interrupts))
	}
}

func TestTheSendDescriptionSaysItDoesNotAnswerAPendingQuestion(t *testing.T) {
	for _, s := range tools.Specs() {
		if s.Name != tools.NameSend {
			continue
		}
		// A model that reads "an answer" sends one to a question that only
		// the user can answer, and then waits for a turn that cannot start.
		if strings.Contains(s.Description, "an answer") || !strings.Contains(s.Description, "does not answer a pending_question") {
			t.Fatalf("the description of %s = %q", s.Name, s.Description)
		}
		return
	}
	t.Fatalf("no tool %s", tools.NameSend)
}
