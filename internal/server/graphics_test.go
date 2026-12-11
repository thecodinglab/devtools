package server

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"

	"devtools/internal/pane"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
)

func init() {
	testkit.RegisterHelper("graphicspane", helperGraphicsPane)
	testkit.RegisterHelper("graphicsprobe", helperGraphicsProbe)
}

// graphicsImage is the image the helper graphicspane transmits: a PNG
// signature and a pattern, one and a half chunks of image.put long.
func graphicsImage() []byte {
	b := []byte("\x89PNG\r\n\x1a\n")
	for i := len(b); i < 3*proto.MaxImageChunk/2; i++ {
		b = append(b, byte(i%251))
	}
	return b
}

// helperGraphicsPane puts its terminal in raw mode, transmits
// graphicsImage as image 7 with a virtual placement of 4 by 2 cells, in
// chunks of 4096 base64 bytes as kitty's own clients do, and prints
// "ready". Then, for every byte of input: "q" writes the kitty graphics
// query of one RGB pixel and DA1, reads until DA1 is answered and prints
// "answer <n> kitty" when the query was answered first, "answer <n>
// plain" when it was not; "d" deletes image 7 and prints "deleted".
func helperGraphicsPane(args []string) int {
	if fd := os.Stdin.Fd(); term.IsTerminal(fd) {
		term.MakeRaw(fd)
	}
	enc := base64.StdEncoding.EncodeToString(graphicsImage())
	for first := true; len(enc) > 0; first = false {
		n := min(len(enc), 4096)
		keys := "m=1,q=2"
		if n == len(enc) {
			keys = "m=0,q=2"
		}
		if first {
			keys = "a=T,U=1,f=100,i=7,c=4,r=2," + keys
		}
		os.Stdout.WriteString("\x1b_G" + keys + ";" + enc[:n] + "\x1b\\")
		enc = enc[n:]
	}
	os.Stdout.WriteString("ready\r\n")
	buf := make([]byte, 256)
	for n := 1; ; {
		if _, err := os.Stdin.Read(buf[:1]); err != nil {
			return 0
		}
		switch buf[0] {
		case 'd':
			os.Stdout.WriteString("\x1b_Ga=d,d=I,i=7,q=2\x1b\\deleted\r\n")
		case 'q':
			os.Stdout.WriteString("\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c")
			var got []byte
			for {
				k, err := os.Stdin.Read(buf)
				got = append(got, buf[:k]...)
				if i := bytes.Index(got, []byte("\x1b[?")); i >= 0 && bytes.IndexByte(got[i:], 'c') > 0 {
					break
				}
				if err != nil {
					return 0
				}
			}
			kind := "plain"
			if bytes.HasPrefix(got, []byte("\x1b_G")) {
				kind = "kitty"
			}
			fmt.Printf("answer %d %s\r\n", n, kind)
			n++
		}
	}
}

// graphicsPanes makes the server's panes real ones that run the helper
// graphicspane, with the server's image budget.
func graphicsPanes(o *Options) {
	argv, env := testkit.HelperCommand("graphicspane")
	o.NewPane = func(po pane.Options) Pane {
		po.Argv, po.Arg0 = argv, ""
		po.Env = append(po.Env, env...)
		return pane.Start(po)
	}
}

// imageMessages returns the image messages c received from index from on.
func imageMessages(c *prototest.Client, from int) []proto.Msg {
	var out []proto.Msg
	for _, m := range c.Received()[from:] {
		switch m.T {
		case proto.TypeImagePut, proto.TypeImagePlace, proto.TypeImageDel:
			out = append(out, m)
		}
	}
	return out
}

