package phone

import (
	"errors"
	"strings"
)

// A QR code (ISO/IEC 18004) for the terminal, in the one form devtools
// pair needs: the bytes of a text, error correction M, the smallest
// version that holds them, and the mask with the lowest penalty.

// errQR: the text is longer than a QR code holds.
var errQR = errors.New("the text is too long for a QR code")

// qrM is, for each version from 1, the error correction bytes of each
// block and the number of blocks at level M.
var qrM = [40][2]int{
	{10, 1}, {16, 1}, {26, 1}, {18, 2}, {24, 2}, {16, 4}, {18, 4}, {22, 4}, {22, 5}, {26, 5},
	{30, 5}, {22, 8}, {22, 9}, {24, 9}, {24, 10}, {28, 10}, {28, 11}, {26, 13}, {26, 14}, {26, 16},
	{26, 17}, {28, 17}, {28, 18}, {28, 20}, {28, 21}, {28, 23}, {28, 25}, {28, 26}, {28, 28}, {28, 29},
	{28, 31}, {28, 33}, {28, 35}, {28, 37}, {28, 38}, {28, 40}, {28, 43}, {28, 45}, {28, 47}, {28, 49},
}

// qrModules is how many modules of a version are left for the bytes, once
// the patterns and the two kinds of information are drawn.
func qrModules(version int) int {
	n := (16*version+128)*version + 64
	if version >= 2 {
		a := version/7 + 2
		n -= (25*a-10)*a - 55
		if version >= 7 {
			n -= 36
		}
	}
	return n
}

// qrCode is the matrix: dark[y][x].
type qrCode struct {
	size  int
	dark  [][]bool
	fixed [][]bool // modules of a pattern, which no byte and no mask touches
}

// newQR encodes text.
func newQR(text string) (*qrCode, error) {
	for version := 1; version <= 40; version++ {
		length := 1
		if version >= 10 {
			length = 2
		}
		ec, blocks := qrM[version-1][0], qrM[version-1][1]
		capacity := qrModules(version)/8 - ec*blocks
		// Four bits of the mode, the length, the bytes.
		if (4+8*length+8*len(text)+7)/8 > capacity {
			continue
		}
		return qrOf(version, qrInterleave(qrData(text, length, capacity), ec, blocks, qrModules(version)/8)), nil
	}
	return nil, errQR
}

// qrData is the text as the data bytes of a code: the mode "bytes", the
// length, the text, and the padding.
func qrData(text string, length, capacity int) []byte {
	var out []byte
	acc, n := 0, 0
	put := func(v, bits int) {
		for i := bits - 1; i >= 0; i-- {
			if acc, n = acc<<1|v>>i&1, n+1; n == 8 {
				out, acc, n = append(out, byte(acc)), 0, 0
			}
		}
	}
	put(0b0100, 4)
	put(len(text), 8*length)
	for i := range len(text) {
		put(int(text[i]), 8)
	}
	// The end is four zeros, and more up to a whole byte. The mode's four
	// bits leave room for them whenever the text fits.
	put(0, 4)
	for pad := byte(0xec); len(out) < capacity; pad ^= 0xec ^ 0x11 {
		out = append(out, pad)
	}
	return out
}

// qrInterleave splits the data into blocks, the longer ones last, adds the
// error correction of each, and takes a byte of each block in turn.
func qrInterleave(data []byte, ec, blocks, total int) []byte {
	short, long := total/blocks-ec, total%blocks
	gen := rsGenerator(ec)
	parts, checks := make([][]byte, blocks), make([][]byte, blocks)
	for i := range parts {
		n := short
		if i >= blocks-long {
			n++
		}
		parts[i], data = data[:n], data[n:]
		checks[i] = rsRemainder(parts[i], gen)
	}
	var out []byte
	for i := range short + 1 {
		for _, p := range parts {
			if i < len(p) {
				out = append(out, p[i])
			}
		}
	}
	for i := range ec {
		for _, c := range checks {
			out = append(out, c[i])
		}
	}
	return out
}

// gfMul multiplies in GF(256) modulo x^8+x^4+x^3+x^2+1.
func gfMul(a, b byte) byte {
	p := 0
	for i := 7; i >= 0; i-- {
		p = p<<1 ^ p>>7*0x11d
		p ^= int(b>>i&1) * int(a)
	}
	return byte(p)
}

