package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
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
	"devtools/internal/platform"
	"devtools/internal/testkit"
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

func TestARecordWithATurnBaseRoundTripsAndAnOldRecordReadsWithout(t *testing.T) {
	d := testDir(t)
	id := NewID()
	r := &Record{
		ID: id, Cwd: "/w", Origin: OriginTUI, Created: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		TurnBase: &TurnBase{
			Ref: "turn-2", Tree: "4b825dc642cb6eb9a060e54bf8d69288fbee4904", Dir: "/w/sub",
			Started: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
		},
		Segments: []Segment{{Harness: harness.Codex}},
	}
	if err := d.WriteRecord(r); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(d.RecordPath(id))
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatal(err)
	}
	var base map[string]any
	if err := json.Unmarshal(members["turn_base"], &base); err != nil {
		t.Fatalf("the record's turn_base is %s: %v", members["turn_base"], err)
	}
	if got := slices.Sorted(maps.Keys(base)); !slices.Equal(got, []string{"dir", "ref", "started", "tree"}) {
		t.Fatalf("the turn_base has the members %v", got)
	}
	got, err := d.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, r) {
		t.Fatalf("read back %+v, want %+v", got.TurnBase, r.TurnBase)
	}

	// A record written before the base was kept has no turn_base, reads
	// as one without, and is written back without the member.
	old := NewID()
	if err := os.WriteFile(d.RecordPath(old), []byte(`{"id":"`+old+`","origin":"tui","endpoint_gen":2,"segments":[{"harness":"claude","from_turn":0}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = d.ReadRecord(old)
	if err != nil {
		t.Fatal(err)
	}
	if got.TurnBase != nil || got.EndpointGen != 2 || len(got.Segments) != 1 {
		t.Fatalf("an old record reads as %+v", got)
	}
	if err := d.WriteRecord(got); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(d.RecordPath(old)); strings.Contains(string(raw), "turn_base") {
		t.Fatalf("a record without a base is written with one:\n%s", raw)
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

func TestLiveFindsTheEndpointOnlyOfAHostThatIsAliveAndWhoseSocketExists(t *testing.T) {
	// A short directory: the socket goes in the run directory.
	d := At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	id, other := NewID(), NewID()
	me := os.Getpid()
	start, err := platform.StartTime(me)
	if err != nil {
		t.Skipf("no start time of this process: %v", err)
	}
	sock := filepath.Join(d.Run(), SocketName(Key(id), 3))
	write := func(pid int, rf RunFile) {
		t.Helper()
		if err := d.WriteRunFile(pid, rf); err != nil {
			t.Fatal(err)
		}
	}

	// No run file, then a run file of this process whose socket is not
	// there yet (or no longer: a stopping host removes it first).
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live without a run file = %q", p)
	}
	write(me, RunFile{ID: id, Key: Key(id), Gen: 3, Socket: sock, HostStart: start})
	if r, ok := d.LiveRun(id); !ok || r.Pid != me {
		t.Fatalf("LiveRun = %+v, %v", r, ok)
	}
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live with no socket = %q", p)
	}

	// A plain file in its place is no endpoint either.
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live with a plain file = %q", p)
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if p, ok := d.Live(id); !ok || p != sock {
		t.Fatalf("Live = %q, %v, want %q", p, ok, sock)
	}

	// The pid with another start time is a process that got the pid
	// later: the run file was left by a killed host.
	write(me, RunFile{ID: id, Key: Key(id), Gen: 3, Socket: sock, HostStart: start + 1})
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live of a reused pid = %q", p)
	}
	write(me, RunFile{ID: id, Key: Key(id), Gen: 3, Socket: sock})
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live of a host without a start time = %q", p)
	}

	// A run file that names the socket of another conversation, or of
	// another generation, is not taken.
	write(me, RunFile{ID: other, Key: Key(other), Gen: 3, Socket: sock, HostStart: start})
	if p, ok := d.Live(other); ok {
		t.Fatalf("Live of %s with the socket of %s = %q", other, id, p)
	}
	write(me, RunFile{ID: id, Key: Key(id), Gen: 4, Socket: sock, HostStart: start})
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live with the socket of another generation = %q", p)
	}

	// A live host without an endpoint is live, and has no endpoint.
	write(me, RunFile{ID: id, Key: Key(id), Gen: 3, HostStart: start})
	if r, ok := d.LiveRun(id); !ok || r.Socket != "" {
		t.Fatalf("LiveRun of a host without an endpoint = %+v, %v", r, ok)
	}
	if p, ok := d.Live(id); ok {
		t.Fatalf("Live of a host without an endpoint = %q", p)
	}
}

func TestLiveChildrenAreTheRecordsNamingTheParentWithALiveHost(t *testing.T) {
	d := testDir(t)
	me, up := os.Getpid(), os.Getppid()
	start, err := platform.StartTime(me)
	if err != nil {
		t.Skipf("no start time of this process: %v", err)
	}
	upStart, err := platform.StartTime(up)
	if err != nil {
		t.Skipf("no start time of the parent process: %v", err)
	}
	parent, other := NewID(), NewID()
	created := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	record := func(parentID, title string, at time.Duration) string {
		t.Helper()
		id := NewID()
		r := &Record{ID: id, Parent: parentID, Depth: 1, Title: title, Origin: OriginSpawn, StatusLast: "working",
			Created: created.Add(at), Updated: created.Add(at), Segments: []Segment{{Harness: harness.Codex}}}
		if err := d.WriteRecord(r); err != nil {
			t.Fatal(err)
		}
		return id
	}
	run := func(pid int, id string, hostStart int64) {
		t.Helper()
		if err := d.WriteRunFile(pid, RunFile{ID: id, Key: Key(id), Gen: 1, HostStart: hostStart}); err != nil {
			t.Fatal(err)
		}
	}
	// Two live children of the parent, the later created first by pid.
	late := record(parent, "late", 2*time.Minute)
	early := record(parent, "early", time.Minute)
	run(me, late, start)
	run(up, early, upStart)
	// A child whose host was killed: its pid is no process now.
	dead := record(parent, "dead", 0)
	run(1<<30, dead, start)
	// A child that never ran, and a live conversation of another parent.
	record(parent, "never", 0)
	stranger := record(other, "stranger", 0)
	run(1<<30+1, stranger, start)

	got, err := d.LiveChildren(context.Background(), parent)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.Record.ID)
	}
	if !slices.Equal(ids, []string{early, late}) {
		t.Fatalf("LiveChildren = %q, want early %s then late %s", ids, early, late)
	}
	if got[0].Run.Pid != up || got[1].Run.Pid != me || got[0].Record.Title != "early" || got[0].Record.StatusLast != "working" {
		t.Fatalf("LiveChildren gave %+v and %+v", got[0], got[1])
	}

	// The same host now runs the conversation of the other parent: the
	// child it ran is gone with it.
	run(me, stranger, start)
	if got, err := d.LiveChildren(context.Background(), parent); err != nil || len(got) != 1 || got[0].Record.ID != early {
		t.Fatalf("after the host moved on, LiveChildren = %+v, %v", got, err)
	}
	if got, err := d.LiveChildren(context.Background(), other); err != nil || len(got) != 1 || got[0].Record.ID != stranger {
		t.Fatalf("LiveChildren of the other parent = %+v, %v", got, err)
	}
	if _, err := d.LiveChildren(context.Background(), "../x"); err == nil {
		t.Fatal("LiveChildren took an invalid id")
	}

	// A look whose context is done lists nothing, however many children
	// are live: the sidebar's poll never takes a list read past its
	// deadline.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := d.LiveChildren(done, parent); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("LiveChildren with a done context = %+v, %v", got, err)
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if got, err := d.LiveChildren(expired, parent); !errors.Is(err, context.DeadlineExceeded) || got != nil {
		t.Fatalf("LiveChildren past its deadline = %+v, %v", got, err)
	}
}

func TestIsDescendantFollowsParentsAndStopsAtCyclesAndTheDepthBound(t *testing.T) {
	d := testDir(t)
	record := func(id, parent string) {
		t.Helper()
		now := time.Now()
		if err := d.WriteRecord(&Record{ID: id, Parent: parent, Origin: OriginSpawn, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
	}
	// root spawned parent, which spawned child and sibling; child spawned
	// grandchild. stranger is unrelated, and orphan names a parent that
	// has no record.
	root, parent, child, sibling, grandchild, stranger, orphan := NewID(), NewID(), NewID(), NewID(), NewID(), NewID(), NewID()
	record(root, "")
	record(parent, root)
	record(child, parent)
	record(sibling, parent)
	record(grandchild, child)
	record(stranger, "")
	record(orphan, NewID())
	is := func(ancestor, id string) bool {
		t.Helper()
		ok, err := d.IsDescendant(ancestor, id)
		if err != nil {
			t.Fatalf("IsDescendant(%s, %s): %v", ancestor, id, err)
		}
		return ok
	}
	for _, c := range []struct {
		name         string
		ancestor, id string
		want         bool
	}{
		{"a child", parent, child, true},
		{"a grandchild", parent, grandchild, true},
		{"a great-grandchild", root, grandchild, true},
		{"itself", child, child, false},
		{"its parent", child, parent, false},
		{"its sibling", child, sibling, false},
		{"its grandparent", grandchild, root, false},
		{"an unrelated conversation", child, stranger, false},
		{"one whose parent has no record", child, orphan, false},
		{"one with no record", child, NewID(), false},
	} {
		if got := is(c.ancestor, c.id); got != c.want {
			t.Errorf("%s: IsDescendant = %v, want %v", c.name, got, c.want)
		}
	}

	// A record that cannot be read ends the walk.
	broken, below := NewID(), NewID()
	if err := os.WriteFile(d.RecordPath(broken), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	record(below, broken)
	if is(root, below) {
		t.Error("a walk through an unreadable record went on")
	}

	// A parent cycle in hand-written records ends false, also for an
	// ancestor in the cycle seen from the conversation itself.
	a, b, c := NewID(), NewID(), NewID()
	for id, p := range map[string]string{a: b, b: c, c: a} {
		raw := `{"id":"` + id + `","parent":"` + p + `","origin":"spawn","created":"2026-12-11T09:00:00Z","updated":"2026-12-11T09:00:00Z","segments":[]}`
		if err := os.WriteFile(d.RecordPath(id), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if is(root, a) || is(a, a) {
		t.Error("a walk around a parent cycle did not end false")
	}

	// A chain of MaxSpawnDepth+2 spawns: the top is reached from MaxSpawnDepth+1
	// below, the most records a walk reads, but not from one further down.
	chain := []string{NewID()}
	record(chain[0], "")
	for range MaxSpawnDepth + 2 {
		id := NewID()
		record(id, chain[len(chain)-1])
		chain = append(chain, id)
	}
	if !is(chain[0], chain[MaxSpawnDepth+1]) {
		t.Error("the top of a chain at the depth bound is not an ancestor")
	}
	if is(chain[0], chain[MaxSpawnDepth+2]) {
		t.Error("the walk read more than MaxSpawnDepth+1 records")
	}
	if !is(chain[1], chain[MaxSpawnDepth+2]) {
		t.Error("a nearer ancestor in the long chain is not found")
	}

	// Ids that are none are errors.
	if _, err := d.IsDescendant("../x", child); err == nil {
		t.Error("IsDescendant took an invalid ancestor")
	}
	if _, err := d.IsDescendant(parent, ""); err == nil {
		t.Error("IsDescendant took an empty id")
	}
}
