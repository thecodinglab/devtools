package harness

import (
	"reflect"
	"testing"
)

func TestItemsStillRunningAtTheEndOfATurnBecomeInterrupted(t *testing.T) {
	var s Items
	s.Put(Item{ID: "u", Type: ItemUser, State: ItemDone, Text: "go"})
	s.Put(Item{ID: "cmd", Type: ItemCommand, State: ItemRunning, Command: "sleep 9"})
	s.Put(Item{ID: "mcp", Type: ItemMCP, State: ItemRunning, Tool: "probe"})
	s.Put(Item{ID: "msg", Type: ItemAgent, State: ItemRunning, Text: "Wor"})
	// Later snapshots replace earlier ones and keep the first position.
	s.Put(Item{ID: "msg", Type: ItemAgent, State: ItemRunning, Text: "Working"})
	s.Put(Item{ID: "mcp", Type: ItemMCP, State: ItemFailed, Tool: "probe", Err: "timed out"})

	if it, ok := s.Get("msg"); !ok || it.Text != "Working" {
		t.Fatalf("Get(msg) = %+v, %v", it, ok)
	}
	got := s.EndTurn()
	want := []Item{
		{ID: "cmd", Type: ItemCommand, State: ItemInterrupted, Command: "sleep 9"},
		{ID: "msg", Type: ItemAgent, State: ItemInterrupted, Text: "Working"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EndTurn closed\n %+v\nwant\n %+v", got, want)
	}
	if _, ok := s.Get("cmd"); ok {
		t.Fatal("the items of the ended turn are still held")
	}
	if left := s.EndTurn(); len(left) != 0 {
		t.Fatalf("a second end of turn closed %+v", left)
	}

	// The pure form leaves its input alone.
	in := []Item{{ID: "a", State: ItemRunning}, {ID: "b", State: ItemDone}}
	out := CloseRunningItems(in)
	if len(out) != 1 || out[0].ID != "a" || out[0].State != ItemInterrupted || in[0].State != ItemRunning {
		t.Fatalf("CloseRunningItems(%+v) = %+v", in, out)
	}
}