func TestAPaneAnswersTheKittyQueryOnlyWhileEveryWindowThatShowsItDrawsImages(t *testing.T) {
	// A program told that images are shown draws kitty placeholders, which
	// a window that draws no images shows as blanks: one such window among
	// the pane's viewers is enough to leave the query unanswered.
	ts := newTestServer(t, graphicsPanes)
	plain := ts.interactive()
	v := plain.View(proto.ViewSet{Dir: ts.dir, Name: "work", Cols: 80, Rows: 24})
	p := v.Panes[0]
	plain.WaitFor(p, "ready")
	n := 0
	ask := func(c *prototest.Client, want, when string) {
		t.Helper()
		n++
		c.Type(p, "q")
		kitty, other := fmt.Sprintf("answer %d kitty", n), fmt.Sprintf("answer %d plain", n)
		s := c.WaitScreen(p, "the answer to query "+fmt.Sprint(n), func(s golden.Screen) bool {
			return s.Contains(kitty) || s.Contains(other)
		})
		if !s.Contains(fmt.Sprintf("answer %d %s", n, want)) {
			t.Fatalf("%s the program's query was answered otherwise than %s:\n%s", when, want, s.Plain())
		}
	}
	show := func(c *prototest.Client) {
		t.Helper()
		ts.view(c, v.Session, 80, 24)
		ts.sync(c)
	}
	clear := func(c *prototest.Client) {
		t.Helper()
		c.Send(proto.ViewClear{})
		ts.sync(c)
	}
	ask(plain, "plain", "with a window that draws no images")

	g := ts.interactiveWith(proto.CapGraphics)
	show(g)
	ask(g, "plain", "while a plain window shows the pane beside a graphics one")

	clear(plain)
	ask(g, "kitty", "while the graphics window shows the pane alone")

	clear(g)
	show(plain)
	ask(plain, "plain", "after the graphics window cleared its view")

	clear(plain)
	show(g)
	ask(g, "kitty", "with the graphics window back alone")

	show(plain)
	ask(g, "plain", "once a plain window shows the pane again")
	clear(plain)
	ask(g, "kitty", "once the plain window left again")

	g2 := ts.interactiveWith(proto.CapGraphics)
	show(g2)
	g.Close()
	testkit.Eventually(t, 10*time.Second, "the graphics window's connection ended", func() bool { return ts.connsOnTheLoop() == 2 })
	ask(g2, "kitty", "after one of two graphics windows' connection ended")
	g2.Close()
	testkit.Eventually(t, 10*time.Second, "the other graphics window's connection ended", func() bool { return ts.connsOnTheLoop() == 1 })
	show(plain)
	ask(plain, "plain", "after every graphics window's connection ended")
}

func TestAProgramsImageReachesAGraphicsConnectionAndNotAPlainOne(t *testing.T) {
	ts := newTestServer(t, graphicsPanes)
	plain := ts.interactive()
	v := plain.View(proto.ViewSet{Dir: ts.dir, Name: "work", Cols: 80, Rows: 24})
	p := v.Panes[0]
	plain.WaitFor(p, "ready")
	g := ts.interactiveWith(proto.CapGraphics)
	ts.view(g, v.Session, 80, 24)

	// received checks the image as it came from index from on: its chunks
	// in order, then its placement.
	received := func(from int) int {
		t.Helper()
		g.WaitMessage(proto.TypeImagePlace, from)
		var data []byte
		var ms []proto.Msg
		for _, m := range imageMessages(g, from) {
			ms = append(ms, m)
			switch m.T {
			case proto.TypeImagePut:
				var q proto.ImagePut
				if err := m.Decode(&q); err != nil || q.Check() != nil {
					t.Fatalf("image.put %s: %v", m.Body[:min(len(m.Body), 200)], err)
				}
				if q.Pane != p || q.ID != 7 || q.Format != proto.ImagePNG || q.Off != len(data) {
					t.Fatalf("image.put of pane %s image %d format %d at %d after %d bytes", q.Pane, q.ID, q.Format, q.Off, len(data))
				}
				data = append(data, q.Data...)
			case proto.TypeImagePlace:
				var q proto.ImagePlace
				m.Decode(&q)
				want := []proto.ImagePlacement{{Cols: 4, Rows: 2}}
				if q.Pane != p || q.ID != 7 || fmt.Sprint(q.Placements) != fmt.Sprint(want) {
					t.Fatalf("image.place %+v, want %v", q, want)
				}
				if !bytes.Equal(data, graphicsImage()) {
					t.Fatalf("the chunks carry %d bytes that are not the program's image", len(data))
				}
				return len(ms)
			default:
				t.Fatalf("a %s among the image's chunks", m.T)
			}
		}
		t.Fatal("no placement")
		return 0
	}
	if n := received(0); n != 3 {
		t.Errorf("the image came in %d messages, want two chunks and a placement", n)
	}

	// The window lost its images and asks for them again.
	from := len(g.Received())
	g.Send(proto.ImageResend{})
	received(from)

	// The program deletes it.
	from = len(g.Received())
	plain.Type(p, "d")
	var del proto.ImageDel
	g.WaitMessage(proto.TypeImageDel, from).Decode(&del)
	if del.Pane != p || del.ID != 7 {
		t.Fatalf("image.del %+v", del)
	}

	ts.sync(plain)
	plain.WaitFor(p, "deleted")
	if ms := imageMessages(plain, 0); len(ms) != 0 {
		t.Fatalf("a connection without graphics got %d image messages, the first %s", len(ms), ms[0].T)
	}
}

