package tui

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	colorpalette "image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi/kitty"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/testkit/golden"
	"devtools/internal/ui"
)

// sunset is the committed image of the goldens: 48 by 36 pixels, a sky,
// a sun, the sea and land, with a transparent corner.
func sunset(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", "images", "sunset.png"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// newModelWith is newModelIn with the options o: a view built as Run
// builds it, paced by the test.
func newModelWith(t *testing.T, o Options, w, h int, clk *clock, look ui.ThemeOptions) *Model {
	t.Helper()
	if clk == nil {
		clk = newClock()
	}
	theme, err := ui.NewTheme(look)
	if err != nil {
		t.Fatal(err)
	}
	o.Now = clk.now
	m := New(o, look, theme)
	m.pace = nil
	m.ticking = true
	m.completeDelay = 0
	t.Cleanup(m.Close)
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return m
}

// truecolorLook is the look of a terminal of 24-bit colour.
var truecolorLook = ui.ThemeOptions{Tokens: goldenTokens, Dark: true, Known: true, Colors: 1 << 24, UTF8: true}

// settleImages reads every image the model waits for, on the test's
// goroutine, and hands it what was found, running what that starts (a
// tick of kitty included), until it waits for none.
func settleImages(t *testing.T, m *Model) {
	t.Helper()
	for range 100 {
		if len(m.imgs.loading) == 0 {
			m.View()
			return
		}
		for p := range m.imgs.loading {
			_, cmd := m.Update(loadImage(p))
			runCmds(t, m, cmd, true)
		}
	}
	t.Fatalf("the images never settled: %v", m.imgs.loading)
}

// cmdRun is what runCmds saw: the Raw writes, and the ticks of kitty.
type cmdRun struct {
	raws  []string
	ticks []kittyTickMsg
}

// transmits are the Raw writes that transmit an image.
func (r cmdRun) transmits() []string {
	var out []string
	for _, s := range r.raws {
		if strings.Contains(s, "a=T") {
			out = append(out, s)
		}
	}
	return out
}

// runCmds runs cmd and the commands of what it returns: an image read and
// a transmit made are handed to the model, a Raw write recorded and handed
// back to the model as bubbletea does once it queued the bytes, a tick of
// kitty recorded and, when feedTicks, handed to the model too. Every other
// message is dropped. More than 1000 reads fail the test.
func runCmds(t *testing.T, m *Model, cmd tea.Cmd, feedTicks bool) cmdRun {
	t.Helper()
	var r cmdRun
	loads := 0
	var run func(cmd tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil || t.Failed() {
			return
		}
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			for _, c := range msg {
				run(c)
			}
		case tea.RawMsg:
			r.raws = append(r.raws, fmt.Sprint(msg.Msg))
			_, next := m.Update(msg)
			run(next)
		case kittyEncodedMsg:
			_, next := m.Update(msg)
			run(next)
		case imageLoadedMsg:
			// Reads that start reads without end are images read again
			// on every frame.
			if loads++; loads > 1000 {
				t.Errorf("more than 1000 reads of images")
				return
			}
			_, next := m.Update(msg)
			run(next)
		case kittyTickMsg:
			r.ticks = append(r.ticks, msg)
			if feedTicks {
				_, next := m.Update(msg)
				run(next)
			}
		}
	}
	run(cmd)
	return r
}

// userImages pushes a message of the user with images.
func userImages(c *aitest.Conversation, id, text string, paths ...string) {
	item(c, harness.Item{ID: id, Type: harness.ItemUser, State: harness.ItemDone, Text: text, Images: len(paths), ImagePaths: paths})
}

func TestAnImageIsDrawnInHalfBlocksScaledToItsCells(t *testing.T) {
	path := sunset(t)
	tieredScreens(t, "image", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userImages(c, "u1", "What is in this picture?", path)
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "A sunset over the sea."})
		feed(m)
		settleImages(t, m)
		// The image is a third of the screen's height at most, and in
		// half blocks.
		_, maxRows := m.w, m.h/imageRowsShare
		cols, rows := fitCells(48, 36, m.mainWidth()-2, maxRows)
		if n := countCells(m, upperHalf); n == 0 || n > cols*rows {
			t.Fatalf("%d half blocks for an image of %dx%d cells", n, cols, rows)
		}
	})
}

// countCells counts the cells of the model's frame whose text is s.
func countCells(m *Model, s string) int {
	m.View()
	w, h := m.canvas.Size()
	n := 0
	for y := range h {
		for x := range w {
			if m.canvas.At(x, y).S == s {
				n++
			}
		}
	}
	return n
}

