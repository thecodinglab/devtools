package claude

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

func TestClaudesErrorCategoryPlacesAFailedTurn(t *testing.T) {
	for _, c := range []struct {
		frame string
		want  harness.ErrClass
	}{
		// as testdata/api-error.ndjson recorded it with 2.1.336
		{`{"error":"server_error","is_api_error_message":true,"api_error_status":529,"api_error_type":"overloaded_error"}`, harness.ErrOverloaded},
		{`{"error":"authentication_failed","is_api_error_message":true,"api_error_status":401}`, harness.ErrAuth},
		{`{"error":"rate_limit","is_api_error_message":true,"api_error_status":429}`, harness.ErrLimit},
		{`{"error":"billing_error","is_api_error_message":true,"api_error_status":400}`, harness.ErrLimit},
		{`{"error":"unknown","is_api_error_message":true,"api_error_status":403}`, harness.ErrAuth},
		{`{"error":"invalid_request","is_api_error_message":true,"api_error_status":400}`, harness.ErrOther},
		// a shape other than the recorded one tells nothing, and reads
		{`{"error":{"type":"x"},"is_api_error_message":true,"api_error_status":"529"}`, harness.ErrOther},
	} {
		var f assistantFrame
		if err := json.Unmarshal([]byte(c.frame), &f); err != nil {
			t.Fatalf("%s: %v", c.frame, err)
		}
		if got := f.class(); got != c.want {
			t.Errorf("%s: class %q, want %q", c.frame, got, c.want)
		}
	}
	var r apiRetryFrame
	json.Unmarshal([]byte(`{"attempt":1,"max_retries":2,"error_status":529,"error":"overloaded"}`), &r)
	if got := r.class(); got != harness.ErrOverloaded {
		t.Errorf("a retry of a 529 is %q", got)
	}
	// Without a category or a status, the words decide: an
	// invalid_request whose prompt does not fit is a context failure.
	tr := &turn{}
	if got := tr.failClass(resultFrame{}, "Prompt is too long"); got != harness.ErrContext {
		t.Errorf("a prompt too long is %q", got)
	}
	if got := tr.failClass(resultFrame{APIErrorStatus: json.RawMessage("429")}, "whatever"); got != harness.ErrLimit {
		t.Errorf("a result of status 429 is %q", got)
	}
}

func TestARateLimitEventIsReadWhateverItLeavesOut(t *testing.T) {
	for _, c := range []struct {
		frame string
		want  harness.Limit
		ok    bool
	}{
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1767279600,"rateLimitType":"five_hour","utilization":1.02}}`,
			harness.Limit{UsedPercent: 102, Window: 5 * time.Hour, ResetsAt: time.Unix(1767279600, 0).UTC(), Reached: true, Name: "five_hour"}, true},
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","rateLimitType":"seven_day"}}`,
			harness.Limit{Warning: true, Window: 7 * 24 * time.Hour, Name: "seven_day"}, true},
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","utilization":0.5,"rateLimitType":"later_window"}}`,
			harness.Limit{UsedPercent: 50, Name: "later_window"}, true},
		{`{"type":"rate_limit_event","rate_limit_info":{}}`, harness.Limit{}, true},
		{`{"type":"rate_limit_event"}`, harness.Limit{}, false},
	} {
		var f rateLimitFrame
		if err := json.Unmarshal([]byte(c.frame), &f); err != nil {
			t.Fatalf("%s: %v", c.frame, err)
		}
		got, ok := f.limit()
		if ok != c.ok || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v, %v", c.frame, got, ok, c.want, c.ok)
		}
	}
}

func TestTheWorstWindowOfTheRateLimitsIsTheLimit(t *testing.T) {
	at := time.Unix(1767279600, 0).UTC()
	five := harness.Limit{UsedPercent: 95, Reached: true, ResetsAt: at, Name: "five_hour"}
	week := harness.Limit{UsedPercent: 20, ResetsAt: at.Add(72 * time.Hour), Name: "seven_day"}
	// A window little used does not hide one that is reached.
	if got := worstLimit(map[string]harness.Limit{"five_hour": five, "seven_day": week}); got != five {
		t.Errorf("reached and low: %+v", got)
	}
	// Of two windows neither reached, a warning outranks a higher share
	// that is not yet high, and the higher share wins otherwise.
	warn := harness.Limit{Warning: true, Name: "seven_day_opus"}
	low := harness.Limit{UsedPercent: 60, Name: "five_hour"}
	if got := worstLimit(map[string]harness.Limit{"seven_day_opus": warn, "five_hour": low}); got != warn {
		t.Errorf("warning and 60%%: %+v", got)
	}
	if got := worstLimit(map[string]harness.Limit{"five_hour": low, "seven_day": week}); got != low {
		t.Errorf("60%% and 20%%: %+v", got)
	}
	// Of equals, the one that resets last holds back longest.
	a := harness.Limit{UsedPercent: 90, ResetsAt: at, Name: "five_hour"}
	b := harness.Limit{UsedPercent: 90, ResetsAt: at.Add(time.Hour), Name: "seven_day"}
	if got := worstLimit(map[string]harness.Limit{"five_hour": a, "seven_day": b}); got != b {
		t.Errorf("equals: %+v", got)
	}
}

func TestARateLimitEventOfAWindowLittleUsedDoesNotHideOneReached(t *testing.T) {
	s := startWire(t, testDriver())
	// claude tells each window in a frame of its own: the five hours are
	// used up, the week hardly, and then the five hours have reset (the
	// driver's clock is harness.FakeTime, 2026-01-01 00:00 UTC).
	five := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1767279600,"rateLimitType":"five_hour","utilization":1.0}}`
	week := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1767600000,"rateLimitType":"seven_day","utilization":0.2}}`
	fiveAgain := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1767297600,"rateLimitType":"five_hour","utilization":0.1}}`
	s.w.frame(five, week, fiveAgain)
	var got []harness.Limit
	for _, ev := range s.drain(200 * time.Millisecond) {
		if ev.Limit != nil {
			got = append(got, *ev.Limit)
		}
	}
	reached := harness.Limit{UsedPercent: 100, Window: 5 * time.Hour, ResetsAt: time.Unix(1767279600, 0).UTC(), Reached: true, Name: "five_hour"}
	weekly := harness.Limit{UsedPercent: 20, Window: 7 * 24 * time.Hour, ResetsAt: time.Unix(1767600000, 0).UTC(), Name: "seven_day"}
	// The week's frame changes nothing, and once the five hours have
	// reset the week is the most used.
	want := []harness.Limit{reached, weekly}
	if !slices.Equal(got, want) {
		t.Fatalf("the limits are %+v, want %+v", got, want)
	}
}

func TestARetryPlacesAFailedTurnOnlyWhenTheFailureDoesNot(t *testing.T) {
	// A request that failed for the network once and went on tells
	// nothing of a turn the usage limit ended later.
	tr := &turn{retryClass: harness.ErrNetwork}
	if got := tr.failClass(resultFrame{}, "You've hit your usage limit"); got != harness.ErrLimit {
		t.Errorf("a limit after a retry is %q", got)
	}
	if got := tr.failClass(resultFrame{APIErrorStatus: json.RawMessage("529")}, "whatever"); got != harness.ErrOverloaded {
		t.Errorf("a result of status 529 after a retry is %q", got)
	}
	// A failure that tells nothing of itself takes the retry's class.
	if got := tr.failClass(resultFrame{}, "whatever"); got != harness.ErrNetwork {
		t.Errorf("an unplaced failure after a retry is %q", got)
	}
}
