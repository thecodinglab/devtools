package spawn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/testkit"
)

// fakeLauncher is a launcher that records what it was asked and what the
// state directory held at that moment. ready is what Ready returns; launch,
// when set, is what Launch does.
type fakeLauncher struct {
	name   string
	d      store.Dir
	ready  error
	launch func(dir, id string, where Placement) (string, error)

	mu         sync.Mutex
	readies    int
	specsReady []int // the specs in the spawn directory at each Ready
	launches   []string
}

func (f *fakeLauncher) Name() string { return f.name }

func (f *fakeLauncher) Ready(ctx context.Context, d store.Dir) error {
	if d != f.d {
		return fmt.Errorf("Ready for the state directory %q, not the spawner's %q", d.Root(), f.d.Root())
	}
	specs, err := f.d.SpawnSpecs()
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readies++
	f.specsReady = append(f.specsReady, len(specs))
	return f.ready
}

func (f *fakeLauncher) Launch(ctx context.Context, d store.Dir, dir, id string, where Placement) (string, error) {
	if d != f.d {
		return "", fmt.Errorf("Launch for the state directory %q, not the spawner's %q", d.Root(), f.d.Root())
	}
	f.mu.Lock()
	f.launches = append(f.launches, fmt.Sprintf("%s %s %s", dir, id, where))
	f.mu.Unlock()
	if f.launch == nil {
		return "", nil
	}
	return f.launch(dir, id, where)
}

// fakeHost plays the host a launcher starts for the conversation id: it
// takes the spec as a host does (Claim), writes its run file as the
// process of this test and listens on the endpoint it names, answering a
// view's hello with a welcome that carries turn as the spawn's turn. It
// returns the spec it took. The endpoint ends with the test.
func fakeHost(t *testing.T, d store.Dir, id string, turn harness.TurnRef) (*store.SpawnSpec, error) {
	t.Helper()
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		return nil, err
	}
	key := store.Key(id)
	socket, err := d.Sockets().Path(key, 1)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { ln.Close() })
	spec, err := Claim(d, id, func(s *store.SpawnSpec) error {
		r := &store.Record{ID: id, Origin: store.OriginSpawn, Parent: s.Parent, Depth: s.Depth, Created: time.Now(), Updated: time.Now()}
		if err := d.WriteRecord(r); err != nil {
			return err
		}
		return d.WriteRunFile(os.Getpid(), store.RunFile{ID: id, Key: key, Gen: 1, Socket: socket, HostStart: start})
	})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { d.RemoveRunFile(os.Getpid()) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				m, err := proto.ReadMsg(c)
				if err != nil || m.T != wire.TypeHello {
					return
				}
				proto.WriteMsg(c, proto.OKReply(m.ID, wire.Welcome{Version: wire.Version, Conversation: id, Gen: 1, Harness: harness.Codex, SpawnTurn: turn}))
			}()
		}
	}()
	return spec, nil
}

