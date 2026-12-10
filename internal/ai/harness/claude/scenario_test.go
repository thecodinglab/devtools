package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

// The scenarios in testdata/*.ndjson are cut from the P0 recordings in
// testdata/p0; each file's header says from where and what was changed.
// A scenario is played to a session as the user would drive it: every >
// line the transcript expects from the client is produced by the Session
// call that writes it (a user message by Send, an interrupt by Interrupt,
// the answer to can_use_tool by Answer), and a note "# act queue" sends
// the next user message with Delivery queue at that point, which the
// driver must hold until the running turn's result. The events go to
// testdata/<scenario>.events.golden, written by go test -update and
// reviewed by hand.

func TestEveryScenarioReplaysToItsEventGolden(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "*.ndjson"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".ndjson")
		t.Run(name, func(t *testing.T) {
			events := playScenario(t, path)
			aitest.AssertEvents(t, filepath.Join("testdata", name+".events.golden"), events)
		})
	}
}

// playScenario plays a scenario to a session of the test driver and
// returns its events.
func playScenario(t *testing.T, path string) []harness.Event {
	t.Helper()
	tr, err := aitest.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := aitest.NewReplay(t, tr)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hs, err := testDriver().Start(ctx, r, harness.Options{Cwd: tr.Cwd})
	if err != nil {
		t.Fatal(err)
	}
	s := hs.(*Session)
	got := make(chan []harness.Event, 1)
	go func() { got <- aitest.Collect(t, s.Events(), 30*time.Second) }()

	held := map[int]bool{} // the > lines sent early with Delivery queue
	done := map[int]bool{}
	for {
		l, err := r.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if done[l.N] {
			// Written by the driver later, or already: wait for it.
			time.Sleep(time.Millisecond)
			continue
		}
		done[l.N] = true
		settle(t, s, tr, l.N)
		if !held[l.N] {
			act(t, ctx, s, l)
		}
		for _, n := range notesAfter(tr, l.N) {
			if n.Text != "act queue" {
				continue
			}
			next := nextClient(tr, n.N)
			if next == nil {
				t.Fatalf("%s:%d: no > line after the act", path, n.N)
			}
			held[next.N] = true
			if _, err := s.Send(ctx, harness.Input{Text: userText(t, next.Text), Delivery: harness.Queue}); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.Close()
	return <-got
}

// settle waits until the session has handled every harness line before
// the line numbered n, so that a call the test makes next lands after
// their events, as it would in a session where the user acts after
// seeing them.
func settle(t *testing.T, s *Session, tr *aitest.Transcript, n int) {
	t.Helper()
	want := int64(0)
	for _, l := range tr.Lines {
		if l.N >= n {
			break
		}
		if l.Kind == aitest.Harness {
			want++
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.handled.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("the session handled %d harness lines, want %d before line %d", s.handled.Load(), want, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// act makes the Session call that writes the client line l.
func act(t *testing.T, ctx context.Context, s *Session, l aitest.Line) {
	t.Helper()
	var f struct {
		Type     string `json:"type"`
		Priority string `json:"priority"`
		Request  struct {
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
		} `json:"request"`
		Response struct {
			RequestID string `json:"request_id"`
			Response  struct {
				UpdatedInput struct {
					Answers map[string]string `json:"answers"`
				} `json:"updatedInput"`
			} `json:"response"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(l.Text), &f); err != nil {
		t.Fatalf("line %d: %v", l.N, err)
	}
	var err error
	switch {
	case f.Type == "user":
		d := harness.Steer // written at once, whether a turn runs or not
		if f.Priority == "now" {
			d = harness.Now
		}
		_, err = s.Send(ctx, harness.Input{Text: userText(t, l.Text), Delivery: d})
	case f.Type == "control_request" && f.Request.Subtype == "initialize":
		// Start wrote it.
	case f.Type == "control_request" && f.Request.Subtype == "interrupt":
		err = s.Interrupt(ctx, false)
	case f.Type == "control_request" && f.Request.Subtype == "set_model":
		err = s.SetModel(ctx, f.Request.Model, "")
	case f.Type == "control_response":
		a := harness.Answer{Answers: map[string][]string{}}
		for q, label := range f.Response.Response.UpdatedInput.Answers {
			a.Answers[q] = []string{label}
		}
		err = s.Answer(ctx, f.Response.RequestID, a)
	default:
		t.Fatalf("line %d: no Session call writes %s", l.N, l.Text)
	}
	if err != nil {
		t.Fatalf("line %d: %v", l.N, err)
	}
}

// userText returns the text of a user message line.
func userText(t *testing.T, line string) string {
	t.Helper()
	var f struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &f); err != nil {
		t.Fatal(err)
	}
	return f.Message.Content
}

// notesAfter returns the notes between line n and the next client line.
func notesAfter(tr *aitest.Transcript, n int) []aitest.Line {
	var out []aitest.Line
	for _, l := range tr.Lines {
		if l.N <= n {
			continue
		}
		if l.Kind == aitest.Client {
			break
		}
		if l.Kind == aitest.Note {
			out = append(out, l)
		}
	}
	return out
}

// nextClient returns the first client line after line n.
func nextClient(tr *aitest.Transcript, n int) *aitest.Line {
	for i, l := range tr.Lines {
		if l.N > n && l.Kind == aitest.Client {
			return &tr.Lines[i]
		}
	}
	return nil
}
