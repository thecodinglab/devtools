package pane

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"devtools/internal/graphics"
	"devtools/internal/testkit"
	"devtools/internal/vt"
)

func init() {
	testkit.RegisterHelper("kitty", helperKitty)
	testkit.RegisterHelper("kittyquery", helperKittyQuery)
	testkit.RegisterHelper("kittyopen", helperKittyOpen)
}

// kittyData is the data of an image of size bytes the helper kitty sends:
// a PNG signature, which is all the store checks of a PNG, then a pattern.
func kittyData(size int) []byte {
	b := []byte("\x89PNG\r\n\x1a\n")
	for i := len(b); i < size; i++ {
		b = append(b, byte(i%251))
	}
	return b[:size]
}

// kittyChunk is the base64 bytes of one chunk the helper kitty writes, as
// kitty's own clients do (a multiple of 4).
const kittyChunk = 4096

// helperKitty puts its terminal in raw mode, prints "ready" and runs its
// steps in order, then sleeps:
//   - "<id>:<size>:<cols>:<rows>" transmits an image of kittyData(size)
//     as PNG with a virtual placement of cols by rows (a=T,U=1,f=100,
//     q=2), in chunks of kittyChunk base64 bytes with m=1 and the last
//     with m=0, then prints "sent <id>"; a fifth field "p" prints "half
//     <id>" before the last chunk and waits for a byte of input first;
//   - "wait" waits for a byte of input;
//   - "exit" exits.
func helperKitty(args []string) int {
	rawNoRead()
	os.Stdout.WriteString("ready\r\n")
	one := make([]byte, 1)
	for _, step := range args {
		switch step {
		case "wait":
			os.Stdin.Read(one)
			continue
		case "exit":
			return 0
		}
		f := strings.Split(step, ":")
		n := make([]int, 4)
		for i := range n {
			n[i], _ = strconv.Atoi(f[i])
		}
		enc := base64.StdEncoding.EncodeToString(kittyData(n[1]))
		var chunks []string
		for len(enc) > kittyChunk {
			chunks, enc = append(chunks, enc[:kittyChunk]), enc[kittyChunk:]
		}
		chunks = append(chunks, enc)
		for i, c := range chunks {
			last := i == len(chunks)-1
			if last && len(f) > 4 && f[4] == "p" {
				fmt.Printf("half %d\r\n", n[0])
				os.Stdin.Read(one)
			}
			keys := "m=1,q=2"
			if last {
				keys = "m=0,q=2"
			}
			if i == 0 {
				keys = fmt.Sprintf("a=T,U=1,f=100,i=%d,c=%d,r=%d,", n[0], n[2], n[3]) + keys
			}
			os.Stdout.WriteString("\x1b_G" + keys + ";" + c + "\x1b\\")
		}
		fmt.Printf("sent %d\r\n", n[0])
	}
	for {
		time.Sleep(time.Hour)
	}
}

// helperKittyQuery puts its terminal in raw mode and prints "ready"; for
// every byte of input it writes the kitty graphics query of an image of
// one RGB pixel (i=31) and DA1, reads until the answer to DA1 is complete
// and prints "reply " and every byte it read in hex.
func helperKittyQuery(args []string) int {
	rawNoRead()
	os.Stdout.WriteString("ready\r\n")
	buf := make([]byte, 256)
	for {
		if _, err := os.Stdin.Read(buf[:1]); err != nil {
			return 0
		}
		os.Stdout.WriteString("\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c")
		var got []byte
		for {
			n, err := os.Stdin.Read(buf)
			got = append(got, buf[:n]...)
			if i := bytes.Index(got, []byte("\x1b[?")); i >= 0 && bytes.IndexByte(got[i:], 'c') > 0 || err != nil {
				break
			}
		}
		fmt.Printf("reply %s\r\n", hex(string(got)))
	}
}

// helperKittyOpen writes the start of a kitty transmit in one escape with
// a payload of args[0] bytes; with a second argument "end" it ends the
// escape and prints "done", otherwise it leaves it unfinished. Then it
// sleeps.
func helperKittyOpen(args []string) int {
	n, _ := strconv.Atoi(args[0])
	os.Stdout.WriteString("\x1b_Ga=t,f=100,i=1;" + strings.Repeat("A", n))
	if len(args) > 1 && args[1] == "end" {
		os.Stdout.WriteString("\x1b\\done\r\n")
	}
	for {
		time.Sleep(time.Hour)
	}
}

