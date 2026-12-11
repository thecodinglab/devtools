package e2e

// Pane images end to end (P6b, docs/ai-plan.md section 10): a program in a
// pane transmits a kitty image with a virtual placement and draws its
// Unicode placeholders; the pane's server keeps the image and sends it to
// the windows that claimed graphics; a window passes it on to its terminal
// under an id of its own and rewrites the placeholder cells to that id.
// The outer terminal is a Term with TermOptions.Graphics, which records
// every kitty command it gets; the program is the fake e2e-image. The
// scenarios of a live upgrade and of another machine are in upgrade_test.go
// and remote_test.go, on the harness of those files.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"

	"devtools/internal/graphics"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/ui"
)

// fakeImageName is the program that shows an image in a pane.
const fakeImageName = "e2e-image"

func init() { fakes[fakeImageName] = runFakeImage }

// graphicsIdentity is what the terminal of a graphics window answers
// XTVERSION with: a Ghostty that draws Unicode placeholders
// (graphics.DrawsPlaceholders), so the client's probe goes on to ask the
// kitty query.
const graphicsIdentity = "ghostty 1.4.0"

// graphicsWindow is a terminal of m of cols x rows that draws kitty
// images: it names Ghostty, answers the kitty query and reports 24-bit
// colour, so a window in it claims graphics (efcc9c7: placeholders carry
// 24 bits of the id in their foreground).
func graphicsWindow(m *Machine, cols, rows int) TermOptions {
	o := plain(m, cols, rows)
	o.Identity = graphicsIdentity
	o.Graphics = true
	o.Env = append(o.Env, "TERM=xterm-256color", "COLORTERM=truecolor")
	return o
}

// The marks e2e-image prints: once its image and its cells are out, and
// once it deleted the image.
func imageReady(id uint32) string   { return fmt.Sprintf("image-ready-%d", id) }
func imageDeleted(id uint32) string { return fmt.Sprintf("image-deleted-%d", id) }

// The brackets e2e-image draws around each row of its placeholder cells,
// so a test finds the cells' columns whatever they show.
const (
	cellsOpen  = "img["
	cellsClose = "]"
)

// paneImage is the image e2e-image transmits as id with size bytes: a PNG
// signature and a pattern of the id and the size, so two images that
// differ in either differ in their data. It is never decoded: the server
// keeps a PNG as it came and the fake terminal records only its hash.
func paneImage(id uint32, size int) []byte {
	b := make([]byte, 0, size)
	b = append(b, "\x89PNG\r\n\x1a\n"...)
	for i := len(b); i < size; i++ {
		b = append(b, byte((i*int(id%97+3)+size)%251))
	}
	return b[:size]
}

// imageSum is the hash a Term records for the transmit of paneImage.
func imageSum(id uint32, size int) [sha256.Size]byte { return sha256.Sum256(paneImage(id, size)) }

