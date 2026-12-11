package lane

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"devtools/internal/graphics"
	"devtools/internal/pane"
	"devtools/internal/proto"
	"devtools/internal/vt"
)

// TestMain keeps the tests hermetic: nothing of the developer's environment
// that names a socket or a state directory reaches them.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "devtools-lane-test")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{proto.EnvSocket, proto.EnvPane, proto.EnvTTY, "XDG_STATE_HOME", "DEVTOOLS_CONFIG", "DEVTOOLS_MULTIPLEXER"} {
		os.Unsetenv(name)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// fakeSource is a pane as the lane sees it. Snapshot returns the current
// screen; while scrolled it returns rows named after their absolute line.
type fakeSource struct {
	mu    sync.Mutex
	snap  pane.Snap
	calls []call
	block chan struct{} // when not nil, Snapshot waits for it to be closed
	enter chan struct{} // when not nil, Snapshot signals it before blocking
}

type call struct {
	top      int64
	scrolled bool
}

func newSource(cols int, lines ...string) *fakeSource {
	return &fakeSource{snap: pane.Snap{
		Cols: cols, Rows: len(lines),
		Lines:  append([]string(nil), lines...),
		Cursor: vt.Cursor{X: 0, Y: 0, Visible: true, Shape: "block"},
		First:  0, Base: 1000,
	}}
}

func (f *fakeSource) set(change func(*pane.Snap)) {
	f.mu.Lock()
	change(&f.snap)
	f.mu.Unlock()
}

func (f *fakeSource) Snapshot(top int64, scrolled bool) pane.Snap {
	f.mu.Lock()
	block, enter := f.block, f.enter
	f.calls = append(f.calls, call{top, scrolled})
	f.mu.Unlock()
	if enter != nil {
		select {
		case enter <- struct{}{}:
		default:
		}
	}
	if block != nil {
		<-block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.snap
	s.Lines = append([]string(nil), f.snap.Lines...)
	if scrolled {
		s.Scrolled, s.Top = true, top
		for y := range s.Lines {
			s.Lines[y] = fmt.Sprintf("line %d", top+int64(y))
		}
	}
	return s
}

func (f *fakeSource) lastCall() call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

// peer is the client end of a connection: it reads every message the lane
// writes, once started.
type peer struct {
	conn net.Conn
	mu   sync.Mutex
	msgs []got
	done chan struct{}
}

type got struct {
	msg proto.Msg
	at  time.Time
}

func (p *peer) start() {
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		for {
			m, err := proto.ReadMsg(p.conn)
			if err != nil {
				return
			}
			p.mu.Lock()
			p.msgs = append(p.msgs, got{m, time.Now()})
			p.mu.Unlock()
		}
	}()
}

func (p *peer) all() []got {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]got(nil), p.msgs...)
}

func (p *peer) frames(t *testing.T) []proto.Frame {
	t.Helper()
	var out []proto.Frame
	for _, g := range p.all() {
		if g.msg.T == proto.TypeFrame {
			out = append(out, decodeFrame(t, g.msg))
		}
	}
	return out
}

func decodeFrame(t *testing.T, m proto.Msg) proto.Frame {
	t.Helper()
	var f proto.Frame
	if err := m.Decode(&f); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return f
}

// fixture is a lane running on one end of a net.Pipe and a peer on the
// other. Inside a synctest bubble everything about time is the fake clock.
type fixture struct {
	l    *Lane
	p    *peer
	errc chan error
}

func run(t *testing.T, o Options, reading bool) *fixture {
	t.Helper()
	a, b := net.Pipe()
	fx := &fixture{l: New(o), p: &peer{conn: b}, errc: make(chan error, 1)}
	go func() { fx.errc <- fx.l.Run(a) }()
	if reading {
		fx.p.start()
	}
	t.Cleanup(func() {
		fx.l.Close(0)
		a.Close()
		b.Close()
		<-fx.errc
		if fx.p.done != nil {
			<-fx.p.done
		}
	})
	return fx
}

func ok(id uint64) proto.Msg { return proto.OKReply(id, nil) }

func show(t *testing.T, l *Lane, m *proto.Msg, panes map[string]Source) {
	t.Helper()
	if !l.Show(m, panes) {
		t.Fatal("Show returned false")
	}
}

func lineMap(f proto.Frame) map[int]string {
	m := map[int]string{}
	for _, ln := range f.Lines {
		m[ln.Y] = ln.S
	}
	return m
}

func TestControlMessagesKeepTheirOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "a", "b")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		for i := 1; i <= 500; i++ {
			if !fx.l.Send(ok(uint64(i))) {
				t.Fatalf("Send %d returned false", i)
			}
			if i%50 == 0 {
				src.set(func(s *pane.Snap) { s.Lines[0] = fmt.Sprint(i) })
				fx.l.Dirty("p1")
				time.Sleep(time.Millisecond)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		var ids []uint64
		frames := 0
		for _, g := range fx.p.all() {
			switch g.msg.T {
			case proto.TypeOK:
				ids = append(ids, g.msg.ID)
			case proto.TypeFrame:
				frames++
			}
		}
		if len(ids) != 500 {
			t.Fatalf("got %d control messages, want 500", len(ids))
		}
		for i, id := range ids {
			if id != uint64(i+1) {
				t.Fatalf("control message %d has id %d, want %d", i, id, i+1)
			}
		}
		if frames < 2 {
			t.Fatalf("got %d frames between the control messages, want several", frames)
		}
	})
}

func TestControlIsWrittenBeforePendingFrames(t *testing.T) {
	t.Run("queued while a frame is being written", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := run(t, Options{}, false)
			src := newSource(10, "one")
			show(t, fx.l, nil, map[string]Source{"p1": src})
			synctest.Wait() // Run is blocked writing frame 1: nobody reads
			src.set(func(s *pane.Snap) { s.Lines[0] = "two" })
			fx.l.Dirty("p1")
			fx.l.Send(ok(7))
			fx.p.start()
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			var order []string
			for _, g := range fx.p.all() {
				if g.msg.T == proto.TypeFrame {
					f := decodeFrame(t, g.msg)
					order = append(order, fmt.Sprintf("frame %d %s", f.Seq, lineMap(f)[0]))
				} else {
					order = append(order, g.msg.T)
				}
			}
			want := []string{"frame 1 one", "ok", "frame 2 two"}
			if strings.Join(order, ", ") != strings.Join(want, ", ") {
				t.Fatalf("order %q, want %q", order, want)
			}
		})
	})
	t.Run("queued while a frame is being built", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := run(t, Options{}, true)
			src := newSource(10, "one")
			src.block = make(chan struct{})
			show(t, fx.l, nil, map[string]Source{"p1": src})
			synctest.Wait() // Run is inside Snapshot
			fx.l.Send(ok(7))
			close(src.block)
			synctest.Wait()
			all := fx.p.all()
			if len(all) != 2 || all[0].msg.T != proto.TypeOK || all[1].msg.T != proto.TypeFrame {
				var ts []string
				for _, g := range all {
					ts = append(ts, g.msg.T)
				}
				t.Fatalf("messages %q, want ok then frame", ts)
			}
		})
	})
}

func TestFirstFrameAfterShowIsFullWithSeqOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "a", "", "c")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()
		src.set(func(s *pane.Snap) { s.Lines[1] = "b" })
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		m := ok(1)
		show(t, fx.l, &m, map[string]Source{"p1": src})
		synctest.Wait()

		all := fx.p.all()
		if len(all) != 4 {
			t.Fatalf("got %d messages, want 4", len(all))
		}
		first := decodeFrame(t, all[0].msg)
		if first.Seq != 1 || !first.Full || first.Pane != "p1" || first.Cols != 10 || first.Rows != 3 {
			t.Fatalf("first frame %+v, want seq 1, full, p1 10x3", first)
		}
		if len(first.Lines) != 3 || first.Lines[0] != (proto.Line{Y: 0, S: "a"}) ||
			first.Lines[1] != (proto.Line{Y: 1, S: ""}) || first.Lines[2] != (proto.Line{Y: 2, S: "c"}) {
			t.Fatalf("first frame lines %+v, want every row including the blank one", first.Lines)
		}
		second := decodeFrame(t, all[1].msg)
		if second.Seq != 2 || second.Full {
			t.Fatalf("second frame seq %d full %v, want 2 and partial", second.Seq, second.Full)
		}
		if all[2].msg.T != proto.TypeOK {
			t.Fatalf("third message %s, want the message of Show", all[2].msg.T)
		}
		again := decodeFrame(t, all[3].msg)
		if again.Seq != 1 || !again.Full || len(again.Lines) != 3 {
			t.Fatalf("frame after the second Show %+v, want seq 1 and full", again)
		}
	})
}

func TestOnlyChangedRowsAreSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(20, "r0", "r1", "r2", "r3", "r4")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()
		src.set(func(s *pane.Snap) {
			s.Lines[1] = "\x1b[0;1mbold\x1b[0m"
			s.Lines[3] = ""
		})
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		fs := fx.p.frames(t)
		if len(fs) != 2 {
			t.Fatalf("got %d frames, want 2", len(fs))
		}
		f := fs[1]
		want := []proto.Line{{Y: 1, S: "\x1b[0;1mbold\x1b[0m"}, {Y: 3, S: ""}}
		if f.Full || len(f.Lines) != 2 || f.Lines[0] != want[0] || f.Lines[1] != want[1] {
			t.Fatalf("frame full %v lines %+v, want partial %+v", f.Full, f.Lines, want)
		}
	})
}

func TestNothingIsSentWhenNothingChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "same")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		for range 20 {
			fx.l.Dirty("p1")
			time.Sleep(10 * time.Millisecond)
		}
		synctest.Wait()
		if all := fx.p.all(); len(all) != 1 {
			t.Fatalf("got %d messages, want only the first frame", len(all))
		}
		// A change of a mode that is not on the wire is no change either.
		src.set(func(s *pane.Snap) { s.Modes.MouseSGR = true; s.Modes.Paste = true })
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if all := fx.p.all(); len(all) != 1 {
			t.Fatalf("got %d messages after a change of a mode the wire does not carry, want 1", len(all))
		}
	})
}

func TestCursorOrModeChangeAloneIsAFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "x", "y")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()

		src.set(func(s *pane.Snap) { s.Cursor.X, s.Cursor.Y = 3, 1 })
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		src.set(func(s *pane.Snap) { s.Modes.Alt = true; s.Modes.Mouse = "drag"; s.Modes.Kitty = 3 })
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()

		fs := fx.p.frames(t)
		if len(fs) != 3 {
			t.Fatalf("got %d frames, want 3", len(fs))
		}
		c := fs[1]
		if c.Full || len(c.Lines) != 0 || c.Cursor.X != 3 || c.Cursor.Y != 1 || !c.Cursor.Visible {
			t.Fatalf("cursor frame %+v, want no rows and the cursor at 3,1", c)
		}
		m := fs[2]
		if m.Full || len(m.Lines) != 0 || m.Modes != (proto.Modes{Alt: true, Mouse: "drag", Keys: 3}) {
			t.Fatalf("mode frame %+v, want no rows and the new modes", m)
		}
		// The empty list is on the wire as [], not null.
		for _, g := range fx.p.all()[1:] {
			if !strings.Contains(string(g.msg.Body), `"lines":[]`) {
				t.Fatalf("frame body %s has no empty lines list", g.msg.Body)
			}
		}
	})
}

func TestAtMostOneFramePerPanePerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 16 * time.Millisecond
		fx := run(t, Options{FrameInterval: interval}, true)
		src := newSource(10, "0")
		start := time.Now()
		show(t, fx.l, nil, map[string]Source{"p1": src})
		for i := 1; i <= 200; i++ {
			src.set(func(s *pane.Snap) { s.Lines[0] = fmt.Sprint(i) })
			fx.l.Dirty("p1")
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		all := fx.p.all()
		if !all[0].at.Equal(start) {
			t.Fatalf("first frame at %v, want at once", all[0].at.Sub(start))
		}
		for i := 1; i < len(all); i++ {
			if gap := all[i].at.Sub(all[i-1].at); gap < interval {
				t.Fatalf("frames %d and %d are %v apart, less than %v", i-1, i, gap, interval)
			}
		}
		if n := len(all); n > 200/16+2 {
			t.Fatalf("got %d frames in 200 ms, want at most %d", n, 200/16+2)
		}
		last := decodeFrame(t, all[len(all)-1].msg)
		if lineMap(last)[0] != "200" {
			t.Fatalf("last frame shows %q, want the newest screen 200", lineMap(last)[0])
		}

		// A pane whose last frame is older than the interval gets its next
		// frame at once: a typed character waits for no timer.
		before := len(all)
		at := time.Now()
		src.set(func(s *pane.Snap) { s.Lines[0] = "typed" })
		fx.l.Dirty("p1")
		synctest.Wait()
		all = fx.p.all()
		if len(all) != before+1 || !all[len(all)-1].at.Equal(at) {
			t.Fatalf("after an idle interval the frame came at %v, want at once", all[len(all)-1].at.Sub(at))
		}
	})
}

func TestASlowReaderGetsTheNewestScreenNotABacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, false)
		src := newSource(10, "start")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait() // frame 1 is stuck in the pipe
		for i := 1; i <= 1000; i++ {
			src.set(func(s *pane.Snap) { s.Lines[0] = fmt.Sprint(i) })
			fx.l.Dirty("p1")
			time.Sleep(time.Millisecond)
		}
		fx.p.start()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		fs := fx.p.frames(t)
		if len(fs) != 2 {
			t.Fatalf("got %d frames, want the stuck one and the newest", len(fs))
		}
		if got := lineMap(fs[1])[0]; got != "1000" || fs[1].Seq != 2 {
			t.Fatalf("second frame seq %d shows %q, want seq 2 with the newest screen 1000", fs[1].Seq, got)
		}
	})
}

func TestFrameIsSplitAtOneMiBWithMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		const rows, width = 100, 40000
		lines := make([]string, rows)
		for y := range lines {
			lines[y] = strings.Repeat(string(rune('a'+y%26)), width)
		}
		src := newSource(width, lines...)
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()
		all := fx.p.all()
		if len(all) < 4 {
			t.Fatalf("got %d pieces for %d bytes of rows, want at least 4", len(all), rows*width)
		}
		next := 0
		for i, g := range all {
			if len(g.msg.Body) > proto.FramePiece+width+pieceBase {
				t.Fatalf("piece %d has %d bytes, above the 1 MiB mark plus one row", i, len(g.msg.Body))
			}
			f := decodeFrame(t, g.msg)
			if f.Seq != 1 || !f.Full || f.Rows != rows {
				t.Fatalf("piece %d: seq %d full %v rows %d, want seq 1, full, %d rows", i, f.Seq, f.Full, f.Rows, rows)
			}
			if f.More != (i < len(all)-1) {
				t.Fatalf("piece %d of %d has more %v", i, len(all), f.More)
			}
			for _, ln := range f.Lines {
				if ln.Y != next || ln.S != lines[next] {
					t.Fatalf("piece %d has row %d, want row %d", i, ln.Y, next)
				}
				next++
			}
		}
		if next != rows {
			t.Fatalf("the pieces hold %d rows, want %d", next, rows)
		}
	})
}

func TestSizeChangeForcesAFullFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "a", "b", "c")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()
		src.set(func(s *pane.Snap) { s.Rows = 4; s.Lines = append(s.Lines, "d") })
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		src.set(func(s *pane.Snap) { s.Cols = 12 })
		fx.l.Dirty("p1")
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		fs := fx.p.frames(t)
		if len(fs) != 3 {
			t.Fatalf("got %d frames, want 3", len(fs))
		}
		if f := fs[1]; !f.Full || f.Seq != 2 || f.Rows != 4 || len(f.Lines) != 4 {
			t.Fatalf("frame after a row change %+v, want full with 4 rows", f)
		}
		if f := fs[2]; !f.Full || f.Seq != 3 || f.Cols != 12 || len(f.Lines) != 4 {
			t.Fatalf("frame after a column change %+v, want full with 4 rows", f)
		}
	})
}

