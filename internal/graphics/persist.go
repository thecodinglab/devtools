package graphics

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// The store of a pane across the live upgrade (internal/handover): the
// old server image writes every store with Marshal, the new one reads it
// with Unmarshal. The format is named Format; a reader of a version reads
// exactly that version.
//
// After the name and a newline come unsigned varints: the store's gen
// counter, the number of images, and for each image, least recently
// transmitted first, its id, its ticket in the budget (the order of
// transmits across every store of the server image, which Unmarshal
// keeps), DataGen, PlaceGen, format, width, height,
// compression (0 or 1), PNGSize (0 but for a compressed PNG that stated
// it), the length of its data and the data, the number
// of its placements and each placement's id, columns and rows. Nothing
// follows. A transmit still in chunks is not kept: its later chunks then
// continue nothing and keep nothing, since they carry no id. Whether the
// query is answered is not kept either: the server sets it again.

// Format is the name and version of the format of Marshal.
// Version 2 added PNGSize, version 3 the ticket; a build of an older
// version reads none of it, and loses the images of an upgrade, not the
// programs.
const Format = "kitty-images/3"

// marshalMax bounds the input of Unmarshal: the data of a full store,
// and per image its varints and those of its placements at
// binary.MaxVarintLen64 bytes each, about 34 MiB.
const marshalMax = len(Format) + 1 + 2*binary.MaxVarintLen64 + StoreMax +
	MaxImages*(11+3*MaxPlacements)*binary.MaxVarintLen64

// Marshal writes the store in Format.
func (s *Store) Marshal() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	imgs := make([]*image, 0, len(s.images))
	for _, img := range s.images {
		imgs = append(imgs, img)
	}
	slices.SortFunc(imgs, func(a, b *image) int {
		switch {
		case a.ticket < b.ticket:
			return -1
		case a.ticket > b.ticket:
			return 1
		}
		return 0
	})
	out := make([]byte, 0, len(Format)+1+int(s.bytes)+len(imgs)*16*binary.MaxVarintLen64)
	out = append(out, Format+"\n"...)
	out = binary.AppendUvarint(out, s.gen)
	out = binary.AppendUvarint(out, uint64(len(imgs)))
	for _, img := range imgs {
		for _, v := range []uint64{uint64(img.ID), img.ticket, img.DataGen, img.PlaceGen, uint64(img.Format), uint64(img.Width), uint64(img.Height), b2u(img.Compressed), uint64(img.PNGSize), uint64(len(img.data))} {
			out = binary.AppendUvarint(out, v)
		}
		out = append(out, img.data...)
		out = binary.AppendUvarint(out, uint64(len(img.Placements)))
		for _, p := range img.Placements {
			out = binary.AppendUvarint(out, uint64(p.ID))
			out = binary.AppendUvarint(out, uint64(p.Cols))
			out = binary.AppendUvarint(out, uint64(p.Rows))
		}
	}
	return out
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// errMarshal is every fault of Unmarshal's input, with its detail.
var errMarshal = errors.New("graphics: unmarshal")

// Unmarshal reads a store written by Marshal into a new store under the
// budget b (nil: a budget of its own). It refuses input of another
// format, longer than marshalMax, truncated or followed by more bytes,
// and any value past the bounds of a store: more than MaxImages images,
// an image of more than ImageMax bytes or a store of more than StoreMax,
// more than MaxPlacements placements or one of more than MaxPlacementCols
// by MaxPlacementRows cells, an id of 0 or twice, a format other
// than 24, 32 or 100, a side past MaxSide, a PNGSize past ImageMax or of
// an image that is not a compressed PNG, a gen past the store's counter,
// a ticket of 0 or not after the image before it, or a ticket b holds
// already (the stores of one payload share a budget, whose tickets never
// repeat). The images are reserved in b under their tickets, so the
// order of transmits across every store unmarshalled into b is that of
// the old server image, whatever order the stores are read in; an image
// b has no room for, or over b's limit, is evicted as it would have
// been, the oldest of any store first.
func Unmarshal(data []byte, b *Budget) (*Store, error) {
	return unmarshal(data, b, defaultLimits)
}