// graphicsOptions are the options of a pane that runs the helper name
// with args and keeps its images under b.
func graphicsOptions(t *testing.T, b *graphics.Budget, name string, args ...string) Options {
	t.Helper()
	o, _ := options(t, name, args...)
	o.Graphics = b
	return o
}

// waitImages waits until the pane keeps exactly the images ids.
func waitImages(t *testing.T, p *Pane, ids ...uint32) []graphics.Info {
	t.Helper()
	var got []graphics.Info
	testkit.Eventually(t, 20*time.Second, fmt.Sprintf("the images %v", ids), func() bool {
		got = p.Images()
		have := make([]uint32, 0, len(got))
		for _, in := range got {
			have = append(have, in.ID)
		}
		return slices.Equal(have, ids)
	})
	return got
}

// unhex reads a line the helper query printed ("1b 5b 3f ...").
func unhex(line string) (string, bool) {
	var b strings.Builder
	for _, f := range strings.Fields(line) {
		v, err := strconv.ParseUint(f, 16, 8)
		if err != nil || len(f) != 2 {
			return "", false
		}
		b.WriteByte(byte(v))
	}
	return b.String(), b.Len() > 0
}

func TestQueriesAreAnsweredThroughThePTY(t *testing.T) {
	p, _ := startHelper(t, "query")
	out := waitScreen(t, p, "\nend")
	var replies []string
	for _, line := range strings.Split(out, "\n") {
		if r, ok := unhex(line); ok {
			replies = append(replies, r)
		}
	}
	want := []func(string) bool{
		func(r string) bool { return strings.HasPrefix(r, "\x1b[?") && strings.HasSuffix(r, "c") }, // DA1
		func(r string) bool { return r == "\x1bP>|devtools "+testVersion+" "+testHost+"\x1b\\" },   // XTVERSION
		func(r string) bool { return strings.HasPrefix(r, "\x1b]10;rgb:1111/2222/3333") },          // OSC 10
		func(r string) bool { return strings.HasPrefix(r, "\x1b]11;rgb:4444/5555/6666") },          // OSC 11
	}
	names := []string{"DA1", "XTVERSION", "OSC 10", "OSC 11"}
	for i, ok := range want {
		found := false
		for _, r := range replies {
			found = found || ok(r)
		}
		if !found {
			t.Errorf("no %s reply among %q", names[i], replies)
		}
	}
	// A colour change at run time is answered with the new colours.
	p.SetColors(vt.Colors{Fg: "#ffffff", Bg: "#000000"})
	probe(p, func(a *actor) {
		a.term.Write([]byte("\x1b]11;?\x07"))
		if r := string(a.term.Replies()); r != "\x1b]11;rgb:0000/0000/0000\x07" {
			t.Errorf("after SetColors OSC 11 answers %q", r)
		}
	})
}

func TestRepliesCausedByAResizeAreWritten(t *testing.T) {
	p, _ := startHelper(t, "modes", `\e[?2048h`)
	waitScreen(t, p, "ready")
	p.Resize(100, 30)
	// In-band resize notification (mode 2048): CSI 48 ; rows ; cols ; ... t
	waitScreen(t, p, hex("\x1b[48;30;100;"))
}

// A program that enabled mode 2031 reads the scheme at once, and the new
// one when SetColors flips it.
func TestSchemeReportsCausedBySetColorsAreWritten(t *testing.T) {
	p, _ := startHelper(t, "modes", `\e[?2031h`)
	waitScreen(t, p, hex("\x1b[?997;1n"))
	p.SetColors(vt.Colors{Fg: "#000000", Bg: "#ffffff", Dark: false})
	waitScreen(t, p, hex("\x1b[?997;2n"))
}

// The report comes again when the pane's answer to the graphics query changes,
// and not with a viewer more.
func TestAChangeOfTheGraphicsAnswerIsReported(t *testing.T) {
	p := start(t, graphicsOptions(t, NewGraphicsBudget(), "modes", `\e[?2031h`))
	report := hex("\x1b[?997;1n")
	n := 1
	reported := func(what string) {
		t.Helper()
		testkit.Eventually(t, 20*time.Second, what, func() bool { return strings.Count(screen(p), report) == n })
	}
	reported("the report of the mode")
	for _, viewers := range []int{1, 2, 0} {
		if viewers != 2 {
			n++
		}
		p.SetGraphicsViewers(viewers)
		reported(fmt.Sprintf("%d reports with %d viewers", n, viewers))
	}

	// After a live upgrade no viewer is counted, whoever comes back.
	p.SetGraphicsViewers(1)
	n++
	reported("the report of a viewer")
	o := graphicsOptions(t, NewGraphicsBudget(), "modes")
	o.Colors = p.o.Colors
	p = adopt(t, p, freeze(t, p), o)
	n++
	reported("the report of the adoption")
}

