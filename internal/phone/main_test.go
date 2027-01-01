package phone

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/config"
	"devtools/internal/devgit"
	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/testkit"
)

// helperServe is the test binary as `devtools phone --device`: a channel
// has a process of its own, which a removal ends.
const helperServe = "phone-serve"

func TestMain(m *testing.M) {
	testkit.RegisterHelper(helperServe, func(args []string) int {
		d, err := Resolve()
		if err != nil {
			panic(err)
		}
		return (&Options{Dir: d, Version: "test"}).Serve(args[0], args[1], os.Stdin, os.Stdout)
	})
	testkit.RunHelper()
	tmp, err := os.MkdirTemp("", "devtools-phone-test")
	if err != nil {
		panic(err)
	}
	if err := testkit.IsolateGit(tmp); err != nil {
		panic(err)
	}
	for _, name := range []string{proto.EnvSocket, proto.EnvPane, store.EnvState, "XDG_RUNTIME_DIR", "SSH_AUTH_SOCK", "DEVTOOLS_ROOT"} {
		os.Unsetenv(name)
	}
	os.Setenv("DEVTOOLS_CONFIG", filepath.Join(tmp, "config"))
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

// rig is a machine of the test's: a home, a state directory, and one
// workspace root.
type rig struct {
	*Options
	t    *testing.T
	home string
	root string
	ai   store.Dir
}

func newRig(t *testing.T) *rig {
	t.Helper()
	home, err := filepath.EvalSymlinks(testkit.ShortTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "s"))
	d, err := Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.make(); err != nil {
		t.Fatal(err)
	}
	ai, err := store.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := ai.Make(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "dev")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, home: home, root: root, ai: ai, Options: &Options{
		Dir: d, Version: "test",
		Roots:  func() ([]string, error) { return []string{root}, nil },
		Push:   func() (*config.PhonePush, error) { return nil, nil },
		Review: devgit.WorktreeReview, Plan: devgit.PlanMerge, Merge: devgit.MergeWorktree,
	}}
}

// pair adds a device as a pairing does, and returns it with its keys.
func (r *rig) pair(name string) (phonewire.Device, *appKeys) {
	r.t.Helper()
	k := newAppKeys(r.t)
	dev := phonewire.Device{ID: randomID(), Name: name, SSHKey: k.ssh(), PushKey: k.push.PublicKey().Bytes(), Paired: time.Now().UnixMilli()}
	if _, err := r.Dir.add(dev); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.Dir.signKey(true); err != nil {
		r.t.Fatal(err)
	}
	return dev, k
}

// ask runs one method over a channel in this process, as the app does.
func (r *rig) ask(dev phonewire.Device, req proto.Typed, in []byte, ok any) (rest []byte, err error) {
	r.t.Helper()
	var stdin, stdout bytes.Buffer
	if err := proto.WriteMsg(&stdin, proto.Request(1, req)); err != nil {
		r.t.Fatal(err)
	}
	stdin.Write(in)
	r.Serve(dev.ID, "call "+req.Type(), &stdin, &stdout)
	line, err := stdout.ReadString('\n')
	if line != phonewire.ReadyLine+"\n" {
		return nil, fmt.Errorf("no ready line: %q, %v", line, err)
	}
	m, err := proto.ReadMsg(&stdout)
	if err != nil {
		return nil, err
	}
	if m.ID != 1 {
		r.t.Errorf("the reply has the id %d", m.ID)
	}
	if m.T == proto.TypeErr {
		e, _ := proto.AsReply(m)
		return nil, &CallError{e.Code, e.Text}
	}
	if ok != nil {
		if err := m.Decode(ok); err != nil {
			r.t.Fatal(err)
		}
	}
	return stdout.Bytes(), nil
}

// wantCode fails unless err has the code.
func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var ce *CallError
	if !errors.As(err, &ce) || ce.Code != code {
		t.Errorf("%s: err = %v, want the code %s", what, err, code)
	} else if ce.Text == "" {
		t.Errorf("%s: the code %s comes without a text", what, code)
	}
}

// project makes a project of devtools with one commit on main, cloned
// from a repository beside the root.
func (r *rig) project(name string) (main string) {
	r.t.Helper()
	origin := filepath.Join(r.home, "origin", name)
	r.write(filepath.Join(origin, "a.go"), "package a\n\nfunc A() int { return 1 }\n")
	r.git(origin, "init", "-q", "-b", "main")
	r.git(origin, "add", ".")
	r.git(origin, "commit", "-q", "-m", "first")
	res, err := devgit.Clone(r.root, origin, name)
	if err != nil {
		r.t.Fatal(err)
	}
	return res.WorktreePath
}

