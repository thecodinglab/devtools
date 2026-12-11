package graphics

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// filledStore is a store with images of every format, placements, a
// replaced image and a removed one, so its gens are spread.
func filledStore(t *testing.T, b *Budget) *Store {
	t.Helper()
	s := NewStore(b)
	for _, cmd := range []string{
		"Ga=T,f=24,s=2,v=1,i=1,U=1,c=4,r=2;" + b64(pixels(2, 1)),
		"Ga=t,f=32,s=1,v=1,i=2;AAECAw==",
		"Ga=t,f=100,i=3;" + b64(pngData),
		"Ga=t,f=24,s=9,v=9,o=z,i=4;" + b64([]byte("zlib")),
		"Ga=t,f=100,o=z,S=12345,i=6;" + b64(deflate(pngData)),
		"Ga=p,U=1,i=3,p=7,c=1,r=1",
		"Ga=p,U=1,i=3,c=2,r=2",
		"Ga=t,f=24,s=1,v=1,i=1;AAAA",
		"Ga=T,f=24,s=1,v=1,i=5;AAAA",
		"Ga=d,d=I,i=5",
	} {
		if r := do(s, cmd); strings.Contains(r, "E") {
			t.Fatalf("%s: %q", cmd, r)
		}
	}
	return s
}

func TestAStoreSurvivesMarshalAndUnmarshal(t *testing.T) {
	b := NewBudget()
	s := filledStore(t, b)
	data := s.Marshal()
	if !bytes.HasPrefix(data, []byte("kitty-images/3\n")) {
		t.Fatalf("the format is not named: %q", data[:20])
	}
	b2 := NewBudget()
	r, err := Unmarshal(data, b2)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.List(), s.List(); !reflect.DeepEqual(got, want) {
		t.Fatalf("came back as %+v\nwant %+v", got, want)
	}
	if l := r.List(); l[len(l)-1].ID != 6 || l[len(l)-1].PNGSize != 12345 {
		t.Fatalf("the size of a compressed PNG came back as %+v", l[len(l)-1])
	}
	for _, in := range s.List() {
		d1, _ := s.Data(in.ID, in.DataGen)
		d2, ok := r.Data(in.ID, in.DataGen)
		if !ok || !bytes.Equal(d1, d2) {
			t.Fatalf("the data of %d came back as %v", in.ID, d2)
		}
	}
	if !bytes.Equal(r.Marshal(), data) {
		t.Fatal("the store read back writes other bytes")
	}
	if b2.Used() != b.Used() {
		t.Fatalf("the new budget holds %d bytes, the old one %d", b2.Used(), b.Used())
	}
	// The gen counter goes on past every gen handed out, and the order
	// of transmits is kept: the oldest image is still the first evicted.
	do(r, "Ga=t,f=24,s=1,v=1,i=9;AAAA")
	var newest Info
	for _, in := range r.List() {
		if in.ID == 9 {
			newest = in
		}
	}
	for _, in := range s.List() {
		if newest.DataGen <= in.DataGen || newest.DataGen <= in.PlaceGen {
			t.Fatalf("a gen repeats after the handover: %+v against %+v", newest, in)
		}
	}
	small := newBudget(b.Used())
	r2, err := Unmarshal(data, small)
	if err != nil {
		t.Fatal(err)
	}
	do(r2, "Ga=t,f=24,s=1,v=1,i=9;AAAA")
	ids := ""
	for _, in := range r2.List() {
		ids += fmt.Sprint(in.ID, " ")
	}
	// Transmitted in the order 2, 3, 4, 1, 6 (1 again after 4): 2 goes.
	if ids != "1 3 4 6 9 " {
		t.Fatalf("after the handover the budget evicted to %q", ids)
	}
	// An empty store survives too.
	e, err := Unmarshal(NewStore(nil).Marshal(), nil)
	if err != nil || len(e.List()) != 0 {
		t.Fatalf("an empty store: %+v, %v", e, err)
	}
}

