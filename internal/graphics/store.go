package graphics

import (
	"bytes"
	"compress/zlib"
	"io"
	"slices"
	"strconv"
	"sync"
)

// The bounds of a store. A store never holds more than StoreMax bytes of
// image data and MaxImages images, an image never more than ImageMax
// bytes (or its budget's limit, when smaller) or MaxPlacements
// placements, a placement never more than MaxPlacementCols by
// MaxPlacementRows cells, and a transmit in chunks collects at most as many bytes as
// an image holds before it is refused. Across every store under
// one Budget the data is at most BudgetMax, and the buffers of the
// transmits still in chunks are at most BudgetMax more.
const (
	ImageMax      = 32 << 20 // bytes of decoded data of one image
	StoreMax      = 32 << 20 // bytes of decoded data of one store
	MaxImages     = 1024     // images of one store
	MaxPlacements = 64       // virtual placements of one image
	// MaxPlacementCols and MaxPlacementRows bound the cells of a virtual
	// placement: the largest pane area (proto.MaxCols by MaxRows, which
	// this package cannot name), so no window ever shows more of one,
	// and the bounds image.place carries. A larger placement is refused
	// with EINVAL rather than kept and made smaller on its way to a
	// window, since the image scales to the cells of its placement and a
	// smaller one would show another part of it in every placeholder
	// cell.
	MaxPlacementCols = 1000
	MaxPlacementRows = 500
	// MaxSide bounds the width and the height in pixels a transmit of
	// format 24 or 32 states, as kitty does.
	MaxSide = 10000
)

// limits are the bounds of a store: the constants above, smaller in
// tests and the fuzzer.
type limits struct {
	image, store       int64
	images, placements int
}

var defaultLimits = limits{image: ImageMax, store: StoreMax, images: MaxImages, placements: MaxPlacements}

// The codes of kitty's error replies the store makes: names a program
// matches, never shown to a user. Each is followed by a colon and no
// message, which kitty's form allows.
const (
	codeOK       = "OK"
	codeInvalid  = "EINVAL"  // a malformed or refused command
	codeNotFound = "ENOENT"  // no image with the id
	codeTooBig   = "EFBIG"   // over the bound of one image
	codeNoData   = "ENODATA" // fewer bytes than the size states
	codeBadPNG   = "EBADPNG" // data of format 100 without a PNG signature
	codeNoMemory = "ENOMEM"  // the transmits in chunks of every store fill the budget
)

// pngSignature starts every PNG file.
var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// Placement is a virtual placement of an image: an area of Cols by Rows
// cells, shown wherever a program writes its placeholder cells. A size of
// 0 leaves that side to be worked out from the image's pixels and the
// cell size, which only the client knows. ID is the placement id the
// program gave (key p), 0 when none.
type Placement struct {
	ID         uint32
	Cols, Rows uint32
}

// Info describes one image of a store. DataGen changes whenever the data
// under ID changes, PlaceGen whenever its placements do; both are values
// of a counter of the store that never repeats while the store lives (the
// handover keeps it), so a gen names one state of the image.
type Info struct {
	ID            uint32
	DataGen       uint64
	PlaceGen      uint64
	Format        int
	Width, Height uint32 // in pixels, as transmitted; 0 when not stated (PNG)
	Compressed    bool
	Size          int // bytes of data as kept (still compressed when Compressed)
	// PNGSize is, for a compressed PNG only, the bytes of the PNG once
	// inflated as the program stated them (key S), at most ImageMax; 0
	// when it did not. Kitty inflates exactly that many bytes, 100 KiB
	// when it is not stated, so a transmit of the image to a terminal
	// states it again.
	PNGSize    uint32
	Placements []Placement
}

// image is one image the store keeps. data is never changed once kept: a
// new transmit under the same id makes a new image.
type image struct {
	Info
	data   []byte
	ticket uint64 // of the image's reservation in the budget
}

