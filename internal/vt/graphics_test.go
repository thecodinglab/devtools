//go:build cgo

package vt

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"devtools/internal/testkit"
)

// da1 is the engine's answer to CSI c (TestRepliesAreQueuedByResize).
const da1 = "\x1b[?62;22c"

// kittyQuery is the query of the kitty graphics protocol a program sends to
// learn whether the terminal takes images (an image of one pixel, a=q).
const kittyQuery = "Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA"

// graphicsLog records what OnGraphics was handed, copied, and answers each
// command with reply.
type graphicsLog struct {
	cmds  []string
	reply string
}

func (g *graphicsLog) options(o *Options) {
	o.OnGraphics = func(cmd []byte) []byte {
		g.cmds = append(g.cmds, string(cmd))
		if g.reply == "" {
			return nil
		}
		return []byte(g.reply)
	}
}

// graphicsTerm is a terminal with OnGraphics set, and its log.
func graphicsTerm(t *testing.T, cols, rows int, o ...func(*Options)) (*term, *graphicsLog) {
	t.Helper()
	g := &graphicsLog{}
	tm := termAt(t, cols, rows, append([]func(*Options){g.options}, o...)...)
	return tm, g
}

func TestAKittyCommandSplitAcrossWritesReachesTheHookWhole(t *testing.T) {
	const cmd = "Ga=T,f=24,s=1,v=1,i=5,q=2;AAAA"
	for _, st := range []string{"\x1b\\", "\x9c"} {
		stream := "ab\x1b_" + cmd + st + "cd"
		// Every cut of the stream in two, the one between ESC and the
		// backslash of ST included, and then the stream a byte at a time.
		for i := 0; i <= len(stream); i++ {
			tm, g := graphicsTerm(t, 20, 2)
			tm.Write([]byte(stream[:i]))
			tm.Write([]byte(stream[i:]))
			if len(g.cmds) != 1 || g.cmds[0] != cmd {
				t.Fatalf("ST %q cut at %d: the hook saw %q, want [%q]", st, i, g.cmds, cmd)
			}
			if got := tm.Row(0); got != "abcd" {
				t.Fatalf("ST %q cut at %d: row %q, want abcd", st, i, got)
			}
		}
		tm, g := graphicsTerm(t, 20, 2)
		for i := range len(stream) {
			tm.Write([]byte{stream[i]})
		}
		if len(g.cmds) != 1 || g.cmds[0] != cmd || tm.Row(0) != "abcd" {
			t.Fatalf("ST %q a byte at a time: the hook saw %q, row %q", st, g.cmds, tm.Row(0))
		}
	}
}

func TestTheHookSeesOnlyGraphicsCommandsEndedByST(t *testing.T) {
	ignored := map[string]string{
		"an APC of another protocol":   "\x1b_Xnot kitty\x1b\\",
		"an empty APC":                 "\x1b_\x1b\\",
		"an SOS string":                "\x1bXGa=q;AAAA\x1b\\",
		"a PM string":                  "\x1b^Ga=q;AAAA\x1b\\",
		"an 8-bit SOS inside a string": "\x1b_\x98Ga=q\x1b\\",
		"an APC cancelled by CAN":      "\x1b_Ga=q;AAAA\x18",
		"an APC cancelled by SUB":      "\x1b_Ga=q;AAAA\x1a",
		"an APC cut by an 8-bit CSI":   "\x1b_Ga=q;AAAA\x9b1m",
		"an APC cut by an 8-bit OSC":   "\x1b_Ga=q;AAAA\x9d2;title\x07",
		"an APC ended by ESC and CAN":  "\x1b_Ga=q;AAAA\x1b\x18",
	}
	var all strings.Builder
	for what, seq := range ignored {
		tm, g := graphicsTerm(t, 20, 2)
		tm.Write([]byte(seq + "x"))
		if len(g.cmds) != 0 {
			t.Errorf("%s %q: the hook saw %q", what, seq, g.cmds)
		}
		all.WriteString(seq)
	}
	// BEL ends an OSC, not an APC: inside an APC it is content, and the
	// command goes on to its ST.
	tm0, g0 := graphicsTerm(t, 20, 2)
	tm0.Write([]byte("\x1b_Ga=q;AAAA\x07"))
	if len(g0.cmds) != 0 {
		t.Errorf("an APC with a BEL: the hook saw %q before ST", g0.cmds)
	}
	tm0.Write([]byte("\x1b\\"))
	if len(g0.cmds) != 1 || g0.cmds[0] != "Ga=q;AAAA\x07" {
		t.Errorf("an APC with a BEL, then ST: the hook saw %q", g0.cmds)
	}
	// All of them in one stream, then a command: only the command is
	// reported, and the engine is at ground after each of them.
	tm, g := graphicsTerm(t, 40, 2)
	tm.Write([]byte(all.String() + "\x1b_Gi=9\x1b\\"))
	if len(g.cmds) != 1 || g.cmds[0] != "Gi=9" {
		t.Fatalf("the hook saw %q, want [\"Gi=9\"]", g.cmds)
	}
}