// TestShowQueuesItsMessageAndResetsSlotsInOneStep races Show against a lane
// that builds frames as fast as it can. After the message of view i the peer
// must see frames of view i's panes only, each pane starting at seq 1, full,
// and counting up by one (W4, W5, W8).
func TestShowQueuesItsMessageAndResetsSlotsInOneStep(t *testing.T) {
	const views = 1000
	a, b := net.Pipe()
	l := New(Options{FrameInterval: time.Microsecond})
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()

	type check struct {
		err    error
		frames int
	}
	checked := make(chan check, 1)
	go func() {
		var c check
		view := uint64(0)
		seq := map[string]uint64{}
		for {
			m, err := proto.ReadMsg(b)
			if err != nil {
				checked <- c
				return
			}
			if c.err != nil {
				continue
			}
			switch m.T {
			case proto.TypeViewOK:
				if m.ID != view+1 {
					c.err = fmt.Errorf("view %d follows view %d", m.ID, view)
				}
				view = m.ID
				seq = map[string]uint64{}
			case proto.TypeFrame:
				var f proto.Frame
				if err := m.Decode(&f); err != nil {
					c.err = err
					continue
				}
				c.frames++
				if f.Pane != "shared" && f.Pane != fmt.Sprintf("v%d", view) {
					c.err = fmt.Errorf("frame of pane %s after the message of view %d", f.Pane, view)
					continue
				}
				if f.Seq != seq[f.Pane]+1 {
					c.err = fmt.Errorf("view %d pane %s: seq %d after %d", view, f.Pane, f.Seq, seq[f.Pane])
				}
				if f.Seq == 1 && !f.Full {
					c.err = fmt.Errorf("view %d pane %s: first frame is not full", view, f.Pane)
				}
				seq[f.Pane] = f.Seq
			}
		}
	}()

	var current atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			l.Dirty("shared")
			l.Dirty(fmt.Sprintf("v%d", current.Load()))
			l.Dirty(fmt.Sprintf("v%d", current.Load()-1))
		}
	}()
	shared := &counting{}
	for i := uint64(1); i <= views; i++ {
		m := proto.Request(i, proto.ViewOK{})
		current.Store(i)
		if !l.Show(&m, map[string]Source{"shared": shared, fmt.Sprintf("v%d", i): &counting{}}) {
			t.Fatalf("Show %d returned false", i)
		}
		// Vary the moment of the next Show, so that it lands before, during
		// and after the building and the writing of frames.
		time.Sleep(time.Duration(i%5) * 20 * time.Microsecond)
	}
	close(stop)
	wg.Wait()
	l.Close(time.Second)
	a.Close()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
	c := <-checked
	b.Close()
	if c.err != nil {
		t.Fatal(c.err)
	}
	t.Logf("%d frames during %d views", c.frames, views)
	if c.frames < views/10 {
		t.Fatalf("only %d frames were sent during %d views; the race was not exercised", c.frames, views)
	}
}

// counting is a source whose screen changes on every Snapshot.
type counting struct{ n atomic.Int64 }

func (c *counting) Snapshot(int64, bool) pane.Snap {
	return pane.Snap{Cols: 5, Rows: 2, Lines: []string{fmt.Sprint(c.n.Add(1)), ""}}
}

func TestScrolledViewSendsRowsFromTopAndHidesTheCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "live0", "live1")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()
		fx.l.Scroll("p1", 100, true)
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if c := src.lastCall(); c != (call{100, true}) {
			t.Fatalf("Snapshot called with %+v, want top 100 scrolled", c)
		}
		fx.l.Scroll("p1", 0, false)
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if c := src.lastCall(); c.scrolled {
			t.Fatalf("Snapshot called with %+v after returning to live", c)
		}

		fs := fx.p.frames(t)
		if len(fs) != 3 {
			t.Fatalf("got %d frames, want 3", len(fs))
		}
		s := fs[1]
		if s.Top == nil || *s.Top != 100 || s.Cursor.Visible {
			t.Fatalf("scrolled frame top %v cursor %+v, want top 100 and a hidden cursor", s.Top, s.Cursor)
		}
		if got := lineMap(s); got[0] != "line 100" || got[1] != "line 101" {
			t.Fatalf("scrolled frame rows %v, want the lines from 100", got)
		}
		live := fs[2]
		if live.Top != nil || !live.Cursor.Visible || lineMap(live)[0] != "live0" {
			t.Fatalf("live frame %+v, want no top, a visible cursor and the live rows", live)
		}
		if strings.Contains(string(fx.p.all()[2].msg.Body), `"top"`) {
			t.Fatal(`a live frame carries "top"`)
		}
	})
}

func TestControlOverflowReturnsFalse(t *testing.T) {
	big := proto.OKReply(1, map[string]string{"x": strings.Repeat("a", 1000)})
	size := 4 + len(big.Body) // the length prefix and the body
	l := New(Options{ControlMax: 4*size + size/2})
	sent := 0
	for l.Send(big) {
		sent++
		if sent > 10 {
			t.Fatal("Send kept returning true above ControlMax")
		}
	}
	if sent != 4 {
		t.Fatalf("%d messages fit into a queue of four and a half, want 4", sent)
	}
	if l.Send(ok(2)) {
		t.Fatal("a small Send after the overflow returned true: a message would be lost in between")
	}
	m := ok(3)
	if l.Show(&m, nil) {
		t.Fatal("Show with a message after the overflow returned true")
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if err := l.Run(a); !errors.Is(err, errControlFull) {
		t.Fatalf("Run returned %v, want the overflow error", err)
	}
}

func socketPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "lane-test")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatalf("FileConn: %v", err)
		}
		return c
	}
	return conn(fds[0]), conn(fds[1])
}

func TestStalledPeerEndsRunAfterStallTimeout(t *testing.T) {
	a, b := socketPair(t)
	defer a.Close()
	defer b.Close()
	const stall = 200 * time.Millisecond
	l := New(Options{StallTimeout: stall})
	body := strings.Repeat("a", 512<<10)
	for i := 1; i <= 8; i++ { // 4 MiB, far more than a socket buffer
		if !l.Send(proto.OKReply(uint64(i), map[string]string{"x": body})) {
			t.Fatalf("Send %d returned false", i)
		}
	}
	start := time.Now()
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()
	select {
	case err := <-errc:
		elapsed := time.Since(start)
		if !errors.Is(err, errStalled) {
			t.Fatalf("Run returned %v, want the stall error", err)
		}
		if elapsed < stall {
			t.Fatalf("Run ended after %v, before the stall timeout of %v", elapsed, stall)
		}
		if elapsed > 10*stall {
			t.Fatalf("Run ended after %v, long after the stall timeout of %v", elapsed, stall)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not end although the peer reads nothing")
	}
}

func TestPingIsSentAfterAnIdleInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const every = 5 * time.Second
		fx := run(t, Options{PingInterval: every}, true)
		pings := func() int {
			n := 0
			for _, g := range fx.p.all() {
				if g.msg.T == proto.TypePing {
					n++
				}
			}
			return n
		}
		time.Sleep(every - time.Millisecond)
		synctest.Wait()
		if n := pings(); n != 0 {
			t.Fatalf("%d pings before the interval passed", n)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if n := pings(); n != 1 {
			t.Fatalf("%d pings after an idle interval, want 1", n)
		}
		// Anything written restarts the interval.
		time.Sleep(2 * time.Second)
		fx.l.Send(ok(1))
		time.Sleep(every - time.Millisecond)
		synctest.Wait()
		if n := pings(); n != 1 {
			t.Fatalf("%d pings although a message was written %v ago", n, every-time.Millisecond)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if n := pings(); n != 2 {
			t.Fatalf("%d pings, want 2", n)
		}
	})
}