// pending is a transmit in chunks whose last chunk has not come: the keys
// of its first chunk (with the latest q a chunk gave), the data collected
// and the error decided so far. The buffer of data grows with the chunks
// that come, never ahead of them by more than it holds, and charged, its
// capacity, is held in the budget's bound of such buffers until the
// transmit ends (endPending, refuse, or its last chunk once kept).
type pending struct {
	start   Command
	data    []byte
	charged int64
	code    string
}

// Store keeps the images of one pane, as kitty would for the program in
// it, restricted to what Unicode placeholders need: images transmitted
// directly (t=d) and their virtual placements. It never opens a file or
// a shared memory object and never decodes an image.
//
// Store is safe for concurrent use. Apply and Handle are serialised by a
// lock of their own; the images are under another, which an eviction by
// the Budget takes alone, from whichever goroutine made the reservation
// that needed the room.
type Store struct {
	apply sync.Mutex // serialises Apply, Handle and Close

	mu       sync.Mutex
	budget   *Budget
	lim      limits
	images   map[uint32]*image
	bytes    int64 // the sum of len(data) of images
	gen      uint64
	pending  *pending
	answer   bool
	onChange func()
	closed   bool
}

// NewStore is an empty store under the budget b; nil is a budget of the
// store's own.
func NewStore(b *Budget) *Store { return newStore(b, defaultLimits) }

func newStore(b *Budget, lim limits) *Store {
	if b == nil {
		b = NewBudget()
	}
	return &Store{budget: b, lim: lim, images: map[uint32]*image{}}
}

// OnChange sets the function called after every visible change of the
// store: an image kept, replaced or removed, a placement made or
// removed, an eviction by the store's bounds or by the Budget. It is
// called with no lock of any store held, on the goroutine that made the
// change; an eviction by the Budget runs on the goroutine of the store
// whose transmit needed the room. f may read any store (List, Data) but
// must not call Apply, Handle or Close: the store whose command made the
// change is still inside it.
func (s *Store) OnChange(f func()) {
	s.mu.Lock()
	s.onChange = f
	s.mu.Unlock()
}

// SetAnswer sets whether the query (a=q) is answered: while it is off the
// query gets no reply at all, as from a terminal without kitty graphics. It
// reports whether that is a change.
func (s *Store) SetAnswer(on bool) (changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed = s.answer != on
	s.answer = on
	return changed
}

// imageMax is the bound of one image of the store: ImageMax (the store's
// limit), or the limit of its budget when that is smaller (NewBudgetOf),
// since a reservation past the budget's limit is never made. Every
// transmit, the data of one in chunks and the pixels or the inflated
// size it states are refused past it (EFBIG), before anything is evicted.
// The budget's limit never changes, so no lock is needed.
func (s *Store) imageMax() int64 { return min(s.lim.image, s.budget.max) }