func TestAKittyCommandEndedByAnESCWithoutItsBackslashIsDropped(t *testing.T) {
	const ok = "\x1b_Gi=31;OK\x1b\\"
	// The engine leaves the string at the ESC, but only ESC and a
	// backslash is ST: with any other byte after the ESC the command never
	// ended, and neither the hook nor its reply sees it. Each stream is
	// written whole, cut after the ESC, and a byte at a time.
	streams := map[string]string{
		"ESC and CAN":            "\x1b_" + kittyQuery + "\x1b\x18\x1b[c",
		"ESC and DECSC":          "\x1b_" + kittyQuery + "\x1b7\x1b[c",
		"ESC and the next APC":   "\x1b_" + kittyQuery + "\x1b_Gi=2\x1b\\\x1b[c",
		"ESC and an 8-bit APC":   "\x1b_" + kittyQuery + "\x1b\x9fGi=2\x9c\x1b[c",
		"ESC and a CSI after it": "\x1b_" + kittyQuery + "\x1b[c",
	}
	for what, stream := range streams {
		cut := strings.Index(stream, "\x1b_"+kittyQuery+"\x1b") + len("\x1b_"+kittyQuery+"\x1b")
		for _, pieces := range [][]string{{stream}, {stream[:cut], stream[cut:]}, strings.Split(stream, "")} {
			tm, g := graphicsTerm(t, 20, 2)
			g.reply = ok
			for _, p := range pieces {
				tm.Write([]byte(p))
			}
			for _, c := range g.cmds {
				if c == kittyQuery {
					t.Fatalf("%s in %d pieces: the hook saw the query, all it saw: %q", what, len(pieces), g.cmds)
				}
			}
			if got := string(tm.Replies()); strings.Count(got, ok) != len(g.cmds) || !strings.HasSuffix(got, da1) {
				t.Fatalf("%s in %d pieces: Replies = %q for the commands %q", what, len(pieces), got, g.cmds)
			}
		}
	}
	// The next command after such an ESC is reported whole.
	tm, g := graphicsTerm(t, 20, 2)
	tm.Write([]byte("\x1b_Gi=1\x1b_Gi=2\x1b\\"))
	if len(g.cmds) != 1 || g.cmds[0] != "Gi=2" {
		t.Fatalf("two commands, the first ended by the ESC of the next: the hook saw %q, want [\"Gi=2\"]", g.cmds)
	}
}

func TestTheReplyOfTheHookComesBeforeTheDA1AnswerThatFollowsIt(t *testing.T) {
	const ok = "\x1b_Gi=31;OK\x1b\\"
	tm, g := graphicsTerm(t, 20, 2)
	g.reply = ok
	tm.Write([]byte("\x1b[c\x1b_" + kittyQuery + "\x1b\\\x1b[c"))
	if got, want := string(tm.Replies()), da1+ok+da1; got != want {
		t.Fatalf("Replies = %q, want %q", got, want)
	}
	// The same with the DA1 written before the backslash of ST arrives.
	tm.Write([]byte("\x1b_" + kittyQuery + "\x1b"))
	tm.Write([]byte("\\\x1b[c"))
	if got, want := string(tm.Replies()), ok+da1; got != want {
		t.Fatalf("Replies of a command split before its backslash = %q, want %q", got, want)
	}
}