func TestFloodEndsWithDoneAndBoundedMemory(t *testing.T) {
	o, _ := options(t, "flood", "64")
	o.Cols, o.Rows = 80, 24
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base, peak := ms.HeapAlloc, ms.HeapAlloc
	p := start(t, o)
	testkit.Eventually(t, 5*time.Minute, `"done" after 64 MiB`, func() bool {
		runtime.ReadMemStats(&ms)
		peak = max(peak, ms.HeapAlloc)
		for _, l := range p.Snapshot(0, false).Lines {
			if l == "done" {
				return true
			}
		}
		return false
	})
	if grew := int64(peak) - int64(base); grew >= 32<<20 {
		t.Errorf("the heap grew by %d MiB during a flood of 64 MiB, want below 32", grew>>20)
	}
	if n := p.a.parsed.Load(); n < 64<<20/readSize {
		t.Errorf("%d chunks parsed for 64 MiB of %d bytes at most", n, readSize)
	}
	s := p.Snapshot(0, false)
	if s.Base-s.First != 1000 {
		t.Errorf("history holds %d lines, want 1000", s.Base-s.First)
	}
}

func TestSnapshotWaitsForSynchronizedOutput(t *testing.T) {
	o, _ := options(t, "sync", "300")
	o.SyncHold = 10 * time.Second
	p := start(t, o)
	waitSyncOpen(t, p)
	s := p.Snapshot(0, false)
	text := strings.Join(s.Lines, "\n")
	if !strings.Contains(text, "sync 00 top") || !strings.Contains(text, "sync 23 bottom") {
		t.Fatalf("a snapshot while synchronized output was open is torn:\n%s", text)
	}
}

func TestSnapshotGivesUpAfterSyncHold(t *testing.T) {
	o, _ := options(t, "sync", "60000")
	o.SyncHold = 150 * time.Millisecond
	p := start(t, o)
	waitSyncOpen(t, p)
	began := time.Now()
	s := p.Snapshot(0, false)
	took := time.Since(began)
	text := strings.Join(s.Lines, "\n")
	if !strings.Contains(text, "sync 00 top") || strings.Contains(text, "bottom") {
		t.Errorf("the snapshot after the hold shows:\n%s", text)
	}
	if took > 5*time.Second {
		t.Errorf("Snapshot took %v with a SyncHold of 150 ms", took)
	}
	// Once the hold passed, a snapshot does not wait again.
	began = time.Now()
	p.Snapshot(0, false)
	if took := time.Since(began); took > 100*time.Millisecond {
		t.Errorf("a second snapshot took %v", took)
	}
}

// waitSyncOpen waits until the pane parsed the opening of synchronized
// output.
func waitSyncOpen(t *testing.T, p *Pane) {
	t.Helper()
	testkit.Eventually(t, 20*time.Second, "synchronized output is open", func() bool {
		open := false
		probe(p, func(a *actor) { open = a.term.SyncActive() })
		return open
	})
}

