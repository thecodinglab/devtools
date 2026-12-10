package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// testSpec returns a valid spec of a new id under a new parent.
func testSpec(t *testing.T) *SpawnSpec {
	t.Helper()
	return &SpawnSpec{
		ID: NewID(), Parent: NewID(), Depth: 1, Harness: harness.Codex, Model: "gpt-6-sol",
		Prompt: "look at the parser", Title: "parser", Cwd: t.TempDir(), Placement: PlacementTab,
		Created: time.Now().UTC().Truncate(time.Second),
	}
}

func TestASpawnSpecIs0600UnderA0700DirectoryAndTakingItRemovesIt(t *testing.T) {
	d := At(filepath.Join(t.TempDir(), "ai")) // not made yet: the write makes it
	s := testSpec(t)
	if err := d.WriteSpawnSpec(s); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{d.Root(): 0o700, d.Spawn(): 0o700, d.SpawnSpecPath(s.ID): 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s has mode %o, want %o", path, fi.Mode().Perm(), want)
		}
	}
	list, err := d.SpawnSpecs()
	if err != nil || len(list) != 1 || list[0].ID != s.ID || time.Since(list[0].Modified) > time.Minute {
		t.Fatalf("SpawnSpecs = %+v, %v; want the one spec, written now", list, err)
	}

	got, err := d.TakeSpawnSpec(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if *got != *s {
		t.Errorf("TakeSpawnSpec = %+v, want %+v", got, s)
	}
	if _, err := os.Lstat(d.SpawnSpecPath(s.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spec is still there after the take: %v", err)
	}
	if _, err := d.TakeSpawnSpec(s.ID); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a second take = %v, want os.ErrNotExist", err)
	}

	// The paths of the headless hosts' logs lie in their own directory.
	if err := d.MakeLogs(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(d.Logs()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the log directory: %v, %v; want 0700", fi, err)
	}
	if want := filepath.Join(d.Root(), "log", s.ID+".log"); d.LogPath(s.ID) != want {
		t.Errorf("LogPath = %s, want %s", d.LogPath(s.ID), want)
	}
}

func TestAnOversizedOrCorruptSpawnSpecIsRefused(t *testing.T) {
	d := testDir(t)
	big := testSpec(t)
	big.Prompt = strings.Repeat("x", MaxSpawnSpec)
	if err := d.WriteSpawnSpec(big); !errors.Is(err, ErrInvalidSpawnSpec) {
		t.Errorf("writing a spec over the bound = %v, want ErrInvalidSpawnSpec", err)
	}
	if _, err := os.Lstat(d.SpawnSpecPath(big.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused spec was written: %v", err)
	}
	if err := os.MkdirAll(d.Spawn(), 0o700); err != nil {
		t.Fatal(err)
	}

	// Each case is the content of the spec file of the id given.
	valid := testSpec(t)
	invalid := func(change func(*SpawnSpec)) func(id string) string {
		return func(id string) string {
			s := *valid
			s.ID = id
			change(&s)
			b, err := json.Marshal(&s)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
	}
	cases := map[string]func(id string) string{
		"larger than the bound": func(string) string { return `{"id":"` + strings.Repeat("x", MaxSpawnSpec) + `"}` },
		"not JSON":              func(string) string { return "{not json" },
		"another id":            invalid(func(s *SpawnSpec) { s.ID = NewID() }),
		"a parent not an id":    invalid(func(s *SpawnSpec) { s.Parent = "../x" }),
		"its own parent":        invalid(func(s *SpawnSpec) { s.Parent = s.ID }),
		"depth 0":               invalid(func(s *SpawnSpec) { s.Depth = 0 }),
		"depth 17":              invalid(func(s *SpawnSpec) { s.Depth = MaxSpawnDepth + 1 }),
		"an unknown harness":    invalid(func(s *SpawnSpec) { s.Harness = "gemini" }),
		"a relative directory":  invalid(func(s *SpawnSpec) { s.Cwd = "dev/x" }),
		"an unclean directory":  invalid(func(s *SpawnSpec) { s.Cwd = "/tmp/../etc" }),
		"no directory":          invalid(func(s *SpawnSpec) { s.Cwd = "" }),
		"an unknown placement":  invalid(func(s *SpawnSpec) { s.Placement = "window" }),
		"no time":               invalid(func(s *SpawnSpec) { s.Created = time.Time{} }),
		"a title with escapes":  invalid(func(s *SpawnSpec) { s.Title = "a\x1b]0;b\x07" }),
	}
	for name, content := range cases {
		id := NewID()
		if err := os.WriteFile(d.SpawnSpecPath(id), []byte(content(id)), 0o600); err != nil {
			t.Fatal(err)
		}
		if s, err := d.TakeSpawnSpec(id); err == nil {
			t.Errorf("%s: TakeSpawnSpec = %+v, want an error", name, s)
		}
		if _, err := os.Lstat(d.SpawnSpecPath(id)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the refused spec is left behind: %v", name, err)
		}
	}
	// The same spec, valid, is taken: the cases above fail for their
	// change alone.
	id := NewID()
	if err := os.WriteFile(d.SpawnSpecPath(id), []byte(invalid(func(*SpawnSpec) {})(id)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TakeSpawnSpec(id); err != nil {
		t.Errorf("the valid spec the cases change: %v", err)
	}
	// So is the spec of an external caller's spawn, which has no parent.
	id = NewID()
	if err := os.WriteFile(d.SpawnSpecPath(id), []byte(invalid(func(s *SpawnSpec) { s.Parent = "" })(id)), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := d.TakeSpawnSpec(id); err != nil || s.Parent != "" {
		t.Errorf("the spec of an external caller = %+v, %v", s, err)
	}

	// A fifo in a spec's place is refused without blocking.
	id = NewID()
	if err := syscall.Mkfifo(d.SpawnSpecPath(id), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := d.TakeSpawnSpec(id); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Errorf("taking a fifo = %v, want ErrNotRegular", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("taking a fifo blocked")
	}

	// A spec that fails Check is not written either.
	bad := testSpec(t)
	bad.Harness = "gemini"
	if err := d.WriteSpawnSpec(bad); !errors.Is(err, ErrInvalidSpawnSpec) {
		t.Errorf("writing a spec of an unknown harness = %v, want ErrInvalidSpawnSpec", err)
	}
}

func TestASpawnSpecWithAnInvalidIdIsRefused(t *testing.T) {
	d := testDir(t)
	if err := os.MkdirAll(d.Spawn(), 0o700); err != nil {
		t.Fatal(err)
	}
	// A file outside the spawn directory that a path built from a bad id
	// would reach stays untouched.
	victim := filepath.Join(d.Root(), "victim.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "../victim", "not-an-id", strings.ToUpper(NewID()), NewID() + "/x"} {
		if _, err := d.TakeSpawnSpec(id); !errors.Is(err, ErrInvalidID) {
			t.Errorf("TakeSpawnSpec(%q) = %v, want ErrInvalidID", id, err)
		}
		if err := d.RemoveSpawnSpec(id); !errors.Is(err, ErrInvalidID) {
			t.Errorf("RemoveSpawnSpec(%q) = %v, want ErrInvalidID", id, err)
		}
		s := testSpec(t)
		s.ID = id
		if err := d.WriteSpawnSpec(s); !errors.Is(err, ErrInvalidSpawnSpec) {
			t.Errorf("WriteSpawnSpec with the id %q = %v, want ErrInvalidSpawnSpec", id, err)
		}
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("the file outside the spawn directory: %v", err)
	}
	// Names that are not specs are not listed.
	for _, name := range []string{"x.json", ".tmp.json.123", NewID() + ".txt"} {
		if err := os.WriteFile(filepath.Join(d.Spawn(), name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := d.SpawnSpecs(); err != nil || len(list) != 0 {
		t.Errorf("SpawnSpecs = %+v, %v; want none", list, err)
	}
}

func TestSpawnTimesAre0600UnderA0700DirectoryAndBounded(t *testing.T) {
	d := At(filepath.Join(t.TempDir(), "ai")) // not made yet: the write makes it
	id := NewID()
	if ts, err := d.SpawnTimes(id); err != nil || ts != nil {
		t.Fatalf("the times of a conversation that never spawned = %v, %v", ts, err)
	}
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	want := []time.Time{at, at.Add(time.Second)}
	if err := d.WriteSpawnTimes(id, want); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{d.Rate(): 0o700, d.SpawnTimesPath(id): 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v; want mode %o", path, fi, err, mode)
		}
	}
	got, err := d.SpawnTimes(id)
	if err != nil || len(got) != 2 || !got[0].Equal(want[0]) || !got[1].Equal(want[1]) {
		t.Fatalf("SpawnTimes = %v, %v; want %v", got, err, want)
	}
	// More than MaxSpawnTimes are neither written nor read.
	many := make([]time.Time, MaxSpawnTimes+1)
	if err := d.WriteSpawnTimes(id, many); err == nil {
		t.Error("more than MaxSpawnTimes times were written")
	}
	b, _ := json.Marshal(many)
	if err := os.WriteFile(d.SpawnTimesPath(id), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SpawnTimes(id); err == nil {
		t.Error("more than MaxSpawnTimes times were read")
	}
	// No times remove the file; a bad id touches nothing.
	if err := d.WriteSpawnTimes(id, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(d.SpawnTimesPath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no times left the file: %v", err)
	}
	if _, err := d.SpawnTimes("../x"); !errors.Is(err, ErrInvalidID) {
		t.Errorf("SpawnTimes of a bad id = %v, want ErrInvalidID", err)
	}
}
