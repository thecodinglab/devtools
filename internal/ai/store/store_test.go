package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// testDir returns a made state directory inside the test's directory.
func testDir(t *testing.T) Dir {
	t.Helper()
	d := At(filepath.Join(t.TempDir(), "ai"))
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestANewIDIsALowerCaseUUIDv4AndValidRefusesEverythingElse(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id := NewID()
		if !Valid(id) || strings.ToLower(id) != id || seen[id] {
			t.Fatalf("NewID gave %q", id)
		}
		seen[id] = true
	}
	for _, bad := range []string{
		"", "x", "../../etc/passwd",
		"0123ABCD-0123-4123-8123-0123456789ab", // upper case
		"01234567-0123-1123-8123-0123456789ab", // version 1
		"01234567-0123-4123-c123-0123456789ab", // variant 110
		"01234567-0123-4123-8123-0123456789ab0",
		"01234567/0123-4123-8123-0123456789ab",
	} {
		if Valid(bad) {
			t.Errorf("Valid(%q) = true", bad)
		}
	}
}

func TestTheStateDirectoryIsTheVariableElseTheStateDirectoryOfDevtools(t *testing.T) {
	t.Setenv(EnvState, "/some/where/ai")
	d, err := Resolve()
	if err != nil || d.Root() != "/some/where/ai" || d.Env() != EnvState+"=/some/where/ai" {
		t.Fatalf("Resolve = %q, %v", d.Root(), err)
	}
	t.Setenv(EnvState, "relative/ai")
	if _, err := Resolve(); err == nil {
		t.Fatal("a relative DEVTOOLS_AI_STATE is taken")
	}
	t.Setenv(EnvState, "")
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	if d, err := Resolve(); err != nil || d.Root() != "/xdg/state/devtools/ai" {
		t.Fatalf("Resolve = %q, %v", d.Root(), err)
	}
}

func TestTheDirectoriesAre0700EvenWhenTheyExistedWider(t *testing.T) {
	d := At(filepath.Join(t.TempDir(), "ai"))
	if err := os.MkdirAll(d.Run(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{d.Root(), d.Conversations(), d.Run()} {
		fi, err := os.Stat(dir)
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v, want 0700", dir, fi.Mode(), err)
		}
	}
}

func TestTheRecordIsWrittenAtomicallyWithMode0600(t *testing.T) {
	d := testDir(t)
	id := NewID()
	to := 3
	r := &Record{
		ID: id, Machine: "m", Cwd: "/w", Title: strings.Repeat("t", 2000), Origin: OriginTUI,
		Created: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), EndpointGen: 1,
		Segments: []Segment{{Harness: harness.Claude, HarnessSession: "s1", FromTurn: 0, ToTurn: &to}, {Harness: harness.Codex, FromTurn: 3}},
	}
	if err := d.WriteRecord(r); err != nil {
		t.Fatal(err)
	}

	// A reader that reads while the record is written again and again
	// sees one whole record every time, never a part.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var bad error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := d.ReadRecord(id)
			if err != nil {
				bad = err
				return
			}
			if got.ID != id || len(got.Segments) != 2 {
				bad = errors.New("a part of the record")
				return
			}
		}
	}()
	for i := range 200 {
		r.EndpointGen = uint64(i + 2)
		if err := d.WriteRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if bad != nil {
		t.Fatalf("a reader during the writes: %v", bad)
	}

	fi, err := os.Stat(d.RecordPath(id))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the record has mode %v (%v), want 0600", fi.Mode(), err)
	}
	names, _ := os.ReadDir(d.Conversations())
	if len(names) != 1 {
		t.Fatalf("the conversations directory holds %v, want the record only", names)
	}
	got, err := d.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, r) {
		t.Fatalf("read back %+v, want %+v", got, r)
	}
}

func TestARecordLargerThanItsBoundOrOfAnotherIDIsRefused(t *testing.T) {
	d := testDir(t)
	id := NewID()
	if err := os.WriteFile(d.RecordPath(id), []byte(`{"id":"`+id+`","title":"`+strings.Repeat("x", MaxRecord)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadRecord(id); !errors.Is(err, errTooLarge) {
		t.Fatalf("ReadRecord of a large record = %v", err)
	}
	other := NewID()
	if err := os.WriteFile(d.RecordPath(id), []byte(`{"id":"`+other+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadRecord(id); err == nil {
		t.Fatal("a record naming another id is taken")
	}
	if _, err := d.ReadRecord("../x"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ReadRecord of a bad id = %v", err)
	}
	if _, err := d.ReadRecord(NewID()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadRecord of a missing record = %v", err)
	}
}

func TestTheRunFileHasExactlyTheDocumentedMembers(t *testing.T) {
	d := testDir(t)
	id := NewID()
	if err := d.WriteRunFile(77, RunFile{ID: id, Key: Key(id), Gen: 3, Socket: "/s"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(d.RunPath(77))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"gen", "harness_argv", "harness_pid", "harness_start", "host_start", "id", "key", "socket"}; !slices.Equal(keys, want) {
		t.Fatalf("the run file has %v, want %v", keys, want)
	}
	if string(m["harness_argv"]) != "[]" || string(m["harness_pid"]) != "0" || string(m["harness_start"]) != "0" {
		t.Fatalf("before the harness runs the run file says %s %s", m["harness_pid"], m["harness_argv"])
	}
	fi, _ := os.Stat(d.RunPath(77))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("the run file has mode %v", fi.Mode())
	}
}

func TestRunFilesFindsTheRunFilesOfOneConversationOnly(t *testing.T) {
	d := testDir(t)
	id, other := NewID(), NewID()
	for pid, rf := range map[int]RunFile{
		10: {ID: id, Gen: 1, HarnessPid: 5, HarnessArgv: []string{"claude", "-p"}},
		11: {ID: other, Gen: 4},
		12: {ID: id, Gen: 2},
	} {
		if err := d.WriteRunFile(pid, rf); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"13.json": "not json", "x.json": `{"id":"` + id + `"}`, "014.json": `{"id":"` + id + `"}`} {
		os.WriteFile(filepath.Join(d.Run(), name), []byte(body), 0o600)
	}
	runs, err := d.RunFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(runs, func(a, b Run) int { return a.Pid - b.Pid })
	if len(runs) != 2 || runs[0].Pid != 10 || runs[1].Pid != 12 || runs[0].HarnessArgv[0] != "claude" {
		t.Fatalf("RunFiles = %+v", runs)
	}
	if err := d.RemoveRunFile(10); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRunFile(10); err != nil {
		t.Fatalf("removing a removed run file: %v", err)
	}
}

func TestTheLockIsExclusiveAndLockWaitWaitsForItsRelease(t *testing.T) {
	d := testDir(t)
	id := NewID()
	a, err := d.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Lock(id); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second Lock = %v, want ErrBusy", err)
	}
	time.AfterFunc(150*time.Millisecond, a.Release)
	start := time.Now()
	b, err := d.LockWait(id, ResumeWait)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	if el := time.Since(start); el < 100*time.Millisecond || el > time.Second {
		t.Fatalf("LockWait took %v, want about the 150 ms until the release", el)
	}
	start = time.Now()
	if _, err := d.LockWait(id, 100*time.Millisecond); !errors.Is(err, ErrBusy) || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("LockWait on a held lock = %v after %v", err, time.Since(start))
	}
	fi, err := os.Stat(d.LockPath(id))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the lock file: %v %v", fi.Mode(), err)
	}
}
