package claude

import (
	"context"
	"errors"
	"testing"

	"devtools/internal/ai/harness"
)

func TestAMessageWhoseWriteFailedMayHaveBeenSentAndOneNotWrittenWasNot(t *testing.T) {
	s := startWire(t, testDriver())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Send(ctx, harness.Input{Text: "go"}); err == nil || errors.Is(err, harness.ErrMaybeSent) {
		t.Fatalf("given up before anything was written: %v", err)
	}
	if _, err := s.Send(context.Background(), harness.Input{}); err == nil || errors.Is(err, harness.ErrMaybeSent) {
		t.Fatalf("an empty message: %v", err)
	}
	// Claude no longer reads its input, and has not ended yet.
	s.w.CloseWrite()
	if _, err := s.Send(context.Background(), harness.Input{Text: "go"}); !errors.Is(err, harness.ErrMaybeSent) {
		t.Fatalf("a write that failed: %v", err)
	}
}

func TestAnAnswerForAnEarlierRequestOfTheSameIdIsRefused(t *testing.T) {
	s := startWire(t, testDriver())
	s.send("ask me", harness.Queue)
	ask := func() *harness.Request {
		s.w.frame(askFrame)
		evs := s.until("the question", func(ev harness.Event) bool { return ev.Request != nil })
		return evs[len(evs)-1].Request
	}
	first := ask()
	s.w.frame(`{"type":"control_cancel_request","request_id":"q-1"}`)
	second := ask()
	if first.Serial == 0 || second.Serial == first.Serial {
		t.Fatalf("the serials are %d and %d", first.Serial, second.Serial)
	}
	if err := s.Answer(context.Background(), "q-1", harness.Answer{Serial: first.Serial}); !errors.Is(err, harness.ErrNoRequest) {
		t.Fatalf("the answer to the first: %v", err)
	}
	if err := s.Answer(context.Background(), "q-1", harness.Answer{Serial: second.Serial}); err != nil {
		t.Fatal(err)
	}
	if err := s.Answer(context.Background(), "q-1", harness.Answer{Serial: second.Serial}); !errors.Is(err, harness.ErrNoRequest) {
		t.Fatalf("the answer again: %v", err)
	}
}
