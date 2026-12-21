package codex

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

func TestCodexErrorInfoPlacesAFailedTurn(t *testing.T) {
	for raw, want := range map[string]harness.ErrClass{
		``:                        harness.ErrOther,
		`null`:                    harness.ErrOther,
		`"unauthorized"`:          harness.ErrAuth,
		`"usageLimitExceeded"`:    harness.ErrLimit,
		`"rateLimitExceeded"`:     harness.ErrLimit,
		`"serverOverloaded"`:      harness.ErrOverloaded,
		`"contextWindowExceeded"`: harness.ErrContext,
		`"sandboxError"`:          harness.ErrOther,
		`{"responseStreamDisconnected":{"httpStatusCode":null}}`:   harness.ErrNetwork,
		`{"httpConnectionFailed":{"httpStatusCode":429}}`:          harness.ErrLimit,
		`{"responseTooManyFailedAttempts":{"httpStatusCode":401}}`: harness.ErrAuth,
		`{"activeTurnNotSteerable":{"turnKind":"review"}}`:         harness.ErrOther,
		`{"a":{},"b":{}}`: harness.ErrOther,
	} {
		if got := errorInfoClass(json.RawMessage(raw)); got != want {
			t.Errorf("errorInfoClass(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestSparseRateLimitUpdatesMergeAndRepeatsAreDropped(t *testing.T) {
	s := &Session{}
	s.econd = sync.NewCond(&s.emu)
	win := func(used int, mins, at int64) *rateLimitWindow {
		return &rateLimitWindow{UsedPercent: used, WindowDurationMins: &mins, ResetsAt: &at}
	}
	id, reached := "codex", "rate_limit_reached"
	s.onRateLimits(rateLimitSnapshot{LimitID: &id, Primary: win(20, 300, 1767240000), Secondary: win(60, 10080, 1767830400)})
	s.onRateLimits(rateLimitSnapshot{LimitID: &id, Primary: win(20, 300, 1767240000), Secondary: win(60, 10080, 1767830400)}) // a repeat
	s.onRateLimits(rateLimitSnapshot{Primary: win(100, 300, 1767240000), RateLimitReachedType: &reached})                     // the secondary left out
	s.onRateLimits(rateLimitSnapshot{})                                                                                       // no window, and no change of the limit
	s.onRateLimits(rateLimitSnapshot{Primary: win(10, 300, 1767258000)})                                                      // the next window: no longer reached
	var got []harness.Limit
	for _, ev := range s.evq {
		got = append(got, *ev.Limit)
	}
	want := []harness.Limit{
		{UsedPercent: 60, Window: 7 * 24 * time.Hour, ResetsAt: time.Unix(1767830400, 0).UTC(), Name: "codex"},
		{UsedPercent: 100, Window: 5 * time.Hour, ResetsAt: time.Unix(1767240000, 0).UTC(), Reached: true, Name: "codex"},
		{UsedPercent: 60, Window: 7 * 24 * time.Hour, ResetsAt: time.Unix(1767830400, 0).UTC(), Name: "codex"},
	}
	if len(got) != len(want) {
		t.Fatalf("the limits emitted are %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("limit %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestTheFinalErrorPlacesAFailedTurnBeforeARetryBeforeIt(t *testing.T) {
	failed := func(note string) string {
		return fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":"failed","error":{"message":%q,"additionalDetails":null},"durationMs":1500}}}`,
			threadID, turnOne, note)
	}
	retry := `{"method":"error","params":{"threadId":"` + threadID + `","turnId":"` + turnOne + `","willRetry":true,` +
		`"error":{"message":"Reconnecting... 1/5","codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":null}},"additionalDetails":null}}}`
	for _, c := range []struct {
		note string
		want harness.ErrClass
	}{
		// The network failed once and the turn went on, until the usage
		// limit ended it: the limit's words are the failure's.
		{"You've hit your usage limit.", harness.ErrLimit},
		// A final error that tells nothing leaves the retry's class.
		{"something went wrong", harness.ErrNetwork},
	} {
		s, _ := startWire(t, testDriver(), harness.Options{})
		s.start("hello", turnOne)
		s.w.frame(turnStarted(turnOne), retry, failed(c.note))
		evs := s.until("the end of the turn", endedTurn)
		if end := evs[len(evs)-1].Turn; end.Status != harness.TurnFailed || end.Class != c.want {
			t.Errorf("%q: the turn ended %+v, want failed of class %q", c.note, end, c.want)
		}
	}
}
