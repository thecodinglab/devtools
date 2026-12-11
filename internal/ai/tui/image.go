package tui

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/widget"
)

// Images in the transcript (section 8 of docs/ai-plan.md, "Images"): the
// images of a user message (Item.ImagePaths) and the image a codex
// imageView item looked at (its path, in Item.Input). Each is drawn under
// its item at most a third of the screen's height tall and the item's
// width wide, scaled down to fit and never up (fitCells), in half blocks
// (halfblock.go) or with kitty graphics (kitty.go), or as its chip,
// [image name], where neither can be drawn: a terminal without colour or
// whose locale is not UTF-8, a file that cannot be read or decoded, and
// WebP, which the standard library does not decode (the view takes no
// module for it). An image whose file is still being read is drawn as its
// chip too, until it has been.
//
// The paths are foreign: a file is read only as a regular file, without
// following a symlink in its last element, without waiting on a fifo, and
// at most harness.MaxImageBytes of it, as the host reads the images of a
// message (host/images.go); it is decoded only when its header says it has
// at most maxImagePixels pixels and its decode takes at most
// maxDecodeBytes (decodecost.go), and only its first frame (GIF). Reads and
// decodes run on goroutines of their own, at most imageLoads at once, so a
// large image never stalls the screen; what one found comes back as an
// imageLoadedMsg.
//
// imageStore keeps, per path: how many items show it (refs), what its
// file was when it was read (size, mtime, the size of the image, or why it
// cannot be drawn), and its pixels scaled down to at most previewMax on
// its longer side. The pixels of at most imagePixelsKept images are kept
// (more only while the last frame drew more, and no longer than until a
// frame draws fewer: trim), those drawn least recently are let go first
// and read again when drawn again; what an image is drawn as is cached
// per size, at most targetsPerImage sizes per image. A size kitty has is
// freed (a=d) when it is let go, and so is every size of an image once no
// item shows it.
//
// The store is shared by the view and every child shown in place, which
// draw on one terminal; it lives on bubbletea's goroutine like the rest of
// the model.

// The bounds of the images of the transcript.
const (
	// imageRowsShare: an image is at most 1/imageRowsShare of the
	// screen's height tall.
	imageRowsShare = 3
	// previewMax is the longest side, in pixels, of what is kept of an
	// image: enough for half blocks on any screen, and for kitty to scale
	// down from in a third of one.
	previewMax = 768
	// maxImagePixels bounds the pixels of an image that is decoded; what
	// the decode allocates is bounded too, by maxDecodeBytes
	// (decodecost.go).
	maxImagePixels = 24 << 20
	// imagePixelsKept bounds the images whose pixels are kept: at most
	// about 38 MB at previewMax.
	imagePixelsKept = 16
	// targetsPerImage bounds the sizes an image is kept drawn at.
	targetsPerImage = 4
	// imageLoads bounds the images read and decoded at once.
	imageLoads = 2
)

// imageMode is how the transcript draws images, which the terminal decides
// (Model.syncImageMode).
type imageMode uint8

const (
	imageHalf16  imageMode = iota // half blocks in the 16 colours
	imageHalfRGB                  // half blocks in 24-bit colour
	imageKitty                    // kitty graphics with Unicode placeholders
	imageChip                     // no image at all: its chip
)

// The reasons an image is drawn as its chip; never shown, the chip is.
var (
	errImageUnreadable = errors.New("unreadable")
	errImageTooLarge   = errors.New("too large")
	errImageWebP       = errors.New("webp")
)

// imageMeta is what the store knows of the file of an image since it was
// read: its size and modification time, which tell a file written again,
// and the size of its image, or why it cannot be drawn.
type imageMeta struct {
	size  int64
	mtime time.Time
	w, h  int
	err   error
}

// imagePixels are the pixels kept of an image, when they were last drawn,
// and what they are drawn as at each size.
type imagePixels struct {
	img     *image.NRGBA
	used    uint64
	frame   uint64                  // the last frame that drew them
	targets map[[2]int]*imageTarget // by cols and pixel height (fitPixels)
}

// imageTarget is an image drawn at cols by rows cells: its cells (half
// blocks, or kitty placeholders), the kitty id of its image, whether its
// transmit is being made (pending) or kitty has it (sent), the last frame
// that drew it and when it was last drawn.
type imageTarget struct {
	cols, rows int
	cells      [][]screen.Cell
	id         uint32
	pending    bool
	sent       bool
	frame      uint64
	used       uint64
}

