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
	"syscall"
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

func TestRecordsListsEveryReadableRecordAndSkipsTheRest(t *testing.T) {
	d := testDir(t)
	if got, err := At(filepath.Join(t.TempDir(), "none")).Records(); err != nil || len(got.Records) != 0 || got.Skipped != 0 {
		t.Fatalf("Records of a missing directory = %+v, %v", got, err)
	}
	var ids []string
	for range 3 {
		id := NewID()
		ids = append(ids, id)
		if err := d.WriteRecord(&Record{ID: id, Origin: OriginTUI, Cwd: "/w"}); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(ids)
	// A record that does not parse and one that names another id are
	// skipped; a lock, an item log and a name that is no id are passed
	// over.
	bad, other := NewID(), NewID()
	os.WriteFile(d.RecordPath(bad), []byte("not json"), 0o600)
	os.WriteFile(d.RecordPath(other), []byte(`{"id":"`+ids[0]+`"}`), 0o600)
	os.WriteFile(d.LockPath(ids[0]), nil, 0o600)
	os.WriteFile(d.ItemsPath(ids[0]), []byte("{}\n"), 0o600)
	os.WriteFile(filepath.Join(d.Conversations(), "x.json"), []byte("{}"), 0o600)
	got, err := d.Records()
	if err != nil {
		t.Fatal(err)
	}
	var gotIDs []string
	for _, r := range got.Records {
		gotIDs = append(gotIDs, r.ID)
	}
	if !slices.Equal(gotIDs, ids) || got.Skipped != 2 || got.Truncated {
		t.Fatalf("Records = %v, skipped %d, truncated %v; want %v, 2 skipped", gotIDs, got.Skipped, got.Truncated, ids)
	}
}

func TestRunsFindsTheRunFilesOfEveryConversation(t *testing.T) {
	d := testDir(t)
	a, b := NewID(), NewID()
	d.WriteRunFile(20, RunFile{ID: a, HostStart: 7})
	d.WriteRunFile(21, RunFile{ID: b})
	os.WriteFile(filepath.Join(d.Run(), "22.json"), []byte("not json"), 0o600)
	runs, err := d.Runs()
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(runs, func(x, y Run) int { return x.Pid - y.Pid })
	if len(runs) != 2 || runs[0].ID != a || runs[0].HostStart != 7 || runs[1].ID != b {
		t.Fatalf("Runs = %+v", runs)
	}
	if runs, err := At(filepath.Join(t.TempDir(), "none")).Runs(); err != nil || len(runs) != 0 {
		t.Fatalf("Runs of a missing directory = %+v, %v", runs, err)
	}
}

// within runs fn and fails the test when it has not returned within ten
// seconds: a read that blocks on a fifo never returns.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s blocked on a fifo", what)
	}
}

