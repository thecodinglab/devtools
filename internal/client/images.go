package client

// Pane images in the outer terminal (P6b, proto/graphics.go): a program
// in a displayed pane may show images with kitty graphics and Unicode
// placeholders, its server sends them to a window that claimed graphics
// (image.put, image.place, image.del, fleet.Image), and the window passes
// them on to its own terminal, which must draw kitty's placeholders
// (Options.Graphics, from the guard's probe) and have reported 24-bit
// colour, since a placeholder cell carries the low 24 bits of its image's
// id in its foreground.
//
// Ids. Every server, and every pane of one, counts its images' ids on its
// own, and the outer terminal has one store: two panes that both show
// image 1 would overwrite each other's image. So each (pane, program id)
// of the view gets an id of its own outside, from firstOuterID upward,
// never used twice in a run and at most 24 bits wide. The mapping is
// dropped whenever another target is shown (another machine, or another
// session of one), and when the view turns stale, broken or none: the
// server of the next view, a new connection or another machine, then
// sends every image again and its program ids get new ids. A cell may
// name an image whose data has not come yet: it gets its id at first
// sight, and the image is transmitted under that id when it comes. The
// placeholder cells are rewritten as their rows are drawn
// (panes.Set.SetImages), with the outer id in the foreground and both
// diacritics explicit.
//
// Output. Every kitty command goes out through one queue, one tea.Raw at
// a time, of at most rawMax bytes: bubbletea hands the model each Raw as
// a tea.RawMsg once it queued its bytes, and only then is the next one
// returned. Raws of commands that run at once arrive in any order, so
// without the queue a free could overtake the transmit of its image, and
// two transmits in chunks could interleave; with it, one transfer at a
// time is under way towards the terminal and everything keeps the order
// it was queued in. A Raw is written before the frame of the same tick,
// so a transmit is in the terminal before the frame that first draws the
// image's cells.
//
// The screen. bubbletea (v2.1.1) writes what Raws queued at each tick of
// its renderer before that tick's frame, and enters the alternate screen
// with the first frame it writes, at a tick after the program started and
// again after a resume. A Raw handled before that tick would put the
// image on the main screen while its cells are drawn on the alternate
// one, and a terminal that keeps images per screen would never show it.
// So nothing is written until the screen is up: Hooks.Screen, screenDelay
// after Init and after every resume, many ticks at the client's frame
// rate. Until then the queue only fills, within its bounds.
//
// Bounds. An image is at most proto.MaxImage bytes (the wire's bound,
// image.put's Check), and the data the window holds for the terminal at
// most pendingMax: the image in chunks, charged from its first chunk
// with the size of its transmit (transmitSize), which it takes once it is
// whole; the transmits and other commands in the queue, each charged
// whole until its last piece was written, since its pieces share one
// buffer; and the last Raw until its echo. An image that does not fit is
// dropped quietly, as one the terminal never got. No image data is kept
// once it was queued: after a resume (tea.ResumeMsg) the window asks the
// server for every image again (image.resend). Image messages the window
// does not take fast enough wait in the fleet up to a bound of its own,
// past which the fleet drops them and says so (fleet.ImagesLost): the
// window frees every image, and the fleet asks the server for all of them
// again. Image messages held for a pane the window does not show yet are
// at most maxHeldImages messages and heldImageMax bytes of data; past
// either the window frees every image, drops the image messages until
// the next state read, and then asks the server for all of them again
// (resync). At most maxPaneIDs ids are mapped per pane: when a new one is
// needed past that, the ids of images the terminal does not hold and no
// cell of the pane's screen names are let go (reclaim), and the ids of a
// run end at lastOuterID; past either a cell is drawn blank. A let-go id
// is never given again, so a cell drawn under it before shows nothing
// rather than another image.

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/client/panes"
	"devtools/internal/graphics"
	"devtools/internal/proto"
)

