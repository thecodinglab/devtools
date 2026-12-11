package harness

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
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

func TestBoundImagePathsKeepsTheFirstPathsCut(t *testing.T) {
	paths := []string{"", "/a.png"}
	for range MaxImages + 2 {
		paths = append(paths, "/"+strings.Repeat("é", MaxImagePath))
	}
	got := BoundImagePaths(paths)
	if len(got) != MaxImages || got[0] != "/a.png" {
		t.Fatalf("BoundImagePaths kept %d paths, the first %q", len(got), got[0])
	}
	for _, p := range got[1:] {
		if len(p) > MaxImagePath || !utf8.ValidString(p) {
			t.Fatalf("a path of %d bytes, valid %t", len(p), utf8.ValidString(p))
		}
	}
	if BoundImagePaths([]string{""}) != nil || ImagePaths(nil) != nil {
		t.Fatal("no paths are not nil")
	}
	if got := ImagePaths([]Image{{Path: "/x.png", Data: []byte("x")}}); len(got) != 1 || got[0] != "/x.png" {
		t.Fatalf("ImagePaths = %q", got)
	}
}