func TestCloseDrainsQueuedControlMessages(t *testing.T) {
	t.Run("a reading peer gets everything", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := run(t, Options{}, false)
			src := newSource(10, "x")
			show(t, fx.l, nil, map[string]Source{"p1": src})
			synctest.Wait() // frame 1 is stuck in the pipe
			for i := 1; i <= 100; i++ {
				fx.l.Send(ok(uint64(i)))
			}
			src.set(func(s *pane.Snap) { s.Lines[0] = "y" })
			fx.l.Dirty("p1")
			fx.p.start()
			fx.l.Close(500 * time.Millisecond)
			if err := <-fx.errc; err != nil {
				t.Fatalf("Run returned %v after Close, want nil", err)
			}
			fx.errc <- nil // for the cleanup
			synctest.Wait()
			var ids []uint64
			frames := 0
			for _, g := range fx.p.all() {
				if g.msg.T == proto.TypeOK {
					ids = append(ids, g.msg.ID)
				} else {
					frames++
				}
			}
			if len(ids) != 100 || ids[0] != 1 || ids[99] != 100 {
				t.Fatalf("got %d control messages after Close, want all 100 in order", len(ids))
			}
			if frames != 1 {
				t.Fatalf("got %d frames, want only the one written before Close", frames)
			}
		})
	})
	t.Run("a peer that reads nothing holds Close for the drain only", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fx := run(t, Options{}, false)
			fx.l.Send(ok(1))
			synctest.Wait()
			start := time.Now()
			fx.l.Close(500 * time.Millisecond)
			if d := time.Since(start); d != 500*time.Millisecond {
				t.Fatalf("Close took %v, want the drain of 500ms", d)
			}
			if err := <-fx.errc; err != nil {
				t.Fatalf("Run returned %v after Close, want nil", err)
			}
			fx.errc <- nil
		})
	})
}

func TestDirtyNeverBlocks(t *testing.T) {
	hammer := func(t *testing.T, l *Lane, what string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 10000 {
				l.Dirty("p1")
				l.Dirty("p2")
				l.Dirty("gone")
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("10,000 Dirty calls did not return while %s", what)
		}
	}

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	l := New(Options{FrameInterval: time.Microsecond})
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()

	// Run is inside a Snapshot that does not return.
	stuck := newSource(5, "x")
	stuck.block = make(chan struct{})
	stuck.enter = make(chan struct{}, 1)
	show(t, l, nil, map[string]Source{"p1": stuck})
	<-stuck.enter
	hammer(t, l, "a Snapshot blocks")

	// Run is inside a Write the peer does not read.
	close(stuck.block)
	show(t, l, nil, map[string]Source{"p1": newSource(5, "a"), "p2": newSource(5, "b")})
	hammer(t, l, "the peer reads nothing")

	l.Close(0)
	a.Close()
	if err := <-errc; err != nil {
		t.Fatalf("Run returned %v after Close, want nil", err)
	}
}

func TestHideStopsFramesAndDirtyOfAHiddenPaneIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := run(t, Options{}, true)
		src := newSource(10, "a")
		show(t, fx.l, nil, map[string]Source{"p1": src})
		synctest.Wait()
		fx.l.Hide()
		src.set(func(s *pane.Snap) { s.Lines[0] = "b" })
		fx.l.Dirty("p1")
		fx.l.Scroll("p1", 5, true)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if n := len(fx.p.all()); n != 1 {
			t.Fatalf("got %d messages, want only the frame before Hide", n)
		}
	})
}

func TestRunEndsWithTheErrorOfTheConnection(t *testing.T) {
	a, b := net.Pipe()
	b.Close()
	l := New(Options{})
	l.Send(ok(1))
	if err := l.Run(a); err == nil || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Run returned %v, want the closed pipe", err)
	}
	if l.Send(ok(2)) {
		t.Fatal("Send after Run failed returned true")
	}
}

func BenchmarkFrameBuild200x50(b *testing.B) {
	const cols, rows = 200, 50
	lines := make([]string, rows)
	for y := range lines {
		var sb strings.Builder
		for x := 0; x < cols/20; x++ {
			fmt.Fprintf(&sb, "\x1b[0;1;38;5;%dmword%02d\x1b[0m <tag> & ", (x*7+y)%256, x)
		}
		lines[y] = sb.String()
	}
	snap := pane.Snap{Cols: cols, Rows: rows, Lines: lines,
		Cursor: vt.Cursor{X: 3, Y: 4, Visible: true, Shape: "bar"}, First: 0, Base: 10000}
	b.ReportAllocs()
	for b.Loop() {
		s := &slot{pane: "p1"}
		p, _, err := build(s, snap)
		if err != nil || len(p) != 1 {
			b.Fatalf("build: %d pieces, %v", len(p), err)
		}
	}
}

// --- pane images (images.go) ---

// imageSource is a fakeSource with images, as a pane with a store: every
// change takes the next gen of one counter, as graphics.Store does.
type imageSource struct {
	*fakeSource
	imu    sync.Mutex
	images map[uint32]*fakeImage
	gen    uint64
	data   atomic.Int64 // calls of ImageData
}

type fakeImage struct {
	info pane.ImageInfo
	data []byte
}

func newImageSource(lines ...string) *imageSource {
	return &imageSource{fakeSource: newSource(10, lines...), images: map[uint32]*fakeImage{}}
}

// put keeps data as the PNG image id with the placements ps.
func (s *imageSource) put(id uint32, data []byte, ps ...graphics.Placement) {
	s.imu.Lock()
	defer s.imu.Unlock()
	s.gen++
	s.images[id] = &fakeImage{info: pane.ImageInfo{
		ID: id, DataGen: s.gen, PlaceGen: s.gen, Format: proto.ImagePNG, Size: len(data), Placements: ps,
	}, data: data}
}

// place gives the image id the placements ps.
func (s *imageSource) place(id uint32, ps ...graphics.Placement) {
	s.imu.Lock()
	defer s.imu.Unlock()
	s.gen++
	img := s.images[id]
	img.info.Placements, img.info.PlaceGen = ps, s.gen
}

func (s *imageSource) del(id uint32) {
	s.imu.Lock()
	delete(s.images, id)
	s.imu.Unlock()
}