func unmarshal(data []byte, b *Budget, lim limits) (*Store, error) {
	if len(data) > marshalMax {
		return nil, fmt.Errorf("%w: %d bytes, more than %d", errMarshal, len(data), marshalMax)
	}
	head := Format + "\n"
	if len(data) < len(head) || string(data[:len(head)]) != head {
		return nil, fmt.Errorf("%w: not %s", errMarshal, Format)
	}
	r := reader{b: data[len(head):]}
	gen := r.uvarint(^uint64(0))
	n := int(r.uvarint(uint64(lim.images)))
	var imgs []*image
	seen := map[uint32]bool{}
	var total int64
	for range n {
		if r.err != nil {
			break
		}
		img := &image{}
		img.ID = uint32(r.uvarint(1<<32 - 1))
		img.ticket = r.uvarint(^uint64(0))
		img.DataGen = r.uvarint(gen)
		img.PlaceGen = r.uvarint(gen)
		img.Format = int(r.uvarint(FormatPNG))
		img.Width = uint32(r.uvarint(MaxSide))
		img.Height = uint32(r.uvarint(MaxSide))
		img.Compressed = r.uvarint(1) == 1
		img.PNGSize = uint32(r.uvarint(uint64(lim.image)))
		size := r.uvarint(uint64(lim.image))
		img.data = r.bytes(size)
		img.Size = len(img.data)
		np := int(r.uvarint(uint64(lim.placements)))
		for range np {
			if r.err != nil {
				break
			}
			p := Placement{ID: uint32(r.uvarint(1<<32 - 1)), Cols: uint32(r.uvarint(MaxPlacementCols)), Rows: uint32(r.uvarint(MaxPlacementRows))}
			img.Placements = append(img.Placements, p)
		}
		if r.err != nil {
			break
		}
		switch {
		case img.ID == 0 || seen[img.ID]:
			r.err = fmt.Errorf("%w: image id %d", errMarshal, img.ID)
		case img.ticket == 0 || len(imgs) > 0 && img.ticket <= imgs[len(imgs)-1].ticket:
			r.err = fmt.Errorf("%w: the ticket %d of image %d", errMarshal, img.ticket, img.ID)
		case img.Format != FormatRGB && img.Format != FormatRGBA && img.Format != FormatPNG:
			r.err = fmt.Errorf("%w: format %d", errMarshal, img.Format)
		case img.PNGSize != 0 && (img.Format != FormatPNG || !img.Compressed):
			r.err = fmt.Errorf("%w: a PNG size for image %d, not a compressed PNG", errMarshal, img.ID)
		}
		seen[img.ID] = true
		total += int64(len(img.data))
		if total > lim.store {
			r.err = fmt.Errorf("%w: more than %d bytes of data", errMarshal, lim.store)
		}
		imgs = append(imgs, img)
	}
	if r.err == nil && len(r.b) > 0 {
		r.err = fmt.Errorf("%w: %d bytes after the store", errMarshal, len(r.b))
	}
	if r.err != nil {
		return nil, r.err
	}
	s := newStore(b, lim)
	s.gen = gen
	for _, img := range imgs {
		if err := s.budget.restore(s, img.ID, int64(len(img.data)), img.ticket); err != nil {
			s.Close()
			return nil, fmt.Errorf("%w: image %d: %v", errMarshal, img.ID, err)
		}
		s.mu.Lock()
		if s.budget.held(img.ticket) {
			s.images[img.ID] = img
			s.bytes += int64(len(img.data))
		}
		s.mu.Unlock()
	}
	return s, nil
}

// reader reads the varints and bytes of Unmarshal; its first fault
// sticks, and every read after it gives 0.
type reader struct {
	b   []byte
	err error
}

// uvarint reads a varint of at most max.
func (r *reader) uvarint(max uint64) uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.err = fmt.Errorf("%w: truncated", errMarshal)
		return 0
	}
	if v > max {
		r.err = fmt.Errorf("%w: %d is more than %d", errMarshal, v, max)
		return 0
	}
	r.b = r.b[n:]
	return v
}

// bytes reads n bytes, a copy that does not keep the input.
func (r *reader) bytes(n uint64) []byte {
	if r.err != nil {
		return nil
	}
	if uint64(len(r.b)) < n {
		r.err = fmt.Errorf("%w: truncated", errMarshal)
		return nil
	}
	out := make([]byte, n)
	copy(out, r.b)
	r.b = r.b[n:]
	return out
}