// writeFile writes data to name in dir and returns its path.
func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// pngHeader is a PNG of only a header that says w by h pixels, its CRC
// right: DecodeConfig takes it, Decode does not.
func pngHeader(w, h uint32) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6 // 8 bits, RGBA
	binary.Write(&b, binary.BigEndian, uint32(len(ihdr)))
	chunk := append([]byte("IHDR"), ihdr...)
	b.Write(chunk)
	binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	return b.Bytes()
}

func TestAnImageTooLargeOrUnreadableIsAChipNotAnError(t *testing.T) {
	dir := t.TempDir()
	good, err := os.ReadFile(sunset(t))
	if err != nil {
		t.Fatal(err)
	}
	corrupt := writeFile(t, dir, "corrupt.png", append(append([]byte(nil), good[:40]...), bytes.Repeat([]byte{0x5a}, 200)...))
	huge := writeFile(t, dir, "huge.png", pngHeader(100000, 100000))
	webp := writeFile(t, dir, "photo.webp", []byte("RIFF\x10\x00\x00\x00WEBPVP8 \x04\x00\x00\x00abcd"))
	text := writeFile(t, dir, "notes.png", []byte("not an image at all"))
	link := filepath.Join(dir, "link.png")
	if err := os.Symlink(sunset(t), link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big.png")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(good)
	if err := f.Truncate(harness.MaxImageBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	sub := filepath.Join(dir, "folder.png")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := []string{corrupt, huge, webp, text, link, fifo, big, sub, filepath.Join(dir, "gone.png"), "relative.png"}

	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelIn(t, c, 160, 48, nil, truecolorLook)
	userImages(c, "u1", "Look at these.", paths[:harness.MaxImages]...)
	userImages(c, "u2", "And these.", paths[harness.MaxImages:]...)
	feed(m)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for p := range m.imgs.loading {
			msg := loadImage(p)
			if msg.meta.err == nil {
				t.Errorf("%s was read as an image", p)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("reading the images hung (the fifo?)")
	}
	settleImages(t, m)
	screen := screenText(m)
	for _, p := range paths {
		if label := imageLabel(m.theme, p); !strings.Contains(screen, label) {
			t.Errorf("no chip %s on screen:\n%s", label, screen)
		}
	}
	if n := countCells(m, upperHalf) + countCells(m, lowerHalf); n != 0 {
		t.Errorf("%d half blocks drawn", n)
	}
	if len(m.toasts) != 0 {
		t.Errorf("toasts: %+v", m.toasts)
	}
	for _, p := range paths {
		if meta := m.imgs.meta[p]; meta == nil || meta.err == nil {
			t.Errorf("%s: meta %+v", p, meta)
		}
	}
	if m.imgs.meta[huge].err != errImageTooLarge || m.imgs.meta[big].err != errImageTooLarge || m.imgs.meta[webp].err != errImageWebP {
		t.Errorf("the reasons: huge %v, big %v, webp %v", m.imgs.meta[huge].err, m.imgs.meta[big].err, m.imgs.meta[webp].err)
	}
}

func TestATerminalWithoutColourOrUTF8DrawsTheChip(t *testing.T) {
	path := sunset(t)
	for _, c := range []struct {
		name string
		look ui.ThemeOptions
		msg  tea.Msg
	}{
		{"ascii", ui.ThemeOptions{UTF8: false}, nil},
		{"no colour", ui.ThemeOptions{UTF8: true}, tea.ColorProfileMsg{Profile: colorprofile.Ascii}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cv := aitest.NewConversation(fakeState(harness.Claude))
			m := newModelIn(t, cv, 80, 24, nil, c.look)
			if c.msg != nil {
				m.Update(c.msg)
			}
			userImages(cv, "u1", "Here.", path)
			feed(m)
			settleImages(t, m)
			if s := screenText(m); !strings.Contains(s, imageLabel(m.theme, path)) || countCells(m, upperHalf) != 0 {
				t.Fatalf("not the chip:\n%s", s)
			}
		})
	}
}

// noisePNG writes a PNG of w by h pixels of noise to dir: one that
// compresses badly, so its base64 is long.
func noisePNG(t *testing.T, dir, name string, w, h int) string {
	t.Helper()
	r := rand.New(rand.NewPCG(1, 2))
	img := pixels(w, h, func(x, y int) color.NRGBA {
		return color.NRGBA{uint8(r.IntN(256)), uint8(r.IntN(256)), uint8(r.IntN(256)), 255}
	})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return writeFile(t, dir, name, b.Bytes())
}

func TestDecodedImagesAreCachedAndFreedWithTheirItems(t *testing.T) {
	dir := t.TempDir()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newKittyModel(t, c, 120, 40, false)
	a := noisePNG(t, dir, "a.png", 40, 30)
	userImages(c, "u1", "One.", a)
	userImages(c, "u2", "The same again.", a)
	feed(m)
	if len(m.imgs.loading) != 1 {
		t.Fatalf("two items of one image read it %d times", len(m.imgs.loading))
	}
	settleImages(t, m)
	if m.imgs.refs[a] != 2 || m.imgs.pix[a] == nil {
		t.Fatalf("refs %d, pixels %v", m.imgs.refs[a], m.imgs.pix[a] != nil)
	}
	// A frame and a resize read nothing again; the new size is a new
	// target of the same pixels.
	before := m.imgs.pix[a]
	_, cmd := m.Update(sizeMsg(100, 30))
	runCmds(t, m, cmd, true)
	m.View()
	if len(m.imgs.loading) != 0 || m.imgs.pix[a] != before {
		t.Fatal("a resize read the image again")
	}
	if n := len(m.imgs.pix[a].targets); n != 2 {
		t.Fatalf("%d targets after a resize, want 2", n)
	}
	var ids []uint32
	for _, tg := range m.imgs.pix[a].targets {
		if !tg.sent {
			t.Fatalf("a target was never sent: %+v", tg)
		}
		ids = append(ids, tg.id)
	}

	// One item goes: the image stays. Both go: it is freed, every size
	// kitty has.
	st := c.Snapshot()
	st.Items = st.Items[1:]
	m.tr.sync(&st)
	if m.imgs.refs[a] != 1 || m.imgs.pix[a] == nil {
		t.Fatalf("one item gone: refs %d", m.imgs.refs[a])
	}
	st.Items = nil
	m.tr.sync(&st)
	if _, ok := m.imgs.refs[a]; ok || m.imgs.pix[a] != nil || m.imgs.meta[a] != nil {
		t.Fatal("the image outlived its items")
	}
	_, cmd = m.Update(tickMsg{})
	r := runCmds(t, m, cmd, false)
	freed := strings.Join(r.raws, "")
	for _, id := range ids {
		if want := kittyFree(id); !strings.Contains(freed, want) {
			t.Errorf("image %d was not freed: %q", id, freed)
		}
	}
}

func TestThePixelsOfTheImagesDrawnLeastRecentlyGoFirst(t *testing.T) {
	dir := t.TempDir()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelIn(t, c, 120, 40, nil, truecolorLook)
	var paths []string
	for i := range imagePixelsKept + 2 {
		p := noisePNG(t, dir, "n"+itoa(i)+".png", 4, 4)
		paths = append(paths, p)
		userImages(c, "u"+itoa(i), "", p)
	}
	feed(m)
	settleImages(t, m)
	if n := len(m.imgs.pix); n > imagePixelsKept {
		t.Fatalf("%d images keep their pixels, at most %d may", n, imagePixelsKept)
	}
	for _, p := range paths {
		if m.imgs.meta[p] == nil || m.imgs.meta[p].err != nil {
			t.Fatalf("%s lost what is known of it", p)
		}
	}
}

func TestACodexImageViewDrawsItsImageUnderItsCardOnceItIsDone(t *testing.T) {
	path := sunset(t)
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModelIn(t, c, 120, 40, nil, truecolorLook)
	view := harness.Item{ID: "v1", Type: harness.ItemTool, Tool: toolImageView, State: harness.ItemRunning, Input: path}
	item(c, view)
	feed(m)
	settleImages(t, m)
	if countCells(m, upperHalf) != 0 {
		t.Fatal("a running imageView drew its image")
	}
	view.State = harness.ItemDone
	item(c, view)
	feed(m)
	settleImages(t, m)
	screen := screenText(m)
	if countCells(m, upperHalf) == 0 || !strings.Contains(screen, toolImageView) {
		t.Fatalf("the card with no image under it:\n%s", screen)
	}
	// Under the header, indented past its marks.
	lines := strings.Split(screen, "\n")
	for i, l := range lines {
		if strings.Contains(l, toolImageView) {
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "    ") || !strings.ContainsAny(lines[i+1], upperHalf+lowerHalf) {
				t.Fatalf("the line under the header is %q", lines[min(i+1, len(lines)-1)])
			}
		}
	}
}

func TestMoreSmallImagesOnScreenThanAreKeptAreNotReadOnEveryFrame(t *testing.T) {
	dir := t.TempDir()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelIn(t, c, 160, 48, nil, truecolorLook)
	n := imagePixelsKept + 4
	for i := range n {
		userImages(c, "u"+itoa(i), "", noisePNG(t, dir, "s"+itoa(i)+".png", 8, 2))
	}
	feed(m)
	settleImages(t, m)
	drawn := countCells(m, upperHalf)
	if drawn < (imagePixelsKept+1)*8 {
		t.Fatalf("only %d half blocks on screen: fewer images than the test needs", drawn)
	}
	for range 3 {
		m.dirty = true
		_, cmd := m.Update(tickMsg{})
		runCmds(t, m, cmd, true)
		if len(m.imgs.loading) != 0 {
			t.Fatalf("a frame read %d images again", len(m.imgs.loading))
		}
	}
}

func TestPixelsKeptPastTheBoundForTheScreenGoOnceTheScreenNoLongerDrawsThem(t *testing.T) {
	dir := t.TempDir()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newKittyModel(t, c, 160, 48, false)
	n := imagePixelsKept + 4
	for i := range n {
		userImages(c, "u"+itoa(i), "", noisePNG(t, dir, "s"+itoa(i)+".png", 8, 2))
	}
	feed(m)
	settleImages(t, m)
	if len(m.imgs.pix) <= imagePixelsKept {
		t.Fatalf("%d images kept: the screen drew too few for the test", len(m.imgs.pix))
	}
	var sent []uint32
	for _, px := range m.imgs.pix {
		for _, tg := range px.targets {
			if tg.sent {
				sent = append(sent, tg.id)
			}
		}
	}
	// A smaller screen draws fewer of them; its frame lets the others go
	// without another read, freeing what kitty has of them.
	_, cmd := m.Update(sizeMsg(160, 12))
	r := runCmds(t, m, cmd, true)
	if len(m.imgs.loading) != 0 {
		t.Fatalf("the smaller screen read %d images", len(m.imgs.loading))
	}
	if k := len(m.imgs.pix); k > imagePixelsKept {
		t.Fatalf("%d images keep their pixels after the screen shrank, at most %d may", k, imagePixelsKept)
	}
	freed := strings.Join(r.raws, "")
	gone := 0
	for _, id := range sent {
		if strings.Contains(freed, kittyFree(id)) {
			gone++
		}
	}
	if gone < len(sent)-imagePixelsKept {
		t.Fatalf("%d of %d images kitty had were freed, want at least %d", gone, len(sent), len(sent)-imagePixelsKept)
	}
	// The screen still drawn keeps its images.
	for _, px := range m.imgs.pix {
		if px.frame == m.imgs.frame {
			continue
		}
		for _, tg := range px.targets {
			if tg.frame == m.imgs.frame {
				t.Fatal("an image drawn in the last frame lost its pixels")
			}
		}
	}
}

// pngHeaderOf is pngHeader with its bit depth, colour type and interlace
// method.
func pngHeaderOf(w, h uint32, depth, kind, interlace byte) []byte {
	b := pngHeader(w, h)
	ihdr := b[16 : 16+13]
	ihdr[8], ihdr[9], ihdr[12] = depth, kind, interlace
	binary.BigEndian.PutUint32(b[16+13:], crc32.ChecksumIEEE(b[12:16+13]))
	return b
}

// jpegHeader is a JPEG of only a frame header (SOF0, or SOF2 when
// progressive) of w by h pixels in three components sampled hv each,
// and the start of a scan: DecodeConfig takes it, Decode does not.
func jpegHeader(w, h uint16, progressive bool, hv [3]byte) []byte {
	sof := byte(0xc0)
	if progressive {
		sof = 0xc2
	}
	b := []byte{0xff, 0xd8, 0xff, sof, 0, 17, 8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), 3}
	for i, s := range hv {
		b = append(b, byte(i+1), s, 0)
	}
	return append(b, 0xff, 0xda, 0, 12, 3, 1, 0, 2, 0x11, 3, 0x11, 0, 63, 0)
}