// imageStore holds the images of the transcripts of one terminal.
type imageStore struct {
	// probe: the view may ask the terminal about kitty graphics.
	probe bool
	kitty kittyState
	// tickGen tells the kitty ticks of before a resume from those since.
	tickGen uint64
	mode    imageMode
	// active: an item with an image was ever seen; from then on every
	// update lays the frame out at once (Model.images).
	active  bool
	refs    map[string]int
	meta    map[string]*imageMeta
	pix     map[string]*imagePixels
	loading map[string]bool
	want    []string // the paths to read, in the order they were wanted
	frees   []uint32 // the kitty ids to free
	clock   uint64   // counts the draws, for the least recently drawn
	frame   uint64   // counts the frames
	sem     chan struct{}
	// out are the kitty commands to write, in order; writing: a Raw of
	// them is on its way, and the next waits for its echo (kitty.go).
	out     []string
	writing bool
	// closing: the view quits, and kitty is sent nothing more but the
	// frees of quit; quitAfter: the program ends once out is written.
	closing, quitAfter bool
}

func newImageStore() *imageStore {
	return &imageStore{
		refs: map[string]int{}, meta: map[string]*imageMeta{}, pix: map[string]*imagePixels{},
		loading: map[string]bool{}, sem: make(chan struct{}, imageLoads),
		kitty: kittyState{nextID: kittyFirstID},
	}
}

// itemImages are the paths of the images an item shows: a user message's,
// and the path of a codex imageView.
func itemImages(it harness.Item) []string {
	switch {
	case it.Type == harness.ItemUser:
		return it.ImagePaths
	case isImageView(it) && it.Input != "":
		return []string{it.Input}
	}
	return nil
}

// isImageView reports whether it is a codex imageView item: a tool item
// whose tool is the item type codex gave it (the driver keeps an unknown
// type there), with the path in Input.
func isImageView(it harness.Item) bool {
	return it.Type == harness.ItemTool && it.Tool == toolImageView
}

// toolImageView is the item type of codex for an image the agent looked
// at; a name, never shown.
const toolImageView = "imageView"

// retain counts one more item showing each of paths.
func (s *imageStore) retain(paths []string) {
	for _, p := range paths {
		s.refs[p]++
		s.active = true
	}
}

// release counts one item less showing each of paths; an image no item
// shows any more is let go, with what kitty holds of it.
func (s *imageStore) release(paths []string) {
	for _, p := range paths {
		if s.refs[p]--; s.refs[p] > 0 {
			continue
		}
		delete(s.refs, p)
		delete(s.meta, p)
		s.dropPixels(p)
	}
}

// request asks for the image at path to be read, unless it is being read
// or no item shows it.
func (s *imageStore) request(path string) {
	if s.loading[path] || s.refs[path] == 0 {
		return
	}
	s.loading[path] = true
	s.want = append(s.want, path)
}

// dropPixels lets the pixels of the image at path go, freeing every size
// of it kitty has.
func (s *imageStore) dropPixels(path string) {
	px := s.pix[path]
	if px == nil {
		return
	}
	for _, t := range px.targets {
		s.dropTarget(t)
	}
	delete(s.pix, path)
}

// dropTarget lets one size of an image go: kitty frees it if it has it.
// A transmit of it still being made is dropped when it comes back
// (encoded), so it needs no free.
func (s *imageStore) dropTarget(t *imageTarget) {
	if t.sent {
		s.frees = append(s.frees, t.id)
	}
	t.sent, t.pending = false, false
}

// setMode draws images as mode from now on: every size drawn is let go.
// It reports whether the mode changed.
func (s *imageStore) setMode(mode imageMode) bool {
	if mode == s.mode {
		return false
	}
	s.mode = mode
	for _, px := range s.pix {
		for k, t := range px.targets {
			s.dropTarget(t)
			delete(px.targets, k)
		}
	}
	return true
}

// unsend marks every image as one kitty does not have, so it is sent
// again once drawn, and drops the tick on its way.
func (s *imageStore) unsend() {
	for _, px := range s.pix {
		for _, t := range px.targets {
			t.sent, t.pending = false, false
		}
	}
	s.kitty.ticking = false
	s.tickGen++
}

