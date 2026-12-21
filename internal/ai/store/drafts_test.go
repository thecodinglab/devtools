package store

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestADraftIsWrittenPrivatelyReadBackAndRemovedWhenEmpty(t *testing.T) {
	d := testDir(t)
	id := NewID()
	if _, err := d.ReadDraft(id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the draft of a conversation that has none reads as %v", err)
	}
	dr := Draft{Parts: []DraftPart{{Text: "look at "}, {Image: "/tmp/shot.png"}, {Text: " please"}}}
	if err := d.WriteDraft(id, dr); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{d.Drafts(): 0o700, d.DraftPath(id): 0o600} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v, %v; want mode %v", path, fi, err, want)
		}
	}
	got, err := d.ReadDraft(id)
	if err != nil || !reflect.DeepEqual(got, dr) {
		t.Fatalf("read back %+v, %v; want %+v", got, err, dr)
	}
	if err := d.WriteDraft(id, Draft{Parts: []DraftPart{{}}}); err != nil {
		t.Fatal(err)
	}
	if exists(d.DraftPath(id)) {
		t.Fatal("an empty draft left the file")
	}
	if err := d.WriteDraft(id, Draft{}); err != nil {
		t.Fatalf("removing a draft that is gone already: %v", err)
	}
	if err := d.WriteDraft("../x", dr); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("a draft of a path wrote: %v", err)
	}
}

func TestADraftTooLongForItsBoundRemovesTheOneBefore(t *testing.T) {
	d := testDir(t)
	id := NewID()
	if err := d.WriteDraft(id, Draft{Parts: []DraftPart{{Text: "short"}}}); err != nil {
		t.Fatal(err)
	}
	long := Draft{Parts: []DraftPart{{Text: strings.Repeat("x", MaxDraft)}}}
	if err := d.WriteDraft(id, long); !errors.Is(err, errTooLarge) {
		t.Fatalf("a draft past the bound: %v", err)
	}
	if exists(d.DraftPath(id)) {
		t.Fatal("the shorter draft before it is still there")
	}
}

func TestCleanupRemovesOnlyOldDraftsWithoutARecord(t *testing.T) {
	d := testDir(t)
	cut := cleanupNow.Add(-30 * 24 * time.Hour)
	kept := writeConv(t, d, cut.Add(time.Hour), nil)
	orphan, fresh := NewID(), NewID()
	for _, id := range []string{kept, orphan, fresh} {
		if err := d.WriteDraft(id, Draft{Parts: []DraftPart{{Text: "draft"}}}); err != nil {
			t.Fatal(err)
		}
	}
	old := cut.Add(-time.Hour)
	for _, id := range []string{kept, orphan} {
		if err := os.Chtimes(d.DraftPath(id), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(d.DraftPath(fresh), cut.Add(time.Hour), cut.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Cleanup(CleanupOptions{Before: cut, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if !exists(d.DraftPath(orphan)) {
		t.Fatal("a dry run removed a draft")
	}
	if _, err := d.Cleanup(CleanupOptions{Before: cut}); err != nil {
		t.Fatal(err)
	}
	if exists(d.DraftPath(orphan)) {
		t.Error("the old draft of a conversation without a record is left")
	}
	if !exists(d.DraftPath(kept)) {
		t.Error("the draft of a conversation kept went, though written long ago")
	}
	if !exists(d.DraftPath(fresh)) {
		t.Error("a draft written after the cut went")
	}
}
