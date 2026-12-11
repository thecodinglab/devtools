package guard

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/graphics"
)

func TestProbeRefusesDevtoolsAndNamesTheHost(t *testing.T) {
	a := probe(t, answerDevtools)
	if a.XTVersion != "devtools 0.0.0-e6 florian-nixos" || !a.DA1 {
		t.Fatalf("Probe = %+v", a)
	}
	if n := a.Nested(); n == nil || n.Where != "devtools" || n.Host != "florian-nixos" {
		t.Errorf("Nested = %+v, want devtools on florian-nixos", n)
	}
	// A name that only starts with devtools, or carries no host, or a host
	// with bytes outside [A-Za-z0-9._-], is refused all the same; the host
	// shown is only ever one the engine could have answered.
	for name, host := range map[string]string{
		"devtools":                                 "",
		"devtools 1.0":                             "",
		"DevTools 1.0 m1":                          "m1",
		"devtoolsx 1.0 m1":                         "m1",
		"  devtools 1.0 mac-mini.local":            "mac-mini.local",
		"devtools 1.0 bad\x1b[2Jhost":              "",
		"devtools 1.0 hé":                          "",
		"devtools 1.0 " + strings.Repeat("a", 300): "",
	} {
		n := Answer{XTVersion: name, DA1: true}.Nested()
		if n == nil || n.Where != "devtools" || n.Host != host {
			t.Errorf("Nested of %q = %+v, want devtools with host %q", name, n, host)
		}
	}
}

func TestProbeRefusesATmuxPane(t *testing.T) {
	a := probe(t, answerTmux)
	if a.XTVersion != "tmux 3.8" || !a.DA1 {
		t.Fatalf("Probe = %+v", a)
	}
	if n := a.Nested(); n == nil || n.Where != "tmux" || n.Host != "" {
		t.Errorf("Nested = %+v, want tmux", n)
	}
	if n := (Answer{XTVersion: "TMUX next-3.9"}).Nested(); n == nil || n.Where != "tmux" {
		t.Errorf("Nested of another tmux version = %+v", n)
	}
}

// TestProbePassesEveryOtherName: only devtools and tmux are refused. The
// relays E6 recorded with names of their own, libghostty-vt without its
// XTVERSION callback and neovim's :terminal (libvterm), get a client.
func TestProbePassesEveryOtherName(t *testing.T) {
	for reply, name := range map[string]string{answerLibghostty: "libghostty", answerNvim: "libvterm(0.3)"} {
		a := probe(t, reply)
		if a.XTVersion != name || !a.DA1 {
			t.Fatalf("Probe = %+v", a)
		}
		if n := a.Nested(); n != nil {
			t.Errorf("Nested of %q = %+v, want nil", name, *n)
		}
	}
	var prefixes []string
	for _, r := range refused {
		prefixes = append(prefixes, r.prefix)
	}
	if got := strings.Join(prefixes, " "); got != "devtools tmux" {
		t.Errorf("the refused names are %q, want devtools and tmux", got)
	}
}

func TestProbePassesAnOrdinaryTerminal(t *testing.T) {
	for _, reply := range []string{
		answerTerminal,
		"\x1bP>|WezTerm 20240203\x1b\\\x1b[?65;1;9c",
		"\x1bP>|XTerm(390)\x1b\\\x1b[?64;1;2;6;9;15;16;17;18;21;22;28c",
		"\x1bP>|kitty(0.39.1)\x1b\\\x1b[?62;c",
		// A name that only contains a refused one is not refused.
		"\x1bP>|my-tmux-like 1\x1b\\\x1b[?62c",
	} {
		a := probe(t, reply)
		if a.XTVersion == "" || !a.DA1 {
			t.Errorf("Probe of %q = %+v", reply, a)
			continue
		}
		if n := a.Nested(); n != nil {
			t.Errorf("Nested of %q = %+v, want nil", a.XTVersion, *n)
		}
	}
	// XTVERSION alone, the DA1 answer still on its way when the time ran out,
	// is an ordinary terminal too.
	a, err := Probe(newFakeTerm(t, nil, []string{"\x1bP>|ghostty 1.3.1\x1b\\"}), 100*time.Millisecond)
	if err != nil || a.XTVersion != "ghostty 1.3.1" || a.DA1 {
		t.Fatalf("Probe without DA1 = %+v, %v", a, err)
	}
	if n := a.Nested(); n != nil {
		t.Errorf("Nested without DA1 = %+v", *n)
	}
}