func TestADecodeThatWouldTakeTooMuchMemoryIsRefusedByItsHeader(t *testing.T) {
	for _, c := range []struct {
		name string
		data []byte
		too  bool
	}{
		// 16 Mi pixels are within maxImagePixels; at 8 bits a channel
		// they cost 64 MiB, at 16 bits 128 MiB and more.
		{"rgba, 8 bits, 4096 square", pngHeaderOf(4096, 4096, 8, 6, 0), false},
		{"rgba, 16 bits, 4096 square", pngHeaderOf(4096, 4096, 16, 6, 0), true},
		// One row of 16 Mi pixels: two rows of raw data besides the image.
		{"rgba, 8 bits, one row", pngHeaderOf(16<<20, 1, 8, 6, 0), true},
		// Interlaced: the passes besides the image.
		{"rgba, 8 bits, 3072 by 4096, interlaced", pngHeaderOf(3072, 4096, 8, 6, 1), false},
		{"rgba, 8 bits, 6144 by 4096, interlaced", pngHeaderOf(6144, 4096, 8, 6, 1), true},
		{"paletted, 8 bits, 4096 by 6144", pngHeaderOf(4096, 6144, 8, 3, 0), false},
		// A progressive JPEG keeps 256 bytes of coefficients per block.
		{"jpeg 4:4:4, 4096 square", jpegHeader(4096, 4096, false, [3]byte{0x11, 0x11, 0x11}), false},
		{"progressive jpeg 4:4:4, 4096 square", jpegHeader(4096, 4096, true, [3]byte{0x11, 0x11, 0x11}), true},
		{"progressive jpeg 4:2:0, 3072 by 2048", jpegHeader(3072, 2048, true, [3]byte{0x22, 0x11, 0x11}), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, _, err := decodeImage(c.data)
			if got := err == errImageTooLarge; got != c.too {
				t.Fatalf("refused as too large: %v (%v), want %v", got, err, c.too)
			}
			if !c.too && err != errImageUnreadable {
				t.Fatalf("a header alone decoded: %v", err)
			}
		})
	}
}

