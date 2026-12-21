package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

var cleanupNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// writeConv writes a record updated at when, with the files a
// conversation leaves beside it: an item log, a carried context, a
// headless log, a draft of its composer, and a file of its MCP session.
func writeConv(t *testing.T, d Dir, when time.Time, mut func(*Record)) string {
	t.Helper()
	id := NewID()
	r := &Record{ID: id, Cwd: "/w", Origin: OriginTUI, Created: when, Updated: when,
		Segments: []Segment{{Harness: harness.Claude}}}
	if mut != nil {
		mut(r)
	}
	if err := d.WriteRecord(r); err != nil {
		t.Fatal(err)
	}
	if err := d.MakeLogs(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d.MCP(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d.Drafts(), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range convFiles(d, id) {
		if p == d.RecordPath(id) {
			continue
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// convFiles are the paths a conversation of writeConv has.
func convFiles(d Dir, id string) []string {
	return []string{d.RecordPath(id), d.ItemsPath(id), d.CarriedPath(id), d.LogPath(id),
		d.LockPath(id), d.DraftPath(id), filepath.Join(d.MCP(), Key(id)+".json")}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestCleanupRemovesAnOldConversationWithAllItsFilesAndKeepsARecentOne(t *testing.T) {
	d := testDir(t)
	cut := cleanupNow.Add(-30 * 24 * time.Hour)
	old := writeConv(t, d, cut.Add(-time.Hour), nil)
	recent := writeConv(t, d, cut.Add(time.Hour), nil)

	res, err := d.Cleanup(CleanupOptions{Before: cut})
	if err != nil || res.Failed != 0 || res.Busy != 0 || res.Err != nil || res.Truncated {
		t.Fatalf("Cleanup = %+v, %v", res, err)
	}
	if !slices.Equal(res.Removed, []string{old}) {
		t.Fatalf("removed %v, want only %s", res.Removed, old)
	}
	for _, p := range convFiles(d, old) {
		if exists(p) {
			t.Errorf("%s is left of the removed conversation", p)
		}
	}
	for _, p := range convFiles(d, recent) {
		if !exists(p) {
			t.Errorf("%s of the recent conversation is gone", p)
		}
	}
	if _, err := d.ReadRecord(recent); err != nil {
		t.Errorf("the recent record: %v", err)
	}
}

func TestCleanupKeepsTheConversationsKeepNamesWhateverTheirAge(t *testing.T) {
	d := testDir(t)
	cut := cleanupNow
	kept := writeConv(t, d, cut.Add(-100*24*time.Hour), nil)
	gone := writeConv(t, d, cut.Add(-100*24*time.Hour), nil)

	res, err := d.Cleanup(CleanupOptions{Before: cut, Keep: func(id string) bool { return id == kept }})
	if err != nil || !slices.Equal(res.Removed, []string{gone}) {
		t.Fatalf("Cleanup = %+v, %v; want only %s removed", res, err, gone)
	}
	if _, err := d.ReadRecord(kept); err != nil {
		t.Errorf("the kept record: %v", err)
	}
	if exists(d.RecordPath(gone)) {
		t.Error("the other record is left")
	}
}

func TestCleanupCountsAConversationARunningHostHoldsAsBusyAndKeepsIt(t *testing.T) {
	d := testDir(t)
	busy := writeConv(t, d, cleanupNow.Add(-100*24*time.Hour), nil)
	idle := writeConv(t, d, cleanupNow.Add(-100*24*time.Hour), nil)
	lock, err := d.Lock(busy)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.Cleanup(CleanupOptions{Before: cleanupNow})
	lock.Release()
	if err != nil || res.Busy != 1 || res.Failed != 0 || !slices.Equal(res.Removed, []string{idle}) {
		t.Fatalf("Cleanup = %+v, %v; want %s removed and one busy", res, err, idle)
	}
	for _, p := range convFiles(d, busy) {
		if !exists(p) {
			t.Errorf("%s of the busy conversation is gone", p)
		}
	}
}

func TestADryRunListsWhatItWouldRemoveAndRemovesNothing(t *testing.T) {
	d := testDir(t)
	old := writeConv(t, d, cleanupNow.Add(-100*24*time.Hour), nil)
	res, err := d.Cleanup(CleanupOptions{Before: cleanupNow, DryRun: true})
	if err != nil || !slices.Equal(res.Removed, []string{old}) {
		t.Fatalf("Cleanup = %+v, %v; want %s listed", res, err, old)
	}
	for _, p := range convFiles(d, old) {
		if !exists(p) {
			t.Errorf("a dry run removed %s", p)
		}
	}
	if exists(d.CleanupStampPath()) {
		t.Error("a dry run touched the cleanup stamp")
	}
}

func TestCleanupDueIsTrueUntilACleanupRanAndFalseRightAfter(t *testing.T) {
	d := testDir(t)
	day := 24 * time.Hour
	if !d.CleanupDue(day, time.Now()) {
		t.Fatal("CleanupDue is false before any cleanup")
	}
	if _, err := d.Cleanup(CleanupOptions{Before: cleanupNow}); err != nil {
		t.Fatal(err)
	}
	if d.CleanupDue(day, time.Now()) {
		t.Error("CleanupDue is true right after a cleanup")
	}
	if !d.CleanupDue(day, time.Now().Add(2*day)) {
		t.Error("CleanupDue is false two days after a cleanup")
	}
	// A second cleanup moves the stamp on instead of failing.
	old := time.Now().Add(-3 * day)
	if err := os.Chtimes(d.CleanupStampPath(), old, old); err != nil {
		t.Fatal(err)
	}
	if !d.CleanupDue(day, time.Now()) {
		t.Fatal("CleanupDue is false with an old stamp")
	}
	if _, err := d.Cleanup(CleanupOptions{Before: cleanupNow}); err != nil {
		t.Fatal(err)
	}
	if d.CleanupDue(day, time.Now()) {
		t.Error("CleanupDue is true after the second cleanup")
	}
}

func TestRemoveDeletesEverythingOfAConversationAndRefusesABusyOne(t *testing.T) {
	d := testDir(t)
	id := writeConv(t, d, cleanupNow, nil)
	lock, err := d.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(id); !errors.Is(err, ErrBusy) {
		t.Fatalf("Remove of a busy conversation = %v, want ErrBusy", err)
	}
	if !exists(d.RecordPath(id)) {
		t.Fatal("a busy conversation lost its record")
	}
	lock.Release()
	if err := d.Remove(id); err != nil {
		t.Fatal(err)
	}
	for _, p := range convFiles(d, id) {
		if exists(p) {
			t.Errorf("%s is left", p)
		}
	}
	// Files that are gone already are no error.
	if err := d.Remove(id); err != nil {
		t.Errorf("Remove of a removed conversation: %v", err)
	}
	if err := d.Remove("../x"); err == nil {
		t.Error("Remove took an id that is no id")
	}
}

func TestEmptyIsTrueOnlyForARecordWithNoMessageAnywhere(t *testing.T) {
	d := testDir(t)
	rec := func(mut func(*Record)) *Record {
		r := &Record{ID: NewID(), Origin: OriginTUI, Created: cleanupNow, Updated: cleanupNow,
			Segments: []Segment{{Harness: harness.Claude}}}
		if mut != nil {
			mut(r)
		}
		return r
	}
	log := func(r *Record, items ...harness.Item) {
		t.Helper()
		l, err := d.OpenItemLog(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		for _, it := range items {
			if err := l.Append(Entry{At: cleanupNow, Item: it}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cmd := harness.Item{ID: "c", Type: harness.ItemCommand, State: harness.ItemDone, Text: "ls"}

	// No log at all, an empty log, and a log of a command alone.
	if r := rec(nil); !d.Empty(r) {
		t.Error("a record without a log is not empty")
	}
	r := rec(nil)
	log(r)
	if !d.Empty(r) {
		t.Error("a record with an empty log is not empty")
	}
	r = rec(nil)
	log(r, cmd)
	if !d.Empty(r) {
		t.Error("a record whose log holds only a command is not empty")
	}

	// A draft not sent; removed, it leaves the conversation empty again.
	r = rec(nil)
	if err := d.WriteDraft(r.ID, Draft{Parts: []DraftPart{{Text: "not sent yet"}}}); err != nil {
		t.Fatal(err)
	}
	if d.Empty(r) {
		t.Error("a record with a draft is empty")
	}
	if err := d.WriteDraft(r.ID, Draft{}); err != nil {
		t.Fatal(err)
	}
	if !d.Empty(r) {
		t.Error("a record whose draft was removed is not empty")
	}

	// A message of the user or of the agent in the log.
	for _, typ := range []harness.ItemType{harness.ItemUser, harness.ItemAgent} {
		r = rec(nil)
		log(r, cmd, harness.Item{ID: "m", Type: typ, State: harness.ItemDone, Text: "hi"})
		if d.Empty(r) {
			t.Errorf("a record whose log holds a %s item is empty", typ)
		}
	}

	// What the record itself says.
	turn := harness.TurnRef("t1")
	for name, mut := range map[string]func(*Record){
		"a title":         func(r *Record) { r.Title = "t" },
		"a turn":          func(r *Record) { r.Turns = 1 },
		"a spawn turn":    func(r *Record) { r.SpawnTurn = turn },
		"a spawn origin":  func(r *Record) { r.Origin = OriginSpawn },
		"a continuation":  func(r *Record) { r.ContinuedFrom = &SourceRef{} },
		"an adoption":     func(r *Record) { r.Segments[0].Adopted = true },
		"a finished turn": func(r *Record) { r.LastTurn = &LastTurn{} },
	} {
		if d.Empty(rec(mut)) {
			t.Errorf("a record with %s is empty", name)
		}
	}
}

func TestCleanupKeepsWhatIsArchivedAsItRemovesAndTheParentsOfWhatItKeeps(t *testing.T) {
	d := testDir(t)
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-90 * 24 * time.Hour)
	write := func(parent string, session string) *Record {
		r := &Record{ID: NewID(), Origin: OriginTUI, Parent: parent, Created: old, Updated: old}
		if session != "" {
			r.Segments = []Segment{{Harness: "claude", HarnessSession: session, Adopted: true}}
		}
		if err := d.WriteRecord(r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	archived := write("", "")
	adopted := write("", "s-adopted")
	grand := write("", "")
	parent := write(grand.ID, "")
	child := write(parent.ID, "")
	child.Updated = time.Now()
	if err := d.WriteRecord(child); err != nil {
		t.Fatal(err)
	}
	gone := write("", "")
	if _, err := d.SetArchived([]string{"devtools:" + archived.ID, "claude:s-adopted"}, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	res, err := d.Cleanup(CleanupOptions{Before: time.Now().Add(-30 * 24 * time.Hour), KeepArchived: true})
	if err != nil || res.Err != nil {
		t.Fatalf("Cleanup = %+v, %v", res, err)
	}
	if len(res.Removed) != 1 || res.Removed[0] != gone.ID {
		t.Fatalf("Cleanup removed %v; want only %s", res.Removed, gone.ID)
	}
	for _, r := range []*Record{archived, adopted, grand, parent, child} {
		if _, err := d.ReadRecord(r.ID); err != nil {
			t.Errorf("%s was removed: %v", r.ID, err)
		}
	}
}