// runFakeImage is e2e-image <id> <bytes> <cols> <rows>: it puts its
// terminal in raw mode and transmits paneImage(id, bytes) as kitty's
// clients do, a=T with a virtual placement (U=1) of cols x rows cells, in
// chunks of 4096 bytes of base64 (m=1, the last m=0), all quiet. Then it
// draws the image's placeholder cells, one row of the image per line
// between cellsOpen and cellsClose, the id in the foreground (the 256
// colours for an id below 256, else 24-bit), and prints imageReady. Then,
// for every byte of input: "d" deletes the image (a=d, d=I) and prints
// imageDeleted, "x" ends it.
func runFakeImage(args []string) int {
	nums := []int{7, 6000, 4, 2}
	for i := range min(len(args), len(nums)) {
		v, err := strconv.Atoi(args[i])
		if err != nil || v <= 0 || v > 64<<20 {
			fmt.Fprintf(os.Stderr, "%s: bad argument %q\n", fakeImageName, args[i])
			return 2
		}
		nums[i] = v
	}
	id, size, cols, rows := uint32(nums[0]), nums[1], nums[2], nums[3]
	if fd := os.Stdin.Fd(); term.IsTerminal(fd) {
		if st, err := term.MakeRaw(fd); err == nil {
			defer term.Restore(fd, st)
		}
	}
	var out bytes.Buffer
	enc := base64.StdEncoding.EncodeToString(paneImage(id, size))
	for first := true; len(enc) > 0; first = false {
		n := min(len(enc), graphics.ChunkMax)
		keys := "m=1,q=2"
		if n == len(enc) {
			keys = "m=0,q=2"
		}
		if first {
			keys = fmt.Sprintf("a=T,U=1,f=100,i=%d,c=%d,r=%d,", id, cols, rows) + keys
		}
		out.WriteString("\x1b_G" + keys + ";" + enc[:n] + "\x1b\\")
		enc = enc[n:]
	}
	fg := fmt.Sprintf("\x1b[38;5;%dm", id)
	if id > 255 {
		fg = fmt.Sprintf("\x1b[38;2;%d;%d;%dm", id>>16&0xff, id>>8&0xff, id&0xff)
	}
	for r := range rows {
		out.WriteString(cellsOpen + fg)
		for c := range cols {
			cell, _ := graphics.EncodeCell(id, r, c)
			out.WriteString(cell)
		}
		out.WriteString("\x1b[0m" + cellsClose + "\r\n")
	}
	out.WriteString(imageReady(id) + "\r\n")
	if _, err := os.Stdout.Write(out.Bytes()); err != nil {
		return 1
	}
	buf := make([]byte, 1)
	for {
		if _, err := os.Stdin.Read(buf); err != nil {
			return 0
		}
		switch buf[0] {
		case 'd':
			fmt.Fprintf(os.Stdout, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\%s\r\n", id, imageDeleted(id))
		case 'x':
			return 0
		}
	}
}

// showImage runs e2e-image in the focused pane of x and waits until it
// says it is ready.
func showImage(t *testing.T, x *Term, id uint32, size, cols, rows int) {
	t.Helper()
	x.Type(fmt.Sprintf("%s %d %d %d %d\r", fakeImageName, id, size, cols, rows))
	waitText(t, x, 15*time.Second, imageReady(id))
}

// transmitsOf returns the transmits (a=t) among cmds whose data has sum.
func transmitsOf(cmds []GraphicsCommand, sum [sha256.Size]byte) []GraphicsCommand {
	var out []GraphicsCommand
	for _, c := range cmds {
		if c.Action == graphics.ActionTransmit && c.Sum == sum {
			out = append(out, c)
		}
	}
	return out
}

// waitTransmits waits until x recorded at least n transmits of the data
// of sum and returns them.
func waitTransmits(t *testing.T, x *Term, d time.Duration, sum [sha256.Size]byte, n int) []GraphicsCommand {
	t.Helper()
	var got []GraphicsCommand
	eventually(t, d, fmt.Sprintf("%d transmits of the image in the window's terminal", n), func() bool {
		got = transmitsOf(x.Graphics(), sum)
		return len(got) >= n
	})
	return got
}

// placedVirtually reports whether cmds hold a virtual placement (a=p,
// U=1) of the image outer over cols x rows cells.
func placedVirtually(cmds []GraphicsCommand, outer uint32, cols, rows int) bool {
	for _, c := range cmds {
		if c.Action == graphics.ActionPlace && c.ID == outer && c.Virtual && c.Cols == uint32(cols) && c.Rows == uint32(rows) {
			return true
		}
	}
	return false
}

// waitPlaced waits until x recorded a virtual placement (a=p, U=1) of the
// image outer over cols x rows cells among its commands from the from-th
// on, so a test that marks len(x.Graphics()) before an interruption finds
// only a placement sent after it. The window queues an image's placement
// behind its transmit, so it can reach the terminal in a later write than
// the transmit's last chunk, and after the frame that draws its cells: a
// test checks it by waiting, never once.
func waitPlaced(t *testing.T, x *Term, d time.Duration, from int, outer uint32, cols, rows int) {
	t.Helper()
	eventually(t, d, fmt.Sprintf("a virtual placement of %d x %d cells under id %d", cols, rows, outer), func() bool {
		cmds := x.Graphics()
		return placedVirtually(cmds[min(from, len(cmds)):], outer, cols, rows)
	})
}

// cellsOf counts the placeholder cells on the screen of x that show the
// image id, and reports whether they are exactly the cells of a placement
// of cols x rows, each once.
func cellsOf(x *Term, id uint32, cols, rows int) (n int, whole bool) {
	seen := map[[2]int]int{}
	for _, c := range x.Placeholders() {
		if c.ID == id {
			n++
			seen[[2]int{c.Row, c.Col}]++
		}
	}
	whole = n == cols*rows
	for r := range rows {
		for c := range cols {
			whole = whole && seen[[2]int{r, c}] == 1
		}
	}
	return n, whole
}

// waitCells waits until the screen of x shows the cells of a placement of
// cols x rows of the image id.
func waitCells(t *testing.T, x *Term, d time.Duration, id uint32, cols, rows int) {
	t.Helper()
	waitUntil(t, x, d, fmt.Sprintf("the placeholder cells of image %d", id), func([]string) bool {
		_, whole := cellsOf(x, id, cols, rows)
		return whole
	})
}

// imageWindow is a machine with the project alpha and e2e-image, and a
// graphics window of 100 x 30 that shows alpha.
func imageWindow(t *testing.T) (*Machine, *Term) {
	t.Helper()
	m := newMachine(t, "desktop")
	project(t, m, "alpha")
	m.link(fakeImageName, self())
	m.Start()
	return m, openSession(t, m, graphicsWindow(m, 100, 30), "alpha")
}

func TestAProgramsImageInAPaneIsTransmittedToAGraphicsWindowUnderARemappedId(t *testing.T) {
	t.Parallel()
	_, x := imageWindow(t)
	// The probe asked the kitty query and the Term answered it: that is
	// what made the window claim graphics.
	if cmds := x.Graphics(); len(cmds) == 0 || cmds[0].Action != graphics.ActionQuery {
		t.Fatalf("the window's first kitty command is not the probe's query: %+v", cmds)
	}
	showImage(t, x, 7, 6000, 4, 2)
	sent := waitTransmits(t, x, 10*time.Second, imageSum(7, 6000), 1)
	tr := sent[0]
	// The window transmits under an id of its own, never the program's,
	// in chunks of kitty's size, every one quiet.
	if tr.ID == 7 || tr.ID < 0x100 || tr.ID > 0xffffff {
		t.Errorf("the image went out as id %d; want a window id from 256 up, within 24 bits", tr.ID)
	}
	if want := (base64.StdEncoding.EncodedLen(6000) + graphics.ChunkMax - 1) / graphics.ChunkMax; tr.Chunks != want || tr.Size != 6000 || tr.Quiet != 2 {
		t.Errorf("the transmit: %d chunks, %d bytes, q=%d; want %d chunks, 6000 bytes, q=2", tr.Chunks, tr.Size, tr.Quiet, want)
	}
	waitPlaced(t, x, 10*time.Second, 0, tr.ID, 4, 2)
	// The cells on the window's screen name the id of the transmit, not
	// the program's.
	waitCells(t, x, 10*time.Second, tr.ID, 4, 2)
	if n, _ := cellsOf(x, 7, 4, 2); n != 0 {
		t.Errorf("%d cells on the screen still name the program's id 7", n)
	}
	for _, c := range x.Graphics() {
		if c.Err != "" || c.Action == graphics.ActionTransmitPlace {
			t.Errorf("the window sent %+v: every command parses, and none is the program's a=T", c)
		}
	}
}

func TestTwoPanesWithTheSameImageIdShowTwoImages(t *testing.T) {
	t.Parallel()
	_, x := imageWindow(t)
	showImage(t, x, 7, 6000, 4, 2)
	x.Key("prefix+%")
	waitText(t, x, 10*time.Second, glyph(ui.GlyphDividerV))
	// The second pane's program uses the same id with other data.
	showImage(t, x, 7, 7000, 3, 2)
	first := waitTransmits(t, x, 10*time.Second, imageSum(7, 6000), 1)[0]
	second := waitTransmits(t, x, 10*time.Second, imageSum(7, 7000), 1)[0]
	if first.ID == second.ID {
		t.Fatalf("both panes' image 7 went out as id %d", first.ID)
	}
	waitCells(t, x, 10*time.Second, first.ID, 4, 2)
	waitCells(t, x, 10*time.Second, second.ID, 3, 2)
	waitPlaced(t, x, 10*time.Second, 0, first.ID, 4, 2)
	waitPlaced(t, x, 10*time.Second, 0, second.ID, 3, 2)
}

func TestAnImageDeletedByItsProgramIsFreedInTheWindow(t *testing.T) {
	t.Parallel()
	_, x := imageWindow(t)
	showImage(t, x, 7, 6000, 4, 2)
	outer := waitTransmits(t, x, 10*time.Second, imageSum(7, 6000), 1)[0].ID
	x.Type("d")
	waitText(t, x, 10*time.Second, imageDeleted(7))
	eventually(t, 10*time.Second, "the window frees its image", func() bool {
		for _, c := range x.Graphics() {
			if c.Action == graphics.ActionDelete && c.Delete == 'I' && c.ID == outer {
				return true
			}
		}
		return false
	})
}

func TestAttachingAgainSendsThePanesImagesAgain(t *testing.T) {
	t.Parallel()
	m, x := imageWindow(t)
	showImage(t, x, 7, 6000, 4, 2)
	waitTransmits(t, x, 10*time.Second, imageSum(7, 6000), 1)
	x.Key("prefix+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("the detach: exit %d\n%s", code, out)
	}
	// A new window, in a new terminal: the program sends nothing more, the
	// server sends what it keeps.
	y := Attach(t, m, graphicsWindow(m, 100, 30))
	waitShows(t, y, 15*time.Second, "", "alpha")
	tr := waitTransmits(t, y, 10*time.Second, imageSum(7, 6000), 1)[0]
	waitCells(t, y, 10*time.Second, tr.ID, 4, 2)
	// The new terminal holds the image's data and, without a placement of
	// its own, would draw nothing in those cells.
	waitPlaced(t, y, 10*time.Second, 0, tr.ID, 4, 2)
}

func TestAPlainWindowGetsNoGraphicsBytesAndBlankCells(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "desktop")
	project(t, m, "alpha")
	m.link(fakeImageName, self())
	m.Start()
	// A plain window: its terminal names Ghostty and answers the kitty
	// query, but reports 256 colours, too few to carry an image's id, so
	// the window does not claim graphics.
	x := openSession(t, m, plain(m, 100, 30), "alpha")
	showImage(t, x, 7, 6000, 4, 2)
	// A graphics window on the same session gets the image: the server has
	// it to send.
	y := Attach(t, m, graphicsWindow(m, 100, 30), "switch", "alpha")
	waitShows(t, y, 15*time.Second, "", "alpha")
	waitTransmits(t, y, 10*time.Second, imageSum(7, 6000), 1)
	// The plain window's terminal got no kitty command but the probe's
	// query, and its cells are blanks.
	raw := rawOutput(x)
	for rest := raw; ; {
		i := strings.Index(rest, "\x1b_G")
		if i < 0 {
			break
		}
		rest = rest[i+3:]
		end := strings.Index(rest, "\x1b\\")
		if end < 0 {
			t.Fatalf("an unterminated kitty command in the plain window: %q", rest[:min(len(rest), 64)])
		}
		c, err := graphics.Parse([]byte("G" + rest[:end]))
		if err != nil || c.Action != graphics.ActionQuery {
			t.Errorf("the plain window was sent a kitty command other than the probe's query: %q", rest[:min(end, 64)])
		}
		rest = rest[end:]
	}
	rows := x.Screen()
	if n := countOnScreen(rows, kittyPlaceholder); n != 0 {
		t.Errorf("%d placeholder cells on the plain window's screen:\n%s", n, strings.Join(rows, "\n"))
	}
	if blank := countOnScreen(rows, cellsOpen+"    "+cellsClose); blank != 2 {
		t.Errorf("want two rows of four blank cells, got %d:\n%s", blank, strings.Join(rows, "\n"))
	}
}

