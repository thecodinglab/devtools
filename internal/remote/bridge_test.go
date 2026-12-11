package remote

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devtools/internal/graphics"
	"devtools/internal/pane"
	"devtools/internal/proto"
	"devtools/internal/server/lane"
	"devtools/internal/testkit"
)

// listen opens a unix socket in a short directory.
func listen(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	path := filepath.Join(testkit.ShortTempDir(t), "server.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln, path
}

func accept(t *testing.T, ln *net.UnixListener) net.Conn {
	t.Helper()
	ln.SetDeadline(time.Now().Add(10 * time.Second))
	c, err := ln.Accept()
	if err != nil {
		t.Fatalf("the bridge did not connect: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// noConnection checks that nobody connects to ln for a while.
func noConnection(t *testing.T, ln *net.UnixListener) {
	t.Helper()
	ln.SetDeadline(time.Now().Add(200 * time.Millisecond))
	if c, err := ln.Accept(); err == nil {
		c.Close()
		t.Fatal("something connected to a socket that is not the state socket")
	}
}

// bridgeRun is a Bridge running on pipes.
type bridgeRun struct {
	stdin  *io.PipeWriter
	stdout *bufio.Reader
	done   chan int
	agent  string // the agent of the login
}

func startBridge(t *testing.T, socket string) *bridgeRun {
	t.Helper()
	return startBridgeAgent(t, socket, "")
}

func startBridgeAgent(t *testing.T, socket, agent string) *bridgeRun {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	b := &bridgeRun{stdin: inW, stdout: bufio.NewReader(outR), done: make(chan int, 1), agent: agent}
	go func() {
		code := Bridge(inR, outW, socket, false, b.agent)
		outW.Close()
		b.done <- code
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return b
}

func (b *bridgeRun) ready(t *testing.T) {
	t.Helper()
	line, err := b.stdout.ReadString('\n')
	if err != nil || line != "devtools-bridge-ready 1\n" {
		t.Fatalf("first line %q (%v), want the ready line", line, err)
	}
}

func (b *bridgeRun) exit(t *testing.T) int {
	t.Helper()
	go io.Copy(io.Discard, b.stdout)
	select {
	case code := <-b.done:
		return code
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge did not exit")
		return -1
	}
}

// hello sends body as the first message, framed, and returns what the
// server got for it.
func (b *bridgeRun) hello(t *testing.T, conn net.Conn, body string) map[string]any {
	t.Helper()
	go proto.WriteMsg(b.stdin, proto.Msg{T: proto.TypeHello, Body: []byte(body)})
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	m, err := proto.ReadMsg(conn)
	if err != nil {
		t.Fatalf("the server got no hello: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(m.Body, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func useBridgeClock(t *testing.T) *fakeClock {
	clk := newFakeClock()
	old := bridgeClock
	bridgeClock = clk
	t.Cleanup(func() { bridgeClock = old })
	return clk
}

func TestBridgeRefusesATerminal(t *testing.T) {
	ln, socket := listen(t)
	var stderr bytes.Buffer
	old := bridgeStderr
	bridgeStderr = &stderr
	defer func() { bridgeStderr = old }()
	var stdout bytes.Buffer
	if code := Bridge(strings.NewReader("hello"), &stdout, socket, true, ""); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if got := stderr.String(); got != "devtools bridge is run by devtools over ssh, not by hand\n" {
		t.Fatalf("stderr %q", got)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout %q, want nothing", stdout.String())
	}
	noConnection(t, ln)
}

func TestBridgeReportsNoServer(t *testing.T) {
	dir := testkit.ShortTempDir(t)
	stale := filepath.Join(dir, "stale.sock")
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, socket := range map[string]string{
		"no socket":       filepath.Join(dir, "server.sock"),
		"nothing listens": stale,
		"a relative path": "server.sock",
	} {
		t.Run(name, func(t *testing.T) {
			var stdout bytes.Buffer
			if code := Bridge(strings.NewReader(""), &stdout, socket, false, ""); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			out := stdout.String()
			if !strings.HasPrefix(out, "devtools-bridge-error no-server ") || !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
				t.Fatalf("stdout %q, want one devtools-bridge-error no-server line", out)
			}
			if f := Classify(1, nil, strings.TrimSuffix(out, "\n")); f.Reason != NoServer || !strings.Contains(f.Text, socket) {
				t.Fatalf("the client reads %+v from it", f)
			}
		})
	}
}

func TestBridgeCopiesBytesUntouched(t *testing.T) {
	ln, socket := listen(t)
	b := startBridge(t, socket)
	conn := accept(t, ln)
	b.ready(t)
	b.hello(t, conn, `{"t":"hello","kind":"interactive"}`)

	var all []byte
	for i := 0; i < 4096; i++ {
		for c := 0; c < 256; c++ {
			all = append(all, byte(c))
		}
	}
	up := append(append([]byte(nil), all...), "devtools-bridge-ready 1\n\x1b[?1049h\r\n"...)
	down := append([]byte("\x00\x00\x00\x05{\"t\":"), all...)

	go b.stdin.Write(up)
	got := make([]byte, len(up))
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, up) {
		t.Fatal("bytes from the client reached the server changed")
	}
	go conn.Write(down)
	got = make([]byte, len(down))
	if _, err := io.ReadFull(b.stdout, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, down) {
		t.Fatal("bytes from the server reached the client changed")
	}
	b.stdin.Close()
	if code := b.exit(t); code != 0 {
		t.Fatalf("exit %d after the end of stdin, want 0", code)
	}
}

func TestBridgeExitsWhenItsClientGoesAway(t *testing.T) {
	t.Run("end of stdin", func(t *testing.T) {
		ln, socket := listen(t)
		b := startBridge(t, socket)
		conn := accept(t, ln)
		b.ready(t)
		b.stdin.Close()
		if code := b.exit(t); code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("the socket was not closed: %v", err)
		}
	})
	t.Run("the socket closes", func(t *testing.T) {
		ln, socket := listen(t)
		b := startBridge(t, socket)
		conn := accept(t, ln)
		b.ready(t)
		conn.Close()
		if code := b.exit(t); code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	})
	t.Run("60 s of silence on stdin", func(t *testing.T) {
		clk := useBridgeClock(t)
		ln, socket := listen(t)
		b := startBridge(t, socket)
		conn := accept(t, ln)
		b.ready(t)
		b.hello(t, conn, `{"t":"hello","kind":"interactive"}`)
		clk.waitCalls(t, 1)
		clk.Advance(30 * time.Second)
		// A byte at 30 s: the silence starts again.
		go b.stdin.Write([]byte{0})
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		clk.Advance(30 * time.Second) // the timer of 60 s fires; 30 s were silent
		clk.waitCalls(t, 2)
		select {
		case code := <-b.done:
			t.Fatalf("the bridge exited %d after 30 s of silence", code)
		case <-time.After(50 * time.Millisecond):
		}
		clk.Advance(30 * time.Second)
		if code := b.exit(t); code != 1 {
			t.Fatalf("exit %d after 60 s of silence, want 1", code)
		}
	})
}

func TestBridgeConnectsOnlyToTheStateSocket(t *testing.T) {
	state, socket := listen(t)
	other, otherPath := listen(t)
	// Neither the environment nor any byte the client sends names where
	// the bridge connects.
	t.Setenv("DEVTOOLS_SOCKET", otherPath)
	t.Setenv("XDG_STATE_HOME", filepath.Dir(otherPath))
	b := startBridge(t, socket)
	conn := accept(t, state)
	b.ready(t)
	if got := b.hello(t, conn, `{"t":"hello","socket":"`+otherPath+`"}`); got["socket"] != otherPath {
		t.Fatalf("the hello reached the server as %v", got)
	}
	msg := []byte(otherPath + "\n")
	go b.stdin.Write(msg)
	got := make([]byte, len(msg))
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("the state socket got %q (%v)", got, err)
	}
	noConnection(t, other)
	noConnection(t, state)
	b.stdin.Close()
	if code := b.exit(t); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

// The agent of the hello is the one of the bridge's login, whatever the
// client wrote there; every other field reaches the server as it was, also
// one this build does not know.
func TestBridgePutsTheAgentOfItsLoginInTheHello(t *testing.T) {
	const client = `{"t":"hello","gen":1,"kind":"interactive","remote":true,"agent":"/over/there.sock","idle":1500,"later":{"x":[1,2]}}`
	t.Run("a login that forwards an agent", func(t *testing.T) {
		ln, socket := listen(t)
		b := startBridgeAgent(t, socket, "/tmp/ssh-abc/agent.42")
		conn := accept(t, ln)
		b.ready(t)
		got := b.hello(t, conn, client)
		if got["agent"] != "/tmp/ssh-abc/agent.42" {
			t.Errorf("agent %v, want the login's", got["agent"])
		}
		if got["t"] != "hello" || got["kind"] != "interactive" || got["remote"] != true || got["idle"] != 1500.0 {
			t.Errorf("the hello reached the server as %v", got)
		}
		if later, _ := json.Marshal(got["later"]); string(later) != `{"x":[1,2]}` {
			t.Errorf("an unknown field reached the server as %s", later)
		}
		// after the hello, bytes pass untouched
		go b.stdin.Write([]byte("\x00\x00\x00\x0c{\"t\":\"ping\"}"))
		raw := make([]byte, 16)
		if _, err := io.ReadFull(conn, raw); err != nil || string(raw) != "\x00\x00\x00\x0c{\"t\":\"ping\"}" {
			t.Fatalf("after the hello the server got %q (%v)", raw, err)
		}
	})
	t.Run("a login without an agent", func(t *testing.T) {
		ln, socket := listen(t)
		b := startBridge(t, socket)
		conn := accept(t, ln)
		b.ready(t)
		if got := b.hello(t, conn, client); got["agent"] != nil {
			t.Errorf("agent %v, want none: the client's path names nothing here", got["agent"])
		}
	})
}

func TestBridgeAgent(t *testing.T) {
	for _, c := range []struct{ sock, conn, want string }{
		{"/tmp/ssh-abc/agent.42", "192.168.48.11 51234 192.168.48.10 22", "/tmp/ssh-abc/agent.42"},
		{"/tmp/ssh-abc/agent.42", "", "/tmp/ssh-abc/agent.42"},
		{"", "192.168.48.11 51234 192.168.48.10 22", ""},
		{"agent.42", "192.168.48.11 51234 192.168.48.10 22", ""},
		// a login from this machine to itself forwards the agent devtools
		// hands out here
		{"/tmp/ssh-abc/agent.42", "192.168.48.10 51234 192.168.48.10 22", ""},
		{"/tmp/ssh-abc/agent.42", "::1 51234 ::1 22", ""},
	} {
		if got := BridgeAgent(c.sock, c.conn); got != c.want {
			t.Errorf("BridgeAgent(%q, %q) = %q, want %q", c.sock, c.conn, got, c.want)
		}
	}
}

// The decoder takes "Agent" or "AGENT" for the agent too: no spelling of
// it from the client survives the bridge.
func TestBridgeDropsEverySpellingOfTheAgent(t *testing.T) {
	m := withAgent(proto.Msg{T: proto.TypeHello, Body: []byte(`{"t":"hello","Agent":"/a","AGENT":"/b","aGeNt":"/c","kind":"interactive"}`)}, "/login")
	var h proto.Hello
	if err := m.Decode(&h); err != nil {
		t.Fatal(err)
	}
	if h.Agent != "/login" || h.Kind != "interactive" {
		t.Fatalf("hello decodes as %+v, want the login's agent only", h)
	}
	m = withAgent(proto.Msg{T: proto.TypeHello, Body: []byte(`{"t":"hello","Agent":"/a"}`)}, "")
	var none proto.Hello
	if err := m.Decode(&none); err != nil || none.Agent != "" {
		t.Fatalf("hello decodes as %+v (%v), want no agent", none, err)
	}
}

// A connection the bridge relays comes from another machine, whatever its
// hello says: the server takes what only a program of its own machine may
// do (ai.host, a pane of a one-shot, the nesting check) by remote alone.
func TestTheBridgeMakesEveryHelloRemote(t *testing.T) {
	for name, body := range map[string]string{
		"remote omitted":         `{"t":"hello","gen":1,"kind":"oneshot"}`,
		"remote false":           `{"t":"hello","gen":1,"kind":"oneshot","remote":false}`,
		"another spelling false": `{"t":"hello","gen":1,"kind":"oneshot","Remote":false,"REMOTE":false}`,
		"remote true":            `{"t":"hello","gen":1,"kind":"oneshot","remote":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			ln, socket := listen(t)
			b := startBridge(t, socket)
			conn := accept(t, ln)
			b.ready(t)
			got := b.hello(t, conn, body)
			raw, _ := json.Marshal(got)
			var h proto.Hello
			if err := json.Unmarshal(raw, &h); err != nil {
				t.Fatal(err)
			}
			if !h.Remote || h.Kind != proto.KindOneshot || h.Gen != 1 {
				t.Fatalf("the hello reached the server as %s, want it remote and otherwise as it was", raw)
			}
		})
	}
}

// bridgeImageSource is a pane with one image, as the server's lane reads
// it.
type bridgeImageSource struct{ data []byte }

func (s bridgeImageSource) Snapshot(int64, bool) pane.Snap {
	return pane.Snap{Cols: 10, Rows: 1, Lines: []string{"image"}}
}

func (s bridgeImageSource) Images() []pane.ImageInfo {
	return []pane.ImageInfo{{ID: 3, DataGen: 1, PlaceGen: 2, Format: proto.ImagePNG, Size: len(s.data),
		Placements: []graphics.Placement{{Cols: 8, Rows: 4}}}}
}

func (s bridgeImageSource) ImageData(id uint32, gen uint64) ([]byte, bool) {
	return s.data, id == 3 && gen == 1
}

// The bridge copies the server's bytes as they are, so an image the lane
// of a graphics connection sends in chunks reaches the window whole: each
// chunk a message of its own, under the message limit, in order, then the
// placement.
func TestAnImageOfSixMiBCrossesTheBridgeInChunks(t *testing.T) {
	ln, socket := listen(t)
	b := startBridge(t, socket)
	conn := accept(t, ln)
	b.ready(t)
	b.hello(t, conn, `{"t":"hello","gen":1,"kind":"interactive","caps":["graphics"]}`)

	data := []byte("\x89PNG\r\n\x1a\n")
	for len(data) < 6<<20 {
		data = append(data, byte(len(data)%251))
	}
	l := lane.New(lane.Options{Graphics: true})
	ran := make(chan error, 1)
	go func() { ran <- l.Run(conn) }()
	l.Show(nil, map[string]lane.Source{"p1": bridgeImageSource{data: data}})

	type result struct {
		got    []byte
		chunks int
		place  proto.ImagePlace
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		for {
			m, err := proto.ReadMsg(b.stdout)
			if err != nil {
				r.err = err
				done <- r
				return
			}
			switch m.T {
			case proto.TypeImagePut:
				var q proto.ImagePut
				if err := m.Decode(&q); err != nil || q.Check() != nil || q.Off != len(r.got) || q.Size != len(data) {
					r.err = fmt.Errorf("image.put at %d after %d bytes: %v %v", q.Off, len(r.got), err, q.Check())
					done <- r
					return
				}
				if len(m.Body) >= proto.MaxMessage {
					r.err = fmt.Errorf("a chunk of %d bytes", len(m.Body))
				}
				r.got = append(r.got, q.Data...)
				r.chunks++
			case proto.TypeImagePlace:
				m.Decode(&r.place)
				done <- r
				return
			}
		}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the image did not cross the bridge")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !bytes.Equal(r.got, data) || r.chunks != 6 {
		t.Fatalf("%d bytes in %d chunks crossed, want the %d bytes of the image in 6", len(r.got), r.chunks, len(data))
	}
	if r.place.Pane != "p1" || r.place.ID != 3 || len(r.place.Placements) != 1 || r.place.Placements[0].Cols != 8 {
		t.Fatalf("the placement crossed as %+v", r.place)
	}
	l.Close(0)
	conn.Close()
	<-ran
	b.stdin.Close()
	b.exit(t)
}
