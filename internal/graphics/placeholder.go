package graphics

import (
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi/kitty"
)

// The cells of kitty's Unicode placeholders. A cell of a virtual
// placement is U+10EEEE followed by up to three combining diacritics: the
// first names the cell's row in the image, the second its column, the
// third the most significant byte of the image id. The low 24 bits of the
// id are the cell's foreground: a 24-bit colour 0xRRGGBB, or the index of
// one of 256 colours (ids below 256). The placement id would be the
// underline colour, which devtools does not carry.

// PlaceholderRune is the character of every placeholder cell.
const PlaceholderRune = kitty.Placeholder

// MaxPlaceholder is the number of diacritics, so the most rows and columns
// a placeholder names explicitly (297 in kitty's table).
var MaxPlaceholder = countDiacritics()

// diacriticIndex is the number of each diacritic in kitty's table.
var diacriticIndex = indexDiacritics()

// countDiacritics counts the diacritics kitty.Diacritic knows: past the
// last it returns the first again.
func countDiacritics() int {
	n := 1
	for kitty.Diacritic(n) != kitty.Diacritic(0) {
		n++
	}
	return n
}

func indexDiacritics() map[rune]int {
	m := make(map[rune]int, MaxPlaceholder)
	for i := range MaxPlaceholder {
		m[kitty.Diacritic(i)] = i
	}
	return m
}

// Cell is the place a placeholder cell stands for: the image id and the
// row and column of the image's cells.
type Cell struct {
	ID       uint32
	Row, Col int
}

// DecodeCell reads the placeholder cell of text and fg, the low 24 bits
// of the image id its foreground carries (the 0xRRGGBB of a 24-bit
// colour, or the index of one of 256). left is the cell to its left in
// the same row when that one decoded (leftOK), so omitted diacritics are
// inferred from it as kitty does:
//
//   - no diacritic: the left neighbour's row, its column plus one and its
//     id's high byte, when it shows the same image (same low 24 bits);
//     row 0 and column 0 otherwise.
//   - the row alone: the left neighbour's column plus one and high byte
//     when it shows the same image in the same row; column 0 otherwise.
//   - row and column: the left neighbour's high byte when it shows the
//     same image in the same row at the column before.
//
// It is false when text is not U+10EEEE followed by at most three
// diacritics of kitty's table, when the third names a byte above 255, or
// when the id comes out as 0, which names no image.
func DecodeCell(text string, fg uint32, left Cell, leftOK bool) (Cell, bool) {
	r, n := utf8.DecodeRuneInString(text)
	if r != PlaceholderRune {
		return Cell{}, false
	}
	text = text[n:]
	var d [3]int
	count := 0
	for text != "" {
		r, n := utf8.DecodeRuneInString(text)
		i, ok := diacriticIndex[r]
		if !ok || count == len(d) {
			return Cell{}, false
		}
		d[count] = i
		count++
		text = text[n:]
	}
	fg &= 0xffffff
	same := leftOK && left.ID&0xffffff == fg
	var c Cell
	var high uint32
	switch count {
	case 0:
		if same {
			c.Row, c.Col, high = left.Row, left.Col+1, left.ID>>24
		}
	case 1:
		c.Row = d[0]
		if same && left.Row == c.Row {
			c.Col, high = left.Col+1, left.ID>>24
		}
	case 2:
		c.Row, c.Col = d[0], d[1]
		if same && left.Row == c.Row && left.Col+1 == c.Col {
			high = left.ID >> 24
		}
	case 3:
		if d[2] > 0xff {
			return Cell{}, false
		}
		c.Row, c.Col, high = d[0], d[1], uint32(d[2])
	}
	c.ID = high<<24 | fg
	if c.ID == 0 {
		return Cell{}, false
	}
	return c, true
}

// EncodeCell is the text of the placeholder cell at row and column of the
// image id, with both diacritics explicit; its foreground is id as a
// 24-bit colour. It is false when id is 0 or needs more than 24 bits, or
// row or column is outside 0 to MaxPlaceholder-1.
func EncodeCell(id uint32, row, col int) (string, bool) {
	if id == 0 || id > 0xffffff || row < 0 || col < 0 || row >= MaxPlaceholder || col >= MaxPlaceholder {
		return "", false
	}
	return string([]rune{PlaceholderRune, kitty.Diacritic(row), kitty.Diacritic(col)}), true
}