func TestAnOlderClientWithoutTheCapabilityGetsNoImageMessages(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "desktop")
	dir := project(t, m, "alpha")
	m.link(fakeImageName, self())
	m.Start()
	// A window of a build before graphics: an interactive hello without
	// the capability.
	old := prototest.Dial(t, m.Socket(), prototest.Interactive())
	v := old.View(proto.ViewSet{Dir: dir, Name: label("alpha"), Cols: 80, Rows: 24})
	p := v.Panes[0]
	old.Type(p, fakeImageName+" 7 6000 4 2\r")
	old.WaitFor(p, imageReady(7))
	// Its rows carry the placeholder cells as the program wrote them: the
	// server blanks nothing, a window of this build does (panes.Screen),
	// and a window of a build before graphics draws them as text, which
	// its terminal shows as any character it has no glyph for. The README
	// promises blanks to the windows of this build only.
	old.WaitFor(p, kittyPlaceholder)
	// One that claims it gets the image from the same server.
	h := prototest.Interactive()
	h.Caps = append(h.Caps, proto.CapGraphics)
	viewer := prototest.Dial(t, m.Socket(), h)
	viewer.View(proto.ViewSet{Session: v.Session, Cols: 80, Rows: 24})
	viewer.WaitMessage(proto.TypeImagePlace, 0)
	for _, msg := range old.Received() {
		switch msg.T {
		case proto.TypeImagePut, proto.TypeImagePlace, proto.TypeImageDel:
			t.Errorf("the client without the capability got %s", msg.T)
		}
	}
}
