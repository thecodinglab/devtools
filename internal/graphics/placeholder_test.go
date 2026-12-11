package graphics

import (
	"testing"

	"github.com/charmbracelet/x/ansi/kitty"
)

// cellText is a placeholder with the diacritics of the numbers ds.
func cellText(ds ...int) string {
	r := []rune{PlaceholderRune}
	for _, d := range ds {
		r = append(r, kitty.Diacritic(d))
	}
	return string(r)
}

func TestPlaceholderCellsDecodeAndEncodeRoundTrip(t *testing.T) {
	if MaxPlaceholder != 297 {
		t.Fatalf("kitty's table has %d diacritics, want 297", MaxPlaceholder)
	}
	for _, c := range []struct {
		id       uint32
		row, col int
	}{{1, 0, 0}, {0x123456, 3, 7}, {0xffffff, MaxPlaceholder - 1, MaxPlaceholder - 1}, {255, 10, 0}} {
		text, ok := EncodeCell(c.id, c.row, c.col)
		if !ok {
			t.Fatalf("%+v does not encode", c)
		}
		got, ok := DecodeCell(text, c.id, Cell{}, false)
		if !ok || got != (Cell{ID: c.id, Row: c.row, Col: c.col}) {
			t.Fatalf("%+v came back as %+v, %v", c, got, ok)
		}
	}
	for _, c := range []struct {
		id       uint32
		row, col int
	}{{0, 0, 0}, {1 << 24, 0, 0}, {1, -1, 0}, {1, 0, MaxPlaceholder}, {1, MaxPlaceholder, 0}} {
		if _, ok := EncodeCell(c.id, c.row, c.col); ok {
			t.Errorf("%+v encodes", c)
		}
	}

	// The third diacritic is the id's high byte, with a 24-bit
	// foreground and with one of 256 colours alike.
	for _, c := range []struct {
		fg   uint32
		high int
		want uint32
	}{{0x00ff00, 2, 0x0200ff00}, {7, 1, 0x01000007}, {200, 255, 0xff0000c8}, {0, 3, 0x03000000}} {
		got, ok := DecodeCell(cellText(4, 5, c.high), c.fg, Cell{}, false)
		if !ok || got != (Cell{ID: c.want, Row: 4, Col: 5}) {
			t.Errorf("fg %#x with high %d: %+v, %v", c.fg, c.high, got, ok)
		}
	}
	// Bits of the foreground past 24 are not the id's.
	if got, _ := DecodeCell(cellText(0, 0), 0x7f000009, Cell{}, false); got.ID != 9 {
		t.Fatalf("id %#x", got.ID)
	}

	// Not placeholders: other text, unknown or too many diacritics, a
	// high byte past 255, and an id of 0.
	for name, text := range map[string]string{
		"empty":              "",
		"text":               "a",
		"after a letter":     "a" + cellText(0, 0)[4:],
		"an unknown mark":    cellText(0) + "́",
		"four diacritics":    cellText(0, 0, 0, 0),
		"a high byte of 256": cellText(0, 0, 256),
		"something after":    cellText(0, 0) + "x",
	} {
		if c, ok := DecodeCell(text, 5, Cell{}, false); ok {
			t.Errorf("%s (%q) decoded as %+v", name, text, c)
		}
	}
	if c, ok := DecodeCell(cellText(1, 1), 0, Cell{}, false); ok {
		t.Errorf("an id of 0 decoded as %+v", c)
	}
}

func TestOmittedDiacriticsAreInferredFromTheLeftNeighbour(t *testing.T) {
	// A row as a program writes it: the first cell with every diacritic,
	// the next ones with fewer or none.
	const fg = 0x0a0b0c
	row := []struct {
		text string
		fg   uint32
		want Cell
	}{
		{cellText(2, 4, 1), fg, Cell{ID: 0x010a0b0c, Row: 2, Col: 4}},
		{cellText(), fg, Cell{ID: 0x010a0b0c, Row: 2, Col: 5}},     // all from the left
		{cellText(2), fg, Cell{ID: 0x010a0b0c, Row: 2, Col: 6}},    // the row given, the same
		{cellText(2, 7), fg, Cell{ID: 0x010a0b0c, Row: 2, Col: 7}}, // the column that follows: the high byte
		{cellText(2, 9), fg, Cell{ID: 0x000a0b0c, Row: 2, Col: 9}}, // a gap: no high byte
		{cellText(3), fg, Cell{ID: 0x000a0b0c, Row: 3, Col: 0}},    // another row: column 0
		{cellText(), 0x111111, Cell{ID: 0x111111, Row: 0, Col: 0}}, // another image: nothing inferred
		{cellText(), 0x111111, Cell{ID: 0x111111, Row: 0, Col: 1}}, // and from it again
		{cellText(0, 2, 4), 0x111111, Cell{ID: 0x04111111, Row: 0, Col: 2}},
		{cellText(), 0x111111, Cell{ID: 0x04111111, Row: 0, Col: 3}},
	}
	var left Cell
	leftOK := false
	for i, c := range row {
		got, ok := DecodeCell(c.text, c.fg, left, leftOK)
		if !ok || got != c.want {
			t.Fatalf("cell %d: %+v, %v; want %+v", i, got, ok, c.want)
		}
		left, leftOK = got, ok
	}
	// Without a left neighbour (the row's first cell, or one after a cell
	// that is not a placeholder) nothing is inferred.
	if got, _ := DecodeCell(cellText(), fg, Cell{ID: fg, Row: 5, Col: 5}, false); got != (Cell{ID: fg}) {
		t.Fatalf("without a neighbour: %+v", got)
	}
}