func TestAFifoOrASymlinkToOneInTheStateDirectoryIsSkippedWithoutBlocking(t *testing.T) {
	d := testDir(t)
	good := &Record{ID: NewID(), Origin: OriginTUI, Segments: []Segment{{Harness: harness.Claude}}}
	if err := d.WriteRecord(good); err != nil {
		t.Fatal(err)
	}
	fifo, linked := NewID(), NewID()
	if err := syscall.Mkfifo(d.RecordPath(fifo), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(d.RecordPath(fifo), d.RecordPath(linked)); err != nil {
		t.Fatal(err)
	}
	within(t, "Records", func() {
		list, err := d.Records()
		if err != nil || len(list.Records) != 1 || list.Records[0].ID != good.ID || list.Skipped != 2 {
			t.Errorf("Records = %d records, %d skipped, %v; want the one record and the fifos skipped", len(list.Records), list.Skipped, err)
		}
	})

	if err := d.WriteRunFile(42, RunFile{ID: good.ID}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(d.RunPath(43), 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, "Runs", func() {
		runs, err := d.Runs()
		if err != nil || len(runs) != 1 || runs[0].Pid != 42 {
			t.Errorf("Runs = %+v, %v; want the run file of 42 alone", runs, err)
		}
	})

	if err := syscall.Mkfifo(d.ItemsPath(fifo), 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, "ReadItems", func() {
		if _, err := d.ReadItems(fifo, 0); err == nil {
			t.Error("ReadItems of a fifo succeeded")
		}
	})
	within(t, "ScanItems", func() {
		if err := d.ScanItems(fifo, func(Entry) {}); err == nil {
			t.Error("ScanItems of a fifo succeeded")
		}
	})
}

func TestTheAdoptionLockIsOnePerSessionAndPassedOverByRecords(t *testing.T) {
	d := testDir(t)
	a, err := d.LockAdoption(harness.Claude, "s-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.LockAdoption(harness.Claude, "s-1"); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second adoption lock of one session = %v, want ErrBusy", err)
	}
	// Another session, or the same id under the other harness, is
	// another lock.
	for _, other := range []struct {
		h harness.Name
		s string
	}{{harness.Claude, "s-2"}, {harness.Codex, "s-1"}} {
		l, err := d.LockAdoption(other.h, other.s)
		if err != nil {
			t.Fatalf("the adoption lock of %s %s = %v", other.h, other.s, err)
		}
		l.Release()
	}
	a.Release()
	b, err := d.LockAdoption(harness.Claude, "s-1")
	if err != nil {
		t.Fatalf("the adoption lock after its release = %v", err)
	}
	defer b.Release()
	if name := filepath.Base(d.AdoptionLockPath(harness.Claude, strings.Repeat("x", 256))); len(name) != len("adopt-.lock")+64 {
		t.Fatalf("the adoption lock of a long session is named %q", name)
	}
	list, err := d.Records()
	if err != nil || len(list.Records) != 0 || list.Skipped != 0 {
		t.Fatalf("Records beside the adoption locks = %+v, %v", list, err)
	}
}

func TestOwnerFindsTheConversationOfASessionAndDiscardKeepsAnItemLogWithEntries(t *testing.T) {
	d := testDir(t)
	first, second := NewID(), NewID()
	if second < first {
		first, second = second, first
	}
	for _, id := range []string{first, second} {
		r := &Record{ID: id, Origin: OriginTUI, Segments: []Segment{{Harness: harness.Codex, HarnessSession: "t-1"}, {Harness: harness.Claude, HarnessSession: "s-1", Adopted: id == first}}}
		if err := d.WriteRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	// Two records naming one session (as a version that did not
	// serialize adoptions may have left): the last by id, as the index
	// lists it.
	if owner, err := d.Owner(harness.Claude, "s-1"); err != nil || owner != second {
		t.Fatalf("Owner(claude, s-1) = %q, %v; want %s", owner, err, second)
	}
	if owner, err := d.Owner(harness.Claude, "t-1"); err != nil || owner != "" {
		t.Fatalf("Owner(claude, t-1), a codex thread's id = %q, %v; want none", owner, err)
	}

	// An empty item log goes with its record; one with entries stays.
	for _, id := range []string{first, second} {
		l, err := d.OpenItemLog(id)
		if err != nil {
			t.Fatal(err)
		}
		if id == second {
			if err := l.Append(Entry{}); err != nil {
				t.Fatal(err)
			}
		}
		l.Close()
		if err := d.Discard(id); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(d.RecordPath(id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the record of %s outlived Discard: %v", id, err)
		}
	}
	if _, err := os.Stat(d.ItemsPath(first)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the empty item log outlived Discard: %v", err)
	}
	if _, err := os.Stat(d.ItemsPath(second)); err != nil {
		t.Fatalf("Discard removed an item log with an entry: %v", err)
	}
	if err := d.Discard(first); err != nil {
		t.Fatalf("a second Discard = %v", err)
	}
	if owner, err := d.Owner(harness.Claude, "s-1"); err != nil || owner != "" {
		t.Fatalf("Owner after the Discards = %q, %v", owner, err)
	}
}