// TestProbePassesATerminalWithoutAName: the Linux console answers DA1 and
// not XTVERSION, and a terminal that does not name itself is not one of the
// two the guard refuses.
func TestProbePassesATerminalWithoutAName(t *testing.T) {
	for _, reply := range []string{
		answerScreen,
		answerLinux,
		"\x1b[?62;22c",
		// An empty or blank name is no name.
		"\x1bP>|\x1b\\\x1b[?62;22c",
		"\x1bP>|  \x1b\\\x1b[?62;22c",
		// A name that never ends with ST is no answer.
		"\x1bP>|ghostty 1.3.1\x1b[?62;22c",
	} {
		a := probe(t, reply)
		if !a.DA1 || strings.TrimSpace(a.XTVersion) != "" {
			t.Errorf("Probe of %q = %+v, want DA1 and no name", reply, a)
			continue
		}
		if n := a.Nested(); n != nil {
			t.Errorf("Nested of %q = %+v, want nil", reply, *n)
		}
	}
	// The environment still refuses whatever the terminal answered.
	_, n, err := Check(newFakeTerm(t, nil, []string{answerLinux}), []string{"TMUX=/tmp/s,1,0"}, nil, time.Second)
	if err != nil || n == nil || n.Where != "tmux" {
		t.Errorf("Check with TMUX = %+v, %v; want tmux", n, err)
	}
}

func TestProbePassesASilentTerminal(t *testing.T) {
	check := func(t *testing.T, a Answer, err error, elapsed, timeout time.Duration) {
		t.Helper()
		if err != nil {
			t.Fatalf("Probe of a silent terminal: %v", err)
		}
		if a != (Answer{}) {
			t.Errorf("Probe of a silent terminal = %+v", a)
		}
		if n := a.Nested(); n != nil {
			t.Errorf("Nested of no answer = %+v, want nil", *n)
		}
		if elapsed < timeout || elapsed > timeout+time.Second {
			t.Errorf("Probe returned after %v, want the timeout %v", elapsed, timeout)
		}
	}
	t.Run("scripted", func(t *testing.T) {
		start := time.Now()
		a, err := Probe(newFakeTerm(t, []string{"typed"}, nil), 150*time.Millisecond)
		check(t, a, err, time.Since(start), 150*time.Millisecond)
	})
	t.Run("with a read deadline", func(t *testing.T) {
		p := newPipeTerm(t)
		p.answers.WriteString("typed\x1b[A")
		start := time.Now()
		a, err := Probe(p, 150*time.Millisecond)
		check(t, a, err, time.Since(start), 150*time.Millisecond)
		// The deadline is gone afterwards: the next read waits for its bytes.
		go func() {
			time.Sleep(50 * time.Millisecond)
			p.answers.WriteString("k")
		}()
		buf := make([]byte, 1)
		if n, err := p.Read(buf); err != nil || n != 1 || buf[0] != 'k' {
			t.Errorf("read after Probe = %d, %q, %v", n, buf[:n], err)
		}
	})
	t.Run("a timeout that is not positive", func(t *testing.T) {
		for _, d := range []time.Duration{0, -time.Second} {
			f := newFakeTerm(t, nil, []string{answerTerminal})
			if _, err := Probe(f, d); err == nil {
				t.Errorf("Probe with timeout %v: no error", d)
			}
			if w, _ := f.Written(); w != "" {
				t.Errorf("Probe with timeout %v wrote %q", d, w)
			}
		}
		if _, err := Probe(nil, time.Second); err == nil {
			t.Error("Probe(nil): no error")
		}
	})
	t.Run("a terminal that cannot be written", func(t *testing.T) {
		if _, err := Probe(failingTerm{}, time.Second); err == nil {
			t.Error("Probe of a failing terminal: no error")
		}
		if _, err := Probe(shortWriter{}, time.Second); !errors.Is(err, io.ErrShortWrite) {
			t.Errorf("Probe of a short writer: %v", err)
		}
	})
}

// shortWriter accepts one byte of every write and returns no error.
type shortWriter struct{}

func (shortWriter) Read([]byte) (int, error)    { select {} }
func (shortWriter) Write(b []byte) (int, error) { return 1, nil }