// fit is the size of an image of meta drawn at most w cells wide and
// maxRows tall, in cells across and pixels down (fitPixels); kitty can
// place no more cells than it has diacritics.
func (s *imageStore) fit(meta *imageMeta, w, maxRows int) (cols, ph int) {
	if s.mode == imageKitty {
		w, maxRows = min(w, maxPlaceholder), min(maxRows, maxPlaceholder)
	}
	return fitPixels(meta.w, meta.h, w, maxRows)
}

// cells are the cells of the image at path at cols cells by ph pixels,
// pixelRows(ph) rows, made on the first draw at that size; nil while its
// pixels are not kept, which asks for them to be read again. A draw makes
// the image the most recently drawn and marks the size as drawn in this
// frame.
func (s *imageStore) cells(path string, cols, ph int) [][]screen.Cell {
	px := s.pix[path]
	if px == nil {
		s.request(path)
		return nil
	}
	s.clock++
	px.used, px.frame = s.clock, s.frame
	key := [2]int{cols, ph}
	t := px.targets[key]
	if t == nil {
		if len(px.targets) >= targetsPerImage {
			var old [2]int
			var oldest uint64
			first := true
			for k, o := range px.targets {
				if first || o.used < oldest {
					old, oldest, first = k, o.used, false
				}
			}
			s.dropTarget(px.targets[old])
			delete(px.targets, old)
		}
		t = &imageTarget{cols: cols, rows: pixelRows(ph)}
		px.targets[key] = t
	}
	t.used, t.frame = s.clock, s.frame
	if t.cells == nil {
		switch s.mode {
		case imageKitty:
			t.id = s.kitty.nextID
			s.kitty.nextID++
			t.cells = placeholderCells(t.id, cols, t.rows)
		default:
			t.cells = halfBlockCells(px.img, cols, ph, s.mode == imageHalfRGB)
		}
	}
	return t.cells
}

// imageLoadedMsg is what a read of the image at path found: its meta, and
// its pixels scaled down when it could be decoded.
type imageLoadedMsg struct {
	path string
	meta imageMeta
	img  *image.NRGBA
}

// loaded takes what a read found, unless no item shows the image any
// more. It reports whether the image's layout changed: its first read, or
// a file that is no longer the one read before. The pixels just read
// count as drawn in the last frame until the next one (trim).
func (s *imageStore) loaded(msg imageLoadedMsg) (layout bool) {
	delete(s.loading, msg.path)
	if s.refs[msg.path] == 0 {
		return false
	}
	old := s.meta[msg.path]
	meta := msg.meta
	s.meta[msg.path] = &meta
	layout = old == nil || old.w != meta.w || old.h != meta.h || (old.err == nil) != (meta.err == nil)
	if old != nil && (old.size != meta.size || !old.mtime.Equal(meta.mtime)) {
		layout = true
	}
	s.dropPixels(msg.path)
	if msg.img == nil {
		return layout
	}
	s.clock++
	s.pix[msg.path] = &imagePixels{img: msg.img, used: s.clock, frame: s.frame, targets: map[[2]int]*imageTarget{}}
	s.trim()
	return layout
}

// trim lets the pixels past imagePixelsKept go, the least recently drawn
// first, but never those the last frame drew: a screen of more small
// images than that keeps them all rather than read them again on every
// frame. It runs on each read and after each frame (work), so pixels kept
// past the bound only while a frame drew them are let go by the first
// frame that no longer does.
func (s *imageStore) trim() {
	for len(s.pix) > imagePixelsKept {
		var lru string
		var oldest uint64
		for p, px := range s.pix {
			if px.frame != s.frame && (lru == "" || px.used < oldest) {
				lru, oldest = p, px.used
			}
		}
		if lru == "" {
			return
		}
		s.dropPixels(lru)
	}
}

// work returns the commands of what the last frame asked of the store,
// once the pixels it did not draw are trimmed: the reads of the images it
// wanted, the write of the kitty commands queued (the frees of the images
// let go among them), and the tick that transmits the images kitty does
// not have yet.
func (s *imageStore) work(ctx context.Context) tea.Cmd {
	s.trim()
	var cmds []tea.Cmd
	for _, p := range s.want {
		cmds = append(cmds, s.load(ctx, p))
	}
	s.want = nil
	s.queueFrees()
	cmds = append(cmds, s.write())
	if s.mode == imageKitty && !s.closing && !s.kitty.ticking && s.unsent() {
		s.kitty.ticking = true
		gen := s.tickGen
		cmds = append(cmds, tea.Tick(kittyDelay, func(time.Time) tea.Msg { return kittyTickMsg{gen: gen} }))
	}
	return tea.Batch(cmds...)
}

