package cli

import (
	"errors"
	"io"
	"os"
	"testing"

	"devtools/internal/ui"
)

func TestAViewInAPaneOfAHostElsewhereNamesItsConversationForTheServer(t *testing.T) {
	w := newAIWorld(t)
	h, _ := aiHostOnFakeClaude(t, w, nil)
	path := w.state.ViewPath(os.Getpid())
	var seen error
	look := func(typing io.Writer, shows func(string) bool) {
		_, seen = os.Lstat(path)
		quitView(typing, shows)
	}
	scriptView(t, ui.AI("placeholder"), look)

	t.Setenv("DEVTOOLS_PANE", "")
	if r := runCommand("ai", "resume", h.ID()); r.code != 0 || !errors.Is(seen, os.ErrNotExist) {
		t.Fatalf("outside a pane: %d, %s; the file: %v", r.code, r.stderr, seen)
	}
	t.Setenv("DEVTOOLS_PANE", "p1")
	if r := runCommand("ai", "resume", h.ID()); r.code != 0 || seen != nil {
		t.Fatalf("in a pane: %d, %s; the file: %v", r.code, r.stderr, seen)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("after the view: %v", err)
	}
}
