// Package graphics is what the server, the client and the view of devtools
// ai share of kitty's graphics protocol, restricted to its Unicode
// placeholder flavour: an image is transmitted once and shown through
// virtual placements (U=1), whose cells are U+10EEEE placeholders that
// carry the image's id in their foreground colour.
//
// It holds the parser of a command (Parse), the bounded store of one
// pane's images (Store) under a budget shared by every store (Budget), the
// encoder of the commands a client sends its own terminal (Transmit,
// Place, Delete, Query), the codec of placeholder cells (DecodeCell,
// EncodeCell), the persistence of a store for the live upgrade (Marshal,
// Unmarshal) and the check of a terminal's version (DrawsPlaceholders).
//
// The package imports no devtools package and shows no word to a user:
// the replies it makes go to the program in the pane, in kitty's own
// form.
package graphics

import (
	"encoding/base64"
	"errors"
	"strconv"
)

// The actions of a command (key a) this package knows. Any other action
// (frames, animation, composition) parses and is ignored by the store.
const (
	ActionTransmit      = 't' // transmit, the default
	ActionTransmitPlace = 'T' // transmit and place
	ActionPlace         = 'p' // place an image transmitted before
	ActionDelete        = 'd' // delete images or placements
	ActionQuery         = 'q' // check a transmit without keeping it
	actionFrame         = 'f'
	actionAnimate       = 'a'
	actionCompose       = 'c'
)

// The media of a transmit (key t). Only MediumDirect is taken by the
// store: the others name a file, a temporary file or a shared memory
// object, which the server never opens on a pane program's behalf.
const (
	MediumDirect       = 'd' // the payload is the data, the default
	MediumFile         = 'f'
	MediumTempFile     = 't'
	MediumSharedMemory = 's'
)

// The formats of image data (key f).
const (
	FormatRGB  = 24  // three bytes a pixel
	FormatRGBA = 32  // four bytes a pixel, the default
	FormatPNG  = 100 // a PNG file, never decoded in the server
)

// CompressionZlib is the one compression of kitty (key o): the data is a
// zlib stream (RFC 1950).
const CompressionZlib = 'z'

// maxKeys bounds the keys of one command: kitty knows 30 keys, so a
// command with more than 32 repeats some and is refused as malformed.
const maxKeys = 32

// maxDigits bounds the digits of a number: a key's value is at most
// 4294967295 (ten digits), or within -2147483648 and 2147483647 for the
// signed keys z, H and V.
const maxDigits = 10

// Command is one kitty graphics command: the keys of its control data,
// with kitty's defaults where a key is absent (a=t, t=d, f=32, d=a), and
// its payload, decoded from base64. The keys the protocol places images
// with directly (x, y, w, h, X, Y, C, z, P, Q, H, V) are checked for form
// and not kept: the store makes only virtual placements. So are the usage
// hints (N, a bitmask kitty 0.51 documents, of which only 1, transient, is
// defined), which a terminal is free to ignore and the store does.
type Command struct {
	Action      byte   // a
	Medium      byte   // t
	Format      int    // f
	Compression byte   // o: 0 or CompressionZlib
	ID          uint32 // i: the image id the client chose; 0 when absent
	Number      uint32 // I: an image number, which the store refuses
	Placement   uint32 // p: the placement id; 0 when absent
	More        bool   // m=1: more chunks of this transmit follow
	Quiet       int    // q: 0 every reply, 1 errors only, 2 none
	Width       uint32 // s: the width in pixels
	Height      uint32 // v: the height in pixels
	Cols        uint32 // c: the columns of a placement
	Rows        uint32 // r: the rows of a placement
	Virtual     bool   // U=1: a virtual placement, shown by placeholders
	Delete      byte   // d: what a delete removes
	Size        uint32 // S: the bytes to read from a file medium, or of a compressed PNG once inflated
	Offset      uint32 // O: the offset to read a file medium at
	Payload     []byte // the decoded payload; nil when there is none

	keys uint64 // bit k-'A' for each key letter k present
}

// Has reports whether the key k appeared in the command's control data.
func (c Command) Has(k byte) bool {
	b, ok := keyBit(k)
	return ok && c.keys&b != 0
}

// keyBit is the bit of the key letter k in Command.keys: one of 52 bits
// for A to Z and a to z.
func keyBit(k byte) (uint64, bool) {
	switch {
	case k >= 'A' && k <= 'Z':
		return 1 << (k - 'A'), true
	case k >= 'a' && k <= 'z':
		return 1 << (26 + k - 'a'), true
	}
	return 0, false
}

// The errors of Parse. They name the fault for a test or a log; the store
// answers every one of them with kitty's EINVAL.
var (
	errNotGraphics = errors.New("graphics: not a kitty graphics command")
	errKey         = errors.New("graphics: malformed or unknown key")
	errValue       = errors.New("graphics: malformed value")
	errTooManyKeys = errors.New("graphics: too many keys")
	errPayload     = errors.New("graphics: malformed base64 payload")
)