func TestWithTheHookTheEngineAnswersNoKittyQueryAndKeepsNoImages(t *testing.T) {
	tm, g := graphicsTerm(t, 20, 4)
	tm.Write([]byte("\x1b_" + kittyQuery + "\x1b\\\x1b[c"))
	if got := string(tm.Replies()); got != da1 {
		t.Fatalf("Replies = %q, want only the DA1 answer %q", got, da1)
	}
	if len(g.cmds) != 1 || g.cmds[0] != kittyQuery {
		t.Fatalf("the hook saw %q", g.cmds)
	}
	if got := tm.kittyLimit(); got != 0 {
		t.Fatalf("the kitty storage limit of the primary screen is %d, want 0", got)
	}
	// The alternate screen, made after New, has no store either.
	tm.Write([]byte("\x1b[?1049h\x1b_Ga=T,f=24,s=1,v=1,i=7;AAAA\x1b\\\x1b_Ga=p,i=7\x1b\\\x1b[c"))
	if got := tm.kittyLimit(); got != 0 {
		t.Fatalf("the kitty storage limit of the alternate screen is %d, want 0", got)
	}
	if got := string(tm.Replies()); got != da1 {
		t.Fatalf("Replies on the alternate screen = %q, want only %q", got, da1)
	}
}

func TestWithoutTheHookTheEngineStillAnswersTheKittyQuery(t *testing.T) {
	tm := termAt(t, 20, 4)
	tm.Write([]byte("\x1b_" + kittyQuery + "\x1b\\\x1b[c"))
	if got, want := string(tm.Replies()), "\x1b_Gi=31;OK\x1b\\"+da1; got != want {
		t.Fatalf("Replies = %q, want %q", got, want)
	}
	if got := tm.kittyLimit(); got != 10_000_000 {
		t.Fatalf("the kitty storage limit is %d, want the library's 10 MB", got)
	}
}

func TestACommandLongerThanGraphicsMaxIsNotBufferedBeyondIt(t *testing.T) {
	const max = 100
	tm, g := graphicsTerm(t, 20, 2, func(o *Options) { o.GraphicsMax = max })
	long := "\x1b_G" + strings.Repeat("A", 1000) + "\x1b\\"
	for p := []byte(long); len(p) > 0; {
		n := min(len(p), 7)
		tm.Write(p[:n])
		p = p[n:]
		if c := cap(tm.graphics.buf); c > max {
			t.Fatalf("the buffer holds %d bytes, GraphicsMax is %d", c, max)
		}
	}
	if len(g.cmds) != 0 {
		t.Fatalf("a command of %d bytes reached the hook", len(g.cmds[0]))
	}
	// A command of exactly GraphicsMax bytes is reported, and so is one
	// after it: the long one left nothing behind.
	exact := "G" + strings.Repeat("B", max-1)
	tm.Write([]byte("\x1b_" + exact + "\x1b\\\x1b_Gi=2\x1b\\"))
	if len(g.cmds) != 2 || g.cmds[0] != exact || g.cmds[1] != "Gi=2" {
		t.Fatalf("the hook saw %d commands, want the one of %d bytes and Gi=2", len(g.cmds), max)
	}
	// The default bound is the continuation limit.
	tm2, _ := graphicsTerm(t, 20, 2)
	if tm2.graphics.max != continuationMax {
		t.Fatalf("GraphicsMax 0 bounds the buffer at %d, want %d", tm2.graphics.max, continuationMax)
	}
}

// heldBuffer counts what GraphicsHold granted and GraphicsFree took back,
// granting at most room bytes in all.
type heldBuffer struct{ held, room int }

func (h *heldBuffer) options(o *Options) {
	o.GraphicsHold = func(n int) bool {
		if h.held+n > h.room {
			return false
		}
		h.held += n
		return true
	}
	o.GraphicsFree = func(n int) { h.held -= n }
}