func TestTitleCwdBellClipboardAndReportEvents(t *testing.T) {
	p, r := startHelper(t, "modes",
		`\e]0;my title\e\`,
		`\e]7;file:///tmp/work\e\`,
		"\a",
		`\e]52;c;aGk=\e\`,
		`\e]7501;state=working\e\`,
		`\e]52;c;?\e\`, // a read: ignored, no event
	)
	waitScreen(t, p, "ready")
	testkit.Eventually(t, 20*time.Second, "the agent report", func() bool { return r.count(AgentReport) > 0 })
	var kinds []string
	for _, e := range r.all() {
		if e.Pane != "p1" {
			t.Errorf("event %v carries pane %q", e.Kind, e.Pane)
		}
		switch e.Kind {
		case InfoChanged:
			kinds = append(kinds, "info")
		case Bell:
			kinds = append(kinds, "bell")
		case Clipboard:
			kinds = append(kinds, "clipboard:"+string(e.Clipboard))
		case AgentReport:
			kinds = append(kinds, "agent:"+e.Agent.State)
		}
	}
	got := strings.Join(kinds, " ")
	if !strings.Contains(got, "bell clipboard:hi agent:working") || strings.Count(got, "clipboard") != 1 {
		t.Errorf("events %q", got)
	}
	if !strings.HasPrefix(got, "info") {
		t.Errorf("events %q do not start with the title and directory", got)
	}
	info := p.Info()
	if info.Title != "my title" || info.Cwd != "/tmp/work" {
		t.Errorf("Info title %q cwd %q", info.Title, info.Cwd)
	}
}

func TestForegroundGroupChangeIsAnEvent(t *testing.T) {
	p, r := startHelper(t, "fg")
	out := waitScreen(t, p, "child ")
	_, rest, _ := strings.Cut(out, "child ")
	child, err := strconv.Atoi(strings.Fields(rest)[0])
	if err != nil {
		t.Fatalf("the helper printed %q", out)
	}
	// The pane's own looks after the output report the change, without Info
	// being asked.
	testkit.Eventually(t, 20*time.Second, "InfoChanged for the new foreground group", func() bool {
		return r.count(InfoChanged) > 0
	})
	info := p.Info()
	if info.Fg != child || info.Shell == child || info.Shell != info.Pid {
		t.Errorf("Info: fg %d shell %d pid %d; the child in the foreground is %d", info.Fg, info.Shell, info.Pid, child)
	}
}

func TestTheForegroundGroupIsLookedAtAFewTimesAfterAnEventOnly(t *testing.T) {
	saved := fgLooks
	fgLooks = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}
	t.Cleanup(func() { fgLooks = saved }) // after the pane's own cleanup ended its actor
	p, _ := startHelper(t, "modes")
	waitScreen(t, p, "ready")
	waits := func() (running bool) {
		done := make(chan struct{})
		p.ops.push(func(a *actor) { running = a.fgC != nil; close(done) })
		<-done
		return running
	}
	quiet := func() { testkit.Eventually(t, 10*time.Second, "no more looks", func() bool { return !waits() }) }
	quiet()
	time.Sleep(50 * time.Millisecond)
	if waits() {
		t.Fatal("a quiet pane looks at its foreground group")
	}
	p.Recheck()
	testkit.Eventually(t, 10*time.Second, "looks after Recheck", waits)
	quiet()
}

func TestNotifyOutputTellsOfTheNextOutputOnce(t *testing.T) {
	p, r := startHelper(t, "lines", "1")
	waitScreen(t, p, "line 1")
	if n := r.count(Output); n != 0 {
		t.Fatalf("%d Output events nobody asked for", n)
	}
	p.NotifyOutput()
	p.ops.push(func(a *actor) { a.write([]byte("a")); a.write([]byte("b")) })
	testkit.Eventually(t, 10*time.Second, "the Output event", func() bool { return r.count(Output) > 0 })
	p.Snapshot(0, false) // both writes are done
	if n := r.count(Output); n != 1 {
		t.Fatalf("%d Output events after one NotifyOutput", n)
	}
}

func TestAReflowingResizeCallsOnReflowBeforeTheNextSnapshot(t *testing.T) {
	o, _ := options(t, "lines", "300")
	o.Cols = 80
	var (
		mu                sync.Mutex
		calls             int
		now               int64
		okFollowed, okNot bool
		followed, other   = int64(-1), int64(-1)
	)
	o.OnReflow = func(remap func(abs int64) (int64, bool)) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		now, okFollowed = remap(followed)
		_, okNot = remap(other)
	}
	p := start(t, o)
	waitScreen(t, p, "line 300")
	f, n := findLine(t, p, "line 150"), findLine(t, p, "line 151")
	mu.Lock()
	followed, other = f, n
	mu.Unlock()
	p.Follow(f)
	p.Resize(4, 24)
	s := p.Snapshot(0, false)
	mu.Lock()
	defer mu.Unlock()
	if s.Cols != 4 {
		t.Fatalf("the snapshot after Resize is %d columns wide", s.Cols)
	}
	if calls != 1 {
		t.Fatalf("OnReflow ran %d times before the next snapshot, want 1", calls)
	}
	if !okFollowed {
		t.Fatalf("the remap does not place the followed line")
	}
	if okNot {
		t.Errorf("the remap places a line that was not followed")
	}
	if got, _ := p.Text(vt.Pos{Line: now}, vt.Pos{Line: now + 1, Col: 3}, false); got != "line 150" {
		t.Errorf("the followed line is now %d with the text %q", now, got)
	}
}

func TestFollowAndUnfollowRunOnTheActor(t *testing.T) {
	o, _ := options(t, "lines", "300")
	o.Cols = 80
	var (
		mu  sync.Mutex
		res = map[int64]bool{}
	)
	var lines []int64
	o.OnReflow = func(remap func(abs int64) (int64, bool)) {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range lines {
			_, ok := remap(l)
			res[l] = ok
		}
	}
	p := start(t, o)
	waitScreen(t, p, "line 300")
	a, b := findLine(t, p, "line 100"), findLine(t, p, "line 200")
	mu.Lock()
	lines = []int64{a, b}
	mu.Unlock()
	var wg sync.WaitGroup
	for _, l := range []int64{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				p.Follow(l)
				p.Unfollow(l)
			}
		}()
	}
	wg.Wait()
	// a twice, then one Unfollow: still followed. b: no longer.
	p.Follow(a)
	p.Follow(a)
	p.Unfollow(a)
	p.Resize(4, 24)
	p.Snapshot(0, false)
	mu.Lock()
	defer mu.Unlock()
	if !res[a] {
		t.Errorf("a line followed twice and unfollowed once is not remapped")
	}
	if res[b] {
		t.Errorf("a line followed and unfollowed as often is still remapped")
	}
}

func TestScrolledSnapshotStartsAtTop(t *testing.T) {
	o, _ := options(t, "lines", "100")
	o.Cols, o.Rows = 80, 10
	p := start(t, o)
	waitScreen(t, p, "line 100")
	top := findLine(t, p, "line 20")
	s := p.Snapshot(top, true)
	if !s.Scrolled || s.Top != top || s.Lines[0] != "line 20" || s.Lines[1] != "line 21" || len(s.Lines) != 10 {
		t.Fatalf("Snapshot(%d, true) = top %d scrolled %v lines %q", top, s.Top, s.Scrolled, s.Lines)
	}
	if s := p.Snapshot(-50, true); s.Top != s.First || s.Lines[0] != "line 1" {
		t.Errorf("a top before the history: Top %d (first %d), row 0 %q", s.Top, s.First, s.Lines[0])
	}
	live := p.Snapshot(0, false)
	if s := p.Snapshot(1<<40, true); s.Top != s.Base || strings.Join(s.Lines, "|") != strings.Join(live.Lines, "|") {
		t.Errorf("a top after the screen: Top %d (base %d), lines %q, live %q", s.Top, s.Base, s.Lines, live.Lines)
	}
}

func TestTextReachesHistory(t *testing.T) {
	o, _ := options(t, "lines", "100")
	o.Cols, o.Rows = 80, 10
	p := start(t, o)
	waitScreen(t, p, "line 100")
	l := findLine(t, p, "line 1")
	if s := p.Snapshot(0, false); l >= s.Base {
		t.Fatalf("line 1 at %d is not in the history (base %d)", l, s.Base)
	}
	text, cut := p.Text(vt.Pos{Line: l}, vt.Pos{Line: l + 2, Col: 79}, false)
	if text != "line 1\nline 2\nline 3" || cut {
		t.Errorf("Text = %q, cut %v", text, cut)
	}
	if text, _ := p.Text(vt.Pos{Line: l, Col: 1}, vt.Pos{Line: l + 1, Col: 2}, true); text != "in\nin" {
		t.Errorf("block Text = %q", text)
	}
}

func TestWatchWakesOncePerChunkAndNeverBlocks(t *testing.T) {
	o, _ := options(t, "flood", "4")
	o.Cols = 80
	p := start(t, o)
	release := make(chan struct{})
	var stuck atomic.Int32
	p.Watch(func() {
		stuck.Add(1)
		<-release // a watcher that never returns
	})
	var wakes atomic.Int64
	p.Watch(func() { wakes.Add(1) })
	t.Cleanup(func() { close(release) })
	testkit.Eventually(t, 2*time.Minute, `"done" while a watcher is stuck`, func() bool {
		for _, l := range p.Snapshot(0, false).Lines {
			if l == "done" {
				return true
			}
		}
		return false
	})
	parsed := p.a.parsed.Load()
	if w := wakes.Load(); w == 0 || w > parsed {
		t.Errorf("%d wakes for %d parsed chunks", w, parsed)
	}
	if n := stuck.Load(); n != 1 {
		t.Errorf("the stuck watcher was called %d times", n)
	}
	// A cancelled watcher is not woken again.
	var after atomic.Int64
	cancel := p.Watch(func() { after.Add(1) })
	cancel()
	cancel()
	before := p.a.parsed.Load()
	p.Key(vt.Key{Name: "z", Text: "z"}) // echoed: one more chunk of output
	testkit.Eventually(t, 20*time.Second, "the echo is parsed", func() bool { return p.a.parsed.Load() > before })
	if n := after.Load(); n != 0 {
		t.Errorf("a cancelled watcher was woken %d times", n)
	}
}

func TestAProgramsChunkedPNGIsInItsPanesImagesOnceComplete(t *testing.T) {
	const size = 3*kittyChunk + 100 // four chunks of base64
	p := start(t, graphicsOptions(t, NewGraphicsBudget(), "kitty", fmt.Sprintf("7:%d:10:3:p", size)))
	waitScreen(t, p, "half 7")
	// Every chunk but the last has been parsed: nothing is kept yet.
	probe(p, func(a *actor) {})
	if got := p.Images(); len(got) != 0 {
		t.Fatalf("before its last chunk the pane keeps %+v", got)
	}
	p.Paste("x", false, false)
	waitScreen(t, p, "sent 7")
	imgs := waitImages(t, p, 7)
	in := imgs[0]
	if in.Format != graphics.FormatPNG || in.Size != size || in.Compressed || in.DataGen == 0 {
		t.Errorf("image %+v", in)
	}
	if want := []graphics.Placement{{ID: 0, Cols: 10, Rows: 3}}; !slices.Equal(in.Placements, want) {
		t.Errorf("placements %+v, want %+v", in.Placements, want)
	}
	if data, ok := p.ImageData(7, in.DataGen); !ok || !bytes.Equal(data, kittyData(size)) {
		t.Errorf("ImageData(7, %d) = %d bytes, %v; want the %d bytes sent", in.DataGen, len(data), ok, size)
	}
	if _, ok := p.ImageData(7, in.DataGen+1); ok {
		t.Error("ImageData answered for a gen the image never had")
	}
	if _, ok := p.ImageData(8, in.DataGen); ok {
		t.Error("ImageData answered for an image the program never sent")
	}
	// Nothing of the commands reached the screen.
	if strings.Contains(screen(p), "a=T") || strings.Contains(screen(p), "iVBOR") {
		t.Errorf("the commands were drawn:\n%s", screen(p))
	}
}

// replyOf is the reply the helper kittyquery printed last, read from its
// hex, after waiting for its count'th reply.
func replyOf(t *testing.T, p *Pane, count int) string {
	t.Helper()
	var lines []string
	testkit.Eventually(t, 20*time.Second, fmt.Sprintf("reply %d", count), func() bool {
		lines = lines[:0]
		for _, l := range strings.Split(screen(p), "\n") {
			if r, ok := strings.CutPrefix(l, "reply "); ok {
				lines = append(lines, r)
			}
		}
		return len(lines) >= count
	})
	r, ok := unhex(lines[count-1])
	if !ok {
		t.Fatalf("reply %q is not hex", lines[count-1])
	}
	return r
}

func TestAProgramsKittyQueryIsAnsweredOnlyWhileAGraphicsViewerIsCounted(t *testing.T) {
	p := start(t, graphicsOptions(t, NewGraphicsBudget(), "kittyquery"))
	waitScreen(t, p, "ready")
	const ok = "\x1b_Gi=31;OK\x1b\\"
	steps := []struct {
		viewers int
		answer  bool
	}{{0, false}, {1, true}, {2, true}, {0, false}}
	for i, step := range steps {
		p.SetGraphicsViewers(step.viewers)
		p.Paste("q", false, false)
		r := replyOf(t, p, i+1)
		if !strings.HasPrefix(r, "\x1b[?") && !strings.HasPrefix(r, ok+"\x1b[?") || !strings.HasSuffix(r, "c") {
			t.Fatalf("with %d viewers the program read %q", step.viewers, r)
		}
		if got := strings.HasPrefix(r, ok); got != step.answer {
			t.Errorf("with %d viewers the query was answered: %v (the program read %q)", step.viewers, got, r)
		}
	}
	// A pane without a budget lists no images; its terminal answers as it
	// always did, whatever the viewers.
	o, _ := options(t, "kittyquery")
	q := start(t, o)
	waitScreen(t, q, "ready")
	q.SetGraphicsViewers(0)
	q.Paste("q", false, false)
	if r := replyOf(t, q, 1); !strings.HasSuffix(r, "c") || q.Images() != nil {
		t.Errorf("a pane without a budget: the program read %q, Images %v", r, q.Images())
	}
}

func TestAPanesImagesWakeItsWatchers(t *testing.T) {
	b := graphics.NewBudgetOf(1000)
	a := start(t, graphicsOptions(t, b, "kitty", "1:600:4:2"))
	waitImages(t, a, 1)
	waitScreen(t, a, "sent 1")
	var wakes atomic.Int64
	a.Watch(func() { wakes.Add(1) })
	// The program of a writes nothing more; the transmit of another
	// pane under the same budget evicts a's image, and that wakes a's
	// watchers.
	other := start(t, graphicsOptions(t, b, "kitty", "2:600:4:2"))
	waitImages(t, other, 2)
	waitImages(t, a)
	testkit.Eventually(t, 5*time.Second, "a wake of the pane whose image was evicted", func() bool { return wakes.Load() > 0 })
}

func TestTwoPanesShareTheBudgetAndTheOldestImageIsEvicted(t *testing.T) {
	b := graphics.NewBudgetOf(1000)
	a := start(t, graphicsOptions(t, b, "kitty", "1:400:4:2"))
	waitImages(t, a, 1)
	other := start(t, graphicsOptions(t, b, "kitty", "2:400:4:2", "wait", "3:400:4:2"))
	waitImages(t, other, 2)
	if used := b.Used(); used != 800 {
		t.Fatalf("the budget holds %d bytes, want 800", used)
	}
	// The third image does not fit: the oldest of any pane goes, a's.
	other.Paste("x", false, false)
	waitImages(t, other, 2, 3)
	waitImages(t, a)
	if used := b.Used(); used != 800 {
		t.Errorf("the budget holds %d bytes, want 800", used)
	}
}

func TestAClosedPaneGivesItsImagesBackToTheBudget(t *testing.T) {
	b := graphics.NewBudgetOf(1 << 20)
	o := graphicsOptions(t, b, "kitty", "1:500:4:2", "exit")
	r := &recorder{}
	o.Notify = r.notify
	p := Start(o)
	waitExit(t, p, r)
	// An exited pane keeps the images of its last screen.
	imgs := waitImages(t, p, 1)
	if used := b.Used(); used != 500 {
		t.Fatalf("the budget holds %d bytes, want 500", used)
	}
	p.Close()
	if used := b.Used(); used != 0 {
		t.Errorf("after Close the budget holds %d bytes", used)
	}
	if got := p.Images(); len(got) != 0 {
		t.Errorf("a closed pane lists %+v", got)
	}
	if _, ok := p.ImageData(1, imgs[0].DataGen); ok {
		t.Error("a closed pane still gives the data of its image")
	}
}

func TestAnUnfinishedKittyCommandIsCountedInTheBudgetUntilThePaneCloses(t *testing.T) {
	// The program writes the start of a kitty command of 200 KiB in one
	// escape and never ends it: the pane's terminal holds it, counted in
	// the budget the images share, and gives it back when the pane closes.
	const size = 200 << 10
	b := graphics.NewBudgetOf(1 << 20)
	p := Start(graphicsOptions(t, b, "kittyopen", strconv.Itoa(size)))
	// Its buffer is counted past the 64 KiB a terminal keeps (internal/vt).
	testkit.Eventually(t, 10*time.Second, "the unfinished command counted", func() bool { return b.Buffered() >= size-64<<10 })
	p.Close()
	if n := b.Buffered(); n != 0 {
		t.Fatalf("after Close the budget counts %d bytes of unfinished commands", n)
	}

	// Under a budget whose buffers have no room for it the command is
	// dropped, and nothing stays counted.
	small := graphics.NewBudgetOf(64 << 10)
	q := start(t, graphicsOptions(t, small, "kittyopen", strconv.Itoa(size), "end"))
	waitScreen(t, q, "done")
	if n := small.Buffered(); n > 64<<10 || len(q.Images()) != 0 {
		t.Fatalf("a command without room counts %d bytes and kept %+v", n, q.Images())
	}
}
