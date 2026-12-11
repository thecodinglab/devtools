package graphics

import (
	"bytes"
	"compress/zlib"
	"fmt"
	stdimage "image"
	"image/png"
	"io"
	"strings"
	"testing"
)

// apcs splits a run of kitty commands into their contents (Parse's
// input), failing on anything between them.
func apcs(t *testing.T, out []byte) []string {
	t.Helper()
	var cmds []string
	for len(out) > 0 {
		rest, ok := bytes.CutPrefix(out, []byte("\x1b_"))
		if !ok {
			t.Fatalf("%q does not start with an APC", out)
		}
		end := bytes.Index(rest, []byte("\x1b\\"))
		if end < 0 {
			t.Fatalf("an APC without its ST: %q", rest)
		}
		cmds = append(cmds, string(rest[:end]))
		out = rest[end+2:]
	}
	return cmds
}

func TestTransmitChunksCarryAtMost4096BytesOfBase64(t *testing.T) {
	data := pngOf(10000) // 13336 bytes of base64: four chunks
	info := Info{ID: 0x123456, Format: FormatPNG}
	cmds := apcs(t, Transmit(info, data))
	if len(cmds) != 4 {
		t.Fatalf("%d chunks, want 4", len(cmds))
	}
	var payload strings.Builder
	for i, c := range cmds {
		keys, p, _ := strings.Cut(c, ";")
		if len(p) > ChunkMax {
			t.Errorf("chunk %d carries %d bytes of base64", i, len(p))
		}
		payload.WriteString(p)
		switch {
		case i == 0:
			if keys != "Ga=t,f=100,i=1193046,q=2,m=1" {
				t.Errorf("the first chunk's keys are %q", keys)
			}
		case i < len(cmds)-1:
			if keys != "Gq=2,m=1" {
				t.Errorf("chunk %d's keys are %q", i, keys)
			}
		default:
			if keys != "Gq=2,m=0" {
				t.Errorf("the last chunk's keys are %q, want m=0", keys)
			}
		}
	}
	// The chunks go through a store as one transmit and give the data back.
	s := NewStore(nil)
	for i, c := range cmds {
		if r := do(s, c); r != "" {
			t.Fatalf("chunk %d was answered %q despite q=2", i, r)
		}
	}
	l := s.List()
	if len(l) != 1 || l[0].ID != info.ID {
		t.Fatalf("kept %+v", l)
	}
	if got, _ := s.Data(info.ID, l[0].DataGen); !bytes.Equal(got, data) {
		t.Fatal("the data came back changed")
	}

	// Data whose base64 fits one chunk is one escape without m; one of
	// format 24 states its size, and compressed data says so.
	one := apcs(t, Transmit(Info{ID: 9, Format: FormatRGB, Width: 2, Height: 1, Compressed: true}, []byte{1, 2, 3}))
	if len(one) != 1 || one[0] != "Ga=t,f=24,s=2,v=1,o=z,i=9,q=2;AQID" {
		t.Fatalf("one chunk: %q", one)
	}
	// Exactly ChunkMax bytes of base64 are still one escape.
	if n := len(apcs(t, Transmit(Info{ID: 9, Format: FormatPNG}, pngOf(ChunkMax/4*3)))); n != 1 {
		t.Fatalf("%d escapes for %d bytes of base64", n, ChunkMax)
	}
}

func TestPlaceDeleteAndQueryAreKittyCommands(t *testing.T) {
	for _, c := range []struct {
		got  []byte
		want string
	}{
		{Place(5, 0, 8, 4), "\x1b_Ga=p,U=1,i=5,c=8,r=4,q=2\x1b\\"},
		{Place(5, 3, 8, 4), "\x1b_Ga=p,U=1,i=5,p=3,c=8,r=4,q=2\x1b\\"},
		{Delete(5), "\x1b_Ga=d,d=I,i=5,q=2\x1b\\"},
		{Query(31), "\x1b_Ga=q,t=d,f=24,s=1,v=1,i=31;AAAA\x1b\\"},
	} {
		if string(c.got) != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	// Each parses, and a store carries it out.
	s := NewStore(nil)
	s.SetAnswer(true)
	if r := do(s, apcs(t, Query(31))[0]); r != okReply(31) {
		t.Fatalf("the query was answered %q", r)
	}
	do(s, apcs(t, Transmit(Info{ID: 5, Format: FormatRGB, Width: 1, Height: 1}, []byte{1, 2, 3}))[0])
	do(s, apcs(t, Place(5, 3, 8, 4))[0])
	if l := s.List(); len(l) != 1 || len(l[0].Placements) != 1 || l[0].Placements[0] != (Placement{ID: 3, Cols: 8, Rows: 4}) {
		t.Fatalf("kept %+v", l)
	}
	do(s, apcs(t, Delete(5))[0])
	if len(s.List()) != 0 {
		t.Fatal("the delete left the image")
	}
	if c := mustParse(t, apcs(t, Delete(1<<31))[0]); c.ID != 1<<31 || c.Delete != 'I' || c.Quiet != 2 {
		t.Fatalf("delete of a large id: %+v", c)
	}
}

// realPNG is a PNG file as image/png writes it: w by h pixels of a
// pattern that does not compress to nothing.
func realPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	m := stdimage.NewNRGBA(stdimage.Rect(0, 0, w, h))
	for i := range m.Pix {
		m.Pix[i] = byte(i*7 + i/13)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestACompressedPNGIsTransmittedAgainWithItsSizeOnceInflated(t *testing.T) {
	// A real PNG, compressed: kitty inflates exactly S bytes of it (100
	// KiB when S is absent), so a store keeps S, the handover carries it,
	// and the transmit to a terminal states it again.
	file := realPNG(t, 40, 30)
	if len(file) == 100<<10 {
		t.Fatal("the PNG is 100 KiB, which would not tell S from its absence")
	}
	z := deflate(file)
	s := NewStore(nil)
	if r := do(s, fmt.Sprintf("Ga=T,f=100,o=z,S=%d,i=7,U=1,c=4,r=2,q=1;%s", len(file), b64(z))); r != "" {
		t.Fatalf("reply %q", r)
	}
	r, err := Unmarshal(s.Marshal(), nil)
	if err != nil {
		t.Fatal(err)
	}
	in := r.List()[0]
	data, _ := r.Data(in.ID, in.DataGen)
	cmds := apcs(t, Transmit(in, data))
	first := mustParse(t, cmds[0])
	if !first.Has('S') || first.Size != uint32(len(file)) || first.Compression != CompressionZlib {
		t.Fatalf("the transmit %.60q does not state S=%d", cmds[0], len(file))
	}
	// What the terminal assembles inflates to exactly S bytes, the PNG.
	var got []byte
	for _, c := range cmds {
		got = append(got, mustParse(t, c).Payload...)
	}
	zr, err := zlib.NewReader(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	inflated, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(inflated, file) || len(inflated) != int(first.Size) {
		t.Fatalf("the transmit inflates to %d bytes (%v), want the %d of the PNG", len(inflated), err, len(file))
	}
	// A PNG that did not state S is sent without it, as kitty got it.
	do(s, "Ga=t,f=100,o=z,i=8;"+b64(z))
	for _, in := range s.List() {
		if in.ID == 8 {
			d, _ := s.Data(in.ID, in.DataGen)
			if c := mustParse(t, apcs(t, Transmit(in, d))[0]); c.Has('S') {
				t.Fatalf("a PNG without S is sent with S=%d", c.Size)
			}
		}
	}
}
