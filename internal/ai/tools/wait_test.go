package tools_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/tools"
)

// waitFor runs conversation_wait with the arguments, failing the test on
// an error, and returns the result's value, its conversations, its text
// and how long the call took.
func (w *spawnWorld) waitFor(args string) (map[string]any, []map[string]any, string, time.Duration) {
	w.t.Helper()
	began := time.Now()
	v, res, err := w.run(tools.NameWait, args)
	if err != nil {
		w.t.Fatalf("conversation_wait %s: %v", args, err)
	}
	var convs []map[string]any
	list, _ := v["conversations"].([]any)
	for _, c := range list {
		m, _ := c.(map[string]any)
		convs = append(convs, m)
	}
	return v, convs, res.Text, time.Since(began)
}

// waitArgs are the arguments of a wait for the conversations, the turn
// when not "", until, and the timeout in seconds.
func waitArgs(ids []string, turn, until string, timeout int) string {
	var refs []string
	for _, id := range ids {
		refs = append(refs, refArg(id))
	}
	args := `{"refs":[` + strings.Join(refs, ",") + `]`
	if turn != "" {
		args += `,"turn":"` + turn + `"`
	}
	return args + `,"until":"` + until + `","timeout_s":` + strconv.Itoa(timeout) + `}`
}

func TestWaitReturnsThatTurnsAnswerNotThePreviousOne(t *testing.T) {
	w := newSpawnWorld(t)
	child := w.spawn("reply 0 the first answer")
	_, convs, _, _ := w.waitFor(waitArgs([]string{child.id}, "", "done", 30))
	if len(convs) != 1 || convs[0]["status"] != "idle" || convs[0]["final_message"] != "the first answer" || convs[0]["turn"] != child.turn {
		t.Fatalf("the wait for the spawn's turn returned %v", convs)
	}

	// A second turn: its wait returns its own answer once it has one, never
	// the first turn's, which the conversation holds as its latest until
	// then.
	second := w.send(child.id, "reply 500 the second answer")
	v, convs, text, took := w.waitFor(waitArgs([]string{child.id}, string(second), "done", 30))
	if len(convs) != 1 || convs[0]["status"] != "idle" || convs[0]["final_message"] != "the second answer" || convs[0]["turn"] != string(second) {
		t.Fatalf("the wait for the second turn returned %v", convs)
	}
	if v["timed_out"] != false || v["until"] != "done" || v["machine"] != "box-1" || v["untrusted"] != true || convs[0]["machine"] != "box-1" {
		t.Fatalf("the wait returned %v", v)
	}
	if took < 300*time.Millisecond {
		t.Errorf("the wait returned after %v, before the second turn could have ended", took)
	}
	if !strings.Contains(text, "untrusted") || !strings.Contains(text, "the second answer") {
		t.Errorf("the wait's text is not the fenced answer:\n%s", text)
	}
	// Without a turn the wait still answers for the spawn's.
	if _, convs, _, _ = w.waitFor(waitArgs([]string{child.id}, "", "done", 30)); convs[0]["final_message"] != "the first answer" {
		t.Fatalf("the wait without a turn returned %v", convs)
	}
}

func TestWaitUntilAnyReturnsAtTheFirstDoneRef(t *testing.T) {
	w := newSpawnWorld(t)
	holding := w.spawn("hold")
	quick := w.spawn("reply 500 quick")
	v, convs, _, took := w.waitFor(waitArgs([]string{holding.id, quick.id}, "", "any", 60))
	if v["timed_out"] != false || len(convs) != 2 {
		t.Fatalf("the wait until any returned %v", v)
	}
	if convs[0]["ref"].(map[string]any)["id"] != holding.id || convs[0]["status"] != "working" {
		t.Errorf("the holding conversation is reported %v", convs[0])
	}
	if convs[1]["ref"].(map[string]any)["id"] != quick.id || convs[1]["status"] != "idle" || convs[1]["final_message"] != "quick" {
		t.Errorf("the quick conversation is reported %v", convs[1])
	}
	if took > 20*time.Second {
		t.Errorf("the wait until any took %v", took)
	}
	// Until done, the same wait runs to its timeout.
	v, convs, _, _ = w.waitFor(waitArgs([]string{holding.id, quick.id}, "", "done", 1))
	if v["timed_out"] != true || convs[0]["status"] != "working" || convs[1]["status"] != "idle" {
		t.Fatalf("the wait until done returned %v", v)
	}
}

