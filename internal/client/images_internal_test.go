package client

import (
	"bytes"
	"testing"

	"devtools/internal/graphics"
	"devtools/internal/proto"
)

func TestTransmitSizeBoundsWhatTransmitMakesOfAnImage(t *testing.T) {
	widest := graphics.Info{ID: lastOuterID, Format: graphics.FormatPNG, Width: 1<<32 - 1, Height: 1<<32 - 1,
		Compressed: true, PNGSize: 1<<32 - 1}
	for _, size := range []int{0, 1, 2, 3, 3071, 3072, 3073, 4096, 1 << 20, 3<<20 + 1, proto.MaxImage} {
		info := widest
		info.Size = size
		got := int64(len(graphics.Transmit(info, bytes.Repeat([]byte{0xa5}, size))))
		if bound := transmitSize(size); got > bound {
			t.Errorf("an image of %d bytes is transmitted in %d bytes, more than its bound %d", size, got, bound)
		}
	}
}

// TestAWrittenItemLeavesNothingBehindInTheQueue: the pieces of a
// transmit share its buffer, so the item is charged whole until its last
// piece is written, and then neither the count nor any slot of the
// queue's backing array keeps it.
func TestAWrittenItemLeavesNothingBehindInTheQueue(t *testing.T) {
	s := newImages()
	s.ready = true
	data := graphics.Transmit(graphics.Info{ID: firstOuterID, Format: graphics.FormatPNG, Size: 3 << 20},
		bytes.Repeat([]byte{1}, 3<<20))
	s.push(&rawItem{outer: firstOuterID, transmit: true, pieces: splitEscapes(data, rawMax)})
	s.push(&rawItem{outer: firstOuterID, pieces: [][]byte{graphics.Place(firstOuterID, 0, 3, 2)}})
	backing := s.queue[:cap(s.queue)]
	want := int64(len(data) + len(graphics.Place(firstOuterID, 0, 3, 2)))
	if s.queued != want {
		t.Fatalf("queued %d, want %d", s.queued, want)
	}
	if s.write() == nil {
		t.Fatal("nothing was written")
	}
	if s.queued != want {
		t.Errorf("queued %d after the first piece, want the transmit still charged whole: %d", s.queued, want)
	}
	for s.writing {
		s.written(Hooks{})
	}
	if s.queued != 0 || s.inflight != 0 || len(s.queue) != 0 {
		t.Fatalf("queued %d, in flight %d, %d items after everything was written; want none", s.queued, s.inflight, len(s.queue))
	}
	for i, it := range backing {
		if it != nil {
			t.Errorf("slot %d of the queue's backing array still holds an item of %d bytes", i, it.size)
		}
	}
}

func TestNothingIsWrittenBeforeTheScreenIsUp(t *testing.T) {
	s := newImages()
	s.push(&rawItem{outer: firstOuterID, free: true, pieces: [][]byte{graphics.Delete(firstOuterID)}})
	if s.write() != nil {
		t.Fatal("a Raw before the alternate screen is up")
	}
	s.screenGen = 2
	s.screenIsUp(screenUp{gen: 1})
	if s.write() != nil {
		t.Fatal("a Raw after the screenUp of a start a resume replaced")
	}
	s.screenIsUp(screenUp{gen: 2})
	if s.write() == nil {
		t.Fatal("nothing written once the screen is up")
	}
}
