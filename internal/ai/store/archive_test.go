package store

import (
	"errors"
	"os"
	"testing"
	"time"

	"devtools/internal/platform"
)

func TestAnArchiveThatDoesNotExistIsEmptyAndReadingItMakesNoFile(t *testing.T) {
	d := testDir(t)
	m, err := d.ReadArchive()
	if err != nil || m == nil || len(m) != 0 {
		t.Fatalf("ReadArchive = %v, %v; want an empty map", m, err)
	}
	if _, err := os.Lstat(d.ArchivePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reading made %s: %v", d.ArchivePath(), err)
	}
}

func TestArchivingTwiceKeepsTheFirstTimeAndChangesNothingTheSecondTime(t *testing.T) {
	d := testDir(t)
	first := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	later := first.Add(48 * time.Hour)
	id := NewID()
	if err := d.WriteRecord(&Record{ID: id, Origin: OriginTUI}); err != nil {
		t.Fatal(err)
	}
	keys := []string{"devtools:" + id, "claude:abc-1", "codex:019b-x"}

	n, err := d.SetArchived(keys, true, first)
	if err != nil || n != 3 {
		t.Fatalf("SetArchived = %d, %v; want 3 changes", n, err)
	}
	n, err = d.SetArchived(keys, true, later)
	if err != nil || n != 0 {
		t.Fatalf("SetArchived again = %d, %v; want 0 changes", n, err)
	}
	m, err := d.ReadArchive()
	if err != nil || len(m) != 3 {
		t.Fatalf("ReadArchive = %v, %v; want three keys", m, err)
	}
	for _, k := range keys {
		if at, ok := m[k]; !ok || !at.Equal(first) {
			t.Errorf("%s archived at %v (%v), want the first time %v", k, at, ok, first)
		}
	}
	// A new key beside archived ones changes only itself.
	if n, err := d.SetArchived(append([]string{"claude:new"}, keys...), true, later); err != nil || n != 1 {
		t.Fatalf("SetArchived with one new key = %d, %v; want 1", n, err)
	}
	if m, _ := d.ReadArchive(); !m["claude:new"].Equal(later) || !m[keys[0]].Equal(first) {
		t.Errorf("the archive = %v", m)
	}
}

func TestUnarchivingTakesTheKeysOutAndLeavesTheOthers(t *testing.T) {
	d := testDir(t)
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if _, err := d.SetArchived([]string{"claude:a", "claude:b", "codex:c"}, true, now); err != nil {
		t.Fatal(err)
	}
	n, err := d.SetArchived([]string{"claude:a", "codex:never-archived"}, false, now)
	if err != nil || n != 1 {
		t.Fatalf("unarchive = %d, %v; want 1 change", n, err)
	}
	m, err := d.ReadArchive()
	if err != nil || len(m) != 2 || m["claude:b"].IsZero() || m["codex:c"].IsZero() {
		t.Fatalf("ReadArchive = %v, %v; want claude:b and codex:c", m, err)
	}
	if n, err := d.SetArchived([]string{"claude:a"}, false, now); err != nil || n != 0 {
		t.Fatalf("unarchiving what is not archived = %d, %v; want 0", n, err)
	}
}

func TestUnarchivingFromNoArchiveMakesNoFile(t *testing.T) {
	d := testDir(t)
	if n, err := d.SetArchived([]string{"claude:a"}, false, time.Now()); err != nil || n != 0 {
		t.Fatalf("SetArchived = %d, %v", n, err)
	}
	if _, err := os.Lstat(d.ArchivePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the archive file exists: %v", err)
	}
}

func TestAnArchiveThatCannotBeReadIsNotWrittenOver(t *testing.T) {
	d := testDir(t)
	const junk = "{not json"
	if err := os.WriteFile(d.ArchivePath(), []byte(junk), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadArchive(); err == nil {
		t.Fatal("ReadArchive of a corrupt file succeeded")
	}
	if _, err := d.SetArchived([]string{"claude:a"}, true, time.Now()); err == nil {
		t.Fatal("SetArchived over a corrupt file succeeded")
	}
	if b, _ := os.ReadFile(d.ArchivePath()); string(b) != junk {
		t.Fatalf("the corrupt archive was written over: %q", b)
	}
}

func TestAnArchiveBeingChangedMakesAnotherChangeFailAfterItsWait(t *testing.T) {
	d := testDir(t)
	if _, err := d.SetArchived([]string{"claude:a"}, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	held, err := platform.Lock(d.archiveLockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	start := time.Now()
	if _, err := d.SetArchived([]string{"claude:b"}, true, time.Now()); err == nil {
		t.Fatal("SetArchived while the archive is locked succeeded")
	}
	if time.Since(start) < archiveLockWait/2 {
		t.Errorf("SetArchived gave up after %v, want it to wait", time.Since(start))
	}
	if m, _ := d.ReadArchive(); len(m) != 1 {
		t.Errorf("the archive = %v, want it unchanged", m)
	}
}

func TestAConversationWithoutARecordIsNotArchived(t *testing.T) {
	d := testDir(t)
	id := NewID()
	n, err := d.SetArchived([]string{"claude:a", "devtools:" + id}, true, time.Now())
	if !errors.Is(err, os.ErrNotExist) || n != 0 {
		t.Fatalf("archiving a devtools conversation with no record = %d, %v; want os.ErrNotExist", n, err)
	}
	if m, _ := d.ReadArchive(); len(m) != 0 {
		t.Fatalf("a refused change wrote %v", m)
	}
	// Taking it out asks no record: an entry left behind can go.
	if _, err := d.SetArchived([]string{"devtools:" + id}, false, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestASessionArchivedAndThenAdoptedStaysArchivedUntilTheConversationIsTakenOut(t *testing.T) {
	d := testDir(t)
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	r := &Record{ID: NewID(), Origin: OriginTUI, Segments: []Segment{{Harness: "claude", HarnessSession: "s-1", Adopted: true}}}
	if err := d.WriteRecord(r); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetArchived([]string{"claude:s-1"}, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	m, _ := d.ReadArchive()
	if !Archived(m, ArchiveKeys(r)) {
		t.Fatalf("the conversation that adopted an archived session is not archived: %v", m)
	}
	n, err := d.SetArchived([]string{"devtools:" + r.ID}, false, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("unarchive = %d, %v; want 1", n, err)
	}
	if m, _ := d.ReadArchive(); len(m) != 0 {
		t.Fatalf("taking the conversation out left %v", m)
	}
}
