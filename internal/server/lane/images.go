package lane

import (
	"slices"

	"devtools/internal/pane"
	"devtools/internal/proto"
)

// The pane images of a connection that claims proto.CapGraphics
// (Options.Graphics). Each displayed pane keeps what this connection was
// sent of its images (imageState): for every image the window holds, the
// gen of its data and of its placements, and the image whose chunks are
// going out. Run compares it with the Source's images and sends what
// differs, one message per pass and only when no frame is due:
//
//   - image.del for an image the window holds that the Source has no
//     more; a transfer whose image went or got other data meanwhile ends
//     with image.del too, which the window takes as aborting it;
//   - the next chunk of the transfer under way, at most
//     proto.MaxImageChunk of data, so a frame waits behind one chunk at
//     most and every message stays far below proto.MaxMessage;
//   - the first chunk of an image whose data the window does not hold,
//     in the order of the ids, and image.place once its last chunk went;
//     that placement is the pane's next message, before Run turns to
//     another pane.
//
// Image messages never enter the control queue: like frames they are
// built by Run and written by it, never queued, so neither the queue's
// limit (ControlMax) nor its order is touched, and a stalled peer ends
// Run by the stall timeout as it does for frames. At most one transfer is
// under way on a connection: Run goes on with it before it starts
// another. Between transfers Run takes the panes whose images may have
// changed in turn, in the order of their ids from the one after the pane
// it served last (imageDue), so a pane whose program replaces its image
// faster than the connection carries it never keeps another pane's
// images from going out.
//
// The state belongs to the pane, not to the slot: Show hands it to the
// new slot of a pane that stays displayed, so nothing is sent twice, and
// a pane that is shown anew starts empty, so everything is sent. Resend
// keeps the ids but forgets the gens (forgetGens): every image is sent
// again, one the Source lacks is deleted and a transfer under way ends
// with image.del. Resend must keep the ids because the window may still
// read messages Run wrote before the window asked: an image that arrives
// after the window dropped its images is held there again, and only the
// id kept here lets a later delete of it reach the window.
// ImagesReplaced, and Show with a new Source under a pane's id, delete
// every image the window holds of the pane before anything else of it is
// sent (replaced): the new Source's store counts its gens anew, so its
// image 1 at gen 1 may be other pixels than the old one's image 1 at gen
// 1, which the window would take for an image it holds. It is guarded by
// Lane.mu; Run changes it in its commit, under the lock, before it writes
// the message, and only while the slot is still displayed and nothing
// else changed the state since Run looked (ver).

// ImageSource is the image side of a Source, read by type assertion, so
// a Source without images (a fake of the tests) need not implement it.
// *pane.Pane satisfies it. Both are called by Run without the lane's
// lock, like Snapshot.
type ImageSource interface {
	// Images describes the images the pane keeps, sorted by id.
	Images() []pane.ImageInfo
	// ImageData is the data of image id at its data gen, which the
	// caller only reads; false when the image is gone or has other data.
	ImageData(id uint32, gen uint64) ([]byte, bool)
}

// imageState is what one connection was sent of one pane's images.
type imageState struct {
	have map[uint32]held // complete images the window holds, by id
	xfer *transfer       // the image whose chunks go out, nil for none
	// follow is the image whose last chunk just went, 0 for none: Run
	// sends its placement next, before it turns to another pane. It is
	// not part of ver: it only orders what Run sends.
	follow uint32
	ver    uint64 // changes with every change of the state
}

// held is one image the window holds: the gen of its data and of its
// placements as sent, 0 when they are to be sent again (no gen is 0).
// replaced: its data is of a Source that is gone; it is deleted before
// the image of the new Source under its id is sent.
type held struct {
	data, place uint64
	replaced    bool
}

// transfer is an image whose first chunks went out: the window holds
// off bytes of the data of gen.
type transfer struct {
	id  uint32
	gen uint64
	off int
}

func newImageState() *imageState {
	return &imageState{have: map[uint32]held{}}
}