const (
	// firstOuterID is the first id the window gives an image outside; the
	// ids below it are left to whatever else uses the terminal's small
	// ids. The guard's probe queries under an id above lastOuterID.
	firstOuterID = 0x100
	// lastOuterID is the largest id a 24-bit foreground carries.
	lastOuterID = 1<<24 - 1
	// pendingMax bounds the image data the window holds for the terminal.
	pendingMax = 128 << 20
	// rawMax bounds one Raw of kitty commands; a longer transmit goes out
	// in several, whole escapes each, one after the other.
	rawMax = 1 << 20
	// maxPaneIDs bounds the ids mapped for one pane: twice the images its
	// store keeps, so the cells of images let go and of new ones both fit.
	maxPaneIDs = 2 * graphics.MaxImages
	// heldImageMax bounds the data of image messages held for a pane the
	// client does not show yet: one image of the largest size.
	heldImageMax = proto.MaxImage
	// maxHeldImages bounds the number of image messages held so, whatever
	// they carry: a placement message has up to proto.MaxImagePlacements
	// placements and no data, so the bound of data alone leaves them
	// free. It is twice the messages of one pane's every image, a put and
	// a place each, sent again at once.
	maxHeldImages = 4 * graphics.MaxImages
	// quitDelay is how long the quit waits after the frees were written:
	// three frames, so bubbletea has written them before it leaves the
	// alternate screen.
	quitDelay = 3 * time.Second / 60
	// screenDelay is how long after the start and after a resume nothing
	// is written: three frames at 60 per second, six ticks of the
	// client's renderer (tea.WithFPS(120)), after the first of which the
	// alternate screen is entered.
	screenDelay = 3 * time.Second / 60
	// escapeOverhead bounds the bytes graphics.Transmit adds to one escape
	// of base64 after the first: ESC _ G, "q=2,m=1", ';' and ST, 13 bytes.
	escapeOverhead = 16
	// firstKeysMax bounds the keys of the first escape of a transmit, every
	// key at its longest.
	firstKeysMax = 128
)

// transmitSize bounds the bytes graphics.Transmit makes of an image of
// size bytes: its base64, and per escape of graphics.ChunkMax bytes of it
// the bytes around them.
func transmitSize(size int) int64 {
	b := int64(base64.StdEncoding.EncodedLen(size))
	return b + (b/graphics.ChunkMax+1)*escapeOverhead + firstKeysMax
}

// imageOutput is the text of a Raw of kitty commands: its type tells the
// echo of that Raw (tea.RawMsg) from the echo of any other.
type imageOutput string

// quitDue: the frees written before the quit had time to reach the
// terminal; the program ends.
type quitDue struct{}

// screenUp: the alternate screen has been entered since the start or the
// resume that armed it (gen); kitty commands may be written.
type screenUp struct{ gen int }

// imageKey names an image of the view: the pane and the id its program
// gave it.
type imageKey struct {
	pane string
	id   uint32
}

// outerImage is what the terminal has, or is about to get, of one image
// of the view.
type outerImage struct {
	outer uint32
	// gen is the data gen whose transmit was queued under outer; 0 when
	// none was, or it was freed since.
	gen uint64
	// placed: the placements were sent since that transmit, and they are
	// placements.
	placed     bool
	placements []proto.ImagePlacement
}

// imageTransfer is the image.put in chunks under way. skip: its chunks
// are read and dropped, since the terminal has its gen already or it does
// not fit pendingMax.
type imageTransfer struct {
	key  imageKey
	head proto.ImagePut // the first chunk without its data
	off  int            // where the next chunk starts
	data []byte
	skip bool
}

// rawItem is one thing queued for the terminal: a transmit, the
// placements of an image or a free, as whole escapes in pieces of at most
// rawMax bytes. next is the first piece not written. The pieces of a
// transmit share one buffer, which stays until the last is written: size
// is what the item holds, charged in queued until it leaves the queue.
type rawItem struct {
	outer    uint32
	transmit bool
	free     bool
	pieces   [][]byte
	next     int
	size     int64
}

// reclaimMark is the screen of a pane, and the seq of its last frame, at
// which reclaim let no id go: it is not tried again until either differs
// or an image of the pane is let go.
type reclaimMark struct {
	sc  *panes.Screen
	seq uint64
}