// unsent reports whether the last frame drew an image kitty does not
// have.
func (s *imageStore) unsent() bool {
	for _, px := range s.pix {
		for _, t := range px.targets {
			if t.id != 0 && !t.sent && !t.pending && t.frame == s.frame {
				return true
			}
		}
	}
	return false
}

// transmits are the commands that make the transmits of the images the
// last frame drew that kitty does not have, on goroutines of their own;
// each comes back as a kittyEncodedMsg (encoded).
func (s *imageStore) transmits() tea.Cmd {
	if s.mode != imageKitty || s.closing {
		return nil
	}
	var cmds []tea.Cmd
	gen := s.tickGen
	for _, px := range s.pix {
		for _, t := range px.targets {
			if t.id == 0 || t.sent || t.pending || t.frame != s.frame {
				continue
			}
			t.pending = true
			id, cols, rows, img := t.id, t.cols, t.rows, px.img
			cmds = append(cmds, func() tea.Msg {
				return kittyEncodedMsg{id: id, gen: gen, data: kittyTransmit(id, cols, rows, pngOf(img))}
			})
		}
	}
	return tea.Batch(cmds...)
}

// encoded takes a transmit made on a goroutine: it is queued only while
// its image is still kept at that size and waits for it, since no resume,
// mode change or quit came between; else it is dropped, and kitty never
// gets an image the store no longer knows.
func (s *imageStore) encoded(msg kittyEncodedMsg) {
	if msg.gen != s.tickGen || s.closing || s.mode != imageKitty {
		return
	}
	for _, px := range s.pix {
		for _, t := range px.targets {
			if t.id == msg.id && t.pending {
				t.pending, t.sent = false, true
				s.out = append(s.out, msg.data)
				return
			}
		}
	}
}

// queueFrees queues the frees of the images let go.
func (s *imageStore) queueFrees() {
	for _, id := range s.frees {
		s.out = append(s.out, kittyFree(id))
	}
	s.frees = nil
}

// write is the Raw of the kitty commands queued, nil while one is on its
// way or none is queued.
func (s *imageStore) write() tea.Cmd {
	if s.writing || len(s.out) == 0 {
		return nil
	}
	s.writing = true
	data := strings.Join(s.out, "")
	s.out = nil
	return tea.Raw(kittyOutput(data))
}

// written takes the echo of the last Raw of kitty commands: bubbletea has
// queued its bytes to the terminal. It returns the next write, or, when
// the view quits and nothing is left to write, the quit, kittyDelay
// later. bubbletea writes what a Raw queued on its next frame, but as it
// quits it leaves the alternate screen first and writes the queue after
// (v2.1.1: stopRenderer, then restoreTerminalState): a quit at once would
// free the images on the main screen, not on the one that holds them.
func (s *imageStore) written() tea.Cmd {
	s.writing = false
	if w := s.write(); w != nil {
		return w
	}
	if s.quitAfter {
		s.quitAfter = false
		return tea.Tick(kittyDelay, func(time.Time) tea.Msg { return tea.QuitMsg{} })
	}
	return nil
}

// quit frees every image kitty has, before the view leaves the alternate
// screen: a terminal may keep the images of that screen past it, and the
// next view's ids start at kittyFirstID again. It returns tea.Quit when
// there is nothing to free or wait for, else the write of the frees, and
// written ends the program once they are out. nil once it ran: the
// program is ending already.
func (s *imageStore) quit() tea.Cmd {
	if s.closing {
		return nil
	}
	s.closing = true
	for _, px := range s.pix {
		for _, t := range px.targets {
			s.dropTarget(t)
		}
	}
	s.queueFrees()
	if len(s.out) == 0 && !s.writing {
		return tea.Quit
	}
	s.quitAfter = true
	return s.write()
}

// load is the command that reads and decodes the image at path, waiting
// for one of the imageLoads places first; nil once ctx has ended.
func (s *imageStore) load(ctx context.Context, path string) tea.Cmd {
	sem := s.sem
	return func() tea.Msg {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		defer func() { <-sem }()
		return loadImage(path)
	}
}