// forgetGens keeps the ids the window holds but none of their gens: the
// window dropped its images (Resend). Every image is sent again, and one
// the Source lacks is deleted; a transfer under way ends with image.del.
func (st *imageState) forgetGens() {
	for id := range st.have {
		st.have[id] = held{}
	}
	if st.xfer != nil {
		st.xfer.gen = 0
	}
	st.follow = 0
	st.ver++
}

// step kinds: what Run sends next for a pane.
const (
	stepNone = iota
	stepDel
	stepChunk
	stepPlace
)

// step is the next image message of a pane: its kind, the image (for a
// chunk and a placement as the Source described it) and, for a chunk, the
// offset of its data.
type step struct {
	kind int
	id   uint32
	info pane.ImageInfo
	off  int
}

// replaced is forgetGens for a Source that replaced the one whose images
// the window holds: every image the window holds of the pane is deleted
// before the new Source's images are sent, since their gens may repeat
// the old ones' with other data, and a transfer under way ends with
// image.del.
func (st *imageState) replaced() {
	for id := range st.have {
		st.have[id] = held{replaced: true}
	}
	if st.xfer != nil {
		st.xfer.gen = 0
	}
	st.follow = 0
	st.ver++
}

// next is the next message the window needs to hold infos (sorted by id,
// as Images returns them), stepNone when it holds them. A transfer under
// way goes on, or ends with a delete when its image went or got other
// data; then images the window holds that infos lack, or of a Source that
// was replaced, are deleted; then the first image whose data differs is
// started, and the first whose placements differ is placed. l.mu is held.
func (st *imageState) next(infos []pane.ImageInfo) step {
	if x := st.xfer; x != nil {
		in, ok := findInfo(infos, x.id)
		if !ok || in.DataGen != x.gen {
			return step{kind: stepDel, id: x.id}
		}
		return step{kind: stepChunk, id: x.id, info: in, off: x.off}
	}
	gone := uint32(0)
	for id, h := range st.have {
		if _, ok := findInfo(infos, id); (!ok || h.replaced) && (gone == 0 || id < gone) {
			gone = id
		}
	}
	if gone != 0 {
		return step{kind: stepDel, id: gone}
	}
	for _, in := range infos {
		h, ok := st.have[in.ID]
		switch {
		case !ok || h.data != in.DataGen:
			return step{kind: stepChunk, id: in.ID, info: in}
		case h.place != in.PlaceGen:
			return step{kind: stepPlace, id: in.ID, info: in}
		}
	}
	return step{}
}

// placeOf is the placement of the image id when the window holds its
// data as infos describe it and not its placements as they are now,
// stepNone otherwise. l.mu is held.
func (st *imageState) placeOf(infos []pane.ImageInfo, id uint32) step {
	in, ok := findInfo(infos, id)
	h, held := st.have[id]
	if !ok || !held || h.data != in.DataGen || h.place == in.PlaceGen {
		return step{}
	}
	return step{kind: stepPlace, id: id, info: in}
}

// findInfo finds the image id in infos, which are sorted by id.
func findInfo(infos []pane.ImageInfo, id uint32) (pane.ImageInfo, bool) {
	i, ok := slices.BinarySearchFunc(infos, id, func(in pane.ImageInfo, id uint32) int {
		switch {
		case in.ID < id:
			return -1
		case in.ID > id:
			return 1
		}
		return 0
	})
	if !ok {
		return pane.ImageInfo{}, false
	}
	return infos[i], true
}

// apply records that the message of s went out, n bytes of data for a
// chunk. l.mu is held.
func (st *imageState) apply(s step, n int) {
	st.follow = 0
	switch s.kind {
	case stepDel:
		delete(st.have, s.id)
		if st.xfer != nil && st.xfer.id == s.id {
			st.xfer = nil
		}
	case stepChunk:
		if end := s.off + n; end < s.info.Size {
			st.xfer = &transfer{id: s.id, gen: s.info.DataGen, off: end}
		} else {
			// The image is complete; it has no placement until image.place.
			st.xfer = nil
			st.have[s.id] = held{data: s.info.DataGen}
			st.follow = s.id
		}
	case stepPlace:
		h := st.have[s.id]
		h.place = s.info.PlaceGen
		st.have[s.id] = h
	}
	st.ver++
}