// heldImage is an image message of a pane the client does not show yet,
// held like a frame until the state is read; after is the number of state
// reads asked for when it came.
type heldImage struct {
	im    imageMsg
	after int
}

// imageMsg is a checked image.put, image.place or image.del.
type imageMsg struct {
	key   imageKey
	put   *proto.ImagePut
	place *proto.ImagePlace
}

// images is the model's part of the pane images.
type images struct {
	on         bool  // Options.Graphics and 24-bit colour
	pendingMax int64 // pendingMax; smaller in tests
	next       uint32
	ids        map[imageKey]*outerImage
	perPane    map[string]int
	xfer       *imageTransfer
	held       []heldImage
	heldBytes  int
	// resync: held image messages overflowed; every image message is
	// dropped until the next state read, which asks for all again.
	resync bool

	// screen is the screen of a displayed pane, nil for another
	// (panes.Set.Screen); reclaim reads which ids its cells name.
	screen func(pane string) *panes.Screen
	// tried holds, per pane, where reclaim last let no id go.
	tried map[string]reclaimMark

	queue    []*rawItem
	queued   int64           // bytes the items in the queue hold
	inflight int64           // bytes of the Raw written last, until its echo
	inTerm   map[uint32]bool // outer ids whose data the terminal may hold
	writing  bool            // a Raw is on its way; its echo has not come
	// ready: the alternate screen is up (screenUp of screenGen); nothing
	// is written before
	ready     bool
	screenGen int

	closing, quitAfter bool
}

func newImages() images {
	return images{
		pendingMax: pendingMax,
		next:       firstOuterID,
		ids:        map[imageKey]*outerImage{},
		perPane:    map[string]int{},
		tried:      map[string]reclaimMark{},
		inTerm:     map[uint32]bool{},
	}
}

// pending is the image data the window holds for the terminal.
func (s *images) pending() int64 {
	return s.xferSize() + s.queued + s.inflight
}

// outerID is the id outside of the image id of pane (panes.ImageIDs): the
// one it has, else a new one when the image may get one now (create, the
// pane is displayed, the bounds hold, if need be after reclaim), else 0.
// New ids only ever grow.
func (s *images) outerID(key imageKey, create bool) *outerImage {
	if e := s.ids[key]; e != nil {
		return e
	}
	if !create || key.id == 0 || s.next > lastOuterID {
		return nil
	}
	if s.perPane[key.pane] >= maxPaneIDs && !s.reclaim(key.pane) {
		return nil
	}
	e := &outerImage{outer: s.next}
	s.next++
	s.ids[key] = e
	s.perPane[key.pane]++
	return e
}