func (s *imageSource) Images() []pane.ImageInfo {
	s.imu.Lock()
	defer s.imu.Unlock()
	var out []pane.ImageInfo
	for _, img := range s.images {
		out = append(out, img.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *imageSource) ImageData(id uint32, gen uint64) ([]byte, bool) {
	s.data.Add(1)
	s.imu.Lock()
	defer s.imu.Unlock()
	img := s.images[id]
	if img == nil || img.info.DataGen != gen {
		return nil, false
	}
	return img.data, true
}

// imageData is size bytes of a PNG signature and a pattern.
func imageData(size int) []byte {
	b := []byte("\x89PNG\r\n\x1a\n")
	for i := len(b); i < size; i++ {
		b = append(b, byte(i%251))
	}
	return b[:size]
}

// imageMsg is one image message as the peer got it.
type imageMsg struct {
	t     string
	put   proto.ImagePut
	place proto.ImagePlace
	del   proto.ImageDel
	size  int // bytes of the message's body
}

func (m imageMsg) pane() string {
	switch m.t {
	case proto.TypeImagePut:
		return m.put.Pane
	case proto.TypeImagePlace:
		return m.place.Pane
	}
	return m.del.Pane
}

func (m imageMsg) id() uint32 {
	switch m.t {
	case proto.TypeImagePut:
		return m.put.ID
	case proto.TypeImagePlace:
		return m.place.ID
	}
	return m.del.ID
}

// decodeImage decodes an image message and checks it; ok is false for a
// message of another type.
func decodeImage(t *testing.T, m proto.Msg) (imageMsg, bool) {
	t.Helper()
	out := imageMsg{t: m.T, size: len(m.Body)}
	var v interface{ Check() error }
	switch m.T {
	case proto.TypeImagePut:
		v = &out.put
	case proto.TypeImagePlace:
		v = &out.place
	case proto.TypeImageDel:
		v = &out.del
	default:
		return out, false
	}
	if err := m.Decode(v); err != nil {
		t.Fatalf("decode %s: %v", m.T, err)
	}
	if err := v.Check(); err != nil {
		t.Fatalf("the lane wrote an invalid %s: %v", m.T, err)
	}
	return out, true
}

// imageMsgs returns the image messages the peer got, in order.
func (p *peer) imageMsgs(t *testing.T) []imageMsg {
	t.Helper()
	var out []imageMsg
	for _, g := range p.all() {
		if im, ok := decodeImage(t, g.msg); ok {
			out = append(out, im)
		}
	}
	return out
}

// waitImages waits until the image messages the peer got satisfy cond.
func waitImages(t *testing.T, p *peer, what string, cond func([]imageMsg) bool) []imageMsg {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		ims := p.imageMsgs(t)
		if cond(ims) {
			return ims
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s; the image messages: %s", what, describeImages(ims))
		}
		time.Sleep(time.Millisecond)
	}
}

func describeImages(ims []imageMsg) string {
	var b strings.Builder
	for _, im := range ims {
		switch im.t {
		case proto.TypeImagePut:
			fmt.Fprintf(&b, "\n  put %s/%d gen %d off %d len %d more %t", im.put.Pane, im.put.ID, im.put.Gen, im.put.Off, len(im.put.Data), im.put.More)
		case proto.TypeImagePlace:
			fmt.Fprintf(&b, "\n  place %s/%d %v", im.place.Pane, im.place.ID, im.place.Placements)
		default:
			fmt.Fprintf(&b, "\n  del %s/%d", im.del.Pane, im.del.ID)
		}
	}
	return b.String()
}

// waitFrames waits until the peer got n frames.
func waitFrames(t *testing.T, p *peer, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(p.frames(t)) < n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d frames, want %d", len(p.frames(t)), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// count is how many messages of type typ for the image id of pane are in
// ims; for image.put only the first chunks count.
func count(ims []imageMsg, typ, paneID string, id uint32) int {
	n := 0
	for _, im := range ims {
		if im.t == typ && im.pane() == paneID && im.id() == id && (typ != proto.TypeImagePut || im.put.Off == 0) {
			n++
		}
	}
	return n
}

// placed reports whether the image id of pane was placed at least n times.
func placed(paneID string, id uint32, n int) func([]imageMsg) bool {
	return func(ims []imageMsg) bool { return count(ims, proto.TypeImagePlace, paneID, id) >= n }
}

// reassemble checks that the puts of the image id of pane in ims, from the
// last first chunk on, are its chunks in order, and returns their data.
func reassemble(t *testing.T, ims []imageMsg, paneID string, id uint32) []byte {
	t.Helper()
	var data []byte
	for _, im := range ims {
		if im.t != proto.TypeImagePut || im.pane() != paneID || im.id() != id {
			continue
		}
		if im.put.Off == 0 {
			data = nil
		}
		if im.put.Off != len(data) {
			t.Fatalf("a chunk at %d follows %d bytes", im.put.Off, len(data))
		}
		data = append(data, im.put.Data...)
	}
	return data
}

func TestAnImageGoesOutInChunksOfAtMostMaxImageChunkThenItsPlacement(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	src := newImageSource("a", "b")
	data := imageData(5*proto.MaxImageChunk/2 + 7)
	ps := []graphics.Placement{{ID: 0, Cols: 20, Rows: 5}, {ID: 3, Cols: 4000, Rows: 900}}
	src.put(7, data, ps...)
	src.put(9, imageData(100))
	show(t, fx.l, nil, map[string]Source{"p1": src})
	ims := waitImages(t, fx.p, "placements of both images", func(ims []imageMsg) bool {
		return placed("p1", 7, 1)(ims) && placed("p1", 9, 1)(ims)
	})

	if len(ims) != 6 {
		t.Fatalf("got %d image messages, want three chunks and a placement, then one chunk and a placement:%s", len(ims), describeImages(ims))
	}
	for i, im := range ims[:3] {
		p := im.put
		if im.t != proto.TypeImagePut || p.ID != 7 || p.Off != i*proto.MaxImageChunk || p.Size != len(data) || p.Format != proto.ImagePNG {
			t.Fatalf("message %d is not chunk %d of image 7:%s", i, i, describeImages(ims))
		}
		if len(p.Data) > proto.MaxImageChunk || p.More != (i < 2) {
			t.Errorf("chunk %d carries %d bytes, more %t", i, len(p.Data), p.More)
		}
	}
	if got := reassemble(t, ims, "p1", 7); string(got) != string(data) {
		t.Errorf("the chunks of image 7 carry %d bytes that are not its data", len(got))
	}
	// A store refuses a placement larger than the largest pane; one that
	// came anyway is left out, not made smaller, which would show other
	// parts of the image in its cells.
	want := []proto.ImagePlacement{{ID: 0, Cols: 20, Rows: 5}}
	if pl := ims[3]; pl.t != proto.TypeImagePlace || pl.place.ID != 7 || fmt.Sprint(pl.place.Placements) != fmt.Sprint(want) {
		t.Errorf("after the chunks of image 7 came%s\nwant its placements %v, the one larger than the largest pane left out", describeImages(ims[3:4]), want)
	}
	if ims[4].t != proto.TypeImagePut || ims[4].put.ID != 9 || ims[4].put.More || ims[5].t != proto.TypeImagePlace || len(ims[5].place.Placements) != 0 {
		t.Errorf("image 9 did not follow in one chunk and its empty placements:%s", describeImages(ims[4:]))
	}
	for _, g := range fx.p.all() {
		if len(g.msg.Body) >= proto.MaxMessage/2 {
			t.Errorf("a message %s of %d bytes, half the message limit or more", g.msg.T, len(g.msg.Body))
		}
	}
	// The frame went first; nothing more comes while nothing changes.
	if fs := fx.p.frames(t); len(fs) != 1 || fx.p.all()[0].msg.T != proto.TypeFrame {
		t.Errorf("the first message is %s, frames %d; want the one frame first", fx.p.all()[0].msg.T, len(fs))
	}
	fx.l.Dirty("p1")
	time.Sleep(50 * time.Millisecond)
	if n := len(fx.p.imageMsgs(t)); n != 6 {
		t.Errorf("a wake without a change sent %d more image messages", n-6)
	}
}

func TestFramesGoBeforeImageChunks(t *testing.T) {
	// net.Pipe has no buffer: a write ends when the peer read it, so the
	// order the peer reads is the order the lane decided.
	a, b := net.Pipe()
	l := New(Options{Graphics: true, FrameInterval: time.Millisecond})
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()
	defer func() {
		l.Close(0)
		a.Close()
		b.Close()
		<-errc
	}()
	src := newImageSource("before")
	data := imageData(proto.MaxImage)
	src.put(1, data)
	show(t, l, nil, map[string]Source{"p1": src})

	read := func() proto.Msg {
		t.Helper()
		b.SetReadDeadline(time.Now().Add(10 * time.Second))
		m, err := proto.ReadMsg(b)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return m
	}
	for m := read(); m.T != proto.TypeImagePut; m = read() {
	}
	// A key was typed: the pane's screen changed while the image of 32
	// MiB is on its way.
	time.Sleep(5 * time.Millisecond)
	src.set(func(s *pane.Snap) { s.Lines[0] = "typed" })
	l.Dirty("p1")
	chunks := 0
	for {
		m := read()
		if m.T == proto.TypeFrame {
			if f := decodeFrame(t, m); lineMap(f)[0] != "typed" {
				t.Fatalf("the frame after the key carries %q", lineMap(f)[0])
			}
			break
		}
		if m.T != proto.TypeImagePut {
			t.Fatalf("a %s before the frame of the key", m.T)
		}
		chunks++
		im, _ := decodeImage(t, m)
		if !im.put.More {
			t.Fatal("the whole image went out before the frame of the key")
		}
	}
	// The chunk being written when the key came may still go first, and
	// one chunk more if the frame was not due yet.
	if chunks > 2 {
		t.Errorf("the frame of the key waited behind %d chunks", chunks)
	}
}

func TestAConnectionWithoutGraphicsGetsNoImageMessages(t *testing.T) {
	fx := run(t, Options{}, true)
	src := newImageSource("a")
	src.put(1, imageData(1000), graphics.Placement{Cols: 2, Rows: 1})
	show(t, fx.l, nil, map[string]Source{"p1": src})
	waitFrames(t, fx.p, 1)
	fx.l.Resend()
	fx.l.ImagesReplaced("p1")
	src.set(func(s *pane.Snap) { s.Lines[0] = "b" })
	fx.l.Dirty("p1")
	waitFrames(t, fx.p, 2)
	time.Sleep(50 * time.Millisecond)
	if ims := fx.p.imageMsgs(t); len(ims) != 0 || src.data.Load() != 0 {
		t.Fatalf("a lane without graphics sent%s (and read the data %d times)", describeImages(ims), src.data.Load())
	}

	// With graphics, a Source without images sends frames only.
	fx = run(t, Options{Graphics: true}, true)
	plain := newSource(10, "a")
	show(t, fx.l, nil, map[string]Source{"p1": plain})
	fx.l.Resend()
	waitFrames(t, fx.p, 1)
	time.Sleep(50 * time.Millisecond)
	if ims := fx.p.imageMsgs(t); len(ims) != 0 {
		t.Fatalf("a Source without images sent%s", describeImages(ims))
	}
}

func TestAnImageDeletedWhileItIsSentEndsWithADelete(t *testing.T) {
	a, b := net.Pipe()
	l := New(Options{Graphics: true})
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()
	defer func() {
		l.Close(0)
		a.Close()
		b.Close()
		<-errc
	}()
	src := newImageSource("a")
	src.put(4, imageData(8*proto.MaxImageChunk))
	show(t, l, nil, map[string]Source{"p1": src})
	var ims []imageMsg
	read := func() imageMsg {
		t.Helper()
		for {
			b.SetReadDeadline(time.Now().Add(10 * time.Second))
			m, err := proto.ReadMsg(b)
			if err != nil {
				t.Fatalf("read: %v%s", err, describeImages(ims))
			}
			if im, ok := decodeImage(t, m); ok {
				ims = append(ims, im)
				return im
			}
		}
	}
	if im := read(); im.t != proto.TypeImagePut || im.put.Off != 0 {
		t.Fatalf("the first image message:%s", describeImages(ims))
	}
	src.del(4)
	l.Dirty("p1")
	for im := read(); im.t != proto.TypeImageDel; im = read() {
		if im.t != proto.TypeImagePut || im.put.ID != 4 || !im.put.More {
			t.Fatalf("before the delete came%s", describeImages(ims))
		}
	}
	if last := ims[len(ims)-1]; last.del.Pane != "p1" || last.del.ID != 4 {
		t.Fatalf("the transfer ended with%s", describeImages(ims[len(ims)-1:]))
	}
	if n := len(ims) - 1; n > 3 {
		t.Errorf("%d chunks went out before the delete", n)
	}
	// Nothing follows: no other chunk, no second delete.
	b.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	for {
		m, err := proto.ReadMsg(b)
		if err != nil {
			break
		}
		if im, ok := decodeImage(t, m); ok {
			t.Fatalf("after the delete came%s", describeImages([]imageMsg{im}))
		}
	}

	// An image deleted after it was sent whole is deleted too, and one
	// whose data changes is sent again from its first chunk.
	src.put(5, imageData(10))
	src.put(6, imageData(10))
	l.Dirty("p1")
	for im := read(); im.t != proto.TypeImagePlace || im.place.ID != 6; im = read() {
	}
	src.del(5)
	src.put(6, imageData(20))
	l.Dirty("p1")
	if im := read(); im.t != proto.TypeImageDel || im.del.ID != 5 {
		t.Fatalf("after image 5 went came%s", describeImages([]imageMsg{im}))
	}
	if im := read(); im.t != proto.TypeImagePut || im.put.ID != 6 || im.put.Off != 0 || im.put.Size != 20 {
		t.Fatalf("after image 6 changed came%s", describeImages([]imageMsg{im}))
	}
}

func TestAPaneThatStaysDisplayedIsNotSentItsImagesTwice(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	one := newImageSource("one")
	one.put(1, imageData(3*proto.MaxImageChunk/2), graphics.Placement{Cols: 3, Rows: 2})
	show(t, fx.l, nil, map[string]Source{"p1": one})
	waitImages(t, fx.p, "the placement of p1's image", placed("p1", 1, 1))

	// Another pane joins the displayed set (a split): p1 stays.
	two := newImageSource("two")
	two.put(1, imageData(10))
	m := proto.Request(2, proto.ViewOK{})
	show(t, fx.l, &m, map[string]Source{"p1": one, "p2": two})
	waitImages(t, fx.p, "the placement of p2's image", placed("p2", 1, 1))

	// A placement that changes is sent alone.
	one.place(1, graphics.Placement{Cols: 6, Rows: 4})
	fx.l.Dirty("p1")
	waitImages(t, fx.p, "the new placement of p1's image", placed("p1", 1, 2))
	time.Sleep(50 * time.Millisecond)
	ims := fx.p.imageMsgs(t)
	if n := count(ims, proto.TypeImagePut, "p1", 1); n != 1 {
		t.Errorf("p1's image was sent %d times:%s", n, describeImages(ims))
	}
	if n := count(ims, proto.TypeImagePlace, "p1", 1); n != 2 {
		t.Errorf("p1's image was placed %d times, want twice:%s", n, describeImages(ims))
	}

	// A new Source under the same id (the pane was spawned again) sends
	// its images, though its image 1 has the gen p1's image 1 was sent
	// with.
	again := newImageSource("again")
	again.put(1, imageData(30))
	again.put(2, imageData(10))
	show(t, fx.l, nil, map[string]Source{"p1": again, "p2": two})
	ims = waitImages(t, fx.p, "the images of the new Source", func(ims []imageMsg) bool {
		return count(ims, proto.TypeImagePut, "p1", 1) == 2 && placed("p1", 2, 1)(ims)
	})
	if len(reassemble(t, ims, "p1", 1)) != 30 {
		t.Errorf("p1's image 1 of the new Source is not its data:%s", describeImages(ims))
	}
}

// TestASpawnedAgainPaneDeletesItsImagesBeforeItSendsTheNewOnes: a pane
// whose program exited and was started again keeps its id and gets a new
// store, which counts its gens anew, so its first image may be image 1 at
// gen 1, as the old one's was, with other pixels. The window, which holds
// the old image under that id and gen, would read the new one's chunks
// and drop them as the image it has; so the old one is deleted first.
func TestASpawnedAgainPaneDeletesItsImagesBeforeItSendsTheNewOnes(t *testing.T) {
	for _, how := range []string{"a new Source", "ImagesReplaced"} {
		t.Run(how, func(t *testing.T) {
			fx := run(t, Options{Graphics: true}, true)
			one := newImageSource("one")
			one.put(1, imageData(30), graphics.Placement{Cols: 3, Rows: 2})
			one.put(2, imageData(20))
			show(t, fx.l, nil, map[string]Source{"p1": one})
			waitImages(t, fx.p, "the placements of both images", func(ims []imageMsg) bool {
				return placed("p1", 1, 1)(ims) && placed("p1", 2, 1)(ims)
			})
			before := len(fx.p.imageMsgs(t))
			other := bytes.Repeat([]byte{0x5a}, 40)
			switch how {
			case "a new Source":
				again := newImageSource("again")
				again.put(1, other, graphics.Placement{Cols: 3, Rows: 2})
				show(t, fx.l, nil, map[string]Source{"p1": again})
			default:
				// the same Source has another store now
				one.imu.Lock()
				one.images, one.gen = map[uint32]*fakeImage{}, 0
				one.imu.Unlock()
				one.put(1, other, graphics.Placement{Cols: 3, Rows: 2})
				fx.l.ImagesReplaced("p1")
			}
			ims := waitImages(t, fx.p, "the new image 1 placed", placed("p1", 1, 2))[before:]
			var got []string
			for _, im := range ims {
				switch {
				case im.t == proto.TypeImageDel:
					got = append(got, fmt.Sprintf("del %d", im.id()))
				case im.t == proto.TypeImagePut && im.put.Off == 0:
					got = append(got, fmt.Sprintf("put %d gen %d", im.id(), im.put.Gen))
				}
			}
			if strings.Join(got, ", ") != "del 1, del 2, put 1 gen 1" {
				t.Fatalf("after the new store came %q, want both old images deleted, then the new image 1 at gen 1:%s", got, describeImages(ims))
			}
			if data := reassemble(t, ims, "p1", 1); !bytes.Equal(data, other) {
				t.Errorf("the new image 1 carries %d bytes that are not its pixels", len(data))
			}
		})
	}
}

func TestAPaneShownAgainSendsItsImagesAgain(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	src := newImageSource("one")
	data := imageData(3 * proto.MaxImageChunk / 2)
	src.put(1, data)
	show(t, fx.l, nil, map[string]Source{"p1": src})
	waitImages(t, fx.p, "the placement of the image", placed("p1", 1, 1))

	// Another tab, then this one again.
	m := proto.Request(2, proto.ViewOK{})
	show(t, fx.l, &m, map[string]Source{"p2": newSource(10, "other")})
	m = proto.Request(3, proto.ViewOK{})
	show(t, fx.l, &m, map[string]Source{"p1": src})
	ims := waitImages(t, fx.p, "the image again", placed("p1", 1, 2))
	if n := count(ims, proto.TypeImagePut, "p1", 1); n != 2 {
		t.Fatalf("the image went out %d times:%s", n, describeImages(ims))
	}
	if got := reassemble(t, ims, "p1", 1); string(got) != string(data) {
		t.Errorf("the image sent again carries %d bytes that are not its data", len(got))
	}

	// After Hide nothing of the pane is sent; shown again it is sent anew.
	fx.l.Hide()
	src.put(2, imageData(10))
	fx.l.Dirty("p1")
	time.Sleep(50 * time.Millisecond)
	if n := count(fx.p.imageMsgs(t), proto.TypeImagePut, "p1", 2); n != 0 {
		t.Fatalf("an image of a hidden pane was sent")
	}
	show(t, fx.l, nil, map[string]Source{"p1": src})
	ims = waitImages(t, fx.p, "both images", func(ims []imageMsg) bool { return placed("p1", 1, 3)(ims) && placed("p1", 2, 1)(ims) })
	if n := count(ims, proto.TypeImagePut, "p1", 1); n != 3 {
		t.Errorf("image 1 went out %d times, want 3", n)
	}
}

func TestResendSendsEveryDisplayedImageAgain(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	one, two := newImageSource("one"), newImageSource("two")
	one.put(1, imageData(3*proto.MaxImageChunk/2), graphics.Placement{Cols: 3, Rows: 2})
	one.put(2, imageData(10))
	two.put(1, imageData(20))
	show(t, fx.l, nil, map[string]Source{"p1": one, "p2": two})
	all := func(n int) func([]imageMsg) bool {
		return func(ims []imageMsg) bool {
			return placed("p1", 1, n)(ims) && placed("p1", 2, n)(ims) && placed("p2", 1, n)(ims)
		}
	}
	waitImages(t, fx.p, "every image once", all(1))
	fx.l.Resend()
	ims := waitImages(t, fx.p, "every image twice", all(2))
	for _, c := range []struct {
		pane string
		id   uint32
	}{{"p1", 1}, {"p1", 2}, {"p2", 1}} {
		if n := count(ims, proto.TypeImagePut, c.pane, c.id); n != 2 {
			t.Errorf("image %d of %s went out %d times, want twice", c.id, c.pane, n)
		}
	}
	if got := reassemble(t, ims, "p1", 1); len(got) != 3*proto.MaxImageChunk/2 {
		t.Errorf("image 1 of p1 sent again carries %d bytes", len(got))
	}
}

// TestNoImageMessageOfAPaneFollowsTheShowThatTookItOff: Show replaces the
// displayed set while images are sent and its panes change; no image
// message of a pane comes after the message of a Show without it, and a
// pane shown anew starts its images from the first chunk.
func TestNoImageMessageOfAPaneFollowsTheShowThatTookItOff(t *testing.T) {
	// Views go on until enough image messages came, at most maxViews; at
	// least least of them must have come (the race detector slows the
	// encoding of a chunk of 1 MiB tenfold).
	const maxViews, enough, least = 2000, 100, 20
	a, b := net.Pipe()
	l := New(Options{Graphics: true, FrameInterval: time.Microsecond})
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()
	checked := make(chan error, 1)
	var images atomic.Int64
	go func() {
		var bad error
		view := uint64(0)
		started := map[string]bool{}
		for {
			m, err := proto.ReadMsg(b)
			if err != nil {
				checked <- bad
				return
			}
			if m.T == proto.TypeViewOK {
				// The pane of the last view left; shared stays and goes on.
				view = m.ID
				for k := range started {
					if !strings.HasPrefix(k, "shared/") {
						delete(started, k)
					}
				}
				continue
			}
			var im imageMsg
			switch m.T {
			case proto.TypeImagePut:
				m.Decode(&im.put)
				im.t = m.T
			case proto.TypeImageDel:
				m.Decode(&im.del)
				im.t = m.T
			default:
				continue
			}
			images.Add(1)
			if p := im.pane(); p != "shared" && p != fmt.Sprintf("v%d", view%2) && bad == nil {
				bad = fmt.Errorf("an image message of pane %s after the message of view %d", p, view)
			}
			if im.t == proto.TypeImagePut {
				k := fmt.Sprintf("%s/%d", im.put.Pane, im.put.ID)
				if im.put.Off > 0 && !started[k] && bad == nil {
					bad = fmt.Errorf("view %d: a chunk at %d of %s without its first", view, im.put.Off, k)
				}
				started[k] = true
			}
		}
	}()
	shared := newImageSource("shared")
	shared.put(1, imageData(proto.MaxImageChunk+1))
	// The other pane is v0 and v1 in turn, so a pane comes back after it
	// left, maybe in the middle of a transfer.
	panes := [2]*imageSource{newImageSource("v0"), newImageSource("v1")}
	for _, src := range panes {
		src.put(1, imageData(proto.MaxImageChunk+1))
		src.put(2, imageData(10))
	}
	views := uint64(0)
	for i := uint64(1); i <= maxViews && images.Load() < enough; i++ {
		views = i
		m := proto.Request(i, proto.ViewOK{})
		if !l.Show(&m, map[string]Source{"shared": shared, fmt.Sprintf("v%d", i%2): panes[i%2]}) {
			t.Fatalf("Show %d returned false", i)
		}
		if i%50 == 0 {
			l.Resend()
		}
		time.Sleep(time.Duration(i%5) * time.Millisecond)
	}
	l.Close(time.Second)
	a.Close()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
	err := <-checked
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	if images.Load() < least {
		t.Fatalf("only %d image messages during %d views; the race was not exercised", images.Load(), views)
	}
	t.Logf("%d image messages during %d views", images.Load(), views)
}

func TestTheSizeOfACompressedPNGOnceInflatedGoesWithEveryChunk(t *testing.T) {
	// A terminal needs kitty's S to inflate a compressed PNG, so the
	// window must get it with the image.
	fx := run(t, Options{Graphics: true}, true)
	src := newImageSource("a", "b")
	data := imageData(3*proto.MaxImageChunk/2 + 1)
	src.put(4, data)
	src.imu.Lock()
	src.images[4].info.Compressed, src.images[4].info.PNGSize = true, 123457
	src.imu.Unlock()
	show(t, fx.l, nil, map[string]Source{"p1": src})
	ims := waitImages(t, fx.p, "the placements of the image", placed("p1", 4, 1))
	puts := 0
	for _, im := range ims {
		if im.t != proto.TypeImagePut {
			continue
		}
		puts++
		if !im.put.Compressed || im.put.PNGSize != 123457 {
			t.Errorf("chunk at %d says compressed %t, PNG size %d; want true and 123457", im.put.Off, im.put.Compressed, im.put.PNGSize)
		}
	}
	if puts != 2 {
		t.Fatalf("%d chunks, want 2:%s", puts, describeImages(ims))
	}
}

func TestTheBoundsOfAStoresPlacementsAreThoseOfTheWire(t *testing.T) {
	// The lane sends every placement a store keeps as it is, so a store
	// must refuse what image.place cannot carry.
	if graphics.MaxPlacementCols != proto.MaxCols || graphics.MaxPlacementRows != proto.MaxRows {
		t.Errorf("a store keeps placements of up to %d by %d cells, the wire carries %d by %d",
			graphics.MaxPlacementCols, graphics.MaxPlacementRows, proto.MaxCols, proto.MaxRows)
	}
	if graphics.MaxPlacements != proto.MaxImagePlacements {
		t.Errorf("a store keeps %d placements of an image, the wire carries %d", graphics.MaxPlacements, proto.MaxImagePlacements)
	}
}

// pipeLane runs a lane with graphics on one end of a net.Pipe, whose
// writes end only when the test reads them, and returns a reader of the
// other end that waits at most wait for each message.
func pipeLane(t *testing.T, o Options) (*Lane, func(wait time.Duration) (proto.Msg, error)) {
	t.Helper()
	a, b := net.Pipe()
	l := New(o)
	errc := make(chan error, 1)
	go func() { errc <- l.Run(a) }()
	t.Cleanup(func() {
		l.Close(0)
		a.Close()
		b.Close()
		<-errc
	})
	return l, func(wait time.Duration) (proto.Msg, error) {
		b.SetReadDeadline(time.Now().Add(wait))
		return proto.ReadMsg(b)
	}
}

func TestAnImageTheWindowGetsBackAfterAResendIsDeletedWhenItGoes(t *testing.T) {
	// The window dropped its images and asked again while image 4 was on
	// its way: it holds it again once that arrives. The pane deletes the
	// image before the lane looks again, so only an image.del takes it
	// off the window.
	l, read := pipeLane(t, Options{Graphics: true, FrameInterval: time.Microsecond, PingInterval: time.Hour})
	src := newImageSource("a")
	src.put(4, imageData(10), graphics.Placement{Cols: 2, Rows: 1})
	show(t, l, nil, map[string]Source{"p1": src})
	var seen []imageMsg
	next := func(wait time.Duration) (proto.Msg, bool) {
		t.Helper()
		m, err := read(wait)
		if err != nil {
			return proto.Msg{}, false
		}
		if im, ok := decodeImage(t, m); ok {
			seen = append(seen, im)
		}
		return m, true
	}
	for {
		m, ok := next(10 * time.Second)
		if !ok {
			t.Fatalf("image 4 was not placed:%s", describeImages(seen))
		}
		if m.T == proto.TypeImagePlace {
			break
		}
	}
	// A frame holds Run in its write (nothing reads it yet) while the
	// image goes and the window asks again; frames go before images, so
	// Run looks at the images only after both.
	src.set(func(s *pane.Snap) { s.Lines[0] = "b" })
	l.Dirty("p1")
	src.del(4)
	l.Dirty("p1")
	l.Resend()
	from := len(seen)
	for {
		m, ok := next(2 * time.Second)
		if !ok {
			t.Fatalf("no image.del of image 4 after the resend; image messages since:%s", describeImages(seen[from:]))
		}
		if m.T == proto.TypeImageDel {
			break
		}
	}
	if del := seen[len(seen)-1].del; del.Pane != "p1" || del.ID != 4 || len(seen) != from+1 {
		t.Fatalf("after the resend came%s", describeImages(seen[from:]))
	}
}

func TestAResendInTheMiddleOfATransferAbortsItBeforeItStartsAgain(t *testing.T) {
	l, read := pipeLane(t, Options{Graphics: true, PingInterval: time.Hour})
	src := newImageSource("a")
	data := imageData(3 * proto.MaxImageChunk)
	src.put(5, data)
	show(t, l, nil, map[string]Source{"p1": src})
	var seen []imageMsg
	for len(seen) == 0 {
		m, err := read(10 * time.Second)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if im, ok := decodeImage(t, m); ok {
			seen = append(seen, im)
		}
	}
	l.Resend()
	for !placed("p1", 5, 1)(seen) {
		m, err := read(10 * time.Second)
		if err != nil {
			t.Fatalf("read: %v%s", err, describeImages(seen))
		}
		if im, ok := decodeImage(t, m); ok {
			seen = append(seen, im)
		}
	}
	// The chunk Run was writing as the window asked may come first; then
	// the transfer is aborted, and the image starts again from off 0.
	restart := -1
	for i, im := range seen[1:] {
		if im.t == proto.TypeImagePut && im.put.Off == 0 {
			restart = i + 1
			break
		}
	}
	if restart < 0 || seen[restart-1].t != proto.TypeImageDel || seen[restart-1].del.ID != 5 {
		t.Fatalf("the transfer under way at the resend was not aborted before it started again:%s", describeImages(seen))
	}
	if got := reassemble(t, seen, "p1", 5); string(got) != string(data) {
		t.Errorf("the image sent again carries %d bytes that are not its data", len(got))
	}
}

// busySource is an imageSource whose program replaces its image again
// each time the lane reads the image's data, faster than any connection
// carries it.
type busySource struct{ *imageSource }

func (b busySource) ImageData(id uint32, gen uint64) ([]byte, bool) {
	d, ok := b.imageSource.ImageData(id, gen)
	b.put(id, imageData(len(d)+1))
	return d, ok
}

func TestAPaneThatReplacesItsImageWithoutPauseDoesNotHoldBackAnotherPanesImage(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	busy := busySource{newImageSource("busy")}
	busy.put(1, imageData(proto.MaxImageChunk+1))
	quiet := newImageSource("quiet")
	quiet.put(1, imageData(10), graphics.Placement{Cols: 2, Rows: 1})
	// p1 comes first in the order of the ids.
	show(t, fx.l, nil, map[string]Source{"p1": busy, "p2": quiet})
	ims := waitImages(t, fx.p, "the placement of p2's image", placed("p2", 1, 1))
	if got := reassemble(t, ims, "p2", 1); len(got) != 10 {
		t.Errorf("p2's image carries %d bytes, want 10", len(got))
	}
	if n := count(ims, proto.TypeImagePut, "p1", 1); n == 0 {
		t.Errorf("p1's image never started:%s", describeImages(ims))
	}
}

func TestAnImageIsPlacedRightAfterItsLastChunkThoughAnotherPaneWaits(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	one, two := newImageSource("one"), newImageSource("two")
	one.put(1, imageData(proto.MaxImageChunk+1), graphics.Placement{Cols: 2, Rows: 1})
	two.put(1, imageData(proto.MaxImageChunk+1), graphics.Placement{Cols: 2, Rows: 1})
	show(t, fx.l, nil, map[string]Source{"p1": one, "p2": two})
	ims := waitImages(t, fx.p, "both placements", func(ims []imageMsg) bool { return placed("p1", 1, 1)(ims) && placed("p2", 1, 1)(ims) })
	var order []string
	for _, im := range ims {
		order = append(order, fmt.Sprintf("%s %s %d", im.t, im.pane(), im.put.Off))
	}
	want := []string{
		"image.put p1 0", fmt.Sprintf("image.put p1 %d", proto.MaxImageChunk), "image.place p1 0",
		"image.put p2 0", fmt.Sprintf("image.put p2 %d", proto.MaxImageChunk), "image.place p2 0",
	}
	if strings.Join(order, ", ") != strings.Join(want, ", ") {
		t.Errorf("the image messages:\n  %s\nwant\n  %s", strings.Join(order, ", "), strings.Join(want, ", "))
	}
}

// valueSource is a Source with a value receiver and a slice, so two of
// its values cannot be compared: comparing them panics.
type valueSource struct{ lines []string }

func (v valueSource) Snapshot(int64, bool) pane.Snap {
	return pane.Snap{Cols: 10, Rows: len(v.lines), Lines: append([]string(nil), v.lines...), Cursor: vt.Cursor{Visible: true, Shape: "block"}}
}

// valueImages is an image Source that cannot be compared either.
type valueImages struct {
	*imageSource
	tag []byte
}

func TestASourceThatCannotBeComparedCanBeShownAgain(t *testing.T) {
	fx := run(t, Options{Graphics: true}, true)
	plain := valueSource{lines: []string{"plain"}}
	images := valueImages{imageSource: newImageSource("images"), tag: []byte("x")}
	images.put(1, imageData(10))
	show(t, fx.l, nil, map[string]Source{"p1": plain, "p2": images})
	waitFrames(t, fx.p, 2)
	waitImages(t, fx.p, "p2's image", placed("p2", 1, 1))
	show(t, fx.l, nil, map[string]Source{"p1": plain, "p2": images})
	waitFrames(t, fx.p, 4)
	// It counts as another Source: its images are sent again.
	waitImages(t, fx.p, "p2's image again", placed("p2", 1, 2))
}
