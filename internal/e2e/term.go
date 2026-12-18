package e2e

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"hash"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"

	"devtools/internal/graphics"
	"devtools/internal/proto"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
	"devtools/internal/vt"
)

// Term is a fake outer terminal: it owns a PTY, runs a client in it,
// answers XTVERSION and DA1 like a plain terminal, and keeps a screen
// through internal/vt.
//
// The screen is a vt.Term made by vt.New, the real engine (10.1.9 point 2).
// Everything the program writes is fed to it, and its replies (DA1, DSR,
// OSC 10 and 11, the kitty query) are written back to the program. XTVERSION
// is the one query the Term answers itself: the engine's answer is the one
// identity of the process, while a Term answers with TermOptions.Identity,
// so each Term of a test can stand in another context.
//
// With TermOptions.Graphics the Term also stands in a terminal that draws
// kitty images (kitty, Ghostty): the engine hands it every kitty graphics
// command, which it records and, for the query, answers itself.
//
// The shape is that of termtest.Terminal (10.1.6). termtest is P1-18's
// (wave 3) and did not exist when this package was written (wave 1), so
// the Term is built on the engine and creack/pty directly; it does not
// import termtest.
type Term struct {
	t        *testing.T
	m        *Machine
	o        TermOptions
	master   *os.File
	tty      string
	p        *proc
	readDone chan struct{}

	mu     sync.Mutex
	vt     vt.Term
	raw    bytes.Buffer
	filter queryFilter
	clips  []string
	bells  atomic.Int64
	gfx    graphicsLog
}

// TermOptions are the options of a Term.
type TermOptions struct {
	Cols, Rows int
	Env        []string // the marks of a context, e.g. TMUX=... and TMUX_PANE=..., or DEVTOOLS_MULTIPLEXER=tmux
	Identity   string   // XTVERSION answer; "" answers DA1 only
	Silent     bool     // answers nothing: the probe must time out
	// Graphics makes the Term a terminal that draws kitty images with
	// Unicode placeholders, as kitty and Ghostty do: its engine hands every
	// kitty graphics command to the Term (vt.Options.OnGraphics) instead
	// of keeping images itself, the Term records each one (Graphics) and
	// answers the query (a=q) with OK, before the DA1 answer of a DA1 that
	// follows it. With Identity graphicsIdentity the client's probe then
	// takes it for a terminal that draws placeholders. Without Graphics
	// the engine answers the query and keeps images as it always did, and
	// nothing is recorded.
	Graphics bool
}

// attachHooks run in Attach after the PTY is open and before the program
// starts, with the path of the terminal device. The fake multiplexers of
// the test files use them to report this device for their pane.
var attachHooks []func(m *Machine, o TermOptions, tty string)

// The colours the fake terminal answers OSC 10 and 11 with.
var termColors = vt.Colors{Fg: "#d0d0d0", Bg: "#000000", Dark: true}

// Attach starts `devtools <args>` (`devtools attach` without args) of
// machine m on a new PTY of the size of o (80 x 24 when zero), with
// m.Env(o.Env...) as its complete environment, and returns the terminal.
// The program runs in a new session with the PTY as its controlling
// terminal. When the test ends the program and its process group are
// killed if they still run.
func Attach(t *testing.T, m *Machine, o TermOptions, args ...string) *Term {
	t.Helper()
	if len(args) == 0 {
		args = []string{"attach"}
	}
	return StartIn(t, m, o, append([]string{m.Bin(devtools)}, args...), nil)
}

