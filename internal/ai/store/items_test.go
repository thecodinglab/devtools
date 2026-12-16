package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

func item(n int, text string) harness.Item {
	return harness.Item{ID: fmt.Sprintf("i%05d", n), Type: harness.ItemAgent, State: harness.ItemDone, Text: text}
}

func TestTheItemLogIsReadBackBounded(t *testing.T) {
	d := testDir(t)
	id := NewID()
	l, err := d.OpenItemLog(id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// 400 items of about 1 KiB, then one item again with a later
	// snapshot, then one item far larger than a line may be.
	for n := range 400 {
		if err := l.Append(Entry{Segment: n / 200, At: at, Item: item(n, strings.Repeat("x", 1000))}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Append(Entry{At: at, Item: item(390, "again")}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{At: at, Item: item(400, strings.Repeat("y", 3*MaxItemLine))}); err != nil {
		t.Fatal(err)
	}
	// A line a host was writing when it died.
	l.f.Write([]byte(`{"segment":0,"item":{"id":"cut`))
	l.Close()

	fi, err := os.Stat(d.ItemsPath(id))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the item log: %v %v", fi.Mode(), err)
	}

	all, err := d.ReadItems(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 401 || all[0].Item.ID != "i00000" || all[0].Segment != 0 || all[200].Segment != 1 {
		t.Fatalf("ReadItems read %d entries, first %+v", len(all), all[0].Item.ID)
	}
	if last := all[len(all)-1]; last.Item.ID != "i00400" || !last.Cut || len(last.Item.Text) >= MaxItemLine {
		t.Fatalf("the large item was logged with %d bytes, cut %v", len(last.Item.Text), last.Cut)
	}
	if again := all[len(all)-2]; again.Item.ID != "i00390" || again.Item.Text != "again" {
		t.Fatalf("an item logged twice reads back as %+v, want its last entry, in its place", again.Item)
	}

	// A window of 1.1 MiB holds the large item and some of the 1 KiB
	// ones; the first line of the window is cut and dropped.
	window := int64(MaxItemLine + 100<<10)
	some, err := d.ReadItems(id, window)
	if err != nil {
		t.Fatal(err)
	}
	if len(some) == 0 || len(some) > 110 || some[len(some)-1].Item.ID != "i00400" {
		t.Fatalf("a window of %d bytes read %d entries", window, len(some))
	}
	for _, e := range some {
		if e.Item.ID == "i00000" {
			t.Fatal("the window read the start of the log")
		}
	}

	if none, err := d.ReadItems(NewID(), 0); err != nil || len(none) != 0 {
		t.Fatalf("the log of a conversation without one: %v, %v", none, err)
	}
}

func TestTheItemLogStopsAtItsBound(t *testing.T) {
	d := testDir(t)
	l, err := d.OpenItemLog(NewID())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.max = 3000
	var full error
	for n := range 10 {
		if err := l.Append(Entry{Item: item(n, strings.Repeat("z", 500))}); err != nil {
			full = err
			break
		}
	}
	if !errors.Is(full, ErrLogFull) || l.size > 3000 {
		t.Fatalf("the log grew to %d bytes and Append said %v", l.size, full)
	}
}

func TestAnItemLogReopenedAfterATornLineKeepsTheNextEntry(t *testing.T) {
	d := testDir(t)
	id := NewID()
	l, err := d.OpenItemLog(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{Item: item(1, "before")}); err != nil {
		t.Fatal(err)
	}
	// The host died while it wrote this line.
	l.f.Write([]byte(`{"segment":0,"item":{"id":"cut`))
	l.Close()

	// The next host of the conversation opens the log and appends.
	l, err = d.OpenItemLog(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{Segment: 1, Item: item(2, "after")}); err != nil {
		t.Fatal(err)
	}
	l.Close()

	all, err := d.ReadItems(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range all {
		ids = append(ids, e.Item.ID)
	}
	if strings.Join(ids, " ") != "i00001 i00002" {
		t.Fatalf("the log reads back as %v, want the entry before the torn line and the one after it", ids)
	}

	// A log that ends whole is not touched by a reopen.
	fi, _ := os.Stat(d.ItemsPath(id))
	l, err = d.OpenItemLog(id)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if fi2, _ := os.Stat(d.ItemsPath(id)); fi2.Size() != fi.Size() {
		t.Fatalf("reopening a whole log took it from %d to %d bytes", fi.Size(), fi2.Size())
	}
}

func TestScanItemsReadsTheWholeLogOneBoundedLineAtATime(t *testing.T) {
	d := testDir(t)
	id := NewID()
	l, err := d.OpenItemLog(id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Twenty entries of most of a line each, more than the window of
	// ReadItems, an item logged again, then lines Append never writes:
	// one that does not parse, one longer than a line may be, and a last
	// one a host was writing when it died.
	for n := range 20 {
		if err := l.Append(Entry{Segment: n / 10, At: at, Item: item(n, strings.Repeat("x", MaxItemLine-1000))}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Append(Entry{Segment: 1, At: at, Item: item(3, "again")}); err != nil {
		t.Fatal(err)
	}
	l.f.Write([]byte("not json\n"))
	l.f.Write([]byte(`{"segment":1,"item":{"id":"long","text":"` + strings.Repeat("z", MaxItemLine) + "\"}}\n"))
	if err := l.Append(Entry{Segment: 1, At: at, Item: item(20, "after the long line")}); err != nil {
		t.Fatal(err)
	}
	l.f.Write([]byte(`{"segment":1,"item":{"id":"torn`))
	l.Close()

	var ids []string
	if err := d.ScanItems(id, func(e Entry) {
		if e.Item.ID == "i00000" && (e.Segment != 0 || len(e.Item.Text) != MaxItemLine-1000) {
			t.Errorf("the first entry is %d bytes in segment %d", len(e.Item.Text), e.Segment)
		}
		ids = append(ids, e.Item.ID)
	}); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 22 || ids[0] != "i00000" || ids[19] != "i00019" || ids[20] != "i00003" || ids[21] != "i00020" {
		t.Fatalf("ScanItems read %d entries: %q", len(ids), ids)
	}
	if err := d.ScanItems(NewID(), func(Entry) { t.Fatal("an entry of a log that does not exist") }); err != nil {
		t.Fatal(err)
	}
}

func TestCutItemsKeepsOnlyTheItemsKept(t *testing.T) {
	d := testDir(t)
	src, dst := NewID(), NewID()
	l, err := d.OpenItemLog(src)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, e := range []Entry{
		{Segment: 0, Item: item(1, "one")},
		{Segment: 0, Item: item(2, "agent, running")},
		{Segment: 1, Item: item(3, "the cut")},
		{Segment: 1, Item: item(4, "after")},
		{Segment: 1, Item: item(2, "agent, ended after the cut")},
		{Segment: 1, Item: item(3, "the cut, again")},
	} {
		e.At = at
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	l.f.Write([]byte("not json\n"))
	l.Close()

	// Into another conversation: the fork's log.
	n, err := d.CutItems(src, dst, map[string]bool{"i00001": true, "i00002": true})
	if err != nil || n != 3 {
		t.Fatalf("CutItems kept %d entries: %v", n, err)
	}
	got, err := d.ReadItems(dst, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Item.Text != "one" || got[1].Item.Text != "agent, ended after the cut" || got[1].Segment != 1 {
		t.Fatalf("the cut log reads %+v", got)
	}
	fi, err := os.Stat(d.ItemsPath(dst))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the cut log: %v %v", fi.Mode(), err)
	}
	if before, _ := d.ReadItems(src, 0); len(before) != 4 {
		t.Fatalf("a cut into another conversation changed the source: %d entries", len(before))
	}

	// In place: a rewind.
	if _, err := d.CutItems(src, src, map[string]bool{"i00001": true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.ReadItems(src, 0); len(got) != 1 || got[0].Item.ID != "i00001" {
		t.Fatalf("the rewound log reads %+v", got)
	}
}
