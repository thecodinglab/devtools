package phone

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// The server looks at its panes every few seconds. Until then the pane of a
// conversation that has just ended counts as running it, and ai.open starts
// nothing.
func TestAConversationThatHasJustEndedIsStartedOnceTheServerSeesIt(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	r.startIn = 2 * time.Second
	cwd := filepath.Join(r.home, "work")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	id := store.NewID()
	r.record(id, cwd, nil)
	s := r.server(proto.CapStateGet, proto.CapAIOpen)
	s.set(func(snap *proto.Snapshot) {
		snap.Panes = []proto.Pane{{ID: "p1", State: proto.PaneRunning, Program: "-zsh"}, {ID: "p2", State: proto.PaneRunning, Program: "-zsh"}}
	})
	seen := time.Now().Add(700 * time.Millisecond)
	starts := 0
	s.open = func(proto.AIOpen) (proto.AIOpenResult, error) {
		if time.Now().Before(seen) {
			return proto.AIOpenResult{Pane: "p1"}, nil
		}
		if starts++; starts == 1 {
			r.host(id, nil, nil)
		}
		return proto.AIOpenResult{Pane: "p2", Started: true}, nil
	}
	var got phonewire.AIStartReply
	if _, err := r.ask(dev, phonewire.AIStart{Conversation: id}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Started || got.Pane != "p2" || starts != 1 {
		t.Errorf("%+v after %d starts, want it started once, in p2", got, starts)
	}
}
