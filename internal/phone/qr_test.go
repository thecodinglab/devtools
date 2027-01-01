package phone

import (
	"bytes"
	"strings"
	"testing"
)

// readQR reads a code back by the rules of the standard, without the
// encoder's own state but the map of the patterns: the format information,
// the mask, the order of the bits and the blocks. Each block's syndromes
// are checked, so that a wrong table or a wrong polynomial shows.
func readQR(t *testing.T, c *qrCode) string {
	t.Helper()
	version := (c.size - 17) / 4
	format := 0
	for i, at := range [][2]int{{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8}, {7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8}} {
		if c.dark[at[1]][at[0]] {
			format |= 1 << i
		}
	}
	format ^= 0x5412
	if level := format >> 13; level != 0 {
		t.Fatalf("the level is %b, not M", level)
	}
	mask := format >> 10 & 7
	var all []byte
	acc, n := byte(0), 0
	c.walk(func(x, y int) {
		acc = acc << 1
		if c.dark[y][x] != qrMask(mask, x, y) {
			acc |= 1
		}
		if n++; n == 8 {
			all, acc, n = append(all, acc), 0, 0
		}
	})
	ec, blocks := qrM[version-1][0], qrM[version-1][1]
	short, long := len(all)/blocks-ec, len(all)%blocks
	parts := make([][]byte, blocks)
	next := func() byte { b := all[0]; all = all[1:]; return b }
	for i := range short + 1 {
		for k := range parts {
			if i < short || k >= blocks-long {
				parts[k] = append(parts[k], next())
			}
		}
	}
	for range ec {
		for k := range parts {
			parts[k] = append(parts[k], next())
		}
	}
	var data []byte
	for k, p := range parts {
		root := byte(1)
		for range ec {
			sum := byte(0)
			for _, b := range p {
				sum = gfMul(sum, root) ^ b
			}
			if sum != 0 {
				t.Fatalf("version %d: block %d has an error", version, k)
			}
			root = gfMul(root, 2)
		}
		data = append(data, p[:len(p)-ec]...)
	}
	bit := 0
	take := func(bits int) (v int) {
		for range bits {
			v = v<<1 | int(data[bit/8]>>(7-bit%8)&1)
			bit++
		}
		return v
	}
	if mode := take(4); mode != 4 {
		t.Fatalf("the mode is %b", mode)
	}
	length := 8
	if version >= 10 {
		length = 16
	}
	out := make([]byte, take(length))
	for i := range out {
		out[i] = byte(take(8))
	}
	return string(out)
}

func TestAQRCodeOfEachLengthReadsBack(t *testing.T) {
	seen := map[int]bool{}
	for n := 0; n <= 2331; n += 13 {
		text := strings.Repeat("devtools-pair-1.Zm9v_-", n/22+1)[:n]
		c, err := newQR(text)
		if err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if got := readQR(t, c); got != text {
			t.Fatalf("%d bytes came back as %q", n, got)
		}
		seen[c.size] = true
	}
	if len(seen) != 40 {
		t.Errorf("%d versions were drawn, want 40", len(seen))
	}
	if _, err := newQR(strings.Repeat("x", 2332)); err == nil {
		t.Error("a text beyond version 40 was taken")
	}
}

// TestTheErrorCorrectionIsTheStandards checks Reed-Solomon against the
// worked example of the standard (Annex I: "01234567", version 1-M).
func TestTheErrorCorrectionIsTheStandards(t *testing.T) {
	data := []byte{0x10, 0x20, 0x0c, 0x56, 0x61, 0x80, 0xec, 0x11, 0xec, 0x11, 0xec, 0x11, 0xec, 0x11, 0xec, 0x11}
	want := []byte{0xa5, 0x24, 0xd4, 0xc1, 0xed, 0x36, 0xc7, 0x87, 0x2c, 0x55}
	if got := rsRemainder(data, rsGenerator(10)); !bytes.Equal(got, want) {
		t.Errorf("the error correction is %x, want %x", got, want)
	}
}

func TestTheTextOfACodeHasItsSize(t *testing.T) {
	c, err := newQR("devtools-pair-1.x")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(c.Text(), "\n"), "\n")
	if len(lines) != c.Height() {
		t.Errorf("%d lines, want %d", len(lines), c.Height())
	}
	for _, l := range lines {
		l = strings.TrimSuffix(strings.TrimPrefix(l, "\x1b[38;5;16;48;5;231m"), "\x1b[0m")
		if n := len([]rune(l)); n != c.Width() {
			t.Errorf("a line of %d cells, want %d", n, c.Width())
		}
	}
}