// shortDir returns a made state directory under /tmp, short enough for
// the sockets of its run directory.
func shortDir(t *testing.T) store.Dir {
	t.Helper()
	d := store.At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAnOlderServerFallsBackToHeadlessBeforeAnythingIsWritten(t *testing.T) {
	d := shortDir(t)
	spec := newSpec(store.NewID(), t.TempDir())
	spec.Placement = store.PlacementSplit
	// The devtools server of the machine is older than ai.launch: the
	// multiplexer launcher is not ready.
	older := &fakeLauncher{name: "devtools", d: d, ready: fmt.Errorf("%w: devtools does not support ai-launch", ErrUnsupported)}
	older.launch = func(dir, id string, where Placement) (string, error) {
		t.Error("the launcher that was not ready was asked to launch")
		return "", nil
	}
	headless := &fakeLauncher{name: "headless", d: d}
	var took *store.SpawnSpec
	headless.launch = func(dir, id string, where Placement) (string, error) {
		s, err := fakeHost(t, d, id, "turn-1")
		took = s
		return "", err
	}

	started, err := Start(t.Context(), d, DefaultLimits(8*GiB), spec, []Launcher{older}, headless)
	if err != nil {
		t.Fatal(err)
	}
	if started.Launcher != "headless" || started.Pane != "" || started.Welcome.Conversation != spec.ID || started.Welcome.SpawnTurn != "turn-1" {
		t.Fatalf("Start = %+v", started)
	}
	// Both were asked before the spec was written; only headless launched,
	// in the spec's directory, and found the spec there.
	if older.readies != 1 || len(older.specsReady) != 1 || older.specsReady[0] != 0 {
		t.Fatalf("the older server's launcher was asked %d times, seeing %v specs", older.readies, older.specsReady)
	}
	if headless.readies != 1 || headless.specsReady[0] != 0 {
		t.Fatalf("the headless launcher was asked %d times, seeing %v specs", headless.readies, headless.specsReady)
	}
	if want := []string{spec.Cwd + " " + spec.ID + " split"}; strings.Join(headless.launches, "|") != strings.Join(want, "|") {
		t.Fatalf("the headless launcher launched %q, want %q", headless.launches, want)
	}
	if took == nil || took.Prompt != spec.Prompt || took.Parent != spec.Parent {
		t.Fatalf("the host took the spec %+v", took)
	}
	if _, err := d.ReadSpawnSpec(spec.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the spec is still there after the host took it: %v", err)
	}
}

func TestChooseTakesTheFirstReadyLauncherAndHeadlessLast(t *testing.T) {
	d := testDir(t)
	no := &fakeLauncher{name: "tmux", d: d, ready: ErrUnsupported}
	yes := &fakeLauncher{name: "devtools", d: d}
	headless := &fakeLauncher{name: "headless", d: d}
	if got, err := Choose(t.Context(), d, []Launcher{no, yes}, headless); err != nil || got != yes {
		t.Fatalf("Choose = %v, %v; want devtools", got, err)
	}
	if headless.readies != 0 {
		t.Fatal("the headless launcher was asked although devtools was ready")
	}
	if got, err := Choose(t.Context(), d, nil, headless); err != nil || got != headless {
		t.Fatalf("Choose without launchers = %v, %v; want headless", got, err)
	}
	broken := &fakeLauncher{name: "headless", d: d, ready: errors.New("no executable")}
	_, err := Choose(t.Context(), d, []Launcher{no}, broken)
	if err == nil || !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "no executable") {
		t.Fatalf("Choose with nothing ready = %v, want both reasons", err)
	}
}

func TestALaunchThatFailsGivesThePlaceBack(t *testing.T) {
	d := shortDir(t)
	spec := newSpec(store.NewID(), t.TempDir())
	failing := &fakeLauncher{name: "devtools", d: d, launch: func(dir, id string, where Placement) (string, error) {
		if _, err := d.ReadSpawnSpec(id); err != nil {
			t.Errorf("the spec was not there when the launch began: %v", err)
		}
		return "", errors.New("the server went away")
	}}
	headless := &fakeLauncher{name: "headless", d: d}
	if _, err := Start(t.Context(), d, DefaultLimits(8*GiB), spec, []Launcher{failing}, headless); err == nil || !strings.Contains(err.Error(), "went away") {
		t.Fatalf("Start = %v, want the launch's error", err)
	}
	if len(headless.launches) != 0 {
		t.Fatal("a launch that failed for another reason than ErrUnsupported fell back to headless")
	}
	if _, err := d.ReadSpawnSpec(spec.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the spec of a failed launch is still there: %v", err)
	}

	// A launcher found unable only when it launches (a server replaced in
	// between) falls back to headless with the same spec.
	spec = newSpec(store.NewID(), t.TempDir())
	late := &fakeLauncher{name: "devtools", d: d, launch: func(dir, id string, where Placement) (string, error) {
		return "", ErrUnsupported
	}}
	headless.launch = func(dir, id string, where Placement) (string, error) {
		_, err := fakeHost(t, d, id, "turn-1")
		return "", err
	}
	started, err := Start(t.Context(), d, DefaultLimits(8*GiB), spec, []Launcher{late}, headless)
	if err != nil || started.Launcher != "headless" {
		t.Fatalf("Start = %+v, %v; want headless", started, err)
	}
}