// notify calls OnChange, without the store's lock.
func (s *Store) notify() {
	s.mu.Lock()
	f := s.onChange
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

// Handle parses the content of an APC string (Parse) and applies it. A
// command that does not parse aborts a pending transmit and is answered
// EINVAL when it named an image before its fault, unless quiet.
func (s *Store) Handle(content []byte) []byte {
	c, err := Parse(content)
	if err != nil {
		s.apply.Lock()
		defer s.apply.Unlock()
		s.mu.Lock()
		closed, answer := s.closed, s.answer
		s.endPending()
		s.mu.Unlock()
		// A closed store answers nothing, and a query (as far as it was
		// read) gets no reply while answers are off, malformed or not, as
		// from a terminal without kitty graphics.
		if closed || c.Action == ActionQuery && !answer {
			return nil
		}
		return reply(c, codeInvalid)
	}
	return s.Apply(c)
}

// Apply carries out the command c and returns its reply in kitty's form
// (ESC _ G keys ; OK or an error code ESC \), nil when there is none.
// Apply takes c.Payload: the caller does not change it afterwards.
//
//   - a=t and a=T keep an image (a=T with U=1 also makes a virtual
//     placement of c by r cells; a direct placement is not made). A
//     transmit with m=1 is continued by the next commands with a=t or
//     a=T and t=d, whose keys other than m and q are ignored, until one
//     with m=0; any other command aborts it. A chunk's q other than 0
//     holds for the rest of the transmit, as in kitty. An image is kept
//     and answered only when it has an id (i).
//   - a=p with U=1 makes a virtual placement; one with the id of an
//     existing placement of the image replaces it, and past MaxPlacements
//     the oldest placement goes. A virtual placement (a=p or a=T) of more
//     than MaxPlacementCols columns or MaxPlacementRows rows is refused
//     with EINVAL, and nothing of its command is kept. A direct placement (no U=1) changes
//     nothing and is answered as kitty would, OK when the image exists.
//   - a=d with d=i or I removes placements or images (no reply); other
//     kinds of delete change nothing, d=a and d=A among them, since kitty
//     never lets those touch a virtual placement (section "Unicode
//     placeholders" of its protocol).
//   - a=q is answered as a transmit would be, without keeping anything,
//     and only while SetAnswer is on.
//
// Only t=d is taken; f=24 and 32 need s and v and, uncompressed, at
// least s*v*3 or s*v*4 bytes; f=100 needs the PNG signature; image
// numbers (I) are refused. q=1 drops the OK replies, q=2 every reply.
func (s *Store) Apply(c Command) []byte {
	s.apply.Lock()
	defer s.apply.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if p := s.pending; p != nil && continues(c) {
		s.addChunk(p, c.Payload)
		// Kitty takes every chunk's q other than 0 into the command of
		// the transmit, which its reply follows.
		if c.Quiet != 0 {
			p.start.Quiet = c.Quiet
		}
		if c.More {
			s.mu.Unlock()
			return nil
		}
		s.pending = nil
		s.mu.Unlock()
		out := s.finish(p.start, p.data, p.code)
		// The buffer is let go of only now, once its data is reserved as
		// an image or dropped, so no moment leaves it uncounted.
		s.budget.unpend(p.charged)
		return out
	}
	s.endPending()
	switch c.Action {
	case ActionTransmit, ActionTransmitPlace:
		code := s.check(c)
		if c.More {
			start := c
			start.Payload = nil
			p := &pending{start: start, code: code}
			if c.ID == 0 && c.Number == 0 {
				// Nothing is kept of a transmit without an id, and it
				// gets no reply: its data is not collected.
				p.code = codeInvalid
			}
			s.addChunk(p, c.Payload)
			s.pending = p
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		if code == "" && int64(len(c.Payload)) > s.imageMax() {
			code = codeTooBig
		}
		return s.finish(c, c.Payload, code)
	case ActionPlace:
		out, changed := s.place(c)
		s.mu.Unlock()
		if changed {
			s.notify()
		}
		return out
	case ActionDelete:
		changed := s.remove(c)
		s.mu.Unlock()
		if changed {
			s.notify()
		}
		return nil
	case ActionQuery:
		answer := s.answer
		s.mu.Unlock()
		if !answer {
			return nil
		}
		code := s.check(c)
		if code == "" && int64(len(c.Payload)) > s.imageMax() {
			code = codeTooBig
		}
		if code == "" {
			_, code = checkData(c, c.Payload)
		}
		if code == "" {
			code = codeOK
		}
		return reply(c, code)
	}
	s.mu.Unlock()
	return nil
}

// continues reports whether c is a further chunk of a pending transmit:
// a transmit of the direct medium, whatever its other keys.
func continues(c Command) bool {
	return (c.Action == ActionTransmit || c.Action == ActionTransmitPlace) && c.Medium == MediumDirect
}

// addChunk adds the payload of a chunk to p: once the data would pass
// the bound of one image the transmit is refused (EFBIG), and nothing
// more is collected for it. The buffer grows only with data that came,
// to twice its size or what the chunk needs, within the bound of one
// image; each growth is charged to the budget's bound of such buffers
// first, and one that does not fit even at exactly what the chunk needs
// refuses the transmit (ENOMEM). Called with the store's lock.
func (s *Store) addChunk(p *pending, payload []byte) {
	if p.code != "" {
		return
	}
	n := int64(len(p.data)) + int64(len(payload))
	if n > s.imageMax() {
		s.refuse(p, codeTooBig)
		return
	}
	if n > int64(cap(p.data)) {
		grow := min(max(n, 2*int64(cap(p.data))), s.imageMax())
		if !s.budget.pend(grow - p.charged) {
			grow = n
			if !s.budget.pend(grow - p.charged) {
				s.refuse(p, codeNoMemory)
				return
			}
		}
		buf := make([]byte, len(p.data), grow)
		copy(buf, p.data)
		p.data, p.charged = buf, grow
	}
	p.data = append(p.data, payload...)
}

// refuse ends the collecting of p with code, letting its buffer go.
// Called with the store's lock.
func (s *Store) refuse(p *pending, code string) {
	s.budget.unpend(p.charged)
	p.code, p.data, p.charged = code, nil, 0
}

// endPending aborts the pending transmit, if any, letting its buffer go.
// Called with the store's lock.
func (s *Store) endPending() {
	if p := s.pending; p != nil {
		s.budget.unpend(p.charged)
		s.pending = nil
	}
}

// check is the error code of the keys of a transmit or query, "" when
// they are fine: no image number, the direct medium, a known format and
// compression, for formats 24 and 32 a size within MaxSide whose pixels
// fit the bound of one image (compressed or not, since a client inflates
// them), and for a compressed PNG a stated size once inflated (S) within
// that bound too.
func (s *Store) check(c Command) string {
	switch {
	case c.Number != 0, c.Medium != MediumDirect:
		return codeInvalid
	case c.Compression != 0 && c.Compression != CompressionZlib:
		return codeInvalid
	case c.Action == ActionTransmitPlace && c.Virtual && !placeable(c):
		return codeInvalid
	}
	switch c.Format {
	case FormatRGB, FormatRGBA:
		if c.Width == 0 || c.Height == 0 || c.Width > MaxSide || c.Height > MaxSide {
			return codeInvalid
		}
		if int64(c.Width)*int64(c.Height)*int64(bytesPerPixel(c.Format)) > s.imageMax() {
			return codeTooBig
		}
	case FormatPNG:
		if c.Width > MaxSide || c.Height > MaxSide {
			return codeInvalid
		}
		if c.Compression == CompressionZlib && int64(c.Size) > s.imageMax() {
			return codeTooBig
		}
	default:
		return codeInvalid
	}
	return ""
}

// placeable reports whether the placement of c is within
// MaxPlacementCols by MaxPlacementRows cells.
func placeable(c Command) bool {
	return c.Cols <= MaxPlacementCols && c.Rows <= MaxPlacementRows
}

func bytesPerPixel(format int) int {
	if format == FormatRGB {
		return 3
	}
	return 4
}

// checkData checks the data of a transmit whose keys passed check, and
// returns it as kept: data of format 24 or 32 that is not compressed is
// cut to its s*v pixels, and needs that many bytes; data of format 100
// needs the PNG signature, read from the inflated stream when compressed
// (eight bytes of it, never more). A cut slice keeps the capacity of
// data, so finish sees what it would hold on to and copies it.
func checkData(c Command, data []byte) ([]byte, string) {
	if len(data) == 0 {
		return nil, codeNoData
	}
	if c.Format == FormatPNG {
		head := data
		if c.Compression == CompressionZlib {
			head = make([]byte, len(pngSignature))
			zr, err := zlib.NewReader(bytes.NewReader(data))
			if err != nil {
				return nil, codeBadPNG
			}
			n, _ := io.ReadFull(zr, head)
			head = head[:n]
		}
		if !bytes.HasPrefix(head, pngSignature) {
			return nil, codeBadPNG
		}
		return data, ""
	}
	if c.Compression == CompressionZlib {
		return data, ""
	}
	need := int(c.Width) * int(c.Height) * bytesPerPixel(c.Format)
	if len(data) < need {
		return nil, codeNoData
	}
	return data[:need], ""
}

// finish ends a transmit: with code "" and an id, the data is checked
// and kept. It is called without the store's lock.
func (s *Store) finish(c Command, data []byte, code string) []byte {
	if c.ID == 0 && c.Number == 0 {
		return nil
	}
	if code == "" {
		data, code = checkData(c, data)
	}
	if code != "" {
		return reply(c, code)
	}
	// Keep no more memory than the bytes accounted for: data cut from a
	// larger buffer, or a buffer of chunks grown past its end, is copied.
	if cap(data) > len(data)+len(data)/4 {
		data = bytes.Clone(data)
	}
	s.insert(c, data)
	return reply(c, codeOK)
}

// insert keeps data as the image c.ID, replacing one under that id,
// after making room within the store's bounds and reserving its size in
// the budget. Called without the store's lock.
func (s *Store) insert(c Command, data []byte) {
	size := int64(len(data))
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	changed := false
	if old := s.images[c.ID]; old != nil {
		s.drop(old)
		changed = true
	}
	for len(s.images) > 0 && (len(s.images) >= s.lim.images || s.bytes+size > s.lim.store) {
		s.drop(s.oldest())
		changed = true
	}
	s.mu.Unlock()
	ticket := s.budget.reserve(s, c.ID, size)
	s.mu.Lock()
	if s.closed || !s.budget.held(ticket) {
		s.budget.release(ticket)
		s.mu.Unlock()
		if changed {
			s.notify()
		}
		return
	}
	s.gen++
	img := &image{Info: Info{
		ID: c.ID, DataGen: s.gen, PlaceGen: s.gen, Format: c.Format,
		Width: c.Width, Height: c.Height, Compressed: c.Compression == CompressionZlib, Size: len(data),
	}, data: data, ticket: ticket}
	if c.Format == FormatPNG && c.Compression == CompressionZlib {
		img.PNGSize = c.Size
	}
	if c.Action == ActionTransmitPlace && c.Virtual {
		img.Placements = []Placement{{ID: c.Placement, Cols: c.Cols, Rows: c.Rows}}
	}
	s.images[c.ID] = img
	s.bytes += size
	s.mu.Unlock()
	s.notify()
}

// oldest is the least recently transmitted image of the store; the store
// holds at least one. Called with the store's lock.
func (s *Store) oldest() *image {
	var o *image
	for _, img := range s.images {
		if o == nil || img.ticket < o.ticket {
			o = img
		}
	}
	return o
}

// drop removes img and lets its reservation go. Called with the store's
// lock.
func (s *Store) drop(img *image) {
	delete(s.images, img.ID)
	s.bytes -= int64(len(img.data))
	s.budget.release(img.ticket)
}

// evict removes the image id whose reservation ticket the budget let go,
// unless the image under id is another one by now, and reports whether
// it removed one. It does not notify: the budget calls notify once its
// count and every store agree again. Called without the store's lock.
func (s *Store) evict(id uint32, ticket uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	img := s.images[id]
	if img == nil || img.ticket != ticket {
		return false
	}
	delete(s.images, id)
	s.bytes -= int64(len(img.data))
	return true
}

// place carries out a=p. Called with the store's lock.
func (s *Store) place(c Command) (out []byte, changed bool) {
	if c.Number != 0 {
		return reply(c, codeInvalid), false
	}
	if c.ID == 0 {
		return nil, false
	}
	img := s.images[c.ID]
	if img == nil {
		return reply(c, codeNotFound), false
	}
	if !c.Virtual {
		return reply(c, codeOK), false
	}
	if !placeable(c) {
		return reply(c, codeInvalid), false
	}
	ps := img.Placements
	if c.Placement != 0 {
		ps = slices.DeleteFunc(slices.Clone(ps), func(p Placement) bool { return p.ID == c.Placement })
	} else {
		ps = slices.Clone(ps)
	}
	ps = append(ps, Placement{ID: c.Placement, Cols: c.Cols, Rows: c.Rows})
	if len(ps) > s.lim.placements {
		ps = ps[len(ps)-s.lim.placements:]
	}
	s.setPlacements(img, ps)
	return reply(c, codeOK), true
}

// setPlacements gives img the placements ps, a slice of its own, and a
// new PlaceGen. Called with the store's lock.
func (s *Store) setPlacements(img *image, ps []Placement) {
	s.gen++
	img.Placements, img.PlaceGen = ps, s.gen
}

// remove carries out a=d: d=i removes the placements of image i (only
// placement p when given), d=I that and the image itself (with p, the
// image only once its last placement went). Every other kind changes
// nothing. Kitty's d=a and d=A, the screen clears, skip virtual
// placements, and d=A frees only an image whose last placement it
// removed, so neither touches what a store keeps: a program may clear
// the screen and draw the placeholder cells of an image again. Called
// with the store's lock.
func (s *Store) remove(c Command) (changed bool) {
	switch c.Delete {
	case 'i', 'I':
		img := s.images[c.ID]
		if c.ID == 0 || img == nil {
			return false
		}
		if c.Placement != 0 {
			ps := slices.DeleteFunc(slices.Clone(img.Placements), func(p Placement) bool { return p.ID == c.Placement })
			if len(ps) != len(img.Placements) {
				s.setPlacements(img, ps)
				changed = true
			}
			if c.Delete == 'I' && len(ps) == 0 {
				s.drop(img)
				changed = true
			}
			return changed
		}
		if c.Delete == 'I' {
			s.drop(img)
			return true
		}
		if len(img.Placements) > 0 {
			s.setPlacements(img, nil)
			return true
		}
	}
	return changed
}

// reply is kitty's reply to c with code: "OK" or an error code, which
// q=1 and q=2 drop as kitty does. It names the image by i (and I when
// given, so a refused image number is answered), and the placement by p
// when given. A command with neither i nor I gets no reply.
func reply(c Command, code string) []byte {
	if c.ID == 0 && c.Number == 0 || c.Quiet >= 2 || code == codeOK && c.Quiet >= 1 {
		return nil
	}
	b := []byte("\x1b_G")
	sep := false
	key := func(k string, v uint32) {
		if sep {
			b = append(b, ',')
		}
		b = append(append(b, k...), '=')
		b = strconv.AppendUint(b, uint64(v), 10)
		sep = true
	}
	if c.ID != 0 {
		key("i", c.ID)
	}
	if c.Number != 0 {
		key("I", c.Number)
	}
	if c.Placement != 0 {
		key("p", c.Placement)
	}
	b = append(append(b, ';'), code...)
	if code != codeOK {
		b = append(b, ':')
	}
	return append(b, "\x1b\\"...)
}

// List describes every image of the store, by id.
func (s *Store) List() []Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Info, 0, len(s.images))
	for _, img := range s.images {
		in := img.Info
		in.Placements = slices.Clone(img.Placements)
		out = append(out, in)
	}
	slices.SortFunc(out, func(a, b Info) int { return cmpUint32(a.ID, b.ID) })
	return out
}

func cmpUint32(a, b uint32) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Data is the data of the image id as it was at DataGen gen, which the
// caller only reads; false when the image is gone or has other data now.
func (s *Store) Data(id uint32, gen uint64) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img := s.images[id]
	if img == nil || img.DataGen != gen {
		return nil, false
	}
	return img.data, true
}

// Close drops every image and lets its reservation go; the store takes
// no command after it. OnChange is not called.
func (s *Store) Close() {
	s.apply.Lock()
	defer s.apply.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, img := range s.images {
		s.drop(img)
	}
	s.endPending()
	s.closed = true
}

// held is what the store holds now: its images, the bytes of their data,
// and the bytes of a pending transmit (for the tests of the bounds).
func (s *Store) held() (images int, data, pendingData int64, placements int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, img := range s.images {
		placements = max(placements, len(img.Placements))
	}
	if s.pending != nil {
		pendingData = int64(len(s.pending.data))
	}
	return len(s.images), s.bytes, pendingData, placements
}