// StartIn starts argv in a Term as Attach starts devtools: on a new PTY,
// with m.Env(o.Env...) and then extra as its complete environment. It is
// for a program other than the client, a helper of testkit for instance.
func StartIn(t *testing.T, m *Machine, o TermOptions, argv, extra []string) *Term {
	t.Helper()
	testkit.RequirePTY(t)
	if o.Cols <= 0 {
		o.Cols = 80
	}
	if o.Rows <= 0 {
		o.Rows = 24
	}
	x := &Term{t: t, m: m, o: o, readDone: make(chan struct{})}
	screen, err := newScreen(o.Cols, o.Rows, x)
	if err != nil {
		t.Fatalf("e2e: the fake terminal: %v", err)
	}
	x.vt = screen

	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("e2e: open a PTY: %v", err)
	}
	if err := pty.Setsize(master, &pty.Winsize{Cols: uint16(o.Cols), Rows: uint16(o.Rows)}); err != nil {
		master.Close()
		slave.Close()
		t.Fatalf("e2e: size the PTY: %v", err)
	}
	x.master = master
	x.tty = slave.Name()
	for _, hook := range attachHooks {
		hook(m, o, x.tty)
	}
	env := mergeEnv(m.Env(o.Env...), extra...)
	p, err := startProc(argv[0], argv, env, []*os.File{slave, slave, slave}, m.Home,
		&syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0})
	slave.Close()
	if err != nil {
		master.Close()
		t.Fatalf("e2e: start %s: %v", strings.Join(argv, " "), err)
	}
	x.p = p
	m.addTerm(p.p.Pid)
	go x.readLoop()
	t.Cleanup(x.close)
	return x
}

// newScreen makes the engine terminal of a Term; x receives its callbacks.
// A build whose engine is still a stub panics in vt.New;
// that panic becomes an error, so a test fails with the reason instead of
// ending the test binary.
func newScreen(cols, rows int, x *Term) (screen vt.Term, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the terminal engine is missing: %v", r)
		}
	}()
	o := vt.Options{
		Cols: cols, Rows: rows, History: 1000, Colors: termColors,
		OnBell: func() { x.bells.Add(1) },
		// Runs inside Write, under x.mu.
		OnClipboard: func(b []byte) { x.clips = append(x.clips, string(b)) },
	}
	if x.o.Graphics {
		// Runs inside Write, under x.mu. A chunk of a transmit is at most
		// graphics.ChunkMax bytes of base64 from a client that keeps
		// kitty's limit; the engine's default bound of 1 MiB leaves room
		// for one that does not, and drops a longer command whole.
		o.OnGraphics = x.gfx.command
	}
	return vt.New(o), nil
}

// TTY returns the path of the terminal device the program runs on.
func (x *Term) TTY() string { return x.tty }

// Pid returns the pid of the program started in the terminal.
func (x *Term) Pid() int { return x.p.p.Pid }

