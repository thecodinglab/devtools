package aitest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/testkit/golden"
)

// EventsText is the golden form of events: one JSON object per line, in
// the order given, with Seq kept and At dropped, since only At depends on
// when the test ran. Keys come in the order of the Go structs.
func EventsText(events []harness.Event) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, ev := range events {
		ev.At = time.Time{}
		if err := enc.Encode(ev); err != nil {
			return "", err
		}
	}
	return buf.String(), nil
}

// AssertEvents compares events with the golden file at path, relative to
// the directory of the package under test, such as
// "testdata/handshake.events.golden" (section 4 of the plan). Under
// "go test -update" it writes the file instead.
func AssertEvents(t testing.TB, path string, events []harness.Event) {
	t.Helper()
	got, err := EventsText(events)
	if err != nil {
		t.Errorf("events golden %s: %v", path, err)
		return
	}
	if golden.Updating() {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Errorf("events golden %s: %v", path, err)
			return
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Errorf("events golden %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("events golden %s: %v (run go test -update to write it); got:\n%s", path, err, got)
		return
	}
	if msg, ok := golden.Diff(string(want), got); !ok {
		t.Errorf("events golden %s: %s", path, msg)
	}
}

// Collect reads every event of a session until its channel closes, or
// until timeout, which fails the test.
func Collect(t testing.TB, events <-chan harness.Event, timeout time.Duration) []harness.Event {
	t.Helper()
	var out []harness.Event
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-deadline:
			t.Errorf("aitest: the events did not end within %v; %d so far", timeout, len(out))
			return out
		}
	}
}