// reclaim lets go the ids of pane's images that the terminal does not
// hold (never transmitted, or freed: gen 0) and that no cell of the
// pane's screen names, and reports whether it let any go. A let-go
// image that comes again gets a new id. When it lets none go, it is not
// tried again for the same screen and frame until an image of the pane
// is let go (tried), so a screen that names more images than the bound
// costs one scan, not one per cell.
func (s *images) reclaim(pane string) bool {
	var sc *panes.Screen
	if s.screen != nil {
		sc = s.screen(pane)
	}
	mark := reclaimMark{sc: sc}
	var refs map[uint32]bool
	if sc != nil {
		mark.seq = sc.Seq()
		refs = sc.ImageRefs()
	}
	if m, ok := s.tried[pane]; ok && m == mark {
		return false
	}
	var keys []imageKey
	for k, e := range s.ids {
		if k.pane == pane && e.gen == 0 && !refs[k.id] {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		s.tried[pane] = mark
		return false
	}
	slices.SortFunc(keys, func(a, b imageKey) int { return cmp.Compare(s.ids[a].outer, s.ids[b].outer) })
	for _, k := range keys {
		s.forget(k)
	}
	return true
}

// forget frees the image of k and lets its id go.
func (s *images) forget(k imageKey) {
	s.free(s.ids[k])
	delete(s.ids, k)
	if s.perPane[k.pane]--; s.perPane[k.pane] <= 0 {
		delete(s.perPane, k.pane)
	}
	delete(s.tried, k.pane)
}

// imageID is panes.ImageIDs of the model: an id is given only while the
// view shows the pane and images are on.
func (m *Model) imageID(pane string, id uint32) uint32 {
	if !m.imgs.on || m.imgs.closing {
		return 0
	}
	create := m.view == "showing" && !m.broken && m.panes.Screen(pane) != nil
	if e := m.imgs.outerID(imageKey{pane: pane, id: id}, create); e != nil {
		return e.outer
	}
	return 0
}

// syncGraphics turns the images on or off as the options and the colour
// profile now allow. On: the server is asked for every image, since those
// it sent before were dropped. Off: every image is freed outside. Either
// way every placeholder cell is drawn again.
func (m *Model) syncGraphics() {
	on := m.o.Graphics && m.colors.profile == 1<<24
	if on == m.imgs.on {
		return
	}
	if on {
		m.imgs.on = true
		m.fleet.Input(proto.Encode(proto.ImageResend{}))
	} else {
		m.imgs.freeAll()
		m.imgs.on = false
	}
	m.comp.full = true
}

// imageUpdate is an image message of the displayed target (fleet.Image).
// One that does not decode or check is an invalid frame (3.2.4): the
// server broke the protocol. One of a pane the client does not show yet
// is held until the state is read, as a frame is.
func (m *Model) imageUpdate(msg proto.Msg) tea.Cmd {
	if !m.imgs.on || m.imgs.closing || m.view != "showing" || m.broken {
		return nil
	}
	im, err := decodeImage(msg)
	if err != nil {
		return m.invalidFrame()
	}
	if m.imgs.resync {
		return nil
	}
	if len(m.imgs.held) > 0 || m.panes.Screen(im.key.pane) == nil {
		return m.holdImage(im)
	}
	m.applyImage(im)
	return nil
}

// decodeImage decodes and checks an image message.
func decodeImage(msg proto.Msg) (imageMsg, error) {
	switch msg.T {
	case proto.TypeImagePut:
		var q proto.ImagePut
		if err := msg.Decode(&q); err != nil {
			return imageMsg{}, err
		}
		if err := q.Check(); err != nil {
			return imageMsg{}, err
		}
		return imageMsg{key: imageKey{pane: q.Pane, id: q.ID}, put: &q}, nil
	case proto.TypeImagePlace:
		var q proto.ImagePlace
		if err := msg.Decode(&q); err != nil {
			return imageMsg{}, err
		}
		if err := q.Check(); err != nil {
			return imageMsg{}, err
		}
		return imageMsg{key: imageKey{pane: q.Pane, id: q.ID}, place: &q}, nil
	case proto.TypeImageDel:
		var q proto.ImageDel
		if err := msg.Decode(&q); err != nil {
			return imageMsg{}, err
		}
		if err := q.Check(); err != nil {
			return imageMsg{}, err
		}
		return imageMsg{key: imageKey{pane: q.Pane, id: q.ID}}, nil
	}
	return imageMsg{}, errNotImage
}

// errNotImage: an update of kind Image that carries another message.
var errNotImage = errors.New("not an image message")

// holdImage keeps an image message until the state is read. Past
// maxHeldImages messages or heldImageMax of data nothing more is held:
// what is held is dropped, and so is any message that follows, and since
// one of them may have been a delete, a placement or a chunk of an image
// of a pane that is shown, every image is freed and the server is asked
// for all of them again once the state was read (resync).
func (m *Model) holdImage(im imageMsg) tea.Cmd {
	n := 0
	if im.put != nil {
		n = len(im.put.Data)
	}
	if len(m.imgs.held) >= maxHeldImages || m.imgs.heldBytes+n > heldImageMax {
		m.imagesReset()
		m.imgs.resync = true
		return m.refreshState()
	}
	m.imgs.heldBytes += n
	m.imgs.held = append(m.imgs.held, heldImage{im: im, after: m.comp.refreshes})
	return m.refreshState()
}

// replayImages applies the held image messages after a state read, in
// order. One of a pane still not shown after a read that was asked for
// after it came is of a pane the view does not show: it is dropped. One
// that may still be shown waits, and every one after it. After a resync
// the server is asked for every image now: the panes the read shows take
// what it sends at once.
func (m *Model) replayImages(read int) tea.Cmd {
	if m.imgs.resync {
		m.imgs.resync = false
		m.fleet.Input(proto.Encode(proto.ImageResend{}))
		return nil
	}
	held := m.imgs.held
	m.imgs.held, m.imgs.heldBytes = nil, 0
	for i, h := range held {
		if m.panes.Screen(h.im.key.pane) != nil {
			m.applyImage(h.im)
			continue
		}
		if read > h.after {
			continue
		}
		for _, r := range held[i:] {
			m.imgs.held = append(m.imgs.held, r)
			if r.im.put != nil {
				m.imgs.heldBytes += len(r.im.put.Data)
			}
		}
		return m.refreshState()
	}
	return nil
}

// applyImage applies an image message of a displayed pane.
func (m *Model) applyImage(im imageMsg) {
	s := &m.imgs
	switch {
	case im.put != nil:
		s.put(im.key, im.put)
	case im.place != nil:
		s.place(im.key, im.place.Placements)
	default:
		if s.xfer != nil && s.xfer.key == im.key {
			s.xfer = nil
		}
		if e := s.ids[im.key]; e != nil {
			s.free(e)
			delete(s.tried, im.key.pane)
		}
	}
}

// put takes one chunk of image.put. The first (off 0) starts the image
// and drops a transfer not finished, which no rule of the wire lets come
// between; a chunk that does not follow on from the one before drops the
// transfer. A re-put of the gen the terminal has is read and dropped, and
// so is an image whose transmit does not fit pendingMax. Once the last
// chunk came the image is transmitted under its outer id, and its data
// let go.
func (s *images) put(key imageKey, q *proto.ImagePut) {
	if q.Off == 0 {
		x := &imageTransfer{key: key, head: *q}
		x.head.Data = nil
		e := s.ids[key]
		switch {
		case e != nil && e.gen == q.Gen:
			x.skip = true
		case s.pending()-s.xferSize()+transmitSize(q.Size) > s.pendingMax:
			x.skip = true
		default:
			x.data = make([]byte, 0, q.Size)
		}
		s.xfer = x
	}
	x := s.xfer
	if x == nil || x.key != key || q.Off != x.off || q.Gen != x.head.Gen || q.Size != x.head.Size ||
		q.Format != x.head.Format || q.Width != x.head.Width || q.Height != x.head.Height || q.Compressed != x.head.Compressed ||
		q.PNGSize != x.head.PNGSize {
		s.xfer = nil
		return
	}
	x.off += len(q.Data)
	if !x.skip {
		x.data = append(x.data, q.Data...)
	}
	if q.More {
		return
	}
	s.xfer = nil
	if !x.skip {
		s.transmit(x)
	}
}

// xferSize is what the transfer under way counts in pending: the size of
// its transmit, which is more than its data, so what the image takes
// queued was charged from its first chunk on.
func (s *images) xferSize() int64 {
	if s.xfer == nil || s.xfer.skip {
		return 0
	}
	return transmitSize(s.xfer.head.Size)
}

// transmit queues the transmit of a whole image under its outer id. A
// transmit or placements of that id still queued and not started are of
// data it replaces: they are dropped. The image has no placement until
// the image.place that follows.
func (s *images) transmit(x *imageTransfer) {
	e := s.outerID(x.key, true)
	if e == nil {
		return
	}
	s.cancel(e.outer)
	h := x.head
	data := graphics.Transmit(graphics.Info{ID: e.outer, Format: h.Format, Width: h.Width, Height: h.Height,
		Compressed: h.Compressed, PNGSize: h.PNGSize, Size: h.Size}, x.data)
	s.push(&rawItem{outer: e.outer, transmit: true, pieces: splitEscapes(data, rawMax)})
	e.gen, e.placed, e.placements = h.Gen, false, nil
}

// place queues the placements of an image whose transmit was queued,
// unless they are those sent already. Placements sent before are deleted
// first (a=d, d=i keeps the data), so the terminal holds these alone.
func (s *images) place(key imageKey, ps []proto.ImagePlacement) {
	e := s.ids[key]
	if e == nil || e.gen == 0 {
		return
	}
	if e.placed && slices.Equal(e.placements, ps) {
		return
	}
	var b []byte
	if e.placed && len(e.placements) > 0 {
		b = append(b, deletePlacements(e.outer)...)
	}
	for _, p := range ps {
		b = append(b, graphics.Place(e.outer, p.ID, p.Cols, p.Rows)...)
	}
	e.placed, e.placements = true, slices.Clone(ps)
	if len(b) > 0 {
		s.push(&rawItem{outer: e.outer, pieces: [][]byte{b}})
	}
}

// deletePlacements deletes every placement of the image id outside and
// keeps its data (a=d, d=i), quietly.
func deletePlacements(id uint32) []byte {
	b := append([]byte("\x1b_Ga=d,d=i,i="), strconv.FormatUint(uint64(id), 10)...)
	return append(b, ",q=2\x1b\\"...)
}

// free lets the image e go outside: what of it is queued and not started
// is dropped, and when the terminal may hold its data the free (a=d, d=I)
// is queued. The id stays the image's: the cells that name it still do,
// until reclaim finds none that does.
func (s *images) free(e *outerImage) {
	s.cancel(e.outer)
	if s.inTerm[e.outer] {
		delete(s.inTerm, e.outer)
		s.push(&rawItem{outer: e.outer, free: true, pieces: [][]byte{graphics.Delete(e.outer)}})
	}
	e.gen, e.placed, e.placements = 0, false, nil
}

// freePanes frees the images of every pane for which gone holds, and
// forgets their ids, in the order of the ids outside.
func (s *images) freePanes(gone func(pane string) bool) {
	var keys []imageKey
	for k := range s.ids {
		if gone(k.pane) {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b imageKey) int { return cmp.Compare(s.ids[a].outer, s.ids[b].outer) })
	for _, k := range keys {
		s.forget(k)
	}
	if s.xfer != nil && gone(s.xfer.key.pane) {
		s.xfer = nil
	}
}

// freeAll frees every image and forgets every id and every held message:
// the view's images are gone, and with them a resync due.
func (s *images) freeAll() {
	s.freePanes(func(string) bool { return true })
	s.xfer = nil
	s.held, s.heldBytes = nil, 0
	s.resync = false
	clear(s.tried)
}

// cancel drops the transmits and placements of outer that are queued and
// not started. A free stays: the terminal may hold an older image.
func (s *images) cancel(outer uint32) {
	// DeleteFunc zeroes the slots it vacates, so the backing array keeps
	// no item it dropped
	s.queue = slices.DeleteFunc(s.queue, func(it *rawItem) bool {
		if it.outer != outer || it.free || it.next > 0 {
			return false
		}
		s.queued -= it.size
		return true
	})
}

// push queues an item, charged whole until it leaves the queue.
func (s *images) push(it *rawItem) {
	for _, p := range it.pieces {
		it.size += int64(len(p))
	}
	s.queued += it.size
	s.queue = append(s.queue, it)
}

// splitEscapes cuts data, whole escapes one after the other, into pieces
// of at most max bytes that end where an escape ends; an escape longer
// than max is a piece of its own.
func splitEscapes(data []byte, max int) [][]byte {
	var out [][]byte
	for len(data) > 0 {
		n := 0
		for n < len(data) {
			end := bytes.Index(data[n:], []byte("\x1b\\"))
			if end < 0 {
				end = len(data) - n
			} else {
				end += 2
			}
			if n > 0 && n+end > max {
				break
			}
			n += end
		}
		out = append(out, data[:n:n])
		data = data[n:]
	}
	return out
}

// write is the Raw of the next pieces queued, at most rawMax bytes but at
// least one piece; nil while a Raw is on its way, before the alternate
// screen is up, or when nothing is queued. The data of a transmit may be
// in the terminal from its first piece on. An item whose last piece was
// written leaves the queue, its slot cleared, so neither the queue's
// backing array nor the count keeps its buffer.
func (s *images) write() tea.Cmd {
	if s.writing || !s.ready || len(s.queue) == 0 {
		return nil
	}
	var b []byte
	for len(s.queue) > 0 {
		it := s.queue[0]
		p := it.pieces[it.next]
		if len(b) > 0 && len(b)+len(p) > rawMax {
			break
		}
		if it.transmit {
			s.inTerm[it.outer] = true
		}
		b = append(b, p...)
		if it.next++; it.next == len(it.pieces) {
			s.queued -= it.size
			s.queue[0] = nil
			s.queue = s.queue[1:]
		}
	}
	if len(s.queue) == 0 {
		s.queue = nil
	}
	s.writing = true
	s.inflight = int64(len(b))
	return tea.Raw(imageOutput(b))
}

// written takes the echo of the last Raw of kitty commands: bubbletea has
// queued its bytes for the terminal. It returns the next write, or, when
// the program quits and nothing is left to write, the quit, quitDelay
// later. bubbletea writes what a Raw queued with its next frame, but as
// it quits it leaves the alternate screen first and writes the queue
// after (v2.1.1: stopRenderer, then restoreTerminalState): a quit at once
// would free the images on the main screen, not on the one that holds
// them.
func (s *images) written(h Hooks) tea.Cmd {
	s.writing = false
	s.inflight = 0
	if w := s.write(); w != nil {
		return w
	}
	if s.quitAfter {
		s.quitAfter = false
		return h.After(quitDelay, quitDue{})
	}
	return nil
}

// quit frees every image the terminal may hold before the program leaves
// the alternate screen: a terminal may keep that screen's images past it,
// and the next window's ids start at firstOuterID again. It returns
// tea.Quit when nothing is to be freed or waited for, else the write of
// the frees, and written ends the program once they are out. Before the
// screen is up only frees of images written before a resume can be
// queued; they go out once it is (Update takes screenUp while it quits).
func (s *images) quit() tea.Cmd {
	if s.closing {
		return nil
	}
	s.freeAll()
	s.closing = true
	if len(s.queue) == 0 && !s.writing {
		return tea.Quit
	}
	s.quitAfter = true
	return s.write()
}

// awaitScreen holds every write until the alternate screen is up: at the
// start, and after a resume, which enters it again with the first frame
// after it. It returns the command of Hooks.Screen that says so.
func (m *Model) awaitScreen() tea.Cmd {
	m.imgs.ready = false
	m.imgs.screenGen++
	return m.hk.Screen(screenUp{gen: m.imgs.screenGen})
}

// screenIsUp takes a screenUp: writes may go out, unless a resume since
// armed another.
func (s *images) screenIsUp(u screenUp) {
	if u.gen == s.screenGen {
		s.ready = true
	}
}

// resumed is the program back on the screen after a suspend: the
// alternate screen was left and is entered again with the next frame,
// and the terminal may have dropped its images with it. Writes wait for
// that frame (awaitScreen). The window keeps no image data, so it asks
// the server for every image again; their gens are forgotten, so the
// re-puts are transmitted, under the ids they had.
func (m *Model) resumed() tea.Cmd {
	cmd := m.awaitScreen()
	s := &m.imgs
	if !s.on || s.closing {
		return cmd
	}
	for _, e := range s.ids {
		e.gen, e.placed, e.placements = 0, false, nil
	}
	m.fleet.Input(proto.Encode(proto.ImageResend{}))
	return cmd
}

// imagesFollow frees the images of the panes the view no longer shows.
func (m *Model) imagesFollow() {
	m.imgs.freePanes(func(pane string) bool { return m.panes.Screen(pane) == nil })
}

// imagesReset frees every image of the view: it is stale, broken or gone,
// or another target is shown. Every placeholder cell is drawn again, blank
// until its image has a new id.
func (m *Model) imagesReset() {
	if len(m.imgs.ids) == 0 && m.imgs.xfer == nil && len(m.imgs.held) == 0 {
		return
	}
	m.imgs.freeAll()
	m.comp.full = true
}
