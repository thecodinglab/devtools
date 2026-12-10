package aitest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

func TestTheEventsGoldenKeepsSeqAndDropsAt(t *testing.T) {
	cost := 0.5
	evs := []harness.Event{
		{Seq: 1, At: time.Now(), Kind: harness.KindTurn, Turn: &harness.Turn{ID: "t1", Ref: "u1", Phase: harness.TurnStarted}},
		{Seq: 2, At: time.Now(), Kind: harness.KindItem, Item: &harness.Item{ID: "m", Type: harness.ItemAgent, State: harness.ItemDone, Text: "<b> & </b>", Phase: harness.PhaseFinal}},
		{Seq: 3, At: time.Now(), Kind: harness.KindUsage, Usage: &harness.Usage{In: 1, Out: 2, CostUSD: &cost}},
	}
	got, err := EventsText(evs)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"seq":1,"kind":"turn","turn":{"id":"t1","ref":"u1","phase":"started"}}
{"seq":2,"kind":"item","item":{"id":"m","type":"agent","state":"done","text":"<b> & </b>","phase":"final"}}
{"seq":3,"kind":"usage","usage":{"in":1,"out":2,"cost_usd":0.5}}
`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "scenario.events.golden")
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	AssertEvents(t, path, evs)

	rec := &recorder{TB: t}
	evs[2].Usage.Out = 3
	AssertEvents(rec, path, evs)
	if msg := rec.messages(); !strings.Contains(msg, "line 3 differs") {
		t.Fatalf("a changed event: %q", msg)
	}
	rec = &recorder{TB: t}
	AssertEvents(rec, filepath.Join(dir, "missing.events.golden"), evs)
	if msg := rec.messages(); !strings.Contains(msg, "-update") {
		t.Fatalf("a missing golden does not say how to write it: %q", msg)
	}
}

func TestCollectReadsUntilTheSessionEnds(t *testing.T) {
	f := harness.NewFake(harness.SessionInfo{Harness: harness.Claude})
	f.Push(harness.Event{Status: &harness.Status{State: harness.StatusWorking}})
	f.Push(harness.Event{Status: &harness.Status{State: harness.StatusIdle}})
	f.End()
	if evs := Collect(t, f.Events(), 5*time.Second); len(evs) != 2 || evs[1].Seq != 2 {
		t.Fatalf("collected %+v", evs)
	}
}