func TestProbeReadsAnswersSplitAcrossReads(t *testing.T) {
	for _, reply := range []string{answerDevtools, answerTmux, answerScreen, answerNvim, answerTerminal} {
		want := probe(t, reply)
		// Every split into two reads.
		for i := 1; i < len(reply); i++ {
			if got := probe(t, reply[:i], reply[i:]); got != want {
				t.Errorf("Probe of %q split at %d = %+v, want %+v", reply, i, got, want)
			}
		}
		// One byte per read.
		var bytewise []string
		for i := range len(reply) {
			bytewise = append(bytewise, reply[i:i+1])
		}
		if got := probe(t, bytewise...); got != want {
			t.Errorf("Probe of %q byte by byte = %+v, want %+v", reply, got, want)
		}
	}
	// The same through a pipe with a read deadline, the answer written in
	// pieces with pauses between them.
	p := newPipeTerm(t)
	go func() {
		buf := make([]byte, len(queries))
		p.queries.Read(buf)
		for _, piece := range []string{"\x1bP", ">|tmux", " 3.8\x1b", "\\\x1b[?1;", "2;4c"} {
			p.answers.WriteString(piece)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	a, err := Probe(p, 2*time.Second)
	if err != nil || a.XTVersion != "tmux 3.8" || !a.DA1 {
		t.Errorf("Probe through a pipe = %+v, %v", a, err)
	}
}

func TestProbeDiscardsTypedBytes(t *testing.T) {
	typed := []string{
		"ls -l\r",
		"\x1b[A\x1b[1;5C\x1bOP",        // arrows, a function key
		"\x1b[>1;0;0c\x1b[0n\x1b[2;3R", // DA2, DSR, a cursor report: no DA1
		"\x1bPq#0;2;0;0;0\x1b\\",       // another DCS string
		"\x1b]11;rgb:0000/0000/0000\x1b\\",
		"\x03\x1b",
	}
	f := newFakeTerm(t, typed, []string{answerTmux, "after the answer"})
	a, err := Probe(f, 2*time.Second)
	if err != nil || a.XTVersion != "tmux 3.8" || !a.DA1 {
		t.Fatalf("Probe with typed bytes before the answer = %+v, %v", a, err)
	}
	if n := a.Nested(); n == nil || n.Where != "tmux" {
		t.Errorf("Nested = %+v", n)
	}
	// Typed bytes inside the answer's gap, and a typed ESC [ ? that never
	// becomes a DA1 answer.
	a = probe(t, "x\x1b[?1", "\x1bP>|ghostty 1.3.1\x1b\\", "q\x1b[?62;22c", "rest")
	if a.XTVersion != "ghostty 1.3.1" || !a.DA1 || a.Nested() != nil {
		t.Errorf("Probe with typed bytes between the answers = %+v", a)
	}
	// A second, pasted XTVERSION answer can only make the verdict a refusal.
	for _, reply := range []string{
		"\x1bP>|ghostty 1.3.1\x1b\\\x1bP>|tmux 3.8\x1b\\\x1b[?62c",
		"\x1bP>|tmux 3.8\x1b\\\x1bP>|ghostty 1.3.1\x1b\\\x1b[?62c",
	} {
		if a := probe(t, reply); a.Nested() == nil {
			t.Errorf("Probe of two names %q = %+v passed", reply, a)
		}
	}
	// A very long name is cut and keeps its verdict.
	a = probe(t, "\x1bP>|tmux "+strings.Repeat("9", 10000)+"\x1b\\\x1b[?1;2;4c")
	if len(a.XTVersion) != maxName || a.Nested() == nil {
		t.Errorf("Probe of a long name kept %d bytes, Nested %+v", len(a.XTVersion), a.Nested())
	}
}

// TestProbeWritesExactlyTheTwoQueries: a terminal that is not kitty or
// Ghostty is asked XTVERSION and DA1, and nothing else.
func TestProbeWritesExactlyTheTwoQueries(t *testing.T) {
	f := newFakeTerm(t, nil, []string{answerXterm})
	if _, err := Probe(f, time.Second); err != nil {
		t.Fatal(err)
	}
	written, writes := f.Written()
	if written != "\x1b[>q\x1b[c" || writes != 1 {
		t.Errorf("Probe wrote %q in %d writes, want CSI > q then CSI c in one", written, writes)
	}
	// The same on a silent terminal: nothing is written again or added.
	f = newFakeTerm(t, nil, nil)
	if _, err := Probe(f, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if written, writes := f.Written(); written != queries || writes != 1 {
		t.Errorf("Probe of a silent terminal wrote %q in %d writes", written, writes)
	}
	// And through a pipe.
	p := newPipeTerm(t)
	p.answerAfterQueries(t, answerXterm)
	if _, err := Probe(p, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	p.w.Close()
	var all bytes.Buffer
	buf := make([]byte, 64)
	for {
		n, err := p.queries.Read(buf)
		all.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if all.Len() != 0 {
		t.Errorf("Probe wrote %q after the queries", all.String())
	}
}

// FuzzProbeAnswer feeds arbitrary bytes as the terminal's reply. Probe never
// panics, does not depend on how the bytes are split into reads, keeps a
// bounded name that it really read, and its verdict obeys the guard: a
// refusal exactly for a name on the list, and a tmux answer after typed
// bytes without ESC is always found and refused.
func FuzzProbeAnswer(f *testing.F) {
	for _, s := range []string{
		answerDevtools, answerLibghostty, answerTmux, answerScreen, answerLinux, answerNvim, answerTerminal,
		"", "\x1b", "\x1bP>|", "\x1bP>|x\x1b", "\x1b[?", "\x1b[?c", "\x1b[?1;2c",
		"typed\x1b[A\x1bP>|tmux 3.8\x1b\\\x1b[?62c",
		"\x1bP>|ghostty\x1b\\\x1bP>|tmux\x1b\\",
		"\x1bP>|kitty(0.35.2)\x1b\\\x1b[?62;c\x1b_Gi=31;OK\x1b\\\x1b[?62;c",
	} {
		f.Add([]byte(s), uint8(1))
	}
	f.Fuzz(func(t *testing.T, data []byte, step uint8) {
		whole, errWhole := probeAll(t, [][]byte{data})
		size := int(step%16) + 1
		var pieces [][]byte
		for i := 0; i < len(data); i += size {
			pieces = append(pieces, data[i:min(i+size, len(data))])
		}
		split, errSplit := probeAll(t, pieces)
		// What follows the first DA1 answer in the same read is dropped,
		// so whether a graphics answer is found in it may depend on the
		// split; nothing else does.
		for _, a := range []Answer{whole, split} {
			if a.Graphics && (!a.DA1 || !graphics.DrawsPlaceholders(a.XTVersion)) {
				t.Fatalf("graphics without DA1 or a name that draws placeholders: %+v", a)
			}
		}
		whole.Graphics, split.Graphics = false, false
		if whole != split || (errWhole == nil) != (errSplit == nil) {
			t.Fatalf("whole %+v (%v), split by %d %+v (%v)", whole, errWhole, size, split, errSplit)
		}
		if len(whole.XTVersion) > maxName {
			t.Fatalf("name of %d bytes kept", len(whole.XTVersion))
		}
		if whole.XTVersion != "" && !bytes.Contains(data, []byte(whole.XTVersion)) {
			t.Fatalf("name %q is not in the reply", whole.XTVersion)
		}
		if whole.DA1 && errWhole != nil {
			t.Fatalf("DA1 found and an error: %v", errWhole)
		}
		_, on := refusedName(whole.XTVersion)
		if n := whole.Nested(); (n != nil) != on {
			t.Fatalf("Nested of %+v = %+v, want a refusal %v", whole, n, on)
		}
		if !bytes.ContainsRune(data, 0x1b) {
			withTmux := append(append([]byte(nil), data...), answerTmux...)
			a, err := probeAll(t, [][]byte{withTmux})
			if err != nil || a.XTVersion != "tmux 3.8" || !a.DA1 {
				t.Fatalf("tmux after %q: %+v, %v", data, a, err)
			}
			if n := a.Nested(); n == nil || n.Where != "tmux" {
				t.Fatalf("tmux after %q passed", data)
			}
		}
	})
}

// probeAll runs Probe on a terminal that replies with pieces and then hangs
// up, so a reply without DA1 ends at once and not at the timeout.
func probeAll(t *testing.T, pieces [][]byte) (Answer, error) {
	t.Helper()
	reply := make([]string, 0, len(pieces))
	for _, p := range pieces {
		reply = append(reply, string(p))
	}
	ft := newFakeTerm(t, nil, reply)
	ft.eof = true
	return Probe(ft, 5*time.Second)
}

// TestTheProbeAsksAboutKittyGraphicsOnlyAfterXTVersionNamedKittyOrGhostty:
// the graphics query is an APC string, which a terminal that does not know
// it may show as text, so only kitty from 0.28 and Ghostty from 1.0, by
// their XTVERSION answer and after their DA1 answer, are sent it, in a
// write of its own after the first two queries.
func TestTheProbeAsksAboutKittyGraphicsOnlyAfterXTVersionNamedKittyOrGhostty(t *testing.T) {
	if kittyQueries(31) != "\x1b_Ga=q,t=d,f=24,s=1,v=1,i=31;AAAA\x1b\\\x1b[c" {
		t.Fatalf("the second stage is %q, want the query of one pixel under i=31 and DA1", kittyQueries(31))
	}
	for _, reply := range []string{
		"\x1bP>|xterm(390)\x1b\\" + answerDA1,
		"\x1bP>|devtools 1.0 host\x1b\\" + answerDA1,
		answerLibghostty,
		answerTmux,
		answerScreen, // no name at all
		"\x1bP>|kitty(0.27.1)\x1b\\" + answerDA1,
		"\x1bP>|ghostty 0.9.9\x1b\\" + answerDA1,
		"\x1bP>|WezTerm 20240203-110809\x1b\\" + answerDA1,
		// kitty and Ghostty whose DA1 answer did not come in time
		"\x1bP>|kitty(0.35.2)\x1b\\",
		"\x1bP>|ghostty 1.1.3\x1b\\",
	} {
		f := newFakeTerm(t, nil, []string{reply})
		f.second = []string{answerKittyOK + answerDA1}
		a, err := Probe(f, 100*time.Millisecond)
		if err != nil || a.Graphics {
			t.Errorf("Probe of %q = %+v, %v; want no graphics", reply, a, err)
		}
		if written, writes := f.Written(); written != queries || writes != 1 || strings.Contains(written, "\x1b_") {
			t.Errorf("Probe of %q wrote %q in %d writes, want the two queries alone", reply, written, writes)
		}
	}
	for _, reply := range []string{
		"\x1bP>|kitty(0.35.2)\x1b\\" + answerDA1,
		"\x1bP>|kitty(0.28.0)\x1b\\" + answerDA1,
		"\x1bP>|ghostty 1.1.3\x1b\\" + answerDA1,
		"\x1bP>|ghostty 1.3.0-main+4f1c2a9\x1b\\" + answerDA1,
	} {
		f := newFakeTerm(t, nil, []string{reply})
		f.second = []string{answerKittyOK + answerDA1}
		a, err := Probe(f, 2*time.Second)
		if err != nil || !a.Graphics || !a.DA1 {
			t.Errorf("Probe of %q = %+v, %v; want graphics", reply, a, err)
		}
		if written, writes := f.Written(); written != queries+kittyQueries(testQueryID) || writes != 2 {
			t.Errorf("Probe of %q wrote %q in %d writes, want the two stages in two", reply, written, writes)
		}
	}
}

// TestAKittyOKBeforeDA1MeansGraphics, in one read, split at every byte,
// with typed bytes around it, and through a pipe with a read deadline.
func TestAKittyOKBeforeDA1MeansGraphics(t *testing.T) {
	want := Answer{XTVersion: "ghostty 1.3.1", DA1: true, Graphics: true}
	second := answerKittyOK + answerDA1
	var splits [][]string
	for i := 1; i < len(second); i++ {
		splits = append(splits, []string{second[:i], second[i:]})
	}
	splits = append(splits,
		[]string{second},
		[]string{"ls\r\x1b[A", answerKittyOK, "typed", answerDA1},
		// an answer that echoes more keys is the same OK
		[]string{"\x1b_Gi=31,p=0;OK\x1b\\" + answerDA1},
	)
	for _, pieces := range splits {
		f := newFakeTerm(t, nil, []string{answerTerminal})
		f.second = pieces
		if a, err := Probe(f, 2*time.Second); err != nil || a != want {
			t.Errorf("Probe with the second stage answered %q = %+v, %v; want %+v", pieces, a, err, want)
		}
	}
	p := newPipeTerm(t)
	p.answerStages(t, answerTerminal, []string{answerKittyOK, answerDA1})
	if a, err := Probe(p, 2*time.Second); err != nil || a != want {
		t.Errorf("Probe through a pipe = %+v, %v; want %+v", a, err, want)
	}
}

// TestAKittyAnswerAfterDA1OrNoneMeansNoGraphics: DA1 ends the second
// stage, so an OK after it is not looked at; an error, the OK of another
// id, and an OK that came before the query was sent (typed or pasted) are
// no OK. The second stage never changes the name or the verdict.
func TestAKittyAnswerAfterDA1OrNoneMeansNoGraphics(t *testing.T) {
	want := Answer{XTVersion: "ghostty 1.3.1", DA1: true}
	for _, c := range []struct {
		first  string
		second []string
	}{
		{answerTerminal, []string{answerDA1 + answerKittyOK}},
		{answerTerminal, []string{answerDA1, answerKittyOK}},
		{answerTerminal, []string{answerDA1}},
		{answerTerminal, []string{"\x1b_Gi=31;ENODATA:Insufficient image data\x1b\\" + answerDA1}},
		{answerTerminal, []string{"\x1b_Gi=7;OK\x1b\\" + answerDA1}},
		{answerTerminal, []string{"\x1b_Gi=31;OK" + answerDA1}}, // no ST: no answer
		{answerTerminal, []string{"\x1b_Gi=31;OK" + strings.Repeat("K", 100) + "\x1b\\" + answerDA1}},
		{answerTerminal, []string{"\x1bP>|tmux 3.8\x1b\\" + answerDA1}},
		{"\x1bP>|ghostty 1.3.1\x1b\\" + answerKittyOK + answerDA1, []string{answerDA1}},
	} {
		f := newFakeTerm(t, nil, []string{c.first})
		f.second = c.second
		a, err := Probe(f, 2*time.Second)
		if err != nil || a != want {
			t.Errorf("Probe of %q then %q = %+v, %v; want %+v", c.first, c.second, a, err, want)
		}
		if n := a.Nested(); n != nil {
			t.Errorf("Probe of %q then %q refused: %+v", c.first, c.second, *n)
		}
	}
	// A terminal that hangs up in the second stage passes without graphics
	// and without an error: the first stage was answered.
	f := newFakeTerm(t, nil, []string{answerTerminal})
	f.eof = true
	if a, err := Probe(f, 2*time.Second); err != nil || a != want {
		t.Errorf("Probe of a terminal that hangs up after its DA1 = %+v, %v; want %+v", a, err, want)
	}
}

// TestASilentSecondStageEndsAtTheDeadline: the two stages share the
// timeout, so a terminal that answers the first and not the second ends
// Probe when the timeout ends, not later, and what is typed meanwhile is
// read and discarded as in the first stage.
func TestASilentSecondStageEndsAtTheDeadline(t *testing.T) {
	const timeout = 300 * time.Millisecond
	want := Answer{XTVersion: "ghostty 1.3.1", DA1: true}
	check := func(t *testing.T, a Answer, err error, elapsed time.Duration) {
		t.Helper()
		if err != nil || a != want {
			t.Errorf("Probe = %+v, %v; want %+v", a, err, want)
		}
		if elapsed < timeout || elapsed > timeout+time.Second {
			t.Errorf("Probe returned after %v, want the timeout %v", elapsed, timeout)
		}
	}
	t.Run("scripted", func(t *testing.T) {
		f := newFakeTerm(t, nil, []string{answerTerminal})
		f.second = []string{"typed", "\x1b[A", answerKittyOK, "\x1b[?62"}
		start := time.Now()
		a, err := Probe(f, timeout)
		check(t, a, err, time.Since(start))
	})
	t.Run("with a read deadline", func(t *testing.T) {
		p := newPipeTerm(t)
		p.answerStages(t, answerTerminal, []string{"typed\x1b[A", answerKittyOK})
		start := time.Now()
		a, err := Probe(p, timeout)
		check(t, a, err, time.Since(start))
		// The deadline is gone afterwards: the next read waits for its bytes.
		go func() {
			time.Sleep(50 * time.Millisecond)
			p.answers.WriteString("k")
		}()
		buf := make([]byte, 1)
		if n, err := p.Read(buf); err != nil || n != 1 || buf[0] != 'k' {
			t.Errorf("read after Probe = %d, %q, %v", n, buf[:n], err)
		}
	})
}

// TestAnOKWaitingBeforeTheQueryIsNoAnswer: an OK that was on its way
// before the second stage went out (the late answer of another probe, or
// one typed or pasted) and arrives in a read of its own after the first
// DA1 is not the answer to this probe's query, which asks under an id of
// its own; a terminal that ignored the query answers DA1 alone. Only an OK
// under the query's id counts, wherever the reads split.
func TestAnOKWaitingBeforeTheQueryIsNoAnswer(t *testing.T) {
	queryID(t, 4711)
	want := Answer{XTVersion: "ghostty 1.3.1", DA1: true}
	for _, first := range [][]string{
		{answerTerminal, answerKittyOK},
		{answerTerminal + answerKittyOK},
		{answerTerminal, "\x1b_Gi=31", ";OK\x1b\\"},
	} {
		f := newFakeTerm(t, nil, first)
		a, err := Probe(f, 2*time.Second)
		if err != nil || a != want {
			t.Errorf("Probe of %q, the query ignored, = %+v, %v; want %+v", first, a, err, want)
		}
		f = newFakeTerm(t, nil, first)
		f.second = []string{"\x1b_Gi=4711;OK\x1b\\" + answerDA1}
		want := want
		want.Graphics = true
		if a, err := Probe(f, 2*time.Second); err != nil || a != want {
			t.Errorf("Probe of %q, the query answered, = %+v, %v; want %+v", first, a, err, want)
		}
	}
	// Every probe asks under an id of its own, above every id a window
	// gives its images.
	newQueryID = realQueryID
	seen := map[uint32]bool{}
	for range 64 {
		f := newFakeTerm(t, nil, []string{answerTerminal})
		if _, err := Probe(f, 2*time.Second); err != nil {
			t.Fatal(err)
		}
		written, _ := f.Written()
		_, keys, _ := strings.Cut(written, "\x1b_G")
		keys, _, _ = strings.Cut(keys, ";")
		var id uint32
		for _, kv := range strings.Split(keys, ",") {
			if v, ok := strings.CutPrefix(kv, "i="); ok {
				n, err := strconv.ParseUint(v, 10, 32)
				if err != nil {
					t.Fatalf("query %q: %v", written, err)
				}
				id = uint32(n)
			}
		}
		if id < 1<<24 {
			t.Fatalf("a query under id %d, want one above 2^24 (%q)", id, written)
		}
		seen[id] = true
	}
	if len(seen) < 60 {
		t.Errorf("64 probes asked under %d ids, want a fresh one each", len(seen))
	}
}

// TestTheSecondStageNeverWaitsInAWritePastTheTimeout: a terminal that
// answered the first stage and then stopped reading, its output queue
// full, does not hold Probe in the write of the graphics query past the
// timeout; the first stage's verdict stands, without graphics. A terminal
// whose writes cannot be bounded is not sent the query at all.
func TestTheSecondStageNeverWaitsInAWritePastTheTimeout(t *testing.T) {
	const timeout = 300 * time.Millisecond
	want := Answer{XTVersion: "ghostty 1.3.1", DA1: true}
	p := newPipeTerm(t)
	go func() {
		buf := make([]byte, len(queries))
		if _, err := io.ReadFull(p.queries, buf); err != nil {
			return
		}
		// Fill what Probe writes to until a write blocks, then answer.
		p.w.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		chunk := make([]byte, 4096)
		for {
			if _, err := p.w.Write(chunk); err != nil {
				break
			}
		}
		p.w.SetWriteDeadline(time.Time{})
		p.answers.WriteString(answerTerminal)
	}()
	type result struct {
		a   Answer
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		a, err := Probe(p, timeout)
		done <- result{a, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.a != want {
			t.Errorf("Probe = %+v, %v; want %+v", r.a, r.err, want)
		}
		if elapsed := time.Since(start); elapsed > timeout+time.Second {
			t.Errorf("Probe returned after %v, want within the timeout %v", elapsed, timeout)
		}
	case <-time.After(timeout + 5*time.Second):
		t.Fatalf("Probe still waits %v after its timeout of %v", 5*time.Second, timeout)
	}

	// Without SetWriteDeadline only the first stage goes out.
	f := newFakeTerm(t, nil, []string{answerTerminal})
	f.second = []string{answerKittyOK + answerDA1}
	a, err := Probe(struct {
		io.Reader
		io.Writer
	}{f, f}, 2*time.Second)
	if err != nil || a != want {
		t.Errorf("Probe of a terminal without a write deadline = %+v, %v; want %+v", a, err, want)
	}
	if written, writes := f.Written(); written != queries || writes != 1 {
		t.Errorf("Probe of a terminal without a write deadline wrote %q in %d writes, want the first stage alone", written, writes)
	}
}