// readLoop feeds everything the program writes into the engine and writes
// the replies back.
func (x *Term) readLoop() {
	defer close(x.readDone)
	buf := make([]byte, 32<<10)
	for {
		n, err := x.master.Read(buf)
		if n > 0 {
			x.feed(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// xtversionReply is the answer to XTVERSION: DCS > | text ST.
func xtversionReply(identity string) []byte {
	return []byte("\x1bP>|" + identity + "\x1b\\")
}

// feed hands one read to the engine, piece by piece around the XTVERSION
// queries, which the Term answers itself, and writes the replies in the
// order of the queries.
func (x *Term) feed(b []byte) {
	x.mu.Lock()
	x.raw.Write(b)
	var out []byte
	for _, piece := range x.filter.split(b) {
		if piece.query {
			if x.o.Identity != "" {
				out = append(out, xtversionReply(x.o.Identity)...)
			}
			continue
		}
		x.vt.Write(piece.data)
		out = append(out, x.vt.Replies()...)
	}
	x.mu.Unlock()
	if len(out) > 0 && !x.o.Silent {
		x.master.Write(out)
	}
}

// piece is a run of program output, or one XTVERSION query.
type piece struct {
	data  []byte
	query bool
}

// xtversionQueries are the two forms of XTVERSION: CSI > q and CSI > 0 q.
var xtversionQueries = [][]byte{[]byte("\x1b[>q"), []byte("\x1b[>0q")}

// queryFilter splits a byte stream at the XTVERSION queries. A query cut
// by a read is held back until the next read completes or refutes it.
type queryFilter struct{ pending []byte }

func (f *queryFilter) split(b []byte) []piece {
	data := append(f.pending, b...)
	f.pending = nil
	var out []piece
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] != 0x1b {
			continue
		}
		rest := data[i:]
		matched, partial := 0, false
		for _, q := range xtversionQueries {
			if bytes.HasPrefix(rest, q) {
				matched = len(q)
			} else if len(rest) < len(q) && bytes.HasPrefix(q, rest) {
				partial = true
			}
		}
		switch {
		case matched > 0:
			if i > start {
				out = append(out, piece{data: data[start:i]})
			}
			out = append(out, piece{query: true})
			start = i + matched
			i = start - 1
		case partial:
			if i > start {
				out = append(out, piece{data: data[start:i]})
			}
			f.pending = append([]byte(nil), rest...)
			return out
		}
	}
	if start < len(data) {
		out = append(out, piece{data: data[start:]})
	}
	return out
}

// Type writes raw bytes to the program, as typed on the terminal.
func (x *Term) Type(s string) {
	x.t.Helper()
	if _, err := x.master.WriteString(s); err != nil {
		x.t.Fatalf("e2e: type into the terminal: %v", err)
	}
}

// Key types one chord: "ctrl+space", "prefix+o", "enter", "alt+x",
// "shift+tab", "up", a single character. "prefix" is the devtools prefix,
// ctrl+space (8.3); "prefix+o" is the prefix followed by o. The bytes are
// those a terminal sends for the modes the program set: legacy encoding,
// with DECCKM for the cursor keys, or the engine's encoder when the program
// asked for kitty keyboard flags.
func (x *Term) Key(chord string) {
	x.t.Helper()
	b, err := x.encodeChord(chord)
	if err != nil {
		x.t.Fatalf("e2e: Key(%q): %v", chord, err)
	}
	x.Type(string(b))
}

// prefixChord is the devtools prefix (8.3).
const prefixChord = "ctrl+space"

func (x *Term) encodeChord(chord string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(chord, "prefix+"); ok {
		p, err := x.encodeChord(prefixChord)
		if err != nil {
			return nil, err
		}
		k, err := x.encodeChord(rest)
		if err != nil {
			return nil, err
		}
		return append(p, k...), nil
	}
	if chord == "prefix" {
		return x.encodeChord(prefixChord)
	}
	k, err := parseChord(chord)
	if err != nil {
		return nil, err
	}
	x.mu.Lock()
	modes := x.vt.Modes()
	var enc []byte
	if modes.Kitty != 0 {
		enc = encodeWithEngine(x.vt, k)
	}
	x.mu.Unlock()
	if enc != nil {
		return enc, nil
	}
	return legacyKey(k, modes.AppCursor)
}

// encodeWithEngine asks the engine's key encoder, nil when it has none yet
// (its stub panics until P1-03) or produced nothing.
func encodeWithEngine(t vt.Term, k vt.Key) (b []byte) {
	defer func() {
		if recover() != nil {
			b = nil
		}
	}()
	return t.EncodeKey(k)
}

// parseChord reads "mod+mod+key" into a key event of 4.2.6.
func parseChord(chord string) (vt.Key, error) {
	parts := strings.Split(chord, "+")
	name := parts[len(parts)-1]
	if name == "" && strings.HasSuffix(chord, "+") {
		name = "+"
		parts = parts[:len(parts)-1]
	}
	mod := 0
	for _, p := range parts[:len(parts)-1] {
		switch p {
		case "shift":
			mod |= proto.ModShift
		case "alt":
			mod |= proto.ModAlt
		case "ctrl":
			mod |= proto.ModCtrl
		case "super":
			mod |= proto.ModSuper
		case "":
		default:
			return vt.Key{}, fmt.Errorf("unknown modifier %q", p)
		}
	}
	if name == "esc" {
		name = "escape"
	}
	if !proto.ValidKey(name) {
		return vt.Key{}, fmt.Errorf("unknown key %q", name)
	}
	k := vt.Key{Name: name, Mod: mod}
	if len([]rune(name)) == 1 && mod&^proto.ModShift == 0 {
		k.Text = name
	}
	if name == "space" && mod&^proto.ModShift == 0 {
		k.Text = " "
	}
	return k, nil
}

// legacyKeys are the legacy encodings of the named keys without modifiers.
var legacyKeys = map[string]string{
	"enter": "\r", "tab": "\t", "backspace": "\x7f", "escape": "\x1b", "space": " ",
	"up": "\x1b[A", "down": "\x1b[B", "right": "\x1b[C", "left": "\x1b[D",
	"home": "\x1b[H", "end": "\x1b[F", "pageup": "\x1b[5~", "pagedown": "\x1b[6~",
	"insert": "\x1b[2~", "delete": "\x1b[3~",
	"f1": "\x1bOP", "f2": "\x1bOQ", "f3": "\x1bOR", "f4": "\x1bOS",
	"f5": "\x1b[15~", "f6": "\x1b[17~", "f7": "\x1b[18~", "f8": "\x1b[19~",
	"f9": "\x1b[20~", "f10": "\x1b[21~", "f11": "\x1b[23~", "f12": "\x1b[24~",
}

// legacyKey encodes k as a terminal without kitty flags does (xterm).
func legacyKey(k vt.Key, appCursor bool) ([]byte, error) {
	alt := k.Mod&proto.ModAlt != 0
	ctrl := k.Mod&proto.ModCtrl != 0
	shift := k.Mod&proto.ModShift != 0
	var s string
	switch {
	case k.Name == "tab" && shift && !ctrl && !alt:
		s = "\x1b[Z"
	case k.Name == "space" && ctrl:
		s = "\x00"
	case ctrl && len(k.Name) == 1:
		c := k.Name[0]
		switch {
		case c >= 'a' && c <= 'z':
			s = string(rune(c - 'a' + 1))
		case c >= '@' && c <= '_':
			s = string(rune(c - '@'))
		case c == '?':
			s = "\x7f"
		default:
			return nil, fmt.Errorf("ctrl+%s has no legacy encoding", k.Name)
		}
	case k.Mod&^(proto.ModAlt|proto.ModShift) != 0:
		return nil, fmt.Errorf("%s with these modifiers needs the kitty encoder", k.Name)
	default:
		if seq, ok := legacyKeys[k.Name]; ok {
			s = seq
			if appCursor && len(seq) == 3 && strings.ContainsRune("ABCD", rune(seq[2])) {
				s = "\x1bO" + seq[2:]
			}
			if shift && k.Name != "space" {
				return nil, fmt.Errorf("shift+%s needs the kitty encoder", k.Name)
			}
		} else {
			s = k.Name
			if shift {
				s = strings.ToUpper(s)
			}
		}
	}
	if alt {
		s = "\x1b" + s
	}
	return []byte(s), nil
}

// Resize changes the size of the PTY and of the screen; the kernel sends
// SIGWINCH to the program.
func (x *Term) Resize(cols, rows int) {
	x.t.Helper()
	x.mu.Lock()
	x.vt.Resize(cols, rows)
	out := x.vt.Replies()
	x.mu.Unlock()
	if err := pty.Setsize(x.master, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}); err != nil {
		x.t.Fatalf("e2e: resize the PTY: %v", err)
	}
	if len(out) > 0 && !x.o.Silent {
		x.master.Write(out)
	}
}

// SetColors changes the colours and the scheme the terminal answers OSC
// 10, OSC 11 and CSI ? 996 n with, as a terminal that follows the desktop
// between light and dark does. When the program enabled mode 2031 and the
// scheme flipped, the engine's report (CSI ? 997 ; 1 n or 2 n) is written
// to it, as Ghostty writes it, and returned.
func (x *Term) SetColors(c vt.Colors) []byte {
	x.t.Helper()
	x.mu.Lock()
	x.vt.SetColors(c)
	out := x.vt.Replies()
	x.mu.Unlock()
	if len(out) > 0 && !x.o.Silent {
		x.master.Write(out)
	}
	return out
}

// Golden returns the screen in the form of the golden files (10.1.2).
func (x *Term) Golden() golden.Screen {
	x.mu.Lock()
	defer x.mu.Unlock()
	cols, rows := x.vt.Size()
	s := golden.Screen{Cols: cols, Rows: rows, Lines: make([]string, rows)}
	for y := range rows {
		s.Lines[y] = x.vt.Row(y)
	}
	c := x.vt.Cursor()
	s.CursorX, s.CursorY, s.CursorVisible = c.X, c.Y, c.Visible
	return s
}

// Screen returns the rows of the screen as plain text, trailing blanks
// removed.
func (x *Term) Screen() []string {
	s := x.Golden()
	out := make([]string, len(s.Lines))
	for i, row := range s.Lines {
		out[i] = golden.PlainRow(row)
	}
	return out
}

// WaitFor waits until text is on the screen and returns how long that
// took. The test fails after d, with the screen.
func (x *Term) WaitFor(text string, d time.Duration) time.Duration {
	x.t.Helper()
	start := time.Now()
	for {
		if strings.Contains(strings.Join(x.Screen(), "\n"), text) {
			return time.Since(start)
		}
		if time.Since(start) > d {
			x.t.Fatalf("e2e: %q did not appear within %v; screen:\n%s", text, d, x.Golden().Plain())
		}
		time.Sleep(time.Millisecond)
	}
}

// BellCount returns how many times the program rang the bell.
func (x *Term) BellCount() int { return int(x.bells.Load()) }

// Clipboard returns the OSC 52 payloads the program wrote, decoded.
func (x *Term) Clipboard() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.clips...)
}