// loadImage reads the image at path (readImageFile) and decodes it
// (decodeImage).
func loadImage(path string) imageLoadedMsg {
	msg := imageLoadedMsg{path: path}
	data, fi, err := readImageFile(path)
	if err != nil {
		msg.meta.err = err
		return msg
	}
	msg.meta.size, msg.meta.mtime = fi.Size(), fi.ModTime()
	msg.img, msg.meta.w, msg.meta.h, msg.meta.err = decodeImage(data)
	return msg
}

// readImageFile reads the image at path, a foreign path: absolute, at most
// harness.MaxImagePath bytes, opened without following a symlink in its
// last element and without waiting (O_NOFOLLOW, O_NONBLOCK), so neither a
// link nor a fifo in an image's place leads the view elsewhere or holds
// it. What it opened must be a regular file of at most
// harness.MaxImageBytes, checked on the descriptor and again by the read,
// which takes at most one byte more.
func readImageFile(path string) ([]byte, os.FileInfo, error) {
	if !filepath.IsAbs(path) || len(path) > harness.MaxImagePath {
		return nil, nil, errImageUnreadable
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, errImageUnreadable
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil, errImageUnreadable
	}
	if fi.Size() > harness.MaxImageBytes {
		return nil, nil, errImageTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, harness.MaxImageBytes+1))
	if err != nil {
		return nil, nil, errImageUnreadable
	}
	if len(data) > harness.MaxImageBytes {
		return nil, nil, errImageTooLarge
	}
	return data, fi, nil
}

// imageMagic are the bytes an image of each type starts with (WebP: RIFF,
// four bytes of length, WEBP), as the host sniffs them (host/images.go),
// and the type of the header chunk a PNG starts with after them (ihdr).
var imageMagic = struct{ png, jpeg, gif87, gif89, riff, webp, ihdr string }{
	png: "\x89PNG\r\n\x1a\n", jpeg: "\xff\xd8\xff", gif87: "GIF87a", gif89: "GIF89a", riff: "RIFF", webp: "WEBP", ihdr: "IHDR",
}

// decodeImage decodes a PNG, JPEG or GIF image (the first frame) by the
// magic bytes at its start and returns it scaled down to at most
// previewMax on its longer side, with the size it has. WebP and anything
// else are refused, and so is an image whose header gives more than
// maxImagePixels pixels or a decode of more than maxDecodeBytes
// (decodeCost), before it is decoded.
func decodeImage(data []byte) (*image.NRGBA, int, int, error) {
	var config func(io.Reader) (image.Config, error)
	var decode func(io.Reader) (image.Image, error)
	var format decodeFormat
	has := func(magic string) bool { return bytes.HasPrefix(data, []byte(magic)) }
	switch {
	case has(imageMagic.png):
		config, decode, format = png.DecodeConfig, png.Decode, formatPNG
	case has(imageMagic.jpeg):
		config, decode, format = jpeg.DecodeConfig, func(r io.Reader) (image.Image, error) { return jpeg.Decode(r) }, formatJPEG
	case has(imageMagic.gif87), has(imageMagic.gif89):
		config, decode, format = gif.DecodeConfig, gif.Decode, formatGIF
	case len(data) >= 12 && has(imageMagic.riff) && string(data[8:12]) == imageMagic.webp:
		return nil, 0, 0, errImageWebP
	default:
		return nil, 0, 0, errImageUnreadable
	}
	cfg, err := config(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, 0, 0, errImageUnreadable
	}
	if cfg.Width > maxImagePixels/cfg.Height || decodeCost(format, data, cfg) > maxDecodeBytes {
		return nil, 0, 0, errImageTooLarge
	}
	img, err := decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, errImageUnreadable
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 || b.Dx() > maxImagePixels/b.Dy() {
		return nil, 0, 0, errImageUnreadable
	}
	return shrink(img, previewMax), b.Dx(), b.Dy(), nil
}

