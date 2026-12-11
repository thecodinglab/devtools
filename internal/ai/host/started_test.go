package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// toolPausedAtStart returns the recording of claude running Bash, Read,
// Edit and Write with a pause of d right after the Bash tool_use begins:
// the command item is running, its input still to come.
func toolPausedAtStart(t *testing.T, d time.Duration) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "harness", "claude", "testdata", "tools-bash-read-edit-write.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	paused := false
	for _, l := range strings.Split(string(raw), "\n") {
		out = append(out, l)
		if !paused && strings.Contains(l, `"content_block_start"`) && strings.Contains(l, `"name":"Bash"`) {
			out = append(out, `# {"pause":"`+d.String()+`"}`)
			paused = true
		}
	}
	if !paused {
		t.Fatal("the recording has no Bash tool_use to pause after")
	}
	path := filepath.Join(t.TempDir(), "tools-bash-read-edit-write.ndjson")
	if err := os.WriteFile(path, []byte(strings.Join(out, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The host stamps a running item with the time it first saw it running
// (Item.Started) and keeps it through the item's later snapshots, so that
// a view that attaches while the item runs, after a resume or from a
// parent's sidebar, counts the elapsed time from the item's start rather
// than from its own first sight of it. An item that has ended carries
// none: its Duration says how long it ran.
func TestARunningItemCarriesTheTimeTheHostFirstSawItRunning(t *testing.T) {
	var mu sync.Mutex
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := t0
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		mu.Lock()
		clock = clock.Add(d)
		mu.Unlock()
	}

	o, tr, _ := fakeHarness(t, harness.Claude, toolPausedAtStart(t, 1500*time.Millisecond), "")
	o.Now = now
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	if _, err := c.Send(context.Background(), harness.Input{Text: firstMessage(t, tr)}); err != nil {
		t.Fatal(err)
	}
	isCommand := func(ev conv.Event) bool {
		return ev.Harness != nil && ev.Harness.Item != nil && ev.Harness.Item.Type == harness.ItemCommand
	}
	first := next(t, sub, "the running command", isCommand).Harness.Item
	if first.State != harness.ItemRunning || !first.Started.Equal(t0) {
		t.Fatalf("the command first came %s, started %v, want running and started %v", first.State, first.Started, t0)
	}

	// Seven seconds later, while the recording pauses, a view attaches.
	advance(7 * time.Second)
	s := c.Snapshot()
	it, ok := s.Find(first.ID)
	if !ok || it.State != harness.ItemRunning || !it.Started.Equal(t0) {
		t.Fatalf("the snapshot a view attaching 7s later takes holds %+v (found %v), want it running and started %v", it, ok, t0)
	}

	// The later snapshots keep the start while the command runs; the one
	// that ends it carries none.
	for {
		it := next(t, sub, "the command's next snapshot", func(ev conv.Event) bool {
			return isCommand(ev) && ev.Harness.Item.ID == first.ID
		}).Harness.Item
		if it.State == harness.ItemRunning {
			if !it.Started.Equal(t0) {
				t.Fatalf("a later running snapshot says it started %v, want %v", it.Started, t0)
			}
			continue
		}
		if !it.Started.IsZero() {
			t.Fatalf("the command ended %s with a start of %v", it.State, it.Started)
		}
		break
	}
	next(t, sub, "the turn's end", turnEnded)
	s = c.Snapshot()
	if it, _ := s.Find(first.ID); !it.Started.IsZero() {
		t.Fatalf("the snapshot of the ended command holds a start of %v", it.Started)
	}
}
