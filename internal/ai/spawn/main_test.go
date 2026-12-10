package spawn

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/platform"
	"devtools/internal/testkit"
)

// The test binary is also the helper programs below, and runLaunched of
// launcher_test.go, when testkit's variable names one.
func TestMain(m *testing.M) {
	testkit.RegisterHelper(helperIdle, runIdle)
	testkit.RegisterHelper(helperReserve, runReserve)
	testkit.RegisterHelper(helperLaunched, runLaunched)
	testkit.RunHelper()
	os.Exit(m.Run())
}

// helperIdle stands for the host of a live conversation: a process that
// runs until its standard input ends.
const helperIdle = "ai-spawn-idle"

func runIdle([]string) int {
	io.Copy(io.Discard, os.Stdin)
	return 0
}

// helperReserve races for a place of the quota: given the state
// directory, the per-machine limit and the path of a start file, it waits
// for the start file to appear (at most 10 s), then calls Reserve once for
// a new conversation of a parent of its own. It exits 0 when the place
// was reserved, reserveFull on ErrMachineLimit, and 1 on any other
// outcome.
const helperReserve = "ai-spawn-reserve"

const reserveFull = 3

func runReserve(args []string) int {
	if len(args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: root limit start-file")
		return 1
	}
	limit, err := strconv.Atoi(args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(args[2]); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "no start file")
			return 1
		}
	}
	d := store.At(args[0])
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: limit, Rate: DefaultRate}
	err = Reserve(d, l, newSpec(store.NewID(), filepath.Dir(args[0])))
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrMachineLimit):
		return reserveFull
	default:
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
}

// newSpec returns a valid spec of a new conversation of parent, of depth
// 1, working in cwd.
func newSpec(parent, cwd string) *store.SpawnSpec {
	return &store.SpawnSpec{
		ID: store.NewID(), Parent: parent, Depth: 1, Harness: harness.Claude,
		Prompt: "look at the parser", Cwd: cwd, Created: time.Now().UTC(),
	}
}

// testDir returns a made state directory under a new temporary directory.
func testDir(t *testing.T) store.Dir {
	t.Helper()
	d := store.At(filepath.Join(t.TempDir(), "ai"))
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	return d
}

// startIdle starts helperIdle and returns its pid and start time; the
// process ends when the test does.
func startIdle(t *testing.T) (pid int, start int64) {
	t.Helper()
	argv, env := testkit.HelperCommand(helperIdle)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = testkit.CleanEnv(t.TempDir(), env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopIdle(cmd, in) })
	start, err = platform.StartTime(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid, start
}

// stopIdle ends a helperIdle process: it kills it rather than close its
// input, because a test binary built with -race sleeps a second on its way
// out, and the tests end many of them one after the other.
func stopIdle(cmd *exec.Cmd, in io.Closer) {
	cmd.Process.Kill()
	in.Close()
	cmd.Wait()
}

// writeHost writes the record of the conversation id, spawned by parent
// when parent is not "", and a run file of a host with the pid and start
// time given.
func writeHost(t *testing.T, d store.Dir, id, parent string, pid int, start int64) {
	t.Helper()
	r := &store.Record{ID: id, Origin: store.OriginTUI, Created: time.Now(), Updated: time.Now()}
	if parent != "" {
		r.Origin, r.Parent, r.Depth = store.OriginSpawn, parent, 1
	}
	if err := d.WriteRecord(r); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRunFile(pid, store.RunFile{ID: id, HostStart: start}); err != nil {
		t.Fatal(err)
	}
}

// liveChildren starts a host process for a new conversation of each
// parent given ("" for one a user started), all at once, and returns their
// ids in the order of the parents.
func liveChildren(t *testing.T, d store.Dir, parents ...string) []string {
	t.Helper()
	type host struct {
		pid   int
		start int64
	}
	hosts := make([]host, len(parents))
	var wg sync.WaitGroup
	for i := range parents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// startIdle fails the test with Fatal, which must run on the
			// test's goroutine; here a failure is reported and the start
			// time left 0, which the check below turns into a Fatal.
			argv, env := testkit.HelperCommand(helperIdle)
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env = testkit.CleanEnv(t.TempDir(), env...)
			in, err := cmd.StdinPipe()
			if err == nil {
				err = cmd.Start()
			}
			if err != nil {
				t.Error(err)
				return
			}
			t.Cleanup(func() { stopIdle(cmd, in) })
			start, err := platform.StartTime(cmd.Process.Pid)
			if err != nil {
				t.Error(err)
				return
			}
			hosts[i] = host{cmd.Process.Pid, start}
		}()
	}
	wg.Wait()
	ids := make([]string, len(parents))
	for i, h := range hosts {
		if h.start == 0 {
			t.Fatal("a host process did not start")
		}
		ids[i] = store.NewID()
		writeHost(t, d, ids[i], parents[i], h.pid, h.start)
	}
	return ids
}
