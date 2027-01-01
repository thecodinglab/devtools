package codex

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"devtools/internal/ai/harness"
)

func TestAMessageWithoutAnAnswerMayHaveBeenSentAndARefusedOneWasNot(t *testing.T) {
	type sent struct {
		ref harness.TurnRef
		err error
	}
	send := func(s *session, ctx context.Context) (message, chan sent) {
		ch := make(chan sent, 1)
		go func() {
			ref, err := s.Send(ctx, harness.Input{Text: "go"})
			ch <- sent{ref, err}
		}()
		return s.w.expect(methodTurnStart), ch
	}

	s, _ := startWire(t, testDriver(), harness.Options{})
	defer s.Close()
	m, ch := send(s, context.Background())
	s.w.frame(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"busy"}}`, m.ID))
	if r := <-ch; r.err == nil || errors.Is(r.err, harness.ErrMaybeSent) {
		t.Fatalf("refused: %v", r.err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Send(ended, harness.Input{Text: "go"}); err == nil || errors.Is(err, harness.ErrMaybeSent) {
		t.Fatalf("given up before anything was written: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, ch = send(s, ctx)
	cancel()
	if r := <-ch; !errors.Is(r.err, harness.ErrMaybeSent) || !errors.Is(r.err, context.Canceled) {
		t.Fatalf("given up while Codex has it: %v", r.err)
	}

	s, _ = startWire(t, testDriver(), harness.Options{})
	_, ch = send(s, context.Background())
	s.w.end(1)
	if r := <-ch; !errors.Is(r.err, harness.ErrMaybeSent) {
		t.Fatalf("Codex ended with it: %v", r.err)
	}
	if _, err := s.Send(context.Background(), harness.Input{Text: "go"}); !errors.Is(err, harness.ErrClosed) || errors.Is(err, harness.ErrMaybeSent) {
		t.Fatalf("after the end: %v", err)
	}
}

func TestAnAnswerForAnEarlierRequestOfTheSameIdIsRefused(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	defer s.Close()
	s.start("ask me", turnOne)
	s.w.frame(turnStarted(turnOne))
	ask := func() *harness.Request {
		s.w.frame(fmt.Sprintf(`{"method":"item/tool/requestUserInput","id":7,"params":{"threadId":%q,"turnId":%q,"itemId":"call_1","questions":[`+
			`{"id":"lang","header":"Language","question":"Which language?","isOther":true,"isSecret":false,"options":[]}],"isBlocking":true}}`, threadID, turnOne))
		evs := s.until("the question", func(ev harness.Event) bool { return ev.Request != nil })
		return evs[len(evs)-1].Request
	}
	first := ask()
	s.w.frame(`{"method":"serverRequest/resolved","params":{"threadId":"` + threadID + `","requestId":7}}`)
	second := ask()
	if first.Serial == 0 || second.Serial == first.Serial {
		t.Fatalf("the serials are %d and %d", first.Serial, second.Serial)
	}
	a := harness.Answer{Answers: map[string][]string{"lang": {"Go"}}, Serial: first.Serial}
	if err := s.Answer(context.Background(), "7", a); !errors.Is(err, harness.ErrNoRequest) {
		t.Fatalf("the answer to the first: %v", err)
	}
	a.Serial = second.Serial
	if err := s.Answer(context.Background(), "7", a); err != nil {
		t.Fatal(err)
	}
	if err := s.Answer(context.Background(), "7", a); !errors.Is(err, harness.ErrNoRequest) {
		t.Fatalf("the answer again: %v", err)
	}
}