func TestASpawnWhoseHostTookTheSpecButDidNotAnswerIsUncertainAndNamesTheChild(t *testing.T) {
	const ready = 300 * time.Millisecond
	d := shortDir(t)

	// No host takes the spec: the spawn failed, and the spec is taken back,
	// so that no host can take it later.
	spec := newSpec(store.NewID(), t.TempDir())
	nobody := &fakeLauncher{name: "headless", d: d}
	begin := time.Now()
	_, err := StartWithin(t.Context(), d, DefaultLimits(8*GiB), spec, nil, nobody, ready)
	if !errors.Is(err, ErrNotReady) || errors.Is(err, ErrUncertain) {
		t.Fatalf("StartWithin with no host = %v, want ErrNotReady and not ErrUncertain", err)
	}
	if spec.ReadyBy.Before(begin.Add(ready)) || spec.ReadyBy.After(time.Now()) {
		t.Fatalf("the spec's ReadyBy is %v, want %v after the start, %v", spec.ReadyBy, ready, begin)
	}
	if _, err := Claim(d, spec.ID, func(*store.SpawnSpec) error { return nil }); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a host that comes after the spawner gave up claims %v, want os.ErrNotExist", err)
	}

	// A host takes the spec, with the spawner's ReadyBy, and writes its
	// record, but has not answered when the spawner gives up: it may be
	// sending the prompt in that very moment. The error says so and names
	// the conversation, so that the caller looks at it before it spawns
	// the task again.
	spec = newSpec(store.NewID(), t.TempDir())
	var took *store.SpawnSpec
	slow := &fakeLauncher{name: "headless", d: d, launch: func(dir, id string, where Placement) (string, error) {
		_, err := Claim(d, id, func(s *store.SpawnSpec) error {
			took = s
			return d.WriteRecord(&store.Record{ID: id, Origin: store.OriginSpawn, Parent: s.Parent, Depth: s.Depth, Created: time.Now(), Updated: time.Now()})
		})
		return "", err
	}}
	_, err = StartWithin(t.Context(), d, DefaultLimits(8*GiB), spec, nil, slow, ready)
	var u *UncertainError
	if !errors.As(err, &u) || !errors.Is(err, ErrUncertain) || !errors.Is(err, ErrNotReady) {
		t.Fatalf("StartWithin with a host that took the spec = %v, want *UncertainError of ErrNotReady", err)
	}
	if u.ID != spec.ID || u.Launcher != "headless" || !strings.Contains(err.Error(), spec.ID) {
		t.Fatalf("the uncertain spawn names %q by %q: %v", u.ID, u.Launcher, err)
	}
	if took == nil || !took.ReadyBy.Equal(spec.ReadyBy) {
		t.Fatalf("the host took the spec %+v, want the ReadyBy %v", took, spec.ReadyBy)
	}
}

func TestWaitReadyGivesUpAfterItsBoundWhenNoChildSaysHello(t *testing.T) {
	d := shortDir(t)
	id := store.NewID()
	// A run file of a live host without an endpoint, and then nothing.
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRunFile(os.Getpid(), store.RunFile{ID: id, Key: store.Key(id), Gen: 1, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	const bound = 300 * time.Millisecond
	begin := time.Now()
	_, err = WaitReady(t.Context(), d, id, bound)
	took := time.Since(begin)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("WaitReady = %v, want ErrNotReady", err)
	}
	if took < bound || took > bound+time.Second {
		t.Fatalf("WaitReady gave up after %v, want after %v", took, bound)
	}

	// The end of ctx ends the wait with ctx's error.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := WaitReady(ctx, d, id, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitReady after the end of ctx = %v", err)
	}
}