// rsGenerator is the product of (x - 2^i) for i below n, without its
// leading 1, the highest power first.
func rsGenerator(n int) []byte {
	g := make([]byte, n)
	g[n-1] = 1
	root := byte(1)
	for range n {
		for j := range g {
			g[j] = gfMul(g[j], root)
			if j+1 < n {
				g[j] ^= g[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	return g
}

func rsRemainder(data, gen []byte) []byte {
	r := make([]byte, len(gen))
	for _, b := range data {
		f := b ^ r[0]
		copy(r, r[1:])
		r[len(r)-1] = 0
		for i := range r {
			r[i] ^= gfMul(gen[i], f)
		}
	}
	return r
}

// qrOf draws the bytes with each mask and keeps the best.
func qrOf(version int, bytes []byte) *qrCode {
	var best *qrCode
	low := 0
	for mask := range 8 {
		c := &qrCode{size: 4*version + 17}
		for range c.size {
			c.dark, c.fixed = append(c.dark, make([]bool, c.size)), append(c.fixed, make([]bool, c.size))
		}
		c.patterns(version)
		c.format(mask)
		c.fill(bytes, mask)
		if p := c.penalty(); best == nil || p < low {
			best, low = c, p
		}
	}
	return best
}

func (c *qrCode) set(x, y int, dark bool) { c.dark[y][x], c.fixed[y][x] = dark, true }

// patterns draws what is the same for every text of the version.
func (c *qrCode) patterns(version int) {
	for i := range c.size { // timing
		c.set(6, i, i%2 == 0)
		c.set(i, 6, i%2 == 0)
	}
	abs := func(n int) int { return max(n, -n) }
	for _, at := range [][2]int{{3, 3}, {c.size - 4, 3}, {3, c.size - 4}} { // finders with their light border
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y, r := at[0]+dx, at[1]+dy, max(abs(dx), abs(dy))
				if x >= 0 && x < c.size && y >= 0 && y < c.size {
					c.set(x, y, r != 2 && r != 4)
				}
			}
		}
	}
	if version >= 2 { // alignment, on a grid without the corners of the finders
		n := version/7 + 2
		step := (version*8 + n*3 + 5) / (n*4 - 4) * 2
		at := make([]int, n)
		at[0] = 6
		for i, p := n-1, c.size-7; i >= 1; i, p = i-1, p-step {
			at[i] = p
		}
		for i, x := range at {
			for j, y := range at {
				if i == 0 && j == 0 || i == 0 && j == n-1 || i == n-1 && j == 0 {
					continue
				}
				for dy := -2; dy <= 2; dy++ {
					for dx := -2; dx <= 2; dx++ {
						c.set(x+dx, y+dy, max(abs(dx), abs(dy)) != 1)
					}
				}
			}
		}
	}
	if version >= 7 { // the version, with its error correction, twice
		rem := version
		for range 12 {
			rem = rem<<1 ^ rem>>11*0x1f25
		}
		bits := version<<12 | rem
		for i := range 18 {
			a, b := c.size-11+i%3, i/3
			c.set(a, b, bits>>i&1 == 1)
			c.set(b, a, bits>>i&1 == 1)
		}
	}
}

// format draws the level, which is M (00), and the mask, twice.
func (c *qrCode) format(mask int) {
	rem := mask
	for range 10 {
		rem = rem<<1 ^ rem>>9*0x537
	}
	bits := (mask<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return bits>>i&1 == 1 }
	for i := range 6 {
		c.set(8, i, bit(i))
	}
	c.set(8, 7, bit(6))
	c.set(8, 8, bit(7))
	c.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		c.set(14-i, 8, bit(i))
	}
	for i := range 8 {
		c.set(c.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		c.set(8, c.size-15+i, bit(i))
	}
	c.set(8, c.size-8, true)
}

// qrMask reports whether the mask turns the module at x, y.
func qrMask(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	}
	return ((x+y)%2+x*y%3)%2 == 0
}

// walk calls fn for each module that is no pattern, in the order the bits
// lie: in columns of two from the right, up and down in turn, around the
// timing pattern at column 6.
func (c *qrCode) walk(fn func(x, y int)) {
	up := true
	for right := c.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for v := range c.size {
			y := v
			if up {
				y = c.size - 1 - v
			}
			for _, x := range [2]int{right, right - 1} {
				if !c.fixed[y][x] {
					fn(x, y)
				}
			}
		}
		up = !up
	}
}

func (c *qrCode) fill(bytes []byte, mask int) {
	i := 0
	c.walk(func(x, y int) {
		dark := i < 8*len(bytes) && bytes[i/8]>>(7-i%8)&1 == 1
		c.dark[y][x] = dark != qrMask(mask, x, y)
		i++
	})
}

// penalty counts what makes a code hard to read: long runs, blocks,
// patterns that look like a finder, and an uneven share of dark modules.
func (c *qrCode) penalty() int {
	sum, dark := 0, 0
	at := func(across bool, i, j int) bool {
		if across {
			return c.dark[i][j]
		}
		return c.dark[j][i]
	}
	finder := [2][11]bool{
		{true, false, true, true, true, false, true, false, false, false, false},
		{false, false, false, false, true, false, true, true, true, false, true},
	}
	for _, across := range []bool{true, false} {
		for i := range c.size {
			run := 0
			for j := range c.size {
				if j > 0 && at(across, i, j) == at(across, i, j-1) {
					run++
				} else {
					run = 1
				}
				if run == 5 {
					sum += 3
				} else if run > 5 {
					sum++
				}
				for _, f := range finder {
					if j+len(f) > c.size {
						continue
					}
					same := true
					for k := range f {
						same = same && at(across, i, j+k) == f[k]
					}
					if same {
						sum += 40
					}
				}
			}
		}
	}
	for y := range c.size {
		for x := range c.size {
			if c.dark[y][x] {
				dark++
			}
			if x > 0 && y > 0 && c.dark[y][x] == c.dark[y-1][x] && c.dark[y][x] == c.dark[y][x-1] && c.dark[y][x] == c.dark[y-1][x-1] {
				sum += 3
			}
		}
	}
	off := dark*20 - c.size*c.size*10
	return sum + max(off, -off)/(c.size*c.size)*10
}

// qrQuiet is the light border a reader needs, in modules.
const qrQuiet = 4

// Text draws the code with half blocks, two rows of modules a line, black
// on white whatever the colours of the terminal, with the quiet border.
func (c *qrCode) Text() string {
	at := func(x, y int) bool {
		x, y = x-qrQuiet, y-qrQuiet
		return x >= 0 && x < c.size && y >= 0 && y < c.size && c.dark[y][x]
	}
	var b strings.Builder
	n := c.size + 2*qrQuiet
	for y := 0; y < n; y += 2 {
		// Black from the 256 colours, which no theme changes, on white.
		b.WriteString("\x1b[38;5;16;48;5;231m")
		for x := range n {
			switch top, bottom := at(x, y), at(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}

// Width is how many cells Text takes.
func (c *qrCode) Width() int { return c.size + 2*qrQuiet }

// Height is how many lines Text takes.
func (c *qrCode) Height() int { return (c.size + 2*qrQuiet + 1) / 2 }