// shrink is img as NRGBA, scaled down to at most maxSide on its longer
// side: each pixel the mean of up to 3 by 3 samples of the area it
// covers, weighted by their alpha.
func shrink(img image.Image, maxSide int) *image.NRGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxSide && h <= maxSide {
		out := image.NewNRGBA(image.Rect(0, 0, w, h))
		draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
		return out
	}
	pw, ph := maxSide, max(h*maxSide/w, 1)
	if h > w {
		pw, ph = max(w*maxSide/h, 1), maxSide
	}
	n := min((w+pw-1)/pw, 3)
	out := image.NewNRGBA(image.Rect(0, 0, pw, ph))
	for y := range ph {
		for x := range pw {
			var r, g, bl, a uint64
			for j := range n {
				sy := b.Min.Y + (y*n+j)*h/(ph*n)
				for i := range n {
					sx := b.Min.X + (x*n+i)*w/(pw*n)
					cr, cg, cb, ca := img.At(sx, sy).RGBA()
					r, g, bl, a = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca)
				}
			}
			p := out.Pix[y*out.Stride+x*4:]
			if a == 0 {
				continue
			}
			// The samples are premultiplied: their sums divided by the
			// sum of alpha are the colour, the sum of alpha by the count
			// the alpha.
			p[0], p[1], p[2] = uint8(r*0xff/a), uint8(g*0xff/a), uint8(bl*0xff/a)
			p[3] = uint8(a / uint64(n*n) >> 8)
		}
	}
	return out
}

// imageElements are the elements of the images at paths under an item, on
// ground: each its image, or its chip.
func (t *transcript) imageElements(paths []string, ground screen.Style) []*widget.Element {
	var out []*widget.Element
	for _, p := range paths {
		out = append(out, t.imageElement(p, ground))
	}
	return out
}

// imageElement is the element of the image at path: its chip while it is
// not read yet, when it cannot be drawn, or in the chip mode; else a
// drawing as wide as the item, as tall as the image's rows at that width
// (at most a third of the screen), whose cells come from the store on
// each frame. Reading it is asked for here, the first time.
func (t *transcript) imageElement(path string, ground screen.Style) *widget.Element {
	s, st := t.imgs, t.st
	meta := s.meta[path]
	if meta == nil {
		s.request(path)
	}
	if meta == nil || meta.err != nil || s.mode == imageChip {
		return widget.Text(widget.Span{Text: imageLabel(st.theme, path), Style: st.muted})
	}
	maxRows := t.imageRows
	return &widget.Element{
		W:       widget.Fill(1),
		Measure: func(w int) int { _, ph := s.fit(meta, w, maxRows); return pixelRows(ph) },
		Draw: func(c *screen.Canvas) {
			w, _ := c.Size()
			cols, ph := s.fit(meta, w, maxRows)
			drawImageCells(c, s.cells(path, cols, ph), ground)
		},
	}
}

// bumpImages bumps the entries that show an image: at path, or any when
// path is "".
func (t *transcript) bumpImages(path string) {
	for _, e := range t.entries {
		if len(e.images) > 0 && (path == "" || slices.Contains(e.images, path)) {
			t.bump(e)
		}
	}
}

// imageMode is the mode the terminal draws images in: their chips where
// the locale is not UTF-8 or the terminal has no colour; kitty graphics
// where kitty answered first, on a terminal of 24-bit colour; half blocks
// in 24-bit colour, or else in the 16 colours.
func (m *Model) imageMode() imageMode {
	switch {
	case !m.look.UTF8 || m.noColor:
		return imageChip
	case m.look.Colors == 1<<24 && m.imgs.kitty.on:
		return imageKitty
	case m.look.Colors == 1<<24:
		return imageHalfRGB
	}
	return imageHalf16
}

// images keeps the store's mode and, once an item with an image was seen,
// lays the frame out at once, so that its draws ask for what they need
// now, and returns the commands of that (imageStore.work). The frame is
// the one View then returns: it is laid out here instead of there, never
// twice.
func (m *Model) images() tea.Cmd {
	if m.imgs.setMode(m.imageMode()) {
		m.eachModel(func(v *Model) { v.tr.bumpImages(""); v.dirty = true })
	}
	if !m.imgs.active {
		return nil
	}
	m.frame()
	return m.imgs.work(m.ctx)
}

// imageLoaded takes what a read of an image found: every transcript that
// shows it is painted again, and laid out again when its size changed.
func (m *Model) imageLoaded(msg imageLoadedMsg) {
	layout := m.imgs.loaded(msg)
	m.eachModel(func(v *Model) {
		if layout {
			v.tr.bumpImages(msg.path)
		}
		v.dirty = true
	})
}

// eachModel calls f for the model and the child shown in place, and its
// child, and so on.
func (m *Model) eachModel(f func(v *Model)) {
	for v := m; v != nil; {
		f(v)
		if v.child == nil {
			return
		}
		v = v.child.m
	}
}

// dirtyAll paints every model of the chain again.
func (m *Model) dirtyAll() { m.eachModel(func(v *Model) { v.dirty = true }) }