// message encodes the message of s for pane; data is the image's whole
// data for a chunk. The chunk is the next proto.MaxImageChunk bytes from
// s.off on; n is how many.
func (s step) message(paneID string, data []byte) (m proto.Msg, n int) {
	switch s.kind {
	case stepDel:
		return proto.Encode(proto.ImageDel{Pane: paneID, ID: s.id}), 0
	case stepPlace:
		ps := s.info.Placements
		if len(ps) > proto.MaxImagePlacements {
			ps = ps[len(ps)-proto.MaxImagePlacements:]
		}
		out := make([]proto.ImagePlacement, 0, len(ps))
		for _, p := range ps {
			// A store refuses a placement larger than the largest pane
			// area (graphics.MaxPlacementCols and Rows, the bounds of the
			// wire), so none is left out here. Were one to come, it is
			// left out rather than made smaller: a smaller placement
			// scales the image to other cells, so each placeholder cell
			// would show another part of it.
			if p.Cols > proto.MaxCols || p.Rows > proto.MaxRows {
				continue
			}
			out = append(out, proto.ImagePlacement{ID: p.ID, Cols: int(p.Cols), Rows: int(p.Rows)})
		}
		return proto.Encode(proto.ImagePlace{Pane: paneID, ID: s.id, Placements: out}), 0
	}
	end := min(s.off+proto.MaxImageChunk, len(data))
	in := s.info
	return proto.Encode(proto.ImagePut{
		Pane: paneID, ID: in.ID, Gen: in.DataGen, Format: in.Format,
		Width: in.Width, Height: in.Height, Compressed: in.Compressed, PNGSize: in.PNGSize,
		Size: len(data), Off: s.off, Data: data[s.off:end], More: end < len(data),
	}), end - s.off
}

// imageDue returns the displayed pane whose images Run looks at next, nil
// for none, the version of its state and, when Run is to send only the
// placement of an image whose last chunk just went, that image (follow):
//
//  1. the pane with a transfer under way, which goes on;
//  2. else a pane whose image was just completed, for that image's
//     placement only; its mark stays, since it may need more;
//  3. else the first pane whose images may have changed in the order of
//     the ids from the one after the pane last chosen so (l.imgLast) on,
//     around to that pane itself, so every pane gets its turn between two
//     transfers of another.
//
// The mark of the pane of 1 and 3 is cleared. l.mu is held.
func (l *Lane) imageDue() (s *slot, ver uint64, follow uint32) {
	if !l.o.Graphics {
		return nil, 0, 0
	}
	for _, id := range l.order {
		if s := l.slots[id]; s.img.xfer != nil {
			s.imgDirty = false
			return s, s.img.ver, 0
		}
	}
	for _, id := range l.order {
		if s := l.slots[id]; s.img.follow != 0 {
			follow, s.img.follow = s.img.follow, 0
			return s, s.img.ver, follow
		}
	}
	n := len(l.order)
	start, _ := slices.BinarySearch(l.order, l.imgLast)
	if start < n && l.order[start] == l.imgLast {
		start++
	}
	for i := range n {
		if s := l.slots[l.order[(start+i)%n]]; s.imgDirty {
			s.imgDirty = false
			l.imgLast = s.pane
			return s, s.img.ver, 0
		}
	}
	return nil, 0, 0
}