// GraphicsCommand is one kitty graphics command a Term with
// TermOptions.Graphics was sent, a transmit in chunks counted once: its
// first chunk gives the keys, and the payload is that of every chunk.
type GraphicsCommand struct {
	Action    byte   // a: graphics.ActionTransmit, ActionPlace, ActionDelete, ActionQuery, ...
	ID        uint32 // i: the image id; 0 when absent
	Placement uint32 // p
	Virtual   bool   // U=1
	Cols      uint32 // c
	Rows      uint32 // r
	Delete    byte   // d, of a delete
	Quiet     int    // q
	Chunks    int    // the escapes of a transmit; 1 for any other command
	Size      int    // bytes of decoded payload, of every chunk together
	Sum       [sha256.Size]byte
	Err       string // what graphics.Parse said of a command it refused; "" for none
}

// graphicsLog is the record of the kitty graphics commands of a Term. Its
// methods run under the Term's mu: command inside Write, the readers
// through Term.Graphics.
type graphicsLog struct {
	cmds []GraphicsCommand
	// open is the transmit whose chunks are still coming (its last had
	// m=1), with the hash of their payloads so far; nil when none is.
	open *GraphicsCommand
	sum  hash.Hash
}

// graphicsLogMax bounds the commands a Term records: no test sends more
// than a few hundred, and a runaway sender cannot grow the record past it.
// The chunks of a transmit count as one command, and their payload is
// hashed as it comes, never kept, so the record stays small whatever the
// size of the images.
const graphicsLogMax = 4096