func TestTheCaptureBufferIsHeldThroughGraphicsHoldAndGivenBackByClose(t *testing.T) {
	// An unfinished command of 512 KiB holds its buffer, every byte of it
	// past the 64 KiB kept between commands granted, for as long as it
	// stays unfinished.
	h := &heldBuffer{room: 1 << 20}
	tm, g := graphicsTerm(t, 20, 2, func(o *Options) { o.GraphicsMax = 8 << 20 }, h.options)
	tm.Write([]byte("\x1b_Ga=t,f=100,i=1;"))
	tm.Write(bytes.Repeat([]byte("A"), 512<<10))
	if c := cap(tm.graphics.buf); h.held != c-graphicsKeep || c < 512<<10 {
		t.Fatalf("an unfinished command holds a buffer of %d bytes, %d granted", c, h.held)
	}
	// Past what GraphicsHold grants it is dropped whole, though under
	// GraphicsMax, and its buffer goes back at once, not at its end.
	tm.Write(bytes.Repeat([]byte("A"), 1<<20))
	if h.held != 0 || cap(tm.graphics.buf) != 0 {
		t.Fatalf("a command refused room still holds %d bytes, %d granted", cap(tm.graphics.buf), h.held)
	}
	tm.Write([]byte("\x1b\\"))
	if len(g.cmds) != 0 {
		t.Fatalf("a command refused room reached the hook (%d bytes)", len(g.cmds[0]))
	}
	// A command that fits reaches the hook, and the small buffer it leaves
	// asks for nothing; a long one cut by Close gives its bytes back.
	tm.Write([]byte("\x1b_" + kittyQuery + "\x1b\\"))
	if len(g.cmds) != 1 || g.cmds[0] != kittyQuery {
		t.Fatalf("the hook saw %q, want the query", g.cmds)
	}
	if c := cap(tm.graphics.buf); h.held != 0 || c == 0 || c > graphicsKeep {
		t.Fatalf("the buffer kept between commands is %d bytes, %d granted", c, h.held)
	}
	tm.Write([]byte("\x1b_Ga=t,i=2;" + strings.Repeat("B", 100<<10)))
	tm.Close()
	if h.held != 0 {
		t.Fatalf("after Close %d bytes are still granted", h.held)
	}

	// A terminal restored in the middle of a command holds the buffer of
	// its rest the same way, and so gives it back.
	src, _ := graphicsTerm(t, 20, 2)
	src.Write([]byte("\x1b_Ga=t,i=3;" + strings.Repeat("C", 100<<10)))
	rh := &heldBuffer{room: 1 << 20}
	r := roundTrip(t, src, (&graphicsLog{}).options, rh.options)
	if c := cap(r.graphics.buf); rh.held != c-graphicsKeep || c < 100<<10 {
		t.Fatalf("the restored command holds a buffer of %d bytes, %d granted", c, rh.held)
	}
	r.Close()
	if rh.held != 0 {
		t.Fatalf("after Close of the restored terminal %d bytes are still granted", rh.held)
	}
}

func TestAKittyCommandCutByARestoreReachesTheHookOfTheRestoredTerminal(t *testing.T) {
	const cmd = "Ga=T,f=24,s=1,v=1,i=4;AAAA"
	tm, g := graphicsTerm(t, 20, 3)
	tm.Write([]byte("x\x1b_" + cmd[:len(cmd)-2]))
	rg := &graphicsLog{}
	r := roundTrip(t, tm, rg.options)
	if len(g.cmds) != 0 {
		t.Fatalf("the hook saw %q before the command ended", g.cmds)
	}
	// The rest of the command completes the string the snapshot was taken
	// in: the restored terminal reports it whole, then the next one.
	r.Write([]byte(cmd[len(cmd)-2:] + "\x1b\\y\x1b_Gi=3\x1b\\z\x1b[c"))
	if len(rg.cmds) != 2 || rg.cmds[0] != cmd || rg.cmds[1] != "Gi=3" {
		t.Fatalf("after the restore the hook saw %q, want [%q \"Gi=3\"]", rg.cmds, cmd)
	}
	if got := r.Row(0); got != "xyz" {
		t.Fatalf("row %q, want xyz: the rest of the command was drawn", got)
	}
	if got := string(r.Replies()); got != da1 {
		t.Fatalf("Replies of the restored terminal = %q, want only %q", got, da1)
	}
	if got := r.kittyLimit(); got != 0 {
		t.Fatalf("the restored terminal's kitty storage limit is %d, want 0", got)
	}
}