func TestUnmarshalRefusesTruncatedOrOversizedInput(t *testing.T) {
	data := filledStore(t, nil).Marshal()
	for n := range len(data) {
		if _, err := Unmarshal(data[:n], nil); err == nil {
			t.Fatalf("the first %d of %d bytes were taken", n, len(data))
		}
	}
	if _, err := Unmarshal(append(bytes.Clone(data), 0), nil); err == nil {
		t.Fatal("a byte after the store was taken")
	}
	if _, err := Unmarshal(bytes.Replace(data, []byte("/3\n"), []byte("/2\n"), 1), nil); err == nil {
		t.Fatal("another version was taken")
	}
	if _, err := Unmarshal(make([]byte, marshalMax+1), nil); err == nil {
		t.Fatal("input over the bound was taken")
	}

	// head is the format and a gen counter of 100.
	head := func() []byte { return binary.AppendUvarint([]byte(Format+"\n"), 100) }
	// imageOf is one image, compressed or not and with a PNG size or 0,
	// under the ticket id; image is one not compressed.
	imageOf := func(b []byte, id, dataGen, format, w, h, compressed, pngSize, size uint64, np uint64) []byte {
		for _, v := range []uint64{id, id, dataGen, dataGen, format, w, h, compressed, pngSize, size} {
			b = binary.AppendUvarint(b, v)
		}
		b = append(b, make([]byte, size)...)
		b = binary.AppendUvarint(b, np)
		for range np {
			b = append(b, 1, 1, 1)
		}
		return b
	}
	image := func(b []byte, id, dataGen, format, w, h, size uint64, np uint64) []byte {
		return imageOf(b, id, dataGen, format, w, h, 0, 0, size, np)
	}
	// placed is one image with a placement of cols by rows cells.
	placed := func(cols, rows uint64) []byte {
		b := image(binary.AppendUvarint(head(), 1), 1, 1, 100, 0, 0, 1, 0)
		b = binary.AppendUvarint(b[:len(b)-1], 1)
		for _, v := range []uint64{0, cols, rows} {
			b = binary.AppendUvarint(b, v)
		}
		return b
	}
	if _, err := Unmarshal(placed(MaxPlacementCols, MaxPlacementRows), nil); err != nil {
		t.Fatalf("a placement at the bounds: %v", err)
	}
	for name, in := range map[string][]byte{
		"a placement too wide":               placed(MaxPlacementCols+1, 1),
		"a placement too tall":               placed(1, MaxPlacementRows+1),
		"too many images":                    binary.AppendUvarint(head(), MaxImages+1),
		"an image over the bound":            image(binary.AppendUvarint(head(), 1), 1, 1, 100, 0, 0, ImageMax+1, 0),
		"a store over the bound":             image(image(binary.AppendUvarint(head(), 2), 1, 1, 100, 0, 0, ImageMax, 0), 2, 1, 100, 0, 0, 1, 0),
		"too many placements":                image(binary.AppendUvarint(head(), 1), 1, 1, 100, 0, 0, 1, MaxPlacements+1),
		"an id of 0":                         image(binary.AppendUvarint(head(), 1), 0, 1, 100, 0, 0, 1, 0),
		"an id twice":                        image(image(binary.AppendUvarint(head(), 2), 1, 1, 100, 0, 0, 1, 0), 1, 1, 100, 0, 0, 1, 0),
		"a format of 7":                      image(binary.AppendUvarint(head(), 1), 1, 1, 7, 0, 0, 1, 0),
		"a side past the bound":              image(binary.AppendUvarint(head(), 1), 1, 1, 24, MaxSide+1, 1, 1, 0),
		"a gen past the counter":             image(binary.AppendUvarint(head(), 1), 1, 101, 100, 0, 0, 1, 0),
		"a PNG size past the bound":          imageOf(binary.AppendUvarint(head(), 1), 1, 1, 100, 0, 0, 1, ImageMax+1, 1, 0),
		"a PNG size of a PNG not compressed": imageOf(binary.AppendUvarint(head(), 1), 1, 1, 100, 0, 0, 0, 5, 1, 0),
		"a PNG size of compressed pixels":    imageOf(binary.AppendUvarint(head(), 1), 1, 1, 24, 1, 1, 1, 5, 1, 0),
		"tickets out of order":               image(image(binary.AppendUvarint(head(), 2), 2, 1, 100, 0, 0, 1, 0), 1, 1, 100, 0, 0, 1, 0),
		"a varint of 11 bytes":               append(head(), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01),
	} {
		if _, err := Unmarshal(in, nil); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	// The same shapes within the bounds are taken.
	ok := image(image(binary.AppendUvarint(head(), 3), 1, 1, 100, 0, 0, ImageMax-2, MaxPlacements), 2, 100, 24, MaxSide, 1, 1, 0)
	ok = imageOf(ok, 3, 100, 100, 0, 0, 1, ImageMax, 1, 0)
	if _, err := Unmarshal(ok, nil); err != nil {
		t.Fatalf("a store at its bounds: %v", err)
	}
}

func TestUnmarshalKeepsTheOrderOfTransmitsAcrossStoresWhateverOrderItReadsThem(t *testing.T) {
	// Under a budget of 1000, the store "late" (read first, as the pane of
	// the lower id is adopted first) transmitted after "early". Read in
	// either order, the first transmit after the upgrade evicts early's
	// image, as it would have before.
	for _, lateFirst := range []bool{true, false} {
		old := newBudget(1000)
		early, late := NewStore(old), NewStore(old)
		early.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 1, Payload: pngOf(400)})
		late.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 2, Payload: pngOf(400)})
		b := newBudget(1000)
		var e, l *Store
		var err error
		if lateFirst {
			l, err = Unmarshal(late.Marshal(), b)
			if err == nil {
				e, err = Unmarshal(early.Marshal(), b)
			}
		} else {
			e, err = Unmarshal(early.Marshal(), b)
			if err == nil {
				l, err = Unmarshal(late.Marshal(), b)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		NewStore(b).Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 3, Payload: pngOf(400)})
		if len(e.List()) != 0 || len(l.List()) != 1 {
			t.Errorf("read late first %v: the first eviction left early %+v and late %+v, want early's image gone",
				lateFirst, e.List(), l.List())
		}
		if b.Used() != 800 {
			t.Errorf("the budget holds %d bytes, want 800", b.Used())
		}
	}

	// The tickets of one budget never repeat: a store read twice into one
	// budget fails the second time and gives back what it reserved.
	old := NewBudget()
	s := filledStore(t, old)
	b := NewBudget()
	restored, err := Unmarshal(s.Marshal(), b)
	if err != nil {
		t.Fatal(err)
	}
	var last uint64
	for _, img := range restored.images {
		last = max(last, img.ticket)
	}
	used := b.Used()
	if _, err := Unmarshal(s.Marshal(), b); err == nil {
		t.Fatal("the same tickets were reserved twice")
	}
	if b.Used() != used {
		t.Errorf("a refused store left %d bytes in the budget, want %d", b.Used(), used)
	}
	// Tickets handed out afterwards come after every restored one.
	n := NewStore(b)
	n.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 9, Payload: pngOf(10)})
	if n.images[9].ticket <= last {
		t.Errorf("a transmit after the upgrade has ticket %d, not after the restored %d", n.images[9].ticket, last)
	}
}