// command records one command the engine handed over and returns the
// Term's answer: OK to a query that is not quiet, nothing to anything
// else, as kitty answers a client whose other commands are quiet (q=2).
func (g *graphicsLog) command(cmd []byte) []byte {
	c, err := graphics.Parse(cmd)
	if g.open != nil {
		// A chunk after the first names nothing but m and q: it belongs to
		// the transmit under way, as kitty takes it.
		g.open.Chunks++
		g.open.Size += len(c.Payload)
		g.sum.Write(c.Payload)
		if err != nil && g.open.Err == "" {
			g.open.Err = err.Error()
		}
		if !c.More || err != nil {
			g.open.Sum = [sha256.Size]byte(g.sum.Sum(nil))
			g.add(*g.open)
			g.open = nil
		}
		return nil
	}
	r := GraphicsCommand{
		Action: c.Action, ID: c.ID, Placement: c.Placement, Virtual: c.Virtual,
		Cols: c.Cols, Rows: c.Rows, Delete: c.Delete, Quiet: c.Quiet,
		Chunks: 1, Size: len(c.Payload), Sum: sha256.Sum256(c.Payload),
	}
	if err != nil {
		r.Err = err.Error()
		g.add(r)
		return nil
	}
	if c.More && (c.Action == graphics.ActionTransmit || c.Action == graphics.ActionTransmitPlace) {
		g.open, g.sum = &r, sha256.New()
		g.sum.Write(c.Payload)
		return nil
	}
	g.add(r)
	if c.Action == graphics.ActionQuery && c.Quiet == 0 {
		return []byte(fmt.Sprintf("\x1b_Gi=%d;OK\x1b\\", c.ID))
	}
	return nil
}

func (g *graphicsLog) add(r GraphicsCommand) {
	if len(g.cmds) < graphicsLogMax {
		g.cmds = append(g.cmds, r)
	}
}

// Graphics returns the kitty graphics commands the program sent the Term
// so far, in order: every one for a Term with TermOptions.Graphics, none
// for any other. A transmit whose last chunk has not come yet is not
// among them.
func (x *Term) Graphics() []GraphicsCommand {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]GraphicsCommand(nil), x.gfx.cmds...)
}