func TestAQueryCutAnywhereByARestoreIsAnsweredBeforeTheDA1AfterIt(t *testing.T) {
	const ok = "\x1b_Gi=31;OK\x1b\\"
	for _, st := range []string{"\x1b\\", "\x9c"} {
		stream := "\x1b_" + kittyQuery + st + "\x1b[c"
		// Every cut up to the terminator; the cut between the ESC of ST
		// and its backslash is TestEncodeWaitsForTheBackslashOfAKittyCommand.
		for i := 1; i <= len("\x1b_"+kittyQuery); i++ {
			tm, _ := graphicsTerm(t, 20, 2)
			tm.Write([]byte(stream[:i]))
			rg := &graphicsLog{reply: ok}
			r := roundTrip(t, tm, rg.options)
			r.Write([]byte(stream[i:]))
			if len(rg.cmds) != 1 || rg.cmds[0] != kittyQuery {
				t.Fatalf("ST %q cut at %d: the hook saw %q", st, i, rg.cmds)
			}
			if got := string(r.Replies()); got != ok+da1 {
				t.Fatalf("ST %q cut at %d: Replies = %q, want %q", st, i, got, ok+da1)
			}
		}
	}
}

func TestARestoreInsideAStringThatIsNoKittyCommandReportsNothing(t *testing.T) {
	cuts := map[string][2]string{
		"an APC of another protocol":          {"\x1b_Xab", "cd\x1b\\"},
		"an SOS string":                       {"\x1bXGa=q", ";AAAA\x1b\\"},
		"a PM string":                         {"\x1b^Ga=q", ";AAAA\x1b\\"},
		"a command longer than GraphicsMax":   {"\x1b_G" + strings.Repeat("A", 60), strings.Repeat("A", 60) + "\x1b\\"},
		"a command cancelled after a restore": {"\x1b_Ga=q", ";AAAA\x18"},
	}
	for what, c := range cuts {
		tm, _ := graphicsTerm(t, 20, 2)
		tm.Write([]byte(c[0]))
		rg := &graphicsLog{}
		r := roundTrip(t, tm, rg.options, func(o *Options) { o.GraphicsMax = 100 })
		r.Write([]byte(c[1] + "\x1b_Gi=9\x1b\\"))
		if len(rg.cmds) != 1 || rg.cmds[0] != "Gi=9" {
			t.Errorf("%s: after the restore the hook saw %q, want only [\"Gi=9\"]", what, rg.cmds)
		}
	}
}

func TestEncodeWaitsForTheBackslashOfAKittyCommand(t *testing.T) {
	tm, g := graphicsTerm(t, 20, 2)
	tm.Write([]byte("\x1b_Gi=1\x1b"))
	// The snapshot would hold only the ESC: whether the command ended is
	// the next byte's to say, so the pane is not frozen until it came.
	if _, err := Encode(tm); err == nil {
		t.Fatal("Encode succeeded while a kitty command waits for the backslash of its ST")
	}
	tm.Write([]byte("\\"))
	if len(g.cmds) != 1 || g.cmds[0] != "Gi=1" {
		t.Fatalf("the hook saw %q, want [\"Gi=1\"]", g.cmds)
	}
	if _, err := Encode(tm); err != nil {
		t.Fatalf("Encode after the backslash: %v", err)
	}
	// Without the hook nothing waits: the engine alone ran the command.
	plain := termAt(t, 20, 2)
	plain.Write([]byte("\x1b_Gi=1\x1b"))
	if _, err := Encode(plain); err != nil {
		t.Fatalf("Encode of a terminal without the hook after the ESC: %v", err)
	}
}