func TestTheDecodeCostIsNoLessThanWhatTheDecoderAllocates(t *testing.T) {
	// Real images of each format the encoders of the standard library
	// make, decoded with the allocations counted. They are noise: flate
	// allocates the tables of each compressed block it reads afresh, so
	// a decode of data that compresses well makes garbage in proportion
	// to the file (at most harness.MaxImageBytes), which the next
	// collection takes and the cost leaves out; noise keeps the count to
	// the buffers the decoder holds.
	const w, h = 900, 700
	noise := rand.New(rand.NewPCG(3, 4))
	rgba := pixels(w, h, func(x, y int) color.NRGBA {
		return color.NRGBA{uint8(noise.IntN(256)), uint8(noise.IntN(256)), uint8(noise.IntN(256)), uint8(noise.IntN(256))}
	})
	deep := image.NewNRGBA64(rgba.Bounds())
	draw.Draw(deep, deep.Bounds(), rgba, image.Point{}, draw.Src)
	pal := image.NewPaletted(rgba.Bounds(), colorpalette.Plan9)
	draw.Draw(pal, pal.Bounds(), rgba, image.Point{}, draw.Src)
	encode := func(f func(*bytes.Buffer) error) []byte {
		var b bytes.Buffer
		if err := f(&b); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"png nrgba", encode(func(b *bytes.Buffer) error { return png.Encode(b, rgba) })},
		{"png nrgba64", encode(func(b *bytes.Buffer) error { return png.Encode(b, deep) })},
		{"png paletted", encode(func(b *bytes.Buffer) error { return png.Encode(b, pal) })},
		{"jpeg", encode(func(b *bytes.Buffer) error { return jpeg.Encode(b, rgba, nil) })},
		{"gif", encode(func(b *bytes.Buffer) error { return gif.Encode(b, pal, nil) })},
	} {
		t.Run(c.name, func(t *testing.T) {
			var format decodeFormat
			var config func(io.Reader) (image.Config, error)
			var decode func(io.Reader) (image.Image, error)
			switch {
			case bytes.HasPrefix(c.data, []byte(imageMagic.png)):
				format, config, decode = formatPNG, png.DecodeConfig, png.Decode
			case bytes.HasPrefix(c.data, []byte(imageMagic.jpeg)):
				format, config, decode = formatJPEG, jpeg.DecodeConfig, jpeg.Decode
			default:
				format, config, decode = formatGIF, gif.DecodeConfig, gif.Decode
			}
			cfg, err := config(bytes.NewReader(c.data))
			if err != nil {
				t.Fatal(err)
			}
			// The least of three decodes: other goroutines of the test
			// binary may allocate during one.
			allocated := int64(-1)
			for range 3 {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				_, err := decode(bytes.NewReader(c.data))
				runtime.ReadMemStats(&after)
				if err != nil {
					t.Fatal(err)
				}
				if a := int64(after.TotalAlloc - before.TotalAlloc); allocated < 0 || a < allocated {
					allocated = a
				}
			}
			cost := decodeCost(format, c.data, cfg) - previewBytes
			if cost < allocated {
				t.Fatalf("the cost is %d bytes, the decoder allocated %d", cost, allocated)
			}
			t.Logf("cost %d bytes, allocated %d", cost, allocated)
		})
	}
}