func TestABudgetSmallerThanAnImageRefusesItAndEvictsNothing(t *testing.T) {
	// Under a budget of 1000 an image of 1500 bytes is over the bound of
	// one image: refused, in one command, in chunks and as pixels, and
	// the image kept before it stays.
	b := NewBudgetOf(1000)
	s := NewStore(b)
	if r := s.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 1, Payload: pngOf(400)}); string(r) != okReply(1) {
		t.Fatalf("reply %q", r)
	}
	if r := s.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 2, Payload: pngOf(1500)}); string(r) != errReply(2, "EFBIG") {
		t.Errorf("an image over the budget in one command was answered %q", r)
	}
	s.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 3, More: true, Payload: pngOf(800)})
	if r := s.Apply(Command{Action: 't', Medium: 'd', Payload: make([]byte, 700)}); string(r) != errReply(3, "EFBIG") {
		t.Errorf("an image over the budget in chunks was answered %q", r)
	}
	if r := s.Apply(Command{Action: 't', Medium: 'd', Format: 32, Width: 20, Height: 20, ID: 4, Payload: make([]byte, 1600)}); string(r) != errReply(4, "EFBIG") {
		t.Errorf("pixels over the budget were answered %q", r)
	}
	if l := s.List(); len(l) != 1 || l[0].ID != 1 || b.Used() != 400 {
		t.Fatalf("the store keeps %+v and the budget counts %d, want image 1 and 400", l, b.Used())
	}

	// A store of a larger budget read into the smaller one keeps what
	// fits: the image over its limit is dropped and evicts nothing.
	big := NewStore(nil)
	big.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 5, Payload: pngOf(300)})
	big.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 6, Payload: pngOf(1500)})
	r, err := Unmarshal(big.Marshal(), NewBudgetOf(1000))
	if err != nil {
		t.Fatal(err)
	}
	if l := r.List(); len(l) != 1 || l[0].ID != 5 || r.budget.Used() != 300 {
		t.Errorf("read into a budget of 1000 the store keeps %+v, the budget counts %d", l, r.budget.Used())
	}
}