// sendImage sends the next image message of the displayed pane s, if it
// needs one, or with follow only the placement of that image, if it needs
// one; ver is the version of its state when Run chose it. The Source is
// read without the lock. Whatever changed the state meanwhile (Resend,
// ImagesReplaced, another Show) makes Run look again rather than send
// what may be stale. done is true when the lane was closed.
func (r *runner) sendImage(s *slot, ver uint64, follow uint32) (done bool, err error) {
	l := r.l
	src, ok := s.src.(ImageSource)
	if !ok {
		return false, nil
	}
	infos := src.Images()
	l.mu.Lock()
	if !l.current(s, ver) {
		l.again(s)
		l.mu.Unlock()
		return false, nil
	}
	var st step
	if follow != 0 {
		st = s.img.placeOf(infos, follow)
	} else {
		st = s.img.next(infos)
	}
	l.mu.Unlock()
	if st.kind == stepNone {
		return false, nil
	}
	var data []byte
	if st.kind == stepChunk {
		d, ok := src.ImageData(st.id, st.info.DataGen)
		switch {
		case ok && len(d) == st.info.Size:
			data = d
		case st.off > 0:
			// The image went, or has other data, after a chunk of it went:
			// the transfer ends with a delete.
			st = step{kind: stepDel, id: st.id}
		default:
			// It changed after Images described it: look again.
			l.mu.Lock()
			l.again(s)
			l.mu.Unlock()
			return false, nil
		}
	}
	m, n := st.message(s.pane, data)
	b, err := frame(m)
	if err != nil {
		return true, err
	}
	return r.commitImage(s, ver, st, n, b)
}

// current reports whether the pane of s is still displayed with the
// image state of s, unchanged since ver. A Show that kept the pane
// replaced its slot but handed the state on, so what Run built for the
// old slot is still what the window needs; a new Source under the id
// changed the state (replaced). l.mu is held.
func (l *Lane) current(s *slot, ver uint64) bool {
	cur := l.slots[s.pane]
	return cur != nil && cur.img == s.img && s.img.ver == ver
}

// again marks the pane of s to be looked at once more, when it is still
// displayed. l.mu is held.
func (l *Lane) again(s *slot) {
	if cur := l.slots[s.pane]; cur != nil {
		cur.imgDirty = true
	}
}

// commitImage writes the framed image message b of step st (n bytes of
// data) for s, unless its pane is no longer displayed or its state
// changed since ver (current). Control messages queued meanwhile are
// written first, so an image message of a pane that a Show took off
// never follows the Show's message (W4).
func (r *runner) commitImage(s *slot, ver uint64, st step, n int, b []byte) (done bool, err error) {
	l := r.l
	for {
		l.mu.Lock()
		if l.broken != nil {
			err := l.broken
			l.mu.Unlock()
			return true, err
		}
		if !l.current(s, ver) {
			l.again(s)
			l.mu.Unlock()
			return false, nil
		}
		if len(l.ctrl) > 0 {
			l.mu.Unlock()
			if done, err := r.flushControl(); done || err != nil {
				return done, err
			}
			continue
		}
		if l.closed {
			l.mu.Unlock()
			return true, nil
		}
		s.img.apply(st, n)
		l.slots[s.pane].imgDirty = true // there may be more to send
		l.mu.Unlock()
		break
	}
	if err := r.write(b); err != nil {
		return true, r.ended(err)
	}
	return false, nil
}

// Resend makes every displayed pane send all its images again, as to a
// new connection: the window dropped them (image.resend). The ids sent
// before stay known (forgetGens), since messages written before the
// window asked may still bring an image back to it: an image the pane no
// longer has is deleted, and a transfer under way ends with image.del
// before its image starts again. Nothing happens without
// Options.Graphics.
func (l *Lane) Resend() {
	l.mu.Lock()
	if l.o.Graphics {
		for _, s := range l.slots {
			s.img.forgetGens()
			s.imgDirty = true
		}
	}
	l.mu.Unlock()
	l.signal()
}

// ImagesReplaced says that the Source of a displayed pane has other
// images now, whose gens may repeat ones sent before (a new pane object
// under the same id): every image the window holds of it is deleted, and
// the new images are sent (replaced). A pane that is not displayed is
// ignored.
func (l *Lane) ImagesReplaced(paneID string) {
	l.mu.Lock()
	if s := l.slots[paneID]; s != nil && s.img != nil {
		s.img.replaced()
		s.imgDirty = true
	}
	l.mu.Unlock()
	l.signal()
}
