package tools_test

import (
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/tools"
)

// status runs conversation_status with the arguments, failing the test on
// an error, and returns the result's value and how long the call took.
func (w *spawnWorld) status(args string) (map[string]any, tools.Result, time.Duration) {
	w.t.Helper()
	began := time.Now()
	v, res, err := w.run(tools.NameStatus, args)
	if err != nil {
		w.t.Fatalf("conversation_status %s: %v", args, err)
	}
	return v, res, time.Since(began)
}

// waitStatus polls conversation_status with the arguments until its
// status is want, for at most ten seconds, and returns the last value.
func (w *spawnWorld) waitStatus(args, want string) map[string]any {
	w.t.Helper()
	var v map[string]any
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if v, _, _ = w.status(args); v["status"] == want {
			return v
		}
	}
	w.t.Fatalf("conversation_status %s stayed %v, want %s", args, v, want)
	return nil
}

func TestStatusNeverBlocksAndAnswersForTheTurnItIsGiven(t *testing.T) {
	w := newSpawnWorld(t)
	child := w.spawn("reply 1000 the parser is fixed")
	ref := refArg(child.id)

	// While the spawn's turn runs, the status says so at once.
	v, res, took := w.status(`{"ref":` + ref + `}`)
	if v["status"] != "working" || v["turn"] != child.turn || v["live"] != true || v["machine"] != "box-1" || v["untrusted"] != true {
		t.Fatalf("the status of the running turn is %v", v)
	}
	if took > 2*time.Second {
		t.Errorf("the status of a running turn took %v: it must not wait for the turn", took)
	}
	if !strings.Contains(res.Text, "untrusted") || !strings.Contains(res.Text, "```json\n") {
		t.Errorf("the status's text is not fenced as untrusted:\n%s", res.Text)
	}

	// Once it ended: its final message and usage.
	v = w.waitStatus(`{"ref":`+ref+`}`, "idle")
	usage, _ := v["usage"].(map[string]any)
	if v["final_message"] != "the parser is fixed" || v["turn_status"] != "ok" || usage["in"] != float64(120) {
		t.Fatalf("the status of the ended turn is %v", v)
	}

	// A second turn, which holds: asked for, it is working, at once; the
	// status without a turn still answers for the spawn's turn.
	second := w.send(child.id, "hold")
	v, _, took = w.status(`{"ref":` + ref + `,"turn":"` + string(second) + `"}`)
	if v["status"] != "working" || v["turn"] != string(second) || v["final_message"] != nil {
		t.Fatalf("the status of the second turn is %v", v)
	}
	if took > 2*time.Second {
		t.Errorf("the status of the second turn took %v", took)
	}
	if v, _, _ = w.status(`{"ref":` + ref + `}`); v["turn"] != child.turn || v["final_message"] != "the parser is fixed" {
		t.Fatalf("the status without a turn is %v, want the spawn's turn", v)
	}
	// A turn the conversation does not know is unknown, not another's.
	if v, _, _ = w.status(`{"ref":` + ref + `,"turn":"turn-99"}`); v["status"] != "unknown" || v["final_message"] != nil {
		t.Fatalf("the status of an unknown turn is %v", v)
	}

	// With its host gone the record answers: ended, not live.
	w.end(child.id)
	v, _, _ = w.status(`{"ref":` + ref + `}`)
	if v["status"] != "ended" || v["live"] != false || v["machine"] != "box-1" {
		t.Fatalf("the status of an ended conversation is %v", v)
	}
}

func TestAnEndedChildAnswersForItsLastTurnFromItsRecord(t *testing.T) {
	w := newSpawnWorld(t)
	child := w.spawn("reply 0 done and dusted")
	ref := refArg(child.id)
	w.waitStatus(`{"ref":`+ref+`}`, "idle")
	w.end(child.id)
	v, _, _ := w.status(`{"ref":` + ref + `}`)
	if v["status"] != "ended" || v["live"] != false || v["turn"] != child.turn || v["turn_status"] != "ok" ||
		v["final_message"] != "done and dusted" {
		t.Fatalf("the status of the ended child is %v", v)
	}
	// Another turn than the last is not answered with the last one's
	// outcome.
	if v, _, _ = w.status(`{"ref":` + ref + `,"turn":"turn-7"}`); v["status"] != "ended" || v["final_message"] != nil || v["note"] == nil {
		t.Fatalf("the status of another turn of the ended child is %v", v)
	}
}