// frameRuns is the Runs form of the model's frame, styles included, as
// the goldens hold it.
func frameRuns(m *Model) string {
	m.View()
	return golden.Screen{Cols: m.w, Rows: m.h, Lines: m.canvas.Lines()}.Runs()
}

func TestAPaneDrawsItsImagesAsATerminalOutsideThatAnsweredAlike(t *testing.T) {
	// The decision is kittyState's alone: a pane with graphics whose
	// window answered draws the frame of kitty outside, placeholders and
	// ids included, and a pane without them that of a terminal that does
	// not know kitty, so the goldens of both paths hold in a pane too.
	da1 := uv.PrimaryDeviceAttributesEvent{62, 22}
	outsideKitty := []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: kittyVersion}, da1}
	for _, c := range []struct {
		name             string
		pane             Options
		paneAnswers      []tea.Msg
		outsideAnswers   []tea.Msg
		wantPlaceholders bool
	}{
		{"a pane with graphics shown in a window that draws images", Options{InPane: true, PaneGraphics: true}, paneAnswers, outsideKitty, true},
		{"a pane with graphics shown in a plain terminal", Options{InPane: true, PaneGraphics: true}, []tea.Msg{tea.TerminalVersionMsg{Name: paneVersion}, da1}, []tea.Msg{da1}, false},
		{"a pane of a server without graphics", Options{InPane: true}, paneAnswers, []tea.Msg{da1}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := sunset(t)
			frame := func(o Options, answers []tea.Msg) string {
				conv := aitest.NewConversation(fakeState(harness.Claude))
				o.Conv, o.In, o.Place = conv, strings.NewReader(""), "devtools/feature-ai"
				m := newModelWith(t, o, 80, 24, nil, truecolorLook)
				m.Init()
				for _, msg := range answers {
					m.Update(msg)
				}
				userImages(conv, "u1", "Where is the sun?", path)
				feed(m)
				settleImages(t, m)
				return frameRuns(m)
			}
			inPane, outside := frame(c.pane, c.paneAnswers), frame(Options{}, c.outsideAnswers)
			if inPane != outside {
				t.Fatalf("the pane's frame:\n%s\nis not the frame outside:\n%s", inPane, outside)
			}
			if got := strings.Contains(inPane, string(kitty.Placeholder)); got != c.wantPlaceholders {
				t.Fatalf("placeholders drawn: %v, want %v:\n%s", got, c.wantPlaceholders, inPane)
			}
		})
	}
}

func TestAPaneOfTrueColourDrawsPlaceholders(t *testing.T) {
	// The 24-bit requirement holds in a pane as outside: the profile the
	// pane's environment gives (COLORTERM=truecolor) is what makes it.
	for _, c := range []struct {
		env  []string
		want imageMode
	}{
		{[]string{"TERM=xterm-256color", "COLORTERM=truecolor"}, imageKitty},
		{[]string{"TERM=xterm-256color"}, imageHalf16},
	} {
		conv := aitest.NewConversation(fakeState(harness.Claude))
		m := newModelWith(t, Options{Conv: conv, In: strings.NewReader(""), InPane: true, PaneGraphics: true}, 80, 24, nil, ui.ThemeOptions{Tokens: goldenTokens, Dark: true, Known: true, UTF8: true})
		m.Update(tea.ColorProfileMsg{Profile: colorprofile.Env(c.env)})
		m.Init()
		for _, msg := range paneAnswers {
			m.Update(msg)
		}
		userImages(conv, "u1", "Look.", sunset(t))
		feed(m)
		settleImages(t, m)
		if m.imgs.mode != c.want {
			t.Errorf("a pane with graphics under %q draws in mode %d, want %d", c.env, m.imgs.mode, c.want)
		}
	}
}