// helperGraphicsProbe puts its terminal in raw mode and, as its first
// output, writes the kitty graphics query of one RGB pixel and DA1, as
// devtools ai does as it starts; once DA1 is answered it prints "probe
// kitty" when the query was answered first, "probe plain" when it was
// not. Then the first byte of input makes it print "bye" and end by
// SIGTERM.
func helperGraphicsProbe(args []string) int {
	if fd := os.Stdin.Fd(); term.IsTerminal(fd) {
		term.MakeRaw(fd)
	}
	os.Stdout.WriteString("\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c")
	buf := make([]byte, 256)
	var got []byte
	for {
		k, err := os.Stdin.Read(buf)
		got = append(got, buf[:k]...)
		if i := bytes.Index(got, []byte("\x1b[?")); i >= 0 && bytes.IndexByte(got[i:], 'c') > 0 {
			break
		}
		if err != nil {
			return 1
		}
	}
	kind := "plain"
	if bytes.HasPrefix(got, []byte("\x1b_G")) {
		kind = "kitty"
	}
	fmt.Printf("probe %s\r\n", kind)
	os.Stdin.Read(buf[:1])
	os.Stdout.WriteString("bye\r\n")
	// A program killed by a signal stays as an exited pane, which Enter
	// starts again; one that exits by itself closes its pane.
	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {}
}

// probed reports whether the helper graphicsprobe in p printed its
// answer.
func probed(p *pane.Pane) bool {
	return strings.Contains(strings.Join(p.Snapshot(0, false).Lines, "\n"), "probe ")
}

func TestAProgramThatAsksAsItStartsIsAnsweredWhenAGraphicsWindowOpensIt(t *testing.T) {
	// The server starts a pane before the window that opens it is among
	// its viewers. Here the loop goes on only once the program had its
	// answer, as a loop slower than the program would: the answer must
	// not depend on how soon the window is counted.
	argv, env := testkit.HelperCommand("graphicsprobe")
	ts := newTestServer(t, func(o *Options) {
		o.NewPane = func(po pane.Options) Pane {
			po.Argv, po.Arg0 = argv, ""
			po.Env = append(po.Env, env...)
			p := pane.Start(po)
			for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && !probed(p); {
				time.Sleep(5 * time.Millisecond)
			}
			return p
		}
	})
	answer := func(c *prototest.Client, p, when string) string {
		t.Helper()
		s := c.WaitScreen(p, "the program's answer "+when, func(s golden.Screen) bool {
			return s.Contains("probe ") && !s.Contains("bye")
		})
		if s.Contains("probe kitty") {
			return "kitty"
		}
		return "plain"
	}

	g := ts.interactiveWith(proto.CapGraphics)
	v := g.View(proto.ViewSet{Dir: ts.dir, Name: "work", Cols: 80, Rows: 24})
	p := v.Panes[0]
	if got := answer(g, p, "as a graphics window opens the session"); got != "kitty" {
		t.Errorf("a program started for a graphics window was answered %s, not as kitty", got)
	}

	// Enter on the exited pane starts the program again, its viewer kept.
	g.Type(p, "x")
	g.WaitState("the pane is exited", func(st proto.State) bool { return st.Panes[p].State == proto.PaneExited })
	g.WaitFor(p, "bye")
	g.Key(p, "enter", 0, "")
	g.WaitState("the pane runs again", func(st proto.State) bool { return st.Panes[p].State == proto.PaneRunning })
	if got := answer(g, p, "after the respawn"); got != "kitty" {
		t.Errorf("a program started again under a graphics window was answered %s, not as kitty", got)
	}

	// A window that draws no images gets a program that is told so.
	plain := ts.interactive()
	other := mkdir(t, filepath.Join(filepath.Dir(ts.dir), "other"))
	w := plain.View(proto.ViewSet{Dir: other, Name: "other", Cols: 80, Rows: 24})
	if got := answer(plain, w.Panes[0], "as a plain window opens a session"); got != "plain" {
		t.Errorf("a program started for a window without graphics was answered %s", got)
	}
}

func TestAChangeOfAPaneRightAfterTheLaneShowsItReachesTheWindow(t *testing.T) {
	// The lane of a window looks at a pane as soon as it shows it. A
	// change the pane makes after that look and before the window is
	// among the pane's viewers would reach no lane, and a pane that then
	// stays quiet would never be sent it: a frame here, an image the
	// same way.
	ts := newTestServer(t)
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a := ts.interactive()
	changed := make(chan bool, 1)
	afterLaneShow = func(cn *conn) {
		if cn.shown[p] == nil || len(changed) > 0 {
			return
		}
		// The lane's first frame of the pane is out: Run looked.
		end := time.Now().Add(10 * time.Second)
		for time.Now().Before(end) {
			if fs, _ := messagesOf(a, 0, proto.TypeFrame); len(fs) > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		ts.panes.get(p).write(0, "changed right after the show")
		changed <- true
	}
	t.Cleanup(func() { afterLaneShow = nil })
	ts.view(a, s, 80, 24)
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatal("the pane was not changed after the lane showed it")
	}
	a.WaitFor(p, "changed right after the show")
}