// Placeholders returns the kitty placeholder cells on the screen, row by
// row, decoded as kitty does (graphics.DecodeCell): the image id from the
// cell's foreground and its diacritics, row and column inferred from the
// cell to the left where diacritics are left out. A placeholder cell that
// does not decode, one without a foreground among them, is left out.
func (x *Term) Placeholders() []graphics.Cell {
	var out []graphics.Cell
	for _, row := range x.Golden().Lines {
		out = append(out, rowPlaceholders(row)...)
	}
	return out
}

// rowPlaceholders decodes the placeholder cells of one row of the wire
// grammar (4.2.5): every SGR starts with a reset, so the foreground in
// effect is the one of the last SGR.
func rowPlaceholders(row string) []graphics.Cell {
	var (
		out    []graphics.Cell
		fg     uint32
		left   graphics.Cell
		leftOK bool
		st     byte
	)
	for len(row) > 0 {
		seq, width, n, next := ansi.DecodeSequence(row, st, nil)
		st = next
		if n == 0 {
			break
		}
		row = row[n:]
		if strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m") {
			fg = sgrForeground(seq[2 : len(seq)-1])
			continue
		}
		if width == 0 {
			continue
		}
		c, ok := graphics.DecodeCell(seq, fg, left, leftOK)
		if ok {
			out = append(out, c)
		}
		left, leftOK = c, ok
	}
	return out
}

// sgrForeground is the foreground an SGR's parameters set, as the id a
// placeholder reads from it: 0xRRGGBB for 38;2, the index for 38;5 and
// for the short forms of the sixteen colours, 0 for the default.
func sgrForeground(params string) uint32 {
	ps := strings.Split(params, ";")
	num := func(i int) uint32 {
		if i >= len(ps) {
			return 0
		}
		v, err := strconv.Atoi(ps[i])
		if err != nil || v < 0 || v > 255 {
			return 0
		}
		return uint32(v)
	}
	var fg uint32
	for i := 0; i < len(ps); i++ {
		switch p := ps[i]; {
		case p == "0" || p == "39" || p == "":
			fg = 0
		case p == "38" && i+1 < len(ps) && ps[i+1] == "2":
			fg = num(i+2)<<16 | num(i+3)<<8 | num(i+4)
			i += 4
		case p == "38" && i+1 < len(ps) && ps[i+1] == "5":
			fg = num(i + 2)
			i += 2
		case p == "48" || p == "58":
			// The other colours of the extended form: their arguments
			// are skipped, not read as attributes.
			if i+1 < len(ps) && ps[i+1] == "2" {
				i += 4
			} else {
				i += 2
			}
		case len(p) == 2 && p[0] == '3' && p[1] >= '0' && p[1] <= '7':
			fg = uint32(p[1] - '0')
		case len(p) == 2 && p[0] == '9' && p[1] >= '0' && p[1] <= '7':
			fg = uint32(p[1]-'0') + 8
		}
	}
	return fg
}

// Output returns everything the program wrote so far, escape sequences
// removed.
func (x *Term) Output() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return ansi.Strip(x.raw.String())
}

// Raw returns everything the program wrote so far, as it wrote it.
func (x *Term) Raw() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.raw.String()
}

// Exited reports whether the program has ended.
func (x *Term) Exited() bool { return x.p.exited() }

// Exit waits up to 30 s for the program to end and returns its exit code
// (-1 when a signal ended it) and everything it wrote, escape sequences
// removed.
func (x *Term) Exit() (code int, output string) {
	x.t.Helper()
	if !x.p.wait(30 * time.Second) {
		x.t.Fatalf("e2e: the program did not end within 30 s; screen:\n%s", x.Golden().Plain())
	}
	select {
	case <-x.readDone:
	case <-time.After(2 * time.Second):
	}
	code, _ = testkit.ExitStatus(x.p.state)
	return code, x.Output()
}

// close runs when the test ends: the program's group is killed if it still
// runs, then the PTY and the screen are closed.
func (x *Term) close() {
	if !x.p.exited() {
		x.p.killGroup(syscall.SIGHUP)
		if !x.p.wait(2 * time.Second) {
			x.p.killGroup(syscall.SIGKILL)
			x.p.wait(5 * time.Second)
		}
	}
	x.master.Close()
	select {
	case <-x.readDone:
	case <-time.After(5 * time.Second):
	}
	x.mu.Lock()
	x.vt.Close()
	x.mu.Unlock()
}
