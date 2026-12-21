package spawn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// launchFunc is a launcher that does what the function does.
type launchFunc func(dir, id string) error

func (f launchFunc) Launch(_ context.Context, dir, id string) error { return f(dir, id) }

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

func TestASpawnStartsItsHostInTheSpecsDirectoryAndReturnsItsWelcome(t *testing.T) {
	d := shortDir(t)
	spec := newSpec(store.NewID(), t.TempDir())
	var launches []string
	var took *store.SpawnSpec
	welcome, err := Start(t.Context(), d, DefaultLimits(8*GiB), spec, launchFunc(func(dir, id string) error {
		launches = append(launches, dir+" "+id)
		s, err := fakeHost(t, d, id, "turn-1")
		took = s
		return err
	}), 0)
	if err != nil {
		t.Fatal(err)
	}
	if welcome.Conversation != spec.ID || welcome.SpawnTurn != "turn-1" {
		t.Fatalf("Start = %+v", welcome)
	}
	if want := []string{spec.Cwd + " " + spec.ID}; !slices.Equal(launches, want) {
		t.Fatalf("the launcher launched %q, want %q", launches, want)
	}
	if took == nil || took.Prompt != spec.Prompt || took.Parent != spec.Parent {
		t.Fatalf("the host took the spec %+v", took)
	}
	if _, err := d.ReadSpawnSpec(spec.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the spec is still there after the host took it: %v", err)
	}
}

func TestALaunchThatFailsGivesThePlaceBack(t *testing.T) {
	d := shortDir(t)
	spec := newSpec(store.NewID(), t.TempDir())
	_, err := Start(t.Context(), d, DefaultLimits(8*GiB), spec, launchFunc(func(dir, id string) error {
		if _, err := d.ReadSpawnSpec(id); err != nil {
			t.Errorf("the spec was not there when the launch began: %v", err)
		}
		return errors.New("no such program")
	}), 0)
	if err == nil || !strings.Contains(err.Error(), "no such program") || errors.Is(err, ErrUncertain) {
		t.Fatalf("Start = %v, want the launch's error", err)
	}
	if _, err := d.ReadSpawnSpec(spec.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the spec of a failed launch is still there: %v", err)
	}
}

func TestASpawnWhoseHostTookTheSpecButDidNotAnswerIsUncertainAndNamesTheChild(t *testing.T) {
	const ready = 300 * time.Millisecond
	d := shortDir(t)

	// No host takes the spec: the spawn failed, and the spec is taken back,
	// so that no host can take it later.
	spec := newSpec(store.NewID(), t.TempDir())
	nobody := launchFunc(func(dir, id string) error { return nil })
	begin := time.Now()
	_, err := Start(t.Context(), d, DefaultLimits(8*GiB), spec, nobody, ready)
	if !errors.Is(err, ErrNotReady) || errors.Is(err, ErrUncertain) {
		t.Fatalf("Start with no host = %v, want ErrNotReady and not ErrUncertain", err)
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
	slow := launchFunc(func(dir, id string) error {
		_, err := Claim(d, id, func(s *store.SpawnSpec) error {
			took = s
			return d.WriteRecord(&store.Record{ID: id, Origin: store.OriginSpawn, Parent: s.Parent, Depth: s.Depth, Created: time.Now(), Updated: time.Now()})
		})
		return err
	})
	_, err = Start(t.Context(), d, DefaultLimits(8*GiB), spec, slow, ready)
	var u *UncertainError
	if !errors.As(err, &u) || !errors.Is(err, ErrUncertain) || !errors.Is(err, ErrNotReady) {
		t.Fatalf("Start with a host that took the spec = %v, want *UncertainError of ErrNotReady", err)
	}
	if u.ID != spec.ID || !strings.Contains(err.Error(), spec.ID) {
		t.Fatalf("the uncertain spawn names %q: %v", u.ID, err)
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
	cwd := t.TempDir()
	if err := h.Launch(t.Context(), cwd, id); err != nil {
		t.Fatalf("Launch = %v", err)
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
	if err := h.Launch(t.Context(), cwd, "../escape"); !errors.Is(err, store.ErrInvalidID) {
		t.Fatalf("Launch of a bad id = %v", err)
	}
	// A relative executable, which would be looked up from the
	// conversation's directory, starts nothing either.
	if err := (Headless{Dir: d, Exe: "devtools"}).Launch(t.Context(), cwd, id); err == nil {
		t.Fatal("a headless launcher with a relative executable started")
	}
}

func TestTheHeadlessLauncherRunsTheRunningImageAndNotTheLinkItWasStartedBy(t *testing.T) {
	running := platform.RunningExecutable()
	if running == "" {
		t.Skip("the running image cannot be told here")
	}
	if exe, err := (Headless{}).exe(); err != nil || exe != running {
		t.Fatalf("a headless host runs %q (%v), want the running image %q", exe, err, running)
	}
}
