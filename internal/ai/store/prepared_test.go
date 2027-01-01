package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/platform"
)

func testPrepared() *Prepared {
	return &Prepared{
		ID: NewID(), Cwd: "/home/me/dev/shop/fix", Harness: harness.Claude, Model: "opus", Prompt: "Fix it\nplease",
		Images: []string{"/tmp/a.png"}, Title: "Fix it", Created: time.Now().UTC().Truncate(time.Second),
	}
}

func TestAPreparedConversationIsPrivateAndStaysUntilItIsRemoved(t *testing.T) {
	d, p := testDir(t), testPrepared()
	if _, err := d.ReadPrepared(p.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("one that was never written: %v", err)
	}
	if err := d.WritePrepared(p); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{d.Prepared(): 0o700, d.PreparedPath(p.ID): 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v, %v; want mode %v", path, fi, err, want)
		}
	}
	for range 2 {
		if got, err := d.ReadPrepared(p.ID); err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("read back %+v, %v; want %+v", got, err, p)
		}
	}
	for range 2 {
		if err := d.RemovePrepared(p.ID); err != nil {
			t.Fatal(err)
		}
	}
	if exists(d.PreparedPath(p.ID)) {
		t.Fatal("it is still there")
	}
}

// Of starts at the same time one alone prepares the conversation, the first
// time and in place of one that cannot be sent, and the others learn that
// what is there is not theirs.
func TestOneOfSeveralStartsPreparesAConversation(t *testing.T) {
	d := testDir(t)
	image := func(what string) string {
		path := filepath.Join(d.Images(), NewID(), "a.png")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(what), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	goes := func(p *Prepared) bool { _, err := os.Stat(p.Images[0]); return err == nil }
	id := NewID()
	for range 2 {
		ps, errs := make([]*Prepared, 8), make([]error, 8)
		var all sync.WaitGroup
		for i := range ps {
			ps[i] = testPrepared()
			ps[i].ID, ps[i].Prompt, ps[i].Images = id, fmt.Sprint("message ", i), []string{image("x")}
			all.Go(func() { errs[i] = d.Prepare(ps[i], time.Minute, goes) })
		}
		all.Wait()
		f, uncertain, err := d.First(id)
		if err != nil || uncertain {
			t.Fatal(uncertain, err)
		}
		won := 0
		for i, p := range ps {
			if errs[i] == nil {
				won++
			} else if !errors.Is(errs[i], ErrPrepared) {
				t.Errorf("start %d: %v", i, errs[i])
			}
			if f.Is(p.Prompt, p.Images) != (errs[i] == nil) {
				t.Errorf("start %d got %v, and what is prepared is its message: %v", i, errs[i], errs[i] != nil)
			}
		}
		if won != 1 {
			t.Fatalf("%d starts prepared the conversation", won)
		}
		// The one that failed at the server takes only its own back.
		is, _ := d.ReadPrepared(id)
		for i, p := range ps {
			if errs[i] != nil {
				p.First = &First{}
				if err := d.Unprepare(p); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := d.ReadPrepared(id); err != nil {
			t.Fatalf("another start took it back: %v", err)
		}
		// The same message with its image put on the machine once more.
		if !f.Is(is.Prompt, []string{image("x")}) || f.Is(is.Prompt, []string{image("y")}) || f.Is(is.Prompt, nil) {
			t.Error("a message is not told by its images")
		}
		if err := os.Remove(is.Images[0]); err != nil {
			t.Fatal(err)
		}
		if !f.Is(is.Prompt, is.Images) {
			t.Error("the same request is another message once its image has gone")
		}
	}
	// A host that runs it is waited for, the first time too.
	p := testPrepared()
	lock, err := d.Lock(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if err := d.Prepare(p, 0, goes); !errors.Is(err, ErrBusy) {
		t.Errorf("under the lock of a host: %v", err)
	}
}

func TestAPreparedConversationThatNoHostCouldStartIsRefused(t *testing.T) {
	d := testDir(t)
	for name, change := range map[string]func(*Prepared){
		"id":           func(p *Prepared) { p.ID = "../x" },
		"harness":      func(p *Prepared) { p.Harness = "vim" },
		"relative":     func(p *Prepared) { p.Cwd = "dev" },
		"unclean":      func(p *Prepared) { p.Cwd = "/a/../b" },
		"created":      func(p *Prepared) { p.Created = time.Time{} },
		"model":        func(p *Prepared) { p.Model = "a\nb" },
		"title":        func(p *Prepared) { p.Title = strings.Repeat("x", maxSpawnTitle+1) },
		"images":       func(p *Prepared) { p.Images = make([]string, harness.MaxImages+1) },
		"image's path": func(p *Prepared) { p.Images = []string{"a.png"} },
	} {
		p := testPrepared()
		change(p)
		if err := d.WritePrepared(p); !errors.Is(err, ErrInvalidPrepared) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p := testPrepared()
	p.Prompt = strings.Repeat("x", MaxPrepared)
	if err := d.WritePrepared(p); !errors.Is(err, errTooLarge) || exists(d.PreparedPath(p.ID)) {
		t.Errorf("one past the bound: %v", err)
	}
}

func TestAPreparedConversationEndsAfterADayAndGoesWithItsConversation(t *testing.T) {
	d, old, p := testDir(t), testPrepared(), testPrepared()
	old.Created = time.Now().Add(-PreparedLife)
	for _, p := range []*Prepared{old, p} {
		if err := d.WritePrepared(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(d.PreparedPath(old.ID), old.Created, old.Created); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadPrepared(old.ID); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("one of yesterday: %v", err)
	}
	d.PrunePrepared(time.Now())
	if exists(d.PreparedPath(old.ID)) || !exists(d.PreparedPath(p.ID)) {
		t.Error("the prune took the wrong one")
	}
	if err := d.Remove(p.ID); err != nil || exists(d.PreparedPath(p.ID)) {
		t.Errorf("Remove left it: %v", err)
	}
}

func TestAViewFileIsPrivateFlatAndRemoved(t *testing.T) {
	d, id := testDir(t), "3f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f"
	if err := d.WriteViewFile(42, ViewFile{ID: id, Start: 7}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(d.ViewPath(42))
	if want := `{"id":"` + id + `","start":7}` + "\n"; err != nil || string(b) != want {
		t.Errorf("%s, %v; want %s", b, err, want)
	}
	if fi, err := os.Stat(d.ViewPath(42)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	if err := d.WriteViewFile(42, ViewFile{ID: "x"}); !errors.Is(err, ErrInvalidID) {
		t.Errorf("an invalid id: %v", err)
	}
	for range 2 {
		if err := d.RemoveViewFile(42); err != nil || exists(d.ViewPath(42)) {
			t.Errorf("%v", err)
		}
	}
}

func TestAStartFailureIsKeptUntilRemovedAndPrunedAfterADay(t *testing.T) {
	d := At(filepath.Join(t.TempDir(), "ai"))
	id := NewID()
	if _, err := d.ReadStartFailure(id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("none: %v", err)
	}
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	long := strings.Repeat("\x01", MaxStartFailure-1) + "é"
	if err := d.WriteStartFailure(id, StartFailure{At: at, Text: long}); err != nil {
		t.Fatal(err)
	}
	f, err := d.ReadStartFailure(id)
	if err != nil || !f.At.Equal(at) || f.Text != long[:MaxStartFailure-1] {
		t.Fatalf("read %d bytes of %v (%v)", len(f.Text), f.At, err)
	}
	d.PrunePrepared(time.Now())
	if _, err := d.ReadStartFailure(id); err != nil {
		t.Fatalf("pruned at once: %v", err)
	}
	d.PrunePrepared(time.Now().Add(PreparedLife + time.Minute))
	if _, err := d.ReadStartFailure(id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("after a day: %v", err)
	}
	if err := d.RemoveStartFailure(id); err != nil {
		t.Fatalf("removing none: %v", err)
	}
}

func TestAViewFileIsHeldByItsProcessAndThoseOfDeadViewsGo(t *testing.T) {
	d := At(filepath.Join(t.TempDir(), "ai"))
	id := NewID()
	// One of a process that got the pid later, and one of no process.
	if err := d.WriteViewFile(os.Getppid(), ViewFile{ID: id, Start: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteViewFile(1<<30, ViewFile{ID: id, Start: 1}); err != nil {
		t.Fatal(err)
	}
	release, err := d.HoldView(id)
	if err != nil {
		t.Fatal(err)
	}
	names, err := os.ReadDir(d.Views())
	if err != nil || len(names) != 1 || names[0].Name() != filepath.Base(d.ViewPath(os.Getpid())) {
		t.Fatalf("the directory holds %v (%v)", names, err)
	}
	b, err := os.ReadFile(d.ViewPath(os.Getpid()))
	if start, serr := platform.StartTime(os.Getpid()); err != nil || serr != nil || string(b) != fmt.Sprintf(`{"id":%q,"start":%d}`+"\n", id, start) {
		t.Fatalf("the file holds %s (%v, %v)", b, err, serr)
	}
	release()
	if _, err := os.Lstat(d.ViewPath(os.Getpid())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("after the view: %v", err)
	}
}