func TestWaitUntilNeedsYouReturnsWhenTheChildAsks(t *testing.T) {
	w := newSpawnWorld(t)
	child := w.spawn("ask 500 Which parser, the old one or the new one?")
	v, convs, text, _ := w.waitFor(waitArgs([]string{child.id}, "", "needs_you", 60))
	if v["timed_out"] != false || len(convs) != 1 || convs[0]["status"] != "needs_you" {
		t.Fatalf("the wait until needs_you returned %v", v)
	}
	q, _ := convs[0]["pending_question"].(map[string]any)
	qs, _ := q["questions"].([]any)
	if q["kind"] != "question" || len(qs) != 1 || qs[0].(map[string]any)["text"] != "Which parser, the old one or the new one?" {
		t.Fatalf("the pending question is %v", convs[0]["pending_question"])
	}
	if !strings.Contains(text, "untrusted") {
		t.Errorf("the question is not fenced as untrusted:\n%s", text)
	}
	// Until done, a conversation that asks is not done.
	if v, convs, _, _ = w.waitFor(waitArgs([]string{child.id}, "", "done", 1)); v["timed_out"] != true || convs[0]["status"] != "needs_you" {
		t.Fatalf("the wait until done of a conversation that asks returned %v", v)
	}
}

func TestWaitReportsWorkingAtItsTimeout(t *testing.T) {
	w := newSpawnWorld(t)
	child := w.spawn("hold")
	v, convs, text, took := w.waitFor(waitArgs([]string{child.id}, "", "done", 1))
	if v["timed_out"] != true || len(convs) != 1 || convs[0]["status"] != "working" || convs[0]["turn"] != child.turn || convs[0]["live"] != true {
		t.Fatalf("the wait at its timeout returned %v", v)
	}
	if took < time.Second || took > 10*time.Second {
		t.Errorf("a wait of 1s returned after %v", took)
	}
	if !strings.Contains(text, "call again") {
		t.Errorf("the text of a wait that timed out does not say to call again:\n%s", text)
	}
}

func TestCancellingAWaitClosesItsWatchers(t *testing.T) {
	// The children end after 2s with nothing to do and nothing attached.
	w := newSpawnWorld(t, childIdleVar+"=2000")
	holding := w.spawn("hold")
	done := w.spawn("reply 0 done")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, _, err := w.runCtx(ctx, w.caller, tools.NameWait, waitArgs([]string{holding.id, done.id}, "", "done", 600))
		ended <- err
	}()
	// The wait keeps the child whose turn has ended from its idle end: it
	// is attached.
	time.Sleep(3500 * time.Millisecond)
	if !w.live(done.id) {
		t.Fatal("the child whose turn ended was not kept running by the wait attached to it")
	}
	select {
	case err := <-ended:
		t.Fatalf("the wait returned before it was cancelled: %v", err)
	default:
	}
	cancelled := time.Now()
	cancel()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled wait returned %v", err)
		}
		if took := time.Since(cancelled); took > 2*time.Second {
			t.Errorf("the cancelled wait returned %v after it was cancelled", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled wait did not return")
	}
	// Its watchers are gone with it: the idle child ends, the holding one
	// goes on.
	deadline := time.Now().Add(10 * time.Second)
	for w.live(done.id) {
		if time.Now().After(deadline) {
			t.Fatal("the idle child still runs 10s after the wait was cancelled: a watcher stayed attached")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !w.live(holding.id) {
		t.Fatal("the child whose turn runs ended")
	}
}
