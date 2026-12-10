package harness

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTheEmitterNumbersEventsAndTurnsABadOneIntoANotice(t *testing.T) {
	at := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	e := NewEmitter(func() time.Time { return at })
	e.Emit(Event{Usage: &Usage{In: 1, Out: 2}})
	e.Emit(Event{}) // no payload
	e.Emit(Event{Kind: KindItem, Turn: &Turn{ID: "t"}})
	own := at.Add(time.Hour)
	e.Emit(Event{At: own, Resolved: &Resolved{ID: "r"}})
	e.Close()
	e.Close()
	if e.Emit(Event{Resolved: &Resolved{ID: "late"}}) {
		t.Fatal("Emit after Close delivered")
	}
	var got []Event
	for ev := range e.Events() {
		got = append(got, ev)
	}
	if len(got) != 4 {
		t.Fatalf("got %d events: %+v", len(got), got)
	}
	for i, ev := range got {
		if ev.Seq != uint64(i+1) {
			t.Errorf("event %d has seq %d", i, ev.Seq)
		}
	}
	if got[0].Kind != KindUsage || !got[0].At.Equal(at) {
		t.Errorf("first event %+v", got[0])
	}
	for _, i := range []int{1, 2} {
		if got[i].Kind != KindNotice || got[i].Notice.Code != NoticeInvalidEvent || got[i].Notice.Level != NoticeError {
			t.Errorf("event %d is %+v, want an invalid_event notice", i, got[i])
		}
	}
	if !got[3].At.Equal(own) {
		t.Errorf("an event's own time was replaced: %v", got[3].At)
	}
}

func TestCloseUnblocksAnEmitWaitingOnAFullBuffer(t *testing.T) {
	e := NewEmitter(nil)
	for range EventBuffer {
		e.Emit(Event{Status: &Status{State: StatusWorking}})
	}
	done := make(chan bool)
	go func() { done <- e.Emit(Event{Status: &Status{State: StatusIdle}}) }()
	select {
	case <-done:
		t.Fatal("Emit did not wait on a full buffer")
	case <-time.After(20 * time.Millisecond):
	}
	e.Close()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("the blocked Emit reports delivery after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not unblock Emit")
	}
	n := 0
	for range e.Events() {
		n++
	}
	if n != EventBuffer {
		t.Fatalf("%d events left in the buffer, want %d", n, EventBuffer)
	}
}

func TestTheJSONOfAnEventNamesItsKindAndOnlyItsPayload(t *testing.T) {
	cost := 0.0072
	ev := Event{Seq: 7, Kind: KindUsage, Usage: &Usage{In: 12, CachedIn: 3, Out: 5, ContextMax: 200000, CostUSD: &cost}}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"seq":7,"kind":"usage","usage":{"in":12,"cached_in":3,"out":5,"context_max":200000,"cost_usd":0.0072}}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
	var back Event
	if err := json.Unmarshal(b, &back); err != nil || back.Usage == nil || *back.Usage.CostUSD != cost || back.Check() != nil {
		t.Fatalf("the event does not read back: %+v, %v", back, err)
	}
	if err := (Event{Kind: KindTurn, Item: &Item{}}).Check(); err == nil || !strings.Contains(err.Error(), "item") {
		t.Fatalf("Check of a mismatched kind: %v", err)
	}
}

func TestCountingIDsHaveTheFormOfTheRecordingsAndRandomOnesAreVersion4(t *testing.T) {
	ids := CountingIDs(1)
	if a, b := ids(), ids(); a != "00000000-0000-4000-8000-000000000001" || b != "00000000-0000-4000-8000-000000000002" {
		t.Fatalf("counting ids %s %s", a, b)
	}
	r := RandomIDs()
	a, b := r(), r()
	if a == b || len(a) != 36 || a[14] != '4' || !strings.ContainsRune("89ab", rune(a[19])) {
		t.Fatalf("random ids %s %s", a, b)
	}
}

func TestOnlyTheTwoHarnessesAreNames(t *testing.T) {
	if !Claude.Valid() || !Codex.Valid() || Name("gemini").Valid() || Name("").Valid() {
		t.Fatal("Valid does not hold exactly claude and codex")
	}
	for _, d := range []Delivery{Queue, Steer, Now} {
		if !d.Valid() {
			t.Errorf("%q is not a valid delivery", d)
		}
	}
	if Delivery("next").Valid() {
		t.Error("next is a valid delivery")
	}
}