// helperLaunched stands for `devtools ai host <id>` as the headless
// launcher starts it. It writes to its standard output one line about how
// it runs, and to its standard error a second one, then exits. Its log is
// the one of the state directory DEVTOOLS_AI_STATE names, so log=true also
// says that the variable reached it:
//
//	args=<its arguments> session=<getsid(0) == getpid()> log=<fd 1 is the log>
//	stdin=<fd 0 is /dev/null> pane=<DEVTOOLS_PANE> cwd=<its directory>
const helperLaunched = "ai-spawn-launched"

func runLaunched(args []string) int {
	sid, err := unix.Getsid(0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "getsid:", err)
		return 2
	}
	id := ""
	if len(args) == 3 {
		id = args[2]
	}
	logPath := store.At(os.Getenv(store.EnvState)).LogPath(id)
	same := func(f *os.File, path string) bool {
		a, err := f.Stat()
		if err != nil {
			return false
		}
		b, err := os.Stat(path)
		return err == nil && os.SameFile(a, b)
	}
	cwd, _ := os.Getwd()
	pane, hasPane := os.LookupEnv(proto.EnvPane)
	fmt.Printf("args=%s session=%v log=%v stdin=%v pane=%q/%v cwd=%s\n",
		strings.Join(args, " "), sid == os.Getpid(), same(os.Stdout, logPath), same(os.Stdin, os.DevNull), pane, hasPane, cwd)
	fmt.Fprintln(os.Stderr, "and its standard error")
	return 0
}

func TestTheHeadlessLauncherStartsAiHostInASessionOfItsOwnWithItsOutputOnTheLog(t *testing.T) {
	d := testDir(t)
	id := store.NewID()
	argv, env := testkit.HelperCommand(helperLaunched)
	h := Headless{
		Dir: d,
		Exe: argv[0],
		// The caller's pane and another state directory, neither of which
		// reaches the child.
		Env: testkit.CleanEnv(t.TempDir(), append(env, proto.EnvPane+"=p1", store.EnvState+"=/elsewhere")...),
	}
	if h.Name() != "headless" {
		t.Fatalf("the headless launcher is named %q", h.Name())
	}
	if err := h.Ready(t.Context(), d); err != nil {
		t.Fatalf("Ready = %v", err)
	}
	cwd := t.TempDir()
	pane, err := h.Launch(t.Context(), d, cwd, id, PlacementSplit)
	if err != nil || pane != "" {
		t.Fatalf("Launch = %q, %v", pane, err)
	}
	logPath := d.LogPath(id)
	var log string
	testkit.Eventually(t, 10*time.Second, "both lines of the child in its log", func() bool {
		b, err := os.ReadFile(logPath)
		log = string(b)
		return err == nil && strings.Count(log, "\n") >= 2
	})
	real, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("args=ai host %s session=true log=true stdin=true pane=\"\"/false cwd=%s\nand its standard error\n", id, real)
	if log != want {
		t.Fatalf("the log holds\n%s\nwant\n%s", log, want)
	}
	fi, err := os.Stat(logPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the log has mode %v (%v)", fi.Mode(), err)
	}
	if fi, err := os.Stat(d.Logs()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the log directory has mode %v (%v)", fi.Mode(), err)
	}

	// An id that is not one starts nothing.
	if _, err := h.Launch(t.Context(), d, cwd, "../escape", PlacementTab); !errors.Is(err, store.ErrInvalidID) {
		t.Fatalf("Launch of a bad id = %v", err)
	}
	// A relative executable is not ready.
	if err := (Headless{Dir: d, Exe: "devtools"}).Ready(t.Context(), d); err == nil {
		t.Fatal("a headless launcher with a relative executable is ready")
	}
}