func TestTheEngineBuffersNoUnfinishedKittyCommandOfAHookedPane(t *testing.T) {
	argv, env := testkit.HelperCommand(kittyRSSHelper)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the helper %s: %v", kittyRSSHelper, err)
	}
	var hooked, restored, plain int64
	if _, err := fmt.Sscan(string(out), &hooked, &restored, &plain); err != nil {
		t.Fatalf("the helper's output %q: %v", out, err)
	}
	// The measurement sees an engine that buffers: without the hook the
	// library keeps the command (its limit is 65 MiB).
	if plain < kittyRSSData/2 {
		t.Fatalf("without the hook the peak resident set grew by %d KiB, want at least %d: the measurement sees nothing", plain>>10, kittyRSSData>>11)
	}
	// ESTIMATE of the bound: the continuation the library tracks (at most
	// continuationMax) and the pieces of Write, far below the command.
	for what, grew := range map[string]int64{"a new terminal": hooked, "a restored terminal": restored} {
		if grew > 8<<20 {
			t.Errorf("%s with the hook: the peak resident set grew by %d KiB for an unfinished command of %d KiB, want at most 8 MiB", what, grew>>10, kittyRSSData>>10)
		}
	}
}

// kittyRSSHelper is the test binary run as a process of its own that
// writes an unfinished kitty command of kittyRSSData bytes into a hooked
// terminal of New, one of Restore, and one without the hook, in that
// order, and prints by how much the peak resident set grew for each: the
// peak only rises, so the one that should grow comes last.
const kittyRSSHelper = "vt-kitty-rss"

const kittyRSSData = 32 << 20

func init() { testkit.RegisterHelper(kittyRSSHelper, helperKittyRSS) }

func helperKittyRSS([]string) int {
	data := append([]byte("\x1b_Ga=T,f=24,i=1;"), bytes.Repeat([]byte("A"), kittyRSSData)...)
	hook := Options{Cols: 20, Rows: 2, GraphicsMax: 64, OnGraphics: func([]byte) []byte { return nil }}
	grow := func(tm Term) int64 {
		defer tm.Close()
		runtime.GC()
		before := peakRSS()
		tm.Write(data)
		return peakRSS() - before
	}
	fresh := New(hook)
	snap, err := Encode(fresh)
	fresh.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	restored, err := Restore(hook, snap, 0, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(grow(New(hook)), grow(restored), grow(New(Options{Cols: 20, Rows: 2})))
	return 0
}

// peakRSS is the peak resident set of this process in bytes (getrusage:
// bytes on Darwin, KiB elsewhere).
func peakRSS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss
	}
	return ru.Maxrss << 10
}

func TestATerminalWithTheHookDrawsWhatOneWithoutItDraws(t *testing.T) {
	// The capture only stops the engine at boundaries: every byte still
	// goes through it once, so the screens agree.
	stream := []byte("a\x1b_Gi=1;AAAA\x1b\\b\x1b[1;31mc\x1bXsos\x1b\\d\x1b]0;t\x07e\x1b_Gx\x18f\x1bP+q544e\x1b\\g\U0001F44D\x1b_Gq\x9ch")
	plain := termAt(t, 30, 3)
	hooked, _ := graphicsTerm(t, 30, 3)
	for i := range stream {
		plain.Write(stream[i : i+1])
		hooked.Write(stream[i : i+1])
	}
	if a, b := snapOf(plain), snapOf(hooked); a != b {
		t.Fatalf("with the hook:\n%s\nwithout:\n%s", b, a)
	}
	if got := stripSGR(plain.Row(0)); got != "abcdefg\U0001F44Dh" {
		t.Fatalf("row %q, want every printed character and no byte of a string", got)
	}
}

func BenchmarkWriteWithTheHook(b *testing.B) {
	benchWrite(b, func(o *Options) { o.OnGraphics = func([]byte) []byte { return nil } })
}

func BenchmarkWriteWithoutTheHook(b *testing.B) { benchWrite(b) }

// benchWrite writes 64 KiB of coloured text without any APC.
func benchWrite(b *testing.B, o ...func(*Options)) {
	tm := termAt(b, 200, 50, o...)
	line := []byte("\x1b[1;32mok\x1b[0m some output of a build, one line of it, with a number 12345\r\n")
	data := bytes.Repeat(line, (64<<10)/len(line))
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		tm.Write(data)
	}
}