func (r *rig) write(path, text string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) git(dir string, args ...string) string {
	r.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// record writes the record of a conversation that nothing runs.
func (r *rig) record(id, cwd string, change func(*store.Record)) {
	r.t.Helper()
	rec := &store.Record{
		ID: id, Cwd: cwd, Title: "Title", Created: time.Now(), Updated: time.Now(), StatusLast: "idle",
		Segments: []store.Segment{{Harness: harness.Claude, Model: "opus"}},
	}
	if change != nil {
		change(rec)
	}
	if err := r.ai.WriteRecord(rec); err != nil {
		r.t.Fatal(err)
	}
}

// host is a host of the test's: it runs in this process as far as the run
// files say, and answers each request with what answer gives.
type host struct {
	ln net.Listener
	mu sync.Mutex
	// got are the types of the requests.
	got []string
}

func (r *rig) host(id string, features []string, answer func(m proto.Msg) (any, error)) *host {
	r.t.Helper()
	path, err := r.ai.Sockets().Path(store.Key(id), 1)
	if err != nil {
		r.t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		r.t.Fatal(err)
	}
	h := &host{ln: ln}
	r.t.Cleanup(func() { ln.Close(); r.ai.RemoveRunFile(os.Getpid()) })
	r.run(id, path)
	go serve(ln, func(c net.Conn, m proto.Msg) {
		h.mu.Lock()
		h.got = append(h.got, m.T)
		h.mu.Unlock()
		if m.T == wire.TypeHello {
			proto.WriteMsg(c, proto.OKReply(m.ID, wire.Welcome{Version: wire.Version, Conversation: id, Gen: 1, Harness: harness.Claude, Images: true, Features: features}))
			return
		}
		v, err := any(nil), errors.New("nothing answers")
		if answer != nil {
			v, err = answer(m)
		}
		if err != nil {
			proto.WriteMsg(c, proto.ErrReply(m.ID, proto.CodeUnsupported, err.Error()))
			return
		}
		proto.WriteMsg(c, proto.OKReply(m.ID, v))
	})
	return h
}

// run writes the run file of the conversation for this process.
func (r *rig) run(id, socket string) {
	r.t.Helper()
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.ai.WriteRunFile(os.Getpid(), store.RunFile{ID: id, Key: store.Key(id), Gen: 1, Socket: socket, HostStart: start}); err != nil {
		r.t.Fatal(err)
	}
}

func serve(ln net.Listener, answer func(net.Conn, proto.Msg)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			for {
				m, err := proto.ReadMsg(c)
				if err != nil {
					return
				}
				answer(c, m)
			}
		}()
	}
}

// fakeServer is a devtools server of the test's.
type fakeServer struct {
	mu    sync.Mutex
	snap  proto.Snapshot
	opens []proto.AIOpen
	open  func(q proto.AIOpen) (proto.AIOpenResult, error)
}

func (s *fakeServer) set(fn func(*proto.Snapshot)) { s.mu.Lock(); defer s.mu.Unlock(); fn(&s.snap) }

func (r *rig) server(caps ...string) *fakeServer {
	r.t.Helper()
	path, err := proto.SocketPath()
	if err != nil {
		r.t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { ln.Close() })
	s := &fakeServer{}
	go serve(ln, func(c net.Conn, m proto.Msg) {
		switch m.T {
		case proto.TypeHello:
			proto.WriteMsg(c, proto.Encode(proto.Welcome{Gen: proto.Gen, Version: "9.9", Caps: caps}))
		case proto.TypeStateGet:
			s.mu.Lock()
			snap := s.snap
			s.mu.Unlock()
			b, _ := json.Marshal(snap) // a reply has the type ok, not that of a snapshot
			var fields map[string]any
			json.Unmarshal(b, &fields)
			proto.WriteMsg(c, proto.OKReply(m.ID, fields))
		case proto.TypeAIOpen:
			var q proto.AIOpen
			m.Decode(&q)
			s.mu.Lock()
			s.opens = append(s.opens, q)
			open := s.open
			s.mu.Unlock()
			if open == nil {
				open = func(proto.AIOpen) (proto.AIOpenResult, error) {
					return proto.AIOpenResult{Pane: "p1", Tab: "t1", Session: "s1", Started: true}, nil
				}
			}
			res, err := open(q)
			var ce *CallError
			if errors.As(err, &ce) {
				proto.WriteMsg(c, proto.ErrReply(m.ID, ce.Code, ce.Text))
				return
			}
			proto.WriteMsg(c, proto.OKReply(m.ID, res))
		default:
			proto.WriteMsg(c, proto.ErrReply(m.ID, proto.CodeUnsupported, "no"))
		}
	})
	return s
}

// child is a channel in a process of its own.
type child struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufReader
	end chan struct{} // closed when it ended
}

// bufReader reads lines without losing what follows them.
type bufReader struct{ r io.Reader }

func (b *bufReader) line() (string, error) {
	var s []byte
	var one [1]byte
	for {
		if _, err := b.r.Read(one[:]); err != nil {
			return string(s), err
		}
		if one[0] == '\n' {
			return string(s), nil
		}
		s = append(s, one[0])
	}
}

func (r *rig) channel(device, command string) *child {
	r.t.Helper()
	argv, env := testkit.HelperCommand(helperServe, device, command)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		r.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	c := &child{cmd: cmd, in: in, out: &bufReader{out}, end: make(chan struct{})}
	go func() { cmd.Process.Wait(); close(c.end) }()
	r.t.Cleanup(func() { cmd.Process.Kill(); <-c.end; out.Close() })
	return c
}

func (c *child) ended(within time.Duration) bool {
	select {
	case <-c.end:
		return true
	case <-time.After(within):
		return false
	}
}