// Parse reads a kitty graphics command: the content of an APC string
// that starts with 'G', as internal/vt hands it over, without the
// introducer and the terminator. The control data is a comma-separated
// list of key=value pairs, at most maxKeys of them, each key one letter
// kitty knows. The values of a, t, o and d are one letter; those of the
// other keys are decimal numbers of at most maxDigits digits within 32
// bits (signed for z, H and V), with m, q and U limited to the values
// kitty gives them. A key given twice takes its last value. The payload
// after the first ';' is base64, with or without its padding.
//
// On an error, the command returned holds the keys read before the
// fault, so a reply can still name the image; its payload is nil. Parse
// never keeps content: the payload is a new slice.
func Parse(content []byte) (Command, error) {
	c := Command{Action: ActionTransmit, Medium: MediumDirect, Format: FormatRGBA, Delete: 'a'}
	if len(content) == 0 || content[0] != 'G' {
		return c, errNotGraphics
	}
	control, payload := content[1:], []byte(nil)
	for i, b := range control {
		if b == ';' {
			control, payload = content[1:1+i], content[2+i:]
			break
		}
	}
	if len(control) > 0 && control[len(control)-1] == ',' {
		return c, errKey
	}
	n := 0
	for len(control) > 0 {
		var pair []byte
		pair, control = cutComma(control)
		n++
		if n > maxKeys {
			return c, errTooManyKeys
		}
		if len(pair) < 3 || pair[1] != '=' {
			return c, errKey
		}
		if err := c.set(pair[0], pair[2:]); err != nil {
			return c, err
		}
	}
	if len(payload) > 0 {
		data, err := decodeBase64(payload)
		if err != nil {
			return c, errPayload
		}
		c.Payload = data
	}
	return c, nil
}

// cutComma splits b at its first comma.
func cutComma(b []byte) (before, after []byte) {
	for i, x := range b {
		if x == ',' {
			return b[:i], b[i+1:]
		}
	}
	return b, nil
}

// set takes the value v of the key k.
func (c *Command) set(k byte, v []byte) error {
	bit, ok := keyBit(k)
	if !ok {
		return errKey
	}
	switch k {
	case 'a', 't', 'o', 'd':
		if len(v) != 1 || !isLetter(v[0]) {
			return errValue
		}
		switch k {
		case 'a':
			switch v[0] {
			case ActionTransmit, ActionTransmitPlace, ActionPlace, ActionDelete, ActionQuery, actionFrame, actionAnimate, actionCompose:
			default:
				return errValue
			}
			c.Action = v[0]
		case 't':
			switch v[0] {
			case MediumDirect, MediumFile, MediumTempFile, MediumSharedMemory:
			default:
				return errValue
			}
			c.Medium = v[0]
		case 'o':
			c.Compression = v[0]
		case 'd':
			c.Delete = v[0]
		}
	case 'z', 'H', 'V':
		if _, ok := parseSigned(v); !ok {
			return errValue
		}
	case 'f', 'i', 'I', 'p', 'm', 'q', 's', 'v', 'c', 'r', 'U', 'S', 'O',
		'x', 'y', 'w', 'h', 'X', 'Y', 'C', 'P', 'Q', 'N':
		u, ok := parseUnsigned(v)
		if !ok {
			return errValue
		}
		switch k {
		case 'f':
			c.Format = int(u)
		case 'i':
			c.ID = u
		case 'I':
			c.Number = u
		case 'p':
			c.Placement = u
		case 'm':
			if u > 1 {
				return errValue
			}
			c.More = u == 1
		case 'q':
			if u > 2 {
				return errValue
			}
			c.Quiet = int(u)
		case 's':
			c.Width = u
		case 'v':
			c.Height = u
		case 'c':
			c.Cols = u
		case 'r':
			c.Rows = u
		case 'U':
			if u > 1 {
				return errValue
			}
			c.Virtual = u == 1
		case 'S':
			c.Size = u
		case 'O':
			c.Offset = u
		}
	default:
		return errKey
	}
	c.keys |= bit
	return nil
}

func isLetter(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }

// parseUnsigned reads a decimal number of 1 to maxDigits digits that
// fits 32 bits.
func parseUnsigned(v []byte) (uint32, bool) {
	if len(v) == 0 || len(v) > maxDigits {
		return 0, false
	}
	for _, b := range v {
		if b < '0' || b > '9' {
			return 0, false
		}
	}
	u, err := strconv.ParseUint(string(v), 10, 32)
	return uint32(u), err == nil
}

// parseSigned reads a decimal number with an optional minus sign and 1 to
// maxDigits digits that fits 32 bits signed.
func parseSigned(v []byte) (int32, bool) {
	digits := v
	if len(digits) > 0 && digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) == 0 || len(digits) > maxDigits {
		return 0, false
	}
	for _, b := range digits {
		if b < '0' || b > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(string(v), 10, 32)
	return int32(n), err == nil
}

// decodeBase64 decodes standard base64 with or without its padding (at
// most two '='), as kitty takes it.
func decodeBase64(p []byte) ([]byte, error) {
	for i := 0; i < 2 && len(p) > 0 && p[len(p)-1] == '='; i++ {
		p = p[:len(p)-1]
	}
	out := make([]byte, base64.RawStdEncoding.DecodedLen(len(p)))
	n, err := base64.RawStdEncoding.Decode(out, p)
	if err != nil {
		return nil, err
	}
	return out[:n], nil
}
